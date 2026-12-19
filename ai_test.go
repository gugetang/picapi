package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// aiTestServer builds a server over a small local library with the AI
// tag cache enabled and the given AI settings resolved as cfg.
func aiTestServer(t *testing.T, cfg effectiveSettings) (*server, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	writePNG(t, filepath.Join(dir, "风景", "a.png"), 800, 400) // landscape, shrinks to 512
	writePNG(t, filepath.Join(dir, "人物", "b.png"), 200, 400) // portrait
	dataDir := t.TempDir()
	store := NewStore(dir)
	if err := store.enableAITags(dataDir); err != nil {
		t.Fatal(err)
	}
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	cfg.PicDir = dir
	cfg.SiteName = "测试站"
	cfg.RateLimit = "1000/60"
	cfg.RescanSec = 60
	cfg.OpenListDir = "/"
	cfg.normalize()
	srv := &server{store: store, dataDir: dataDir, cfg: cfg, cfgSet: true}
	return srv, srv.routes(newRateLimiter(1000, time.Minute)), dataDir
}

type mockAI struct {
	mu      sync.Mutex
	calls   int32
	headers []http.Header
	bodies  []map[string]any
	fail    atomic.Bool
	reply   string // model text reply
}

func (m *mockAI) handler(provider string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&m.calls, 1)
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		m.mu.Lock()
		m.headers = append(m.headers, r.Header.Clone())
		m.bodies = append(m.bodies, body)
		m.mu.Unlock()
		if m.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if provider == "anthropic" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": m.reply}},
			})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{"content": m.reply},
				}},
			})
		}
	}
}

func TestAITaggingOpenAI(t *testing.T) {
	mock := &mockAI{reply: "```json\n[\"美女\", \"写真\", \"户外\"]\n```"}
	ts := httptest.NewServer(mock.handler("openai"))
	defer ts.Close()

	srv, h, dataDir := aiTestServer(t, effectiveSettings{
		AIEnabled: true, AIProvider: "openai", AIBaseURL: ts.URL + "/v1",
		AIAPIKey: "sk-test", AIConcurrency: 2,
	})
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 2 {
		t.Fatalf("ai calls = %d, want 2 (one per image)", got)
	}
	// Request format: Bearer auth, default model, data-URI image, prompt
	// carries the preset tag table.
	mock.mu.Lock()
	hdr, body := mock.headers[0], mock.bodies[0]
	mock.mu.Unlock()
	if hdr.Get("Authorization") != "Bearer sk-test" {
		t.Fatalf("authorization = %q", hdr.Get("Authorization"))
	}
	if body["model"] != "gpt-4o-mini" {
		t.Fatalf("model = %v, want default gpt-4o-mini", body["model"])
	}
	raw, _ := json.Marshal(body)
	for _, want := range []string{"data:image/jpeg;base64,", "美女", "JSON"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("request body missing %q: %.300s", want, raw)
		}
	}

	// Tags merged into the index: /v1/tags counts them, /api/beauty hits,
	// meta carries ai_tags separately.
	rec := get(t, h, "/v1/tags")
	if !strings.Contains(rec.Body.String(), `"name":"美女"`) {
		t.Fatalf("/v1/tags missing AI tag: %s", rec.Body.String())
	}
	rec = get(t, h, "/api/beauty?format=json")
	if rec.Code != 200 {
		t.Fatalf("/api/beauty status %d body %s", rec.Code, rec.Body.String())
	}
	var meta map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	aiTags, _ := meta["ai_tags"].([]any)
	if len(aiTags) != 3 || aiTags[0] != "美女" {
		t.Fatalf("meta ai_tags = %v", meta["ai_tags"])
	}
	tags, _ := meta["tags"].([]any)
	found := false
	for _, tg := range tags {
		if tg == "美女" {
			found = true
		}
	}
	if !found {
		t.Fatalf("meta tags missing merged AI tag: %v", tags)
	}

	// Progress in site-config.
	rec = get(t, h, "/v1/site-config")
	var sc struct {
		AI map[string]any `json:"ai"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sc); err != nil {
		t.Fatal(err)
	}
	if sc.AI["tagged"] != float64(2) || sc.AI["pending"] != float64(0) ||
		sc.AI["provider"] != "openai" {
		t.Fatalf("site-config ai = %v", sc.AI)
	}

	// Cache: a second pass makes no new calls, and results persisted.
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 2 {
		t.Fatalf("ai calls after second pass = %d, want 2 (cached)", got)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "ai-tags.json")); err != nil {
		t.Fatalf("ai-tags.json not persisted: %v", err)
	}

	// Restart: a fresh store over the same data dir merges cached tags
	// on scan without any AI call.
	store2 := NewStore(srv.store.dir)
	if err := store2.enableAITags(dataDir); err != nil {
		t.Fatal(err)
	}
	if err := store2.Scan(); err != nil {
		t.Fatal(err)
	}
	for _, img := range store2.Images() {
		if len(img.AITags) != 3 {
			t.Fatalf("after restart %s ai_tags = %v", img.RelPath, img.AITags)
		}
	}
}

func TestAITaggingAnthropic(t *testing.T) {
	mock := &mockAI{reply: `["风景","天空"]`}
	var pathSeen atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathSeen.Store(r.URL.Path)
		mock.handler("anthropic")(w, r)
	}))
	defer ts.Close()

	srv, h, _ := aiTestServer(t, effectiveSettings{
		AIEnabled: true, AIProvider: "anthropic", AIBaseURL: ts.URL,
		AIAPIKey: "sk-ant-test", AIConcurrency: 1,
	})
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 2 {
		t.Fatalf("ai calls = %d, want 2", got)
	}
	if p := pathSeen.Load(); p != "/v1/messages" {
		t.Fatalf("anthropic path = %v, want /v1/messages", p)
	}
	mock.mu.Lock()
	hdr, body := mock.headers[0], mock.bodies[0]
	mock.mu.Unlock()
	if hdr.Get("x-api-key") != "sk-ant-test" ||
		hdr.Get("anthropic-version") != "2023-06-01" {
		t.Fatalf("anthropic headers = %v", hdr)
	}
	if body["model"] != "claude-haiku-4-5" {
		t.Fatalf("model = %v, want default claude-haiku-4-5", body["model"])
	}
	raw, _ := json.Marshal(body)
	for _, want := range []string{`"type":"base64"`, `"media_type":"image/jpeg"`, "风景"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("anthropic body missing %q: %.300s", want, raw)
		}
	}
	// AI tag 风景 merges with the folder tag of the same name (no dup),
	// and /api/sky hits via the AI tag.
	rec := get(t, h, "/api/sky?format=json")
	if rec.Code != 200 {
		t.Fatalf("/api/sky status %d body %s", rec.Code, rec.Body.String())
	}
	var meta map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &meta)
	if aiTags, _ := meta["ai_tags"].([]any); len(aiTags) != 2 {
		t.Fatalf("meta ai_tags = %v", meta["ai_tags"])
	}
}

func TestAIDisabledOrNoKey(t *testing.T) {
	mock := &mockAI{reply: `["风景"]`}
	ts := httptest.NewServer(mock.handler("openai"))
	defer ts.Close()
	for _, cfg := range []effectiveSettings{
		{AIEnabled: false, AIProvider: "openai", AIBaseURL: ts.URL, AIAPIKey: "k"},
		{AIEnabled: true, AIProvider: "openai", AIBaseURL: ts.URL, AIAPIKey: ""},
	} {
		srv, _, _ := aiTestServer(t, cfg)
		srv.kickAI()
		srv.waitAI()
	}
	if got := atomic.LoadInt32(&mock.calls); got != 0 {
		t.Fatalf("ai calls = %d, want 0 when disabled/keyless", got)
	}
}

func TestAIFailureRetryCap(t *testing.T) {
	old := aiRetryBackoff
	aiRetryBackoff = 0
	defer func() { aiRetryBackoff = old }()

	mock := &mockAI{reply: `["风景"]`}
	mock.fail.Store(true)
	ts := httptest.NewServer(mock.handler("openai"))
	defer ts.Close()

	srv, _, _ := aiTestServer(t, effectiveSettings{
		AIEnabled: true, AIProvider: "openai", AIBaseURL: ts.URL,
		AIAPIKey: "k", AIConcurrency: 2,
	})
	for i := 0; i < aiMaxAttempts; i++ {
		srv.kickAI()
		srv.waitAI()
	}
	// 2 images × 3 attempts, then capped: further passes call nothing.
	if got := atomic.LoadInt32(&mock.calls); got != 2*aiMaxAttempts {
		t.Fatalf("ai calls = %d, want %d", got, 2*aiMaxAttempts)
	}
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 2*aiMaxAttempts {
		t.Fatalf("ai calls after cap = %d, want %d", got, 2*aiMaxAttempts)
	}
	if p := srv.aiProgress(); p["failed"] != 2 || p["tagged"] != 0 {
		t.Fatalf("progress = %v", p)
	}
	// Recovery does not resurrect capped images (attempts exhausted).
	mock.fail.Store(false)
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 2*aiMaxAttempts {
		t.Fatalf("ai calls after recovery = %d, want capped %d", got, 2*aiMaxAttempts)
	}
}

func TestAIDailyLimit(t *testing.T) {
	mock := &mockAI{reply: `["风景"]`}
	ts := httptest.NewServer(mock.handler("openai"))
	defer ts.Close()

	srv, _, _ := aiTestServer(t, effectiveSettings{
		AIEnabled: true, AIProvider: "openai", AIBaseURL: ts.URL,
		AIAPIKey: "k", AIConcurrency: 1, AIDailyLimit: 1,
	})
	srv.kickAI()
	srv.waitAI()
	if got := atomic.LoadInt32(&mock.calls); got != 1 {
		t.Fatalf("ai calls = %d, want daily limit 1", got)
	}
	if p := srv.aiProgress(); p["tagged"] != 1 || p["today"] != 1 ||
		p["daily_limit"] != 1 {
		t.Fatalf("progress = %v", p)
	}
}

func TestParseAITags(t *testing.T) {
	cases := map[string][]string{
		`["美女","写真"]`:                       {"美女", "写真"},
		"```json\n[\"风景\"]\n```":            {"风景"},
		`结果：["天空", "海洋"] 以上`:                {"天空", "海洋"},
		"美女、写真，户外":                          {"美女", "写真", "户外"},
		`["美女","美女",""]`:                    {"美女"},
		"":                                  nil,
		`["a","b","c","d","e","f","g","h"]`: {"a", "b", "c", "d", "e", "f", "g"},
	}
	for in, want := range cases {
		got := parseAITags(in)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("parseAITags(%q) = %v, want %v", in, got, want)
		}
	}
}
