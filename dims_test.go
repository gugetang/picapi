package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// dimsMock serves an OpenList API whose raw files are real image headers,
// counting raw fetches and recording Range headers.
type dimsMock struct {
	files    map[string][]byte // remote path -> content
	rawCount atomic.Int32
	mu       sync.Mutex
	ranges   []string
	base     string
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// webpHeader builds a minimal VP8L header carrying the given dimensions.
func webpHeader(w, h int) []byte {
	buf := make([]byte, 25)
	copy(buf[0:4], "RIFF")
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8L")
	buf[20] = 0x2f
	binary.LittleEndian.PutUint32(buf[21:25], uint32(w-1)|uint32(h-1)<<14)
	return buf
}

func newDimsMock(t *testing.T) (*dimsMock, *httptest.Server) {
	t.Helper()
	m := &dimsMock{files: map[string][]byte{
		"/Images/云/land.jpg":     encodeJPEG(t, 40, 20), // landscape
		"/Images/云/portrait.png": encodePNG(t, 20, 40),  // portrait
		"/Images/云/pic.webp":     webpHeader(30, 10),    // landscape
		"/Images/云/broken.jpg":   []byte("not an image"),
	}}
	mod := time.Unix(1700000000, 0)
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, code int, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": "ok", "data": data})
	}
	mux.HandleFunc("POST /api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Path {
		case "/Images":
			write(w, 200, map[string]any{"total": 1, "content": []olEntry{
				{Name: "云", IsDir: true, Modified: mod},
			}})
		case "/Images/云":
			var entries []olEntry
			for p, data := range m.files {
				entries = append(entries, olEntry{
					Name: p[strings.LastIndex(p, "/")+1:], Size: int64(len(data)), Modified: mod,
				})
			}
			write(w, 200, map[string]any{"total": len(entries), "content": entries})
		default:
			write(w, 404, nil)
		}
	})
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		write(w, 200, map[string]any{"raw_url": m.base + "/raw" + body.Path})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		m.rawCount.Add(1)
		m.mu.Lock()
		m.ranges = append(m.ranges, r.Header.Get("Range"))
		m.mu.Unlock()
		data, ok := m.files[strings.TrimPrefix(r.URL.Path, "/raw")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "img", mod, bytes.NewReader(data))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	m.base = srv.URL
	return m, srv
}

func dimsStore(t *testing.T, olURL, dataDir string) (*Store, http.Handler) {
	t.Helper()
	client := newOpenListClient(openListConfig{BaseURL: olURL, Token: "tok", Dir: "/Images"})
	store := NewStore("") // cloud only
	store.openlist = client
	if err := store.enableDimCache(dataDir); err != nil {
		t.Fatal(err)
	}
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, openlist: client, siteName: "测试站", dataDir: dataDir}
	return store, srv.routes(newRateLimiter(1000, time.Minute))
}

func cloudByName(store *Store, name string) *Image {
	for _, img := range store.Images() {
		if strings.HasSuffix(img.RemotePath, "/"+name) {
			return img
		}
	}
	return nil
}

func TestCloudDimsProbeAndOrientation(t *testing.T) {
	mock, olSrv := newDimsMock(t)
	dataDir := t.TempDir()
	store, h := dimsStore(t, olSrv.URL, dataDir)
	store.waitProbes()

	cases := []struct {
		name, orient string
		w, h         int
	}{
		{"land.jpg", "landscape", 40, 20},
		{"portrait.png", "portrait", 20, 40},
		{"pic.webp", "landscape", 30, 10},
		{"broken.jpg", "unknown", 0, 0},
	}
	for _, c := range cases {
		img := cloudByName(store, c.name)
		if img == nil || img.Orientation != c.orient || img.Width != c.w || img.Height != c.h {
			t.Fatalf("%s meta %+v want %s %dx%d", c.name, img, c.orient, c.w, c.h)
		}
	}
	// Every probe fetched only the file head.
	if mock.rawCount.Load() != 4 {
		t.Fatalf("raw fetches %d want 4", mock.rawCount.Load())
	}
	for _, rng := range mock.ranges {
		if rng != "bytes=0-65535" {
			t.Fatalf("probe Range header %q want bytes=0-65535", rng)
		}
	}

	// Orientation filters now select cloud images.
	for _, orient := range []string{"landscape", "portrait"} {
		rec := get(t, h, "/api/random?orientation="+orient+"&format=json")
		var meta map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &meta) != nil {
			t.Fatalf("random %s status %d body %s", orient, rec.Code, rec.Body.String())
		}
		if meta["source"] != "openlist" || meta["orientation"] != orient {
			t.Fatalf("random %s meta %+v", orient, meta)
		}
	}
	// /mobile picks the only portrait cloud image (redirect=1 makes
	// the pick visible in Location without another raw fetch).
	rec := get(t, h, "/mobile?redirect=1")
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "portrait.png") {
		t.Fatalf("/mobile status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	// Meta carries real dimensions.
	img := cloudByName(store, "portrait.png")
	rec = get(t, h, "/api/image/"+img.ID+"/meta")
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["width"].(float64) != 20 || meta["height"].(float64) != 40 {
		t.Fatalf("meta dims %+v", meta)
	}

	// Rescan does not re-probe: successes and the failure are cached.
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	store.waitProbes()
	if mock.rawCount.Load() != 4 {
		t.Fatalf("raw fetches after rescan %d want 4 (cached)", mock.rawCount.Load())
	}

	// Restart with the same DATA_DIR: dimensions apply from the
	// persisted cache immediately, with no new fetches at all.
	store2, _ := dimsStore(t, olSrv.URL, dataDir)
	if img := cloudByName(store2, "land.jpg"); img == nil || img.Orientation != "landscape" {
		t.Fatalf("dims not applied from persisted cache: %+v", img)
	}
	store2.waitProbes()
	if mock.rawCount.Load() != 4 {
		t.Fatalf("raw fetches after restart %d want 4 (persisted cache)", mock.rawCount.Load())
	}
}
