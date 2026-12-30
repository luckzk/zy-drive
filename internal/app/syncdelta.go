// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// Delta incremental (v0.72.73 三大盘免重扫增量): when the source
// is Google Drive / OneDrive / Dropbox and the completed-round
// baseline carries a change cursor, 增量同步 replays the change
// feed onto the baseline listing instead of rescanning the
// source tree. Everything reusable already existed — the
// DeltaSource drivers, the baseline machinery, the continuous
// watcher's cursor discipline — the missing piece was binding
// the cursor to the baseline and applying changes to it.
//
// Cursor discipline (the part that must never miss a change):
//   - The cursor is captured BEFORE the scan that builds a
//     baseline (PreviewJob / rescan incremental), carried on
//     the round's snapshot, and bound to the baseline only
//     when the round completes. Changes landing mid-scan or
//     mid-transfer are therefore replayed by the next
//     incremental; ones the scan already saw diff out as
//     unchanged against the baseline.
//   - The baseline cursor is the ONLY cursor: the continuous
//     watcher polls it to decide WHEN to run but never
//     advances it — only a completed round does, via the
//     snapshot it promotes. A change can thus never be
//     consumed by the watcher before a plan covered it, and
//     manual + continuous incremental share one stream.
//   - A dead cursor (expired token / reset) falls back to a
//     full round that rebuilds baseline + cursor; an
//     unplaceable change (path unknown) falls back to the
//     rescan incremental. Both log why. Network/429 errors
//     fail the round with the cursor untouched, so a retry
//     replays the same changes.

// deltaSourceOf reports the provider's change-feed interface,
// gated on the advertised capability so a driver that happens
// to grow a Delta method without claiming it is not trusted.
func deltaSourceOf(p storage.Provider) (storage.DeltaSource, bool) {
	ds, ok := p.(storage.DeltaSource)
	return ds, ok && p.Caps().SupportsDelta
}

// captureDeltaCursor mints a fresh "from now" change cursor
// for a Delta source, "" for anything else or on error
// (best-effort: no cursor only costs a rescan incremental
// later, which captures one then).
func captureDeltaCursor(ctx context.Context, p storage.Provider) string {
	ds, ok := deltaSourceOf(p)
	if !ok {
		return ""
	}
	_, cursor, err := ds.Delta(ctx, "")
	if err != nil {
		return ""
	}
	return cursor
}

// baselineDeltaCursor returns the change cursor bound to the
// job's baseline, usable only while the baseline still matches
// the job's current settings (the fingerprint covers source
// mount + root, so a cursor from another drive/root is never
// fed back). The continuous watcher polls this cursor; the
// incremental planner consumes it.
func (a *App) baselineDeltaCursor(job *domain.SyncJob) (string, bool) {
	if a.DB == nil || job == nil || job.ID == "" {
		return "", false
	}
	row, ok, err := a.DB.GetSyncBaseline(job.ID)
	if err != nil || !ok || row.DeltaCursor == "" {
		return "", false
	}
	if row.Fingerprint != a.jobFingerprint(job) {
		return "", false
	}
	return row.DeltaCursor, true
}

// deltaIncrementalPlan builds the incremental plan from the
// change feed. handled=false means "declined, rescan instead"
// (reason already logged); handled=true with an error is a
// real failure with the baseline cursor untouched.
func (a *App) deltaIncrementalPlan(ctx context.Context, job *domain.SyncJob, ds storage.DeltaSource, src, dst storage.Provider, base *cache.SyncBaselineRow, baseSrc, baseDst *sync.Snapshot, age time.Duration, progress PreviewProgress, logf func(string)) (*sync.Plan, bool, error) {
	gate := a.jobGate(job.ID)
	if gate != nil {
		// Gate in ctx too (incrementalPlan already put it
		// there; this keeps the folder scans below gated
		// even if a future caller forgets).
		ctx = sync.WithPauseGate(ctx, gate)
		if err := gate.Wait(ctx); err != nil {
			return nil, true, err
		}
	}
	rootNode, err := src.Stat(ctx, job.SrcRef)
	if err != nil {
		if ctx.Err() != nil {
			// Cancelled (possibly while paused at the gated
			// Stat): abort, never fall back to a rescan.
			return nil, true, ctx.Err()
		}
		if logf != nil {
			logf(fmt.Sprintf("增量同步：源根目录状态读不到（%v），回退重扫源端确认", err))
		}
		return nil, false, nil
	}
	changes, newCursor, err := ds.Delta(ctx, base.DeltaCursor)
	if err != nil {
		if isCursorInvalid(err) {
			// The cursor can no longer prove what changed.
			// Full round: both sides rescanned, baseline and
			// cursor rebuilt (PreviewJob captures a fresh
			// cursor before its scan) — same fallback the
			// continuous watcher takes, never silent staleness.
			if logf != nil {
				logf("增量同步：变更游标已失效，回退完整同步重建基线和游标")
			}
			plan, err := a.PreviewJobWithProgress(ctx, job, progress)
			if err == nil && plan != nil {
				plan.RescanNote = "变更游标已失效，已回退完整同步重建基线"
			}
			return plan, true, err
		}
		return nil, true, fmt.Errorf("app: incremental delta: %w", err)
	}
	if newCursor == "" {
		newCursor = base.DeltaCursor
	}
	kind := providerKindOf(a, job.SrcMount)
	caseInsensitive := kind == domain.ProviderDropbox || kind == domain.ProviderOneDrive || kind == domain.ProviderSharePoint
	// Baseline key style: scans key nodes relative to the root,
	// except an ID-rooted Drive job whose scan keys kept the
	// full display path (the scan strips the ref string, which
	// is an ID, not the display prefix). Match whichever style
	// the baseline actually uses so plan paths stay consistent
	// with the rescan flavour.
	fullStyle := rootNode.Path != "/" && rootNode.Path != "" &&
		!strings.EqualFold(strings.Trim(job.SrcRef, "/"), strings.Trim(rootNode.Path, "/")) &&
		baselineHasKeyPrefix(baseSrc, rootNode.Path+"/")
	srcSnap, folderScans, unknown := applyDeltaChanges(baseSrc, changes, rootNode, fullStyle, caseInsensitive)
	if unknown != "" {
		if logf != nil {
			logf(fmt.Sprintf("增量同步：%s，回退重扫源端确认（不会漏变更）", unknown))
		}
		return nil, false, nil
	}
	// A folder that moved/arrived into the root brings contents
	// the feed may not itemise (Drive reports the folder whose
	// parents changed, not every child). List just those
	// subtrees — bounded, never the whole source tree.
	for _, fs := range folderScans {
		if sync.Matches(fs.key, job.Exclude) {
			continue
		}
		sub, err := sync.Scan(ctx, src, fs.ref)
		if err != nil {
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			if logf != nil {
				logf(fmt.Sprintf("增量同步：新移入的文件夹 %s 列不出来（%v），回退重扫源端确认", fs.key, err))
			}
			return nil, false, nil
		}
		mergeFolderScan(srcSnap, fs, sub)
	}
	// Pause holds before comparing / plan generation.
	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return nil, true, err
		}
	}
	if progress != nil {
		progress("comparing", 0, 0, "")
	}
	if logf != nil {
		logf(fmt.Sprintf("增量同步（变更游标，免重扫）：源端自 %s 前完成那轮以来 %d 项变更，直接和基线比对，目标端不全扫、逐项核对",
			formatSnapshotAge(age), len(changes)))
	}
	plan, err := a.buildIncrementalPlan(ctx, job, srcSnap, baseSrc, baseDst, dst, age, logf,
		"增量同步（变更游标，免重扫）", newCursor)
	return plan, true, err
}

func baselineHasKeyPrefix(snap *sync.Snapshot, prefix string) bool {
	for k := range snap.Nodes {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// deltaFolderScan is a folder that arrived in the root during
// the change window and whose subtree must be listed once.
type deltaFolderScan struct {
	key     string // snapshot key of the folder
	display string // full display path of the folder
	ref     string // provider ref to list it by
}

// applyDeltaChanges replays one change batch onto a copy of
// the baseline source listing, producing source-now without a
// tree walk. Changes apply in feed order, so a file changed
// twice ends in its last reported state. Identity is the
// StableID first (rename/move/delete-without-path all resolve
// through it), display path second. unknown != "" means a
// change could not be placed safely and the caller must
// rescan rather than guess.
func applyDeltaChanges(baseSrc *sync.Snapshot, changes []domain.Node, rootNode domain.Node, fullStyle, caseInsensitive bool) (*sync.Snapshot, []deltaFolderScan, string) {
	snap := &sync.Snapshot{Nodes: make(map[string]domain.Node, len(baseSrc.Nodes))}
	byID := map[string]string{}
	idless := 0
	for k, n := range baseSrc.Nodes {
		snap.Nodes[k] = n
		if n.StableID != "" {
			byID[n.StableID] = k
		} else if !n.IsDir {
			idless++
		}
	}
	rootDisplay := "/" + strings.Trim(rootNode.Path, "/")
	keyForRel := func(rel string) string {
		if fullStyle {
			return rootDisplay + rel
		}
		return rel
	}
	// relOf maps a full display path to its snapshot-relative
	// key; inside=false for paths outside the root, isRoot for
	// the root itself.
	relOf := func(display string) (rel string, inside, isRoot bool) {
		d := "/" + strings.Trim(display, "/")
		if rootDisplay == "/" {
			if d == "/" {
				return "", true, true
			}
			return d, true, false
		}
		if equalPath(d, rootDisplay, caseInsensitive) {
			return "", true, true
		}
		prefix := rootDisplay + "/"
		if hasPathPrefix(d, prefix, caseInsensitive) {
			return "/" + d[len(prefix):], true, false
		}
		return "", false, false
	}
	removeSubtree := func(key string) {
		for k, n := range snap.Nodes {
			if k == key || strings.HasPrefix(k, key+"/") {
				delete(snap.Nodes, k)
				if n.StableID != "" && byID[n.StableID] == k {
					delete(byID, n.StableID)
				}
			}
		}
	}
	rekeySubtree := func(oldKey, newKey string) {
		var keys []string
		for k := range snap.Nodes {
			if k == oldKey || strings.HasPrefix(k, oldKey+"/") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			n := snap.Nodes[k]
			delete(snap.Nodes, k)
			nk := newKey + strings.TrimPrefix(k, oldKey)
			n.Path = nk
			snap.Nodes[nk] = n
			if n.StableID != "" {
				byID[n.StableID] = nk
			}
		}
	}

	var folderScans []deltaFolderScan
	scanQueued := map[string]bool{}
	for _, ch := range changes {
		removed := ch.Extra["removed"] == "true"
		// Single-file root: only the root file itself matters.
		if !rootNode.IsDir {
			if ch.StableID == "" || ch.StableID != rootNode.StableID {
				continue
			}
			key := "/" + rootNode.Name
			if removed {
				delete(snap.Nodes, key)
				continue
			}
			n := ch
			n.Path = key
			snap.Nodes[key] = n
			continue
		}
		// The root folder itself renamed/moved: relative keys
		// are unaffected, only the display prefix changes for
		// the rest of the batch. A deleted root cannot be
		// planned from the feed — rescan decides (and errors
		// the same way a full sync would).
		if ch.StableID != "" && ch.StableID == rootNode.StableID {
			if removed {
				return nil, nil, "源根目录已被删除"
			}
			if ch.Path != "" && ch.Extra["pathUnknown"] != "true" {
				rootDisplay = "/" + strings.Trim(ch.Path, "/")
			}
			continue
		}
		oldKey, known := "", false
		if ch.StableID != "" {
			oldKey, known = byID[ch.StableID]
		}
		if removed {
			switch {
			case known:
				removeSubtree(oldKey)
			case ch.Path != "" && ch.Extra["pathUnknown"] != "true":
				if rel, inside, isRoot := relOf(ch.Path); inside && !isRoot {
					removeSubtree(keyForRel(rel))
				}
				// Outside the root: never was ours to delete.
			case idless > 0:
				// A delete we cannot match, against a baseline
				// whose files carry no IDs to match by: it might
				// be one of ours. Rescan rather than keep a
				// file the source deleted.
				return nil, nil, "有一项删除变更对不上基线"
			}
			// Unknown ID + ID-carrying baseline = outside the
			// root (or excluded since forever): ignore.
			continue
		}
		if ch.Extra["pathUnknown"] == "true" || ch.Path == "" {
			return nil, nil, fmt.Sprintf("变更 %q 的位置确定不了", ch.Name)
		}
		rel, inside, isRoot := relOf(ch.Path)
		if isRoot {
			continue
		}
		if !inside {
			// Moved out of the root: a delete candidate, via
			// the same recheck + gate as any source deletion.
			if known {
				removeSubtree(oldKey)
			}
			continue
		}
		key := keyForRel(rel)
		if known && oldKey != key {
			if ch.IsDir {
				// Folder renamed/moved inside the root: the
				// subtree keys follow; contents are unchanged
				// unless the feed also reports them.
				rekeySubtree(oldKey, key)
			} else {
				delete(snap.Nodes, oldKey)
			}
		}
		n := ch
		n.Path = key
		if n.Extra != nil {
			extra := make(map[string]string, len(n.Extra))
			for k, v := range n.Extra {
				extra[k] = v
			}
			delete(extra, "removed")
			delete(extra, "pathUnknown")
			n.Extra = extra
		}
		snap.Nodes[key] = n
		if ch.StableID != "" {
			byID[ch.StableID] = key
		}
		if ch.IsDir && !known && !scanQueued[key] {
			scanQueued[key] = true
			folderScans = append(folderScans, deltaFolderScan{
				key: key, display: ch.Path, ref: ch.Ref,
			})
		}
	}
	// Only scan folders still present at batch end, and skip a
	// folder whose ancestor is already being scanned (its scan
	// covers the subtree).
	var scans []deltaFolderScan
	for _, fs := range folderScans {
		if n, ok := snap.Nodes[fs.key]; !ok || !n.IsDir {
			continue
		}
		covered := false
		for _, other := range folderScans {
			if other.key != fs.key && strings.HasPrefix(fs.key, other.key+"/") {
				if _, ok := snap.Nodes[other.key]; ok {
					covered = true
					break
				}
			}
		}
		if !covered {
			scans = append(scans, fs)
		}
	}
	return snap, scans, ""
}

// mergeFolderScan folds one arrived folder's subtree listing
// into the source snapshot under the folder's key. Scan keys
// are relative to the folder, except an ID-rooted Drive scan
// whose keys keep the full display path — normalise both.
func mergeFolderScan(snap *sync.Snapshot, fs deltaFolderScan, sub *sync.Snapshot) {
	for k, n := range sub.Nodes {
		rel := k
		if fs.display != "" && strings.HasPrefix(k, fs.display+"/") {
			rel = k[len(fs.display):]
		} else if k == fs.display {
			continue
		}
		key := fs.key + rel
		nn := n
		nn.Path = key
		snap.Nodes[key] = nn
	}
}

func equalPath(a, b string, caseInsensitive bool) bool {
	if caseInsensitive {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func hasPathPrefix(s, prefix string, caseInsensitive bool) bool {
	if len(s) < len(prefix) {
		return false
	}
	return equalPath(s[:len(prefix)], prefix, caseInsensitive)
}
