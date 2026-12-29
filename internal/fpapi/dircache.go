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
// Invalidation is precise where possible: remote
// change-feed entries mark the touched parent folders
// stale; local FP operations (RecordLocal, origin "fp")
// do not — their item rows are already current and the
// result was handed back to Finder, so a parent re-List
// would be pure waste. The TTL is the backstop for
// anything the feed cannot name.

import (
	"context"
	"log"
	"sort"
	"sync/atomic"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

// DirCacheTTL bounds how long a cached listing is served
// without a background refresh. The change channel
// (longpoll / delta cursor) is the maintenance path and
// normally beats it by far; the TTL only covers changes
// the feed could not attribute to a folder, and drives
// the timed re-check rounds of scan-mode drives. One hour
// (2026-12-29): at 10 minutes a few-thousand-folder drive
// expired faster than refresh could run, so the queue
// never drained and progress never completed.
var DirCacheTTL = time.Hour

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

// --- change generations (audit item 5) ---

func (s *Server) bumpDirGen(domainID, parentID string) {
	s.genMu.Lock()
	if s.dirGen == nil {
		s.dirGen = map[string]uint64{}
	}
	s.dirGen[domainID+"\x00"+cache.NormalizeFPParentID(domainID, parentID)]++
	s.genMu.Unlock()
}

func (s *Server) bumpDomainGen(domainID string) {
	s.genMu.Lock()
	if s.domainGen == nil {
		s.domainGen = map[string]uint64{}
	}
	s.domainGen[domainID]++
	s.genMu.Unlock()
}

func (s *Server) changeGen(domainID, parentID string) (dir, domain uint64) {
	s.genMu.Lock()
	defer s.genMu.Unlock()
	return s.dirGen[domainID+"\x00"+cache.NormalizeFPParentID(domainID, parentID)],
		s.domainGen[domainID]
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
	// Capture the change generations BEFORE listing: any
	// stale mark landing during the List describes a change
	// this snapshot may not contain, so completing must not
	// clear it (audit item 5).
	dirGenAt, domainGenAt := s.changeGen(dom.DomainID, parentID)
	dbGenAt := int64(0)
	if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, parentID); row != nil {
		dbGenAt = row.StaleGen
	}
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
	staleKept, err := s.deps.DB.FPDirCachePutGen(&cache.FPDirCache{
		DomainID: dom.DomainID, ParentID: parentID,
		ParentRef: parentRef, ItemCount: len(items),
	}, dbGenAt)
	if err != nil {
		return nil, err
	}
	dirGenNow, domainGenNow := s.changeGen(dom.DomainID, parentID)
	if staleKept || dirGenNow != dirGenAt || domainGenNow != domainGenAt {
		// A change arrived while listing: this snapshot is
		// already behind. Keep the folder stale and queue
		// one more refresh round instead of declaring it
		// fresh (the queue entry InvalidateForChanges made
		// may already exist — enqueue dedups/upgrades).
		_ = s.deps.DB.FPDirCacheMarkStale(dom.DomainID, parentID)
		if s.prefetch != nil {
			s.prefetch.enqueueKind(dom, parentID, prioRefresh, -1, kindRefresh)
		}
		log.Printf("[fp-cache] refresh mount=%q parent=%q raced a change; kept stale and re-queued",
			dom.DisplayName, parentID)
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

// InvalidateForChanges maintains the directory cache from
// a change batch (wired to changefeed.Feed.OnEntries:
// remote longpoll/delta rounds and local FP operations
// alike) — this is the maintenance path for
// channel drives, not a timed scan: touched parents are
// marked stale and queued for refresh, new known folders
// enter the frontier, deletions tombstone and drop their
// listing, renames update the known row at once. The
// listing itself is kept — enumeration serves it
// stale-first.
func (s *Server) InvalidateForChanges(mountID string, entries []cache.ChangeEntry) {
	if len(entries) == 0 {
		return
	}
	dom, err := s.deps.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil {
		return
	}
	// Remote changes drop cached content copies at once:
	// the fingerprint check would catch it on next open,
	// but a copy known-stale should not sit in the cache
	// (or count against its limit) meanwhile.
	s.invalidateContentForChanges(dom, entries)
	parents := map[string]bool{}
	for _, e := range entries {
		// Local FP operations (our own save/mkdir/rename,
		// recorded via RecordLocal) already updated
		// the item rows the cached parent listing is served
		// from, and the result item was handed back to
		// Finder — marking the parent stale here only bought
		// a redundant provider List of that folder after
		// every save. Local entries maintain counts/refs in
		// place below and never queue a parent refresh.
		local := e.Origin == "fp"
		if !local && e.ParentRef != cache.ParentRefUnknown {
			_ = s.deps.DB.FPDirCacheMarkStaleByParentRef(dom.DomainID, e.ParentRef)
			if e.ParentRef == "" {
				parents[""] = true
			}
		}
		it, _ := s.deps.DB.FPItemByStableIDAny(dom.DomainID, e.StableID)
		if it == nil {
			it, _ = s.deps.DB.FPItemByRefAny(dom.DomainID, e.Ref)
		}
		if !local && (e.ParentRef == cache.ParentRefUnknown ||
			(it == nil && e.ParentRef != "")) {
			// The touched folder cannot be named: any
			// refresh in flight in this domain may be
			// listing it from a pre-change snapshot.
			s.bumpDomainGen(dom.DomainID)
		}
		if it == nil {
			// New item the cache has never seen: its parent
			// listing refresh (queued via the stale mark
			// above when the parent is named) discovers it,
			// and a new folder then enters the frontier
			// through enqueueChildren.
			continue
		}
		parentID := cache.NormalizeFPParentID(dom.DomainID, it.ParentID)
		if !local || e.Kind == "delete" {
			// Local delete is the exception: a trash restore
			// reappears at the same path and must resurrect
			// this surrogate ID, and the parent refresh is
			// the heal path when the feed missed the restore
			// (deletes are user-paced, unlike saves).
			parents[parentID] = true
		}
		switch e.Kind {
		case "delete":
			// Gone: tombstone the item and drop its cached
			// listing + queued fetch, so neither Finder nor
			// the round keeps chasing it.
			if !it.Deleted {
				it.Deleted = true
				_ = s.deps.DB.UpsertFPItem(it)
			}
			if it.IsDir {
				_ = s.deps.DB.FPDirCacheDelete(dom.DomainID, it.ItemID)
				_ = s.deps.DB.FPPrefetchJobDelete(dom.DomainID, it.ItemID)
				delete(parents, it.ItemID)
			}
		default:
			// Rename / move / content change: keep the known
			// row's name current immediately (the parent
			// refresh below reconciles the rest), and queue
			// a known-but-uncached folder into the frontier.
			if e.Name != "" && e.Name != it.Name && !it.Deleted {
				it.Name = e.Name
				_ = s.deps.DB.UpsertFPItem(it)
			}
			if it.IsDir && !it.Deleted {
				if local {
					// Children unchanged by a rename/move:
					// only the folder's own stored ref moves.
					_ = s.deps.DB.FPDirCacheUpdateParentRef(dom.DomainID, it.ItemID, it.Ref)
				} else {
					parents[it.ItemID] = true
				}
				if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, it.ItemID); row == nil && s.prefetch != nil {
					s.prefetch.enqueueKind(dom, it.ItemID, prioFrontier, s.depthOf(dom.DomainID, it.ItemID), kindFrontier)
				}
			}
		}
		if local {
			// The parent listing itself is already current
			// (served from item rows); only its stored item
			// count can lag a local create/delete/move.
			if kids, err := s.deps.DB.FPChildren(dom.DomainID, parentID); err == nil {
				_ = s.deps.DB.FPDirCacheSetItemCount(dom.DomainID, parentID, len(kids))
			}
		}
	}
	for pid := range parents {
		s.bumpDirGen(dom.DomainID, pid)
		_ = s.deps.DB.FPDirCacheMarkStale(dom.DomainID, pid)
		if s.prefetch != nil {
			s.prefetch.enqueueKind(dom, pid, prioRefresh, -1, kindRefresh)
		}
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
