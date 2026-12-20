package main

// Admin settings: the /admin page can override the image sources and a
// few site options at runtime. Persisted settings (DATA_DIR/settings.json,
// mode 0600) take precedence over environment variables, which take
// precedence over built-in defaults. Saving applies immediately and
// rescans the index; no restart is needed. Secrets (OpenList token) are stored in the settings file but never echoed back to the
// browser or written to the log.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// storedSettings is the on-disk form. Unknown legacy fields in an
// existing file (e.g. openlist_username/password) are ignored. Pointer fields distinguish "not
// set in the UI" (fall back to env/default) from an explicitly saved
// empty value (e.g. pic_dir "" means cloud-only).
type storedSettings struct {
	PicDir             *string `json:"pic_dir,omitempty"`
	OpenListURL        *string `json:"openlist_url,omitempty"`
	OpenListToken      *string `json:"openlist_token,omitempty"`
	OpenListDir        *string `json:"openlist_dir,omitempty"`
	OpenListRedirect   *bool   `json:"openlist_redirect,omitempty"`
	CacheEnabled       *bool   `json:"cache_enabled,omitempty"`
	CacheMaxGB         *int    `json:"cache_max_gb,omitempty"`
	SiteName           *string `json:"site_name,omitempty"`
	Announcement       *string `json:"announcement,omitempty"`
	AutoCrop           *bool   `json:"auto_crop,omitempty"`
	RateLimit          *string `json:"rate_limit,omitempty"`
	RescanSec          *int    `json:"rescan_sec,omitempty"`
	PreviewIntervalSec *int    `json:"preview_interval_sec,omitempty"`
	AIEnabled          *bool   `json:"ai_enabled,omitempty"`
	AIProvider         *string `json:"ai_provider,omitempty"`
	AIBaseURL          *string `json:"ai_base_url,omitempty"`
	AIAPIKey           *string `json:"ai_api_key,omitempty"`
	AIModel            *string `json:"ai_model,omitempty"`
	AIConcurrency      *int    `json:"ai_concurrency,omitempty"`
	AIDailyLimit       *int    `json:"ai_daily_limit,omitempty"`
}

// effectiveSettings is the resolved configuration actually in use.
type effectiveSettings struct {
	PicDir        string
	OpenListURL   string
	OpenListToken string
	OpenListDir   string
	// OpenListRedirect opts cloud images into 302 direct-URL redirects.
	// Default false: proxy-stream through this server, because some
	// cloud CDNs (e.g. 115) reject hotlinked signed URLs with 403.
	OpenListRedirect bool
	// Local disk cache of cloud originals (see cache.go). Default on,
	// 10GB cap with LRU eviction.
	CacheEnabled       bool
	CacheMaxGB         int
	SiteName           string
	Announcement       string
	AutoCrop           bool
	RateLimit          string
	RescanSec          int
	PreviewIntervalSec int // homepage preview auto-rotate seconds, 0=off
	// AI image tagging (see ai.go). Provider is "openai" (OpenAI
	// compatible chat completions) or "anthropic" (Claude Messages API).
	AIEnabled     bool
	AIProvider    string
	AIBaseURL     string // empty = provider default
	AIAPIKey      string
	AIModel       string // empty = provider default
	AIConcurrency int
	AIDailyLimit  int // max AI calls per day, 0 = unlimited
}

func (e effectiveSettings) rateLimit() (int, time.Duration) {
	return parseRateLimit(e.RateLimit)
}

func (e effectiveSettings) openListClient() *openListClient {
	if strings.TrimSpace(e.OpenListURL) == "" {
		return nil
	}
	return newOpenListClient(openListConfig{
		BaseURL: e.OpenListURL,
		Token:   e.OpenListToken,
		Dir:     e.OpenListDir,
	})
}

// envSettings reads the environment layer (with built-in defaults).
func envSettings() effectiveSettings {
	picDir, picSet := os.LookupEnv("PIC_DIR")
	if !picSet {
		picDir = "/picapi"
	}
	rescanSec, _ := strconv.Atoi(env("RESCAN_SEC", "60"))
	if rescanSec < 5 {
		rescanSec = 60
	}
	rate := os.Getenv("RATE_LIMIT")
	if rate == "" {
		rate = "100/300"
	}
	previewInterval, _ := strconv.Atoi(env("PREVIEW_INTERVAL_SEC", "5"))
	if previewInterval < 0 {
		previewInterval = 5
	}
	aiConcurrency, _ := strconv.Atoi(env("AI_CONCURRENCY", "2"))
	aiDailyLimit, _ := strconv.Atoi(env("AI_DAILY_LIMIT", "0"))
	return effectiveSettings{
		PicDir:             picDir,
		OpenListURL:        os.Getenv("OPENLIST_URL"),
		OpenListToken:      os.Getenv("OPENLIST_TOKEN"),
		OpenListDir:        env("OPENLIST_DIR", "/"),
		OpenListRedirect:   os.Getenv("OPENLIST_REDIRECT") == "1" || os.Getenv("OPENLIST_REDIRECT") == "true",
		CacheEnabled:       os.Getenv("CACHE_ENABLED") != "0" && os.Getenv("CACHE_ENABLED") != "false",
		CacheMaxGB:         cacheMaxGBEnv(),
		SiteName:           env("SITE_NAME", "Alilang 图片 API"),
		Announcement:       env("SITE_ANNOUNCEMENT", ""),
		AutoCrop:           os.Getenv("AUTO_CROP") == "1" || os.Getenv("AUTO_CROP") == "true",
		RateLimit:          rate,
		RescanSec:          rescanSec,
		PreviewIntervalSec: previewInterval,
		AIEnabled:          os.Getenv("AI_ENABLED") == "1" || os.Getenv("AI_ENABLED") == "true",
		AIProvider:         env("AI_PROVIDER", "openai"),
		AIBaseURL:          os.Getenv("AI_BASE_URL"),
		AIAPIKey:           os.Getenv("AI_API_KEY"),
		AIModel:            os.Getenv("AI_MODEL"),
		AIConcurrency:      aiConcurrency,
		AIDailyLimit:       aiDailyLimit,
	}
}

func cacheMaxGBEnv() int {
	n, _ := strconv.Atoi(os.Getenv("CACHE_MAX_GB"))
	if n < 1 {
		return defaultCacheMaxGB
	}
	return n
}

func settingsPath(dataDir string) string {
	return filepath.Join(dataDir, "settings.json")
}

// loadStoredSettings reads DATA_DIR/settings.json; a missing file is not
// an error (no UI settings saved yet).
func loadStoredSettings(dataDir string) (storedSettings, error) {
	var st storedSettings
	data, err := os.ReadFile(settingsPath(dataDir))
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return st, fmt.Errorf("settings.json: %w", err)
	}
	return st, nil
}

// resolveSettings overlays stored UI settings on the env layer.
func resolveSettings(base effectiveSettings, st storedSettings) effectiveSettings {
	out := base
	if st.PicDir != nil {
		out.PicDir = *st.PicDir
	}
	// Compatibility: older deployments mounted the picture directory at
	// /photos; it is now /picapi. If a saved /photos no longer exists,
	// fall back to /picapi instead of indexing an empty/missing dir.
	if out.PicDir == "/photos" {
		if _, err := os.Stat("/photos"); err != nil {
			log.Printf("settings: pic_dir /photos not found, falling back to /picapi")
			out.PicDir = "/picapi"
		}
	}
	if st.OpenListURL != nil {
		out.OpenListURL = *st.OpenListURL
	}
	if st.OpenListToken != nil {
		out.OpenListToken = *st.OpenListToken
	}
	if st.OpenListDir != nil {
		out.OpenListDir = *st.OpenListDir
	}
	if st.OpenListRedirect != nil {
		out.OpenListRedirect = *st.OpenListRedirect
	}
	if st.CacheEnabled != nil {
		out.CacheEnabled = *st.CacheEnabled
	}
	if st.CacheMaxGB != nil {
		out.CacheMaxGB = *st.CacheMaxGB
	}
	if st.SiteName != nil {
		out.SiteName = *st.SiteName
	}
	if st.Announcement != nil {
		out.Announcement = *st.Announcement
	}
	if st.AutoCrop != nil {
		out.AutoCrop = *st.AutoCrop
	}
	if st.RateLimit != nil {
		out.RateLimit = *st.RateLimit
	}
	if st.RescanSec != nil {
		out.RescanSec = *st.RescanSec
	}
	if st.PreviewIntervalSec != nil {
		out.PreviewIntervalSec = *st.PreviewIntervalSec
	}
	if st.AIEnabled != nil {
		out.AIEnabled = *st.AIEnabled
	}
	if st.AIProvider != nil {
		out.AIProvider = *st.AIProvider
	}
	if st.AIBaseURL != nil {
		out.AIBaseURL = *st.AIBaseURL
	}
	if st.AIAPIKey != nil {
		out.AIAPIKey = *st.AIAPIKey
	}
	if st.AIModel != nil {
		out.AIModel = *st.AIModel
	}
	if st.AIConcurrency != nil {
		out.AIConcurrency = *st.AIConcurrency
	}
	if st.AIDailyLimit != nil {
		out.AIDailyLimit = *st.AIDailyLimit
	}
	return out
}

// toStored converts the full effective settings for persistence. Once the
// admin saves from the UI, the saved values win over env on later starts.
func (e effectiveSettings) toStored() storedSettings {
	return storedSettings{
		PicDir:             &e.PicDir,
		OpenListURL:        &e.OpenListURL,
		OpenListToken:      &e.OpenListToken,
		OpenListDir:        &e.OpenListDir,
		OpenListRedirect:   &e.OpenListRedirect,
		CacheEnabled:       &e.CacheEnabled,
		CacheMaxGB:         &e.CacheMaxGB,
		SiteName:           &e.SiteName,
		Announcement:       &e.Announcement,
		AutoCrop:           &e.AutoCrop,
		RateLimit:          &e.RateLimit,
		RescanSec:          &e.RescanSec,
		PreviewIntervalSec: &e.PreviewIntervalSec,
		AIEnabled:          &e.AIEnabled,
		AIProvider:         &e.AIProvider,
		AIBaseURL:          &e.AIBaseURL,
		AIAPIKey:           &e.AIAPIKey,
		AIModel:            &e.AIModel,
		AIConcurrency:      &e.AIConcurrency,
		AIDailyLimit:       &e.AIDailyLimit,
	}
}

// saveStoredSettings writes settings.json atomically with mode 0600
// (it may contain the OpenList token).
func saveStoredSettings(dataDir string, st storedSettings) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".settings-*.tmp")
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
	return os.Rename(tmpName, settingsPath(dataDir))
}

// validate checks an effective settings value before it is saved/applied.
func (e effectiveSettings) validate() error {
	if e.PicDir != "" {
		info, err := os.Stat(e.PicDir)
		if err != nil {
			return fmt.Errorf("本地图片路径不存在: %s", e.PicDir)
		}
		if !info.IsDir() {
			return fmt.Errorf("本地图片路径不是目录: %s", e.PicDir)
		}
	}
	if strings.TrimSpace(e.OpenListURL) != "" {
		u, err := url.Parse(strings.TrimSpace(e.OpenListURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("OpenList 地址无效，应为 http(s)://host 形式")
		}
	}
	if e.CacheMaxGB < 1 || e.CacheMaxGB > 100000 {
		return fmt.Errorf("缓存容量应在 1-100000 GB 之间")
	}
	if e.PreviewIntervalSec < 0 || e.PreviewIntervalSec > 3600 {
		return fmt.Errorf("预览切换间隔应在 0-3600 秒之间（0 关闭）")
	}
	if e.RescanSec < 5 || e.RescanSec > 86400 {
		return fmt.Errorf("重扫间隔应在 5-86400 秒之间")
	}
	if !validRateLimit(e.RateLimit) {
		return fmt.Errorf("限流格式无效，应为 次数/秒，如 100/300 或 50/1m")
	}
	if len(e.SiteName) > 100 || len(e.Announcement) > 500 {
		return fmt.Errorf("站点名或公告过长")
	}
	if e.AIProvider != "openai" && e.AIProvider != "anthropic" {
		return fmt.Errorf("AI 提供商应为 openai 或 anthropic")
	}
	if strings.TrimSpace(e.AIBaseURL) != "" {
		u, err := url.Parse(strings.TrimSpace(e.AIBaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("AI 接口地址无效，应为 http(s)://host 形式")
		}
	}
	if len(e.AIModel) > 100 {
		return fmt.Errorf("AI 模型名过长")
	}
	if e.AIConcurrency < 1 || e.AIConcurrency > 16 {
		return fmt.Errorf("AI 并发应在 1-16 之间")
	}
	if e.AIDailyLimit < 0 || e.AIDailyLimit > 1000000 {
		return fmt.Errorf("AI 单日上限应在 0-1000000 之间（0 不限）")
	}
	return nil
}

// validRateLimit reports whether s parses as "count" or "count/window"
// with positive values (parseRateLimit alone silently falls back).
func validRateLimit(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	parts := strings.SplitN(s, "/", 2)
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n <= 0 || n > 1000000 {
		return false
	}
	if len(parts) == 1 {
		return true
	}
	w := strings.TrimSpace(parts[1])
	if d, err := time.ParseDuration(w); err == nil {
		return d > 0 && d <= 24*time.Hour
	}
	sec, err := strconv.Atoi(w)
	return err == nil && sec > 0 && sec <= 86400
}

// normalize cleans user-entered values in place.
func (e *effectiveSettings) normalize() {
	e.PicDir = strings.TrimSpace(e.PicDir)
	e.OpenListURL = strings.TrimRight(strings.TrimSpace(e.OpenListURL), "/")
	dir := strings.TrimSpace(e.OpenListDir)
	if dir == "" {
		dir = "/"
	}
	if !strings.HasPrefix(dir, "/") {
		dir = "/" + dir
	}
	e.OpenListDir = path.Clean(dir)
	e.SiteName = strings.TrimSpace(e.SiteName)
	if e.SiteName == "" {
		e.SiteName = "Alilang 图片 API"
	}
	e.RateLimit = strings.TrimSpace(e.RateLimit)
	if e.CacheMaxGB < 1 {
		e.CacheMaxGB = defaultCacheMaxGB
	}
	e.AIProvider = strings.ToLower(strings.TrimSpace(e.AIProvider))
	if e.AIProvider == "" {
		e.AIProvider = "openai"
	}
	e.AIBaseURL = strings.TrimRight(strings.TrimSpace(e.AIBaseURL), "/")
	e.AIModel = strings.TrimSpace(e.AIModel)
	if e.AIConcurrency < 1 {
		e.AIConcurrency = 2
	}
	if e.AIConcurrency > 16 {
		e.AIConcurrency = 16
	}
	if e.AIDailyLimit < 0 {
		e.AIDailyLimit = 0
	}
}

// changedFields lists which settings differ, for logging. Field names
// only; secret values are never included.
func changedFields(old, new effectiveSettings) []string {
	var out []string
	add := func(name string, changed bool) {
		if changed {
			out = append(out, name)
		}
	}
	add("pic_dir", old.PicDir != new.PicDir)
	add("openlist_url", old.OpenListURL != new.OpenListURL)
	add("openlist_token", old.OpenListToken != new.OpenListToken)
	add("openlist_dir", old.OpenListDir != new.OpenListDir)
	add("openlist_redirect", old.OpenListRedirect != new.OpenListRedirect)
	add("cache_enabled", old.CacheEnabled != new.CacheEnabled)
	add("cache_max_gb", old.CacheMaxGB != new.CacheMaxGB)
	add("site_name", old.SiteName != new.SiteName)
	add("announcement", old.Announcement != new.Announcement)
	add("auto_crop", old.AutoCrop != new.AutoCrop)
	add("rate_limit", old.RateLimit != new.RateLimit)
	add("rescan_sec", old.RescanSec != new.RescanSec)
	add("preview_interval_sec", old.PreviewIntervalSec != new.PreviewIntervalSec)
	add("ai_enabled", old.AIEnabled != new.AIEnabled)
	add("ai_provider", old.AIProvider != new.AIProvider)
	add("ai_base_url", old.AIBaseURL != new.AIBaseURL)
	add("ai_api_key", old.AIAPIKey != new.AIAPIKey)
	add("ai_model", old.AIModel != new.AIModel)
	add("ai_concurrency", old.AIConcurrency != new.AIConcurrency)
	add("ai_daily_limit", old.AIDailyLimit != new.AIDailyLimit)
	return out
}
