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
	url  string
	sign string // OpenList download sign from fs/get, for the /d proxy
	exp  time.Time
	// useProxy marks files whose raw_url is rejected when fetched
	// directly (the 115 signature is bound to the IP that obtained
	// it, so a container fetching it gets 403 invalid signature).
	// Such files go straight through OpenList's /d proxy instead of
	// paying a doomed raw_url attempt on every request.
	useProxy bool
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
	// requests (suspected TLS/HTTP2 fingerprinting), and the
	// OpenList /d proxy answers with HTTP/2 frames that Go then
	// rejects as a malformed HTTP response. An empty TLSNextProto
	// alone is not enough: Clone() of DefaultTransport carries a
	// TLSClientConfig whose NextProtos still advertises "h2", so
	// ALPN can still negotiate HTTP/2. Pin NextProtos to http/1.1
	// only. RootCAs stays nil, so system roots are used as usual.
	rawTransport.ForceAttemptHTTP2 = false
	rawTransport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	rawTransport.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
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
// earlier when the signature carries an expiry timestamp). This is the
// redirect-mode URL; it is returned unchanged even for files marked
// useProxy (that mark only steers server-side proxy fetching).
func (c *openListClient) rawURL(ctx context.Context, remotePath string) (string, error) {
	entry, _, err := c.rawEntryMode(ctx, remotePath, false)
	if err != nil {
		return "", err
	}
	return entry.url, nil
}

// rawEntryMode returns the cached fs/get result (raw_url + sign) for a
// file, fetching it via /api/fs/get when missing/expired or when force
// bypasses the cache. The bool reports whether the entry came from cache.
func (c *openListClient) rawEntryMode(ctx context.Context, remotePath string, force bool) (rawEntry, bool, error) {
	if !force {
		c.rawMu.Lock()
		if e, ok := c.rawCache[remotePath]; ok && time.Now().Before(e.exp) {
			c.rawMu.Unlock()
			return e, true, nil
		}
		c.rawMu.Unlock()
	}

	var data struct {
		RawURL string `json:"raw_url"`
		Sign   string `json:"sign"`
	}
	body := map[string]any{"path": remotePath, "password": ""}
	if err := c.do(ctx, "/api/fs/get", body, &data); err != nil {
		return rawEntry{}, false, err
	}
	if data.RawURL == "" {
		return rawEntry{}, false, fmt.Errorf("openlist: empty raw_url for %s", remotePath)
	}
	entry := rawEntry{
		url:  data.RawURL,
		sign: data.Sign,
		exp:  signExpiry(data.Sign, data.RawURL),
	}
	c.rawMu.Lock()
	// A forced refresh replaces url/sign but keeps a useProxy mark:
	// the file is known to reject direct fetching regardless of which
	// fresh signature it carries.
	if old, ok := c.rawCache[remotePath]; ok && old.useProxy {
		entry.useProxy = true
	}
	c.rawCache[remotePath] = entry
	c.rawMu.Unlock()
	return entry, false, nil
}

// signExpiry caps the cache lifetime at 15 minutes, or just before the
// signature's own expiry timestamp ("hash:unix") when it carries one.
// The OpenList sign is preferred; the raw_url's sign query is a fallback
// for instances that do not return a separate sign field.
func signExpiry(sign, rawURL string) time.Time {
	exp := time.Now().Add(15 * time.Minute)
	candidates := []string{sign}
	if u, err := url.Parse(rawURL); err == nil {
		candidates = append(candidates, u.Query().Get("sign"))
	}
	for _, s := range candidates {
		if i := strings.LastIndex(s, ":"); i >= 0 {
			if ts, err := strconv.ParseInt(s[i+1:], 10, 64); err == nil && ts > 0 {
				if signExp := time.Unix(ts, 0).Add(-time.Minute); signExp.Before(exp) {
					exp = signExp
				}
			}
		}
	}
	return exp
}

// downloadProxyURL builds OpenList's proxied-download URL for a file:
// {base}/d<path>?sign=<sign>. Path segments are escaped individually so
// spaces, '#' and non-ASCII names survive; '/' separators stay literal.
func (c *openListClient) downloadProxyURL(remotePath, sign string) string {
	parts := strings.Split(strings.Trim(remotePath, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	u := c.cfg.BaseURL + "/d/" + strings.Join(parts, "/")
	if sign != "" {
		u += "?sign=" + url.QueryEscape(sign)
	}
	return u
}

// markUseProxy records that direct raw_url fetching is rejected for this
// file, so later fetches go straight to the /d proxy.
func (c *openListClient) markUseProxy(remotePath string) {
	c.rawMu.Lock()
	if e, ok := c.rawCache[remotePath]; ok {
		e.useProxy = true
		c.rawCache[remotePath] = e
	}
	c.rawMu.Unlock()
}

// fetchURL GETs one signed/proxy URL server-side, forwarding the client's
// Range header when given. It sends User-Agent: Python-urllib/3.13, no
// Referer, and Accept-Encoding: identity over HTTP/1.1 (rawHTTP):
// measured against the 115 CDN, requests carrying Accept-Encoding: gzip
// (which Go adds by default) get 403. The caller owns resp.Body.
func (c *openListClient) fetchURL(ctx context.Context, u, rangeHeader string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Python-urllib/3.13")
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	return c.rawHTTP.Do(req)
}

func drainClose(resp *http.Response) {
	// Drain a little so the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

func fetchOK(resp *http.Response) bool {
	return resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusPartialContent
}

// fetchRaw fetches a cloud file server-side (proxy streaming /
// processing), forwarding the client's Range header when given.
//
// It tries the signed raw_url first. Some cloud drives (115) bind that
// signature to the IP that obtained it, so fetching it from this server
// is rejected with 403 invalid signature even though the same URL works
// for the requester. On a 403 it falls back to OpenList's own proxied
// download, /d<path>?sign=<sign> (slower, but OpenList fetches upstream
// itself), and on success marks the file useProxy so later fetches skip
// the doomed raw_url attempt and go straight to /d. If the /d attempt
// also 403s with a cached (possibly expired) sign, the sign is refreshed
// via fs/get and /d retried once. Instances returning no sign field keep
// the older recovery: refresh raw_url once and retry it.
//
// The caller owns resp.Body and must close it. A non-2xx final status is
// returned as-is for the caller to map to an error.
func (c *openListClient) fetchRaw(ctx context.Context, remotePath, rangeHeader string) (*http.Response, error) {
	entry, cached, err := c.rawEntryMode(ctx, remotePath, false)
	if err != nil {
		return nil, err
	}

	if entry.useProxy {
		resp, err := c.fetchURL(ctx, c.downloadProxyURL(remotePath, entry.sign), rangeHeader)
		if err != nil || resp.StatusCode != http.StatusForbidden {
			return resp, err
		}
		drainClose(resp)
		// Cached sign may have expired: refresh it and retry /d once.
		fresh, _, err := c.rawEntryMode(ctx, remotePath, true)
		if err != nil {
			return nil, err
		}
		if fresh.sign == "" {
			return c.fetchURL(ctx, fresh.url, rangeHeader)
		}
		resp, err = c.fetchURL(ctx, c.downloadProxyURL(remotePath, fresh.sign), rangeHeader)
		if err == nil && fetchOK(resp) {
			c.markUseProxy(remotePath)
		}
		return resp, err
	}

	resp, err := c.fetchURL(ctx, entry.url, rangeHeader)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		return resp, err
	}
	drainClose(resp)

	if entry.sign == "" {
		// No OpenList sign to proxy with: refresh raw_url once
		// (stale-signature recovery) and retry it. If the refreshed
		// entry does carry a sign and still 403s, fall through to /d.
		fresh, _, err := c.rawEntryMode(ctx, remotePath, true)
		if err != nil {
			return nil, err
		}
		resp, err = c.fetchURL(ctx, fresh.url, rangeHeader)
		if err != nil || resp.StatusCode != http.StatusForbidden || fresh.sign == "" {
			return resp, err
		}
		drainClose(resp)
		entry, cached = fresh, false
	}

	resp, err = c.fetchURL(ctx, c.downloadProxyURL(remotePath, entry.sign), rangeHeader)
	if err != nil {
		return nil, err
	}
	if fetchOK(resp) {
		c.markUseProxy(remotePath)
		return resp, nil
	}
	if resp.StatusCode != http.StatusForbidden || !cached {
		return resp, nil
	}
	drainClose(resp)
	// The cached sign may have expired before the raw_url did:
	// refresh it and retry /d once.
	fresh, _, err := c.rawEntryMode(ctx, remotePath, true)
	if err != nil {
		return nil, err
	}
	if fresh.sign == "" {
		return c.fetchURL(ctx, fresh.url, rangeHeader)
	}
	resp, err = c.fetchURL(ctx, c.downloadProxyURL(remotePath, fresh.sign), rangeHeader)
	if err == nil && fetchOK(resp) {
		c.markUseProxy(remotePath)
	}
	return resp, err
}
