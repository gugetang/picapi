package main

// Admin backend (/admin): first-run registration, login, runtime
// settings, and directory pickers for the local picture path and the
// OpenList cloud path.
//
// First deployment: with no admin account yet, /admin redirects to the
// registration page; the first visitor registers a username + password
// (PBKDF2-HMAC-SHA256 hash in DATA_DIR/admin.json, mode 0600), after
// which registration is closed and only login remains. The optional
// ADMIN_PASSWORD env var is a recovery override: when set, it can be
// used to log in (any username) and then reset the account password
// from the settings page. It is not required to enable the backend.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- admin account (DATA_DIR/admin.json) ----

type adminAccount struct {
	Username   string    `json:"username"`
	Salt       string    `json:"salt"` // base64
	Hash       string    `json:"hash"` // base64 PBKDF2-HMAC-SHA256
	Iterations int       `json:"iterations"`
	CreatedAt  time.Time `json:"created_at"`
}

const pbkdf2Iterations = 210000

func pbkdf2SHA256(password, salt []byte, iterations, keyLen int) []byte {
	hLen := sha256.Size
	numBlocks := (keyLen + hLen - 1) / hLen
	var dk []byte
	for block := 1; block <= numBlocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := mac.Sum(nil)
		t := make([]byte, len(u))
		copy(t, u)
		for i := 1; i < iterations; i++ {
			mac = hmac.New(sha256.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func newAdminAccount(username, password string) (*adminAccount, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	hash := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, 32)
	return &adminAccount{
		Username:   username,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Hash:       base64.StdEncoding.EncodeToString(hash),
		Iterations: pbkdf2Iterations,
		CreatedAt:  time.Now(),
	}, nil
}

func (a *adminAccount) checkPassword(password string) bool {
	salt, err := base64.StdEncoding.DecodeString(a.Salt)
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(a.Hash)
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, a.Iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func adminAccountPath(dataDir string) string {
	return filepath.Join(dataDir, "admin.json")
}

func loadAdminAccount(dataDir string) (*adminAccount, error) {
	data, err := os.ReadFile(adminAccountPath(dataDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var acc adminAccount
	if err := json.Unmarshal(data, &acc); err != nil {
		return nil, fmt.Errorf("admin.json: %w", err)
	}
	if acc.Username == "" || acc.Hash == "" {
		return nil, fmt.Errorf("admin.json: incomplete account")
	}
	return &acc, nil
}

func saveAdminAccount(dataDir string, acc *adminAccount) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(acc, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".admin-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, adminAccountPath(dataDir))
}

// ---- server-side admin state ----

type adminState struct {
	mu           sync.Mutex
	account      *adminAccount // nil until first registration
	recoveryPass string        // optional ADMIN_PASSWORD override
	browseRoot   string
	sessions     map[string]time.Time // token -> expiry
	loginLimiter *rateLimiter
	loaded       bool // account load attempted (lazy, for tests)
	loadErr      error
}

func (s *server) admin() *adminState {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	if s.adminSt == nil {
		s.adminSt = &adminState{
			recoveryPass: os.Getenv("ADMIN_PASSWORD"),
			browseRoot:   env("BROWSE_ROOT", "/"),
			sessions:     map[string]time.Time{},
			loginLimiter: newRateLimiter(10, 5*time.Minute),
		}
	}
	st := s.adminSt
	if !st.loaded {
		st.loaded = true
		acc, err := loadAdminAccount(s.dataDir)
		if err != nil {
			st.loadErr = err
			log.Printf("admin account: %v", err)
		}
		st.account = acc
	}
	return st
}

// initialized reports whether registration is closed (account exists).
func (st *adminState) initialized() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.account != nil
}

const adminCookie = "picapi_admin"
const adminSessionTTL = 7 * 24 * time.Hour

func (st *adminState) createSession(w http.ResponseWriter, r *http.Request) error {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	st.mu.Lock()
	// Opportunistic cleanup of expired sessions.
	now := time.Now()
	for k, exp := range st.sessions {
		if now.After(exp) {
			delete(st.sessions, k)
		}
	}
	st.sessions[token] = now.Add(adminSessionTTL)
	st.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(adminSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
	})
	return nil
}

func (st *adminState) authed(r *http.Request) bool {
	c, err := r.Cookie(adminCookie)
	if err != nil || c.Value == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	exp, ok := st.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(st.sessions, c.Value)
		return false
	}
	return true
}

func (st *adminState) dropSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(adminCookie); err == nil {
		st.mu.Lock()
		delete(st.sessions, c.Value)
		st.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name: adminCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// checkCSRF requires a custom header (set by the admin page's fetch
// calls) and, when Origin/Referer are present, a same-host match.
func checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Picapi-Admin") != "1" {
		writeErr(w, http.StatusForbidden, "csrf check failed")
		return false
	}
	for _, hdr := range []string{"Origin", "Referer"} {
		v := r.Header.Get(hdr)
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || u.Host != r.Host {
			writeErr(w, http.StatusForbidden, "csrf check failed")
			return false
		}
	}
	return true
}

// requireAdmin gates admin APIs. Uninitialized (no account yet) returns
// 409 with initialized=false so the page can switch to registration.
func (s *server) requireAdmin(w http.ResponseWriter, r *http.Request) (*adminState, bool) {
	st := s.admin()
	if !st.initialized() && st.recoveryPass == "" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "尚未初始化，请先注册管理员账号", "initialized": false,
		})
		return st, false
	}
	if !st.authed(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "未登录", "initialized": st.initialized(),
		})
		return st, false
	}
	return st, true
}

// ---- pages ----

// handleAdminPage serves /admin. Before first registration it redirects
// to /admin/register; the register page redirects back once initialized.
func (s *server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	st := s.admin()
	if !st.initialized() && st.recoveryPass == "" {
		http.Redirect(w, r, "/admin/register", http.StatusFound)
		return
	}
	s.serveWebPage(w, r, "admin.html")
}

func (s *server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	st := s.admin()
	if st.initialized() {
		http.Redirect(w, r, "/admin", http.StatusFound)
		return
	}
	s.serveWebPage(w, r, "admin.html")
}

// ---- auth APIs ----

type credentialsBody struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(out); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式无效")
		return false
	}
	return true
}

// handleAdminStatus tells the page which mode to show.
func (s *server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	st := s.admin()
	resp := map[string]any{
		"initialized": st.initialized(),
		"authed":      st.authed(r),
	}
	st.mu.Lock()
	if st.account != nil {
		resp["username"] = st.account.Username
	}
	st.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

// handleAdminRegister creates the first admin account. Once an account
// exists, registration is closed and this returns 已初始化.
func (s *server) handleAdminRegister(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	st := s.admin()
	var body credentialsBody
	if !decodeJSONBody(w, r, &body) {
		return
	}
	username := strings.TrimSpace(body.Username)
	if len(username) < 1 || len(username) > 64 {
		writeErr(w, http.StatusBadRequest, "用户名长度应在 1-64 之间")
		return
	}
	if len(body.Password) < 6 || len(body.Password) > 256 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	st.mu.Lock()
	if st.account != nil {
		st.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "已初始化，注册入口已关闭，请登录", "initialized": true,
		})
		return
	}
	acc, err := newAdminAccount(username, body.Password)
	if err != nil {
		st.mu.Unlock()
		writeErr(w, http.StatusInternalServerError, "注册失败")
		return
	}
	if err := saveAdminAccount(s.dataDir, acc); err != nil {
		st.mu.Unlock()
		log.Printf("admin register: save: %v", err)
		writeErr(w, http.StatusInternalServerError, "保存账号失败")
		return
	}
	st.account = acc
	st.mu.Unlock()
	log.Printf("admin account registered: %s", username)
	if err := st.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, "注册成功但创建会话失败，请登录")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": username})
}

// handleAdminLogin checks username+password against the registered
// account, or the optional ADMIN_PASSWORD recovery override (any
// username). Failed attempts are rate limited per IP.
func (s *server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	st := s.admin()
	if !st.initialized() && st.recoveryPass == "" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "尚未初始化，请先注册管理员账号", "initialized": false,
		})
		return
	}
	if ok, retry := st.loginLimiter.allow(clientIP(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "登录尝试太频繁，请稍后再试")
		return
	}
	var body credentialsBody
	if !decodeJSONBody(w, r, &body) {
		return
	}
	st.mu.Lock()
	acc := st.account
	st.mu.Unlock()
	ok := false
	if acc != nil && strings.TrimSpace(body.Username) == acc.Username && acc.checkPassword(body.Password) {
		ok = true
	}
	if !ok && st.recoveryPass != "" {
		got := sha256.Sum256([]byte(body.Password))
		want := sha256.Sum256([]byte(st.recoveryPass))
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			ok = true
			log.Printf("admin login via ADMIN_PASSWORD recovery from %s", clientIP(r))
		}
	}
	if !ok {
		writeErr(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	if err := st.createSession(w, r); err != nil {
		writeErr(w, http.StatusInternalServerError, "创建会话失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	s.admin().dropSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAdminResetPassword sets a new account password (also used after
// recovery login to overwrite a forgotten password). Username stays, or
// is set when no account exists yet (recovery-only deployment).
func (s *server) handleAdminResetPassword(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	st, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	var body credentialsBody
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if len(body.Password) < 6 || len(body.Password) > 256 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	username := strings.TrimSpace(body.Username)
	if st.account != nil {
		username = st.account.Username
	}
	if username == "" {
		username = "admin"
	}
	acc, err := newAdminAccount(username, body.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "重置失败")
		return
	}
	if err := saveAdminAccount(s.dataDir, acc); err != nil {
		log.Printf("admin reset password: save: %v", err)
		writeErr(w, http.StatusInternalServerError, "保存账号失败")
		return
	}
	st.account = acc
	log.Printf("admin password reset for %s", username)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": username})
}

// ---- settings APIs ----

// currentSettings returns the effective settings. Before main() wires
// the resolved config (tests), it derives one from the legacy fields.
func (s *server) currentSettings() effectiveSettings {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSet {
		return s.cfg
	}
	cfg := effectiveSettings{
		SiteName: s.siteName, Announcement: s.announcement,
		AutoCrop: s.autoCrop, RateLimit: "100/300", RescanSec: 60,
		CacheEnabled: defaultCacheEnabled, CacheMaxGB: defaultCacheMaxGB,
		OpenListDir: "/", AIProvider: "openai", AIConcurrency: 2,
	}
	if s.store != nil {
		cfg.PicDir = s.store.dir
	}
	if s.openlist != nil {
		cfg.OpenListURL = s.openlist.cfg.BaseURL
		cfg.OpenListToken = s.openlist.cfg.Token
		cfg.OpenListDir = s.openlist.cfg.Dir
	}
	return cfg
}

// applySettings swaps the running configuration to cfg and rescans.
// The caller validates and persists first.
func (s *server) applySettings(cfg effectiveSettings) error {
	ol := cfg.openListClient()
	s.cfgMu.Lock()
	s.cfg = cfg
	s.cfgSet = true
	s.openlist = ol
	s.siteName = cfg.SiteName
	s.announcement = cfg.Announcement
	s.autoCrop = cfg.AutoCrop
	s.cfgMu.Unlock()
	s.diskCache().configure(cfg.CacheEnabled, cfg.CacheMaxGB)
	if s.store != nil {
		s.store.setSources(cfg.PicDir, ol)
	}
	if s.limiter != nil {
		limit, window := cfg.rateLimit()
		s.limiter.setLimit(limit, window)
	}
	if s.store == nil {
		return nil
	}
	err := s.store.Scan()
	s.kickAI() // pick up newly enabled AI tagging / new images
	return err
}

// settingsView is what the admin page sees: secrets only as set-flags.
func settingsView(cfg effectiveSettings) map[string]any {
	return map[string]any{
		"pic_dir":              cfg.PicDir,
		"openlist_url":         cfg.OpenListURL,
		"openlist_token_set":   cfg.OpenListToken != "",
		"openlist_dir":         cfg.OpenListDir,
		"openlist_redirect":    cfg.OpenListRedirect,
		"cache_enabled":        cfg.CacheEnabled,
		"cache_max_gb":         cfg.CacheMaxGB,
		"site_name":            cfg.SiteName,
		"announcement":         cfg.Announcement,
		"auto_crop":            cfg.AutoCrop,
		"rate_limit":           cfg.RateLimit,
		"rescan_sec":           cfg.RescanSec,
		"preview_interval_sec": cfg.PreviewIntervalSec,
		"ai_enabled":           cfg.AIEnabled,
		"ai_provider":          cfg.AIProvider,
		"ai_base_url":          cfg.AIBaseURL,
		"ai_api_key_set":       cfg.AIAPIKey != "",
		"ai_model":             cfg.AIModel,
		"ai_concurrency":       cfg.AIConcurrency,
		"ai_daily_limit":       cfg.AIDailyLimit,
	}
}

func (s *server) handleAdminGetSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	images, galleries, categories, tags := s.store.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": settingsView(s.currentSettings()),
		"stats": map[string]any{
			"images": images, "galleries": galleries,
			"categories": categories, "tags": tags,
		},
		"ai":    s.aiProgress(),
		"cache": s.diskCache().stats(),
	})
}

// handleAdminClearCache empties the local disk cache of cloud
// originals; the next request for each image refetches from the cloud.
func (s *server) handleAdminClearCache(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	s.diskCache().clear()
	log.Printf("admin cleared image cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "cache": s.diskCache().stats(),
	})
}

type saveSettingsBody struct {
	PicDir             string `json:"pic_dir"`
	OpenListURL        string `json:"openlist_url"`
	OpenListToken      string `json:"openlist_token"` // empty = keep existing
	ClearToken         bool   `json:"clear_token"`
	OpenListDir        string `json:"openlist_dir"`
	OpenListRedirect   bool   `json:"openlist_redirect"`
	CacheEnabled       bool   `json:"cache_enabled"`
	CacheMaxGB         int    `json:"cache_max_gb"`
	SiteName           string `json:"site_name"`
	Announcement       string `json:"announcement"`
	AutoCrop           bool   `json:"auto_crop"`
	RateLimit          string `json:"rate_limit"`
	RescanSec          int    `json:"rescan_sec"`
	PreviewIntervalSec int    `json:"preview_interval_sec"`
	AIEnabled          bool   `json:"ai_enabled"`
	AIProvider         string `json:"ai_provider"`
	AIBaseURL          string `json:"ai_base_url"`
	AIAPIKey           string `json:"ai_api_key"` // empty = keep existing
	ClearAIKey         bool   `json:"clear_ai_key"`
	AIModel            string `json:"ai_model"`
	AIConcurrency      int    `json:"ai_concurrency"`
	AIDailyLimit       int    `json:"ai_daily_limit"`
}

func (s *server) handleAdminSaveSettings(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var body saveSettingsBody
	if !decodeJSONBody(w, r, &body) {
		return
	}
	old := s.currentSettings()
	cfg := effectiveSettings{
		PicDir:             body.PicDir,
		OpenListURL:        body.OpenListURL,
		OpenListToken:      old.OpenListToken,
		OpenListDir:        body.OpenListDir,
		OpenListRedirect:   body.OpenListRedirect,
		CacheEnabled:       body.CacheEnabled,
		CacheMaxGB:         body.CacheMaxGB,
		SiteName:           body.SiteName,
		Announcement:       body.Announcement,
		AutoCrop:           body.AutoCrop,
		RateLimit:          body.RateLimit,
		RescanSec:          body.RescanSec,
		PreviewIntervalSec: body.PreviewIntervalSec,
		AIEnabled:          body.AIEnabled,
		AIProvider:         body.AIProvider,
		AIBaseURL:          body.AIBaseURL,
		AIAPIKey:           old.AIAPIKey,
		AIModel:            body.AIModel,
		AIConcurrency:      body.AIConcurrency,
		AIDailyLimit:       body.AIDailyLimit,
	}
	if body.AIAPIKey != "" {
		cfg.AIAPIKey = body.AIAPIKey
	}
	if body.ClearAIKey {
		cfg.AIAPIKey = ""
	}
	if body.OpenListToken != "" {
		cfg.OpenListToken = body.OpenListToken
	}
	if body.ClearToken {
		cfg.OpenListToken = ""
	}
	cfg.normalize()
	if err := cfg.validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := saveStoredSettings(s.dataDir, cfg.toStored()); err != nil {
		log.Printf("admin settings: save: %v", err)
		writeErr(w, http.StatusInternalServerError, "保存设置失败")
		return
	}
	changed := changedFields(old, cfg)
	scanErr := s.applySettings(cfg)
	log.Printf("admin settings saved, changed: %s", strings.Join(changed, ","))
	images, galleries, categories, tags := s.store.Counts()
	resp := map[string]any{
		"ok": true, "changed": changed,
		"settings": settingsView(cfg),
		"ai":       s.aiProgress(),
		"cache":    s.diskCache().stats(),
		"stats": map[string]any{
			"images": images, "galleries": galleries,
			"categories": categories, "tags": tags,
		},
	}
	if scanErr != nil {
		resp["scan_warning"] = "设置已保存，但重新扫描有错误: " + scanErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- directory pickers ----

// resolveBrowsePath maps a requested local path into the browse root,
// rejecting traversal and symlink escapes.
func resolveBrowsePath(root, req string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved
	}
	target := req
	if target == "" {
		target = rootAbs
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(rootAbs, target)
	}
	target = filepath.Clean(target)
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	rel, err := filepath.Rel(rootAbs, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径超出允许浏览的根目录")
	}
	return target, nil
}

func (s *server) handleAdminBrowseLocal(w http.ResponseWriter, r *http.Request) {
	st, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	root := st.browseRoot
	target, err := resolveBrowsePath(root, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "无法读取目录: "+target)
		return
	}
	type dirEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := []dirEntry{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirs = append(dirs, dirEntry{Name: e.Name(), Path: filepath.Join(target, e.Name())})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	rootAbs, _ := resolveBrowsePath(root, "")
	parent := ""
	if target != rootAbs {
		if p, err := resolveBrowsePath(root, filepath.Dir(target)); err == nil {
			parent = p
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"root": rootAbs, "path": target, "parent": parent, "dirs": dirs,
	})
}

type browseCloudBody struct {
	URL   string `json:"url"`   // empty = saved settings
	Token string `json:"token"` // empty = saved settings
	Path  string `json:"path"`
}

// handleAdminBrowseCloud lists folders on the OpenList instance so the
// admin can pick OPENLIST_DIR. Unsaved form values may be supplied;
// empty credential fields fall back to the saved settings.
func (s *server) handleAdminBrowseCloud(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var body browseCloudBody
	if !decodeJSONBody(w, r, &body) {
		return
	}
	cfg := s.currentSettings()
	olCfg := openListConfig{
		BaseURL: firstNonEmpty(body.URL, cfg.OpenListURL),
		Token:   firstNonEmpty(body.Token, cfg.OpenListToken),
		Dir:     "/",
	}
	if strings.TrimSpace(olCfg.BaseURL) == "" {
		writeErr(w, http.StatusBadRequest, "请先填写 OpenList 地址")
		return
	}
	client := newOpenListClient(olCfg)
	dir := path.Clean("/" + strings.TrimSpace(body.Path))
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	entries, err := client.listDir(ctx, dir)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "读取云盘目录失败: "+err.Error())
		return
	}
	type dirEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := []dirEntry{}
	for _, e := range entries {
		if !e.IsDir || strings.HasPrefix(e.Name, ".") {
			continue
		}
		dirs = append(dirs, dirEntry{Name: e.Name, Path: path.Join(dir, e.Name)})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	parent := ""
	if dir != "/" {
		parent = path.Dir(dir)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": dir, "parent": parent, "dirs": dirs,
	})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
