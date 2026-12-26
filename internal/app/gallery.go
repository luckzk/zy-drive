// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// gallery.go — the gallery page (user decision 2026-12-26, after
// the ZFile comparison): an independent page where the user
// picks whole drives or folders as sources and manages them in
// one place. It is NOT a file-list view mode and never switches
// by image ratio. Sources are scanned (photos + videos,
// recursive) into a local index (internal/cache/gallery.go);
// the gallery stream reads the index, never the cloud, so
// opening the page costs no provider calls. Thumbnails go
// through the unified service in gallery_thumb.go.
//
// Vaults never become gallery sources: the add-source dialog
// lists plain mounts only, and AddGallerySources refuses vault
// mount IDs outright (plaintext must not leave the vault).

// GalleryThumbMode names how a mount's thumbnails are served,
// for the source cards and the add-source dialog. The frontend
// words it; the backend decides it from the provider kind so
// the two can never disagree.
type GalleryThumbMode string

const (
	// GalleryThumbNative: the provider has an official
	// thumbnail API and ZyDrive uses it (OneDrive, Google
	// Drive, Dropbox, Drime, 天翼， pCloud getthumblink, Box
	// thumbnail endpoint via the byte interface).
	GalleryThumbNative GalleryThumbMode = "native"
	// GalleryThumbGenerated: no official thumbnail API
	// (S3/R2, MEGA, local) — the backend downloads the
	// original and scales it down locally, cached on disk.
	GalleryThumbGenerated GalleryThumbMode = "generated"
)

// galleryThumbModeOf reports the thumbnail mode for a provider
// kind. Box/pCloud were verified against their official docs
// (2026-12-26): both have official thumbnail endpoints, so
// they are native once the drivers implement them.
func galleryThumbModeOf(kind domain.ProviderKind) GalleryThumbMode {
	switch kind {
	case domain.ProviderOneDrive, domain.ProviderDrive,
		domain.ProviderDropbox, domain.ProviderDrime,
		domain.ProviderCloud189, domain.ProviderBox,
		domain.ProviderPCloud:
		return GalleryThumbNative
	default:
		return GalleryThumbGenerated
	}
}

// GallerySource is one picked source as the frontend reads it.
type GallerySource struct {
	ID         string           `json:"id"`
	MountID    string           `json:"mountId"`
	MountName  string           `json:"mountName"`
	Provider   string           `json:"provider"`
	Ref        string           `json:"ref"`
	Path       string           `json:"path"`
	Enabled    bool             `json:"enabled"`
	ItemCount  int              `json:"itemCount"`
	ThumbMode  GalleryThumbMode `json:"thumbMode"`
	Scanning   bool             `json:"scanning"`
	LastScanAt string           `json:"lastScanAt,omitempty"` // RFC3339, "" = never
}

// GallerySourceInput is one pick from the add-source dialog:
// a whole drive (Ref = mount root) or one folder.
type GallerySourceInput struct {
	MountID string `json:"mountId"`
	Ref     string `json:"ref"`
	Path    string `json:"path"`
}

// GalleryItem is one indexed photo/video as the frontend reads
// it. Width/Height/DurationSec are 0 when unknown — the UI
// shows nothing rather than inventing a number.
type GalleryItem struct {
	SourceID    string  `json:"sourceId"`
	MountID     string  `json:"mountId"`
	Ref         string  `json:"ref"`
	Path        string  `json:"path"`
	Name        string  `json:"name"`
	Kind        string  `json:"kind"` // image | video
	Size        int64   `json:"size"`
	ModTime     string  `json:"modTime"` // RFC3339
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	DurationSec float64 `json:"durationSec,omitempty"`
}

// GalleryItemsPage is one page of the gallery stream.
type GalleryItemsPage struct {
	Items []GalleryItem `json:"items"`
	Total int           `json:"total"`
}

// galleryScanState tracks in-flight scans (dedupe per source +
// the Scanning flag on source cards). Lazily created.
type galleryScanState struct {
	mu      sync.Mutex
	running map[string]bool
}

func (a *App) galleryScans() *galleryScanState {
	a.galleryMu.Lock()
	defer a.galleryMu.Unlock()
	if a.galleryScan == nil {
		a.galleryScan = &galleryScanState{running: map[string]bool{}}
	}
	return a.galleryScan
}

func (g *galleryScanState) tryStart(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running[id] {
		return false
	}
	g.running[id] = true
	return true
}

func (g *galleryScanState) done(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.running, id)
}

func (g *galleryScanState) isRunning(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running[id]
}

func newGallerySourceID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "gal-" + hex.EncodeToString(b[:])
}

// ListGallerySources returns every picked source with its
// mount's display name and thumbnail mode. Sources whose mount
// was deleted stay listed (greyed by the UI via mountName
// fallback) so the user can remove them — never silently
// dropped.
func (a *App) ListGallerySources() ([]GallerySource, error) {
	rows, err := a.DB.ListGallerySources()
	if err != nil {
		return nil, fmt.Errorf("app: 读取画廊来源失败，请重试")
	}
	out := make([]GallerySource, 0, len(rows))
	for _, r := range rows {
		out = append(out, a.gallerySourceView(r))
	}
	return out, nil
}

func (a *App) gallerySourceView(r cache.GallerySource) GallerySource {
	v := GallerySource{
		ID: r.ID, MountID: r.MountID, Ref: r.Ref, Path: r.Path,
		Enabled: r.Enabled, ItemCount: r.ItemCount,
		Scanning: a.galleryScans().isRunning(r.ID),
	}
	if !r.LastScanAt.IsZero() {
		v.LastScanAt = r.LastScanAt.UTC().Format(time.RFC3339)
	}
	if h, ok := a.Mount(r.MountID); ok && h.Mount != nil {
		v.MountName = mountDisplayName(h.Mount)
		v.Provider = string(h.Mount.Provider)
		v.ThumbMode = galleryThumbModeOf(h.Mount.Provider)
	} else {
		v.MountName = "已删除的网盘"
		v.ThumbMode = GalleryThumbGenerated
	}
	return v
}

// AddGallerySources records the picks and starts a background
// scan per new source. Already-picked folders are skipped, not
// duplicated. The scan reports through gallery.scan events;
// the call itself returns at once so browsing never blocks.
func (a *App) AddGallerySources(inputs []GallerySourceInput) ([]GallerySource, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("app: 还没勾选网盘或文件夹")
	}
	var out []GallerySource
	for _, in := range inputs {
		if _, isVault := parseVaultMountID(in.MountID); isVault {
			return nil, fmt.Errorf("app: 保险库不能加入画廊，保险库里的文件请在保险库里看")
		}
		h, ok := a.Mount(in.MountID)
		if !ok {
			return nil, errUnknownMount
		}
		ref := in.Ref
		p := in.Path
		if p == "" {
			p = "/"
		}
		// Whole-drive pick: the dialog sends the mount root ref;
		// normalise it to the stored form so re-adding the same
		// drive dedupes instead of stacking rows.
		if p == "/" {
			ref = h.Mount.RootRef
		}
		row, added, err := a.DB.AddGallerySource(cache.GallerySource{
			ID: newGallerySourceID(), MountID: in.MountID,
			Ref: ref, Path: p, Enabled: true,
		})
		if err != nil {
			log.Printf("gallery: add source mount=%s: %v", in.MountID, err)
			return nil, fmt.Errorf("app: 添加画廊来源失败，请重试")
		}
		out = append(out, a.gallerySourceView(row))
		if added {
			a.startGalleryScan(row)
		}
	}
	return out, nil
}

// RemoveGallerySource deletes one source and its index. Cloud
// files are never touched.
func (a *App) RemoveGallerySource(id string) error {
	if err := a.DB.RemoveGallerySource(id); err != nil {
		log.Printf("gallery: remove source: %v", err)
		return fmt.Errorf("app: 移除画廊来源失败，请重试")
	}
	return nil
}

// SetGallerySourceEnabled flips the show/hide switch.
func (a *App) SetGallerySourceEnabled(id string, enabled bool) error {
	if err := a.DB.SetGallerySourceEnabled(id, enabled); err != nil {
		log.Printf("gallery: set enabled: %v", err)
		return fmt.Errorf("app: 保存画廊来源开关失败，请重试")
	}
	return nil
}

// RescanGallerySource starts a background incremental rescan
// of one source (id) or every source (id == ""). Sources
// already scanning are skipped.
func (a *App) RescanGallerySource(id string) error {
	rows, err := a.DB.ListGallerySources()
	if err != nil {
		return fmt.Errorf("app: 读取画廊来源失败，请重试")
	}
	started := 0
	for _, r := range rows {
		if id != "" && r.ID != id {
			continue
		}
		if a.startGalleryScan(r) {
			started++
		}
	}
	if id != "" && started == 0 {
		// Either unknown or already scanning; the UI toast
		// wording covers both without inventing state.
		return fmt.Errorf("app: 这个来源正在扫描，稍等一下就好")
	}
	return nil
}

// ListGalleryItems returns one page of the stream (enabled
// sources, newest first). sourceID "" = all enabled sources.
func (a *App) ListGalleryItems(sourceID string, limit, offset int) (*GalleryItemsPage, error) {
	rows, total, err := a.DB.ListGalleryItems(sourceID, limit, offset)
	if err != nil {
		log.Printf("gallery: list items: %v", err)
		return nil, fmt.Errorf("app: 读取画廊失败，请重试")
	}
	items := make([]GalleryItem, 0, len(rows))
	for _, r := range rows {
		items = append(items, GalleryItem{
			SourceID: r.SourceID, MountID: r.MountID, Ref: r.Ref,
			Path: r.Path, Name: r.Name, Kind: r.Kind, Size: r.Size,
			ModTime:     r.ModTime.UTC().Format(time.RFC3339),
			Width:       r.Width,
			Height:      r.Height,
			DurationSec: r.DurationSec,
		})
	}
	return &GalleryItemsPage{Items: items, Total: total}, nil
}

// startGalleryScan launches the background scan if the source
// is not already scanning. Returns whether it started.
func (a *App) startGalleryScan(src cache.GallerySource) bool {
	scans := a.galleryScans()
	if !scans.tryStart(src.ID) {
		return false
	}
	go func() {
		defer scans.done(src.ID)
		a.runGalleryScan(src)
	}()
	return true
}

// galleryMediaKind classifies a file name as gallery media:
// "image", "video", or "" (not gallery material). Extension
// sets mirror the frontend (icons.tsx IMAGE_EXTS / videoExt.ts)
// plus the camera formats a photo folder actually holds.
func galleryMediaKind(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	switch ext {
	case "jpg", "jpeg", "png", "gif", "webp", "bmp", "heic", "heif",
		"avif", "tif", "tiff", "svg", "ico",
		"raw", "cr2", "cr3", "nef", "arw", "dng", "orf", "rw2":
		return "image"
	case "mp4", "mov", "m4v", "mkv", "avi", "webm", "wmv", "flv",
		"mpg", "mpeg", "m2ts", "3gp", "vob", "rmvb", "rm":
		return "video"
	}
	return ""
}

// galleryDirFingerprint hashes one folder listing (names,
// kinds, sizes, mtimes) so a rescan can tell "nothing changed
// here" without rewriting the folder's items.
func galleryDirFingerprint(nodes []domain.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		parts = append(parts, fmt.Sprintf("%s\x00%t\x00%d\x00%d",
			n.Ref, n.IsDir, n.Size, n.ModTime.Unix()))
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:16])
}

// runGalleryScan walks one source recursively, one List per
// folder, sequential within the source (provider 429 policy
// stays the driver's own retry/backoff — the scan never
// parallel-hammers a drive). Folders whose listing fingerprint
// matches the stored one keep their indexed items untouched;
// changed folders are rewritten; vanished folders are pruned.
// Progress and the outcome go out as gallery.scan events with
// a human sentence for the Toast.
func (a *App) runGalleryScan(src cache.GallerySource) {
	label := a.gallerySourceLabel(src)
	a.Events().Publish(Event{
		Type: EventGalleryScanProgress, JobID: "gallery:" + src.ID,
		MountID: src.MountID,
		Message: fmt.Sprintf("正在扫描画廊来源「%s」…", label),
	})
	fail := func(err error) {
		log.Printf("gallery: scan %s mount=%s: %v", src.ID, src.MountID, err)
		a.Events().Publish(Event{
			Type: EventGalleryScanFailed, JobID: "gallery:" + src.ID,
			MountID: src.MountID,
			Message: fmt.Sprintf("画廊来源「%s」扫描失败：%s",
				label, humanCloudError("扫描", providerKindOf(a, src.MountID), err)),
		})
	}
	h, ok := a.Mount(src.MountID)
	if !ok {
		fail(errUnknownMount)
		return
	}
	ctx := context.Background()
	oldFP, err := a.DB.GalleryDirFingerprints(src.ID)
	if err != nil {
		fail(err)
		return
	}
	res := cache.GalleryScanResult{
		ChangedDirs:  map[string][]cache.GalleryItem{},
		Fingerprints: map[string]string{},
	}
	seenDirs := map[string]string{} // dir ref -> display path ("/照片/")
	type dirTask struct {
		ref  string
		path string // display path with trailing slash, "/" for root
	}
	rootPath := src.Path
	if !strings.HasSuffix(rootPath, "/") {
		rootPath += "/"
	}
	queue := []dirTask{{ref: src.Ref, path: rootPath}}
	visited := 0
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		nodes, err := h.Provider.List(ctx, dir.ref)
		if err != nil {
			fail(err)
			return
		}
		visited++
		seenDirs[dir.ref] = dir.path
		fp := galleryDirFingerprint(nodes)
		res.Fingerprints[dir.ref] = fp
		changed := oldFP[dir.ref] != fp
		var items []cache.GalleryItem
		for _, n := range nodes {
			if n.IsDir {
				queue = append(queue, dirTask{
					ref:  n.Ref,
					path: strings.TrimSuffix(n.Path, "/") + "/",
				})
				continue
			}
			if !changed {
				continue
			}
			kind := galleryMediaKind(n.Name)
			if kind == "" {
				continue
			}
			items = append(items, cache.GalleryItem{
				SourceID: src.ID, MountID: src.MountID, Ref: n.Ref,
				Path: n.Path, Name: n.Name, Kind: kind, Size: n.Size,
				ModTime: n.ModTime, ThumbURL: n.ThumbURL,
			})
		}
		if changed {
			res.ChangedDirs[dir.ref] = items
			res.ChangedDirPaths = append(res.ChangedDirPaths, dir.path)
		}
		if visited%50 == 0 {
			a.Events().Publish(Event{
				Type: EventGalleryScanProgress, JobID: "gallery:" + src.ID,
				MountID: src.MountID,
				Message: fmt.Sprintf("正在扫描画廊来源「%s」，已看 %d 个文件夹…", label, visited),
			})
		}
	}
	// Folders indexed before but not seen now have vanished
	// (deleted or moved): prune their items by path prefix.
	// Their display paths are reconstructed from the source
	// root + the old fingerprint keys only when the ref IS a
	// path (path-based drives); for ID-based drives the path
	// is unknown, so prune by item path discovery instead:
	// any indexed item whose folder was not visited is stale.
	// The cache layer prunes by prefix, so collect prefixes
	// from the items themselves via a full read when needed.
	if len(oldFP) > 0 {
		removed, err := a.galleryRemovedDirPaths(src, seenDirs)
		if err != nil {
			fail(err)
			return
		}
		res.RemovedDirPaths = removed
	}
	// Total after the write: count what will be there. Changed
	// folders contribute their fresh items; unchanged folders
	// keep theirs. The DB count after applying is the truth,
	// so apply with a provisional total, then stamp the real
	// count via a second lightweight update in ApplyGalleryScan
	// (TotalItems is recomputed there from the table when < 0).
	res.TotalItems = -1
	if err := a.DB.ApplyGalleryScan(src.ID, res); err != nil {
		fail(err)
		return
	}
	count, _ := a.DB.GalleryItemCount(src.ID)
	a.Events().Publish(Event{
		Type: EventGalleryScanDone, JobID: "gallery:" + src.ID,
		MountID: src.MountID,
		Message: fmt.Sprintf("画廊来源「%s」扫描完成，共 %d 张照片和视频。", label, count),
	})
}

// galleryRemovedDirPaths finds display-path prefixes of
// indexed items whose containing folder was not visited in
// this scan. It reads the source's items once (index-local,
// no cloud calls) and groups by parent path.
func (a *App) galleryRemovedDirPaths(src cache.GallerySource, seenDirs map[string]string) ([]string, error) {
	seenPaths := map[string]bool{}
	for _, p := range seenDirs {
		seenPaths[p] = true
	}
	// Page through the source's items via the stream query
	// (enabled or not — use a direct count+list on the DB).
	items, err := a.DB.ListGalleryItemsBySource(src.ID)
	if err != nil {
		return nil, err
	}
	removed := map[string]bool{}
	for _, it := range items {
		parent := it.Path[:strings.LastIndex(it.Path, "/")+1]
		if !seenPaths[parent] {
			removed[parent] = true
		}
	}
	out := make([]string, 0, len(removed))
	for p := range removed {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

// gallerySourceLabel is the human name for scan Toasts:
// "OneDrive · 照片" / "OneDrive（整个网盘）".
func (a *App) gallerySourceLabel(src cache.GallerySource) string {
	name := "网盘"
	if h, ok := a.Mount(src.MountID); ok && h.Mount != nil {
		name = mountDisplayName(h.Mount)
	}
	if src.Path == "/" || src.Path == "" {
		return name + "（整个网盘）"
	}
	return name + " · " + strings.Trim(src.Path, "/")
}
