package main

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Image transform (crop / resize) support.
//
// Query parameters on any image-serving endpoint (/random, /pc, /mobile,
// /api/{slug}, /api/image/{id}):
//
//	?crop=portrait|landscape|1:1|9:16|16:9|4:3|3:4|...  center-crop to ratio
//	?w=1080                                              limit width, keep ratio
//
// Both may be combined. The result is re-encoded as JPEG (quality from
// JPEG_QUALITY, default 85). Only jpg/png/gif can be decoded with the
// standard library (animated gif uses its first frame); webp/avif and
// anything undecodable are served as-is with an "X-Crop: unsupported"
// response header instead of an error.
//
// With AUTO_CROP=1 and no explicit crop parameter, an image whose
// orientation mismatches the device UA is auto-cropped: phones getting a
// landscape image receive a 9:16 portrait crop, desktops getting a
// portrait image receive 16:9. Explicit crop always wins.
//
// Cloud (OpenList) images are fetched through this server for processing. Processed results are kept in an in-memory LRU
// cache (CROP_CACHE_MAX entries, default 128; 0 disables).

const (
	maxTransformBytes  = 64 << 20 // refuse to process originals larger than this
	maxTransformPixels = 60_000_000
	defaultCropCache   = 128
	cropCacheMaxBytes  = 64 << 20
)

type transform struct {
	active     bool
	ratio      float64 // target width/height, 0 = no crop
	ratioLabel string
	width      int  // max output width, 0 = no resize
	auto       bool // derived from AUTO_CROP + UA
	autoCheck  bool // AUTO_CROP with unknown orientation: decide after decode
	uaOrient   string
}

func parseCropRatio(s string) (float64, string, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "portrait":
		return 9.0 / 16.0, "9:16", nil
	case "landscape":
		return 16.0 / 9.0, "16:9", nil
	case "square":
		return 1, "1:1", nil
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, "", fmt.Errorf("invalid crop %q", s)
	}
	a, errA := strconv.Atoi(strings.TrimSpace(parts[0]))
	b, errB := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errA != nil || errB != nil || a <= 0 || b <= 0 || a > 100 || b > 100 {
		return 0, "", fmt.Errorf("invalid crop %q", s)
	}
	return float64(a) / float64(b), fmt.Sprintf("%d:%d", a, b), nil
}

// parseTransform resolves crop/w query parameters plus AUTO_CROP into a
// transform for img. Explicit parameters take precedence over AUTO_CROP.
func (s *server) parseTransform(r *http.Request, img *Image) (transform, error) {
	q := r.URL.Query()
	var tr transform
	if c := q.Get("crop"); c != "" {
		ratio, label, err := parseCropRatio(c)
		if err != nil {
			return tr, err
		}
		tr.ratio, tr.ratioLabel = ratio, label
	}
	if ws := q.Get("w"); ws != "" {
		n, err := strconv.Atoi(ws)
		if err != nil || n < 16 || n > 8000 {
			return tr, fmt.Errorf("invalid w %q (16-8000)", ws)
		}
		tr.width = n
	}
	if tr.ratio > 0 || tr.width > 0 {
		tr.active = true
		return tr, nil
	}
	if !s.autoCropValue() {
		return tr, nil
	}
	tr.uaOrient = uaOrientation(r.UserAgent())
	switch {
	case tr.uaOrient == "portrait" && img.Orientation == "landscape":
		tr.ratio, tr.ratioLabel = 9.0/16.0, "9:16"
	case tr.uaOrient == "landscape" && img.Orientation == "portrait":
		tr.ratio, tr.ratioLabel = 16.0/9.0, "16:9"
	case img.Orientation == "unknown" || img.Orientation == "":
		// Cloud image whose size has not been probed yet: fetch and
		// decode, then crop only if it really mismatches.
		tr.autoCheck = true
	default:
		return tr, nil
	}
	tr.active = true
	tr.auto = true
	return tr, nil
}

func decodableExt(ext string) bool {
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	}
	return false
}

func (s *server) jpegQuality() int {
	if s.quality >= 1 && s.quality <= 100 {
		return s.quality
	}
	return 85
}

// --- LRU cache of processed JPEGs ---

type cropCacheEntry struct {
	key  string
	data []byte
}

type cropCache struct {
	mu         sync.Mutex
	ll         *list.List
	m          map[string]*list.Element
	bytes      int
	maxEntries int
}

func newCropCache(maxEntries int) *cropCache {
	return &cropCache{ll: list.New(), m: map[string]*list.Element{}, maxEntries: maxEntries}
}

func (c *cropCache) get(key string) ([]byte, bool) {
	if c == nil || c.maxEntries == 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*cropCacheEntry).data, true
}

func (c *cropCache) put(key string, data []byte) {
	if c == nil || c.maxEntries == 0 || len(data) > cropCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.bytes -= len(el.Value.(*cropCacheEntry).data)
		el.Value.(*cropCacheEntry).data = data
		c.bytes += len(data)
		c.ll.MoveToFront(el)
	} else {
		c.m[key] = c.ll.PushFront(&cropCacheEntry{key: key, data: data})
		c.bytes += len(data)
	}
	for c.ll.Len() > c.maxEntries || c.bytes > cropCacheMaxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		e := back.Value.(*cropCacheEntry)
		delete(c.m, e.key)
		c.bytes -= len(e.data)
		c.ll.Remove(back)
	}
}

func (s *server) transformCache() *cropCache {
	s.cropMu.Lock()
	defer s.cropMu.Unlock()
	if s.cropCache == nil {
		max := s.cropCacheMax
		switch {
		case max == 0:
			max = defaultCropCache
		case max < 0:
			max = 0 // disabled
		}
		s.cropCache = newCropCache(max)
	}
	return s.cropCache
}

func (tr transform) cacheKey(img *Image, quality int) string {
	label := tr.ratioLabel
	if tr.autoCheck {
		label = "auto-" + tr.uaOrient
	}
	return fmt.Sprintf("%s|%d|%d|%s|%d|%d", img.ID, img.Size,
		img.ModTime.Unix(), label, tr.width, quality)
}

// fetchOriginal returns the original image bytes from either source.
func (s *server) fetchOriginal(ctx context.Context, img *Image) ([]byte, error) {
	if img.Source != "openlist" {
		f, err := os.Open(img.AbsPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, maxTransformBytes+1))
	}
	// Prefer the local disk cache: no cloud round trip for an image
	// that was fetched before.
	if data, ok := s.diskCache().readAll(img, maxTransformBytes); ok {
		return data, nil
	}
	ol := s.openlistClient()
	if ol == nil {
		return nil, fmt.Errorf("cloud source unavailable")
	}
	resp, err := ol.fetchRaw(ctx, img.RemotePath, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloud image fetch status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTransformBytes+1))
	if err == nil {
		// Populate the cache so later plain/crop requests are local.
		// putBytes only stores complete files (size-checked).
		s.diskCache().putBytes(img, data)
	}
	return data, err
}

// serveTransformed applies tr to img and writes the result. It returns
// false when the caller should fall back to serving the original
// (unsupported format, undecodable, too large, or AUTO_CROP deciding no
// crop is needed after all); in that case original, when non-nil, holds
// already-fetched bytes the caller may serve directly.
func (s *server) serveTransformed(w http.ResponseWriter, r *http.Request,
	img *Image, cache string, tr transform) (handled bool, original []byte) {
	if !decodableExt(img.Ext) {
		w.Header().Set("X-Crop", "unsupported")
		return false, nil
	}
	quality := s.jpegQuality()
	key := tr.cacheKey(img, quality)
	cc := s.transformCache()
	if data, ok := cc.get(key); ok {
		s.writeJPEG(w, r, cache, key, data)
		return true, nil
	}
	data, err := s.fetchOriginal(r.Context(), img)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "cannot fetch image")
		return true, nil
	}
	if len(data) > maxTransformBytes {
		w.Header().Set("X-Crop", "unsupported")
		return false, nil // let the original path stream/redirect it
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 ||
		int64(cfg.Width)*int64(cfg.Height) > maxTransformPixels {
		w.Header().Set("X-Crop", "unsupported")
		return false, data
	}
	if tr.autoCheck {
		orient := orientationOf(cfg.Width, cfg.Height)
		switch {
		case tr.uaOrient == "portrait" && orient == "landscape":
			tr.ratio, tr.ratioLabel = 9.0/16.0, "9:16"
		case tr.uaOrient == "landscape" && orient == "portrait":
			tr.ratio, tr.ratioLabel = 16.0/9.0, "16:9"
		default:
			return false, data // already matches the device; serve original
		}
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		w.Header().Set("X-Crop", "unsupported")
		return false, data
	}
	out, changed := transformImage(src, tr)
	if !changed {
		w.Header().Set("X-Crop", "none")
		return false, data
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: quality}); err != nil {
		w.Header().Set("X-Crop", "unsupported")
		return false, data
	}
	cc.put(key, buf.Bytes())
	s.writeJPEG(w, r, cache, key, buf.Bytes())
	return true, nil
}

func (s *server) writeJPEG(w http.ResponseWriter, r *http.Request, cache, key string, data []byte) {
	sum := sha256.Sum256([]byte(key))
	etag := `"` + hex.EncodeToString(sum[:])[:16] + `"`
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", cache)
	h.Set("ETag", etag)
	h.Set("X-Crop", "applied")
	if cache != "no-cache" && r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// transformImage center-crops src to tr.ratio and/or downscales to
// tr.width. It reports whether anything actually changed.
func transformImage(src image.Image, tr transform) (image.Image, bool) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	cx, cy, cw, ch := 0, 0, sw, sh
	if tr.ratio > 0 {
		cur := float64(sw) / float64(sh)
		switch {
		case cur > tr.ratio: // too wide: trim left/right
			cw = int(math.Round(float64(sh) * tr.ratio))
			cx = (sw - cw) / 2
		case cur < tr.ratio: // too tall: trim top/bottom
			ch = int(math.Round(float64(sw) / tr.ratio))
			cy = (sh - ch) / 2
		}
		if cw < 1 {
			cw = 1
		}
		if ch < 1 {
			ch = 1
		}
	}
	ow, oh := cw, ch
	if tr.width > 0 && tr.width < cw {
		ow = tr.width
		oh = int(math.Round(float64(ch) * float64(ow) / float64(cw)))
		if oh < 1 {
			oh = 1
		}
	}
	if cx == 0 && cy == 0 && cw == sw && ch == sh && ow == sw && oh == sh {
		return src, false
	}
	return resizeBilinear(src, image.Rect(b.Min.X+cx, b.Min.Y+cy, b.Min.X+cx+cw, b.Min.Y+cy+ch), ow, oh), true
}

// resizeBilinear samples rect of src into an ow×oh RGBA, flattening
// transparency onto white (JPEG has no alpha).
func resizeBilinear(src image.Image, rect image.Rectangle, ow, oh int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, ow, oh))
	sw, sh := rect.Dx(), rect.Dy()
	for y := 0; y < oh; y++ {
		fy := (float64(y)+0.5)*float64(sh)/float64(oh) - 0.5
		y0 := int(math.Floor(fy))
		ty := fy - float64(y0)
		for x := 0; x < ow; x++ {
			fx := (float64(x)+0.5)*float64(sw)/float64(ow) - 0.5
			x0 := int(math.Floor(fx))
			tx := fx - float64(x0)
			var r, g, bl float64
			for _, p := range []struct {
				dx, dy int
				w      float64
			}{
				{0, 0, (1 - tx) * (1 - ty)}, {1, 0, tx * (1 - ty)},
				{0, 1, (1 - tx) * ty}, {1, 1, tx * ty},
			} {
				px := clampInt(rect.Min.X+x0+p.dx, rect.Min.X, rect.Max.X-1)
				py := clampInt(rect.Min.Y+y0+p.dy, rect.Min.Y, rect.Max.Y-1)
				cr, cg, cb, ca := src.At(px, py).RGBA()
				a := float64(ca) / 65535.0
				// Un-premultiply onto white.
				r += p.w * (float64(cr)/65535.0 + (1 - a))
				g += p.w * (float64(cg)/65535.0 + (1 - a))
				bl += p.w * (float64(cb)/65535.0 + (1 - a))
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(clampFloat(r, 0, 1)*255 + 0.5),
				G: uint8(clampFloat(g, 0, 1)*255 + 0.5),
				B: uint8(clampFloat(bl, 0, 1)*255 + 0.5),
				A: 255,
			})
		}
	}
	return dst
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
