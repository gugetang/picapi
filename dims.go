package main

// Cloud image dimension probing. OpenList listings carry no width/height,
// so cloud images would stay orientation=unknown and never match the
// portrait/landscape filters (/random UA adaptation, /pc, /mobile).
// After each scan, a background pass fetches only the head of each
// unprobed cloud image (Range request, first 64KB) and parses the
// dimensions from the image header. Results are cached on disk keyed by
// remote path + size + modification time, so restarts and rescans do not
// re-probe; only new or changed files are fetched. Failures are cached
// too (retried after a day) to avoid a retry storm against broken files.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	dimProbeBytes   = 64 << 10 // header bytes fetched per image
	dimProbeWorkers = 8
	dimFailRetry    = 24 * time.Hour
)

type dimEntry struct {
	Width    int   `json:"w,omitempty"`
	Height   int   `json:"h,omitempty"`
	Size     int64 `json:"size"`
	ModUnix  int64 `json:"mod"` // modification time, unix seconds
	FailedAt int64 `json:"failed_at,omitempty"`
}

// validFor reports whether the entry describes this exact file version.
func (e dimEntry) validFor(img *Image) bool {
	return e.Size == img.Size && e.ModUnix == img.ModTime.Unix()
}

func (e dimEntry) ok() bool { return e.Width > 0 && e.Height > 0 }

type dimCache struct {
	mu       sync.Mutex
	path     string // "" = in-memory only, nothing persisted
	entries  map[string]dimEntry
	dirty    bool
	lastSave time.Time
}

func newDimCache() *dimCache {
	return &dimCache{entries: map[string]dimEntry{}}
}

// load reads the persisted cache; a missing or corrupt file starts empty.
func (c *dimCache) load(path string) error {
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
	var entries map[string]dimEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("dims cache %s: %w", path, err)
	}
	if entries != nil {
		c.entries = entries
	}
	return nil
}

func (c *dimCache) get(img *Image) (dimEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[img.RemotePath]
	if !ok || !e.validFor(img) {
		return dimEntry{}, false
	}
	return e, true
}

// needsProbe reports whether the image has no usable cached dimensions
// and is due for a (re)probe.
func (c *dimCache) needsProbe(img *Image) bool {
	e, ok := c.get(img)
	if !ok {
		return true
	}
	if e.ok() {
		return false
	}
	return time.Since(time.Unix(e.FailedAt, 0)) > dimFailRetry
}

func (c *dimCache) set(img *Image, w, h int, failed bool) {
	e := dimEntry{Width: w, Height: h, Size: img.Size, ModUnix: img.ModTime.Unix()}
	if failed {
		e.Width, e.Height = 0, 0
		e.FailedAt = time.Now().Unix()
	}
	c.mu.Lock()
	c.entries[img.RemotePath] = e
	c.dirty = true
	c.mu.Unlock()
	c.maybeSave(false)
}

// maybeSave persists the cache atomically, throttled unless forced.
func (c *dimCache) maybeSave(force bool) {
	c.mu.Lock()
	if c.path == "" || !c.dirty || (!force && time.Since(c.lastSave) < 5*time.Second) {
		c.mu.Unlock()
		return
	}
	data, err := json.Marshal(c.entries)
	path := c.path
	c.dirty = false
	c.lastSave = time.Now()
	c.mu.Unlock()
	if err != nil {
		log.Printf("dims cache: %v", err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("dims cache: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.Printf("dims cache: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("dims cache: %v", err)
	}
}

// enableDimCache turns on dimension probing with persistence under
// dataDir. Called once at startup before the first scan so cached
// dimensions apply immediately. A load error is returned for logging;
// probing still works with an empty cache.
func (s *Store) enableDimCache(dataDir string) error {
	s.dimsOn = true
	return s.dims.load(filepath.Join(dataDir, "dims-cache.json"))
}

// applyCachedDims fills width/height/orientation from the cache when a
// successful entry exists for this file version.
func (s *Store) applyCachedDims(img *Image) bool {
	if e, ok := s.dims.get(img); ok && e.ok() {
		img.Width, img.Height = e.Width, e.Height
		img.Orientation = orientationOf(e.Width, e.Height)
		return true
	}
	return false
}

// fetchDims resolves the signed URL (reusing the raw_url cache) and
// parses dimensions from the first dimProbeBytes via a Range request,
// so probing never downloads whole images.
func (c *openListClient) fetchDims(ctx context.Context, img *Image) (int, int, error) {
	resp, err := c.fetchRaw(ctx, img.RemotePath,
		fmt.Sprintf("bytes=0-%d", dimProbeBytes-1))
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, 0, fmt.Errorf("range fetch http %d", resp.StatusCode)
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, dimProbeBytes))
	if err != nil {
		return 0, 0, err
	}
	return parseDimsHead(img, head)
}

// parseDimsHead parses dimensions from an image header prefix, whether
// it came from a cloud Range fetch or the local disk cache.
func parseDimsHead(img *Image, head []byte) (int, int, error) {
	if img.Ext == ".webp" {
		if w, h, ok := webpSize(bytes.NewReader(head)); ok {
			return w, h, nil
		}
		return 0, 0, fmt.Errorf("cannot parse webp header")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(head))
	if err != nil {
		return 0, 0, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, fmt.Errorf("bad dimensions %dx%d", cfg.Width, cfg.Height)
	}
	return cfg.Width, cfg.Height, nil
}

// probeCloudDims starts a background probing pass if one is not already
// running. Until probing finishes, /random keeps its any-orientation
// fallback; afterwards cloud images match orientation filters normally.
func (s *Store) probeCloudDims() {
	if !s.dimsOn || s.openlist == nil {
		return
	}
	if !s.probeMu.TryLock() {
		return // a pass is running; it re-checks the index each round
	}
	s.probeWG.Add(1)
	go func() {
		defer s.probeWG.Done()
		defer s.probeMu.Unlock()
		s.runDimProbes()
	}()
}

// waitProbes blocks until the background probing pass finishes (tests).
func (s *Store) waitProbes() { s.probeWG.Wait() }

func (s *Store) runDimProbes() {
	attempted := map[string]bool{}
	for {
		// Reconcile: images swapped in by a rescan may lack dimensions
		// the cache already knows; apply without fetching.
		s.applyDimsToIndex()
		var todo []*Image
		for _, img := range s.Images() {
			if img.Source != "openlist" || img.Width > 0 {
				continue
			}
			key := fmt.Sprintf("%s|%d|%d", img.RemotePath, img.Size, img.ModTime.Unix())
			if attempted[key] || !s.dims.needsProbe(img) {
				continue
			}
			attempted[key] = true
			todo = append(todo, img)
		}
		if len(todo) == 0 {
			break
		}
		jobs := make(chan *Image)
		var wg sync.WaitGroup
		for i := 0; i < dimProbeWorkers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for img := range jobs {
					// Cached original first: parse its header locally
					// instead of a cloud Range fetch.
					if s.imgCache != nil {
						if head, ok := s.imgCache.readHead(img, dimProbeBytes); ok {
							if w, h, err := parseDimsHead(img, head); err == nil {
								s.dims.set(img, w, h, false)
								continue
							}
						}
					}
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					w, h, err := s.openlist.fetchDims(ctx, img)
					cancel()
					if err != nil {
						s.dims.set(img, 0, 0, true)
					} else {
						s.dims.set(img, w, h, false)
					}
				}
			}()
		}
		for _, img := range todo {
			jobs <- img
		}
		close(jobs)
		wg.Wait()
	}
	s.applyDimsToIndex()
	s.dims.maybeSave(true)
}

// applyDimsToIndex swaps in copies of index images that gained cached
// dimensions. Pointers are replaced rather than mutated so concurrent
// readers holding the old image never race.
func (s *Store) applyDimsToIndex() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, img := range s.images {
		if img.Source != "openlist" || img.Width > 0 {
			continue
		}
		if e, ok := s.dims.get(img); ok && e.ok() {
			cp := *img
			cp.Width, cp.Height = e.Width, e.Height
			cp.Orientation = orientationOf(e.Width, e.Height)
			s.images[i] = &cp
			s.byID[cp.ID] = &cp
		}
	}
}
