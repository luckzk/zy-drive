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
	"net/http"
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

	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
)

// gallery_thumb.go — the unified thumbnail service behind the
// gallery page. Three tiers, decided per mount (gallery.go
// galleryThumbModeOf):
//   - native URL (OneDrive / Google Drive / Drime /
//     天翼 / pCloud): the provider's official thumbnail link,
//     handed to the webview as-is, cached in memory briefly so
//     a page of cards is not a page of API calls on re-render.
//   - native bytes (Box, Dropbox get_thumbnail_v2): the
//     official endpoint returns
//     authenticated bytes; they are cached on disk and served
//     back as a data URL — a token never reaches the frontend.
//   - generated (S3/R2, MEGA, local, and native misses): the
//     original is downloaded once, decoded, EXIF-orientation
//     corrected and scaled to the 320/640/960px tier locally,
//     then cached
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
	// Reason says why a placeholder is showing, so the card
	// can word it honestly and know whether to retry:
	// "network" | "auth" | "rate-limit" | "transient"
	// (retryable — reconnect / re-authorize / rescan retries)
	// vs "broken" | "missing" | "unsupported" | "no-cover" |
	// "too-large" (definitive until a rescan). "" on success.
	Reason string `json:"reason,omitempty"`
}

// galleryThumbReason classifies a provider failure into a
// placeholder reason. Matching is on the raw error (codes and
// phrases); only the reason word reaches the UI.
func galleryThumbReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "429"), strings.Contains(msg, "rate limit"),
		strings.Contains(msg, "rate limited"), strings.Contains(msg, "too many requests"):
		return "rate-limit"
	case strings.Contains(msg, "401"), strings.Contains(msg, "403"),
		strings.Contains(msg, "unauthorized"), strings.Contains(msg, "invalid_grant"),
		strings.Contains(msg, "invalid_token"), strings.Contains(msg, "授权已过期"),
		strings.Contains(msg, "permission denied"), strings.Contains(msg, "access denied"):
		return "auth"
	case strings.Contains(msg, "404"), strings.Contains(msg, "not_found"),
		strings.Contains(msg, "not found"), strings.Contains(msg, "no such file"),
		strings.Contains(msg, "itemnotfound"):
		return "missing"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "connection"),
		strings.Contains(msg, "timed out"), strings.Contains(msg, "timeout"),
		strings.Contains(msg, "network"), strings.Contains(msg, "deadline exceeded"),
		strings.Contains(msg, "未能加载"):
		return "network"
	default:
		return "transient"
	}
}

// GalleryThumbCacheInfo mirrors PreviewCacheInfo for Settings,
// plus the per-source breakdown (cache is stored one directory
// per gallery source).
type GalleryThumbCacheInfo struct {
	SizeBytes int64                     `json:"sizeBytes"`
	FileCount int                       `json:"fileCount"`
	LimitMB   int                       `json:"limitMB"`
	Sources   []GalleryThumbCacheSource `json:"sources,omitempty"`
}

// GalleryThumbCacheSource is one source bucket's usage.
type GalleryThumbCacheSource struct {
	SourceID   string `json:"sourceId"`
	SourceName string `json:"sourceName"`
	SizeBytes  int64  `json:"sizeBytes"`
	FileCount  int    `json:"fileCount"`
}

const (
	// 1 GB default (raised from 512 MB with the 640/960
	// Retina tiers: a 960px thumb is ~4-9x the bytes of the
	// old 320 one, and sharpness wins over cache size — the
	// cap stays user-adjustable in Settings → 缓存）.
	galleryThumbDefaultLimitMB = 1024
	// galleryThumbMaxOriginal caps a generated thumbnail's
	// source download; beyond it the card gets a placeholder
	// rather than pulling a huge original for a 320px image.
	galleryThumbMaxOriginal = 96 << 20
	galleryThumbConcurrency = 4
	galleryThumbNativeTTL   = 10 * time.Minute
)

type galleryThumbService struct {
	mu sync.Mutex
	// bucketMu serialises bucket file mutations against
	// deleteBucket: the tombstone check + mkdir + write in
	// writeCache/writeNegative and the tombstone + RemoveAll
	// in deleteBucket are one critical section each, so a
	// thumbnail finishing as its source is removed cannot
	// recreate the bucket after the delete (the old
	// check-then-write outside any lock could). Lock order
	// is bucketMu -> mu, never the reverse.
	bucketMu sync.Mutex
	dir      string
	sem      chan struct{}
	inflight map[string]*galleryThumbCall
	native   map[string]galleryNativeThumb
	// removedBuckets are source buckets deleted with their
	// source: an in-flight thumbnail finishing afterwards
	// must not recreate the bucket (it would reappear in
	// Settings as an orphan "已移除的来源" cache). Source ids
	// are never reused, so tombstones live for the process.
	removedBuckets map[string]bool
	// In-memory accounting, built by one walk at startup and
	// maintained on every write/delete: trimming never scans
	// the directory on the write path, only when over cap.
	totalBytes int64
	fileCount  int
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
	svc := &galleryThumbService{
		dir:            dir,
		sem:            make(chan struct{}, galleryThumbConcurrency),
		inflight:       map[string]*galleryThumbCall{},
		native:         map[string]galleryNativeThumb{},
		removedBuckets: map[string]bool{},
	}
	svc.initCacheDir()
	a.galleryThumb = svc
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

// galleryThumbWidth snaps a request (card display width ×
// devicePixelRatio, computed by the frontend) to the three
// served tiers. Thresholds sit a little above each tier so a
// card needing 410px gets the sharp 640, not an upscaled 320;
// 960 is for large cards on Retina (3 columns, wide window).
// The width is part of every cache key, so a tier change
// re-fetches instead of serving the smaller cached image.
func galleryThumbWidth(width int) int {
	switch {
	case width > 800:
		return 960
	case width > 400:
		return 640
	default:
		return 320
	}
}

// galleryThumbWidths lists every tier, for cache invalidation
// of a changed/deleted item (gallery.go).
var galleryThumbWidths = []int{320, 640, 960}

// galleryThumbBucket is the on-disk directory for one source.
// Requests without a source context (or with a malformed id)
// land in the shared bucket — never a path traversal, never
// another source's directory.
func galleryThumbBucket(sourceID string) string {
	if sourceID == "" {
		return "_shared"
	}
	for _, r := range sourceID {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' || r == '-' || r == '_'
		if !ok {
			return "_shared"
		}
	}
	return sourceID
}

// galleryThumbCacheVersion versions every thumbnail cache
// key (disk + memory). v1 keys (pre-2026-12-28 audit) had
// no version marker, so a 220px/320px image cached by an
// old build hashed to the same filename as the new 320
// tier and kept serving blurry. v2 keys can never collide
// with v1; initCacheDir purges the orphaned v1 files once
// (cache only — thumbnails regenerate, cloud data is
// never in here).
const galleryThumbCacheVersion = "v2"

func galleryThumbKey(mountID, ref string, size int64, modTime string, width int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s\x00%d",
		galleryThumbCacheVersion, mountID, ref, size, modTime, width)))
	return hex.EncodeToString(sum[:])
}

// GalleryThumbnail answers one card's thumbnail. sourceID
// picks the cache bucket and records learned dimensions back
// into the index.
func (a *App) GalleryThumbnail(ctx context.Context, sourceID, mountID, ref, name, kind string, size int64, modTime string, width int) (*GalleryThumbResult, error) {
	if _, isVault := parseVaultMountID(mountID); isVault {
		return &GalleryThumbResult{Placeholder: true}, nil
	}
	h, ok := a.Mount(mountID)
	if !ok {
		return nil, errUnknownMount
	}
	if sourceID != "" {
		// Removed source: never serve (and never recreate its
		// cache bucket) for a card that is already gone.
		if _, err := a.DB.GallerySourceByID(sourceID); err != nil {
			return &GalleryThumbResult{Placeholder: true, Reason: "missing"}, nil
		}
	}
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	width = galleryThumbWidth(width)
	key := galleryThumbKey(mountID, ref, size, modTime, width)
	bucket := galleryThumbBucket(sourceID)
	dedupeKey := bucket + "/" + key

	// Dedupe concurrent asks for the same card (scroll churn
	// re-asks; generation must happen once).
	svc.mu.Lock()
	if call, flying := svc.inflight[dedupeKey]; flying {
		svc.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &galleryThumbCall{done: make(chan struct{})}
	svc.inflight[dedupeKey] = call
	svc.mu.Unlock()
	defer func() {
		svc.mu.Lock()
		delete(svc.inflight, dedupeKey)
		svc.mu.Unlock()
		close(call.done)
	}()
	call.res, call.err = a.galleryThumbnailOnce(ctx, svc, h, sourceID, bucket, mountID, ref, name, kind, size, modTime, width, key)
	return call.res, call.err
}

// galleryThumbNegativeTTL bounds how long a definitive
// "no thumbnail" answer is remembered. The cache key already
// contains size+modTime, so a changed file retries at once;
// the TTL only covers the provider later gaining a thumbnail
// (or a future ZyDrive learning to decode the format).
const galleryThumbNegativeTTL = 24 * time.Hour

// galleryUndecodableExts are formats Go's image decoders here
// cannot read (HEIC/HEIF + camera RAW). Downloading the
// original to discover that — up to 96MB a card, every page
// entry — was pure waste; native-tier drives still get first
// crack above, this only skips local generation.
var galleryUndecodableExts = map[string]bool{
	"heic": true, "heif": true, "avif": true,
	"raw": true, "cr2": true, "cr3": true, "nef": true,
	"arw": true, "dng": true, "orf": true, "rw2": true,
}

func (svc *galleryThumbService) negativePath(bucket, key string) string {
	return filepath.Join(svc.dir, bucket, key+".neg")
}

// readNegative returns the stored placeholder reason when a
// fresh negative marker exists ("" = none / expired). The
// reason rides in the marker file so a broken file still
// says 文件可能已损坏 on the next entry, not a generic label.
func (svc *galleryThumbService) readNegative(bucket, key string) string {
	p := svc.negativePath(bucket, key)
	fi, err := os.Stat(p)
	if err != nil || time.Since(fi.ModTime()) >= galleryThumbNegativeTTL {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "unsupported"
	}
	switch reason := strings.TrimSpace(string(data)); reason {
	case "broken", "missing", "unsupported", "no-cover", "too-large":
		return reason
	default:
		return "unsupported" // legacy marker without a reason
	}
}

func (svc *galleryThumbService) writeNegative(bucket, key, reason string) {
	svc.bucketMu.Lock()
	defer svc.bucketMu.Unlock()
	if svc.bucketRemoved(bucket) {
		return
	}
	p := svc.negativePath(bucket, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(reason+"\n"), 0o644)
}

// clearNegatives drops every negative marker in one bucket
// (a completed rescan: placeholders get to retry).
func (svc *galleryThumbService) clearNegatives(bucket string) {
	dir := filepath.Join(svc.dir, bucket)
	inner, _ := os.ReadDir(dir)
	for _, e := range inner {
		if strings.HasSuffix(e.Name(), ".neg") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (svc *galleryThumbService) bucketRemoved(bucket string) bool {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return svc.removedBuckets[bucket]
}

func (a *App) galleryThumbnailOnce(ctx context.Context, svc *galleryThumbService, h MountHandle, sourceID, bucket, mountID, ref, name, kind string, size int64, modTime string, width int, key string) (*GalleryThumbResult, error) {
	// Disk cache first (generated + native bytes live here).
	if data, ct, err := svc.readCache(bucket, key); err == nil && len(data) > 0 {
		w, hh := imageDims(data)
		return &GalleryThumbResult{
			URL:       "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
			Generated: galleryThumbModeOf(h.Mount.Provider) == GalleryThumbGenerated,
			Width:     w, Height: hh,
		}, nil
	}
	// Negative cache: a definitive placeholder answer from
	// before (undecodable format, no native video poster,
	// oversize original) is served without re-downloading
	// the original or re-asking the provider.
	if reason := svc.readNegative(bucket, key); reason != "" {
		return &GalleryThumbResult{Placeholder: true, Reason: reason}, nil
	}
	placeholder := func(definitive bool, reason string) (*GalleryThumbResult, error) {
		if definitive {
			svc.writeNegative(bucket, key, reason)
		}
		return &GalleryThumbResult{Placeholder: true, Reason: reason}, nil
	}

	mode := galleryThumbModeOf(h.Mount.Provider)
	// definitiveNoNative stays true unless a native attempt
	// failed transiently (network/429/auth): only then is a
	// placeholder worth remembering.
	definitiveNoNative := true
	nativeReason := "" // why the native attempt failed transiently
	if mode == GalleryThumbNative {
		// Byte form first (Dropbox/Box official endpoints);
		// URL form second. A provider implementing both must
		// not win with a URL that is secretly the original.
		if tb, ok := h.Provider.(storage.ThumbnailByter); ok {
			res, err := svc.nativeBytes(ctx, a, tb, bucket, mountID, ref, width, key)
			if err == nil {
				return res, nil
			}
			if !errors.Is(err, storage.ErrNoThumbnail) {
				definitiveNoNative = false
				nativeReason = galleryThumbReason(err)
				log.Printf("gallery: native thumb bytes mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			}
		}
		if th, ok := h.Provider.(storage.Thumber); ok {
			if res, err := svc.nativeURLCached(ctx, a, th, bucket, mountID, ref, size, modTime, width, key); err == nil {
				return res, nil
			} else if !errors.Is(err, storage.ErrNoThumbnail) {
				definitiveNoNative = false
				nativeReason = galleryThumbReason(err)
				log.Printf("gallery: native thumb mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
			}
			// No native thumbnail: fall through to local
			// generation for images, placeholder for videos.
		}
	}

	if kind == "video" {
		// No local frame extraction without ffmpeg. A
		// transient native failure (offline / auth expired)
		// keeps its reason and stays retryable — it must not
		// harden into a permanent 暂无封面.
		if !definitiveNoNative {
			return placeholder(false, nativeReason)
		}
		return placeholder(true, "no-cover")
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if galleryUndecodableExts[ext] {
		// Definitive only when native definitively has none;
		// a transient native failure must retry next entry.
		if !definitiveNoNative {
			return placeholder(false, nativeReason)
		}
		return placeholder(true, "unsupported")
	}
	if size > galleryThumbMaxOriginal {
		// Too large to generate locally — but a transient
		// native failure above may succeed next entry, so
		// only a definitive native miss may harden into the
		// 24h negative marker.
		if !definitiveNoNative {
			return placeholder(false, nativeReason)
		}
		return placeholder(true, "too-large")
	}
	res, err := svc.generate(ctx, a, h, bucket, mountID, ref, name, width, key)
	if err != nil {
		if errors.Is(err, errGalleryUndecodable) {
			// Locally undecodable — same guard: a transient
			// native failure must retry, not pin 文件可能已损坏
			// for 24h over a network blip.
			if !definitiveNoNative {
				return placeholder(false, nativeReason)
			}
			return placeholder(true, "broken")
		}
		// Network/auth/rate-limit while downloading the
		// original: a retryable placeholder with the reason,
		// never a negative marker and never a raw error the
		// card would have to guess at.
		log.Printf("gallery: generate thumb mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return placeholder(false, galleryThumbReason(err))
	}
	if sourceID != "" && res.Width > 0 {
		_ = a.DB.UpdateGalleryItemDims(sourceID, ref, res.Width, res.Height)
	}
	return res, nil
}

// nativeURLCached serves a provider thumbnail link, but
// downloads the small image bytes into the disk cache first:
// the next entry (or a dead link / no network) serves the
// cached bytes instead of re-asking the provider. The link
// itself is briefly memory-cached. Any download/validation
// failure falls back to handing the link to the webview
// exactly as before — never worse than link-direct. Only
// bytes that decode as an image are cached, so a provider
// placeholder page can never poison the cache.
func (svc *galleryThumbService) nativeURLCached(ctx context.Context, a *App, th storage.Thumber, bucket, mountID, ref string, size int64, modTime string, width int, key string) (*GalleryThumbResult, error) {
	// The memory cache key carries version + width + the
	// file's size/modTime: a link minted for the 320 tier
	// must never answer a 960 request, and a photo replaced
	// at the same path (same ref, new size/time) must never
	// keep showing the old image for the TTL — the disk key
	// already separates all of these, this one now does too.
	ck := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s\x00%d",
		galleryThumbCacheVersion, mountID, ref, size, modTime, width)
	svc.mu.Lock()
	hit, ok := svc.native[ck]
	svc.mu.Unlock()
	var u string
	// A provider with a sized form always mints sized links
	// here (also on a memory-cache hit), which is what the
	// plain-link fallback below keys off.
	_, sized := th.(storage.ThumbnailSized)
	if ok && time.Since(hit.at) < galleryThumbNativeTTL {
		u = hit.url
	} else {
		var err error
		// Width-aware link when the provider offers one
		// (Drive =sNNN / pCloud size= / OneDrive tiers);
		// plain Thumber otherwise (Drime / 天翼 fixed-size
		// links — the image is whatever the provider made).
		if ts, ok := th.(storage.ThumbnailSized); ok {
			u, err = ts.ThumbnailSized(ctx, ref, width)
		} else {
			u, err = th.Thumbnail(ctx, ref)
		}
		if err != nil {
			return nil, err
		}
		if u == "" {
			return nil, storage.ErrNoThumbnail
		}
		svc.mu.Lock()
		svc.native[ck] = galleryNativeThumb{url: u, at: time.Now()}
		svc.mu.Unlock()
	}
	if data, ct, err := svc.downloadThumb(ctx, u); err == nil {
		svc.writeCache(a, bucket, key, data)
		w, hh := imageDims(data)
		return &GalleryThumbResult{
			URL:   "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
			Width: w, Height: hh,
		}, nil
	} else {
		log.Printf("gallery: native thumb download mount=%s: %v (link-direct fallback)", mountID, err)
		// Evict the memory-cached link: it just proved
		// undownloadable (expired, or a sized rewrite the
		// provider rejects), so the next entry re-mints
		// instead of handing the webview the same bad link
		// for the rest of the TTL.
		svc.mu.Lock()
		delete(svc.native, ck)
		svc.mu.Unlock()
	}
	if sized {
		// The sized link would not download (e.g. a provider
		// rejecting the rewritten size): hand the webview the
		// plain unsized link instead of a broken sized one.
		// Deliberately NOT written to the disk cache — caching
		// the small image under this tier's key would pin the
		// blur forever; the next entry retries the sized link.
		if plain, err := th.Thumbnail(ctx, ref); err == nil && plain != "" && plain != u {
			return &GalleryThumbResult{URL: plain}, nil
		}
	}
	return &GalleryThumbResult{URL: u}, nil
}

// downloadThumb fetches one native thumbnail link with a
// timeout and size cap, validating it really is an image.
func (svc *galleryThumbService) downloadThumb(ctx context.Context, u string) ([]byte, string, error) {
	select {
	case svc.sem <- struct{}{}:
		defer func() { <-svc.sem }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := netproxy.NewClient(15).Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("thumbnail link http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > 8<<20 {
		return nil, "", fmt.Errorf("thumbnail link size %d out of range", len(data))
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, "", fmt.Errorf("thumbnail link is not an image")
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") {
		ct = "image/" + format
	}
	return data, ct, nil
}

// nativeBytes caches provider thumbnail bytes (Box) on disk
// and serves them as a data URL.
func (svc *galleryThumbService) nativeBytes(ctx context.Context, a *App, tb storage.ThumbnailByter, bucket, mountID, ref string, width int, key string) (*GalleryThumbResult, error) {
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
	svc.writeCache(a, bucket, key, data)
	w, hh := imageDims(data)
	return &GalleryThumbResult{
		URL:   "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
		Width: w, Height: hh,
	}, nil
}

var errGalleryUndecodable = errors.New("gallery: undecodable image")

// generate downloads the original (EXIF embedded thumbnail
// first for JPEGs) and scales it down locally.
func (svc *galleryThumbService) generate(ctx context.Context, a *App, h MountHandle, bucket, mountID, ref, name string, width int, key string) (*GalleryThumbResult, error) {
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
		if thumb, orient, err := svc.exifThumbnail(ctx, h, ref, width); err == nil && thumb != nil {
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
	svc.writeCache(a, bucket, key, data)
	return &GalleryThumbResult{
		URL:       "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data),
		Generated: true,
		Width:     origW, Height: origH,
	}, nil
}

// exifThumbnail reads the head of a JPEG and extracts the EXIF
// embedded thumbnail when it is big enough to serve. Returns
// (nil, orientation, nil) when there is none worth using.
func (svc *galleryThumbService) exifThumbnail(ctx context.Context, h MountHandle, ref string, width int) (image.Image, int, error) {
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
	if !exifThumbUsable(img.Bounds().Dx(), img.Bounds().Dy(), orient, width) {
		return nil, orient, nil
	}
	return img, orient, nil
}

// exifThumbUsable decides whether the EXIF embedded thumbnail
// is big enough for the requested tier. Embedded thumbs are
// usually 160–320px: fine for a 320 card, but serving one at
// the 640/960 Retina tiers is exactly the blur this service
// exists to avoid — those tiers generate from the original
// instead. Orientation 5–8 swaps the axes, so the effective
// display width is the stored height.
func exifThumbUsable(w, h, orientation, width int) bool {
	eff := w
	if orientation >= 5 && orientation <= 8 {
		eff = h
	}
	return eff >= width
}

// --- disk cache ---
//
// Layout: <dir>/<sourceID>/<key>.img (+ .neg negative
// markers), one bucket per gallery source so removing a
// source (or its drive) deletes exactly its cache. Requests
// without a source land in _shared. The pre-bucket flat
// layout is invalidated at startup (files deleted, thumbs
// regenerate) — simpler and safer than migrating keys whose
// source is unknown. The directory is the OS cache dir: the
// system may purge it, everything regenerates, cloud data
// is never in here.

func (svc *galleryThumbService) cachePath(bucket, key string) string {
	return filepath.Join(svc.dir, bucket, key+".img")
}

// galleryThumbVersionMarker records that the cache dir
// holds only current-version keys. Its absence means
// pre-v2 files may be present (old small images under
// keys the new tiers would have collided with).
const galleryThumbVersionMarker = ".thumb-cache-" + galleryThumbCacheVersion

// initCacheDir clears crash leftovers (.part), invalidates
// the legacy flat layout, purges pre-version cache files
// once, and builds the in-memory account with one walk.
// The purge is safe: this is the OS cache dir, every file
// regenerates on demand, and cloud data is never here —
// keeping the old files would only leave them counting
// against the cap until LRU eventually evicted them.
func (svc *galleryThumbService) initCacheDir() {
	entries, err := os.ReadDir(svc.dir)
	if err != nil {
		return
	}
	versioned := false
	for _, e := range entries {
		if e.Name() == galleryThumbVersionMarker {
			versioned = true
		}
	}
	for _, e := range entries {
		p := filepath.Join(svc.dir, e.Name())
		if !e.IsDir() {
			if e.Name() == galleryThumbVersionMarker {
				continue
			}
			// Legacy flat file or stray .part: invalidate.
			_ = os.Remove(p)
			continue
		}
		inner, _ := os.ReadDir(p)
		for _, f := range inner {
			fp := filepath.Join(p, f.Name())
			if strings.HasSuffix(f.Name(), ".part") {
				_ = os.Remove(fp)
				continue
			}
			if !versioned &&
				(strings.HasSuffix(f.Name(), ".img") || strings.HasSuffix(f.Name(), ".neg")) {
				// Pre-v2 key: unreachable by the new keys,
				// possibly a blurry old-tier image. Delete
				// rather than let it linger against the cap.
				_ = os.Remove(fp)
				continue
			}
			if strings.HasSuffix(f.Name(), ".img") {
				if fi, err := f.Info(); err == nil {
					svc.totalBytes += fi.Size()
					svc.fileCount++
				}
			}
		}
	}
	if !versioned {
		_ = os.WriteFile(filepath.Join(svc.dir, galleryThumbVersionMarker),
			[]byte(galleryThumbCacheVersion+"\n"), 0o644)
	}
}

func (svc *galleryThumbService) readCache(bucket, key string) ([]byte, string, error) {
	p := svc.cachePath(bucket, key)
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

func (svc *galleryThumbService) writeCache(a *App, bucket, key string, data []byte) {
	// Tombstone check through rename under bucketMu: a
	// concurrent deleteBucket either runs wholly before
	// (tombstone seen, nothing written) or wholly after
	// (its RemoveAll takes this file too) — never between
	// the check and the write, resurrecting the bucket.
	svc.bucketMu.Lock()
	if svc.bucketRemoved(bucket) {
		svc.bucketMu.Unlock()
		return // source removed mid-generation: do not resurrect
	}
	p := svc.cachePath(bucket, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		svc.bucketMu.Unlock()
		return
	}
	tmp := p + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		svc.bucketMu.Unlock()
		return
	}
	var oldSize int64
	replacing := false
	if fi, err := os.Stat(p); err == nil {
		oldSize, replacing = fi.Size(), true
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		svc.bucketMu.Unlock()
		return
	}
	svc.mu.Lock()
	svc.totalBytes += int64(len(data)) - oldSize
	if !replacing {
		svc.fileCount++
	}
	over := svc.totalBytes
	svc.mu.Unlock()
	svc.bucketMu.Unlock()
	limitMB := galleryThumbDefaultLimitMB
	if s, err := a.GetSettings(); err == nil && s.GalleryThumbCacheLimitMB > 0 {
		limitMB = s.GalleryThumbCacheLimitMB
	}
	if over > int64(limitMB)<<20 {
		svc.trim(int64(limitMB) << 20)
	}
}

// trim batch-evicts least-recently-accessed thumbs down to
// 90% of the cap, but only when the in-memory account says
// we are over it — the directory walk happens here, never
// on every write. Settings shrinking the cap calls this too.
func (svc *galleryThumbService) trim(limitBytes int64) {
	svc.mu.Lock()
	over := svc.totalBytes > limitBytes
	svc.mu.Unlock()
	if !over {
		return
	}
	// Walk + evict + account under bucketMu so a concurrent
	// deleteBucket/writeCache cannot double-count the same
	// bytes in the in-memory account.
	svc.bucketMu.Lock()
	defer svc.bucketMu.Unlock()
	type f struct {
		path string
		size int64
		mod  time.Time
	}
	var files []f
	var total int64
	buckets, _ := os.ReadDir(svc.dir)
	for _, b := range buckets {
		if !b.IsDir() {
			continue
		}
		inner, _ := os.ReadDir(filepath.Join(svc.dir, b.Name()))
		for _, e := range inner {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".img") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			files = append(files, f{filepath.Join(svc.dir, b.Name(), e.Name()), info.Size(), info.ModTime()})
			total += info.Size()
		}
	}
	target := limitBytes * 9 / 10
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	removedBytes := int64(0)
	removedCount := 0
	for _, file := range files {
		if total-removedBytes <= target {
			break
		}
		if err := os.Remove(file.path); err == nil {
			removedBytes += file.size
			removedCount++
		}
	}
	svc.mu.Lock()
	svc.totalBytes = total - removedBytes
	svc.fileCount -= removedCount
	if svc.fileCount < 0 {
		svc.fileCount = 0
	}
	svc.mu.Unlock()
}

// deleteBucket removes one source's whole cache bucket
// (source removed / drive deleted) and settles the account.
func (svc *galleryThumbService) deleteBucket(bucket string) {
	svc.bucketMu.Lock()
	defer svc.bucketMu.Unlock()
	svc.mu.Lock()
	if svc.removedBuckets == nil {
		svc.removedBuckets = map[string]bool{}
	}
	svc.removedBuckets[bucket] = true
	svc.mu.Unlock()
	dir := filepath.Join(svc.dir, bucket)
	var bytes int64
	count := 0
	inner, _ := os.ReadDir(dir)
	for _, e := range inner {
		if strings.HasSuffix(e.Name(), ".img") {
			if fi, err := e.Info(); err == nil {
				bytes += fi.Size()
				count++
			}
		}
	}
	_ = os.RemoveAll(dir)
	svc.mu.Lock()
	svc.totalBytes -= bytes
	if svc.totalBytes < 0 {
		svc.totalBytes = 0
	}
	svc.fileCount -= count
	if svc.fileCount < 0 {
		svc.fileCount = 0
	}
	svc.mu.Unlock()
}

// deleteKey removes one item's cached thumb + negative
// marker (file changed/deleted in a scan) at one width;
// callers loop galleryThumbWidths.
func (svc *galleryThumbService) deleteKey(bucket, key string) {
	svc.bucketMu.Lock()
	defer svc.bucketMu.Unlock()
	p := svc.cachePath(bucket, key)
	if fi, err := os.Stat(p); err == nil {
		if os.Remove(p) == nil {
			svc.mu.Lock()
			svc.totalBytes -= fi.Size()
			if svc.totalBytes < 0 {
				svc.totalBytes = 0
			}
			if svc.fileCount > 0 {
				svc.fileCount--
			}
			svc.mu.Unlock()
		}
	}
	_ = os.Remove(svc.negativePath(bucket, key))
}

// GalleryThumbCacheInfo reports the on-disk thumbnail cache
// for Settings → 缓存： totals from the in-memory account,
// per-source rows from one bucket walk (settings page only).
func (a *App) GalleryThumbCacheInfo() (*GalleryThumbCacheInfo, error) {
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	info := &GalleryThumbCacheInfo{LimitMB: galleryThumbDefaultLimitMB}
	if s, err := a.GetSettings(); err == nil && s.GalleryThumbCacheLimitMB > 0 {
		info.LimitMB = s.GalleryThumbCacheLimitMB
	}
	names := map[string]string{}
	sourcesKnown := false
	if rows, err := a.DB.ListGallerySources(); err == nil {
		sourcesKnown = true
		for _, r := range rows {
			names[r.ID] = a.gallerySourceLabel(r)
		}
	}
	buckets, _ := os.ReadDir(svc.dir)
	for _, b := range buckets {
		if !b.IsDir() {
			continue
		}
		if sourcesKnown && b.Name() != "_shared" {
			if _, ok := names[b.Name()]; !ok {
				// The names snapshot predates the bucket
				// walk: a source added in between (its first
				// thumbnail already landed) is live, and
				// deleteBucket would tombstone it for the
				// process — its thumbs would never cache
				// again. Re-check the source list right
				// before pruning; only a bucket still
				// unknown then is a true orphan (source
				// removed while a thumbnail was in flight,
				// or by an older build).
				if rows, err := a.DB.ListGallerySources(); err == nil {
					for _, r := range rows {
						names[r.ID] = a.gallerySourceLabel(r)
					}
				}
				if _, ok := names[b.Name()]; !ok {
					svc.deleteBucket(b.Name())
					continue
				}
			}
		}
		row := GalleryThumbCacheSource{SourceID: b.Name(), SourceName: names[b.Name()]}
		if row.SourceName == "" {
			row.SourceName = "其他"
		}
		inner, _ := os.ReadDir(filepath.Join(svc.dir, b.Name()))
		for _, e := range inner {
			if strings.HasSuffix(e.Name(), ".img") {
				if fi, err := e.Info(); err == nil {
					row.SizeBytes += fi.Size()
					row.FileCount++
				}
			}
		}
		if row.FileCount > 0 {
			info.Sources = append(info.Sources, row)
		}
	}
	sort.Slice(info.Sources, func(i, j int) bool {
		return info.Sources[i].SizeBytes > info.Sources[j].SizeBytes
	})
	// Totals after any orphan prune above.
	svc.mu.Lock()
	info.SizeBytes = svc.totalBytes
	info.FileCount = svc.fileCount
	svc.mu.Unlock()
	return info, nil
}

// ClearGalleryThumbCache wipes every bucket. Thumbs
// regenerate on demand; cloud files are never touched.
func (a *App) ClearGalleryThumbCache() (*GalleryThumbCacheInfo, error) {
	svc, err := a.galleryThumbs()
	if err != nil {
		return nil, fmt.Errorf("app: 缩略图缓存目录不可用，请重试")
	}
	svc.bucketMu.Lock()
	entries, _ := os.ReadDir(svc.dir)
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(svc.dir, e.Name()))
	}
	// Keep the version marker: without it the next start
	// would purge the fresh current-version cache as if
	// it were pre-version leftovers.
	_ = os.WriteFile(filepath.Join(svc.dir, galleryThumbVersionMarker),
		[]byte(galleryThumbCacheVersion+"\n"), 0o644)
	svc.mu.Lock()
	svc.native = map[string]galleryNativeThumb{}
	svc.totalBytes = 0
	svc.fileCount = 0
	svc.mu.Unlock()
	svc.bucketMu.Unlock()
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
