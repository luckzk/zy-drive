// SPDX-License-Identifier: MPL-2.0
package fpapi

// dircache.go — local directory-metadata cache for Finder
// mounts (2026-12-19, user report: first open of a
// second-level folder was not instant because nothing was
// stored locally). Every folder whose complete children
// listing has been fetched gets an fp_dir_cache row; the
// children themselves are fp_items rows. Enumeration
// serves the cached listing immediately
// (stale-while-revalidate): a stale or TTL-expired listing
// is returned as-is and refreshed in the background at top
// priority, then Finder is signalled. Only a folder with
// no cached listing waits for the provider API. File
// contents are never pre-downloaded — materialisation
// stays on demand / user-pinned.
//
// Invalidation is precise where possible: change-feed
// entries (remote delta rounds and local FP operations via
// RecordLocal) mark the touched parent folders stale. The
// TTL is the backstop for anything the feed cannot name.

import (
	"context"
	"log"
	"sort"
	"sync/atomic"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// DirCacheTTL bounds how long a cached listing is served
// without a background refresh. Change-feed invalidation
// normally beats it; the TTL only covers changes the feed
// could not attribute to a folder.
var DirCacheTTL = 10 * time.Minute

// cacheStats counts enumeration outcomes for the periodic
// [fp-cache] summary (hit rate is the number the user
// watches while testing many mounts).
type cacheStats struct {
	hits       atomic.Int64 // served from cache, fresh
	staleHits  atomic.Int64 // served from cache, refresh queued
	misses     atomic.Int64 // no cache, waited for API
	prefetched atomic.Int64 // background/priority refreshes done
	enumNanos  atomic.Int64
}

// refreshDir fetches one folder's complete listing from
// the provider, upserts every child (surrogate IDs stable),
// tombstones enumerated-only children that vanished, and
// records the listing in fp_dir_cache. Concurrent refreshes
// of the same folder coalesce: a second caller waits for
// the in-flight one and reads the result from the DB.
func (s *Server) refreshDir(ctx context.Context, dom *cache.FPDomain, parentID, parentRef string) ([]*cache.FPItem, error) {
	parentID = cache.NormalizeFPParentID(dom.DomainID, parentID)
	key := dom.DomainID + "\x00" + parentID
	s.refreshMu.Lock()
	if s.refreshing == nil {
		s.refreshing = map[string]chan struct{}{}
	}
	if done, ok := s.refreshing[key]; ok {
		s.refreshMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return s.deps.DB.FPChildren(dom.DomainID, parentID)
	}
	done := make(chan struct{})
	s.refreshing[key] = done
	s.refreshMu.Unlock()
	defer func() {
		s.refreshMu.Lock()
		delete(s.refreshing, key)
		s.refreshMu.Unlock()
		close(done)
	}()

	started := time.Now()
	nodes, err := s.ops.List(ctx, dom.MountID, parentRef)
	if err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].IsDir != nodes[j].IsDir {
			return nodes[i].IsDir
		}
		return nodes[i].Name < nodes[j].Name
	})
	prev, _ := s.deps.DB.FPChildren(dom.DomainID, parentID)
	items := make([]*cache.FPItem, 0, len(nodes))
	seen := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		it, err := s.ensureItem(dom, n, parentID, parentRef)
		if err != nil {
			return nil, err
		}
		seen[it.ItemID] = true
		items = append(items, it)
	}
	// Reconcile: enumerated-only children missing from the
	// authoritative listing are gone (deleted or moved
	// away). Materialized/pinned rows survive — they may be
	// a pending local upload the cloud listing cannot see
	// yet, and their surrogate IDs back downloaded copies.
	for _, old := range prev {
		if seen[old.ItemID] || old.KnownScope != "enumerated" {
			continue
		}
		if old.UpdatedAt.After(started) {
			continue // created locally while we listed
		}
		old.Deleted = true
		_ = s.deps.DB.UpsertFPItem(old)
	}
	if err := s.deps.DB.FPDirCachePut(&cache.FPDirCache{
		DomainID: dom.DomainID, ParentID: parentID,
		ParentRef: parentRef, ItemCount: len(items),
	}); err != nil {
		return nil, err
	}
	return items, nil
}

// childrenDTOs renders stored items in listing order with
// display-name rules applied.
func childrenDTOs(items []*cache.FPItem) []Item {
	sorted := append([]*cache.FPItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].IsDir != sorted[j].IsDir {
			return sorted[i].IsDir
		}
		return sorted[i].Name < sorted[j].Name
	})
	taken := map[string]int{}
	out := make([]Item, 0, len(sorted))
	for _, it := range sorted {
		out = append(out, itemDTO(it, displayNameFor(it, taken)))
	}
	return out
}

// InvalidateForChanges marks cached folders touched by a
// change batch stale (wired to changefeed.Feed.OnEntries:
// remote delta rounds and local FP operations alike) and
// queues their refresh at background priority so the cache
// stays warm even while Finder is closed. The listing
// itself is kept — enumeration serves it stale-first.
func (s *Server) InvalidateForChanges(mountID string, entries []cache.ChangeEntry) {
	if len(entries) == 0 {
		return
	}
	dom, err := s.deps.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil {
		return
	}
	parents := map[string]bool{}
	for _, e := range entries {
		// Parent named by ref/display path. The unknown
		// sentinel names no folder — the known item's parent
		// below is the precise invalidation.
		if e.ParentRef != cache.ParentRefUnknown {
			_ = s.deps.DB.FPDirCacheMarkStaleByParentRef(dom.DomainID, e.ParentRef)
			if e.ParentRef == "" {
				parents[""] = true
			}
		}
		// Parent of the known item row, when we have one.
		it, _ := s.deps.DB.FPItemByStableIDAny(dom.DomainID, e.StableID)
		if it == nil {
			it, _ = s.deps.DB.FPItemByRefAny(dom.DomainID, e.Ref)
		}
		if it != nil {
			parents[cache.NormalizeFPParentID(dom.DomainID, it.ParentID)] = true
			if it.IsDir {
				// The folder itself moved/renamed: its own
				// cached listing's parent_ref is stale too.
				parents[it.ItemID] = true
			}
		}
	}
	for pid := range parents {
		_ = s.deps.DB.FPDirCacheMarkStale(dom.DomainID, pid)
		s.enqueuePrefetch(dom, pid, prioBackground, -1)
	}
}

// logEnum records one enumeration outcome. Misses, stale
// hits and slow enumerations log individually; fresh hits
// only count toward the summary (Finder enumerates a lot).
func (s *Server) logEnum(dom *cache.FPDomain, parentID, outcome string, n int, dur time.Duration) {
	s.cacheStat.enumNanos.Add(int64(dur))
	switch outcome {
	case "hit":
		s.cacheStat.hits.Add(1)
	case "stale":
		s.cacheStat.staleHits.Add(1)
	case "miss":
		s.cacheStat.misses.Add(1)
	}
	if outcome != "hit" || dur > time.Second {
		log.Printf("[fp-cache] enum mount=%q parent=%q result=%s items=%d dur=%s",
			dom.DisplayName, parentID, outcome, n, dur.Round(time.Millisecond))
	}
}
