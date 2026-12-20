package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newAdminTestServer builds a server with an empty data dir (no admin
// account yet) and a small local picture library.
func newAdminTestServer(t *testing.T) (*server, http.Handler, string, string) {
	t.Helper()
	picDir := t.TempDir()
	writePNG(t, filepath.Join(picDir, "beauty", "a.png"), 100, 50)
	dataDir := t.TempDir()
	store := NewStore(picDir)
	if err := store.Scan(); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, siteName: "测试站", dataDir: dataDir}
	return srv, srv.routes(newRateLimiter(1000, time.Minute)), picDir, dataDir
}

func adminReq(t *testing.T, h http.Handler, method, path, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("X-Picapi-Admin", "1")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func registerAdmin(t *testing.T, h http.Handler) []*http.Cookie {
	t.Helper()
	rec := adminReq(t, h, "POST", "/admin/api/register",
		`{"username":"lang","password":"secret123"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	return rec.Result().Cookies()
}

func siteConfigNeedsSetup(t *testing.T, h http.Handler) bool {
	t.Helper()
	rec := adminReq(t, h, "GET", "/api/site-config", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("site-config: %d %s", rec.Code, rec.Body)
	}
	var cfg struct {
		NeedsSetup *bool `json:"needs_setup"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.NeedsSetup == nil {
		t.Fatalf("site-config missing needs_setup: %s", rec.Body)
	}
	return *cfg.NeedsSetup
}

func TestFirstRunRegisterThenLogin(t *testing.T) {
	_, h, _, dataDir := newAdminTestServer(t)

	// Homepage prompts first-run registration; site-config says so too.
	if !siteConfigNeedsSetup(t, h) {
		t.Fatal("needs_setup before registration = false, want true")
	}
	rec := adminReq(t, h, "GET", "/", "", nil)
	if rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `id="setupBanner"`) ||
		!strings.Contains(rec.Body.String(), "首次部署：请先注册管理员账号") ||
		!strings.Contains(rec.Body.String(), `href="/admin/register"`) ||
		!strings.Contains(rec.Body.String(), "cfg.needs_setup") {
		t.Fatalf("homepage setup banner missing: %d", rec.Code)
	}

	// /admin redirects to registration before initialization.
	rec = adminReq(t, h, "GET", "/admin", "", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/admin/register" {
		t.Fatalf("GET /admin before init: %d loc=%s", rec.Code, rec.Header().Get("Location"))
	}
	// Settings API is gated.
	rec = adminReq(t, h, "GET", "/admin/api/settings", "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("settings before init: %d", rec.Code)
	}

	cookies := registerAdmin(t, h)
	if len(cookies) == 0 {
		t.Fatal("register did not set session cookie")
	}
	// Banner condition clears once registered.
	if siteConfigNeedsSetup(t, h) {
		t.Fatal("needs_setup after registration = true, want false")
	}

	// Hash stored, plaintext nowhere in admin.json, mode 0600.
	raw, err := os.ReadFile(filepath.Join(dataDir, "admin.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret123") {
		t.Fatal("admin.json contains plaintext password")
	}
	info, _ := os.Stat(filepath.Join(dataDir, "admin.json"))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("admin.json mode %v, want 0600", info.Mode().Perm())
	}

	// Registration is closed now.
	rec = adminReq(t, h, "POST", "/admin/api/register",
		`{"username":"other","password":"secret456"}`, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "已初始化") {
		t.Fatalf("second register: %d %s", rec.Code, rec.Body)
	}
	// Register page redirects back to /admin.
	rec = adminReq(t, h, "GET", "/admin/register", "", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/admin" {
		t.Fatalf("GET /admin/register after init: %d loc=%s", rec.Code, rec.Header().Get("Location"))
	}

	// Wrong password rejected, right password logs in.
	rec = adminReq(t, h, "POST", "/admin/api/login",
		`{"username":"lang","password":"wrong-pass"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login wrong password: %d", rec.Code)
	}
	rec = adminReq(t, h, "POST", "/admin/api/login",
		`{"username":"lang","password":"secret123"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	// Unauthenticated settings access is rejected.
	rec = adminReq(t, h, "GET", "/admin/api/settings", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("settings without login: %d", rec.Code)
	}
	// Authenticated session from registration works.
	rec = adminReq(t, h, "GET", "/admin/api/settings", "", cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings with session: %d %s", rec.Code, rec.Body)
	}
}

func TestAdminSaveSettingsRescansAndPersists(t *testing.T) {
	srv, h, _, dataDir := newAdminTestServer(t)
	cookies := registerAdmin(t, h)

	// New library with a different folder tag.
	newDir := t.TempDir()
	writePNG(t, filepath.Join(newDir, "scenery", "b.png"), 80, 40)
	writePNG(t, filepath.Join(newDir, "scenery", "c.png"), 80, 40)

	body, _ := json.Marshal(map[string]any{
		"pic_dir": newDir, "openlist_url": "", "openlist_dir": "/",
		"site_name": "新站名", "announcement": "公告一", "auto_crop": true,
		"rate_limit": "50/60", "rescan_sec": 30,
		"openlist_token": "tok-123",
	})
	rec := adminReq(t, h, "POST", "/admin/api/settings", string(body), cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "tok-123") {
		t.Fatal("save response echoes token")
	}
	// Index rescanned immediately: 2 scenery images, no beauty.
	if imgs := srv.store.Images(); len(imgs) != 2 {
		t.Fatalf("after save images=%d, want 2", len(imgs))
	}
	if tags := srv.store.TagCounts(); len(tags) != 1 || tags[0].Name != "scenery" {
		t.Fatalf("after save tags=%v", tags)
	}
	if srv.siteNameValue() != "新站名" || !srv.autoCropValue() {
		t.Fatal("site name / auto_crop not applied")
	}
	// settings.json persisted 0600 and wins over env on resolve.
	info, err := os.Stat(filepath.Join(dataDir, "settings.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("settings.json mode: %v %v", info, err)
	}
	stored, err := loadStoredSettings(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	env := effectiveSettings{PicDir: "/env/path", SiteName: "env站", RescanSec: 60, RateLimit: "100/300"}
	// Legacy pic_dir=/photos falls back to /picapi when /photos is gone,
	// and legacy openlist username/password fields are ignored.
	if _, err := os.Stat("/photos"); os.IsNotExist(err) {
		legacy := "/photos"
		got := resolveSettings(env, storedSettings{PicDir: &legacy})
		if got.PicDir != "/picapi" {
			t.Fatalf("legacy /photos fallback: %q", got.PicDir)
		}
	}
	resolved := resolveSettings(env, stored)
	if resolved.PicDir != newDir || resolved.SiteName != "新站名" || resolved.OpenListToken != "tok-123" {
		t.Fatalf("stored settings should win over env: %+v", resolved)
	}
	// GET settings shows token only as set-flag.
	rec = adminReq(t, h, "GET", "/admin/api/settings", "", cookies)
	if strings.Contains(rec.Body.String(), "tok-123") ||
		!strings.Contains(rec.Body.String(), `"openlist_token_set":true`) {
		t.Fatalf("get settings secret handling: %s", rec.Body)
	}
	// Saving again with empty token keeps the stored one.
	body, _ = json.Marshal(map[string]any{
		"pic_dir": newDir, "openlist_dir": "/", "site_name": "新站名",
		"rate_limit": "50/60", "rescan_sec": 30,
	})
	rec = adminReq(t, h, "POST", "/admin/api/settings", string(body), cookies)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-save: %d %s", rec.Code, rec.Body)
	}
	if got := srv.currentSettings().OpenListToken; got != "tok-123" {
		t.Fatalf("empty token should keep existing, got %q", got)
	}
	// Invalid local path rejected.
	body, _ = json.Marshal(map[string]any{
		"pic_dir": filepath.Join(newDir, "不存在"), "openlist_dir": "/",
		"rate_limit": "50/60", "rescan_sec": 30,
	})
	rec = adminReq(t, h, "POST", "/admin/api/settings", string(body), cookies)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid pic_dir: %d %s", rec.Code, rec.Body)
	}
}

func TestAdminBrowseLocalTraversal(t *testing.T) {
	srv, h, picDir, _ := newAdminTestServer(t)
	cookies := registerAdmin(t, h)
	// Restrict browse root to the picture dir's parent.
	root := filepath.Dir(picDir)
	srv.admin().browseRoot = root

	rec := adminReq(t, h, "GET", "/admin/api/browse-local?path="+picDir, "", cookies)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "beauty") {
		t.Fatalf("browse pic dir: %d %s", rec.Code, rec.Body)
	}
	// Traversal above the root is rejected.
	rec = adminReq(t, h, "GET", "/admin/api/browse-local?path="+filepath.Join(root, ".."), "", cookies)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("browse traversal: %d %s", rec.Code, rec.Body)
	}
	rec = adminReq(t, h, "GET", "/admin/api/browse-local?path=/etc", "", cookies)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("browse /etc outside root: %d %s", rec.Code, rec.Body)
	}
	// Unauthenticated browse is rejected.
	rec = adminReq(t, h, "GET", "/admin/api/browse-local?path="+picDir, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("browse without login: %d", rec.Code)
	}
}

func TestAdminRecoveryPassword(t *testing.T) {
	srv, h, _, _ := newAdminTestServer(t)
	cookies := registerAdmin(t, h)
	_ = cookies
	srv.admin().recoveryPass = "recovery-pass"
	// Recovery login works with any username, then password can be reset.
	rec := adminReq(t, h, "POST", "/admin/api/login",
		`{"username":"anyone","password":"recovery-pass"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery login: %d %s", rec.Code, rec.Body)
	}
	rec = adminReq(t, h, "POST", "/admin/api/reset-password",
		`{"password":"newpass123"}`, rec.Result().Cookies())
	if rec.Code != http.StatusOK {
		t.Fatalf("reset password: %d %s", rec.Code, rec.Body)
	}
	rec = adminReq(t, h, "POST", "/admin/api/login",
		`{"username":"lang","password":"newpass123"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login with reset password: %d", rec.Code)
	}
}

func TestAdminCSRFHeaderRequired(t *testing.T) {
	_, h, _, _ := newAdminTestServer(t)
	r := httptest.NewRequest("POST", "/admin/api/register",
		strings.NewReader(`{"username":"lang","password":"secret123"}`))
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("register without CSRF header: %d", rec.Code)
	}
}
