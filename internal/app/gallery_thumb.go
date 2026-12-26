// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/luckzk/zy-drive/internal/storage"
)

// gallery_thumb.go — the unified thumbnail service behind the
// gallery page. Three tiers, decided per mount (gallery.go
// galleryThumbModeOf):
//   - native URL (OneDrive / Google Drive / Dropbox / Drime /
//     天翼 / pCloud): the provider's official thumbnail link,
//     handed to the webview as-is, cached in memory briefly so
//     a page of cards is not a page of API calls on re-render.
//   - native bytes (Box): the official endpoint returns
//     authenticated bytes; they are cached on disk and served
//     back as a data URL — a token never reaches the frontend.
//   - generated (S3/R2, MEGA, local, and native misses): the
//     original is downloaded once, decoded, EXIF-orientation
//     corrected and scaled to 320/640px locally, then cached
//     on disk (LRU by last access, cap in Settings → 缓存).
//     JPEGs first try the EXIF embedded thumbnail from a head
//     read, so most photos never download whole.
// Videos on generated-tier mounts get a placeholder: local
// frame extraction needs ffmpeg, which this batch does not
// bundle (native-tier drives serve real video posters).
// HEIC/RAW and anything undecodable also land on the
// placeholder, labelled by the UI — never a broken image.
//
// The frontend only asks for thumbnails of cards in (or near)
// the viewport (IntersectionObserver), and generation is
// concurrency-capped + deduplicated here, so opening the
// gallery never stampedes a drive.

// GalleryThumbResult is one thumbnail answer. URL is a
// provider link or a data: URL; Placeholder means "no
// thumbnail exists" and the UI draws its labelled placeholder
// instead of an <img>. Generated marks locally-made thumbs
// (the small 本机生成 tag on the card).
type GalleryThumbResult struct {
	URL         string `json:"url"`
	Generated   bool   `json:"generated"`
	Placeholder bool   `json:"placeholder"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// GalleryThumbCacheInfo mirrors PreviewCacheInfo for Settings.
type GalleryThumbCacheInfo struct {
	SizeBytes int64 `json:"sizeBytes"`
	FileCount int   `json:"fileCount"`
	LimitMB   int   `json:"limitMB"`
}

const (
	galleryThumbDefaultLimitMB = 512
	// galleryThumbMaxOriginal caps a generated thumbnail's
	// source download; beyond it the card gets a placeholder
	// rather than pulling a huge original for a 320px image.
	galleryThumbMaxOriginal = 96 << 20
	galleryThumbConcurrency = 4
	galleryThumbNativeTTL   = 10 * time.Minute
)

type galleryThumbService struct {
	mu       sync.Mutex
	dir      string
	sem      chan struct{}
	inflight map[string]*galleryThumbCall
	native   map[string]galleryNativeThumb
}

type galleryThumbCall struct {
	done chan struct{}
	res  *GalleryThumbResult
	err  error
}

type galleryNativeThumb struct {
	url string
	at  time.Time
}

func (a *App) galleryThumbs() (*galleryThumbService, error) {
	a.galleryMu.Lock()
	defer a.galleryMu.Unlock()
	if a.galleryThumb != nil {
		return a.galleryThumb, nil
	}
	dir, err := galleryThumbDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	a.galleryThumb = &galleryThumbService{
		dir:      dir,
		sem:      make(chan struct{}, galleryThumbConcurrency),
		inflight: map[string]*galleryThumbCall{},
		native:   map[string]galleryNativeThumb{},
	}
	return a.galleryThumb, nil
}

// galleryThumbDir sits beside the preview cache.
func galleryThumbDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("app: 找不到缓存目录：%w", err)
		}
		base = filepath.Join(home, ".cache")
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(base, "com.luckzk.zy-drive", "gallery-thumbs"), nil
	}
	return filepath.Join(base, "zy-drive", "gallery-thumbs"), nil
}

// galleryThumbWidth snaps a request to the two served tiers.
func galleryThumbWidth(width int) int {
	if width > 400 {
		return 640
	}
	return 320
}

func galleryThumbKey(mountID, ref string, size int64, modTime string, width int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%d",
		mountID, ref, size, modTime, width)))
	return hex.EncodeToString(sum[:])
}

// GalleryThumbnail answers one card's thumbnail. sourceID is
// only for recording learned dimensions back into the index.
func (a *App) GalleryThumbnail(ctx context.Context, sourceID, mountID, ref, name, kind string, size int64, modTime string, width int) (*GalleryThumbResult, error) {
	if _, isVault := parseVaultMountID(mountID); isVault {
		return &GalleryThumbResult{Placeholder: true}, nil
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return nil, errUnknownMount
	}
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	width = galleryThumbWidth(width)
	key := galleryThumbKey(mountID, ref, size, modTime, width)

	// Dedupe concurrent asks for the same card (scroll churn
	// re-asks; generation must happen once).
	svc.mu.Lock()
	if call, flying := svc.inflight[key]; flying {
		svc.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &galleryThumbCall{done: make(chan struct{})}
	svc.inflight[key] = call
	svc.mu.Unlock()
	defer func() {
		svc.mu.Lock()
		delete(svc.inflight, key)
		svc.mu.Unlock()
		close(call.done)
	}()
	call.res, call.err = a.galleryThumbnailOnce(ctx, svc, h, sourceID, mountID, ref, name, kind, size, modTime, width, key)
	return call.res, call.err
}

func (a *App) galleryThumbnailOnce(ctx context.Context, svc *galleryThumbService, h MountHandle, sourceID, mountID, ref, name, kind string, size int64, modTime string, width int, key string) (*GalleryThumbResult, error) {
	// Disk cache first (generated + Box bytes live here).
	if data, ct, err := svc.readCache(key); err == nil && len(data) > 0 {
		w, hh := imageDims(data)
		return &GalleryThumbResult{
			URL:       "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
			Generated: galleryThumbModeOf(h.Mount.Provider) == GalleryThumbGenerated,
			Width:     w, Height: hh,
		}, nil
	}

	mode := galleryThumbModeOf(h.Mount.Provider)
	if mode == GalleryThumbNative {
		if th, ok := h.Provider.(storage.Thumber); ok {
			if res, err := svc.nativeURL(ctx, th, mountID, ref); err == nil {
				return res, nil
			} else if !errors.Is(err, storage.ErrNoThumbnail) {
				log.Printf("gallery: native thumb mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			}
			// No native thumbnail: fall through to local
			// generation for images, placeholder for videos.
		}
		if tb, ok := h.Provider.(storage.ThumbnailByter); ok {
			res, err := svc.nativeBytes(ctx, a, tb, mountID, ref, width, key)
			if err == nil {
				return res, nil
			}
			if !errors.Is(err, storage.ErrNoThumbnail) {
				log.Printf("gallery: native thumb bytes mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			}
		}
	}

	if kind == "video" {
		// No local frame extraction without ffmpeg.
		return &GalleryThumbResult{Placeholder: true}, nil
	}
	if size > galleryThumbMaxOriginal {
		return &GalleryThumbResult{Placeholder: true}, nil
	}
	res, err := svc.generate(ctx, a, h, mountID, ref, name, width, key)
	if err != nil {
		if errors.Is(err, errGalleryUndecodable) {
			return &GalleryThumbResult{Placeholder: true}, nil
		}
		log.Printf("gallery: generate thumb mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return nil, fmt.Errorf("app: %s", humanCloudError("生成缩略图", h.Mount.Provider, err))
	}
	if sourceID != "" && res.Width > 0 {
		_ = a.DB.UpdateGalleryItemDims(sourceID, ref, res.Width, res.Height)
	}
	return res, nil
}

// nativeURL serves a provider thumbnail link, briefly cached
// in memory (links are short-lived; 10 minutes is well inside
// every provider's expiry and saves re-render stampedes).
func (svc *galleryThumbService) nativeURL(ctx context.Context, th storage.Thumber, mountID, ref string) (*GalleryThumbResult, error) {
	ck := mountID + "\x00" + ref
	svc.mu.Lock()
	if hit, ok := svc.native[ck]; ok && time.Since(hit.at) < galleryThumbNativeTTL {
		svc.mu.Unlock()
		return &GalleryThumbResult{URL: hit.url}, nil
	}
	svc.mu.Unlock()
	u, err := th.Thumbnail(ctx, ref)
	if err != nil {
		return nil, err
	}
	if u == "" {
		return nil, storage.ErrNoThumbnail
	}
	svc.mu.Lock()
	svc.native[ck] = galleryNativeThumb{url: u, at: time.Now()}
	svc.mu.Unlock()
	return &GalleryThumbResult{URL: u}, nil
}

// nativeBytes caches provider thumbnail bytes (Box) on disk
// and serves them as a data URL.
func (svc *galleryThumbService) nativeBytes(ctx context.Context, a *App, tb storage.ThumbnailByter, mountID, ref string, width int, key string) (*GalleryThumbResult, error) {
	select {
	case svc.sem <- struct{}{}:
		defer func() { <-svc.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	body, ct, err := tb.ThumbnailBytes(ctx, ref, width)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, 8<<20))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, storage.ErrNoThumbnail
	}
	if ct == "" {
		ct = "image/jpeg"
	}
	svc.writeCache(a, key, data, ct)
	w, hh := imageDims(data)
	return &GalleryThumbResult{
		URL:   "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
		Width: w, Height: hh,
	}, nil
}

var errGalleryUndecodable = errors.New("gallery: undecodable image")

// generate downloads the original (EXIF embedded thumbnail
// first for JPEGs) and scales it down locally.
func (svc *galleryThumbService) generate(ctx context.Context, a *App, h MountHandle, mountID, ref, name string, width int, key string) (*GalleryThumbResult, error) {
	select {
	case svc.sem <- struct{}{}:
		defer func() { <-svc.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	var img image.Image
	orientation := 1
	if ext == "jpg" || ext == "jpeg" {
		if thumb, orient, err := svc.exifThumbnail(ctx, h, ref); err == nil && thumb != nil {
			img, orientation = thumb, orient
		}
	}
	if img == nil {
		rc, err := h.Provider.OpenRead(ctx, ref)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rc, galleryThumbMaxOriginal+1))
		rc.Close()
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > galleryThumbMaxOriginal {
			return nil, errGalleryUndecodable
		}
		decoded, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, errGalleryUndecodable
		}
		img = decoded
		if ext == "jpg" || ext == "jpeg" {
			orientation = exifOrientation(data)
		}
	}
	img = applyOrientation(img, orientation)
	origW, origH := img.Bounds().Dx(), img.Bounds().Dy()
	scaled := scaleDown(img, width)
	data, ct, err := encodeThumb(scaled)
	if err != nil {
		return nil, errGalleryUndecodable
	}
	svc.writeCache(a, key, data, ct)
	return &GalleryThumbResult{
		URL:       "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
		Generated: true,
		Width:     origW, Height: origH,
	}, nil
}

// exifThumbnail reads the head of a JPEG and extracts the EXIF
// embedded thumbnail when it is big enough to serve. Returns
// (nil, orientation, nil) when there is none worth using.
func (svc *galleryThumbService) exifThumbnail(ctx context.Context, h MountHandle, ref string) (image.Image, int, error) {
	const headLimit = 512 << 10
	var data []byte
	if rr, ok := h.Provider.(storage.RangedReader); ok {
		rc, err := rr.OpenReadRange(ctx, ref, 0, headLimit)
		if err != nil {
			return nil, 1, nil // fall back to the full download
		}
		data, _ = io.ReadAll(io.LimitReader(rc, headLimit))
		rc.Close()
	} else {
		rc, err := h.Provider.OpenRead(ctx, ref)
		if err != nil {
			return nil, 1, nil
		}
		data, _ = io.ReadAll(io.LimitReader(rc, headLimit))
		rc.Close()
	}
	thumb, orient := parseEXIFThumbnail(data)
	if thumb == nil {
		return nil, orient, nil
	}
	img, _, err := image.Decode(bytes.NewReader(thumb))
	if err != nil {
		return nil, orient, nil
	}
	// A tiny embedded thumb (160px) upscaled to a 320 card
	// looks worse than generating from the original.
	if img.Bounds().Dx() < 240 {
		return nil, orient, nil
	}
	return img, orient, nil
}

// --- disk cache ---

func (svc *galleryThumbService) cachePath(key string) string {
	return filepath.Join(svc.dir, key+".img")
}

func (svc *galleryThumbService) readCache(key string) ([]byte, string, error) {
	p := svc.cachePath(key)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, "", err
	}
	// Touch for LRU.
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	ct := "image/jpeg"
	if len(data) > 8 && string(data[1:4]) == "PNG" {
		ct = "image/png"
	}
	return data, ct, nil
}

func (svc *galleryThumbService) writeCache(a *App, key string, data []byte, _ string) {
	p := svc.cachePath(key)
	tmp := p + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return
	}
	limitMB := galleryThumbDefaultLimitMB
	if s, err := a.GetSettings(); err == nil && s.GalleryThumbCacheLimitMB > 0 {
		limitMB = s.GalleryThumbCacheLimitMB
	}
	svc.trim(int64(limitMB) << 20)
}

// trim evicts least-recently-accessed thumbs over the cap.
func (svc *galleryThumbService) trim(limitBytes int64) {
	entries, err := os.ReadDir(svc.dir)
	if err != nil {
		return
	}
	type f struct {
		path string
		size int64
		mod  time.Time
	}
	var files []f
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".img") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, f{filepath.Join(svc.dir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= limitBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, file := range files {
		if total <= limitBytes {
			break
		}
		if err := os.Remove(file.path); err == nil {
			total -= file.size
		}
	}
}

// GalleryThumbCacheInfo reports the on-disk thumbnail cache
// for Settings → 缓存.
func (a *App) GalleryThumbCacheInfo() (*GalleryThumbCacheInfo, error) {
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	info := &GalleryThumbCacheInfo{LimitMB: galleryThumbDefaultLimitMB}
	if s, err := a.GetSettings(); err == nil && s.GalleryThumbCacheLimitMB > 0 {
		info.LimitMB = s.GalleryThumbCacheLimitMB
	}
	entries, _ := os.ReadDir(svc.dir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".img") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			info.SizeBytes += fi.Size()
			info.FileCount++
		}
	}
	return info, nil
}

// ClearGalleryThumbCache wipes generated/native-bytes thumbs.
// They regenerate on demand; cloud files are never touched.
func (a *App) ClearGalleryThumbCache() (*GalleryThumbCacheInfo, error) {
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	entries, _ := os.ReadDir(svc.dir)
	for _, e := range entries {
		if !e.IsDir() {
			_ = os.Remove(filepath.Join(svc.dir, e.Name()))
		}
	}
	svc.mu.Lock()
	svc.native = map[string]galleryNativeThumb{}
	svc.mu.Unlock()
	return a.GalleryThumbCacheInfo()
}

// --- image helpers ---

func imageDims(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// scaleDown box-averages img to at most width px wide (never
// upscales). Aspect ratio is preserved.
func scaleDown(img image.Image, width int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= width || w == 0 || h == 0 {
		return img
	}
	nw := width
	nh := h * width / w
	if nh < 1 {
		nh = 1
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0 := b.Min.Y + y*h/nh
		y1 := b.Min.Y + (y+1)*h/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < nw; x++ {
			x0 := b.Min.X + x*w/nw
			x1 := b.Min.X + (x+1)*w/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, al, n uint64
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					c := color.NRGBAModel.Convert(img.At(xx, yy)).(color.NRGBA)
					r += uint64(c.R)
					g += uint64(c.G)
					bl += uint64(c.B)
					al += uint64(c.A)
					n++
				}
			}
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(r / n), G: uint8(g / n),
				B: uint8(bl / n), A: uint8(al / n),
			})
		}
	}
	return dst
}

// encodeThumb JPEG-encodes opaque images, PNG when the image
// carries real transparency.
func encodeThumb(img image.Image) ([]byte, string, error) {
	var buf bytes.Buffer
	if hasAlpha(img) {
		if err := png.Encode(&buf, img); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), "image/png", nil
	}
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/jpeg", nil
}

func hasAlpha(img image.Image) bool {
	if _, ok := img.(*image.NRGBA); !ok {
		if _, ok := img.(*image.RGBA); !ok {
			return false
		}
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y += 7 {
		for x := b.Min.X; x < b.Max.X; x += 7 {
			if _, _, _, a := img.At(x, y).RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}

// applyOrientation applies an EXIF orientation (1–8) so phone
// photos are not sideways in the gallery.
func applyOrientation(img image.Image, orientation int) image.Image {
	if orientation <= 1 || orientation > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	swap := orientation >= 5
	nw, nh := w, h
	if swap {
		nw, nh = h, w
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch orientation {
			case 2: // mirror horizontal
				dx, dy = w-1-x, y
			case 3: // rotate 180
				dx, dy = w-1-x, h-1-y
			case 4: // mirror vertical
				dx, dy = x, h-1-y
			case 5: // transpose
				dx, dy = y, x
			case 6: // rotate 90 CW
				dx, dy = h-1-y, x
			case 7: // transverse
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 90 CCW
				dx, dy = y, w-1-x
			}
			dst.Set(dx, dy, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return dst
}

// --- EXIF (orientation + embedded thumbnail) ---
//
// Minimal, bounds-checked JPEG APP1/EXIF reader: IFD0
// orientation (0x0112) and IFD1's JPEGInterchangeFormat
// (0x0201/0x0202) embedded thumbnail. Anything malformed
// yields "no thumbnail, orientation 1" — never a panic, never
// a guess.

func exifOrientation(data []byte) int {
	_, orient := parseEXIFThumbnail(data)
	return orient
}

func parseEXIFThumbnail(data []byte) ([]byte, int) {
	tiff := exifTIFF(data)
	if tiff == nil {
		return nil, 1
	}
	var order binary.ByteOrder = binary.LittleEndian
	if len(tiff) < 8 {
		return nil, 1
	}
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return nil, 1
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return nil, 1
	}
	ifd0 := int(order.Uint32(tiff[4:8]))
	orientation := 1
	next := 0
	entries, nextIFD, ok := exifIFD(tiff, order, ifd0)
	if !ok {
		return nil, 1
	}
	next = nextIFD
	for _, e := range entries {
		if e.tag == 0x0112 && e.count >= 1 {
			if v := exifShort(tiff, order, e); v >= 1 && v <= 8 {
				orientation = v
			}
		}
	}
	if next == 0 {
		return nil, orientation
	}
	entries, _, ok = exifIFD(tiff, order, next)
	if !ok {
		return nil, orientation
	}
	var thumbOff, thumbLen int
	for _, e := range entries {
		switch e.tag {
		case 0x0201:
			thumbOff = exifLong(tiff, order, e)
		case 0x0202:
			thumbLen = exifLong(tiff, order, e)
		}
	}
	if thumbOff <= 0 || thumbLen <= 0 ||
		thumbOff+thumbLen > len(tiff) {
		return nil, orientation
	}
	thumb := tiff[thumbOff : thumbOff+thumbLen]
	if len(thumb) < 4 || thumb[0] != 0xff || thumb[1] != 0xd8 {
		return nil, orientation
	}
	return thumb, orientation
}

// exifTIFF extracts the TIFF block from a JPEG's APP1 Exif
// segment, or nil.
func exifTIFF(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return nil
	}
	rest := data[2:]
	for len(rest) >= 4 {
		if rest[0] != 0xff {
			return nil
		}
		marker := rest[1]
		if marker == 0xda { // SOS: image data begins
			return nil
		}
		segLen := int(binary.BigEndian.Uint16(rest[2:4]))
		if segLen < 2 || 2+segLen > len(rest) {
			// Truncated head read: an APP1 that runs past the
			// buffer can still be parsed within what we have.
			if marker == 0xe1 && len(rest) > 10 &&
				string(rest[4:10]) == "Exif\x00\x00" {
				return rest[10:]
			}
			return nil
		}
		seg := rest[4 : 2+segLen]
		if marker == 0xe1 && len(seg) > 6 && string(seg[:6]) == "Exif\x00\x00" {
			return seg[6:]
		}
		rest = rest[2+segLen:]
	}
	return nil
}

type exifEntry struct {
	tag   uint16
	typ   uint16
	count uint32
	// valueOff is the offset of the 4-byte value/offset field.
	valueOff int
}

func exifIFD(tiff []byte, order binary.ByteOrder, off int) ([]exifEntry, int, bool) {
	if off < 0 || off+2 > len(tiff) {
		return nil, 0, false
	}
	n := int(order.Uint16(tiff[off : off+2]))
	if n > 512 {
		return nil, 0, false
	}
	base := off + 2
	if base+n*12+4 > len(tiff) {
		return nil, 0, false
	}
	entries := make([]exifEntry, 0, n)
	for i := 0; i < n; i++ {
		e := base + i*12
		entries = append(entries, exifEntry{
			tag:      order.Uint16(tiff[e : e+2]),
			typ:      order.Uint16(tiff[e+2 : e+4]),
			count:    order.Uint32(tiff[e+4 : e+8]),
			valueOff: e + 8,
		})
	}
	next := int(order.Uint32(tiff[base+n*12 : base+n*12+4]))
	return entries, next, true
}

func exifShort(tiff []byte, order binary.ByteOrder, e exifEntry) int {
	if e.valueOff+2 > len(tiff) {
		return 0
	}
	return int(order.Uint16(tiff[e.valueOff : e.valueOff+2]))
}

func exifLong(tiff []byte, order binary.ByteOrder, e exifEntry) int {
	if e.valueOff+4 > len(tiff) {
		return 0
	}
	return int(order.Uint32(tiff[e.valueOff : e.valueOff+4]))
}
