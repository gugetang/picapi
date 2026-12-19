package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	desktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/120 Safari/537.36"
	mobileUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1"
)

func getUA(t *testing.T, h http.Handler, path, ua string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("User-Agent", ua)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func namedMeta(t *testing.T, h http.Handler, path, ua string) map[string]any {
	t.Helper()
	rec := getUA(t, h, path, ua)
	if rec.Code != 200 {
		t.Fatalf("%s status %d body %s", path, rec.Code, rec.Body.String())
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatalf("%s json: %v", path, err)
	}
	return meta
}

func TestNamedSuffixCategoryAndTag(t *testing.T) {
	_, h := testServer(t)
	// 风景 top folder tag: landscape 山, portrait 水, square 夜景.
	meta := namedMeta(t, h, "/api/风景?format=json", desktopUA)
	if meta["category"] != "风景" || meta["orientation"] != "landscape" {
		t.Fatalf("desktop /api/风景 meta %+v", meta)
	}
	meta = namedMeta(t, h, "/api/风景?format=json", mobileUA)
	if meta["category"] != "风景" || meta["orientation"] != "portrait" {
		t.Fatalf("mobile /api/风景 meta %+v", meta)
	}
	// Percent-encoded suffix decodes the same.
	meta = namedMeta(t, h, "/api/%E9%A3%8E%E6%99%AF?format=json", desktopUA)
	if meta["category"] != "风景" {
		t.Fatalf("encoded /api/风景 meta %+v", meta)
	}
	// 山 is the deepest folder tag on the landscape image; meta lists
	// every folder on the path.
	meta = namedMeta(t, h, "/api/山?format=json", desktopUA)
	tags, _ := meta["tags"].([]any)
	if len(tags) != 3 || tags[2] != "山" || meta["orientation"] != "landscape" {
		t.Fatalf("/api/山 meta %+v", meta)
	}
	// A middle folder name hits too: 山水集 contains landscape 山 and
	// portrait 水, and adaptation picks by device.
	meta = namedMeta(t, h, "/api/山水集?format=json", desktopUA)
	if meta["orientation"] != "landscape" {
		t.Fatalf("desktop /api/山水集 meta %+v", meta)
	}
	meta = namedMeta(t, h, "/api/山水集?format=json", mobileUA)
	if meta["orientation"] != "portrait" {
		t.Fatalf("mobile /api/山水集 meta %+v", meta)
	}
	// Substring match: 风 -> 风景 folder tag.
	meta = namedMeta(t, h, "/api/风?format=json", desktopUA)
	if meta["category"] != "风景" {
		t.Fatalf("/api/风 meta %+v", meta)
	}
	// Stream form returns the image itself.
	rec := getUA(t, h, "/api/风景", desktopUA)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("/api/风景 stream status %d type %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestNamedSuffixRandomAdaptive(t *testing.T) {
	_, h := testServer(t)
	// Whole library: only one landscape image exists.
	meta := namedMeta(t, h, "/api/随机?format=json", desktopUA)
	if meta["orientation"] != "landscape" {
		t.Fatalf("desktop /api/随机 meta %+v", meta)
	}
	meta = namedMeta(t, h, "/api/随机?format=json", mobileUA)
	if meta["orientation"] != "portrait" {
		t.Fatalf("mobile /api/随机 meta %+v", meta)
	}
	// 人物 has only a portrait image: desktop UA falls back to any
	// orientation instead of 404.
	meta = namedMeta(t, h, "/api/人物?format=json", desktopUA)
	if meta["category"] != "人物" || meta["orientation"] != "portrait" {
		t.Fatalf("fallback /api/人物 meta %+v", meta)
	}
	// Explicit orientation overrides adaptation and does not fall back.
	meta = namedMeta(t, h, "/api/风景?orientation=portrait&format=json", desktopUA)
	if meta["orientation"] != "portrait" {
		t.Fatalf("override meta %+v", meta)
	}
	if rec := getUA(t, h, "/api/人物?orientation=landscape&format=json", mobileUA); rec.Code != 404 {
		t.Fatalf("explicit no-match status %d want 404", rec.Code)
	}
}

func TestNamedSuffixNotFound(t *testing.T) {
	_, h := testServer(t)
	rec := getUA(t, h, "/api/天空不存在?format=json", desktopUA)
	if rec.Code != 404 {
		t.Fatalf("status %d want 404 body %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Error    string `json:"error"`
		Examples struct {
			Categories []string `json:"categories"`
			Tags       []string `json:"tags"`
		} `json:"examples"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// Examples prefer English slugs: 风景 -> scenery, 山 -> mountain.
	if resp.Error == "" || !contains(resp.Examples.Categories, "scenery") ||
		!contains(resp.Examples.Tags, "mountain") {
		t.Fatalf("404 resp %+v", resp)
	}
	if strings.Contains(rec.Body.String(), "/tmp/") {
		t.Fatalf("404 leaks path: %s", rec.Body.String())
	}
}

func TestNamedSuffixRoutePriority(t *testing.T) {
	_, h := testServer(t)
	// Literal routes must keep winning over /api/{name}.
	meta := namedMeta(t, h, "/api/random?orientation=portrait&format=json", desktopUA)
	if meta["orientation"] != "portrait" {
		t.Fatalf("/api/random meta %+v", meta)
	}
	rec := getUA(t, h, "/api/categories", desktopUA)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "categories") {
		t.Fatalf("/api/categories status %d body %s", rec.Code, rec.Body.String())
	}
}
