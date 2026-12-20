package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingCloud builds a mock OpenList with two cloud images and
// counters for fs/get and raw fetches, so tests can prove a cache hit
// makes no upstream request at all.
func countingCloud(t *testing.T) (*server, http.Handler, map[string]string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var base string
	var getCount, rawCount atomic.Int32
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "ok", "data": data})
	}
	mux.HandleFunc("POST /api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Path == "/Images" {
			write(w, map[string]any{"total": 1, "content": []olEntry{dirEntry("beauty")}})
			return
		}
		write(w, map[string]any{"total": 2, "content": []olEntry{
			fileEntry("a.jpg"), fileEntry("b.jpg"),
		}})
	})
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		getCount.Add(1)
		var body struct{ Path string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		write(w, map[string]any{
			"raw_url": base + "/raw" + body.Path + "?sign=abc:9999999999",
			"sign":    "abc:9999999999",
		})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		rawCount.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "x.jpg", time.Unix(1700000000, 0),
			strings.NewReader("JPEGDATA"))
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
	srv := &server{store: store, openlist: client, siteName: "测试站", dataDir: t.TempDir()}
	ids := map[string]string{}
	for _, img := range store.Images() {
		ids[filepath.Base(img.RemotePath)] = img.ID
	}
	return srv, srv.routes(newRateLimiter(1000, time.Minute)), ids, &getCount, &rawCount
}

// First fetch streams from the cloud and lands on disk; the second is
// a local hit (X-Cache: hit, ETag/304, Range) with zero upstream calls.
func TestDiskCacheFirstFetchThenHit(t *testing.T) {
	srv, h, ids, getCount, rawCount := countingCloud(t)
	id := ids["a.jpg"]

	rec := get(t, h, "/api/image/"+id)
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" ||
		rec.Header().Get("X-Cache") != "miss" {
		t.Fatalf("first fetch %d %q X-Cache=%q", rec.Code, rec.Body, rec.Header().Get("X-Cache"))
	}
	if getCount.Load() != 1 || rawCount.Load() != 1 {
		t.Fatalf("upstream fs/get=%d raw=%d, want 1/1", getCount.Load(), rawCount.Load())
	}
	// Landed on disk: data + metadata.
	cacheDir := filepath.Join(srv.dataDir, "cache")
	if _, err := os.Stat(filepath.Join(cacheDir, id+".jpg")); err != nil {
		t.Fatalf("cached file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, id+".json")); err != nil {
		t.Fatalf("cache metadata missing: %v", err)
	}
	st := srv.diskCache().stats()
	if !st.Enabled || st.Count != 1 || st.Bytes != 8 || st.MaxGB != 10 {
		t.Fatalf("stats %+v", st)
	}

	rec = get(t, h, "/api/image/"+id)
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" ||
		rec.Header().Get("X-Cache") != "hit" {
		t.Fatalf("second fetch %d %q X-Cache=%q", rec.Code, rec.Body, rec.Header().Get("X-Cache"))
	}
	if getCount.Load() != 1 || rawCount.Load() != 1 {
		t.Fatalf("cache hit touched upstream: fs/get=%d raw=%d", getCount.Load(), rawCount.Load())
	}
	if srv.diskCache().stats().Hits != 1 {
		t.Fatalf("hits=%d want 1", srv.diskCache().stats().Hits)
	}

	// ETag conditional request on the cached copy.
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("cached response has no ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/image/"+id, nil)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status %d, want 304", rec.Code)
	}

	// Range from the cached copy.
	req = httptest.NewRequest(http.MethodGet, "/api/image/"+id, nil)
	req.Header.Set("Range", "bytes=4-7")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "DATA" {
		t.Fatalf("cached range %d %q", rec.Code, rec.Body)
	}
	if rawCount.Load() != 1 {
		t.Fatalf("range hit touched upstream: raw=%d", rawCount.Load())
	}
}

// A corrupt (truncated) cached file is deleted and refetched.
func TestDiskCacheCorruptRefetch(t *testing.T) {
	srv, h, ids, _, rawCount := countingCloud(t)
	id := ids["a.jpg"]
	_ = get(t, h, "/api/image/"+id)
	path := filepath.Join(srv.dataDir, "cache", id+".jpg")
	if err := os.Truncate(path, 3); err != nil {
		t.Fatal(err)
	}
	rec := get(t, h, "/api/image/"+id)
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" ||
		rec.Header().Get("X-Cache") != "miss" {
		t.Fatalf("after corrupt %d %q X-Cache=%q", rec.Code, rec.Body, rec.Header().Get("X-Cache"))
	}
	if rawCount.Load() != 2 {
		t.Fatalf("raw=%d want 2 (refetched)", rawCount.Load())
	}
	// And the refetch re-cached a whole copy.
	rec = get(t, h, "/api/image/"+id)
	if rec.Header().Get("X-Cache") != "hit" || rawCount.Load() != 2 {
		t.Fatalf("re-cached hit X-Cache=%q raw=%d", rec.Header().Get("X-Cache"), rawCount.Load())
	}
}

// Over capacity, least-recently-used entries are evicted; a hit
// refreshes recency.
func TestDiskCacheLRUEviction(t *testing.T) {
	dir := t.TempDir()
	c := newDiskCache(dir, true, 10)
	c.maxBytes = 16 // two 8-byte images
	mk := func(id string) *Image {
		return &Image{ID: id, Source: "openlist", Ext: ".jpg", Size: 8,
			RemotePath: "/Images/" + id + ".jpg", ModTime: time.Unix(1700000000, 0)}
	}
	a, b, cc := mk("aaaa"), mk("bbbb"), mk("cccc")
	c.putBytes(a, []byte("JPEGDATA"))
	c.putBytes(b, []byte("JPEGDATA"))
	// Make a the most recently used, b the oldest.
	c.mu.Lock()
	c.entries["aaaa"].lastAccess = time.Now()
	c.entries["bbbb"].lastAccess = time.Now().Add(-time.Hour)
	c.mu.Unlock()
	c.putBytes(cc, []byte("JPEGDATA")) // 24 > 16: evict b

	st := c.stats()
	if st.Count != 2 || st.Bytes != 16 {
		t.Fatalf("stats %+v, want 2 entries 16 bytes", st)
	}
	if _, _, ok := c.lookup(b); ok {
		t.Fatal("LRU entry b should have been evicted")
	}
	for _, img := range []*Image{a, cc} {
		f, _, ok := c.lookup(img)
		if !ok {
			t.Fatalf("%s should still be cached", img.ID)
		}
		f.Close()
	}
	if _, err := os.Stat(filepath.Join(dir, "bbbb.jpg")); !os.IsNotExist(err) {
		t.Fatalf("evicted file still on disk: %v", err)
	}
}

// Clear empties the cache (unit + admin endpoint), and the next fetch
// goes back to the cloud.
func TestDiskCacheClear(t *testing.T) {
	srv, h, ids, _, rawCount := countingCloud(t)
	id := ids["a.jpg"]
	_ = get(t, h, "/api/image/"+id)
	if srv.diskCache().stats().Count != 1 {
		t.Fatal("expected 1 cached image before clear")
	}
	srv.diskCache().clear()
	st := srv.diskCache().stats()
	if st.Count != 0 || st.Bytes != 0 {
		t.Fatalf("after clear stats %+v", st)
	}
	if _, err := os.Stat(filepath.Join(srv.dataDir, "cache", id+".jpg")); !os.IsNotExist(err) {
		t.Fatalf("cleared file still on disk: %v", err)
	}
	rec := get(t, h, "/api/image/"+id)
	if rec.Header().Get("X-Cache") != "miss" || rawCount.Load() != 2 {
		t.Fatalf("after clear X-Cache=%q raw=%d, want miss/2",
			rec.Header().Get("X-Cache"), rawCount.Load())
	}
}

func TestAdminCacheClearEndpoint(t *testing.T) {
	srv, h, picDir, _ := newAdminTestServer(t)
	_ = picDir
	cookies := registerAdmin(t, h)
	img := &Image{ID: "beef", Source: "openlist", Ext: ".jpg", Size: 8,
		RemotePath: "/Images/beef.jpg", ModTime: time.Unix(1700000000, 0)}
	srv.diskCache().putBytes(img, []byte("JPEGDATA"))
	if srv.diskCache().stats().Count != 1 {
		t.Fatal("seed cache failed")
	}
	// Unauthenticated clear is rejected.
	if rec := adminReq(t, h, "POST", "/admin/api/cache/clear", `{}`, nil); rec.Code != 401 {
		t.Fatalf("unauth clear %d, want 401", rec.Code)
	}
	rec := adminReq(t, h, "POST", "/admin/api/cache/clear", `{}`, cookies)
	if rec.Code != 200 {
		t.Fatalf("clear %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		Cache cacheStats `json:"cache"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Cache.Count != 0 || resp.Cache.Bytes != 0 || !resp.Cache.Enabled {
		t.Fatalf("clear response cache %+v", resp.Cache)
	}
	// Settings view carries cache switch/capacity and live stats.
	rec = adminReq(t, h, "GET", "/admin/api/settings", "", cookies)
	var view struct {
		Settings map[string]any `json:"settings"`
		Cache    cacheStats     `json:"cache"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Settings["cache_enabled"] != true || view.Settings["cache_max_gb"] != float64(10) {
		t.Fatalf("settings cache fields %v", view.Settings)
	}
}
