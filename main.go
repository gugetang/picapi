// Command picapi is a small random-image API and gallery site.
// Author: Alilang. Standard library only, frontend embedded.
package main

import (
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

//go:embed web
var webFS embed.FS

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data: blob: https:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		next.ServeHTTP(w, r)
	})
}

// serveWebPage serves one embedded HTML page.
func (s *server) serveWebPage(w http.ResponseWriter, r *http.Request, name string) {
	webRoot, _ := fs.Sub(webFS, "web")
	data, err := fs.ReadFile(webRoot, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *server) routes(limiter *rateLimiter) http.Handler {
	s.limiter = limiter
	mux := http.NewServeMux()
	api := func(h http.HandlerFunc) http.Handler { return limiter.middleware(h) }

	// Random image endpoints.
	mux.Handle("GET /random", api(s.randomHandler("")))
	mux.Handle("GET /pc", api(s.randomHandler("landscape")))
	mux.Handle("GET /mobile", api(s.randomHandler("portrait")))
	mux.Handle("GET /api/random", api(s.randomHandler("")))
	mux.Handle("GET /api/random/batch", api(s.handleRandomBatch))
	mux.Handle("GET /api/pc", api(s.randomHandler("landscape")))
	mux.Handle("GET /api/mobile", api(s.randomHandler("portrait")))
	// English slug suffixes, e.g. /api/beauty /api/scenery /api/sky
	// (alias table in aliases.go; Chinese suffixes still work). Literal
	// routes above (/api/random, /api/categories) take precedence over
	// this wildcard in ServeMux.
	mux.Handle("GET /api/{name}", api(s.handleNamedRandom))

	// API.
	mux.HandleFunc("GET /api/image/{id}", s.handleImage)
	mux.Handle("GET /api/image/{id}/meta", api(s.handleImageMeta))
	mux.Handle("GET /api/tags", api(s.handleTags))
	mux.HandleFunc("GET /api/featured-tags", s.handleFeaturedTags)
	mux.Handle("GET /api/tag/{name}/preview", api(s.handleTagPreview))
	mux.Handle("GET /api/categories", api(s.handleCategories))
	mux.Handle("GET /api/galleries", api(s.handleGalleries))
	mux.Handle("GET /api/gallery/random", api(s.handleGalleryRandom))
	mux.Handle("GET /api/gallery/{id}", api(s.handleGallery))
	mux.HandleFunc("GET /api/site-config", s.handleSiteConfig)
	mux.Handle("POST /api/feedback", api(s.handleFeedback))

	// Admin backend (first-run registration, login, settings, pickers).
	// Not behind the public API rate limiter; login has its own limit.
	mux.HandleFunc("GET /admin", s.handleAdminPage)
	mux.HandleFunc("GET /admin/register", s.handleRegisterPage)
	mux.HandleFunc("GET /admin/api/status", s.handleAdminStatus)
	mux.HandleFunc("POST /admin/api/register", s.handleAdminRegister)
	mux.HandleFunc("POST /admin/api/login", s.handleAdminLogin)
	mux.HandleFunc("POST /admin/api/logout", s.handleAdminLogout)
	mux.HandleFunc("POST /admin/api/reset-password", s.handleAdminResetPassword)
	mux.HandleFunc("GET /admin/api/settings", s.handleAdminGetSettings)
	mux.HandleFunc("POST /admin/api/settings", s.handleAdminSaveSettings)
	mux.HandleFunc("POST /admin/api/cache/clear", s.handleAdminClearCache)
	mux.HandleFunc("GET /admin/api/browse-local", s.handleAdminBrowseLocal)
	mux.HandleFunc("POST /admin/api/browse-cloud", s.handleAdminBrowseCloud)

	// Pages.
	page := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.serveWebPage(w, r, name)
		}
	}
	mux.HandleFunc("GET /{$}", page("index.html"))
	mux.HandleFunc("GET /tags", page("tags.html"))
	mux.HandleFunc("GET /docs", page("docs.html"))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	return securityHeaders(s.statsMiddleware(mux))
}

func main() {
	dataDir := env("DATA_DIR", "./data")
	port := env("PORT", "8899")

	// Configuration layers: UI settings (DATA_DIR/settings.json) over
	// environment variables over built-in defaults.
	cfg := envSettings()
	if stored, err := loadStoredSettings(dataDir); err != nil {
		log.Printf("settings: %v (using env/defaults)", err)
	} else {
		cfg = resolveSettings(cfg, stored)
	}
	cfg.normalize()
	limit, window := cfg.rateLimit()

	store := NewStore(cfg.PicDir)
	if err := store.enableDimCache(dataDir); err != nil {
		log.Printf("dims cache: %v (starting empty)", err)
	}
	if err := store.enableAITags(dataDir); err != nil {
		log.Printf("ai tags cache: %v (starting empty)", err)
	}
	if cfg.PicDir != "" {
		if err := os.MkdirAll(cfg.PicDir, 0o755); err != nil {
			log.Printf("picture dir %s: %v", cfg.PicDir, err)
		}
	}
	olClient := cfg.openListClient()
	store.openlist = olClient
	imgCache := newDiskCache(filepath.Join(dataDir, "cache"), cfg.CacheEnabled, cfg.CacheMaxGB)
	store.imgCache = imgCache
	if olClient != nil {
		log.Printf("openlist source enabled: %s dir %s", olClient.hostLabel(), olClient.cfg.Dir)
	}
	if cfg.PicDir == "" && olClient == nil {
		log.Printf("warning: no image source enabled (set PIC_DIR or OPENLIST_URL, or use /admin)")
	}
	if err := store.Scan(); err != nil {
		log.Printf("initial scan: %v", err)
	}
	images, galleries, categories, tags := store.Counts()
	log.Printf("indexed %d images, %d galleries, %d categories, %d tags",
		images, galleries, categories, tags)

	aliases := parseAPIAliases(os.Getenv("API_ALIASES"))
	if len(aliases) > 0 {
		log.Printf("custom api aliases: %d", len(aliases))
	}
	quality, _ := strconv.Atoi(env("JPEG_QUALITY", "85"))
	if quality < 1 || quality > 100 {
		quality = 85
	}
	cropCacheMax := 0 // 0 = default 128 entries
	if v := os.Getenv("CROP_CACHE_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n == 0 {
				cropCacheMax = -1 // explicitly disabled
			} else if n > 0 {
				cropCacheMax = n
			}
		}
	}
	srv := &server{
		store:        store,
		openlist:     olClient,
		siteName:     cfg.SiteName,
		announcement: cfg.Announcement,
		dataDir:      dataDir,
		aliases:      aliases,
		quality:      quality,
		autoCrop:     cfg.AutoCrop,
		cropCacheMax: cropCacheMax,
		cfg:          cfg,
		cfgSet:       true,
		imgCache:     imgCache,
	}
	if srv.admin().initialized() {
		log.Printf("admin backend: /admin (login)")
	} else {
		log.Printf("admin backend: /admin (first run, registration open)")
	}
	if ai := srv.aiSettings(); ai.ready() {
		log.Printf("ai tagging enabled: %s %s, daily limit %d", ai.Provider, ai.Model, ai.DailyLimit)
		srv.kickAI()
	}
	go func() {
		for {
			time.Sleep(srv.rescanInterval())
			if err := store.Scan(); err != nil {
				log.Printf("rescan: %v", err)
			}
			srv.kickAI()
		}
	}()
	log.Printf("image transform: jpeg quality %d, auto_crop %v", quality, cfg.AutoCrop)
	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           srv.routes(newRateLimiter(limit, window)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("listening on :%s (rate limit %d/%s per IP)", port, limit, window)
	log.Fatal(httpSrv.ListenAndServe())
}
