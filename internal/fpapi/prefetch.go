// SPDX-License-Identifier: MPL-2.0
package fpapi

// prefetch.go — background directory-metadata prefetch
// (2026-12-19). After a mount is enabled the cache warms
// breadth-first from the root so opening any folder is a
// local read; a periodic seed pass re-queues stale /
// TTL-expired folders and the uncached frontier, which is
// also the loop that keeps the cache current between
// change-feed invalidations.
//
// The whole tree is the target — no depth or count caps
// (2026-12-21, user: fetching half the data makes no
// sense). Pacing, power pauses and priority only change
// speed, never completeness; progress (cached vs queued)
// is logged and shown in Settings. The only stop is an
// anomaly circuit breaker: a folder that is its own
// ancestor (symlink-style cycle) is skipped with a log
// line and a Settings warning, never silently.
//
// Priority is strict: the folder the user just opened
// (prioUser) first, its subfolders next (prioChildren —
// opening one level warms the next), the background BFS
// last (prioBackground). Background work never competes
// with the change-feed budget: it pauses while a delta
// round is in flight, while the mount backs off (429
// above all), on battery, and after deep idle. Only
// metadata is fetched; file contents stay on demand.

import (
	"context"
	"log"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

const (
	prioUser       = 0 // folder the user just opened (stale refresh)
	prioChildren   = 1 // subfolders of the opened folder
	prioBackground = 2 // BFS warm-up / stale sweep
)

// Prefetch pacing (vars for tests). No depth/count caps:
// a huge drive simply takes longer, resuming from the
// cached frontier across restarts and pauses.
var (
	PrefetchSeedInterval  = 60 * time.Second
	PrefetchDeepIdleAfter = 30 * time.Minute
	// PrefetchPace is the minimum gap between background
	// listing requests (one worker, sequential anyway).
	PrefetchPace = 150 * time.Millisecond
)

type prefetchJob struct {
	domainID string
	mountID  string
	parentID string // normalized, "" = root
	prio     int
	depth    int // -1 unknown (invalidation refresh)
	seq      int64
}

type prefetcher struct {
	srv *Server

	mu       sync.Mutex
	cond     *sync.Cond
	queue    []prefetchJob
	index    map[string]int // domainID\x00parentID -> queue position
	seq      int64
	paused   map[string]time.Time // domainID -> pause until (backoff)
	errCount map[string]int
	doneDirs map[string]int // domainID -> refreshes since start (progress log)
	lastBG   time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newPrefetcher(s *Server) *prefetcher {
	ctx, cancel := context.WithCancel(context.Background())
	p := &prefetcher{srv: s,
		paused: map[string]time.Time{}, errCount: map[string]int{},
		doneDirs: map[string]int{}, index: map[string]int{},
		ctx: ctx, cancel: cancel}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *prefetcher) start() {
	p.wg.Add(2)
	go p.worker()
	go p.seeder()
}

func (p *prefetcher) stop() {
	p.cancel()
	p.mu.Lock()
	p.cond.Broadcast()
	p.mu.Unlock()
	p.wg.Wait()
}

// enqueue adds or upgrades a job. A queued job keeps the
// better (lower) priority and the shallower known depth.
func (p *prefetcher) enqueue(dom *cache.FPDomain, parentID string, prio, depth int) {
	parentID = cache.NormalizeFPParentID(dom.DomainID, parentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	key := dom.DomainID + "\x00" + parentID
	if i, ok := p.index[key]; ok && i < len(p.queue) &&
		p.queue[i].domainID == dom.DomainID && p.queue[i].parentID == parentID {
		if prio < p.queue[i].prio {
			p.queue[i].prio = prio
		}
		if depth >= 0 && (p.queue[i].depth < 0 || depth < p.queue[i].depth) {
			p.queue[i].depth = depth
		}
		p.cond.Broadcast()
		return
	}
	p.seq++
	p.index[key] = len(p.queue)
	p.queue = append(p.queue, prefetchJob{
		domainID: dom.DomainID, mountID: dom.MountID,
		parentID: parentID, prio: prio, depth: depth, seq: p.seq})
	p.cond.Broadcast()
}

// enqueueChildren queues a folder's subfolders that have no
// fresh cached listing yet (warm the next level), at any
// depth. A subfolder that is already an ancestor of the
// parent is a cycle (symlink-style loop): that branch is
// circuit-broken with a log + Settings warning instead of
// crawling forever; everything else still warms.
func (s *Server) enqueueChildren(dom *cache.FPDomain, parentID string, items []*cache.FPItem, prio, depth int) {
	ancestors := s.ancestorSet(dom.DomainID, parentID)
	for _, it := range items {
		if !it.IsDir || it.Deleted {
			continue
		}
		if ancestors[it.ItemID] {
			s.notePrefetchCycle(dom, it)
			continue
		}
		if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, it.ItemID); row != nil &&
			!row.Stale && time.Since(row.CachedAt) < DirCacheTTL {
			continue
		}
		s.enqueuePrefetch(dom, it.ItemID, prio, depth+1)
	}
}

// ancestorSet returns parentID plus every folder above it.
// A repeated ID (already-corrupt parent chain) stops the
// walk instead of looping.
func (s *Server) ancestorSet(domainID, parentID string) map[string]bool {
	set := map[string]bool{}
	for cur := cache.NormalizeFPParentID(domainID, parentID); cur != ""; {
		if set[cur] {
			break
		}
		set[cur] = true
		it, err := s.deps.DB.FPItemByID(domainID, cur)
		if err != nil || it == nil {
			break
		}
		cur = cache.NormalizeFPParentID(domainID, it.ParentID)
	}
	return set
}

// notePrefetchCycle records the anomaly where the user can
// see it: log line + domain last_error surfaced in
// Settings as a cache warning. Normal folders are
// unaffected and keep warming.
func (s *Server) notePrefetchCycle(dom *cache.FPDomain, it *cache.FPItem) {
	msg := "目录预取异常：文件夹「" + it.Name + "」形成环路（指向自己的上级目录），已跳过该分支，其余目录照常缓存"
	log.Printf("[fp-cache] prefetch mount=%q cycle folder=%q skipped", dom.DisplayName, it.Name)
	_ = s.deps.DB.SetFPDomainLastError(dom.DomainID, msg)
}

func (s *Server) enqueuePrefetch(dom *cache.FPDomain, parentID string, prio, depth int) {
	if s.prefetch != nil {
		s.prefetch.enqueue(dom, parentID, prio, depth)
	}
}

// runnableLocked reports whether a job may run now under
// the power / budget / backoff policy. User-priority jobs
// always run (the user is looking at that folder; its
// refresh is one listing). Background jobs yield to delta
// rounds, mount backoff, battery and deep idle.
func (p *prefetcher) runnableLocked(job prefetchJob, now time.Time) bool {
	if until, ok := p.paused[job.domainID]; ok && now.Before(until) {
		return job.prio == prioUser && !p.srv.feedBackingOff(job.mountID)
	}
	if job.prio == prioBackground {
		if p.srv.deps.Feed != nil && p.srv.deps.Feed.Busy() {
			return false
		}
		if p.srv.feedBackingOff(job.mountID) {
			return false
		}
		if !onACPower() {
			return false
		}
		if now.Sub(p.srv.lastActivity()) >= PrefetchDeepIdleAfter {
			return false
		}
	}
	return true
}

func (s *Server) feedBackingOff(mountID string) bool {
	return s.deps.Feed != nil && s.deps.Feed.BackingOff(mountID)
}

// pickLocked removes and returns the best runnable job:
// priority, then shallowest depth, then FIFO. Blocked
// background jobs stay queued without head-of-line
// blocking user jobs behind them.
func (p *prefetcher) pickLocked(now time.Time) (prefetchJob, bool) {
	best := -1
	for i, job := range p.queue {
		if !p.runnableLocked(job, now) {
			continue
		}
		if best < 0 || jobLess(job, p.queue[best]) {
			best = i
		}
	}
	if best < 0 {
		return prefetchJob{}, false
	}
	job := p.queue[best]
	p.queue = append(p.queue[:best], p.queue[best+1:]...)
	delete(p.index, job.domainID+"\x00"+job.parentID)
	for i := best; i < len(p.queue); i++ {
		p.index[p.queue[i].domainID+"\x00"+p.queue[i].parentID] = i
	}
	return job, true
}

func jobLess(a, b prefetchJob) bool {
	if a.prio != b.prio {
		return a.prio < b.prio
	}
	da, db := a.depth, b.depth
	if da < 0 {
		da = 1 << 30
	}
	if db < 0 {
		db = 1 << 30
	}
	if da != db {
		return da < db
	}
	return a.seq < b.seq
}

func (p *prefetcher) worker() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		job, ok := p.pickLocked(time.Now())
		if !ok {
			// Nothing runnable: wait for enqueue or re-check
			// policy (power/feed/backoff) on a slow tick.
			p.mu.Unlock()
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		p.mu.Unlock()
		if p.ctx.Err() != nil {
			return
		}
		p.runJob(job)
	}
}

func (p *prefetcher) runJob(job prefetchJob) {
	s := p.srv
	dom, err := s.deps.DB.FPDomainByID(job.domainID)
	if err != nil || dom == nil || dom.State == "off" {
		return
	}
	// Resolve the folder ref; root and unknown folders
	// resolve through the same path enumeration uses.
	parentRef := ""
	if job.parentID == "" {
		info, err := s.deps.MountInfo(dom.MountID)
		if err != nil {
			return
		}
		parentRef = info.RootRef
	} else {
		it, err := s.deps.DB.FPItemByID(dom.DomainID, job.parentID)
		if err != nil || it == nil || it.Deleted || !it.IsDir {
			return
		}
		parentRef = it.Ref
	}
	// Skip work another path already did, unless this is
	// the user's folder (its refresh was explicitly owed).
	if job.prio != prioUser {
		if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, job.parentID); row != nil &&
			!row.Stale && time.Since(row.CachedAt) < DirCacheTTL {
			return
		}
	}
	// Background pacing only — no caps; a huge drive takes
	// longer, it does not stop half-way.
	if job.prio == prioBackground {
		p.mu.Lock()
		if gap := PrefetchPace - time.Since(p.lastBG); gap > 0 {
			p.mu.Unlock()
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(gap):
			}
			p.mu.Lock()
		}
		p.lastBG = time.Now()
		p.mu.Unlock()
	}
	prevRow, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, job.parentID)
	ctx, cancel := context.WithTimeout(p.ctx, 60*time.Second)
	items, err := s.refreshDir(ctx, dom, job.parentID, parentRef)
	cancel()
	if err != nil {
		if p.ctx.Err() != nil {
			return
		}
		if isNotFoundErr(err) && job.parentID != "" {
			// Folder deleted/moved remotely since it was
			// known: tombstone it and drop its listing
			// instead of pausing the whole domain for 30s
			// per dead folder (whole-tree prefetch would
			// crawl and pending would never drain).
			if it, ierr := s.deps.DB.FPItemByID(dom.DomainID, job.parentID); ierr == nil && it != nil {
				it.Deleted = true
				_ = s.deps.DB.UpsertFPItem(it)
			}
			_ = s.deps.DB.FPDirCacheDelete(dom.DomainID, job.parentID)
			log.Printf("[fp-cache] prefetch mount=%q folder gone, tombstoned parent=%s",
				dom.DisplayName, job.parentID)
			return
		}
		p.noteError(dom, err)
		return
	}
	p.mu.Lock()
	p.errCount[dom.DomainID] = 0
	delete(p.paused, dom.DomainID)
	p.doneDirs[dom.DomainID]++
	done := p.doneDirs[dom.DomainID]
	p.mu.Unlock()
	s.cacheStat.prefetched.Add(1)
	if done%50 == 0 {
		st, _ := s.deps.DB.FPDirCacheStats(dom.DomainID)
		p.mu.Lock()
		queued := 0
		for _, q := range p.queue {
			if q.domainID == dom.DomainID {
				queued++
			}
		}
		p.mu.Unlock()
		log.Printf("[fp-cache] prefetch mount=%q refreshed=%d cachedDirs=%d cachedItems=%d queued=%d",
			dom.DisplayName, done, st.Dirs, st.Items, queued)
	}
	// Signal Finder when a previously cached listing
	// changed under it (stale refresh, or count moved).
	if prevRow != nil && (prevRow.Stale || prevRow.ItemCount != len(items)) &&
		s.deps.SignalEnumerator != nil {
		s.deps.SignalEnumerator(dom.DomainID)
	}
	// Expand the frontier: subfolders of a user folder are
	// next-priority, everything deeper is background BFS.
	childPrio := prioBackground
	if job.prio == prioUser {
		childPrio = prioChildren
	}
	depth := job.depth
	if depth < 0 {
		depth = s.depthOf(dom.DomainID, job.parentID)
	}
	s.enqueueChildren(dom, job.parentID, items, childPrio, depth)
}

// isNotFoundErr classifies provider "folder gone" errors
// across drivers (message-shaped; drivers wrap ErrNotFound
// inconsistently, so match the common spellings).
func isNotFoundErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "404") ||
		strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "path/not_found") ||
		strings.Contains(msg, "itemnotfound")
}

// noteError pauses a domain's prefetch with backoff; 429
// starts higher. The cached listings keep serving.
func (p *prefetcher) noteError(dom *cache.FPDomain, err error) {
	msg := strings.ToLower(err.Error())
	rate := strings.Contains(msg, "429") || strings.Contains(msg, "too many") ||
		strings.Contains(msg, "rate limit") || strings.Contains(msg, "ratelimit")
	p.mu.Lock()
	p.errCount[dom.DomainID]++
	n := p.errCount[dom.DomainID]
	p.mu.Unlock()
	base := 30 * time.Second
	if rate {
		base = 60 * time.Second
	}
	delay := base
	for i := 1; i < n && delay < 5*time.Minute; i++ {
		delay *= 2
	}
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	p.mu.Lock()
	p.paused[dom.DomainID] = time.Now().Add(delay)
	p.mu.Unlock()
	log.Printf("[fp-cache] prefetch mount=%q paused=%s err=%v",
		dom.DisplayName, delay.Round(time.Second), err)
}

// depthOf estimates a folder's depth from known parent
// chains (root children = 1) for BFS ordering only — it
// never gates prefetch. Unknown ancestry or a corrupt
// cycle counts as very deep so ordering stays sane.
func (s *Server) depthOf(domainID, parentID string) int {
	if parentID == "" {
		return 0
	}
	depth := 0
	seen := map[string]bool{}
	for cur := parentID; cur != ""; {
		if seen[cur] {
			return 1 << 29
		}
		seen[cur] = true
		depth++
		it, err := s.deps.DB.FPItemByID(domainID, cur)
		if err != nil || it == nil {
			return 1 << 29
		}
		cur = cache.NormalizeFPParentID(domainID, it.ParentID)
	}
	return depth
}

// seeder is the periodic loop: seed roots, stale/expired
// folders and the uncached frontier for every enabled
// domain, and log the cache summary.
func (p *prefetcher) seeder() {
	defer p.wg.Done()
	p.seed()
	tick := time.NewTicker(PrefetchSeedInterval)
	defer tick.Stop()
	summary := time.NewTicker(5 * time.Minute)
	defer summary.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-tick.C:
			p.seed()
		case <-summary.C:
			p.logSummary()
		}
	}
}

func (p *prefetcher) seed() {
	domains, err := p.srv.deps.DB.ListFPDomains()
	if err != nil {
		return
	}
	for _, dom := range domains {
		if dom.State == "off" {
			continue
		}
		p.seedDomain(dom)
	}
}

func (p *prefetcher) seedDomain(dom *cache.FPDomain) {
	s := p.srv
	// Root first: the top level is what Finder opens.
	if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, ""); row == nil ||
		row.Stale || time.Since(row.CachedAt) >= DirCacheTTL {
		p.enqueue(dom, "", prioBackground, 0)
	}
	// Stale / expired cached folders refresh in background.
	if rows, err := s.deps.DB.FPDirCacheList(dom.DomainID); err == nil {
		for _, row := range rows {
			if row.Stale || time.Since(row.CachedAt) >= DirCacheTTL {
				p.enqueue(dom, row.ParentID, prioBackground, -1)
			}
		}
	}
	// Frontier: known folders with no cached listing
	// (restart resume — BFS continues where it stopped).
	known, err := s.deps.DB.FPKnownItems(dom.DomainID)
	if err != nil {
		return
	}
	cached := map[string]bool{}
	if rows, err := s.deps.DB.FPDirCacheList(dom.DomainID); err == nil {
		for _, row := range rows {
			cached[row.ParentID] = true
		}
	}
	dirs := make([]*cache.FPItem, 0)
	for _, it := range known {
		if it.IsDir && !cached[it.ItemID] {
			dirs = append(dirs, it)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	for _, it := range dirs {
		p.enqueue(dom, it.ItemID, prioBackground, s.depthOf(dom.DomainID, it.ItemID))
	}
}

func (p *prefetcher) logSummary() {
	st := &p.srv.cacheStat
	hits, stale, misses := st.hits.Load(), st.staleHits.Load(), st.misses.Load()
	total := hits + stale + misses
	if total == 0 && st.prefetched.Load() == 0 {
		return
	}
	hitRate := 0.0
	if total > 0 {
		hitRate = float64(hits+stale) / float64(total) * 100
	}
	avg := time.Duration(0)
	if total > 0 {
		avg = time.Duration(st.enumNanos.Load() / total)
	}
	p.mu.Lock()
	queued := len(p.queue)
	p.mu.Unlock()
	log.Printf("[fp-cache-summary] enum=%d hit=%d stale=%d miss=%d hitRate=%.1f%% avgEnum=%s prefetched=%d queued=%d",
		total, hits, stale, misses, hitRate, avg.Round(time.Millisecond),
		st.prefetched.Load(), queued)
}

// --- power state ---

var (
	powerMu     sync.Mutex
	powerCached bool
	powerAt     time.Time
)

// onACPower reports whether the Mac is on mains power
// (pmset, cached a minute). Non-macOS and probe failures
// count as AC so development and the helper never stall
// prefetch on a guess.
func onACPower() bool {
	if runtime.GOOS != "darwin" {
		return true
	}
	powerMu.Lock()
	defer powerMu.Unlock()
	if time.Since(powerAt) < time.Minute {
		return powerCached
	}
	powerAt = time.Now()
	powerCached = true
	out, err := exec.Command("pmset", "-g", "batt").Output()
	if err == nil && strings.Contains(string(out), "Battery Power") {
		powerCached = false
	}
	return powerCached
}
