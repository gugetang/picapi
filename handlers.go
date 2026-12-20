package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type server struct {
	store        *Store
	openlist     *openListClient
	siteName     string
	announcement string
	dataDir      string
	// aliases holds custom slug -> folder-tag name mappings from
	// API_ALIASES, merged over the built-in table (see aliases.go).
	aliases    map[string]string
	feedbackMu sync.Mutex
	// Image transform settings (see crop.go). Zero values mean
	// defaults: quality 85, AUTO_CROP off, cache 128 entries.
	quality      int
	autoCrop     bool
	cropCacheMax int // 0 = default 128, <0 = disabled
	cropMu       sync.Mutex
	cropCache    *cropCache
	// Runtime settings from the admin backend (see settings.go/admin.go).
	// cfgSet false means legacy fields above are authoritative (tests).
	cfgMu   sync.RWMutex
	cfg     effectiveSettings
	cfgSet  bool
	limiter *rateLimiter
	adminMu sync.Mutex
	adminSt *adminState
	// Local disk cache of cloud originals (see cache.go); lazy so
	// tests constructing server directly get defaults.
	cacheMu  sync.Mutex
	imgCache *diskCache
	// AI tagging background pass (see ai.go).
	aiMu      sync.Mutex
	aiRunning bool
	aiWG      sync.WaitGroup
	statsOnce sync.Once
	reqStats  *requestStats
}

// openlistClient returns the cloud client currently in effect; it can
// change when admin settings are saved.
func (s *server) openlistClient() *openListClient {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.openlist
}

func (s *server) siteNameValue() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSet {
		return s.cfg.SiteName
	}
	return s.siteName
}

func (s *server) announcementValue() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSet {
		return s.cfg.Announcement
	}
	return s.announcement
}

// cloudRedirectValue reports the admin "云盘直链跳转" switch. Default
// off: cloud images are proxy-streamed, since some cloud CDNs reject
// hotlinked signed URLs (403) when a browser follows a 302.
func (s *server) cloudRedirectValue() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfgSet && s.cfg.OpenListRedirect
}

// diskCache returns the cloud-original disk cache, creating it from
// the current settings on first use and sharing it with the store
// (dimension probing reads cached originals too).
func (s *server) diskCache() *diskCache {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.imgCache == nil {
		cfg := s.currentSettings()
		s.imgCache = newDiskCache(filepath.Join(s.dataDir, "cache"),
			cfg.CacheEnabled, cfg.CacheMaxGB)
		if s.store != nil && s.store.imgCache == nil {
			s.store.imgCache = s.imgCache
		}
	}
	return s.imgCache
}

func (s *server) autoCropValue() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSet {
		return s.cfg.AutoCrop
	}
	return s.autoCrop
}

// rescanInterval is the current index rescan period.
func (s *server) rescanInterval() time.Duration {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSet && s.cfg.RescanSec >= 5 {
		return time.Duration(s.cfg.RescanSec) * time.Second
	}
	return 60 * time.Second
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type filter struct {
	orientation       string
	strictOrientation bool // explicit ?orientation= or /pc /mobile: unknown excluded; UA-adaptive: unknown included
	includeTags       []string
	excludeTags       []string
	includeCats       []string
	excludeCats       []string
}

func parseFilter(r *http.Request, defaultOrientation string) filter {
	q := r.URL.Query()
	f := filter{orientation: defaultOrientation}
	if o := strings.ToLower(q.Get("orientation")); o == "portrait" || o == "landscape" || o == "square" {
		f.orientation = o
		f.strictOrientation = true
	}
	f.includeTags = append(splitCSV(q.Get("tag")), splitCSV(q.Get("include_tag"))...)
	f.excludeTags = splitCSV(q.Get("exclude_tag"))
	f.includeCats = append(splitCSV(q.Get("category")), splitCSV(q.Get("include_category"))...)
	f.excludeCats = splitCSV(q.Get("exclude_category"))
	return f
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (f filter) match(img *Image) bool {
	if f.orientation != "" && img.Orientation != f.orientation && (f.strictOrientation || (img.Orientation != "" && img.Orientation != "unknown")) {
		return false
	}
	if len(f.includeCats) > 0 && !contains(f.includeCats, img.Category) {
		return false
	}
	if contains(f.excludeCats, img.Category) {
		return false
	}
	if len(f.includeTags) > 0 {
		ok := false
		for _, t := range f.includeTags {
			if contains(img.Tags, t) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	for _, t := range f.excludeTags {
		if contains(img.Tags, t) {
			return false
		}
	}
	return true
}

func (s *server) filtered(f filter) []*Image {
	var out []*Image
	for _, img := range s.store.Images() {
		if f.match(img) {
			out = append(out, img)
		}
	}
	return out
}

func pickRandom(imgs []*Image) *Image {
	if len(imgs) == 0 {
		return nil
	}
	return imgs[rand.IntN(len(imgs))]
}

func imageMeta(img *Image) map[string]any {
	return map[string]any{
		"id": img.ID, "url": "/api/image/" + img.ID,
		"width": img.Width, "height": img.Height,
		"orientation": img.Orientation, "size": img.Size,
		"category": img.Category, "tags": img.Tags, "ai_tags": img.AITags,
		"source": img.Source,
		"gallery": map[string]any{
			"id": img.GalleryID, "title": img.GalleryName, "path": img.GalleryPath,
			"category": img.Category,
		},
	}
}

func (s *server) serveImageFile(w http.ResponseWriter, r *http.Request, img *Image, cache string) {
	f, err := os.Open(img.AbsPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "image not found")
		return
	}
	defer f.Close()
	etag := fmt.Sprintf(`"%s-%d"`, img.ID, img.ModTime.Unix())
	w.Header().Set("Content-Type", imageExts[img.Ext])
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("ETag", etag)
	if cache != "no-cache" && r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	http.ServeContent(w, r, img.ID+img.Ext, img.ModTime, f)
}

// serveImage serves one image from whichever source it came from,
// applying ?crop=/?w= transforms (or AUTO_CROP) when requested; see
// crop.go. Without a transform, cloud images stream through this
// server by default (proxy); ?redirect=1 — or the admin 云盘直链跳转
// switch — 302s to the signed direct URL instead, and ?proxy=1 forces
// proxying even when the switch is on.
func (s *server) serveImage(w http.ResponseWriter, r *http.Request, img *Image, cache string) {
	tr, err := s.parseTransform(r, img)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if tr.active {
		handled, original := s.serveTransformed(w, r, img, cache, tr)
		if handled {
			return
		}
		if original != nil {
			h := w.Header()
			h.Set("Content-Type", imageExts[img.Ext])
			h.Set("Cache-Control", cache)
			h.Set("Content-Length", strconv.Itoa(len(original)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(original)
			return
		}
		// Unsupported format: fall through to the original below,
		// keeping the X-Crop: unsupported header already set.
	}
	s.serveOriginal(w, r, img, cache)
}

var queryStringRE = regexp.MustCompile(`\?[^\s"']*`)

// redactedErr renders err for logs without leaking signed URLs:
// *url.Error is reduced to op + scheme://host/path (query, which
// carries sign/token parameters, dropped) plus the inner error;
// any other error has query strings stripped from its message.
func redactedErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		target := ue.URL
		if u, perr := url.Parse(ue.URL); perr == nil {
			u.RawQuery = ""
			u.Fragment = ""
			u.User = nil
			target = u.String()
		} else {
			target = queryStringRE.ReplaceAllString(target, "?<redacted>")
		}
		return fmt.Sprintf("%s %s: %T: %s", ue.Op, target, ue.Err,
			queryStringRE.ReplaceAllString(ue.Err.Error(), "?<redacted>"))
	}
	return fmt.Sprintf("%T: %s", err,
		queryStringRE.ReplaceAllString(err.Error(), "?<redacted>"))
}

func (s *server) serveOriginal(w http.ResponseWriter, r *http.Request, img *Image, cache string) {
	if img.Source != "openlist" {
		s.serveImageFile(w, r, img, cache)
		return
	}
	ol := s.openlistClient()
	if ol == nil {
		writeErr(w, http.StatusBadGateway, "cloud source unavailable")
		return
	}
	q := r.URL.Query()
	redirect := q.Get("redirect") == "1" || s.cloudRedirectValue()
	if q.Get("proxy") == "1" {
		redirect = false // explicit proxy wins over redirect/switch
	}
	if redirect {
		raw, err := ol.rawURL(r.Context(), img.RemotePath)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "cannot resolve cloud image")
			return
		}
		// The signed URL expires, so the redirect itself must not be cached.
		w.Header().Set("Cache-Control", "no-cache")
		http.Redirect(w, r, raw, http.StatusFound)
		return
	}
	// Local disk cache first: a previously fetched original is served
	// from disk (Range/ETag via ServeContent) with no cloud round
	// trip. Explicit ?redirect=1 / the redirect switch above still
	// win, keeping their 302 semantics.
	if f, meta, ok := s.diskCache().lookup(img); ok {
		defer f.Close()
		etag := fmt.Sprintf(`"%s-%d-%d"`, img.ID, meta.Size, meta.ModUnix)
		h := w.Header()
		h.Set("Content-Type", imageExts[img.Ext])
		h.Set("Cache-Control", cache)
		h.Set("ETag", etag)
		h.Set("X-Cache", "hit")
		if cache != "no-cache" && r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		http.ServeContent(w, r, img.ID+img.Ext, img.ModTime, f)
		return
	}
	// Default: proxy-stream. fetchRaw sends the Python-urllib UA
	// with no Referer and Accept-Encoding: identity (the 115 CDN
	// 403s gzip requests); when the IP-bound raw_url signature is
	// rejected with 403 it falls back to OpenList's /d proxy and
	// remembers to use it directly for that file.
	resp, err := ol.fetchRaw(r.Context(), img.RemotePath, r.Header.Get("Range"))
	if err != nil {
		log.Printf("cloud fetch %s error %s", img.RemotePath, redactedErr(err))
		writeErr(w, http.StatusBadGateway, "cannot fetch cloud image")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		log.Printf("cloud fetch %s upstream %d body %q", img.RemotePath, resp.StatusCode, string(b))
		writeErr(w, http.StatusBadGateway, "cloud image fetch failed")
		return
	}
	h := w.Header()
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") {
		// Some CDNs serve images as octet-stream/text/plain; trust
		// the indexed extension instead so browsers render inline.
		ct = imageExts[img.Ext]
	}
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", cache)
	h.Set("Accept-Ranges", "bytes")
	if resp.ContentLength > 0 {
		h.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		h.Set("Content-Range", cr)
	}
	if et := resp.Header.Get("ETag"); et != "" {
		h.Set("ETag", et)
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		h.Set("Last-Modified", lm)
	}
	h.Set("X-Cache", "miss")
	w.WriteHeader(resp.StatusCode)
	// Tee a complete (non-Range) fetch into the disk cache while
	// streaming to the client, so the next request for this image is
	// served locally. Partial/range responses are never cached, and a
	// client disconnect mid-stream discards the temp file.
	var tmp *os.File
	if resp.StatusCode == http.StatusOK && r.Header.Get("Range") == "" {
		tmp = s.diskCache().tempFile(img)
	}
	if tmp == nil {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	n, copyErr := io.Copy(io.MultiWriter(w, tmp), resp.Body)
	if copyErr != nil || (resp.ContentLength > 0 && n != resp.ContentLength) {
		s.diskCache().discard(tmp)
		return
	}
	s.diskCache().commit(img, tmp, n)
}

func uaOrientation(ua string) string {
	ua = strings.ToLower(ua)
	for _, k := range []string{"mobile", "android", "iphone", "ipad", "ipod"} {
		if strings.Contains(ua, k) {
			return "portrait"
		}
	}
	return "landscape"
}

// randomHandler serves a random image; defaultOrientation "" means by UA.
func (s *server) randomHandler(defaultOrientation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orient := defaultOrientation
		if orient == "" {
			orient = uaOrientation(r.UserAgent())
		}
		f := parseFilter(r, orient)
		if defaultOrientation != "" {
			f.strictOrientation = true
		}
		pool := s.filtered(f)
		img := pickRandom(pool)
		if !f.strictOrientation && len(pool) < 20 && len(s.store.Images()) >= 100 && f.orientation != "" {
			f.orientation = ""
			img = pickRandom(s.filtered(f))
		}
		if img == nil && f.orientation != "" {
			// Fall back to any orientation so a small library still answers,
			// unless the caller explicitly asked for an orientation.
			if r.URL.Query().Get("orientation") == "" && defaultOrientation == "" {
				f.orientation = ""
				img = pickRandom(s.filtered(f))
			}
		}
		if img == nil {
			writeErr(w, http.StatusNotFound, "no image matches the filter")
			return
		}
		if r.URL.Query().Get("format") == "json" {
			writeJSON(w, http.StatusOK, imageMeta(img))
			return
		}
		s.serveImage(w, r, img, "no-cache")
	}
}

// handleRandomBatch serves GET /api/random/batch?count=12: up to count
// distinct random image metas in one request, so the homepage thumbnail
// strip does not burn a dozen rate-limit slots per load.
func (s *server) handleRandomBatch(w http.ResponseWriter, r *http.Request) {
	count := queryInt(r, "count", 12, 1, 24)
	pool := s.filtered(parseFilter(r, ""))
	if len(pool) == 0 {
		writeErr(w, http.StatusNotFound, "no image matches the filter")
		return
	}
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if count > len(pool) {
		count = len(pool)
	}
	out := make([]map[string]any, 0, count)
	for _, img := range pool[:count] {
		out = append(out, imageMeta(img))
	}
	writeJSON(w, http.StatusOK, map[string]any{"images": out, "count": len(out)})
}

// handleNamedRandom serves GET /api/{name}: an English slug suffix such
// as /api/beauty, /api/scenery, /api/sky, resolved through the alias
// table (aliases.go) to a folder-tag name; a folder tag that is
// already English matches directly (case-insensitive, spaces and
// underscores equal hyphens). Chinese suffixes (/api/美女) still work
// for compatibility. Matching is exact first, then substring; "random"
// (or 随机) means the whole library. Like /random it adapts orientation
// to the device UA (portrait on phones, landscape on desktops) and
// falls back to any orientation when the matched pool has none in that
// direction, unless ?orientation= is given explicitly.
func (s *server) handleNamedRandom(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	images := s.store.Images()

	var pool []*Image
	if name == "随机" || slugifyName(name) == "random" {
		pool = images
	} else {
		tags := s.matchNames(name)
		if len(tags) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error": "没有名为「" + name + "」的文件夹标签",
				"hint":  "可用 /api/random 全库随机，或换成图库里已有的文件夹标签英文后缀",
				"examples": map[string]any{
					"categories": s.exampleNames(true),
					"tags":       s.exampleNames(false),
				},
			})
			return
		}
		for _, img := range images {
			for _, t := range tags {
				if contains(img.Tags, t) {
					pool = append(pool, img)
					break
				}
			}
		}
	}

	f := parseFilter(r, uaOrientation(r.UserAgent()))
	var matched []*Image
	for _, img := range pool {
		if f.match(img) {
			matched = append(matched, img)
		}
	}
	img := pickRandom(matched)
	if (len(matched) == 0 || (len(matched) < 20 && len(pool) >= 100)) && r.URL.Query().Get("orientation") == "" {
		// Adaptive orientation found nothing in this pool; fall back to
		// any orientation so the suffix still answers.
		f.orientation = ""
		matched = matched[:0]
		for _, im := range pool {
			if f.match(im) {
				matched = append(matched, im)
			}
		}
		img = pickRandom(matched)
	}
	if img == nil {
		writeErr(w, http.StatusNotFound, "no image matches the filter")
		return
	}
	if r.URL.Query().Get("format") == "json" {
		writeJSON(w, http.StatusOK, imageMeta(img))
		return
	}
	s.serveImage(w, r, img, "no-cache")
}

// matchNames resolves a suffix to folder-tag names. Every folder name on
// an image path is a tag, so a match at any depth puts the image in the
// pool. An English slug is first mapped through the alias table
// (beauty -> 美女) and the mapped name plus the raw suffix are both tried,
// so an English-named folder also matches directly. Comparison is
// case-insensitive with spaces/underscores equal to hyphens. Exact
// matches win; otherwise substring matches (either direction) are used.
func (s *server) matchNames(name string) (tags []string) {
	candidates := []string{name}
	slugToName, _ := s.aliasMaps()
	if mapped, ok := slugToName[slugifyName(name)]; ok && mapped != name {
		candidates = append([]string{mapped}, candidates...)
	}
	var tagNames []string
	for _, t := range s.store.TagCounts() {
		tagNames = append(tagNames, t.Name)
	}
	exact := func(n string) bool {
		for _, cand := range candidates {
			if strings.EqualFold(n, cand) || slugifyName(n) == slugifyName(cand) {
				return true
			}
		}
		return false
	}
	for _, n := range tagNames {
		if exact(n) {
			tags = append(tags, n)
		}
	}
	if len(tags) > 0 {
		return tags
	}
	containsName := func(n string) bool {
		ln, sn := strings.ToLower(n), slugifyName(n)
		for _, cand := range candidates {
			lc, sc := strings.ToLower(cand), slugifyName(cand)
			if strings.Contains(ln, lc) || strings.Contains(lc, ln) ||
				strings.Contains(sn, sc) || strings.Contains(sc, sn) {
				return true
			}
		}
		return false
	}
	for _, n := range tagNames {
		if containsName(n) {
			tags = append(tags, n)
		}
	}
	return tags
}

// exampleNames returns up to 10 existing top-level-folder or tag suffixes for
// the not-found hint, preferring English slugs. Names only, never
// filesystem paths.
func (s *server) exampleNames(categories bool) []string {
	_, nameToSlug := s.aliasMaps()
	out := []string{}
	seen := map[string]bool{}
	add := func(n string) {
		slug := exampleSlug(n, nameToSlug)
		if !seen[slug] {
			seen[slug] = true
			out = append(out, slug)
		}
	}
	if categories {
		for _, c := range s.store.CategoryCounts() {
			if n, ok := c["name"].(string); ok {
				add(n)
			}
			if len(out) >= 10 {
				break
			}
		}
		return out
	}
	for _, t := range s.store.TagCounts() {
		add(t.Name)
		if len(out) >= 10 {
			break
		}
	}
	return out
}

func (s *server) handleImage(w http.ResponseWriter, r *http.Request) {
	img := s.store.Image(r.PathValue("id"))
	if img == nil {
		writeErr(w, http.StatusNotFound, "image not found")
		return
	}
	s.serveImage(w, r, img, "public, max-age=86400")
}

func (s *server) handleImageMeta(w http.ResponseWriter, r *http.Request) {
	img := s.store.Image(r.PathValue("id"))
	if img == nil {
		writeErr(w, http.StatusNotFound, "image not found")
		return
	}
	writeJSON(w, http.StatusOK, imageMeta(img))
}

// withSlugs fills each tag's /api/{slug} suffix (alias slug for known
// Chinese folder names, slugified form for ASCII names, otherwise the
// name itself) so clients can build links without the alias table.
func (s *server) withSlugs(tags []nameCount) []nameCount {
	_, nameToSlug := s.aliasMaps()
	for i := range tags {
		tags[i].Slug = exampleSlug(tags[i].Name, nameToSlug)
	}
	return tags
}

func (s *server) handleTags(w http.ResponseWriter, r *http.Request) {
	tags := s.store.TagCounts()
	if q := strings.ToLower(r.URL.Query().Get("q")); q != "" {
		var out []nameCount
		for _, t := range tags {
			if strings.Contains(strings.ToLower(t.Name), q) {
				out = append(out, t)
			}
		}
		tags = out
	}
	if tags == nil {
		tags = []nameCount{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": len(tags), "tags": s.withSlugs(tags)})
}

func (s *server) handleFeaturedTags(w http.ResponseWriter, r *http.Request) {
	limit := queryInt(r, "limit", 20, 1, 200)
	tags := s.store.TagCounts()
	if len(tags) > limit {
		tags = tags[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": len(tags), "tags": s.withSlugs(tags)})
}

func (s *server) handleCategories(w http.ResponseWriter, r *http.Request) {
	cats := s.store.CategoryCounts()
	_, nameToSlug := s.aliasMaps()
	for _, c := range cats {
		if n, ok := c["name"].(string); ok {
			c["slug"] = exampleSlug(n, nameToSlug)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": len(cats), "categories": cats})
}

func (s *server) handleTagPreview(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	imgs := s.filtered(filter{includeTags: []string{name}})
	if len(imgs) == 0 {
		writeErr(w, http.StatusNotFound, "tag not found")
		return
	}
	rand.Shuffle(len(imgs), func(i, j int) { imgs[i], imgs[j] = imgs[j], imgs[i] })
	if len(imgs) > 6 {
		imgs = imgs[:6]
	}
	out := make([]map[string]any, 0, len(imgs))
	for _, img := range imgs {
		out = append(out, map[string]any{"id": img.ID, "url": "/api/image/" + img.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tag": name, "images": out})
}

func queryInt(r *http.Request, key string, def, min, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}

func paginate(total, limit, offset int) map[string]any {
	page := 1
	if limit > 0 {
		page = offset/limit + 1
	}
	totalPages := 0
	if limit > 0 {
		totalPages = (total + limit - 1) / limit
	}
	return map[string]any{
		"total": total, "limit": limit, "offset": offset,
		"page": page, "total_pages": totalPages,
		"has_prev": offset > 0, "has_next": offset+limit < total,
	}
}

func galleryJSON(g *Gallery) map[string]any {
	tags := []string{}
	if g.Path != "" {
		seen := map[string]bool{}
		for _, part := range strings.Split(g.Path, "/") {
			if !seen[part] {
				seen[part] = true
				tags = append(tags, part)
			}
		}
	}
	return map[string]any{
		"id": g.ID, "title": g.Title, "path": g.Path, "source": g.Source,
		"category": g.Category, "tags": tags,
		"image_count": g.ImageCount, "updated_at": g.UpdatedAt.Format(time.RFC3339),
		"cover": g.Cover,
	}
}

func (s *server) handleGalleries(w http.ResponseWriter, r *http.Request) {
	limit := queryInt(r, "limit", 20, 1, 200)
	offset := queryInt(r, "offset", 0, 0, 1<<30)
	q := r.URL.Query()
	cat, tag, kw := q.Get("category"), q.Get("tag"), strings.ToLower(q.Get("q"))
	var all []*Gallery
	for _, g := range s.store.Galleries() {
		if cat != "" && g.Category != cat {
			continue
		}
		if tag != "" && !g.tags[tag] {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(g.Title), kw) &&
			!strings.Contains(strings.ToLower(g.Path), kw) {
			continue
		}
		all = append(all, g)
	}
	resp := paginate(len(all), limit, offset)
	items := []map[string]any{}
	for i := offset; i < len(all) && i < offset+limit; i++ {
		items = append(items, galleryJSON(all[i]))
	}
	resp["galleries"] = items
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) galleryDetail(g *Gallery, limit, offset int) map[string]any {
	imgs := s.store.GalleryImages(g)
	resp := galleryJSON(g)
	page := paginate(len(imgs), limit, offset)
	for k, v := range page {
		resp[k] = v
	}
	items := []map[string]any{}
	for i := offset; i < len(imgs) && i < offset+limit; i++ {
		items = append(items, imageMeta(imgs[i]))
	}
	resp["images"] = items
	return resp
}

func (s *server) handleGallery(w http.ResponseWriter, r *http.Request) {
	g := s.store.Gallery(r.PathValue("id"))
	if g == nil {
		writeErr(w, http.StatusNotFound, "gallery not found")
		return
	}
	limit := queryInt(r, "limit", 100, 1, 1000)
	offset := queryInt(r, "offset", 0, 0, 1<<30)
	writeJSON(w, http.StatusOK, s.galleryDetail(g, limit, offset))
}

func (s *server) handleGalleryRandom(w http.ResponseWriter, r *http.Request) {
	galleries := s.store.Galleries()
	if cat := r.URL.Query().Get("category"); cat != "" {
		var kept []*Gallery
		for _, g := range galleries {
			if g.Category == cat {
				kept = append(kept, g)
			}
		}
		galleries = kept
	}
	if len(galleries) == 0 {
		writeErr(w, http.StatusNotFound, "no gallery found")
		return
	}
	g := galleries[rand.IntN(len(galleries))]
	writeJSON(w, http.StatusOK, s.galleryDetail(g, 100, 0))
}

func (s *server) handleSiteConfig(w http.ResponseWriter, r *http.Request) {
	images, galleries, categories, tags := s.store.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"name": s.siteNameValue(), "announcement": s.announcementValue(),
		// First deployment: no admin account yet, homepage prompts
		// registration instead of leaving users to find /admin.
		"needs_setup": !s.admin().initialized(),
		"stats": map[string]any{
			"images": images, "galleries": galleries,
			"categories": categories, "tags": tags,
		},
		"preview_interval_sec": s.currentSettings().PreviewIntervalSec,
		"metrics":              s.statsSummary(),
		"ai":                   s.aiProgress(),
	})
}

func (s *server) handleFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string `json:"name"`
		Contact string `json:"contact"`
		Message string `json:"message"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if err := dec.Decode(&body); err != nil || strings.TrimSpace(body.Message) == "" {
		writeErr(w, http.StatusBadRequest, "message is required")
		return
	}
	if len(body.Message) > 2000 || len(body.Name) > 100 || len(body.Contact) > 200 {
		writeErr(w, http.StatusBadRequest, "field too long")
		return
	}
	record := map[string]any{
		"time": time.Now().Format(time.RFC3339), "ip": clientIP(r),
		"name": body.Name, "contact": body.Contact, "message": body.Message,
	}
	line, _ := json.Marshal(record)
	s.feedbackMu.Lock()
	defer s.feedbackMu.Unlock()
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "cannot save feedback")
		return
	}
	f, err := os.OpenFile(filepath.Join(s.dataDir, "feedback.jsonl"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "cannot save feedback")
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		writeErr(w, http.StatusInternalServerError, "cannot save feedback")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
