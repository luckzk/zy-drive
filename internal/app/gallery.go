// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	case domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderDrive,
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
	ImageCount int              `json:"imageCount"`
	VideoCount int              `json:"videoCount"`
	ThumbMode  GalleryThumbMode `json:"thumbMode"`
	Scanning   bool             `json:"scanning"`
	// ScanningMode is "delta" | "full" while Scanning, ""
	// otherwise (or before the scan picks its path).
	ScanningMode string `json:"scanningMode,omitempty"`
	// LastScanMode is "delta" | "full" | "" (never scanned):
	// how the last completed scan ran, for the card label.
	LastScanMode string `json:"lastScanMode,omitempty"`
	LastScanAt   string `json:"lastScanAt,omitempty"` // RFC3339, "" = never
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
//
// Removing a source mid-scan cancels it: cancel() tombstones
// the id (source ids are random and never reused, so the
// tombstone can live for the process) and cancels the scan
// context, so provider calls stop, the write-back is refused
// (cache.ErrGallerySourceGone is the second line), and no
// scan-done Toast is published for a source the user just
// removed. tryStart refuses tombstoned ids, so a queued
// freshness rescan cannot resurrect a removed source either.
type galleryScanState struct {
	mu        sync.Mutex
	running   map[string]*galleryScanRun
	cancelled map[string]bool
	// Bounded scan parallelism (2026-12-29): every enabled
	// source used to scan at once — ten sources on three
	// drives meant ten concurrent tree walks hammering the
	// same accounts. At most galleryScanConcurrency sources
	// scan at once and never two on the same mount; the
	// rest queue inside their goroutine (the card already
	// reads 扫描中, which queueing honestly is).
	sem       chan struct{}
	mountSems map[string]chan struct{}
}

const galleryScanConcurrency = 3

type galleryScanRun struct {
	mode   string // "delta" | "full" | "" (undecided)
	cancel context.CancelFunc
}

func (a *App) galleryScans() *galleryScanState {
	a.galleryMu.Lock()
	defer a.galleryMu.Unlock()
	if a.galleryScan == nil {
		a.galleryScan = &galleryScanState{
			running:   map[string]*galleryScanRun{},
			cancelled: map[string]bool{},
			sem:       make(chan struct{}, galleryScanConcurrency),
			mountSems: map[string]chan struct{}{},
		}
	}
	return a.galleryScan
}

// tryStart registers a scan and returns its context. ok=false
// when the source is already scanning or was removed.
func (g *galleryScanState) tryStart(id string) (context.Context, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancelled[id] {
		return nil, false
	}
	if _, ok := g.running[id]; ok {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.running[id] = &galleryScanRun{cancel: cancel}
	return ctx, true
}

func (g *galleryScanState) done(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run, ok := g.running[id]; ok {
		run.cancel()
		delete(g.running, id)
	}
}

// cancel stops a running scan and tombstones the source id.
// Called before the source row is deleted, so the scan sees
// the cancellation before it can publish anything.
func (g *galleryScanState) cancel(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelled[id] = true
	if run, ok := g.running[id]; ok {
		run.cancel()
	}
}

// uncancel rolls back cancel's tombstone when the removal
// that prompted it failed: the source row still exists, so
// it must stay scannable instead of being refused by
// tryStart for the rest of the process. A scan cancelled by
// the attempt stays cancelled (its context is dead); only
// future scans are re-admitted.
func (g *galleryScanState) uncancel(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.cancelled, id)
}

func (g *galleryScanState) isCancelled(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cancelled[id]
}

func (g *galleryScanState) isRunning(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.running[id]
	return ok
}

// setMode records which path the running scan took, for the
// source card's 增量更新中/全量扫描中 label.
func (g *galleryScanState) setMode(id, mode string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run, ok := g.running[id]; ok {
		run.mode = mode
	}
}

func (g *galleryScanState) mode(id string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if run, ok := g.running[id]; ok {
		return run.mode
	}
	return ""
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
		ImageCount: r.ImageCount, VideoCount: r.VideoCount,
		Scanning:     a.galleryScans().isRunning(r.ID),
		ScanningMode: a.galleryScans().mode(r.ID),
		LastScanMode: r.LastScanMode,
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

// galleryCaseInsensitivePaths: drives whose display paths
// compare case-insensitively (same set the delta model uses).
func galleryCaseInsensitivePaths(kind domain.ProviderKind) bool {
	return kind == domain.ProviderDropbox || kind == domain.ProviderOneDrive || kind == domain.ProviderSharePoint
}

// galleryOverlapLabel words one side of an overlap error:
// "「OneDrive · 照片」" / "「OneDrive · 整个网盘」" — drive name
// and folder, never an internal id.
func galleryOverlapLabel(mountName, path string) string {
	if path == "/" || path == "" {
		return "「" + mountName + " · 整个网盘」"
	}
	return "「" + mountName + " · " + strings.Trim(path, "/") + "」"
}

func galleryOverlapError(mountName, candidatePath, otherPath string, otherIsExisting bool) error {
	other := galleryOverlapLabel(mountName, otherPath)
	if otherIsExisting {
		other = "已添加的" + other
	}
	return fmt.Errorf("app: %s和%s重叠，同一批照片会重复出现、计数翻倍。请先移除其中一个，或只选不重叠的文件夹",
		galleryOverlapLabel(mountName, candidatePath), other)
}

// AddGallerySources records the picks and starts a background
// scan per new source. Already-picked folders are skipped, not
// duplicated. The scan reports through gallery.scan events;
// the call itself returns at once so browsing never blocks.
//
// Overlapping picks are refused whole-batch, before anything
// is stored: a whole drive over an existing folder source (or
// the reverse), and parent+child folders ticked in one go,
// would index the same photos twice. The error names the
// drive and both folders. The store re-checks inside its
// insert transaction (concurrent adds), and that refusal is
// worded the same way here.
func (a *App) AddGallerySources(inputs []GallerySourceInput) ([]GallerySource, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("app: 还没勾选网盘或文件夹")
	}
	existing, err := a.DB.ListGallerySources()
	if err != nil {
		return nil, fmt.Errorf("app: 读取画廊来源失败，请重试")
	}
	type pick struct {
		row       cache.GallerySource
		mountName string
		ci        bool
	}
	var picks []pick
	for _, in := range inputs {
		if _, isVault := parseVaultMountID(in.MountID); isVault {
			return nil, fmt.Errorf("app: 保险库不能加入画廊，保险库里的文件请在保险库里看")
		}
		h, ok := a.Mount(in.MountID)
		if !ok {
			return nil, errUnknownMount
		}
		for _, seg := range strings.Split(in.Path, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("app: 这个文件夹路径不对，请重新选择")
			}
		}
		p := galleryNormalizeSourcePath(in.Path)
		ref := in.Ref
		// Whole-drive pick: the dialog sends the mount root ref;
		// normalise it to the stored form so re-adding the same
		// drive dedupes instead of stacking rows.
		if p == "/" {
			ref = h.Mount.RootRef
		}
		mountName := mountDisplayName(h.Mount)
		ci := galleryCaseInsensitivePaths(h.Mount.Provider)
		// Exact duplicate inside the batch: one pick, not an error.
		dup := false
		for _, prev := range picks {
			if prev.row.MountID == in.MountID && prev.row.Ref == ref &&
				prev.row.Path == p {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		for _, prev := range picks {
			if prev.row.MountID != in.MountID {
				continue
			}
			if galleryPathsOverlapApp(p, prev.row.Path, ci) {
				return nil, galleryOverlapError(mountName, p, prev.row.Path, false)
			}
		}
		for _, row := range existing {
			if row.MountID != in.MountID {
				continue
			}
			// Exact re-add (same folder identity) dedupes in
			// the store; it is not an overlap.
			if row.Ref == ref && (ref != "" || p == "/") {
				continue
			}
			if galleryPathsOverlapApp(p, row.Path, ci) {
				return nil, galleryOverlapError(mountName, p, row.Path, true)
			}
		}
		picks = append(picks, pick{
			row: cache.GallerySource{
				ID: newGallerySourceID(), MountID: in.MountID,
				Ref: ref, Path: p, Enabled: true,
				CaseInsensitivePaths: ci,
			},
			mountName: mountName, ci: ci,
		})
	}
	// One transaction for the whole batch, serialised
	// against concurrent adds: a refusal rolls back every
	// pick (nothing stored, nothing scanning behind the
	// error), and the read-then-write transaction cannot
	// lose to SQLITE_BUSY_SNAPSHOT under a racing add.
	batch := make([]cache.GallerySource, len(picks))
	for i, pk := range picks {
		batch[i] = pk.row
	}
	var rows []cache.GallerySource
	var added []bool
	err = a.DB.RunSerialized(func() error {
		var err error
		rows, added, err = a.DB.AddGallerySources(batch)
		return err
	})
	if err != nil {
		var oe *cache.GalleryOverlapError
		if errors.As(err, &oe) {
			// Lost a race with a concurrent add: word it
			// with the conflicting stored path.
			mountName := ""
			for _, pk := range picks {
				if pk.row.ID == oe.Candidate.ID {
					mountName = pk.mountName
					break
				}
			}
			return nil, galleryOverlapError(mountName, oe.Candidate.Path, oe.Existing.Path, true)
		}
		log.Printf("gallery: add sources: %v", err)
		return nil, fmt.Errorf("app: 添加画廊来源失败，请重试")
	}
	out := make([]GallerySource, 0, len(rows))
	for i, row := range rows {
		out = append(out, a.gallerySourceView(row))
		if added[i] {
			a.startGalleryScan(row)
		}
	}
	return out, nil
}

// galleryPathsOverlapApp mirrors cache.galleryPathsOverlap
// (the store checks again transactionally; this copy lets the
// app refuse the whole batch up front with a human sentence).
// galleryNormalizeSourcePath canonicalises a candidate
// source path (duplicate slashes collapsed, no trailing
// slash, root "/") so overlap checks cannot be slipped by
// spelling the same folder two ways.
func galleryNormalizeSourcePath(p string) string {
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		if seg != "" && seg != "." {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

func galleryPathsOverlapApp(a, b string, caseInsensitive bool) bool {
	norm := func(p string) string {
		p = galleryNormalizeSourcePath(p)
		if caseInsensitive {
			p = strings.ToLower(p)
		}
		return p
	}
	x, y := norm(a), norm(b)
	if x == y || x == "/" || y == "/" {
		return true
	}
	return strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/")
}

// RemoveGallerySource deletes one source, its index and its
// thumbnail cache bucket. Cloud files are never touched. A
// scan still running for it is cancelled first: it stops
// listing, its write-back is refused, and it publishes no
// scan-done Toast for a source that no longer exists. The
// bucket delete tombstones the bucket so an in-flight
// thumbnail cannot recreate it afterwards.
func (a *App) RemoveGallerySource(id string) error {
	a.galleryScans().cancel(id)
	if err := a.DB.RemoveGallerySource(id); err != nil {
		// The row survives, so the tombstone must not: left
		// in place it would refuse every future scan of a
		// source the user still has, permanently.
		a.galleryScans().uncancel(id)
		log.Printf("gallery: remove source: %v", err)
		return fmt.Errorf("app: 移除画廊来源失败，请重试")
	}
	if svc, err := a.galleryThumbs(); err == nil {
		svc.deleteBucket(galleryThumbBucket(id))
	}
	return nil
}

// galleryFreshnessAge is how stale an enabled source's index
// may be before entering the gallery triggers a background
// incremental rescan.
const galleryFreshnessAge = 30 * time.Minute

// MaybeRefreshGallerySources is called when the gallery page
// opens: enabled sources not scanned in 30 minutes rescan in
// the background (the stream serves the old index meanwhile,
// never blocks). Unchanged sources stay silent; a changed
// one refreshes the stream and Toasts via the usual
// gallery.scan-done event. Already-scanning sources are
// skipped by the same dedupe manual rescans use.
func (a *App) MaybeRefreshGallerySources() error {
	rows, err := a.DB.ListGallerySources()
	if err != nil {
		return fmt.Errorf("app: 读取画廊来源失败，请重试")
	}
	now := time.Now()
	for _, r := range rows {
		if !r.Enabled {
			continue
		}
		if !r.LastScanAt.IsZero() && now.Sub(r.LastScanAt) < galleryFreshnessAge {
			continue
		}
		a.startGalleryScanQuiet(r)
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
// of one source (id) or every enabled source (id == "", the
// gallery header's global 重新扫描）. Sources already scanning
// are skipped.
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
		if id == "" && !r.Enabled {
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
// includeVideos=false is the gallery's 展示视频 switch off:
// videos leave the stream and the total together.
func (a *App) ListGalleryItems(sourceID string, limit, offset int, includeVideos bool) (*GalleryItemsPage, error) {
	rows, total, err := a.DB.ListGalleryItems(sourceID, limit, offset, includeVideos)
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
	return a.startGalleryScanMode(src, false)
}

// startGalleryScanQuiet is the freshness rescan: silent
// unless something actually changed.
func (a *App) startGalleryScanQuiet(src cache.GallerySource) bool {
	return a.startGalleryScanMode(src, true)
}

func (a *App) startGalleryScanMode(src cache.GallerySource, quiet bool) bool {
	scans := a.galleryScans()
	ctx, ok := scans.tryStart(src.ID)
	if !ok {
		return false
	}
	go func() {
		defer scans.done(src.ID)
		// Mount slot before the global slot: sources queued
		// behind a same-mount sibling must not eat the
		// parallel slots other mounts could use.
		scans.mu.Lock()
		mountSem := scans.mountSems[src.MountID]
		if mountSem == nil {
			mountSem = make(chan struct{}, 1)
			scans.mountSems[src.MountID] = mountSem
		}
		scans.mu.Unlock()
		select {
		case mountSem <- struct{}{}:
			defer func() { <-mountSem }()
		case <-ctx.Done():
			return
		}
		select {
		case scans.sem <- struct{}{}:
			defer func() { <-scans.sem }()
		case <-ctx.Done():
			return
		}
		a.runGalleryScanMode(ctx, src, quiet)
	}()
	return true
}

// galleryScanAlive reports whether a scan may still publish
// and write: not cancelled by a removal, and the source row
// still exists (its drive may have been deleted mid-scan,
// which removes the row without going through
// RemoveGallerySource). Checked right before every publish
// so a removed source never Toasts "扫描完成".
func (a *App) galleryScanAlive(src cache.GallerySource) bool {
	if a.galleryScans().isCancelled(src.ID) {
		return false
	}
	_, err := a.DB.GallerySourceByID(src.ID)
	return err == nil
}

// clearGalleryNegatives drops a source's negative thumbnail
// markers after a completed scan: 重新扫描 is the user's
// "try again" for placeholders (re-authorized, network back,
// file fixed), and a 24h negative marker must not veto it.
// Only visible cards re-ask, through the usual queue.
func (a *App) clearGalleryNegatives(src cache.GallerySource) {
	if svc, err := a.galleryThumbs(); err == nil {
		svc.clearNegatives(galleryThumbBucket(src.ID))
	}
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

// galleryDirFingerprint hashes one folder listing (refs,
// names, paths, kinds, sizes, mtimes) so a rescan can tell
// "nothing changed here" without rewriting the folder's
// items. Name and Path MUST be in the hash: on ID-based
// drives (Google Drive) a rename keeps ref/size/mtime, so a
// fingerprint without them called the folder unchanged and
// the card kept the old name forever; a renamed folder also
// changes every child's Path, which is what makes the
// children's own folder fingerprint move so they are
// rewritten under the new path instead of pruned as vanished.
func galleryDirFingerprint(nodes []domain.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		parts = append(parts, fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%d\x00%d",
			n.Ref, n.Name, n.Path, n.IsDir, n.Size, n.ModTime.Unix()))
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:16])
}

// galleryDisplayPath canonicalises a provider display path to
// the index form "/照片/a.jpg". Path-based drives disagree on
// the leading slash （天翼 reports "a.jpg" / "照片/a.jpg"), and
// the prune logic keys on "/"-terminated parent prefixes — a
// root file stored as "a.jpg" computed parent "" and the
// second scan deleted the whole source index.
func galleryDisplayPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

// galleryFullScanMaxAge bounds how long delta scans may run
// before a calibration full scan: a change feed that silently
// drops an entry would otherwise drift the index forever.
const galleryFullScanMaxAge = 7 * 24 * time.Hour

// runGalleryScanMode picks the scan path: the provider change
// feed when the drive has one, the source carries a cursor
// bound to its index, and the last full scan is fresh enough;
// the fingerprint full scan otherwise (first scan, no feed,
// weekly calibration, or a delta scan that declined — dead
// cursor, feed error, unplaceable change). A declined delta
// always lands in a full scan that rebuilds index + cursor,
// never in silent staleness.
func (a *App) runGalleryScanMode(ctx context.Context, src cache.GallerySource, quiet bool) {
	if a.galleryScans().isCancelled(src.ID) {
		return
	}
	h, ok := a.Mount(src.MountID)
	if ok {
		if ds, hasDelta := deltaSourceOf(h.Provider); hasDelta &&
			src.DeltaCursor != "" && !src.LastFullScanAt.IsZero() &&
			time.Since(src.LastFullScanAt) < galleryFullScanMaxAge {
			a.galleryScans().setMode(src.ID, "delta")
			if a.runGalleryDeltaScan(ctx, src, quiet, h, ds) {
				return
			}
			// Declined (reason logged): full scan below.
			a.runGalleryFullScan(ctx, src, quiet, "变更流不可用，已全量扫描")
			return
		}
	}
	a.runGalleryFullScan(ctx, src, quiet, "")
}

// runGalleryFullScan walks one source recursively, one List per
// folder, sequential within the source (provider 429 policy
// stays the driver's own retry/backoff — the scan never
// parallel-hammers a drive). Folders whose listing fingerprint
// matches the stored one keep their indexed items untouched;
// changed folders are rewritten; vanished folders are pruned.
// Progress and the outcome go out as gallery.scan events with
// a human sentence for the Toast.
func (a *App) runGalleryScan(src cache.GallerySource) {
	a.runGalleryScanMode(context.Background(), src, false)
}

func (a *App) runGalleryFullScan(ctx context.Context, src cache.GallerySource, quiet bool, fallbackNote string) {
	a.galleryScans().setMode(src.ID, "full")
	label := a.gallerySourceLabel(src)
	if !quiet && a.galleryScanAlive(src) {
		a.Events().Publish(Event{
			Type: EventGalleryScanProgress, JobID: "gallery:" + src.ID,
			MountID: src.MountID,
			Message: fmt.Sprintf("正在全量扫描画廊来源「%s」…", label),
		})
	}
	fail := func(err error) {
		if errors.Is(err, cache.ErrGallerySourceGone) || ctx.Err() != nil ||
			!a.galleryScanAlive(src) {
			return // removed mid-scan: silent, no Toast, no orphan
		}
		log.Printf("gallery: scan %s mount=%s: %v", src.ID, src.MountID, err)
		// humanCloudError already leads with 「扫描失败：…」;
		// prefixing another 扫描失败 doubled it.
		a.Events().Publish(Event{
			Type: EventGalleryScanFailed, JobID: "gallery:" + src.ID,
			MountID: src.MountID,
			Message: fmt.Sprintf("画廊来源「%s」%s",
				label, humanCloudError("扫描", providerKindOf(a, src.MountID), err)),
		})
	}
	h, ok := a.Mount(src.MountID)
	if !ok {
		fail(errUnknownMount)
		return
	}
	// Capture the change cursor BEFORE walking (same
	// discipline as sync delta): changes landing mid-scan
	// replay on the next delta scan and diff out against
	// what this scan already saw. Best-effort — no cursor
	// only costs another full scan next time.
	capturedCursor := captureDeltaCursor(ctx, h.Provider)
	oldDirs, err := a.DB.GalleryDirs(src.ID)
	if err != nil {
		fail(err)
		return
	}
	// Pre-scan index snapshot: after applying, items whose
	// size/modTime changed or that vanished lose their cached
	// thumbnails immediately instead of waiting for LRU.
	oldItems, _ := a.DB.ListGalleryItemsBySource(src.ID)
	oldFP := map[string]string{}
	for ref, d := range oldDirs {
		oldFP[ref] = d.Fingerprint
	}
	res := cache.GalleryScanResult{
		ChangedDirs:  map[string][]cache.GalleryItem{},
		Fingerprints: map[string]string{},
		DirPaths:     map[string]string{},
		DeltaCursor:  capturedCursor,
	}
	seenDirs := map[string]string{} // dir ref -> display path ("/照片/")
	type dirTask struct {
		ref  string
		path string // display path with trailing slash, "/" for root
	}
	// Root rename refresh: on ID-based drives the ref survives
	// a rename but the stored display path does not, and the
	// overlap guard + source card would keep using the old
	// path forever (adding the renamed folder's child slipped
	// past the guard). Delta scans already rewrite the stored
	// path; a full scan asks Stat for the root's current
	// display path and writes it back in the same transaction
	// (res.NewSourcePath), rewriting child paths that still
	// carry the old prefix so item paths move with it.
	// Best-effort: a Stat failure or a path that does not look
	// like this folder's (last segment != its name) keeps the
	// stored path — the scan itself is unaffected. Path-based
	// refs (ref IS the path) skip this: a rename there is a
	// different ref, and the root listing fails honestly.
	oldRoot := galleryNormalizeSourcePath(src.Path)
	newRoot := ""
	if oldRoot != "/" && src.Ref != "" &&
		src.Ref != oldRoot && src.Ref != strings.Trim(oldRoot, "/") {
		if st, serr := h.Provider.Stat(ctx, src.Ref); serr == nil &&
			st.IsDir && st.Path != "" {
			fresh := galleryNormalizeSourcePath(galleryDisplayPath(st.Path))
			if fresh != "/" && fresh != oldRoot &&
				(st.Name == "" || path.Base(fresh) == st.Name) {
				newRoot = fresh
			}
		}
	}
	rewriteRoot := func(p string) string {
		if newRoot == "" {
			return p
		}
		dp := galleryDisplayPath(p)
		if dp == oldRoot {
			return newRoot
		}
		if strings.HasPrefix(dp, oldRoot+"/") {
			return newRoot + dp[len(oldRoot):]
		}
		return p
	}
	rootPath := oldRoot
	if newRoot != "" {
		rootPath = newRoot
		res.NewSourcePath = newRoot
		src.Path = newRoot
		label = a.gallerySourceLabel(src)
	}
	if !strings.HasSuffix(rootPath, "/") {
		rootPath += "/"
	}
	queue := []dirTask{{ref: src.Ref, path: rootPath}}
	visited := 0
	// Subfolders that could not be listed (no permission, a
	// transient provider error): skipped, counted, and named
	// in the done Toast. One unreadable folder must not fail
	// the whole source and freeze its index forever. Their
	// previously indexed items are kept (seenDirs entry +
	// old fingerprint carried over) so a permission hiccup
	// never prunes photos that still exist.
	failedDirs := 0
	firstFailedDir := ""
	// Level-parallel walk: one BFS level's List calls fan
	// out at the user's scan-parallel setting (Settings →
	// 同步默认 扫描并行， default 1 — the same 429 trade-off
	// the sync scan already exposes), then results apply in
	// queue order so fingerprints, changed-dir order and
	// failure naming stay deterministic.
	listConcurrency := 1
	if st, err := a.GetSettings(); err == nil && st.SyncScanConcurrency > 1 {
		listConcurrency = st.SyncScanConcurrency
	}
	for len(queue) > 0 {
		if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
			return // removed mid-scan: stop listing at once
		}
		level := queue
		queue = nil
		type listResult struct {
			nodes []domain.Node
			err   error
		}
		results := make([]listResult, len(level))
		listPanics := parallelDo(ctx, len(level), listConcurrency, func(i int) {
			results[i].nodes, results[i].err = h.Provider.List(ctx, level[i].ref)
		})
		for i, err := range listPanics {
			if err != nil && results[i].err == nil {
				results[i].err = err
			}
		}
		for i, dir := range level {
			nodes, err := results[i].nodes, results[i].err
			if err != nil {
				if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
					return
				}
				if dir.ref == src.Ref && visited == 0 {
					// The source root itself is unreadable:
					// that IS a scan failure.
					fail(err)
					return
				}
				failedDirs++
				if firstFailedDir == "" {
					firstFailedDir = strings.Trim(dir.path, "/")
				}
				log.Printf("gallery: scan %s skip dir %s: %v", src.ID, dir.path, err)
				seenDirs[dir.ref] = dir.path
				if old, ok := oldFP[dir.ref]; ok {
					res.Fingerprints[dir.ref] = old
					res.DirPaths[dir.ref] = dir.path
				}
				continue
			}
			visited++
			seenDirs[dir.ref] = dir.path
			if newRoot != "" {
				// Children may still carry the pre-rename prefix
				// (provider display-path cache): move them under
				// the new root before fingerprinting, so their
				// folders rewrite with fresh item paths instead
				// of keeping the old ones beside a renamed source.
				for j := range nodes {
					nodes[j].Path = rewriteRoot(nodes[j].Path)
				}
			}
			fp := galleryDirFingerprint(nodes)
			res.Fingerprints[dir.ref] = fp
			res.DirPaths[dir.ref] = dir.path
			changed := oldFP[dir.ref] != fp
			var items []cache.GalleryItem
			for _, n := range nodes {
				if n.IsDir {
					queue = append(queue, dirTask{
						ref:  n.Ref,
						path: strings.TrimSuffix(galleryDisplayPath(n.Path), "/") + "/",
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
					Path: galleryDisplayPath(n.Path), Name: n.Name,
					Kind: kind, Size: n.Size, StableID: n.StableID,
					ModTime: n.ModTime, ThumbURL: n.ThumbURL,
					Width: n.Width, Height: n.Height,
					DurationSec: n.DurationSec,
				})
			}
			if changed {
				res.ChangedDirs[dir.ref] = items
				res.ChangedDirPaths = append(res.ChangedDirPaths, dir.path)
			}
			if visited%50 == 0 && !quiet && a.galleryScanAlive(src) {
				a.Events().Publish(Event{
					Type: EventGalleryScanProgress, JobID: "gallery:" + src.ID,
					MountID: src.MountID,
					Message: fmt.Sprintf("正在全量扫描画廊来源「%s」，已看 %d 个文件夹…", label, visited),
				})
			}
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
	if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
		return
	}
	if err := a.DB.ApplyGalleryScan(src.ID, res); err != nil {
		fail(err)
		return
	}
	if !a.galleryScanAlive(src) {
		return // removed just after applying: its rows are gone
	}
	count, _ := a.DB.GalleryItemCount(src.ID)
	a.invalidateGalleryThumbs(src, oldItems)
	a.clearGalleryNegatives(src)
	changed := len(res.ChangedDirs) > 0 || len(res.RemovedDirPaths) > 0
	if quiet && !changed && failedDirs == 0 {
		return // freshness rescan, nothing new: no Toast
	}
	msg := fmt.Sprintf("画廊来源「%s」扫描完成，共 %d 张照片和视频。", label, count)
	if quiet {
		msg = fmt.Sprintf("画廊来源「%s」已自动更新，共 %d 张照片和视频。", label, count)
	}
	if failedDirs > 0 {
		msg = fmt.Sprintf("画廊来源「%s」扫描完成，共 %d 张照片和视频；有 %d 个文件夹没读到（比如「%s」，可能是没权限），已跳过，其余正常。",
			label, count, failedDirs, firstFailedDir)
	}
	if fallbackNote != "" && !quiet {
		msg += "（" + fallbackNote + "）"
	}
	if !a.galleryScanAlive(src) {
		return
	}
	a.Events().Publish(Event{
		Type: EventGalleryScanDone, JobID: "gallery:" + src.ID,
		MountID: src.MountID,
		Message: msg,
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
		// Parent of a legacy no-leading-slash root file
		// ("a.jpg") is the root "/", never "" — an empty
		// prefix once deleted the source's whole index.
		parent := "/"
		if i := strings.LastIndex(it.Path, "/"); i >= 0 {
			parent = galleryDisplayPath(it.Path[:i+1])
		}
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
// "OneDrive · 照片" / "OneDrive · 整个网盘" (no nested
// brackets inside the Toast's 「…」).
func (a *App) gallerySourceLabel(src cache.GallerySource) string {
	name := "网盘"
	if h, ok := a.Mount(src.MountID); ok && h.Mount != nil {
		name = mountDisplayName(h.Mount)
	}
	if src.Path == "/" || src.Path == "" {
		return name + " · 整个网盘"
	}
	return name + " · " + strings.Trim(src.Path, "/")
}

// invalidateGalleryThumbs deletes cached thumbnails (both
// width tiers + negative markers) for items that changed
// size/modTime or vanished in the scan that just applied.
// The new version re-generates under its new key on demand.
func (a *App) invalidateGalleryThumbs(src cache.GallerySource, oldItems []cache.GalleryItem) {
	if len(oldItems) == 0 {
		return
	}
	newItems, err := a.DB.ListGalleryItemsBySource(src.ID)
	if err != nil {
		return
	}
	now := map[string]cache.GalleryItem{}
	for _, it := range newItems {
		now[it.Ref] = it
	}
	svc, err := a.galleryThumbs()
	if err != nil {
		return
	}
	bucket := galleryThumbBucket(src.ID)
	for _, old := range oldItems {
		cur, ok := now[old.Ref]
		if ok && cur.Size == old.Size && cur.ModTime.Equal(old.ModTime) {
			continue
		}
		for _, w := range galleryThumbWidths {
			key := galleryThumbKey(old.MountID, old.Ref, old.Size,
				old.ModTime.UTC().Format(time.RFC3339), w)
			svc.deleteKey(bucket, key)
		}
	}
}
