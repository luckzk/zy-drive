// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	shttp "github.com/luckzk/zy-drive/internal/storage/http"
)

// search.go — cross-mount search (roadmap §21, v0.21.0).
//
// Architecture (unchanged, per the 2026-11-27 decision): the local
// filename index (the `nodes` cache table, queried by
// cache.DB.SearchLocal) merged with each provider's live
// server-side search. SearchAll fans out over every mount; each
// mount reports its own source ("live" or "local") so the UI can
// mark results that may be incomplete, and a live failure never
// fails the whole search — that mount falls back to its local
// index with a human reason.
//
// Live search is offered only where it is real server-side search:
// Drive, Dropbox, OneDrive, Drime, Box, pCloud. S3 and local
// folders have no Search method at all; MEGA has one, but it is a
// client-side full-tree walk (mega.go: "the library exposes no
// server-side search") — slow on a big account and not a live
// search — so MEGA is treated as local-only, exactly like S3 and
// local. The single-mount App.Search is untouched: it still uses
// MEGA's tree walk when asked for one mount.
//
// Frequency limits (§21): at most 1 live query in flight per
// mount (same query joins the running one, a different query waits
// its turn), at most 3 live queries across all mounts, and a 429
// disables that mount's live search for the rest of the session —
// never retried in a loop (Drime 429s have meant a ~15-hour
// penalty ban). There is no per-mount *request* limiter to reuse:
// the existing transfer limiter is a bytes-per-second cap for file
// transfers, not for search API calls, so the in-flight caps above
// are the search rate limit.
//
// The local index is the existing `nodes` table — no new table,
// no new migration. It is populated by browsing (Browse's
// UpsertNodes, as before) and, since v0.21.0, by sync scans: the
// desktop wraps each scan side in indexingProvider, which files
// every List result (and, since v0.72.63, every ListRecursive
// subtree, grouped per directory) into the same table (alist
// §8.3: "同步扫描时顺手更新搜索索引，零额外遍历"). The wrapper
// is desktop-only:
// SetSearchIndexEnabled is set by cmd/desktop; the Agent runs the
// same PreviewJob code but must not build a search index on the
// server. Index writes are best-effort — a cache failure never
// fails a sync preview.
//
// Freshness: a group whose Source is "live" searched the server
// just now; "local" searched the filename index, which only holds
// directories the user has browsed or sync-scanned, so it may be
// incomplete — the UI says so from Source, it is not hidden. The
// index also stamps every row with its write time (nodes.
// indexed_at, S8): the group carries the newest stamp as
// IndexUpdatedAt, so the UI can say when the index was last
// refreshed, and deletes / renames / moves clear the old row at
// once (cache.DeleteIndexedNode) instead of waiting for the old
// parent to be re-browsed.
//
// This file intentionally holds no encryption-index code: the
// client-encryption local index (P3, docs/client-encryption.md
// §8) is not implemented yet. When it lands, the search index and
// the decryption index are meant to be one table; until then the
// search index stores plaintext file names only, and nothing here
// assumes an encrypted layout — SearchLocal and UpsertNodes are
// the single seam to reuse.

// searchPerMountLimit caps the nodes returned for one mount: the
// same 50 as the existing single-mount SearchLocal default, so a
// cross-mount search never returns more than 50 per mount.
const searchPerMountLimit = 50

// searchMaxLiveConcurrency caps live searches across all mounts
// (§21 "多盘错峰", 2–3 concurrent).
const searchMaxLiveConcurrency = 3

// searchAllTimeout bounds one cross-mount search end to end (#15):
// a queued query behind a 429-retrying mount, or a hung provider,
// must not outlive the user's patience — and the frontend's abort
// (which cancels this context) is the normal way out, this is the
// backstop for a caller that never cancels.
const searchAllTimeout = 120 * time.Second

// searchLiveConfigKey is the per-mount live-search switch in the
// mount's config map ("1"/"0", missing = on), stored like
// mount_enabled — no new mounts-table column, no migration.
const searchLiveConfigKey = "search_live"

// searchCall is one in-flight live query for a mount. Followers
// wait on done, then read the outcome under searchMu.
type searchCall struct {
	query       string
	done        chan struct{}
	nodes       []domain.Node
	rateLimited bool
	err         error
}

// SearchAll searches every mount for query and groups the results
// per mount. It never fails the whole search for one mount's sake:
// a mount that cannot be searched live falls back to its local
// index, and a mount that cannot be searched at all still appears
// with an empty group and a human reason. An empty or blank query
// returns the groups with no nodes and calls no provider.
func (a *App) SearchAll(ctx context.Context, query string) (*SearchAllResult, error) {
	// #15: bound the whole search — a caller that never cancels
	// still gets an answer instead of a hung palette.
	ctx, cancel := context.WithTimeout(ctx, searchAllTimeout)
	defer cancel()
	mounts := a.ListMounts()
	master := a.searchLiveMasterEnabled()
	switches := a.mountSearchLiveMap()
	groups := make([]SearchGroup, 0, len(mounts))
	if strings.TrimSpace(query) == "" {
		// Empty query: the groups still carry each mount's
		// live state (so the Settings checklist can render
		// from one call), but no provider is touched.
		for _, m := range mounts {
			groups = append(groups, a.searchGroupFor(m, master, switches[m.ID], "local", a.searchMountRateLimited(m, master, switches[m.ID]), nil))
		}
		return &SearchAllResult{Groups: groups, MasterLiveEnabled: master}, nil
	}
	// Fan out per mount; the order of the result follows the
	// sidebar order, not completion order. Results travel back
	// on a buffered channel (never a shared slice) so a
	// caller that gives up mid-search cannot race the
	// goroutines still finishing.
	type indexedGroup struct {
		i int
		g SearchGroup
	}
	ch := make(chan indexedGroup, len(mounts))
	for i, m := range mounts {
		go func(i int, m *domain.Mount) {
			ch <- indexedGroup{i, a.searchOneMount(ctx, m, query, master, switches[m.ID])}
		}(i, m)
	}
	results := make([]SearchGroup, len(mounts))
	filled := make([]bool, len(mounts))
	for received := 0; received < len(mounts); received++ {
		select {
		case ig := <-ch:
			results[ig.i] = ig.g
			filled[ig.i] = true
		case <-ctx.Done():
			// The caller gave up: return what is ready so
			// far rather than hanging on a slow cloud.
			// Goroutines still running send into the
			// buffered channel and exit on their own.
			goto drained
		}
	}
drained:
	for i, m := range mounts {
		if !filled[i] {
			// A mount whose live search already hit a 429
			// before the caller gave up must still show its
			// limit mark: searchMountRateLimited reads the
			// session 429 flag, which is only ever set by a
			// real 429 (markSearchRateLimited in
			// searchOneMount) and is the same predicate the
			// empty-query and fallback paths already use.
			// A 429 marked after this read cannot be known
			// without waiting, which would defeat the cancel.
			results[i] = a.searchGroupFor(m, master, switches[m.ID], "local", a.searchMountRateLimited(m, master, switches[m.ID]), nil)
		}
		groups = append(groups, results[i])
	}
	return &SearchAllResult{Groups: groups, MasterLiveEnabled: master}, nil
}

// searchOneMount searches one mount: live when the master switch,
// the per-mount switch, the provider and the session 429 state all
// allow it; local index otherwise. A live failure (other than
// 429) falls back to the local index with a human reason.
func (a *App) searchOneMount(ctx context.Context, m *domain.Mount, query string, master, perMountOn bool) SearchGroup {
	liveSupported, provider, loadErr := a.searchLiveProvider(m)
	liveEnabled := master && perMountOn && liveSupported && !a.searchRateLimitedNow(m.ID)
	if !liveEnabled {
		nodes := a.searchLocalNodes(m.ID, query)
		return a.searchGroupFor(m, master, perMountOn, "local", a.searchMountRateLimited(m, master, perMountOn), nodes, loadErrForGroup(loadErr, liveSupported))
	}
	nodes, rateLimited, err := a.searchLiveDedup(ctx, m.ID, provider, query)
	if rateLimited {
		a.markSearchRateLimited(m.ID)
		nodes = a.searchLocalNodes(m.ID, query)
		return a.searchGroupFor(m, master, perMountOn, "local", a.searchMountRateLimited(m, master, perMountOn), nodes)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The caller went away: local results with no
			// failure to report — the search was abandoned,
			// not refused. The rate-limit flag is re-read
			// (S6), not hardcoded false: a 429 on a sibling
			// query may have throttled this mount while this
			// query was being cancelled.
			return a.searchGroupFor(m, master, perMountOn, "local", a.searchMountRateLimited(m, master, perMountOn), a.searchLocalNodes(m.ID, query))
		}
		// #12: the UI gets the human sentence; the raw error
		// goes to the backend log, or the failure is
		// undiagnosable.
		log.Printf("search: mount=%s provider=%s live search failed, falling back to local index: %v", m.ID, m.Provider, err)
		nodes = a.searchLocalNodes(m.ID, query)
		return a.searchGroupFor(m, master, perMountOn, "local", a.searchMountRateLimited(m, master, perMountOn), nodes, humanSearchError(m.Provider, err))
	}
	if len(nodes) == 0 {
		// S7: live came back empty — the local index may still
		// know the file (a deep directory, or a name the server
		// search missed). Merge it in instead of returning an
		// empty live group; the group then honestly reports
		// source "local", and the empty state ("在 N 个网盘里
		// 都没有找到") is only shown after the local index was
		// asked too. When both are empty the group stays
		// "live": the server really said nothing.
		local := a.searchLocalNodes(m.ID, query)
		if len(local) > 0 {
			return a.searchGroupFor(m, master, perMountOn, "local", a.searchMountRateLimited(m, master, perMountOn), local)
		}
		return a.searchGroupFor(m, master, perMountOn, "live", false, []domain.Node{})
	}
	// S9: one ordering for every source — relevance first, then
	// truncate, never truncate-then-sort.
	cache.SortSearchNodes(nodes, query)
	return a.searchGroupFor(m, master, perMountOn, "live", false, truncateNodes(nodes, searchPerMountLimit))
}

// loadErrForGroup turns a provider-load failure into the group's
// human reason. A mount whose provider never loaded has no live
// search to offer, so the load failure is the reason its results
// are local-only — the already-human ProviderFor message is used
// verbatim (it carries no status code).
func loadErrForGroup(loadErr error, liveSupported bool) string {
	if loadErr == nil || liveSupported {
		return ""
	}
	return loadErr.Error()
}

// searchLiveProvider reports whether a mount can be searched live
// and hands back the searcher to query. A mount whose provider
// failed to load cannot be searched live no matter what its stored
// Caps claim — it reports unsupported plus the human load error,
// so the group can say why its results are local.
func (a *App) searchLiveProvider(m *domain.Mount) (supported bool, searcher storage.Searcher, loadErr error) {
	h, ok := a.Mount(m.ID)
	if !ok || h.Provider == nil {
		_, err := a.ProviderFor(m.ID)
		return false, nil, err
	}
	s, isSearcher := h.Provider.(storage.Searcher)
	// MEGA's Search is a client-side full-tree walk, not
	// server-side search (see the file header) — local-only.
	if !isSearcher || m.Provider == domain.ProviderMega {
		return false, nil, nil
	}
	return true, s, nil
}

// searchGroupFor builds one result group. nodes is nil-safe: an
// empty group serialises as [] rather than null.
func (a *App) searchGroupFor(m *domain.Mount, master, perMountOn bool, source string, rateLimited bool, nodes []domain.Node, errText ...string) SearchGroup {
	if nodes == nil {
		nodes = []domain.Node{}
	}
	// LiveSupported is recomputed here (cheap, no I/O) so the
	// empty-query path and the fallback paths agree.
	liveSupported, _, _ := a.searchLiveProvider(m)
	errStr := ""
	if len(errText) > 0 {
		errStr = errText[0]
	}
	return SearchGroup{
		MountID:        m.ID,
		DisplayName:    m.DisplayName,
		Provider:       string(m.Provider),
		LiveSupported:  liveSupported,
		LiveEnabled:    master && perMountOn && liveSupported && !rateLimited,
		Source:         source,
		RateLimited:    rateLimited,
		Nodes:          nodes,
		Error:          errStr,
		IndexUpdatedAt: a.searchIndexUpdatedAt(m.ID),
	}
}

// searchIndexUpdatedAt reads the local index's last write for one
// mount (RFC 3339, "" when never indexed or unreadable — freshness
// is advisory, never a search failure).
func (a *App) searchIndexUpdatedAt(mountID string) string {
	if a.DB == nil {
		return ""
	}
	t, err := a.DB.IndexUpdatedAt(mountID)
	if err != nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// searchLocalNodes reads the local filename index for one mount.
// A missing DB or a cache error yields no nodes, never an error —
// the local index is best-effort by design.
func (a *App) searchLocalNodes(mountID, query string) []domain.Node {
	if a.DB == nil {
		return []domain.Node{}
	}
	nodes, err := a.DB.SearchLocal(mountID, query, searchPerMountLimit)
	if err != nil {
		return []domain.Node{}
	}
	if nodes == nil {
		return []domain.Node{}
	}
	return nodes
}

func truncateNodes(nodes []domain.Node, limit int) []domain.Node {
	if len(nodes) > limit {
		return nodes[:limit]
	}
	if nodes == nil {
		return []domain.Node{}
	}
	return nodes
}

// searchLiveDedup runs one mount's live query under the per-mount
// singleflight: a concurrent SearchAll for the same mount and
// query joins the running query instead of issuing a duplicate;
// a different query waits for the running one to finish, then runs
// its own — at most 1 live query per mount at any time. The
// global semaphore (max 3 across mounts) is taken inside the
// leader's run.
func (a *App) searchLiveDedup(ctx context.Context, mountID string, p storage.Searcher, query string) ([]domain.Node, bool, error) {
	for {
		a.searchMu.Lock()
		if a.searchInflight == nil {
			a.searchInflight = map[string]*searchCall{}
		}
		if call, ok := a.searchInflight[mountID]; ok {
			done := call.done
			sameQuery := call.query == query
			a.searchMu.Unlock()
			select {
			case <-done:
				if sameQuery {
					a.searchMu.Lock()
					nodes, rateLimited, err := call.nodes, call.rateLimited, call.err
					a.searchMu.Unlock()
					return nodes, rateLimited, err
				}
				// A different query was waiting behind this
				// one: loop and become the next leader.
				continue
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		call := &searchCall{query: query, done: make(chan struct{})}
		a.searchInflight[mountID] = call
		a.searchMu.Unlock()

		// #5: a waiter that just became leader must re-check the
		// session 429 flag before issuing its own query — the
		// mount may have been throttled while it waited (the
		// previous leader's 429), and a throttled mount is never
		// queried again this session, even for a different query.
		// Followers of THIS call read the outcome below, so they
		// get the same answer without a call of their own.
		if a.searchRateLimitedNow(mountID) {
			a.searchMu.Lock()
			call.nodes, call.rateLimited, call.err = nil, true, nil
			delete(a.searchInflight, mountID)
			close(call.done)
			a.searchMu.Unlock()
			return nil, true, nil
		}

		nodes, rateLimited, err := a.runLiveSearch(ctx, p, query)

		a.searchMu.Lock()
		call.nodes, call.rateLimited, call.err = nodes, rateLimited, err
		delete(a.searchInflight, mountID)
		close(call.done)
		a.searchMu.Unlock()
		return nodes, rateLimited, err
	}
}

// runLiveSearch issues one live query, holding one slot of the
// global cross-mount semaphore. A 429 give-up is reported as
// rateLimited (never retried here — the drivers already retried
// once or twice internally before giving up).
func (a *App) runLiveSearch(ctx context.Context, p storage.Searcher, query string) ([]domain.Node, bool, error) {
	sem := a.searchSemaphore()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	nodes, err := p.Search(ctx, query)
	if err != nil {
		// S10: the one rate-limit predicate (shttp.IsRateLimited
		// covers 429 and 503-with-Retry-After) — no second
		// substring check here.
		if shttp.IsRateLimited(err) {
			return nil, true, err
		}
		return nil, false, err
	}
	return nodes, false, nil
}

// searchSemaphore returns the global live-search semaphore,
// creating it on first use.
func (a *App) searchSemaphore() chan struct{} {
	a.searchMu.Lock()
	defer a.searchMu.Unlock()
	if a.searchSem == nil {
		a.searchSem = make(chan struct{}, searchMaxLiveConcurrency)
	}
	return a.searchSem
}

// searchRateLimitedNow reports whether a mount's live search is
// disabled for this session after a 429.
func (a *App) searchRateLimitedNow(mountID string) bool {
	a.searchMu.Lock()
	defer a.searchMu.Unlock()
	return a.searchRateLimited[mountID]
}

// markSearchRateLimited disables a mount's live search for the
// rest of the session after a 429.
func (a *App) markSearchRateLimited(mountID string) {
	a.searchMu.Lock()
	defer a.searchMu.Unlock()
	if a.searchRateLimited == nil {
		a.searchRateLimited = map[string]bool{}
	}
	a.searchRateLimited[mountID] = true
}

// searchLiveMasterEnabled reads the master switch
// (search.cross_mount_live, default on). A missing DB or a read
// error means on — a fresh install searches live.
func (a *App) searchLiveMasterEnabled() bool {
	if a.DB == nil {
		return true
	}
	s, err := a.GetSettings()
	if err != nil {
		return true
	}
	return s.SearchCrossMountLive
}

// searchMountRateLimited reports whether a mount's RateLimited
// flag should show: it hit a 429 this session AND live search
// would otherwise be on for it (master + per-mount switch +
// live support). A mount whose live search is off by switch does
// not report itself as throttled.
func (a *App) searchMountRateLimited(m *domain.Mount, master, perMountOn bool) bool {
	liveSupported, _, _ := a.searchLiveProvider(m)
	return a.searchRateLimitedNow(m.ID) && master && perMountOn && liveSupported
}

// mountSearchLiveMap reads every mount's per-mount live switch
// from the stored config maps in one DB read. A missing key means
// on; only an explicit "0" turns a mount's live search off. The
// map is fail-CLOSED (S11): when the DB cannot be read (nil DB,
// ListMounts error) it comes back empty, so every mount's lookup
// misses and live search stays off — a DB wobble must never flip
// a switched-off mount back to live search. A mount missing from
// the DB entirely likewise has no entry (off), never a default-on.
func (a *App) mountSearchLiveMap() map[string]bool {
	out := map[string]bool{}
	if a.DB == nil {
		return out
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		return out
	}
	for _, pm := range persisted {
		out[pm.Mount.ID] = pm.Config[searchLiveConfigKey] != "0"
	}
	return out
}

// mountSearchLive reads one mount's per-mount live switch
// (missing key = on).
func (a *App) mountSearchLive(mountID string) (bool, error) {
	cfgMap, err := a.persistedConfig(mountID)
	if err != nil {
		return false, err
	}
	return cfgMap[searchLiveConfigKey] != "0", nil
}

// SetMountSearchLive flips one mount's live-search switch and
// persists it in the mount's config map (key "search_live",
// "1"/"0" — the mount_enabled precedent, no new column). A
// mount that was rate-limited this session stays rate-limited
// until restart: flipping the switch back on must not resume
// hammering a server that just throttled us.
func (a *App) SetMountSearchLive(mountID string, enabled bool) error {
	h, ok := a.Mount(mountID)
	if !ok {
		return fmt.Errorf("app: unknown mount %q", mountID)
	}
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库还没初始化，开关保存不了")
	}
	cfgMap, err := a.persistedConfig(mountID)
	if err != nil {
		return err
	}
	newCfg := map[string]string{}
	for k, v := range cfgMap {
		newCfg[k] = v
	}
	if enabled {
		newCfg[searchLiveConfigKey] = "1"
	} else {
		newCfg[searchLiveConfigKey] = "0"
	}
	m := *h.Mount
	m.SearchLive = enabled
	m.UpdatedAt = time.Now().UTC()
	a.setHandle(mountID, MountHandle{Mount: &m, Provider: h.Provider})
	return a.DB.SaveMount(&m, newCfg)
}

// SetSearchIndexEnabled gates index population from sync scans
// (desktop only — see the file header). Called once at startup by
// cmd/desktop; the Agent and CLI never call it, so their
// PreviewJob runs leave the search index alone.
func (a *App) SetSearchIndexEnabled(enabled bool) {
	a.searchIndexEnabled = enabled
}

// indexingProvider wraps a provider so a sync scan files every
// List result into the local search index (the same UpsertNodes
// call Browse makes) — zero extra traversal, per alist §8.3.
// Index writes are best-effort: a cache failure never fails the
// scan or the sync preview.
type indexingProvider struct {
	storage.Provider
	db      *cache.DB
	mountID string
}

func (p indexingProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	nodes, err := p.Provider.List(ctx, ref)
	if err == nil && p.db != nil {
		_ = p.db.UpsertNodes(p.mountID, ref, nodes)
	}
	return nodes, err
}

// ListRecursive forwards the recursive-listing interface
// (v0.72.63) through the indexing wrapper, like gatedProvider
// does through the pause gate: without it the wrapper hides the
// inner driver's RecursiveLister from the scan's type assertion
// (syncjobs wraps withSearchIndex inside gatedProvider, so the
// gate forwarding alone never reaches the driver) and every
// desktop Drive/Dropbox scan silently falls back to the
// per-folder walk — only the Agent, index off, got the
// server-side listing. A non-recursive inner driver reports
// ErrNotImplemented, which the scan treats as "fall back to
// the walk".
func (p indexingProvider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.ListRecursivePaged(ctx, ref, nil)
}

// ListRecursivePaged forwards the paged recursive listing
// through the indexing wrapper, page hook unchanged: without
// it the wrapper would hide the inner driver's
// PagedRecursiveLister from gatedProvider/the scan and a
// pause could not hold a desktop Drive/Dropbox pagination
// between pages. An inner driver with only the plain form
// still serves the call. Indexing runs on the completed
// listing, exactly as ListRecursive did.
func (p indexingProvider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	var nodes []domain.Node
	var err error
	if pl, ok := p.Provider.(storage.PagedRecursiveLister); ok {
		nodes, err = pl.ListRecursivePaged(ctx, ref, page)
	} else if rl, ok := p.Provider.(storage.RecursiveLister); ok {
		nodes, err = rl.ListRecursive(ctx, ref)
	} else {
		return nil, storage.ErrNotImplemented
	}
	if err == nil && p.db != nil {
		p.indexRecursive(ref, nodes)
	}
	return nodes, err
}

// indexRecursive files one recursive listing (the whole subtree
// under ref) into the search index. UpsertNodes replaces ONE
// directory's direct children (it deletes the parentPath prefix's
// direct-child rows, then inserts the given rows), so the subtree
// is grouped by each node's parent path and upserted per
// directory — feeding the whole subtree under the root alone
// would leave stale rows for files deleted deep in the tree.
// Every folder in the result also gets its own group even when
// it has no children in the result (an emptied folder must clear
// its stale child rows), and so does the scan root itself (an
// empty result clears the root's direct children).
//
// Path口径: node.Path is the full display path with a leading
// slash (Drive builds "/photos/sub/a.txt" from cleanRef,
// Dropbox returns "/"+ref), and that is what Browse/List index
// writes store verbatim in nodes.path. The parentPath argument
// must therefore be a prefix of the stored paths for
// UpsertNodes' delete to match: the group key is derived from
// node.Path itself ("/photos/sub/a.txt" → "/photos/sub",
// "/a.txt" → ""), NOT from a driver ref — the List wrapper above
// passes ref verbatim (Dropbox "photos/sub", Drive a file ID),
// which never prefix-matches the stored paths, so its clearing
// is effectively a no-op for subfolders (pre-existing; only the
// inserts land). The scan root ref is path-like for the
// recursive drivers ("photos", "/photos" or "" — scan.go strips
// it from node.Path the same way), so it is normalised into the
// stored-path口径 ("/photos", or "" for the mount root) to key
// the root group. Index writes stay best-effort: a cache failure
// never fails the scan.
func (p indexingProvider) indexRecursive(ref string, nodes []domain.Node) {
	groups := map[string][]domain.Node{}
	dirs := map[string]bool{}
	root := ""
	if trimmed := strings.Trim(ref, "/"); trimmed != "" {
		root = "/" + trimmed
	}
	dirs[root] = true
	for _, n := range nodes {
		parent := indexParentPath(n.Path)
		groups[parent] = append(groups[parent], n)
		if n.IsDir {
			dirs[strings.TrimSuffix(n.Path, "/")] = true
		}
	}
	for dir := range dirs {
		if _, ok := groups[dir]; !ok {
			groups[dir] = nil
		}
	}
	for parent, group := range groups {
		_ = p.db.UpsertNodes(p.mountID, parent, group)
	}
}

// indexParentPath returns the parent directory of a stored
// display path in the same口径: "/photos/sub/a.txt" →
// "/photos/sub", and a top-level "/a.txt" → "" (the mount root,
// matching the parentPath Browse passes for the root listing).
func indexParentPath(p string) string {
	p = strings.TrimSuffix(p, "/")
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return ""
}

// withSearchIndex wraps a scan-side provider with the indexing
// wrapper when the desktop enabled it; otherwise it returns the
// provider unchanged.
func (a *App) withSearchIndex(mountID string, p storage.Provider) storage.Provider {
	if !a.searchIndexEnabled || a.DB == nil || p == nil {
		return p
	}
	return indexingProvider{Provider: p, db: a.DB, mountID: mountID}
}

// humanSearchError turns a live-search failure into plain
// language for the UI. It never includes a bare HTTP status code
// and never echoes the raw error (which may carry one). There is
// deliberately no 429 case: runLiveSearch converts every
// rate-limited error into the RateLimited flag before this mapping
// runs, so a 429 branch here would be dead code (S10).
func humanSearchError(provider domain.ProviderKind, err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "401"), strings.Contains(msg, "invalid_access_token"),
		strings.Contains(msg, "invalid_token"), strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "token expired"), strings.Contains(msg, "invalid_grant"):
		return "授权失败：token 无效或已过期，请重新授权后再试"
	case strings.Contains(msg, "403"), strings.Contains(msg, "SignatureDoesNotMatch"),
		strings.Contains(msg, "InvalidAccessKeyId"), strings.Contains(msg, "AccessDenied"):
		if provider == domain.ProviderS3 {
			return "S3 拒绝访问：AccessKey/SecretKey 不对，或该账号没有这个桶的权限"
		}
		return "没有权限：请检查账号授权范围是否包含读取文件"
	case strings.Contains(msg, "404"), strings.Contains(msg, "NoSuchBucket"),
		strings.Contains(msg, "not_found"), strings.Contains(msg, "path/not_found"),
		strings.Contains(msg, "itemNotFound"):
		return "找不到这个位置：该文件可能已被删除或移动"
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "timeout"),
		strings.Contains(msg, "network is unreachable"):
		return "网络不通：请检查网络或代理设置后再试"
	default:
		return "实时搜索失败，已改用本地索引"
	}
}
