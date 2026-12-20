package main

import (
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func testServer(t *testing.T) (*server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	// folder-tag layout: every folder is a tag and a gallery, plus a root image
	writePNG(t, filepath.Join(dir, "风景", "山水集", "山", "a.png"), 40, 20) // landscape
	writePNG(t, filepath.Join(dir, "风景", "山水集", "水", "b.png"), 20, 40) // portrait
	writePNG(t, filepath.Join(dir, "风景", "城市集", "夜景", "c.png"), 30, 30)
	writePNG(t, filepath.Join(dir, "人物", "写真集", "户外", "d.png"), 20, 40)
	writePNG(t, filepath.Join(dir, "root.png"), 10, 10)
	if err := os.WriteFile(filepath.Join(dir, "风景", "山水集", "note.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, siteName: "测试站", dataDir: t.TempDir()}
	return srv, srv.routes(newRateLimiter(1000, time.Minute))
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestScanLayout(t *testing.T) {
	srv, _ := testServer(t)
	images, galleries, categories, tags := srv.store.Counts()
	if images != 5 || galleries != 10 || categories != 3 || tags != 9 {
		t.Fatalf("counts images=%d galleries=%d categories=%d tags=%d", images, galleries, categories, tags)
	}
	for _, img := range srv.store.Images() {
		if img.RelPath == "root.png" && (img.Category != "默认" || img.GalleryName != "默认" || len(img.Tags) != 0) {
			t.Fatalf("root image category/gallery/tags = %s/%s/%v", img.Category, img.GalleryName, img.Tags)
		}
		if strings.HasSuffix(img.RelPath, "a.png") {
			if img.Orientation != "landscape" || img.Width != 40 ||
				strings.Join(img.Tags, "/") != "风景/山水集/山" ||
				img.GalleryName != "山" || img.GalleryPath != "风景/山水集/山" {
				t.Fatalf("a.png meta %+v", img)
			}
		}
	}
}

func TestFilter(t *testing.T) {
	srv, _ := testServer(t)
	cases := []struct {
		f    filter
		want int
	}{
		{filter{orientation: "portrait"}, 2},
		{filter{includeTags: []string{"山", "水"}}, 2},
		{filter{includeTags: []string{"山水集"}}, 2}, // middle folder is a tag
		{filter{includeTags: []string{"风景"}}, 3},  // top folder is a tag too
		{filter{excludeTags: []string{"山"}}, 4},
		{filter{includeCats: []string{"风景"}}, 3},
		{filter{excludeCats: []string{"风景", "人物"}}, 1},
		{filter{orientation: "landscape", includeCats: []string{"人物"}}, 0},
	}
	for i, c := range cases {
		if got := len(srv.filtered(c.f)); got != c.want {
			t.Errorf("case %d: got %d want %d", i, got, c.want)
		}
	}
}

func TestRandomJSONAndStream(t *testing.T) {
	_, h := testServer(t)
	rec := get(t, h, "/api/random?orientation=portrait&format=json")
	if rec.Code != 200 {
		t.Fatalf("random json status %d", rec.Code)
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["orientation"] != "portrait" || meta["id"] == "" || meta["url"] == "" {
		t.Fatalf("meta %+v", meta)
	}
	rec = get(t, h, "/pc")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("/pc status %d type %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec = get(t, h, "/api/random?tag=不存在&format=json"); rec.Code != 404 {
		t.Fatalf("no match status %d want 404", rec.Code)
	}
}

func TestGalleriesPagination(t *testing.T) {
	_, h := testServer(t)
	rec := get(t, h, "/api/galleries?limit=2&offset=8")
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["total"].(float64) != 10 || resp["page"].(float64) != 5 ||
		resp["total_pages"].(float64) != 5 || resp["has_next"] != false || resp["has_prev"] != true {
		t.Fatalf("pagination %+v", resp)
	}
	if len(resp["galleries"].([]any)) != 2 {
		t.Fatalf("page items %+v", resp["galleries"])
	}
}

func TestPathTraversalAndMeta(t *testing.T) {
	srv, h := testServer(t)
	for _, p := range []string{
		"/api/image/..%2f..%2fetc%2fpasswd",
		"/api/image/....//....//etc/passwd",
		"/api/image/nonexistent",
	} {
		if rec := get(t, h, p); rec.Code == 200 {
			t.Errorf("%s returned 200", p)
		}
	}
	img := srv.store.Images()[0]
	rec := get(t, h, "/api/image/"+img.ID+"/meta")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), img.ID) {
		t.Fatalf("meta status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestRateLimit(t *testing.T) {
	srv, _ := testServer(t)
	h := srv.routes(newRateLimiter(3, time.Minute))
	for i := 0; i < 3; i++ {
		if rec := get(t, h, "/api/random?format=json"); rec.Code != 200 {
			t.Fatalf("request %d status %d", i, rec.Code)
		}
	}
	rec := get(t, h, "/api/random?format=json")
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over limit status %d retry-after %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if limit, window := parseRateLimit(""); limit != 100 || window != 300*time.Second {
		t.Fatalf("default rate %d/%s", limit, window)
	}
	if limit, window := parseRateLimit("50/60"); limit != 50 || window != time.Minute {
		t.Fatalf("parsed rate %d/%s", limit, window)
	}
}

func TestPagesAndFeedback(t *testing.T) {
	srv, h := testServer(t)
	for _, p := range []string{"/", "/tags", "/healthz", "/api/site-config", "/api/categories"} {
		if rec := get(t, h, p); rec.Code != 200 {
			t.Errorf("%s status %d", p, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/feedback",
		strings.NewReader(`{"name":"a","message":"hello"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("feedback status %d", rec.Code)
	}
	data, err := os.ReadFile(filepath.Join(srv.dataDir, "feedback.jsonl"))
	if err != nil || !strings.Contains(string(data), "hello") {
		t.Fatalf("feedback file: %v %s", err, data)
	}
}

func TestFolderTagModel(t *testing.T) {
	srv, h := testServer(t)
	// /api/tags counts every folder name at any depth.
	tagCounts := map[string]int{}
	for _, tc := range srv.store.TagCounts() {
		tagCounts[tc.Name] = tc.Count
	}
	wantTags := map[string]int{
		"风景": 3, "山水集": 2, "山": 1, "水": 1, "城市集": 1,
		"夜景": 1, "人物": 1, "写真集": 1, "户外": 1,
	}
	if len(tagCounts) != len(wantTags) {
		t.Fatalf("tag counts %v", tagCounts)
	}
	for name, want := range wantTags {
		if tagCounts[name] != want {
			t.Fatalf("tag %s count %d want %d (all %v)", name, tagCounts[name], want, tagCounts)
		}
	}
	// Categories stay top-level only for compatibility.
	for _, c := range srv.store.CategoryCounts() {
		if c["name"] == "山水集" || c["name"] == "山" {
			t.Fatalf("non-top folder leaked into categories: %v", c)
		}
	}
	// Every folder is a gallery including descendant images.
	byPath := map[string]*Gallery{}
	for _, g := range srv.store.Galleries() {
		byPath[g.Path] = g
	}
	for path, want := range map[string]int{
		"": 1, "风景": 3, "风景/山水集": 2, "风景/山水集/山": 1,
		"风景/城市集": 1, "人物/写真集/户外": 1,
	} {
		g := byPath[path]
		if g == nil || g.ImageCount != want || len(srv.store.GalleryImages(g)) != want {
			t.Fatalf("gallery %q = %+v want %d images", path, g, want)
		}
	}
	if byPath["风景/山水集"].Title != "山水集" || byPath["风景/山水集"].Category != "风景" {
		t.Fatalf("gallery title/category %+v", byPath["风景/山水集"])
	}
	// Gallery detail returns descendant images; meta tags list all folders
	// and gallery is the direct parent folder.
	rec := get(t, h, "/api/gallery/"+byPath["风景"].ID)
	var detail map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["image_count"].(float64) != 3 || len(detail["images"].([]any)) != 3 {
		t.Fatalf("gallery detail %+v", detail)
	}
	var a *Image
	for _, img := range srv.store.Images() {
		if strings.HasSuffix(img.RelPath, "a.png") {
			a = img
		}
	}
	rec = get(t, h, "/api/image/"+a.ID+"/meta")
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	tags, _ := meta["tags"].([]any)
	gallery, _ := meta["gallery"].(map[string]any)
	if len(tags) != 3 || tags[0] != "风景" || tags[1] != "山水集" || tags[2] != "山" ||
		gallery["title"] != "山" || gallery["path"] != "风景/山水集/山" {
		t.Fatalf("meta %+v", meta)
	}
}

func TestFolderTagDedup(t *testing.T) {
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "美女", "美女", "写真", "a.png"), 40, 20)
	writePNG(t, filepath.Join(dir, "美女", "b.png"), 20, 40)
	store := NewStore(dir)
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	for _, img := range store.Images() {
		if strings.HasSuffix(img.RelPath, "a.png") &&
			strings.Join(img.Tags, "/") != "美女/写真" {
			t.Fatalf("dedup tags %v", img.Tags)
		}
	}
	for _, tc := range store.TagCounts() {
		if tc.Name == "美女" && tc.Count != 2 {
			t.Fatalf("美女 tag count %d want 2", tc.Count)
		}
	}
	// Repeated folder names at different paths are distinct galleries.
	paths := map[string]int{}
	for _, g := range store.Galleries() {
		paths[g.Path] = g.ImageCount
	}
	if paths["美女"] != 2 || paths["美女/美女"] != 1 || paths["美女/美女/写真"] != 1 {
		t.Fatalf("gallery paths %v", paths)
	}
}
