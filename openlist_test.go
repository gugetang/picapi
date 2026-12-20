package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mockOpenList is a minimal in-memory OpenList API: token auth, paginated
// fs/list (capped at 2 entries per page to force pagination), fs/get
// returning a signed raw_url, and the raw file itself.
type mockOpenList struct {
	dirs     map[string][]olEntry
	failRoot atomic.Bool
	getCount atomic.Int32
	base     string
}

func dirEntry(name string) olEntry  { return olEntry{Name: name, IsDir: true, Modified: time.Now()} }
func fileEntry(name string) olEntry { return olEntry{Name: name, Size: 8, Modified: time.Now()} }

func newMockOpenList(t *testing.T) (*mockOpenList, *httptest.Server) {
	t.Helper()
	m := &mockOpenList{dirs: map[string][]olEntry{
		"/Images": {
			dirEntry("风景"), dirEntry("人物"), dirEntry("加密"),
			dirEntry(".hidden"), fileEntry("root.jpg"),
		},
		"/Images/风景":        {dirEntry("山水集"), fileEntry(".hidden.jpg"), fileEntry("readme.txt")},
		"/Images/风景/山水集":    {dirEntry("山"), dirEntry("水")},
		"/Images/风景/山水集/山":  {fileEntry("c1.jpg"), fileEntry("c2.jpg"), fileEntry("c3.jpg"), fileEntry("c4.jpg"), fileEntry("c5.jpg")},
		"/Images/风景/山水集/水":  {fileEntry("c6.jpg")},
		"/Images/人物":        {dirEntry("写真集")},
		"/Images/人物/写真集":    {dirEntry("户外")},
		"/Images/人物/写真集/户外": {fileEntry("c7.jpg")},
		"/Images/.hidden":   {fileEntry("secret.jpg")},
		"/Images/加密":        {fileEntry("locked.jpg")},
	}}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, code int, msg string, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "data": data})
	}
	authed := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "tok123" {
			write(w, 401, "unauthorized", nil)
			return false
		}
		return true
	}
	mux.HandleFunc("POST /api/fs/list", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var body struct {
			Path    string `json:"path"`
			Page    int    `json:"page"`
			PerPage int    `json:"per_page"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Path == "/Images" && m.failRoot.Load() {
			write(w, 500, "boom", nil)
			return
		}
		if body.Path == "/Images/加密" {
			write(w, 403, "password is incorrect", nil)
			return
		}
		entries, ok := m.dirs[body.Path]
		if !ok {
			write(w, 404, "not found", nil)
			return
		}
		per := body.PerPage
		if per > 2 {
			per = 2 // force pagination
		}
		start := (body.Page - 1) * per
		if start > len(entries) {
			start = len(entries)
		}
		end := start + per
		if end > len(entries) {
			end = len(entries)
		}
		write(w, 200, "success", map[string]any{
			"content": entries[start:end], "total": len(entries),
		})
	})
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var body struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.getCount.Add(1)
		write(w, 200, "success", map[string]any{
			"raw_url": m.base + "/raw" + body.Path + "?sign=abc:9999999999",
		})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("JPEGDATA"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	m.base = srv.URL
	return m, srv
}

func cloudServer(t *testing.T) (*mockOpenList, *server, http.Handler) {
	t.Helper()
	mock, olSrv := newMockOpenList(t)
	// Local source with a top folder that also exists in the cloud.
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "风景", "本地集", "x.png"), 40, 20)
	writePNG(t, filepath.Join(dir, "本地类", "集", "y.png"), 20, 40)

	client := newOpenListClient(openListConfig{
		BaseURL: olSrv.URL, Token: "tok123", Dir: "/Images",
	})
	store := NewStore(dir)
	store.openlist = client
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, openlist: client, siteName: "测试站", dataDir: t.TempDir()}
	return mock, srv, srv.routes(newRateLimiter(1000, time.Minute))
}

func TestOpenListScanMerge(t *testing.T) {
	mock, srv, _ := cloudServer(t)
	images, _, categories, _ := srv.store.Counts()
	// Cloud: 5 （山， paginated) + 1 （水） + 1 （人物） + 1 (root) = 8.
	// Hidden, non-image and password-protected entries are skipped.
	// Local: 2. Total 10.
	if images != 10 {
		t.Fatalf("images=%d want 10", images)
	}
	_ = mock
	cats := map[string]int{}
	var cloudImg *Image
	for _, img := range srv.store.Images() {
		cats[img.Category]++
		if img.Source == "openlist" && strings.HasSuffix(img.RemotePath, "c1.jpg") {
			cloudImg = img
		}
		if strings.Contains(img.RelPath, "secret") || strings.Contains(img.RelPath, "locked") {
			t.Fatalf("skipped entry was indexed: %+v", img)
		}
	}
	// Folder tags merge across sources: local 风景 (1) + cloud 风景 (6).
	if cats["风景"] != 7 || cats["人物"] != 1 || cats["默认"] != 1 || cats["本地类"] != 1 || categories != 4 {
		t.Fatalf("categories %v (total %d)", cats, categories)
	}
	if cloudImg == nil {
		t.Fatal("cloud image c1.jpg not indexed")
	}
	if cloudImg.Orientation != "unknown" || cloudImg.Width != 0 ||
		strings.Join(cloudImg.Tags, "/") != "风景/山水集/山" ||
		cloudImg.GalleryName != "山" || cloudImg.GalleryPath != "风景/山水集/山" {
		t.Fatalf("cloud meta %+v", cloudImg)
	}
}

func TestOpenListServeRedirectAndProxy(t *testing.T) {
	mock, srv, h := cloudServer(t)
	var id string
	for _, img := range srv.store.Images() {
		if img.Source == "openlist" && strings.HasSuffix(img.RemotePath, "c1.jpg") {
			id = img.ID
		}
	}
	// Default: proxy-streamed through this server (cloud CDNs may 403
	// a browser following a 302 to the signed URL).
	rec := get(t, h, "/api/image/"+id)
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" ||
		rec.Header().Get("Content-Type") != "image/jpeg" ||
		rec.Header().Get("Location") != "" {
		t.Fatalf("default cloud status %d type %s body %q loc %q",
			rec.Code, rec.Header().Get("Content-Type"), rec.Body.String(),
			rec.Header().Get("Location"))
	}
	// Second request reuses the cached raw_url.
	_ = get(t, h, "/api/image/"+id)
	if mock.getCount.Load() != 1 {
		t.Fatalf("fs/get called %d times, want 1 (cached)", mock.getCount.Load())
	}
	// ?proxy=1 stays as an explicit-proxy compatibility parameter.
	rec = get(t, h, "/api/image/"+id+"?proxy=1")
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" {
		t.Fatalf("proxy status %d body %q", rec.Code, rec.Body.String())
	}
	// ?redirect=1 opts into the 302 direct link.
	rec = get(t, h, "/api/image/"+id+"?redirect=1")
	if rec.Code != http.StatusFound {
		t.Fatalf("redirect=1 status %d want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "/raw/Images/") || !strings.Contains(loc, "sign=") {
		t.Fatalf("redirect location %q", loc)
	}
	// Admin switch on: default becomes 302, ?proxy=1 still proxies.
	srv.cfgMu.Lock()
	srv.cfgSet = true
	srv.cfg.OpenListRedirect = true
	srv.cfgMu.Unlock()
	if rec := get(t, h, "/api/image/"+id); rec.Code != http.StatusFound {
		t.Fatalf("switch-on default status %d want 302", rec.Code)
	}
	if rec := get(t, h, "/api/image/"+id+"?proxy=1"); rec.Code != 200 {
		t.Fatalf("switch-on proxy=1 status %d want 200", rec.Code)
	}
	srv.cfgMu.Lock()
	srv.cfg.OpenListRedirect = false
	srv.cfgMu.Unlock()
	rec = get(t, h, "/api/image/"+id+"/meta")
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["source"] != "openlist" || meta["orientation"] != "unknown" {
		t.Fatalf("meta %+v", meta)
	}
	// Random by merged top-folder category and by middle folder tag.
	rec = get(t, h, "/api/random?category=风景&format=json")
	if rec.Code != 200 {
		t.Fatalf("random merged category status %d", rec.Code)
	}
	if rec = get(t, h, "/api/random?tag=山水集&format=json"); rec.Code != 200 {
		t.Fatalf("random middle folder tag status %d", rec.Code)
	}
}

func TestOpenListFailureKeepsIndex(t *testing.T) {
	mock, srv, _ := cloudServer(t)
	before, _, _, _ := srv.store.Counts()
	mock.failRoot.Store(true)
	if err := srv.store.Scan(); err == nil {
		t.Fatal("expected scan error when the API fails")
	}
	after, _, _, _ := srv.store.Counts()
	if after != before {
		t.Fatalf("index changed on API failure: %d -> %d", before, after)
	}
	// Recovery: next successful scan replaces the cloud index again.
	mock.failRoot.Store(false)
	if err := srv.store.Scan(); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := srv.store.Counts(); n != before {
		t.Fatalf("images after recovery %d want %d", n, before)
	}
}

func TestOpenListTokenAuth(t *testing.T) {
	_, olSrv := newMockOpenList(t)
	client := newOpenListClient(openListConfig{
		BaseURL: olSrv.URL, Token: "tok123", Dir: "/Images/人物",
	})
	store := NewStore("") // cloud-only
	store.openlist = client
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	images, _, _, _ := store.Counts()
	if images != 1 {
		t.Fatalf("cloud-only images=%d want 1", images)
	}
	img := store.Images()[0]
	// Relative to OPENLIST_DIR: both folders are tags, 写真集 is the
	// top-level category, 户外 the direct parent gallery.
	if img.Category != "写真集" || img.GalleryName != "户外" ||
		strings.Join(img.Tags, "/") != "写真集/户外" {
		t.Fatalf("relative mapping %s/%s tags %v", img.Category, img.GalleryName, img.Tags)
	}
}

// TestCloudProxy403RetryRefreshesRawURL: the first signed URL is
// rejected upstream with 403 (stale signature); the proxy must refresh
// raw_url once (bypassing the cache) and succeed, sending the
// Python-urllib UA with no Referer and Accept-Encoding: identity
// (the 115 CDN 403s gzip requests, which Go sends by default),
// and forwarding Range.
func TestCloudProxy403RetryRefreshesRawURL(t *testing.T) {
	var base string
	var getCount, rawOld, rawNew atomic.Int32
	var mu sync.Mutex
	var seenUA, seenReferer, seenRange, seenAcceptEncoding, seenProto string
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
		write(w, map[string]any{"total": 1, "content": []olEntry{fileEntry("a.jpg")}})
	})
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		n := getCount.Add(1)
		sign := "old"
		if n > 1 {
			sign = "new"
		}
		write(w, map[string]any{"raw_url": base + "/raw/a.jpg?sign=" + sign})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenUA = r.Header.Get("User-Agent")
		seenReferer = r.Header.Get("Referer")
		seenRange = r.Header.Get("Range")
		seenAcceptEncoding = r.Header.Get("Accept-Encoding")
		seenProto = r.Proto
		mu.Unlock()
		if r.URL.Query().Get("sign") != "new" {
			rawOld.Add(1)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		rawNew.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "a.jpg", time.Unix(1700000000, 0),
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
	h := srv.routes(newRateLimiter(1000, time.Minute))
	id := store.Images()[0].ID

	// Full proxy fetch: 403 on the cached/first URL, refresh, succeed.
	rec := get(t, h, "/api/beauty")
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" {
		t.Fatalf("tag suffix proxy status %d body %q", rec.Code, rec.Body.String())
	}
	if getCount.Load() != 2 || rawOld.Load() != 1 || rawNew.Load() != 1 {
		t.Fatalf("fs/get=%d rawOld=%d rawNew=%d, want 2/1/1",
			getCount.Load(), rawOld.Load(), rawNew.Load())
	}
	mu.Lock()
	ua, referer, acceptEncoding, proto := seenUA, seenReferer, seenAcceptEncoding, seenProto
	mu.Unlock()
	if ua != "Python-urllib/3.13" || referer != "" || acceptEncoding != "identity" || proto != "HTTP/1.1" {
		t.Fatalf("upstream UA=%q Referer=%q Accept-Encoding=%q Proto=%q, want Python-urllib/3.13, no Referer, identity, HTTP/1.1",
			ua, referer, acceptEncoding, proto)
	}

	// The full fetch above populated the local disk cache, so a Range
	// request is now served locally (206 + Content-Range) without
	// another upstream fetch. Upstream Range forwarding itself is
	// covered by TestCloudProxy403FallsBackToDownloadProxyAndCaches.
	req := httptest.NewRequest(http.MethodGet, "/api/image/"+id, nil)
	req.Header.Set("Range", "bytes=0-3")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "JPEG" ||
		!strings.HasPrefix(rec.Header().Get("Content-Range"), "bytes 0-3/") {
		t.Fatalf("range status %d body %q cr %q",
			rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}
	if rec.Header().Get("X-Cache") != "hit" {
		t.Fatalf("range X-Cache %q, want hit", rec.Header().Get("X-Cache"))
	}
	mu.Lock()
	rng := seenRange
	mu.Unlock()
	if rng != "" {
		t.Fatalf("upstream saw Range %q, want none (served from cache)", rng)
	}
	if rawNew.Load() != 1 {
		t.Fatalf("rawNew=%d, want 1 (no second upstream fetch)", rawNew.Load())
	}
	// The refreshed URL is cached now: no more fs/get calls.
	if getCount.Load() != 2 {
		t.Fatalf("fs/get=%d want 2 (refreshed URL cached)", getCount.Load())
	}
}

func TestRawTransportForcesHTTP1(t *testing.T) {
	c := newOpenListClient(openListConfig{BaseURL: "https://pan.example.com", Token: "t"})
	tr, ok := c.rawHTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("rawHTTP transport type %T, want *http.Transport", c.rawHTTP.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 must be false")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %v, want non-nil empty map (HTTP/2 disabled)", tr.TLSNextProto)
	}
	// Clone() of DefaultTransport carries NextProtos with "h2";
	// ALPN must be pinned to http/1.1 or the /d proxy can still
	// negotiate HTTP/2 and answer with frames Go rejects.
	if tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig must be set with NextProtos http/1.1")
	}
	if got := tr.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("NextProtos = %v, want [http/1.1] only", got)
	}
	if tr.TLSClientConfig.RootCAs != nil {
		t.Fatal("RootCAs must stay nil so system roots are used")
	}
	if !tr.DisableCompression {
		t.Fatal("DisableCompression must stay true")
	}
}

// TestCloudProxy403FallsBackToDownloadProxyAndCaches: the raw_url
// signature is bound to the IP that obtained it, so fetching it from
// this server gets 403 invalid signature. fetchRaw must fall back to
// OpenList's /d<path>?sign=<sign> proxy (segment-escaped path, Range
// forwarded, identity + Python-urllib UA over HTTP/1.1), and after that
// success go straight to /d without another doomed raw_url attempt.
// Redirect mode (rawURL) still returns the raw_url unchanged.
func TestCloudProxy403FallsBackToDownloadProxyAndCaches(t *testing.T) {
	var base string
	var getCount, rawCount, dCount atomic.Int32
	var mu sync.Mutex
	var dURI, dPath, dSign, dUA, dReferer, dRange, dAcceptEncoding, dProto string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/fs/get", func(w http.ResponseWriter, r *http.Request) {
		getCount.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200, "message": "ok",
			"data": map[string]any{
				"raw_url": base + "/raw/a.jpg?t=1&k=secret",
				"sign":    "sig+value:9999999999",
			},
		})
	})
	mux.HandleFunc("GET /raw/", func(w http.ResponseWriter, r *http.Request) {
		rawCount.Add(1)
		http.Error(w, "invalid signature", http.StatusForbidden)
	})
	mux.HandleFunc("GET /d/", func(w http.ResponseWriter, r *http.Request) {
		dCount.Add(1)
		mu.Lock()
		dURI = r.RequestURI
		dPath = r.URL.Path
		dSign = r.URL.Query().Get("sign")
		dUA = r.Header.Get("User-Agent")
		dReferer = r.Header.Get("Referer")
		dRange = r.Header.Get("Range")
		dAcceptEncoding = r.Header.Get("Accept-Encoding")
		dProto = r.Proto
		mu.Unlock()
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "a.jpg", time.Unix(1700000000, 0),
			strings.NewReader("JPEGDATA"))
	})
	olSrv := httptest.NewServer(mux)
	t.Cleanup(olSrv.Close)
	base = olSrv.URL

	client := newOpenListClient(openListConfig{BaseURL: olSrv.URL, Token: "tok", Dir: "/Images"})
	ctx := context.Background()
	remotePath := "/Images/beauty 写真/a #1.jpg"

	// First fetch: raw_url 403 -> /d proxy, Range forwarded (206).
	resp, err := client.fetchRaw(ctx, remotePath, "bytes=0-3")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "JPEG" {
		t.Fatalf("fallback status %d body %q, want 206 JPEG", resp.StatusCode, body)
	}
	if getCount.Load() != 1 || rawCount.Load() != 1 || dCount.Load() != 1 {
		t.Fatalf("fs/get=%d raw=%d /d=%d, want 1/1/1",
			getCount.Load(), rawCount.Load(), dCount.Load())
	}
	mu.Lock()
	uri, p, sign, ua, referer, rng, ae, proto :=
		dURI, dPath, dSign, dUA, dReferer, dRange, dAcceptEncoding, dProto
	mu.Unlock()
	if p != "/d/Images/beauty 写真/a #1.jpg" {
		t.Fatalf("/d decoded path %q", p)
	}
	if !strings.HasPrefix(uri, "/d/Images/beauty%20%E5%86%99%E7%9C%9F/a%20%231.jpg?sign=") {
		t.Fatalf("/d request URI %q, want segment-escaped path", uri)
	}
	if sign != "sig+value:9999999999" {
		t.Fatalf("/d sign %q", sign)
	}
	if ua != "Python-urllib/3.13" || referer != "" || ae != "identity" ||
		proto != "HTTP/1.1" || rng != "bytes=0-3" {
		t.Fatalf("/d UA=%q Referer=%q Accept-Encoding=%q Proto=%q Range=%q",
			ua, referer, ae, proto, rng)
	}

	// Second fetch: cached useProxy mark -> straight to /d, no raw
	// attempt and no extra fs/get.
	resp, err = client.fetchRaw(ctx, remotePath, "")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "JPEGDATA" {
		t.Fatalf("cached /d status %d body %q, want 200 JPEGDATA", resp.StatusCode, body)
	}
	if getCount.Load() != 1 || rawCount.Load() != 1 || dCount.Load() != 2 {
		t.Fatalf("after cache fs/get=%d raw=%d /d=%d, want 1/1/2",
			getCount.Load(), rawCount.Load(), dCount.Load())
	}

	// Redirect mode is unchanged: rawURL still returns the raw_url.
	raw, err := client.rawURL(ctx, remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if raw != base+"/raw/a.jpg?t=1&k=secret" {
		t.Fatalf("rawURL %q, want unchanged raw_url", raw)
	}
	if getCount.Load() != 1 || rawCount.Load() != 1 || dCount.Load() != 2 {
		t.Fatalf("rawURL touched network: fs/get=%d raw=%d /d=%d, want 1/1/2",
			getCount.Load(), rawCount.Load(), dCount.Load())
	}
}

// TestRedactedErrStripsSignedQuery: cloud fetch error logs must not
// carry the signed URL's query (sign/token) — only op, host/path and
// the inner error type/message.
func TestRedactedErrStripsSignedQuery(t *testing.T) {
	err := &url.Error{
		Op:  "Get",
		URL: "https://pan.example.com/d/Images/a.jpg?sign=SECRET:9999999999",
		Err: errors.New("malformed HTTP response"),
	}
	got := redactedErr(err)
	if strings.Contains(got, "SECRET") || strings.Contains(got, "sign=") {
		t.Fatalf("redactedErr leaked query: %q", got)
	}
	if !strings.Contains(got, "https://pan.example.com/d/Images/a.jpg") ||
		!strings.Contains(got, "malformed HTTP response") {
		t.Fatalf("redactedErr lost context: %q", got)
	}
	got = redactedErr(errors.New("fetch https://x.example/a?sign=SECRET failed"))
	if strings.Contains(got, "SECRET") {
		t.Fatalf("redactedErr leaked query in plain error: %q", got)
	}
}
