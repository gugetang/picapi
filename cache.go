package main

// Local disk cache for cloud (OpenList) originals. Fetching from the
// cloud drive can be slow (e.g. 115 back to a US server takes ~15s per
// image), so the first proxy fetch of a cloud image is streamed to the
// client and tee'd into DATA_DIR/cache at the same time; later requests
// for the same image are served from local disk (Range/ETag included)
// without touching the cloud again.
//
// Layout: <id><ext> holds the original bytes, <id>.json the metadata
// (size, remote path, modification time). The data file's mtime doubles
// as the last-access time for LRU eviction: hits touch it, so eviction
// order survives restarts. Entries are validated against the index
// (size + modification time) and the file on disk; a mismatch or a
// truncated/corrupt file is deleted and treated as a miss, falling back
// to a fresh cloud fetch. Total size is capped (admin setting, default
// 10GB); over the cap the least recently used entries are evicted.

import (
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheEnabled = true
	defaultCacheMaxGB   = 10
)

type cacheMeta struct {
	ID         string `json:"id"`
	Ext        string `json:"ext"`
	Size       int64  `json:"size"`
	RemotePath string `json:"remote_path"`
	ModUnix    int64  `json:"mod_unix"`
	CachedAt   int64  `json:"cached_at"`
}

type cacheEntry struct {
	meta       cacheMeta
	lastAccess time.Time
}

type diskCache struct {
	mu       sync.Mutex
	dir      string
	enabled  bool
	maxBytes int64
	entries  map[string]*cacheEntry
	total    int64
	hits     int64 // since process start
	loaded   bool
}

func newDiskCache(dir string, enabled bool, maxGB int) *diskCache {
	if maxGB < 1 {
		maxGB = defaultCacheMaxGB
	}
	return &diskCache{
		dir:      dir,
		enabled:  enabled,
		maxBytes: int64(maxGB) << 30,
		entries:  map[string]*cacheEntry{},
	}
}

// validCacheID guards path joins: image IDs are hex hashes, anything
// else never reaches the filesystem.
func validCacheID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' ||
			c >= 'A' && c <= 'Z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (c *diskCache) dataPath(meta cacheMeta) string {
	return filepath.Join(c.dir, meta.ID+meta.Ext)
}

func (c *diskCache) metaPath(id string) string {
	return filepath.Join(c.dir, id+".json")
}

// load scans the cache directory once, adopting intact entries and
// removing temp files, orphans and size-mismatched (corrupt) entries.
func (c *diskCache) loadLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		log.Printf("image cache: %v (cache disabled)", err)
		c.enabled = false
		return
	}
	files, err := os.ReadDir(c.dir)
	if err != nil {
		log.Printf("image cache: %v (cache disabled)", err)
		c.enabled = false
		return
	}
	seen := map[string]bool{}
	for _, f := range files {
		name := f.Name()
		if strings.HasPrefix(name, ".tmp-") {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		data, err := os.ReadFile(filepath.Join(c.dir, name))
		var meta cacheMeta
		if err != nil || json.Unmarshal(data, &meta) != nil ||
			meta.ID != id || !validCacheID(meta.ID) ||
			imageExts[meta.Ext] == "" || meta.Size <= 0 {
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		info, err := os.Stat(c.dataPath(meta))
		if err != nil || info.Size() != meta.Size {
			// Corrupt/truncated: drop both files, next request refetches.
			_ = os.Remove(c.dataPath(meta))
			_ = os.Remove(filepath.Join(c.dir, name))
			continue
		}
		seen[meta.ID+meta.Ext] = true
		c.entries[meta.ID] = &cacheEntry{meta: meta, lastAccess: info.ModTime()}
		c.total += meta.Size
	}
	// Orphan data files without metadata.
	for _, f := range files {
		name := f.Name()
		if strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		if !seen[name] {
			_ = os.Remove(filepath.Join(c.dir, name))
		}
	}
	c.evictLocked("")
	if len(c.entries) > 0 {
		log.Printf("image cache: %d images, %d MB in %s",
			len(c.entries), c.total>>20, c.dir)
	}
}

// configure applies admin settings: enable/disable and capacity cap.
// Shrinking the cap evicts immediately.
func (c *diskCache) configure(enabled bool, maxGB int) {
	if maxGB < 1 {
		maxGB = defaultCacheMaxGB
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	c.enabled = enabled
	c.maxBytes = int64(maxGB) << 30
	c.evictLocked("")
}

func (c *diskCache) isEnabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	return c.enabled
}

// lookup validates the entry for img and, on a hit, touches it (LRU),
// counts the hit and returns the open file. The caller closes it.
// A stale/corrupt entry is deleted and reported as a miss.
func (c *diskCache) lookup(img *Image) (*os.File, cacheMeta, bool) {
	if !validCacheID(img.ID) {
		return nil, cacheMeta{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	if !c.enabled {
		return nil, cacheMeta{}, false
	}
	e, ok := c.entries[img.ID]
	if !ok {
		return nil, cacheMeta{}, false
	}
	if (img.Size > 0 && e.meta.Size != img.Size) ||
		(img.ModTime.Unix() > 0 && e.meta.ModUnix != 0 &&
			e.meta.ModUnix != img.ModTime.Unix()) {
		c.removeLocked(img.ID) // cloud file changed; refetch
		return nil, cacheMeta{}, false
	}
	f, err := os.Open(c.dataPath(e.meta))
	if err != nil {
		c.removeLocked(img.ID)
		return nil, cacheMeta{}, false
	}
	if info, err := f.Stat(); err != nil || info.Size() != e.meta.Size {
		f.Close()
		c.removeLocked(img.ID) // corrupt/truncated; refetch
		return nil, cacheMeta{}, false
	}
	now := time.Now()
	e.lastAccess = now
	_ = os.Chtimes(c.dataPath(e.meta), now, now) // persist LRU order
	c.hits++
	return f, e.meta, true
}

// readHead returns the first n bytes of a cached original (dimension
// probing), or false on a miss.
func (c *diskCache) readHead(img *Image, n int) ([]byte, bool) {
	f, _, ok := c.lookup(img)
	if !ok {
		return nil, false
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, int64(n)))
	if err != nil || len(head) == 0 {
		return nil, false
	}
	return head, true
}

// readAll returns a cached original in memory (crop/AI paths already
// work on bytes), capped at limit+1 bytes like a cloud fetch.
func (c *diskCache) readAll(img *Image, limit int64) ([]byte, bool) {
	f, _, ok := c.lookup(img)
	if !ok {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false
	}
	return data, true
}

// tempFile starts a streaming cache write. The caller streams the
// cloud response into both the client and this file, then calls
// commit (complete, size verified) or discard. Returns nil when
// caching is off or the image alone exceeds the capacity cap.
func (c *diskCache) tempFile(img *Image) *os.File {
	if !validCacheID(img.ID) || imageExts[img.Ext] == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	if !c.enabled || (img.Size > 0 && img.Size > c.maxBytes) {
		return nil
	}
	f, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		log.Printf("image cache: %v", err)
		return nil
	}
	return f
}

// commit renames a fully streamed temp file into place with its
// metadata, registers it and evicts LRU entries over the cap.
func (c *diskCache) commit(img *Image, tmp *os.File, size int64) {
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	if size <= 0 || (img.Size > 0 && size != img.Size) {
		_ = os.Remove(tmpName) // incomplete stream; never cache partials
		return
	}
	meta := cacheMeta{
		ID: img.ID, Ext: img.Ext, Size: size,
		RemotePath: img.RemotePath, ModUnix: img.ModTime.Unix(),
		CachedAt: time.Now().Unix(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	if !c.enabled || size > c.maxBytes {
		_ = os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, c.dataPath(meta)); err != nil {
		log.Printf("image cache: %v", err)
		_ = os.Remove(tmpName)
		return
	}
	if err := c.writeMetaLocked(meta); err != nil {
		log.Printf("image cache: %v", err)
		_ = os.Remove(c.dataPath(meta))
		return
	}
	if old, ok := c.entries[img.ID]; ok {
		c.total -= old.meta.Size
		if old.meta.Ext != meta.Ext {
			_ = os.Remove(c.dataPath(old.meta))
		}
	}
	now := time.Now()
	_ = os.Chtimes(c.dataPath(meta), now, now)
	c.entries[img.ID] = &cacheEntry{meta: meta, lastAccess: now}
	c.total += size
	c.evictLocked(img.ID)
}

// putBytes caches an original already held in memory (crop/AI fetch
// path). Only complete files are stored.
func (c *diskCache) putBytes(img *Image, data []byte) {
	if img.Size > 0 && int64(len(data)) != img.Size {
		return
	}
	tmp := c.tempFile(img)
	if tmp == nil {
		return
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmp.Name())
		return
	}
	c.commit(img, tmp, int64(len(data)))
}

func (c *diskCache) discard(tmp *os.File) {
	if tmp == nil {
		return
	}
	tmp.Close()
	_ = os.Remove(tmp.Name())
}

func (c *diskCache) writeMetaLocked(meta cacheMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.dir, ".tmp-meta-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, c.metaPath(meta.ID))
}

func (c *diskCache) removeLocked(id string) {
	e, ok := c.entries[id]
	if !ok {
		return
	}
	_ = os.Remove(c.dataPath(e.meta))
	_ = os.Remove(c.metaPath(id))
	c.total -= e.meta.Size
	delete(c.entries, id)
}

// evictLocked deletes least-recently-used entries until under the cap.
// keepID (the just-committed entry) is evicted last.
func (c *diskCache) evictLocked(keepID string) {
	for c.total > c.maxBytes && len(c.entries) > 0 {
		var oldest *cacheEntry
		for _, e := range c.entries {
			if e.meta.ID == keepID && len(c.entries) > 1 {
				continue
			}
			if oldest == nil || e.lastAccess.Before(oldest.lastAccess) {
				oldest = e
			}
		}
		if oldest == nil {
			break
		}
		c.removeLocked(oldest.meta.ID)
	}
}

// clear deletes every cached image. The hit counter keeps running.
func (c *diskCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	ids := make([]string, 0, len(c.entries))
	for id := range c.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c.removeLocked(id)
	}
	// Sweep stray temp files too.
	if files, err := os.ReadDir(c.dir); err == nil {
		for _, f := range files {
			if strings.HasPrefix(f.Name(), ".tmp-") {
				_ = os.Remove(filepath.Join(c.dir, f.Name()))
			}
		}
	}
}

type cacheStats struct {
	Enabled  bool  `json:"enabled"`
	Count    int   `json:"count"`
	Bytes    int64 `json:"bytes"`
	MaxBytes int64 `json:"max_bytes"`
	MaxGB    int   `json:"max_gb"`
	Hits     int64 `json:"hits"`
}

func (c *diskCache) stats() cacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	return cacheStats{
		Enabled:  c.enabled,
		Count:    len(c.entries),
		Bytes:    c.total,
		MaxBytes: c.maxBytes,
		MaxGB:    int(c.maxBytes >> 30),
		Hits:     c.hits,
	}
}
