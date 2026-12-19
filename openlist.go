package main

// OpenList cloud-drive image source. The library can be read from an
// OpenList instance over its HTTP API instead of (or in addition to) the
// local picture directory. Authentication is by API token only; the token
// is never logged or sent to the frontend.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type openListConfig struct {
	BaseURL string // e.g. https://pan.example.com (no trailing slash)
	Token   string // API token (only supported credential)
	Dir     string // remote root directory, default "/"
}

type openListClient struct {
	cfg  openListConfig
	http *http.Client // API calls (bounded by a total timeout)
	// rawHTTP fetches signed image URLs. No total timeout: proxy
	// streaming a large image may legitimately take a while; the
	// request context (client disconnect) bounds it instead.
	rawHTTP *http.Client

	rawMu    sync.Mutex
	rawCache map[string]rawEntry
}

type rawEntry struct {
	url string
	exp time.Time
}

func newOpenListClient(cfg openListConfig) *openListClient {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.Dir == "" {
		cfg.Dir = "/"
	}
	if !strings.HasPrefix(cfg.Dir, "/") {
		cfg.Dir = "/" + cfg.Dir
	}
	cfg.Dir = path.Clean(cfg.Dir)
	// DisableCompression: Go's transport otherwise adds
	// Accept-Encoding: gzip automatically, and the 115 CDN answers
	// 403 to any request carrying it (measured). Signed image URLs
	// must be fetched uncompressed.
	rawTransport := http.DefaultTransport.(*http.Transport).Clone()
	rawTransport.DisableCompression = true
	// Force HTTP/1.1: even with identity encoding and the
	// Python-urllib UA, the 115 CDN still 403s Go's HTTP/2
	// requests (suspected TLS/HTTP2 fingerprinting). A non-nil
	// empty TLSNextProto disables HTTP/2 negotiation entirely.
	rawTransport.ForceAttemptHTTP2 = false
	rawTransport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return &openListClient{
		cfg:      cfg,
		http:     &http.Client{Timeout: 30 * time.Second},
		rawHTTP:  &http.Client{Transport: rawTransport},
		rawCache: map[string]rawEntry{},
	}
}

// hostLabel is a log-safe description of the instance (no credentials,
// no userinfo, no query).
func (c *openListClient) hostLabel() string {
	if u, err := url.Parse(c.cfg.BaseURL); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return "openlist"
}

type olEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type olError struct {
	code    int
	message string
}

func (e *olError) Error() string {
	return fmt.Sprintf("openlist api code %d: %s", e.code, e.message)
}

// do performs one API call with the configured API token. The returned
// error never contains the token.
func (c *openListClient) do(ctx context.Context, apiPath string, body any, out any) error {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+apiPath, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", c.cfg.Token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("openlist request %s: %w", apiPath, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	var env olEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("openlist %s: bad response (http %d)", apiPath, resp.StatusCode)
	}
	if env.Code != 200 {
		return &olError{code: env.Code, message: env.Message}
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("openlist %s: %w", apiPath, err)
		}
	}
	return nil
}

type olEntry struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	IsDir    bool      `json:"is_dir"`
	Modified time.Time `json:"modified"`
}

// listDir returns all entries of one remote directory, following pagination.
func (c *openListClient) listDir(ctx context.Context, dir string) ([]olEntry, error) {
	var all []olEntry
	for page := 1; ; page++ {
		var data struct {
			Content []olEntry `json:"content"`
			Total   int       `json:"total"`
		}
		body := map[string]any{
			"path": dir, "password": "", "page": page,
			"per_page": 1000, "refresh": false,
		}
		if err := c.do(ctx, "/api/fs/list", body, &data); err != nil {
			return nil, err
		}
		all = append(all, data.Content...)
		if len(data.Content) == 0 || len(all) >= data.Total {
			return all, nil
		}
	}
}

// scanImages recursively lists the configured remote directory and builds
// image records. Directory layout maps like the local source, relative to
// OPENLIST_DIR: every folder name on the path is a tag, exactly like the
// local source; the top folder is the compatibility category and each
// folder is also a gallery.
// Hidden entries are skipped; subdirectories that cannot be listed (for
// example password-protected) are skipped, but a failure listing the root
// directory is returned as an error so the caller can keep the old index.
func (c *openListClient) scanImages(ctx context.Context) ([]*Image, error) {
	root := c.cfg.Dir
	var (
		mu     sync.Mutex
		images []*Image
		wg     sync.WaitGroup
		sem    = make(chan struct{}, 8)
	)
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := c.listDir(ctx, dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name == "" || strings.HasPrefix(e.Name, ".") {
				continue
			}
			full := path.Join(dir, e.Name)
			if e.IsDir {
				wg.Add(1)
				go func(sub string) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					if err := walk(sub); err != nil {
						// Password-protected or otherwise unreadable
						// subdirectory: skip it, keep the rest.
						log.Printf("openlist: skip directory %s: %v", sub, err)
					}
				}(full)
				continue
			}
			ext := strings.ToLower(path.Ext(e.Name))
			if _, ok := imageExts[ext]; !ok {
				continue
			}
			rel := strings.TrimPrefix(full, strings.TrimSuffix(root, "/")+"/")
			if root == "/" {
				rel = strings.TrimPrefix(full, "/")
			}
			category, gallery, galleryPath, folders, tags := classifyPath(strings.Split(rel, "/"))
			img := &Image{
				ID:          hashID("openlist:" + full),
				RelPath:     rel,
				Source:      "openlist",
				RemotePath:  full,
				Category:    category,
				Folders:     folders,
				GalleryID:   galleryID("openlist", galleryPath),
				GalleryName: gallery,
				GalleryPath: galleryPath,
				Tags:        tags,
				Orientation: "unknown", // dimensions probed later, see dims.go
				Size:        e.Size,
				ModTime:     e.Modified,
				Ext:         ext,
			}
			mu.Lock()
			images = append(images, img)
			mu.Unlock()
		}
		return nil
	}
	if err := walk(root); err != nil {
		wg.Wait()
		return nil, err
	}
	wg.Wait()
	sort.Slice(images, func(i, j int) bool { return images[i].RemotePath < images[j].RemotePath })
	return images, nil
}

// rawURL resolves a remote file to its direct download URL via /api/fs/get,
// cached until shortly before the signed URL expires (15 minutes at most,
// earlier when the signature carries an expiry timestamp).
func (c *openListClient) rawURL(ctx context.Context, remotePath string) (string, error) {
	return c.rawURLMode(ctx, remotePath, false)
}

// rawURLMode is rawURL with an option to bypass (and replace) the cache,
// used to recover when a cached signed URL is rejected upstream (403).
func (c *openListClient) rawURLMode(ctx context.Context, remotePath string, force bool) (string, error) {
	if !force {
		c.rawMu.Lock()
		if e, ok := c.rawCache[remotePath]; ok && time.Now().Before(e.exp) {
			c.rawMu.Unlock()
			return e.url, nil
		}
		c.rawMu.Unlock()
	}

	var data struct {
		RawURL string `json:"raw_url"`
	}
	body := map[string]any{"path": remotePath, "password": ""}
	if err := c.do(ctx, "/api/fs/get", body, &data); err != nil {
		return "", err
	}
	if data.RawURL == "" {
		return "", fmt.Errorf("openlist: empty raw_url for %s", remotePath)
	}
	exp := time.Now().Add(15 * time.Minute)
	if u, err := url.Parse(data.RawURL); err == nil {
		if sign := u.Query().Get("sign"); sign != "" {
			if i := strings.LastIndex(sign, ":"); i >= 0 {
				if ts, err := strconv.ParseInt(sign[i+1:], 10, 64); err == nil && ts > 0 {
					if signExp := time.Unix(ts, 0).Add(-time.Minute); signExp.Before(exp) {
						exp = signExp
					}
				}
			}
		}
	}
	c.rawMu.Lock()
	c.rawCache[remotePath] = rawEntry{url: data.RawURL, exp: exp}
	c.rawMu.Unlock()
	return data.RawURL, nil
}

// fetchRaw GETs the signed URL for remotePath server-side (proxy
// streaming / processing), forwarding the client's Range header when
// given. It sends User-Agent: Python-urllib/3.13, no Referer, and
// Accept-Encoding: identity. Measured against the 115 CDN: any
// request carrying Accept-Encoding: gzip (which Go adds by default)
// gets 403, so compression is disabled on rawHTTP and identity is
// set explicitly here as a second guard. On an upstream 403 — stale
// signature — it refreshes
// the signed URL once (bypassing the cache) and retries.
// The caller owns resp.Body and must close it. A non-2xx final status
// is returned as-is for the caller to map to an error.
func (c *openListClient) fetchRaw(ctx context.Context, remotePath, rangeHeader string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		raw, err := c.rawURLMode(ctx, remotePath, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Python-urllib/3.13")
		req.Header.Set("Accept-Encoding", "identity")
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		resp, err := c.rawHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusForbidden && attempt == 0 {
			// Drain a little so the connection can be reused, then
			// retry once with a freshly signed URL.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			continue
		}
		return resp, nil
	}
}
