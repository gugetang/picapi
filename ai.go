package main

// AI image tagging. When enabled (AI_ENABLED + AI_API_KEY, or the admin
// settings page), a background pass sends each not-yet-recognized image
// to a vision model and stores the returned tags. Two provider protocols
// are supported:
//
// - "openai": OpenAI-compatible chat completions
// (POST {AI_BASE_URL}/chat/completions, Bearer key,
// default base https://api.openai.com/v1, model gpt-4o-mini).
// Any compatible gateway (OpenRouter, 硅基流动, local vLLM,...)
// works by pointing AI_BASE_URL/AI_MODEL at it.
// - "anthropic": Claude Messages API
// (POST {AI_BASE_URL}/v1/messages, x-api-key + anthropic-version
// headers, default base https://api.anthropic.com,
// model claude-haiku-4-5).
//
// Images are shrunk to a 512px long edge and sent as base64 JPEG (cloud
// images are fetched through this server first; webp that the standard
// library cannot decode is sent as the original bytes, avif falls back
// to the cloud direct URL or is skipped and marked). The prompt asks the
// model to pick 1-5 tags from the preset table (the same names as the
// /api/{slug} alias table, so /api/beauty hits AI-tagged 美女 images)
// plus at most 2 free tags, returned as a JSON array.
//
// Results persist in DATA_DIR/ai-tags.json keyed by source+path and
// validated by size+modification time, so restarts and rescans never
// re-recognize an unchanged image. AI tags merge with folder tags in the
// index (/v1/tags, /api/{slug}, filters, meta "tags"; meta also carries
// them separately as "ai_tags"). Failures retry up to 3 attempts with
// backoff. AI_DAILY_LIMIT caps API calls per day (0 = unlimited) as a
// cost guard; with the switch off or no key, nothing runs.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	aiMaxEdge       = 512 // shrink long edge to this before sending
	aiMaxAttempts   = 3
	aiJPEGQuality   = 80
	aiOriginalLimit = 8 << 20 // max original bytes sent unshrunk (webp)
)

// aiRetryBackoff is the base delay before a failed image is retried
// (multiplied by the attempt count). A var so tests can shrink it.
var aiRetryBackoff = time.Minute

// aiPresetTags is the tag table offered to the model: the folder-tag
// names from the alias table (minus 随机/默认), so AI tags line up with
// the /api/{slug} suffixes.
func aiPresetTags() []string {
	out := make([]string, 0, len(builtinAliases))
	for _, p := range builtinAliases {
		if p[0] == "随机" || p[0] == "默认" {
			continue
		}
		out = append(out, p[0])
	}
	return out
}

func aiPrompt() string {
	return "你是图片分类助手。看这张图片，从下面的标签表中选出最符合的 1-5 个标签，" +
		"另外可以补充最多 2 个标签表之外的自由标签（简短中文词）。" +
		"只返回一个 JSON 数组，例如 [\"风景\",\"天空\"]，不要解释、不要代码块。\n标签表：" +
		strings.Join(aiPresetTags(), "、")
}

// ---- resolved AI configuration ----

type aiConfig struct {
	Enabled     bool
	Provider    string // "openai" or "anthropic"
	BaseURL     string
	APIKey      string
	Model       string
	Concurrency int
	DailyLimit  int
}

// aiSettings resolves the AI configuration with provider defaults.
func (s *server) aiSettings() aiConfig {
	cfg := s.currentSettings()
	out := aiConfig{
		Enabled:     cfg.AIEnabled,
		Provider:    cfg.AIProvider,
		BaseURL:     strings.TrimRight(strings.TrimSpace(cfg.AIBaseURL), "/"),
		APIKey:      cfg.AIAPIKey,
		Model:       strings.TrimSpace(cfg.AIModel),
		Concurrency: cfg.AIConcurrency,
		DailyLimit:  cfg.AIDailyLimit,
	}
	if out.Provider != "anthropic" {
		out.Provider = "openai"
	}
	if out.BaseURL == "" {
		if out.Provider == "anthropic" {
			out.BaseURL = "https://api.anthropic.com"
		} else {
			out.BaseURL = "https://api.openai.com/v1"
		}
	}
	if out.Model == "" {
		if out.Provider == "anthropic" {
			out.Model = "claude-haiku-4-5"
		} else {
			out.Model = "gpt-4o-mini"
		}
	}
	if out.Concurrency < 1 {
		out.Concurrency = 2
	}
	if out.Concurrency > 16 {
		out.Concurrency = 16
	}
	return out
}

// ready reports whether tagging may run: switch on and key present.
func (c aiConfig) ready() bool { return c.Enabled && c.APIKey != "" }

// ---- persistent results (DATA_DIR/ai-tags.json) ----

type aiEntry struct {
	Tags     []string `json:"tags,omitempty"`
	Size     int64    `json:"size"`
	ModUnix  int64    `json:"mod"`
	Done     bool     `json:"done,omitempty"`    // recognized (or skipped)
	Skipped  bool     `json:"skipped,omitempty"` // unsupported format, no tags
	Attempts int      `json:"attempts,omitempty"`
	FailedAt int64    `json:"failed_at,omitempty"`
}

func (e aiEntry) validFor(img *Image) bool {
	return e.Size == img.Size && e.ModUnix == img.ModTime.Unix()
}

type aiTagFile struct {
	Entries map[string]aiEntry `json:"entries"`
	Daily   struct {
		Date  string `json:"date"`
		Count int    `json:"count"`
	} `json:"daily"`
}

type aiTagCache struct {
	mu       sync.Mutex
	path     string // "" = in-memory only
	entries  map[string]aiEntry
	day      string
	dayCount int
	dirty    bool
	lastSave time.Time
}

func newAITagCache() *aiTagCache {
	return &aiTagCache{entries: map[string]aiEntry{}}
}

// aiKey identifies an image across scans: source + path. The entry's
// size+modification time validate that it is still the same file.
func aiKey(img *Image) string {
	if img.Source == "openlist" {
		return "openlist:" + img.RemotePath
	}
	return "local:" + img.RelPath
}

func (c *aiTagCache) load(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path = path
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var f aiTagFile
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("ai tags cache %s: %w", path, err)
	}
	if f.Entries != nil {
		c.entries = f.Entries
	}
	c.day, c.dayCount = f.Daily.Date, f.Daily.Count
	return nil
}

func (c *aiTagCache) get(img *Image) (aiEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[aiKey(img)]
	if !ok || !e.validFor(img) {
		return aiEntry{}, false
	}
	return e, true
}

// needsTagging reports whether the image still wants an AI pass: never
// recognized, or failed fewer than aiMaxAttempts times and the backoff
// has elapsed.
func (c *aiTagCache) needsTagging(img *Image) bool {
	e, ok := c.get(img)
	if !ok {
		return true
	}
	if e.Done || e.Attempts >= aiMaxAttempts {
		return false
	}
	if e.FailedAt == 0 {
		return true
	}
	wait := aiRetryBackoff * time.Duration(e.Attempts)
	return time.Since(time.Unix(e.FailedAt, 0)) >= wait
}

func (c *aiTagCache) set(img *Image, e aiEntry) {
	e.Size, e.ModUnix = img.Size, img.ModTime.Unix()
	c.mu.Lock()
	c.entries[aiKey(img)] = e
	c.dirty = true
	c.mu.Unlock()
	c.maybeSave(false)
}

// reserveDaily counts one API call against today's limit. It returns
// false (without counting) when the limit is already reached.
func (c *aiTagCache) reserveDaily(limit int) bool {
	today := time.Now().Format("2006-01-02")
	c.mu.Lock()
	if c.day != today {
		c.day, c.dayCount = today, 0
		c.dirty = true
	}
	if limit > 0 && c.dayCount >= limit {
		c.mu.Unlock()
		return false
	}
	c.dayCount++
	c.dirty = true
	c.mu.Unlock()
	c.maybeSave(false)
	return true
}

func (c *aiTagCache) todayCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.day != time.Now().Format("2006-01-02") {
		return 0
	}
	return c.dayCount
}

func (c *aiTagCache) maybeSave(force bool) {
	c.mu.Lock()
	if c.path == "" || !c.dirty || (!force && time.Since(c.lastSave) < 5*time.Second) {
		c.mu.Unlock()
		return
	}
	f := aiTagFile{Entries: c.entries}
	f.Daily.Date, f.Daily.Count = c.day, c.dayCount
	data, err := json.Marshal(f)
	path := c.path
	c.dirty = false
	c.lastSave = time.Now()
	c.mu.Unlock()
	if err != nil {
		log.Printf("ai tags cache: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("ai tags cache: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("ai tags cache: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("ai tags cache: %v", err)
	}
}

// enableAITags loads persisted AI results so cached tags merge into the
// index from the first scan. Called once at startup.
func (s *Store) enableAITags(dataDir string) error {
	s.aiOn = true
	return s.aiTags.load(filepath.Join(dataDir, "ai-tags.json"))
}

// mergeAITags folds cached AI tags into an index copy: img.AITags holds
// them alone, img.Tags is folder tags + AI tags deduplicated.
func (s *Store) mergeAITags(img *Image) {
	if img.AITags == nil {
		img.AITags = []string{}
	}
	if !s.aiOn {
		return
	}
	e, ok := s.aiTags.get(img)
	if !ok || !e.Done || len(e.Tags) == 0 {
		return
	}
	img.AITags = append([]string{}, e.Tags...)
	seen := map[string]bool{}
	for _, t := range img.Tags {
		seen[t] = true
	}
	for _, t := range e.Tags {
		if !seen[t] {
			seen[t] = true
			img.Tags = append(img.Tags, t)
		}
	}
}

// refreshAITags rebuilds the index with the latest cached AI tags after
// a tagging batch, so new tags are searchable without waiting for a
// rescan. Copies are swapped in; concurrent readers never race.
func (s *Store) refreshAITags() {
	if !s.aiOn {
		return
	}
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	current := s.Images()
	images := make([]*Image, 0, len(current))
	for _, img := range current {
		cp := *img
		// Recompute from folder tags so stale AI tags never linger.
		cp.Tags = append([]string{}, cp.Folders...)
		seen := map[string]bool{}
		dedup := cp.Tags[:0]
		for _, t := range cp.Tags {
			if !seen[t] {
				seen[t] = true
				dedup = append(dedup, t)
			}
		}
		cp.Tags = dedup
		cp.AITags = nil
		s.mergeAITags(&cp)
		images = append(images, &cp)
	}
	s.buildIndex(images)
}

// aiProgress counts recognition state over the current index.
func (s *server) aiProgress() map[string]any {
	cfg := s.aiSettings()
	images := s.store.Images()
	tagged, failed := 0, 0
	for _, img := range images {
		e, ok := s.store.aiTags.get(img)
		if !ok {
			continue
		}
		switch {
		case e.Done && !e.Skipped:
			tagged++
		case !e.Done && e.Attempts >= aiMaxAttempts:
			failed++
		}
	}
	return map[string]any{
		"enabled": cfg.Enabled, "provider": cfg.Provider, "model": cfg.Model,
		"total": len(images), "tagged": tagged, "failed": failed,
		"pending":     len(images) - tagged - failed,
		"today":       s.store.aiTags.todayCount(),
		"daily_limit": cfg.DailyLimit,
	}
}

// ---- background tagging pass ----

// kickAI starts a background tagging pass when AI is enabled with a key
// and no pass is already running. Called after scans and settings saves.
func (s *server) kickAI() {
	if s.store == nil || !s.aiSettings().ready() {
		return
	}
	s.aiMu.Lock()
	if s.aiRunning {
		s.aiMu.Unlock()
		return
	}
	s.aiRunning = true
	s.aiWG.Add(1)
	s.aiMu.Unlock()
	go func() {
		defer s.aiWG.Done()
		defer func() {
			s.aiMu.Lock()
			s.aiRunning = false
			s.aiMu.Unlock()
		}()
		s.runAITagging()
	}()
}

// waitAI blocks until the background pass finishes (tests).
func (s *server) waitAI() { s.aiWG.Wait() }

func (s *server) runAITagging() {
	attempted := map[string]bool{}
	for {
		cfg := s.aiSettings()
		if !cfg.ready() {
			return // switched off or key removed mid-pass
		}
		var todo []*Image
		for _, img := range s.store.Images() {
			key := aiKey(img)
			if attempted[key] || !s.store.aiTags.needsTagging(img) {
				continue
			}
			attempted[key] = true
			todo = append(todo, img)
		}
		if len(todo) == 0 {
			break
		}
		log.Printf("ai tagging: %d images pending (%s %s)", len(todo), cfg.Provider, cfg.Model)
		if !s.tagBatch(cfg, todo) {
			break // daily limit reached
		}
		s.store.refreshAITags()
	}
	s.store.refreshAITags()
	s.store.aiTags.maybeSave(true)
}

// tagBatch recognizes todo with cfg.Concurrency workers. It returns
// false when the daily limit stopped the batch early.
func (s *server) tagBatch(cfg aiConfig, todo []*Image) bool {
	jobs := make(chan *Image)
	var wg sync.WaitGroup
	var mu sync.Mutex
	limitHit := false
	done := 0
	for i := 0; i < cfg.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for img := range jobs {
				if !s.store.aiTags.reserveDaily(cfg.DailyLimit) {
					mu.Lock()
					limitHit = true
					mu.Unlock()
					continue
				}
				s.tagOne(cfg, img)
				mu.Lock()
				done++
				refresh := done%25 == 0
				mu.Unlock()
				if refresh {
					s.store.refreshAITags()
				}
			}
		}()
	}
	for _, img := range todo {
		jobs <- img
	}
	close(jobs)
	wg.Wait()
	if limitHit {
		log.Printf("ai tagging: daily limit %d reached, pausing until tomorrow", cfg.DailyLimit)
	}
	return !limitHit
}

// tagOne recognizes one image and records the outcome. The daily call
// was already reserved by the caller.
func (s *server) tagOne(cfg aiConfig, img *Image) {
	prev, _ := s.store.aiTags.get(img)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	payload, err := s.aiImagePayload(ctx, img)
	if err != nil {
		if err == errAISkip {
			s.store.aiTags.set(img, aiEntry{Done: true, Skipped: true})
			return
		}
		s.aiFail(img, prev, err)
		return
	}
	tags, err := callVisionModel(ctx, cfg, payload)
	if err != nil {
		s.aiFail(img, prev, err)
		return
	}
	s.store.aiTags.set(img, aiEntry{Tags: tags, Done: true})
}

func (s *server) aiFail(img *Image, prev aiEntry, err error) {
	attempts := prev.Attempts + 1
	log.Printf("ai tagging: %s attempt %d/%d failed: %v",
		img.RelPath, attempts, aiMaxAttempts, err)
	s.store.aiTags.set(img, aiEntry{
		Attempts: attempts, FailedAt: time.Now().Unix(),
	})
}

var errAISkip = fmt.Errorf("unsupported image format for AI tagging")

// aiPayload is one image prepared for the vision model: either base64
// bytes with a media type, or a direct URL (cloud avif).
type aiPayload struct {
	mediaType string
	base64    string
	url       string
}

// aiImagePayload fetches the image (local file or cloud proxy fetch),
// shrinks decodable formats to a 512px long-edge JPEG, and base64s it.
// Webp (undecodable with the standard library) goes as original bytes;
// avif goes as the cloud direct URL when available, else errAISkip.
func (s *server) aiImagePayload(ctx context.Context, img *Image) (aiPayload, error) {
	if img.Ext == ".avif" {
		if img.Source == "openlist" {
			if ol := s.openlistClient(); ol != nil {
				if raw, err := ol.rawURL(ctx, img.RemotePath); err == nil {
					return aiPayload{url: raw}, nil
				}
			}
		}
		return aiPayload{}, errAISkip
	}
	data, err := s.fetchOriginal(ctx, img)
	if err != nil {
		return aiPayload{}, err
	}
	if len(data) > maxTransformBytes {
		return aiPayload{}, errAISkip
	}
	if !decodableExt(img.Ext) { // webp: send original bytes as-is
		if len(data) > aiOriginalLimit {
			return aiPayload{}, errAISkip
		}
		return aiPayload{
			mediaType: "image/webp",
			base64:    base64.StdEncoding.EncodeToString(data),
		}, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return aiPayload{}, errAISkip
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || int64(w)*int64(h) > maxTransformPixels {
		return aiPayload{}, errAISkip
	}
	ow, oh := w, h
	if long := math.Max(float64(w), float64(h)); long > aiMaxEdge {
		scale := aiMaxEdge / long
		ow = max(1, int(math.Round(float64(w)*scale)))
		oh = max(1, int(math.Round(float64(h)*scale)))
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, resizeBilinear(src, b, ow, oh),
		&jpeg.Options{Quality: aiJPEGQuality}); err != nil {
		return aiPayload{}, err
	}
	return aiPayload{
		mediaType: "image/jpeg",
		base64:    base64.StdEncoding.EncodeToString(buf.Bytes()),
	}, nil
}

// ---- provider calls ----

var aiHTTPClient = &http.Client{Timeout: 90 * time.Second}

func callVisionModel(ctx context.Context, cfg aiConfig, p aiPayload) ([]string, error) {
	var text string
	var err error
	if cfg.Provider == "anthropic" {
		text, err = callAnthropic(ctx, cfg, p)
	} else {
		text, err = callOpenAI(ctx, cfg, p)
	}
	if err != nil {
		return nil, err
	}
	tags := parseAITags(text)
	if len(tags) == 0 {
		return nil, fmt.Errorf("ai returned no tags: %.100q", text)
	}
	return tags, nil
}

func aiPost(ctx context.Context, url string, headers map[string]string, body any) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := aiHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// Body may echo the request; keep only a short prefix and never
		// the API key (it is in headers, not the body).
		return nil, fmt.Errorf("ai api http %d: %.200s", resp.StatusCode, out)
	}
	return out, nil
}

// callOpenAI posts to an OpenAI-compatible /chat/completions endpoint.
func callOpenAI(ctx context.Context, cfg aiConfig, p aiPayload) (string, error) {
	imageURL := p.url
	if imageURL == "" {
		imageURL = "data:" + p.mediaType + ";base64," + p.base64
	}
	body := map[string]any{
		"model": cfg.Model, "temperature": 0, "max_tokens": 200,
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": aiPrompt()},
				map[string]any{"type": "image_url",
					"image_url": map[string]any{"url": imageURL}},
			},
		}},
	}
	out, err := aiPost(ctx, cfg.BaseURL+"/chat/completions",
		map[string]string{"Authorization": "Bearer " + cfg.APIKey}, body)
	if err != nil {
		return "", err
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", fmt.Errorf("ai api bad response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("ai api returned no choices")
	}
	return resp.Choices[0].Message.Content, nil
}

// callAnthropic posts to the Claude Messages API. AI_BASE_URL may be
// the API root (https://api.anthropic.com) or already end in /v1.
func callAnthropic(ctx context.Context, cfg aiConfig, p aiPayload) (string, error) {
	var source map[string]any
	if p.url != "" {
		source = map[string]any{"type": "url", "url": p.url}
	} else {
		source = map[string]any{
			"type": "base64", "media_type": p.mediaType, "data": p.base64,
		}
	}
	body := map[string]any{
		"model": cfg.Model, "max_tokens": 200, "temperature": 0,
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": source},
				map[string]any{"type": "text", "text": aiPrompt()},
			},
		}},
	}
	url := cfg.BaseURL + "/v1/messages"
	if strings.HasSuffix(cfg.BaseURL, "/v1") {
		url = cfg.BaseURL + "/messages"
	}
	out, err := aiPost(ctx, url, map[string]string{
		"x-api-key":         cfg.APIKey,
		"anthropic-version": "2023-06-01",
	}, body)
	if err != nil {
		return "", err
	}
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", fmt.Errorf("ai api bad response: %w", err)
	}
	var parts []string
	for _, c := range resp.Content {
		if c.Type == "text" && c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("ai api returned no text content")
	}
	return strings.Join(parts, "\n"), nil
}

// parseAITags extracts tags from the model reply tolerantly: a JSON
// array anywhere in the text (code fences included), otherwise a
// delimiter-separated list. Tags are trimmed, deduplicated, length-
// capped, and limited to 7 (5 preset + 2 free).
func parseAITags(text string) []string {
	var raw []string
	if i, j := strings.Index(text, "["), strings.LastIndex(text, "]"); i >= 0 && j > i {
		_ = json.Unmarshal([]byte(text[i:j+1]), &raw)
	}
	if len(raw) == 0 {
		fields := strings.FieldsFunc(text, func(r rune) bool {
			switch r {
			case ',', '，', '、', ';', '；', '\n', '\r', '\t', ' ', '·', '|', '/':
				return true
			}
			return false
		})
		raw = fields
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range raw {
		t = strings.Trim(t, " \t\r\n\"'“”‘’#[]()（）")
		if t == "" || len([]rune(t)) > 20 || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= 7 {
			break
		}
	}
	return out
}
