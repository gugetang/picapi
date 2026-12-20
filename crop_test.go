package main

import (
	"bytes"
	"encoding/json"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func cropTestServer(t *testing.T, autoCrop bool) (*server, http.Handler, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "beauty", "land.png"), 320, 180) // landscape
	writePNG(t, filepath.Join(dir, "beauty", "port.png"), 180, 320) // portrait
	if err := os.WriteFile(filepath.Join(dir, "beauty", "pic.webp"),
		[]byte("RIFFxxxxWEBPVP8L"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, siteName: "测试站", dataDir: t.TempDir(), autoCrop: autoCrop}
	ids := map[string]string{}
	for _, img := range store.Images() {
		ids[filepath.Base(img.RelPath)] = img.ID
	}
	return srv, srv.routes(newRateLimiter(1000, time.Minute)), ids
}

func respDims(t *testing.T, rec *httptest.ResponseRecorder) (int, int, string) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode response (%d bytes): %v", rec.Body.Len(), err)
	}
	return cfg.Width, cfg.Height, format
}

func TestCropLandscapeToPortrait(t *testing.T) {
	_, h, ids := cropTestServer(t, false)
	// 320x180 center-cropped to 9:16 -> 101x180 JPEG.
	rec := get(t, h, "/api/image/"+ids["land.png"]+"?crop=9:16")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" ||
		rec.Header().Get("X-Crop") != "applied" {
		t.Fatalf("status %d type %s x-crop %s", rec.Code,
			rec.Header().Get("Content-Type"), rec.Header().Get("X-Crop"))
	}
	if w, ht, format := respDims(t, rec); w != 101 || ht != 180 || format != "jpeg" {
		t.Fatalf("dims %dx%d %s, want 101x180 jpeg", w, ht, format)
	}
	// crop=portrait is the same 9:16; combined with w=50 -> 50x89.
	rec = get(t, h, "/api/image/"+ids["land.png"]+"?crop=portrait&w=50")
	if w, ht, _ := respDims(t, rec); w != 50 || ht != 89 {
		t.Fatalf("crop+w dims %dx%d, want 50x89", w, ht)
	}
	// Portrait to landscape and square.
	rec = get(t, h, "/api/image/"+ids["port.png"]+"?crop=landscape")
	if w, ht, _ := respDims(t, rec); w != 180 || ht != 101 {
		t.Fatalf("portrait->landscape dims %dx%d, want 180x101", w, ht)
	}
	rec = get(t, h, "/api/image/"+ids["land.png"]+"?crop=1:1")
	if w, ht, _ := respDims(t, rec); w != 180 || ht != 180 {
		t.Fatalf("square dims %dx%d, want 180x180", w, ht)
	}
	// w alone downscales proportionally and never upscales.
	rec = get(t, h, "/api/image/"+ids["land.png"]+"?w=160")
	if w, ht, _ := respDims(t, rec); w != 160 || ht != 90 {
		t.Fatalf("w dims %dx%d, want 160x90", w, ht)
	}
	rec = get(t, h, "/api/image/"+ids["land.png"]+"?w=1080")
	if rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("X-Crop") != "none" {
		t.Fatalf("no-upscale should serve original png, got %s x-crop %s",
			rec.Header().Get("Content-Type"), rec.Header().Get("X-Crop"))
	}
	// Invalid parameters are a 400, not a silent original.
	if rec := get(t, h, "/api/image/"+ids["land.png"]+"?crop=abc"); rec.Code != 400 {
		t.Fatalf("invalid crop status %d, want 400", rec.Code)
	}
	if rec := get(t, h, "/api/image/"+ids["land.png"]+"?w=1"); rec.Code != 400 {
		t.Fatalf("invalid w status %d, want 400", rec.Code)
	}
}

func TestCropWebpUnsupported(t *testing.T) {
	_, h, ids := cropTestServer(t, false)
	rec := get(t, h, "/api/image/"+ids["pic.webp"]+"?crop=9:16&w=100")
	if rec.Code != 200 || rec.Header().Get("X-Crop") != "unsupported" ||
		rec.Header().Get("Content-Type") != "image/webp" ||
		!strings.HasPrefix(rec.Body.String(), "RIFF") {
		t.Fatalf("webp status %d type %s x-crop %s body %q", rec.Code,
			rec.Header().Get("Content-Type"), rec.Header().Get("X-Crop"), rec.Body.String())
	}
}

func TestAutoCropUA(t *testing.T) {
	_, h, ids := cropTestServer(t, true)
	mobile := mobileUA
	desktop := desktopUA
	// Phone + landscape image -> 9:16 portrait crop.
	rec := getUA(t, h, "/api/image/"+ids["land.png"], mobile)
	if w, ht, format := respDims(t, rec); w != 101 || ht != 180 || format != "jpeg" {
		t.Fatalf("mobile landscape dims %dx%d %s, want 101x180 jpeg", w, ht, format)
	}
	// Desktop + portrait image -> 16:9 landscape crop.
	rec = getUA(t, h, "/api/image/"+ids["port.png"], desktop)
	if w, ht, _ := respDims(t, rec); w != 180 || ht != 101 {
		t.Fatalf("desktop portrait dims %dx%d, want 180x101", w, ht)
	}
	// Matching orientation stays original.
	rec = getUA(t, h, "/api/image/"+ids["port.png"], mobile)
	if rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("mobile portrait should stay png, got %s", rec.Header().Get("Content-Type"))
	}
	// Explicit crop wins over AUTO_CROP.
	rec = getUA(t, h, "/api/image/"+ids["land.png"]+"?crop=1:1", mobile)
	if w, ht, _ := respDims(t, rec); w != 180 || ht != 180 {
		t.Fatalf("explicit crop dims %dx%d, want 180x180", w, ht)
	}
	// AUTO_CROP off: no transform at all.
	_, h2, ids2 := cropTestServer(t, false)
	rec = getUA(t, h2, "/api/image/"+ids2["land.png"], mobile)
	if rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("auto off should stay png, got %s", rec.Header().Get("Content-Type"))
	}
}

func TestCropCloudImageAndCache(t *testing.T) {
	jpegData := encodeJPEG(t, 320, 180)
	var rawHits atomic.Int32
	var base string
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "ok", "data": data})
	}
	mux.HandleFunc("POST /api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Path == "/Images" {
			write(w, map[string]any{"content": []olEntry{dirEntry("beauty")}, "total": 1})
			return
		}
		write(w, map[string]any{"content": []olEntry{
			{Name: "cloud.jpg", Size: int64(len(jpegData)), Modified: time.Unix(1700000000, 0)},
		}, "total": 1})
	})
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{"raw_url": base + "/raw/cloud.jpg?sign=abc:9999999999"})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		rawHits.Add(1)
		_, _ = w.Write(jpegData)
	})
	olSrv := httptest.NewServer(mux)
	t.Cleanup(olSrv.Close)
	base = olSrv.URL

	client := newOpenListClient(openListConfig{BaseURL: olSrv.URL, Token: "tok", Dir: "/Images"})
	store := NewStore("")
	store.openlist = client
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	imgs := store.Images()
	if len(imgs) != 1 {
		t.Fatalf("cloud images %d, want 1", len(imgs))
	}
	srv := &server{store: store, openlist: client, siteName: "测试站", dataDir: t.TempDir()}
	h := srv.routes(newRateLimiter(1000, time.Minute))

	// Cropped cloud image is proxied and processed, not a 302.
	rec := get(t, h, "/api/image/"+imgs[0].ID+"?crop=9:16")
	if rec.Code != 200 || rec.Header().Get("X-Crop") != "applied" {
		t.Fatalf("cloud crop status %d x-crop %s", rec.Code, rec.Header().Get("X-Crop"))
	}
	if w, ht, format := respDims(t, rec); w != 101 || ht != 180 || format != "jpeg" {
		t.Fatalf("cloud crop dims %dx%d %s, want 101x180 jpeg", w, ht, format)
	}
	// Second identical request hits the LRU cache: no new raw fetch.
	rec = get(t, h, "/api/image/"+imgs[0].ID+"?crop=9:16")
	if rec.Code != 200 || rawHits.Load() != 1 {
		t.Fatalf("cache: status %d raw hits %d, want 200/1", rec.Code, rawHits.Load())
	}
	// Without crop the cloud image is proxy-streamed by default.
	if rec := get(t, h, "/api/image/"+imgs[0].ID); rec.Code != 200 {
		t.Fatalf("plain cloud status %d, want 200 proxy", rec.Code)
	}
	// ?redirect=1 opts into the direct-link 302.
	if rec := get(t, h, "/api/image/"+imgs[0].ID+"?redirect=1"); rec.Code != http.StatusFound {
		t.Fatalf("redirect cloud status %d, want 302", rec.Code)
	}
}
