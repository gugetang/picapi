package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Image struct {
	ID          string    `json:"id"`
	RelPath     string    `json:"-"`
	AbsPath     string    `json:"-"`
	Source      string    `json:"source"`   // "local" or "openlist"
	RemotePath  string    `json:"-"`        // openlist path, cloud images only
	Category    string    `json:"category"` // compatibility: top-level folder, or 默认 for root images
	Folders     []string  `json:"-"`        // every folder name on the relative path, in order
	GalleryID   string    `json:"-"`        // direct parent folder gallery
	GalleryName string    `json:"-"`        // direct parent folder name, or 默认 for root images
	GalleryPath string    `json:"-"`        // direct parent folder relative path
	Tags        []string  `json:"tags"`     // folder names merged with AI tags
	AITags      []string  `json:"ai_tags"`  // AI-recognized tags only (see ai.go)
	Width       int       `json:"width"`
	Height      int       `json:"height"`
	Orientation string    `json:"orientation"`
	Size        int64     `json:"size"`
	ModTime     time.Time `json:"-"`
	Ext         string    `json:"-"`
}

type Gallery struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Path       string    `json:"path"` // folder relative path; "" is the root/default gallery
	Source     string    `json:"source"`
	Category   string    `json:"category"` // compatibility: top-level folder
	ImageCount int       `json:"image_count"`
	UpdatedAt  time.Time `json:"updated_at"`
	Cover      string    `json:"cover"`
	coverID    string
	imageIDs   []string
	tags       map[string]bool
}

type Store struct {
	dir      string // local picture directory, "" disables the local source
	openlist *openListClient

	dims    *dimCache // cloud dimension cache (see dims.go)
	dimsOn  bool      // probing enabled via enableDimCache
	probeMu sync.Mutex
	probeWG sync.WaitGroup

	imgCache *diskCache // local cache of cloud originals (see cache.go)

	aiTags *aiTagCache // AI tag results (see ai.go)
	aiOn   bool        // AI tag cache loaded via enableAITags

	scanMu     sync.Mutex
	prevLocal  []*Image // last good local scan, kept when a rescan fails
	prevCloud  []*Image // last good cloud scan, kept when the API fails
	mu         sync.RWMutex
	images     []*Image
	byID       map[string]*Image
	galleries  []*Gallery
	galleryBy  map[string]*Gallery
	categories map[string]int
	tags       map[string]int
	scannedAt  time.Time
}

// setSources swaps the image sources (admin settings save). Previous
// scan results of a changed source are dropped so a failing new source
// does not keep serving the old source's images.
func (s *Store) setSources(dir string, ol *openListClient) {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if dir != s.dir {
		s.prevLocal = nil
	}
	oldOL := s.openlist
	sameCloud := (oldOL == nil && ol == nil) ||
		(oldOL != nil && ol != nil && oldOL.cfg == ol.cfg)
	if !sameCloud {
		s.prevCloud = nil
	}
	s.dir = dir
	s.openlist = ol
}

func NewStore(dir string) *Store {
	return &Store{dir: dir, dims: newDimCache(), aiTags: newAITagCache(),
		byID: map[string]*Image{}, galleryBy: map[string]*Gallery{}}
}

func hashID(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:16]
}

var imageExts = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
}

func orientationOf(w, h int) string {
	switch {
	case w <= 0 || h <= 0:
		return "unknown"
	case w > h:
		return "landscape"
	case h > w:
		return "portrait"
	default:
		return "square"
	}
}

func imageSize(path, ext string) (int, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	if ext == ".webp" {
		if w, h, ok := webpSize(f); ok {
			return w, h
		}
		return 0, 0
	}
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// classifyPath maps a slash-separated relative image path to the folder-tag
// model: every folder name on the path is a tag (deduplicated, order kept),
// the top-level folder doubles as the compatibility category, and the direct
// parent folder is the image's gallery. Root images have no tags and belong
// to the default category/gallery.
func classifyPath(parts []string) (category, gallery, galleryPath string, folders, tags []string) {
	category, gallery = "默认", "默认"
	folders = []string{}
	tags = []string{}
	if len(parts) > 1 {
		folders = append(folders, parts[:len(parts)-1]...)
		category = folders[0]
		gallery = folders[len(folders)-1]
		galleryPath = strings.Join(folders, "/")
		seen := map[string]bool{}
		for _, folder := range folders {
			if !seen[folder] {
				seen[folder] = true
				tags = append(tags, folder)
			}
		}
	}
	return category, gallery, galleryPath, folders, tags
}

// galleryID identifies one folder gallery within one source. The same
// relative folder path in the local and cloud sources stays distinct.
func galleryID(source, folderPath string) string {
	return hashID(source + "/gallery/" + folderPath)
}

// scanLocal walks the local picture directory.
func (s *Store) scanLocal() ([]*Image, error) {
	var images []*Image
	root := s.dir
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if _, ok := imageExts[ext]; !ok {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		category, gallery, galleryPath, folders, tags := classifyPath(strings.Split(relSlash, "/"))
		info, err := d.Info()
		if err != nil {
			return nil
		}
		w, h := imageSize(path, ext)
		images = append(images, &Image{
			ID: hashID(relSlash), RelPath: relSlash, AbsPath: path,
			Source:   "local",
			Category: category, Folders: folders,
			GalleryID: galleryID("local", galleryPath), GalleryName: gallery,
			GalleryPath: galleryPath, Tags: tags, Width: w, Height: h,
			Orientation: orientationOf(w, h), Size: info.Size(),
			ModTime: info.ModTime(), Ext: ext,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(images, func(i, j int) bool { return images[i].RelPath < images[j].RelPath })
	return images, nil
}

// Scan rebuilds the in-memory index from the enabled sources (local
// directory and/or OpenList cloud drive, merged when both are on). When a
// source fails, its previous index is kept and the error is returned for
// logging; the other source still updates.
func (s *Store) Scan() error {
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	var errs []error

	local := s.prevLocal
	if s.dir != "" {
		imgs, err := s.scanLocal()
		if err != nil {
			errs = append(errs, fmt.Errorf("local scan: %w", err))
		} else {
			local, s.prevLocal = imgs, imgs
		}
	}
	cloud := s.prevCloud
	if s.openlist != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		imgs, err := s.openlist.scanImages(ctx)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("openlist scan: %w", err))
		} else {
			cloud, s.prevCloud = imgs, imgs
		}
	}

	// Merge copies so retained scans are never mutated. Folder names are
	// tags in both sources, so identical folder names merge into the same
	// tag/category counts; folder galleries remain source-isolated by ID.
	images := make([]*Image, 0, len(local)+len(cloud))
	for _, img := range local {
		cp := *img
		s.mergeAITags(&cp)
		images = append(images, &cp)
	}
	for _, img := range cloud {
		cp := *img
		if s.dimsOn {
			s.applyCachedDims(&cp) // known dimensions apply immediately
		}
		s.mergeAITags(&cp)
		images = append(images, &cp)
	}
	s.buildIndex(images)
	s.probeCloudDims() // background: probe dimensions of new cloud images
	return errors.Join(errs...)
}

func (s *Store) buildIndex(images []*Image) {
	galleryBy := map[string]*Gallery{}
	categories := map[string]int{}
	tags := map[string]int{}
	byID := map[string]*Image{}
	for _, img := range images {
		byID[img.ID] = img
		categories[img.Category]++
		for _, t := range img.Tags {
			tags[t]++
		}
		// Every folder is a gallery containing its direct and descendant
		// images, so an image joins each ancestor folder gallery. Root
		// images join only the default gallery.
		prefixes := []string{""}
		if len(img.Folders) > 0 {
			prefixes = prefixes[:0]
			for i := 1; i <= len(img.Folders); i++ {
				prefixes = append(prefixes, strings.Join(img.Folders[:i], "/"))
			}
		}
		for _, folderPath := range prefixes {
			id := galleryID(img.Source, folderPath)
			g, ok := galleryBy[id]
			if !ok {
				title, category := "默认", "默认"
				galleryTags := map[string]bool{}
				if folderPath != "" {
					parts := strings.Split(folderPath, "/")
					title = parts[len(parts)-1]
					category = parts[0]
					for _, part := range parts {
						galleryTags[part] = true
					}
				}
				g = &Gallery{
					ID: id, Title: title, Path: folderPath, Source: img.Source,
					Category: category, tags: galleryTags,
				}
				galleryBy[id] = g
			}
			g.imageIDs = append(g.imageIDs, img.ID)
			if img.ModTime.After(g.UpdatedAt) {
				g.UpdatedAt = img.ModTime
			}
		}
	}
	galleries := make([]*Gallery, 0, len(galleryBy))
	for _, g := range galleryBy {
		g.ImageCount = len(g.imageIDs)
		g.coverID = g.imageIDs[0]
		g.Cover = "/api/image/" + g.coverID
		galleries = append(galleries, g)
	}
	sort.Slice(galleries, func(i, j int) bool {
		if !galleries[i].UpdatedAt.Equal(galleries[j].UpdatedAt) {
			return galleries[i].UpdatedAt.After(galleries[j].UpdatedAt)
		}
		if galleries[i].Path != galleries[j].Path {
			return galleries[i].Path < galleries[j].Path
		}
		return galleries[i].Source < galleries[j].Source
	})

	s.mu.Lock()
	s.images, s.byID, s.galleries, s.galleryBy = images, byID, galleries, galleryBy
	s.categories, s.tags, s.scannedAt = categories, tags, time.Now()
	s.mu.Unlock()
}

func (s *Store) Images() []*Image {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Image, len(s.images))
	copy(out, s.images)
	return out
}

func (s *Store) Image(id string) *Image {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byID[id]
}

func (s *Store) Galleries() []*Gallery {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Gallery, len(s.galleries))
	copy(out, s.galleries)
	return out
}

func (s *Store) Gallery(id string) *Gallery {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.galleryBy[id]
}

func (s *Store) GalleryImages(g *Gallery) []*Image {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Image, 0, len(g.imageIDs))
	for _, id := range g.imageIDs {
		if img := s.byID[id]; img != nil {
			out = append(out, img)
		}
	}
	return out
}

func (s *Store) Counts() (images, galleries, categories, tags int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.images), len(s.galleries), len(s.categories), len(s.tags)
}

type nameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	// Slug is the /api/{slug} suffix for this tag, filled in by the
	// handlers (alias slug, slugified ASCII, or the name itself).
	Slug string `json:"slug,omitempty"`
}

func (s *Store) TagCounts() []nameCount {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]nameCount, 0, len(s.tags))
	for n, c := range s.tags {
		out = append(out, nameCount{Name: n, Count: c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func (s *Store) CategoryCounts() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	galleryCount := map[string]int{}
	for _, g := range s.galleries {
		galleryCount[g.Category]++
	}
	out := make([]map[string]any, 0, len(s.categories))
	for n, c := range s.categories {
		out = append(out, map[string]any{
			"name": n, "count": c, "image_count": c, "gallery_count": galleryCount[n],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i]["count"] != out[j]["count"] {
			return out[i]["count"].(int) > out[j]["count"].(int)
		}
		return out[i]["name"].(string) < out[j]["name"].(string)
	})
	return out
}
