// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// gallery_delta.go — true incremental gallery scans (user
// decision 2026-12-26): drives with a change feed (OneDrive
// delta, Google Drive changes, Dropbox list_folder cursor —
// the same DeltaSource the sync incremental replays) update
// the gallery index from the feed instead of re-listing every
// folder. Drives without a feed keep the fingerprint full
// scan in gallery.go.
//
// Cursor discipline mirrors syncdelta.go:
//   - The cursor is captured BEFORE a full scan and bound to
//     the index in the same transaction that writes the scan,
//     so changes landing mid-scan replay next time and diff
//     out against what the scan saw.
//   - A delta scan advances the cursor only inside the
//     transaction that applies its index diff; a failed apply
//     replays the same changes instead of consuming them.
//   - Anything the feed cannot prove — dead cursor, feed
//     error, a change whose location is unknown, an arrived
//     folder that will not list — declines to the fingerprint
//     full scan, which rebuilds index + cursor. Never silent
//     staleness. A weekly calibration full scan bounds drift
//     from a feed that drops an entry without saying so.
//
// The feed replays onto an in-memory model of the indexed
// items + folders (identity: StableID first, ref second,
// display path third — the applyDeltaChanges order), then
// the final-state diff is written back. Folder renames
// rewrite item/dir paths by prefix; a folder that arrived
// from outside the source is listed once (its contents are
// not itemised by every feed), bounded to that subtree.

// runGalleryDeltaScan attempts one change-feed scan. It
// returns false when the delta path declined and the caller
// must run the full scan instead (reason already logged);
// true when the scan finished here, successfully or with a
// failure event published.
func (a *App) runGalleryDeltaScan(ctx context.Context, src cache.GallerySource, quiet bool, h MountHandle, ds storage.DeltaSource) bool {
	label := a.gallerySourceLabel(src)
	if !quiet && a.galleryScanAlive(src) {
		a.Events().Publish(Event{
			Type: EventGalleryScanProgress, JobID: "gallery:" + src.ID,
			MountID: src.MountID,
			Message: fmt.Sprintf("正在增量更新画廊来源「%s」…", label),
		})
	}
	fail := func(err error) bool {
		if errors.Is(err, cache.ErrGallerySourceGone) || ctx.Err() != nil ||
			!a.galleryScanAlive(src) {
			return true // removed mid-scan: silent, no fallback
		}
		log.Printf("gallery: delta scan %s mount=%s: %v", src.ID, src.MountID, err)
		a.Events().Publish(Event{
			Type: EventGalleryScanFailed, JobID: "gallery:" + src.ID,
			MountID: src.MountID,
			Message: fmt.Sprintf("画廊来源「%s」%s",
				label, humanCloudError("扫描", providerKindOf(a, src.MountID), err)),
		})
		return true
	}
	changes, newCursor, err := ds.Delta(ctx, src.DeltaCursor)
	if err != nil {
		if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
			return true // removed mid-scan: no full-scan fallback
		}
		// Dead cursor, auth expiry, network, 429 — the full
		// scan is the arbiter: it rebuilds the cursor when
		// the drive answers, and fails with the real reason
		// (index untouched) when it does not.
		if isCursorInvalid(err) {
			log.Printf("gallery: delta scan %s: cursor invalid, falling back to full scan", src.ID)
		} else {
			log.Printf("gallery: delta scan %s: feed error %v, falling back to full scan", src.ID, err)
		}
		return false
	}
	if newCursor == "" {
		newCursor = src.DeltaCursor
	}
	oldItems, err := a.DB.ListGalleryItemsBySource(src.ID)
	if err != nil {
		return fail(err)
	}
	oldDirs, err := a.DB.GalleryDirs(src.ID)
	if err != nil {
		return fail(err)
	}
	kind := providerKindOf(a, src.MountID)
	caseInsensitive := kind == domain.ProviderDropbox || kind == domain.ProviderOneDrive || kind == domain.ProviderSharePoint
	model := newGalleryDeltaModel(src, oldItems, oldDirs, caseInsensitive)
	decline, err := model.apply(ctx, h.Provider, changes)
	if err != nil {
		if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
			return true
		}
		log.Printf("gallery: delta scan %s: %v, falling back to full scan", src.ID, err)
		return false
	}
	if decline != "" {
		log.Printf("gallery: delta scan %s: %s, falling back to full scan", src.ID, decline)
		return false
	}
	res := model.diff(newCursor)
	if ctx.Err() != nil || a.galleryScans().isCancelled(src.ID) {
		return true
	}
	if err := a.DB.ApplyGalleryDelta(src.ID, res); err != nil {
		return fail(err)
	}
	if !a.galleryScanAlive(src) {
		return true
	}
	count, _ := a.DB.GalleryItemCount(src.ID)
	a.invalidateGalleryThumbs(src, oldItems)
	a.clearGalleryNegatives(src)
	changed := len(res.UpsertItems) + len(res.DeleteRefs)
	if quiet && changed == 0 {
		return true // freshness delta, nothing new: no Toast
	}
	var msg string
	switch {
	case quiet:
		msg = fmt.Sprintf("画廊来源「%s」已自动更新，共 %d 张照片和视频。", label, count)
	case changed == 0:
		msg = fmt.Sprintf("画廊来源「%s」已是最新，共 %d 张照片和视频。", label, count)
	default:
		msg = fmt.Sprintf("画廊来源「%s」增量更新完成，共 %d 张照片和视频（更新 %d 项）。", label, count, changed)
	}
	if !a.galleryScanAlive(src) {
		return true
	}
	a.Events().Publish(Event{
		Type: EventGalleryScanDone, JobID: "gallery:" + src.ID,
		MountID: src.MountID,
		Message: msg,
	})
	return true
}

// galleryDeltaModel is the indexed state a change batch
// replays onto: media items and folders, keyed by ref.
type galleryDeltaModel struct {
	src             cache.GallerySource
	caseInsensitive bool
	rootPath        string // display path, "/" for whole drive
	items           map[string]cache.GalleryItem
	byStable        map[string]string // stable id -> item ref
	dirs            map[string]cache.GalleryDir
	oldItems        map[string]cache.GalleryItem
	oldDirs         map[string]cache.GalleryDir
	newSourcePath   string
	// touchedParents are folder display paths whose listing
	// a delta change altered; their stored fingerprints are
	// cleared so the next full scan rewrites them instead of
	// trusting a pre-delta fingerprint.
	touchedParents map[string]bool
	// freshDirs are folders listed by an arrived-subtree scan
	// in this batch; their fingerprints are current.
	freshDirs map[string]bool
}

func newGalleryDeltaModel(src cache.GallerySource, items []cache.GalleryItem, dirs map[string]cache.GalleryDir, caseInsensitive bool) *galleryDeltaModel {
	m := &galleryDeltaModel{
		src:             src,
		caseInsensitive: caseInsensitive,
		rootPath:        galleryDisplayPath(src.Path),
		items:           map[string]cache.GalleryItem{},
		byStable:        map[string]string{},
		dirs:            map[string]cache.GalleryDir{},
		oldItems:        map[string]cache.GalleryItem{},
		oldDirs:         map[string]cache.GalleryDir{},
		touchedParents:  map[string]bool{},
		freshDirs:       map[string]bool{},
	}
	for _, it := range items {
		m.items[it.Ref] = it
		m.oldItems[it.Ref] = it
		if it.StableID != "" {
			m.byStable[it.StableID] = it.Ref
		}
	}
	for ref, d := range dirs {
		m.dirs[ref] = d
		m.oldDirs[ref] = d
	}
	return m
}

func (m *galleryDeltaModel) equalPath(a, b string) bool {
	return equalPath(a, b, m.caseInsensitive)
}

// inside reports whether a display path is the source root
// or under it.
func (m *galleryDeltaModel) inside(display string) (isRoot, inside bool) {
	d := galleryDisplayPath(display)
	if m.rootPath == "/" {
		return d == "/", true
	}
	if m.equalPath(d, m.rootPath) {
		return true, true
	}
	return false, hasPathPrefix(d, m.rootPath+"/", m.caseInsensitive)
}

func (m *galleryDeltaModel) touchParent(display string) {
	d := galleryDisplayPath(display)
	parent := "/"
	if i := strings.LastIndex(d, "/"); i > 0 {
		parent = d[:i+1]
	}
	m.touchedParents[parent] = true
}

func (m *galleryDeltaModel) deleteItem(ref string) {
	it, ok := m.items[ref]
	if !ok {
		return
	}
	delete(m.items, ref)
	if it.StableID != "" && m.byStable[it.StableID] == ref {
		delete(m.byStable, it.StableID)
	}
	m.touchParent(it.Path)
}

// deleteSubtree drops every item and folder at or under a
// display path (folder deleted or moved out of the source).
func (m *galleryDeltaModel) deleteSubtree(display string) {
	d := galleryDisplayPath(display)
	prefix := strings.TrimSuffix(d, "/") + "/"
	for ref, it := range m.items {
		if m.equalPath(it.Path, d) || hasPathPrefix(it.Path, prefix, m.caseInsensitive) {
			m.deleteItem(ref)
		}
	}
	for ref, dir := range m.dirs {
		if m.equalPath(strings.TrimSuffix(dir.Path, "/"), d) ||
			hasPathPrefix(dir.Path, prefix, m.caseInsensitive) {
			delete(m.dirs, ref)
		}
	}
	m.touchParent(d)
}

// rewritePrefix moves every item/folder path under oldPrefix
// to newPrefix (folder or root rename).
func (m *galleryDeltaModel) rewritePrefix(oldPrefix, newPrefix string) {
	oldP := strings.TrimSuffix(oldPrefix, "/") + "/"
	newP := strings.TrimSuffix(newPrefix, "/") + "/"
	for ref, it := range m.items {
		if hasPathPrefix(it.Path, oldP, m.caseInsensitive) {
			it.Path = newP + it.Path[len(oldP):]
			m.items[ref] = it
		}
	}
	for ref, dir := range m.dirs {
		if hasPathPrefix(dir.Path, oldP, m.caseInsensitive) {
			dir.Path = newP + dir.Path[len(oldP):]
			m.dirs[ref] = dir
		}
	}
	m.touchParent(oldPrefix)
	m.touchParent(newPrefix)
}

// apply replays one change batch in feed order. decline != ""
// means a change could not be placed safely; err is an
// arrived-subtree listing failure. Both send the caller to
// the full scan.
func (m *galleryDeltaModel) apply(ctx context.Context, provider storage.Provider, changes []domain.Node) (string, error) {
	var arrived []domain.Node
	arrivedQueued := map[string]bool{}
	idless := 0
	for _, it := range m.oldItems {
		if it.StableID == "" {
			idless++
		}
	}
	for _, ch := range changes {
		removed := ch.Extra["removed"] == "true"
		pathUnknown := ch.Extra["pathUnknown"] == "true" || ch.Path == ""
		// The source root itself.
		if ch.Ref == m.src.Ref && m.src.Ref != "" {
			if removed {
				return "来源根目录已被删除", nil
			}
			if !pathUnknown && !m.equalPath(galleryDisplayPath(ch.Path), m.rootPath) {
				newRoot := galleryDisplayPath(ch.Path)
				m.rewritePrefix(m.rootPath, newRoot)
				if dir, ok := m.dirs[m.src.Ref]; ok {
					dir.Path = strings.TrimSuffix(newRoot, "/") + "/"
					m.dirs[m.src.Ref] = dir
				}
				m.rootPath = newRoot
				m.newSourcePath = newRoot
			}
			continue
		}
		// Known identity: item by stable id / ref, folder by ref.
		knownItemRef, knownItem := "", false
		if ch.StableID != "" {
			knownItemRef, knownItem = m.byStable[ch.StableID]
		}
		if !knownItem {
			if _, ok := m.items[ch.Ref]; ok {
				knownItemRef, knownItem = ch.Ref, true
			}
		}
		knownDir, isKnownDir := m.dirs[ch.Ref]

		if removed {
			switch {
			case knownItem:
				m.deleteItem(knownItemRef)
			case isKnownDir:
				m.deleteSubtree(knownDir.Path)
				delete(m.dirs, ch.Ref)
			case !pathUnknown:
				if isRoot, inside := m.inside(ch.Path); inside && !isRoot {
					m.deleteSubtree(ch.Path)
				}
				// Outside the source: never ours to delete.
			case idless > 0:
				return "有一项删除变更对不上索引", nil
			}
			// Unknown id + id-carrying index = outside the
			// source (or never media): ignore.
			continue
		}
		if pathUnknown {
			return fmt.Sprintf("变更 %q 的位置确定不了", ch.Name), nil
		}
		isRoot, inside := m.inside(ch.Path)
		if isRoot {
			continue
		}
		if !inside {
			// Moved out of the source.
			if knownItem {
				m.deleteItem(knownItemRef)
			}
			if isKnownDir {
				m.deleteSubtree(knownDir.Path)
				delete(m.dirs, ch.Ref)
			}
			continue
		}
		display := galleryDisplayPath(ch.Path)
		if ch.IsDir {
			dirPath := strings.TrimSuffix(display, "/") + "/"
			if isKnownDir {
				if !m.equalPath(strings.TrimSuffix(knownDir.Path, "/"), display) {
					// Folder renamed/moved inside the source:
					// subtree paths follow; contents are
					// unchanged unless the feed reports them.
					m.rewritePrefix(knownDir.Path, display)
					knownDir.Path = dirPath
					m.dirs[ch.Ref] = knownDir
				}
				continue
			}
			// Folder arrived (created or moved in): its
			// contents may not be itemised — list the
			// subtree once after the batch.
			m.dirs[ch.Ref] = cache.GalleryDir{Ref: ch.Ref, Path: dirPath}
			m.touchParent(display)
			if !arrivedQueued[ch.Ref] {
				arrivedQueued[ch.Ref] = true
				arrived = append(arrived, ch)
			}
			continue
		}
		kind := galleryMediaKind(ch.Name)
		if kind == "" {
			// Renamed out of media (a.jpg -> a.txt): leave
			// the index.
			if knownItem {
				m.deleteItem(knownItemRef)
			}
			continue
		}
		if knownItem && knownItemRef != ch.Ref {
			m.deleteItem(knownItemRef)
		}
		it := cache.GalleryItem{
			SourceID: m.src.ID, MountID: m.src.MountID, Ref: ch.Ref,
			Path: display, Name: ch.Name, Kind: kind, Size: ch.Size,
			ModTime: ch.ModTime, StableID: ch.StableID,
			Width: ch.Width, Height: ch.Height,
			DurationSec: ch.DurationSec, ThumbURL: ch.ThumbURL,
		}
		if old, ok := m.oldItems[ch.Ref]; ok {
			if it.Width == 0 {
				it.Width = old.Width
			}
			if it.Height == 0 {
				it.Height = old.Height
			}
			if it.DurationSec == 0 {
				it.DurationSec = old.DurationSec
			}
			if it.StableID == "" {
				it.StableID = old.StableID
			}
		}
		m.items[ch.Ref] = it
		if it.StableID != "" {
			m.byStable[it.StableID] = ch.Ref
		}
		m.touchParent(display)
	}
	// List arrived subtrees that are still present at batch
	// end, skipping any covered by an arrived ancestor.
	for _, folder := range arrived {
		dir, ok := m.dirs[folder.Ref]
		if !ok {
			continue
		}
		covered := false
		for _, other := range arrived {
			if other.Ref == folder.Ref {
				continue
			}
			if od, ok := m.dirs[other.Ref]; ok &&
				hasPathPrefix(dir.Path, od.Path, m.caseInsensitive) &&
				!m.equalPath(dir.Path, od.Path) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if err := m.scanSubtree(ctx, provider, folder.Ref, dir.Path); err != nil {
			return "", err
		}
	}
	return "", nil
}

// scanSubtree lists one arrived folder recursively into the
// model, with fresh fingerprints. Any listing failure
// declines the delta scan: the full scan's partial-success
// handling (skip unreadable subfolders, keep their old
// index) is the right arbiter there.
func (m *galleryDeltaModel) scanSubtree(ctx context.Context, provider storage.Provider, rootRef, rootPath string) error {
	type dirTask struct {
		ref  string
		path string
	}
	queue := []dirTask{{ref: rootRef, path: rootPath}}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		nodes, err := provider.List(ctx, dir.ref)
		if err != nil {
			return fmt.Errorf("新移入的文件夹 %s 列不出来: %w", dir.path, err)
		}
		m.dirs[dir.ref] = cache.GalleryDir{
			Ref: dir.ref, Path: dir.path,
			Fingerprint: galleryDirFingerprint(nodes),
		}
		m.freshDirs[dir.ref] = true
		for _, n := range nodes {
			if n.IsDir {
				queue = append(queue, dirTask{
					ref:  n.Ref,
					path: strings.TrimSuffix(galleryDisplayPath(n.Path), "/") + "/",
				})
				continue
			}
			kind := galleryMediaKind(n.Name)
			if kind == "" {
				continue
			}
			it := cache.GalleryItem{
				SourceID: m.src.ID, MountID: m.src.MountID, Ref: n.Ref,
				Path: galleryDisplayPath(n.Path), Name: n.Name,
				Kind: kind, Size: n.Size, ModTime: n.ModTime,
				StableID: n.StableID, Width: n.Width, Height: n.Height,
				DurationSec: n.DurationSec, ThumbURL: n.ThumbURL,
			}
			m.items[n.Ref] = it
			if it.StableID != "" {
				m.byStable[it.StableID] = n.Ref
			}
		}
	}
	return nil
}

// diff computes the final-state write-back against the
// indexed state the model started from.
func (m *galleryDeltaModel) diff(newCursor string) cache.GalleryDeltaResult {
	// Clear fingerprints of folders a delta change touched
	// (unless this batch re-listed them): their stored
	// fingerprint describes the pre-delta listing.
	for ref, dir := range m.dirs {
		if m.freshDirs[ref] || dir.Fingerprint == "" {
			continue
		}
		for parent := range m.touchedParents {
			if m.equalPath(dir.Path, parent) {
				dir.Fingerprint = ""
				m.dirs[ref] = dir
				break
			}
		}
	}
	res := cache.GalleryDeltaResult{
		NewCursor:     newCursor,
		NewSourcePath: m.newSourcePath,
	}
	for ref, it := range m.items {
		old, ok := m.oldItems[ref]
		if !ok || !galleryItemEqual(old, it) {
			res.UpsertItems = append(res.UpsertItems, it)
		}
	}
	for ref := range m.oldItems {
		if _, ok := m.items[ref]; !ok {
			res.DeleteRefs = append(res.DeleteRefs, ref)
		}
	}
	for ref, dir := range m.dirs {
		old, ok := m.oldDirs[ref]
		if !ok || old != dir {
			res.UpsertDirs = append(res.UpsertDirs, dir)
		}
	}
	for ref := range m.oldDirs {
		if _, ok := m.dirs[ref]; !ok {
			res.DeleteDirRefs = append(res.DeleteDirRefs, ref)
		}
	}
	return res
}

func galleryItemEqual(a, b cache.GalleryItem) bool {
	return a.SourceID == b.SourceID && a.MountID == b.MountID &&
		a.Ref == b.Ref && a.Path == b.Path && a.Name == b.Name &&
		a.Kind == b.Kind && a.Size == b.Size &&
		a.ModTime.Equal(b.ModTime) && a.Width == b.Width &&
		a.Height == b.Height && a.DurationSec == b.DurationSec &&
		a.ThumbURL == b.ThumbURL && a.StableID == b.StableID
}
