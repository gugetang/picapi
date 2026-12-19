package main

// OpenList cloud-drive image source. The library can be read from an
// OpenList instance over its HTTP API instead of (or in addition to) the
// local picture directory. Credentials come from the environment only and
// are never logged or sent to the frontend.

import (
	"bytes"
	"context"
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
	BaseURL  string // e.g. https://pan.example.com (no trailing slash)
	Token    string // static API token, takes precedence
	Username string // or username/password, exchanged for a token
	Password string
	Dir      string // remote root directory, default "/"
}

type openListClient struct {
	cfg  openListConfig
	http *http.Client

	mu    sync.Mutex
	token string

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
	return &openListClient{
		cfg:      cfg,
		http:     &http.Client{Timeout: 30 * time.Second},
		token:    cfg.Token,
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

// do performs one API call. On a 401 with username/password configured it
// logs in again and retries once. The returned error never contains the
// token or password.
func (c *openListClient) do(ctx context.Context, apiPath string, body any, out any) error {
	err := c.doOnce(ctx, apiPath, body, out, true)
	if err != nil && c.cfg.Username != "" && isAuthError(err) {
		if lerr := c.login(ctx); lerr == nil {
			return c.doOnce(ctx, apiPath, body, out, false)
		}
	}
	return err
}

type olError struct {
	code    int
	message string
}

func (e *olError) Error() string {
	return fmt.Sprintf("openlist api code %d: %s", e.code, e.message)
}

func isAuthError(err error) bool {
	oe, ok := err.(*olError)
	return ok && (oe.code == 401 || oe.code == 403)
}

func (c *openListClient) doOnce(ctx context.Context, apiPath string, body any, out any, allowLogin bool) error {
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	if token == "" && allowLogin && c.cfg.Username != "" {
		if err := c.login(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		token = c.token
		c.mu.Unlock()
	}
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
	if token != "" {
		req.Header.Set("Authorization", token)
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

func (c *openListClient) login(ctx context.Context) error {
	var data struct {
		Token string `json:"token"`
	}
	body := map[string]any{"username": c.cfg.Username, "password": c.cfg.Password}
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
	err := c.doOnce(ctx, "/api/auth/login", body, &data, false)
	if err != nil {
		return fmt.Errorf("openlist login failed: %w", err)
	}
	if data.Token == "" {
		return fmt.Errorf("openlist login failed: empty token")
	}
	c.mu.Lock()
	c.token = data.Token
	c.mu.Unlock()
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
	c.rawMu.Lock()
	if e, ok := c.rawCache[remotePath]; ok && time.Now().Before(e.exp) {
		c.rawMu.Unlock()
		return e.url, nil
	}
	c.rawMu.Unlock()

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
