// SPDX-License-Identifier: MPL-2.0
package fpapi

// prefetch.go — background directory-metadata acquisition
// (2026-12-19, reworked 2026-12-29). A mounted drive's
// whole directory tree is acquired in rounds: the first
// round fetches every folder (frontier), later rounds
// re-check. How a drive is maintained between rounds
// depends on its official change channel (user policy
// 2026-12-29: 有推送用推送，没有才自己扫):
//
//   - push (Dropbox list_folder/longpoll): the change feed
//     holds the longpoll; changes invalidate/queue exactly
//     the touched folders. No timed whole-tree scan.
//   - incremental (OneDrive delta, Google Drive
//     changes.list): the feed queries the cursor on its
//     interval; same change-driven maintenance. Webhook /
//     watch subscriptions need a public callback URL a
//     desktop app does not have, so they are not usable.
//   - scan (no change channel): timed rounds re-check
//     stale/TTL-expired folders. (Today every FP-mountable
//     drive has a channel; scan is the fallback shape.)
//
// Cursor loss or a weekly calibration interval falls back
// to one full round, then channel maintenance resumes.
//
// Rounds are resumable: the queue and round progress
// persist in the DB (fp_prefetch_jobs / fp_prefetch_state),
// so quitting, a helper restart or a battery pause
// continues where the round stopped. There is no deep-idle
// pause (2026-12-29 user: mounted means it will be used;
// acquisition is background timed work) — battery pause
// stays, and every pause is written to the state row so
// Settings shows it instead of freezing silently.
//
// The whole tree is the target — no depth/count caps;
// pacing and priority only change speed. Frontier
// (never-cached) work outranks refresh, workers run a few
// drives in parallel (one per drive) with round-robin
// fairness so one huge tree cannot starve the others.
// A folder that is its own ancestor is circuit-broken with
// a log + Settings warning. Only metadata is fetched.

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
	"github.com/luckzk/zy-drive/internal/storage"
)

const (
	prioUser     = 0 // folder the user just opened (stale refresh)
	prioChildren = 1 // subfolders of the opened folder
	prioFrontier = 2 // never-cached folders (acquiring the tree)
	prioRefresh  = 3 // cached but stale / TTL-expired re-check
)

const (
	kindFrontier = "frontier"
	kindRefresh  = "refresh"
)

// Maintenance modes (persisted on the state row, shown in
// Settings in human words).
const (
	modePush        = "push"
	modeIncremental = "incremental"
	modeScan        = "scan"
)

// Prefetch pacing (vars for tests). No depth/count caps.
var (
	PrefetchSeedInterval = 60 * time.Second
	// PrefetchPace is the minimum gap between background
	// listing requests for the same drive.
	PrefetchPace = 150 * time.Millisecond
	// PrefetchWorkers is the cross-drive parallelism; each
	// drive still runs at most one fetch at a time so a
	// single provider account is never hammered.
	PrefetchWorkers = 3
	// PrefetchCalibrationInterval bounds how long a
	// channel-maintained drive goes without one full
	// verification round. Conservative on purpose: the
	// channel is the maintenance path, this only catches
	// silently-missed changes. The clock is
	// last_calibrated_at, stamped only by a full round —
	// small change-driven rounds do not reset it.
	PrefetchCalibrationInterval = 7 * 24 * time.Hour
	// PrefetchFailedRetryInterval is the cooldown before a
	// parked poison folder (no permission / huge) is
	// retried. The round completes without it and reports
	// the failure; the retry rides a later round, not a
	// hot loop against a folder that keeps failing.
	PrefetchFailedRetryInterval = time.Hour
	// PrefetchFolderRetryDelays is the per-folder backoff
	// between bounded retries before parking (index =
	// failure count - 1, last value repeats).
	PrefetchFolderRetryDelays = []time.Duration{10 * time.Second, 30 * time.Second}
)

type prefetchJob struct {
	domainID string
	mountID  string
	parentID string // normalized, "" = root
	prio     int
	depth    int // -1 unknown (invalidation refresh)
	kind     string
	seq      int64
	// failCount is the persisted folder-specific failure
	// count; notBefore is this job's own retry backoff
	// (other folders of the drive keep running meanwhile).
	failCount int
	notBefore time.Time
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
	inflight map[string]bool
	served   map[string]int64 // domainID -> jobs picked (round-robin fairness)
	lastBG   map[string]time.Time
	modes    map[string]string // domainID -> maintenance mode (written)
	calib    map[string]bool   // mountID -> cursor lost, calibrate next seed
	ensured  map[string]bool   // domainID -> active round ensured this process

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newPrefetcher(s *Server) *prefetcher {
	ctx, cancel := context.WithCancel(context.Background())
	p := &prefetcher{srv: s,
		paused: map[string]time.Time{}, errCount: map[string]int{},
		doneDirs: map[string]int{}, index: map[string]int{},
		inflight: map[string]bool{}, served: map[string]int64{},
		lastBG: map[string]time.Time{}, modes: map[string]string{},
		calib: map[string]bool{}, ensured: map[string]bool{},
		ctx: ctx, cancel: cancel}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *prefetcher) start() {
	p.loadPersisted()
	workers := PrefetchWorkers
	if workers < 1 {
		workers = 1
	}
	p.wg.Add(workers + 1)
	for i := 0; i < workers; i++ {
		go p.worker()
	}
	go p.seeder()
}

func (p *prefetcher) stop() {
	p.cancel()
	p.mu.Lock()
	p.cond.Broadcast()
	p.mu.Unlock()
	p.wg.Wait()
}

// loadPersisted restores the queue a previous process left
// behind — the round resumes instead of restarting.
// Jobs for domains that are gone/off are dropped; jobs
// whose folder is already fresh are filtered at run time.
func (p *prefetcher) loadPersisted() {
	jobs, err := p.srv.deps.DB.FPPrefetchJobsList()
	if err != nil || len(jobs) == 0 {
		return
	}
	domains, err := p.srv.deps.DB.ListFPDomains()
	if err != nil {
		return
	}
	byID := map[string]*cache.FPDomain{}
	for _, d := range domains {
		byID[d.DomainID] = d
	}
	restored := 0
	for _, j := range jobs {
		dom := byID[j.DomainID]
		if dom == nil || dom.State == "off" {
			_ = p.srv.deps.DB.FPPrefetchJobDelete(j.DomainID, j.ParentID)
			continue
		}
		if j.FailCount >= cache.PrefetchParkFailures {
			// Parked poison folder: stays persisted for the
			// cooldown retry, out of the queue so a restart
			// does not put it back at the head.
			continue
		}
		job := p.enqueueMemory(dom, j.ParentID, j.Prio, j.Depth, j.Kind, j.Seq)
		p.mu.Lock()
		if i, ok := p.index[job.domainID+"\x00"+job.parentID]; ok && i < len(p.queue) {
			p.queue[i].failCount = j.FailCount
		}
		p.mu.Unlock()
		restored++
	}
	if restored > 0 {
		log.Printf("[fp-cache] prefetch resumed %d queued folders from persisted progress", restored)
	}
}

// enqueue adds or upgrades a job, persisting it so a
// restart resumes the round. Kind is inferred from
// priority for the older call sites.
func (p *prefetcher) enqueue(dom *cache.FPDomain, parentID string, prio, depth int) {
	kind := kindFrontier
	if prio == prioRefresh {
		kind = kindRefresh
	}
	p.enqueueKind(dom, parentID, prio, depth, kind)
}

func (p *prefetcher) enqueueKind(dom *cache.FPDomain, parentID string, prio, depth int, kind string) {
	parentID = cache.NormalizeFPParentID(dom.DomainID, parentID)
	// A round must exist before progress can be recorded
	// against it; ensuring is idempotent (cached per
	// process, cleared when a round completes).
	p.mu.Lock()
	ensured := p.ensured[dom.DomainID]
	p.mu.Unlock()
	if !ensured {
		if _, err := p.srv.deps.DB.FPPrefetchEnsureRound(dom.DomainID); err == nil {
			p.mu.Lock()
			p.ensured[dom.DomainID] = true
			p.mu.Unlock()
		}
	}
	job := p.enqueueMemory(dom, parentID, prio, depth, kind, 0)
	_ = p.srv.deps.DB.FPPrefetchJobPut(&cache.FPPrefetchJob{
		DomainID: dom.DomainID, ParentID: parentID,
		Prio: job.prio, Depth: job.depth, Kind: job.kind, Seq: job.seq})
}

// enqueueMemory is the in-memory half; seq 0 assigns the
// next sequence number. Returns the queued job as stored.
func (p *prefetcher) enqueueMemory(dom *cache.FPDomain, parentID string, prio, depth int, kind string, seq int64) prefetchJob {
	parentID = cache.NormalizeFPParentID(dom.DomainID, parentID)
	p.mu.Lock()
	defer p.mu.Unlock()
	key := dom.DomainID + "\x00" + parentID
	if i, ok := p.index[key]; ok && i < len(p.queue) &&
		p.queue[i].domainID == dom.DomainID && p.queue[i].parentID == parentID {
		if prio < p.queue[i].prio {
			p.queue[i].prio = prio
		}
		if kind == kindFrontier {
			p.queue[i].kind = kindFrontier
		}
		if depth >= 0 && (p.queue[i].depth < 0 || depth < p.queue[i].depth) {
			p.queue[i].depth = depth
		}
		job := p.queue[i]
		p.cond.Broadcast()
		return job
	}
	if seq == 0 {
		p.seq++
		seq = p.seq
	} else if seq > p.seq {
		p.seq = seq
	}
	job := prefetchJob{domainID: dom.DomainID, mountID: dom.MountID,
		parentID: parentID, prio: prio, depth: depth, kind: kind, seq: seq}
	p.index[key] = len(p.queue)
	p.queue = append(p.queue, job)
	p.cond.Broadcast()
	return job
}

// enqueueChildren queues a folder's subfolders that have no
// fresh cached listing yet (warm the next level), at any
// depth. A subfolder that is already an ancestor of the
// parent is a cycle: that branch is circuit-broken with a
// log + Settings warning instead of crawling forever.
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
		row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, it.ItemID)
		if row != nil && !row.Stale && time.Since(row.CachedAt) < DirCacheTTL {
			continue
		}
		kind := kindFrontier
		jobPrio := prio
		if row != nil {
			kind = kindRefresh
			if jobPrio == prioFrontier {
				jobPrio = prioRefresh
			}
		}
		if s.prefetch != nil {
			s.prefetch.enqueueKind(dom, it.ItemID, jobPrio, depth+1, kind)
		}
	}
}

// ancestorSet returns parentID plus every folder above it.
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

// modeFor classifies a drive's change channel from the
// live provider's interfaces (the truth), falling back to
// Caps when the mount is not loaded yet.
func (p *prefetcher) modeFor(dom *cache.FPDomain) string {
	if prov, err := p.srv.deps.ProviderFor(dom.MountID); err == nil && prov != nil {
		if _, ok := prov.(storage.DeltaWaiter); ok {
			return modePush
		}
		if _, ok := prov.(storage.DeltaSource); ok {
			return modeIncremental
		}
		// A wrapper can hide the delta interface; Caps is
		// the declared truth then.
		if prov.Caps().SupportsDelta {
			return modeIncremental
		}
		return modeScan
	}
	if info, err := p.srv.deps.MountInfo(dom.MountID); err == nil && info.Caps.SupportsDelta {
		return modeIncremental
	}
	return modeScan
}

// calibrate is the change feed's cursor-lost hook: the
// next seed runs one full verification round for the
// mount, then channel maintenance resumes. Every cached
// folder is marked stale first — changes between the dead
// cursor and the re-baselined one are unknowable, and the
// seed's refresh set is stale-driven, so without this the
// "calibration" round only re-listed folders that were
// already stale or TTL-expired and the gap stayed hidden
// in fresh-looking listings.
func (p *prefetcher) calibrate(mountID string) {
	if dom, err := p.srv.deps.DB.FPDomainByMount(mountID); err == nil && dom != nil {
		// Any refresh in flight predates the cursor loss;
		// its snapshot must not clear the stale marks below.
		p.srv.bumpDomainGen(dom.DomainID)
		if n, err := p.srv.deps.DB.FPDirCacheMarkAllStale(dom.DomainID); err == nil {
			log.Printf("[fp-cache] prefetch mount=%q cursor invalid, marked %d cached folders stale for calibration",
				dom.DisplayName, n)
		} else {
			log.Printf("[fp-cache] prefetch mount=%q cursor invalid, mark-all-stale failed: %v",
				dom.DisplayName, err)
		}
	}
	p.mu.Lock()
	p.calib[mountID] = true
	p.mu.Unlock()
	go p.seed()
}

// notePause persists a pause and logs the transition (or
// every error-driven escalation, when cause is set): a
// frozen queue must say why in the log as in Settings —
// battery and mount-not-loaded pauses used to be silent.
func (p *prefetcher) notePause(dom *cache.FPDomain, reason string, until time.Time, cause error) {
	prev, _ := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID)
	_ = p.srv.deps.DB.FPPrefetchSetPause(dom.DomainID, reason, until)
	if cause == nil && prev != nil && prev.PauseReason == reason {
		return // same pause continuing; already logged
	}
	untilText := "until-ac"
	if !until.IsZero() {
		untilText = until.Format("15:04:05")
	}
	if cause != nil {
		log.Printf("[fp-cache] prefetch mount=%q paused reason=%s until=%s err=%v",
			dom.DisplayName, reason, untilText, cause)
	} else {
		log.Printf("[fp-cache] prefetch mount=%q paused reason=%s until=%s",
			dom.DisplayName, reason, untilText)
	}
}

// clearPause clears a persisted pause and logs the resume
// with the reason it had been paused for.
func (p *prefetcher) clearPause(dom *cache.FPDomain, why string) {
	prev, _ := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID)
	_ = p.srv.deps.DB.FPPrefetchSetPause(dom.DomainID, "", time.Time{})
	if prev != nil && prev.PauseReason != "" {
		log.Printf("[fp-cache] prefetch mount=%q resumed was=%s why=%s",
			dom.DisplayName, prev.PauseReason, why)
	}
}

// runnableLocked reports whether a job may run now.
// User/children jobs always run (the user is looking at
// that folder). Background jobs pause on battery and on
// the drive's own backoff — never on deep idle, and never
// on another drive's delta round.
func (p *prefetcher) runnableLocked(job prefetchJob, now time.Time) bool {
	if now.Before(job.notBefore) && job.prio != prioUser {
		return false
	}
	if until, ok := p.paused[job.domainID]; ok && now.Before(until) {
		return job.prio == prioUser && !p.srv.feedBackingOff(job.mountID)
	}
	if job.prio >= prioFrontier {
		if p.srv.feedBackingOff(job.mountID) {
			return false
		}
		if !onACPower() {
			return false
		}
	}
	return true
}

func (s *Server) feedBackingOff(mountID string) bool {
	return s.deps.Feed != nil && s.deps.Feed.BackingOff(mountID)
}

// pickLocked removes and returns the next job: best job
// per drive (priority, shallowest, FIFO), then the drive
// served least so far — round-robin fairness across
// drives, one in flight per drive.
func (p *prefetcher) pickLocked(now time.Time) (prefetchJob, bool) {
	bestByDomain := map[string]int{}
	for i, job := range p.queue {
		if p.inflight[job.domainID] || !p.runnableLocked(job, now) {
			continue
		}
		if cur, ok := bestByDomain[job.domainID]; !ok || jobLess(job, p.queue[cur]) {
			bestByDomain[job.domainID] = i
		}
	}
	best := -1
	for _, i := range bestByDomain {
		if best < 0 {
			best = i
			continue
		}
		a, b := p.queue[i], p.queue[best]
		if p.served[a.domainID] != p.served[b.domainID] {
			if p.served[a.domainID] < p.served[b.domainID] {
				best = i
			}
			continue
		}
		if jobLess(a, b) {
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
	p.inflight[job.domainID] = true
	p.served[job.domainID]++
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

// finishJob clears the in-flight mark, optionally deletes
// the persisted job and records round progress, then
// checks round completion.
func (p *prefetcher) finishJob(job prefetchJob, dom *cache.FPDomain, done bool) {
	if done {
		// A change that arrived while this job ran enqueued
		// a NEW entry for the same folder (audit item 5):
		// its persisted row is that entry's, not this job's
		// to delete — deleting it lost the refresh across a
		// restart and let the round complete over it.
		p.mu.Lock()
		_, requeued := p.index[job.domainID+"\x00"+job.parentID]
		p.mu.Unlock()
		if !requeued {
			_ = p.srv.deps.DB.FPPrefetchJobDelete(job.domainID, job.parentID)
		}
		if dom != nil {
			_ = p.srv.deps.DB.FPPrefetchJobDone(job.domainID)
		}
	}
	p.mu.Lock()
	delete(p.inflight, job.domainID)
	p.cond.Broadcast()
	p.mu.Unlock()
	if dom != nil {
		p.maybeComplete(dom)
	}
}

// maybeComplete closes the round when nothing is queued or
// in flight for the drive and no known folder is
// uncached. Refresh-owed folders do not block completion
// of an acquisition round — they are the next round /
// channel maintenance, counted separately.
func (p *prefetcher) maybeComplete(dom *cache.FPDomain) {
	p.mu.Lock()
	queued := 0
	for _, q := range p.queue {
		if q.domainID == dom.DomainID {
			queued++
		}
	}
	inflight := p.inflight[dom.DomainID]
	p.mu.Unlock()
	if queued > 0 || inflight {
		return
	}
	st, err := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID)
	if err != nil || st == nil || !st.Active {
		return
	}
	split, err := p.srv.deps.DB.FPDirCachePendingSplit(dom.DomainID, time.Now().Add(-DirCacheTTL))
	if err != nil || split.Uncached > 0 {
		return
	}
	// A calibration round must also drain its refresh
	// queue — queued==0 above already guarantees that.
	p.mu.Lock()
	delete(p.ensured, dom.DomainID)
	p.mu.Unlock()
	if err := p.srv.deps.DB.FPPrefetchCompleteRound(dom.DomainID); err == nil {
		log.Printf("[fp-cache] prefetch mount=%q round=%d complete done=%d failed=%d full=%v mode=%s",
			dom.DisplayName, st.Round, st.DoneDirs, st.FailedDirs, st.FullRound, st.Mode)
	}
}

func (p *prefetcher) runJob(job prefetchJob) {
	s := p.srv
	dom, err := s.deps.DB.FPDomainByID(job.domainID)
	if err != nil || dom == nil || dom.State == "off" {
		_ = s.deps.DB.FPPrefetchJobDelete(job.domainID, job.parentID)
		p.finishJob(job, nil, false)
		return
	}
	parentRef := ""
	if job.parentID == "" {
		info, err := s.deps.MountInfo(dom.MountID)
		if err != nil {
			// Mount not loaded yet: keep the job queued and
			// retry after a short pause instead of dropping
			// round progress on the floor.
			p.requeue(job, dom, 10*time.Second, "backoff")
			return
		}
		parentRef = info.RootRef
	} else {
		it, err := s.deps.DB.FPItemByID(dom.DomainID, job.parentID)
		if err != nil || it == nil || it.Deleted || !it.IsDir {
			p.finishJob(job, dom, true)
			return
		}
		parentRef = it.Ref
	}
	// Skip work another path already did, unless this is
	// the user's folder (its refresh was explicitly owed).
	if job.prio != prioUser {
		if row, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, job.parentID); row != nil &&
			!row.Stale && time.Since(row.CachedAt) < DirCacheTTL {
			p.finishJob(job, dom, true)
			return
		}
	}
	if job.prio >= prioFrontier {
		p.mu.Lock()
		if gap := PrefetchPace - time.Since(p.lastBG[job.domainID]); gap > 0 {
			p.mu.Unlock()
			select {
			case <-p.ctx.Done():
				p.finishJob(job, nil, false)
				return
			case <-time.After(gap):
			}
			p.mu.Lock()
		}
		p.lastBG[job.domainID] = time.Now()
		p.mu.Unlock()
	}
	prevRow, _ := s.deps.DB.FPDirCacheGet(dom.DomainID, job.parentID)
	ctx, cancel := context.WithTimeout(p.ctx, 60*time.Second)
	items, err := s.refreshDir(ctx, dom, job.parentID, parentRef)
	cancel()
	if err != nil {
		if p.ctx.Err() != nil {
			p.finishJob(job, nil, false)
			return
		}
		if isNotFoundErr(err) && job.parentID != "" {
			if it, ierr := s.deps.DB.FPItemByID(dom.DomainID, job.parentID); ierr == nil && it != nil {
				it.Deleted = true
				_ = s.deps.DB.UpsertFPItem(it)
			}
			_ = s.deps.DB.FPDirCacheDelete(dom.DomainID, job.parentID)
			log.Printf("[fp-cache] prefetch mount=%q folder gone, tombstoned parent=%s",
				dom.DisplayName, job.parentID)
			p.finishJob(job, dom, true)
			return
		}
		if isDomainWideErr(err) {
			// Rate limit / expired auth: the provider, not
			// this folder, is the problem. Pause the whole
			// drive with backoff (visible in Settings) and
			// keep the job at its place; parking folders one
			// by one would misreport an account problem as
			// dozens of failed folders.
			p.noteError(dom, err)
			p.requeueMemory(job)
			p.finishJob(job, nil, false)
			return
		}
		// Folder-specific failure (no permission, huge
		// folder whose List times out, ...): degrade this
		// folder only. It used to pause the whole drive and
		// requeue at the head, so one poison folder starved
		// every other folder forever (audit item 6). Now it
		// goes to the tail with its own backoff while other
		// folders proceed, and after bounded retries it
		// parks: the round completes, reports the failure,
		// and the folder is retried after a cooldown.
		fails, _ := s.deps.DB.FPPrefetchJobFail(job.domainID, job.parentID)
		if fails == 0 {
			fails = job.failCount + 1
		}
		job.failCount = fails
		if fails >= cache.PrefetchParkFailures {
			_ = s.deps.DB.FPPrefetchJobFailed(job.domainID)
			log.Printf("[fp-cache] prefetch mount=%q folder parked after %d failures parent=%s err=%v",
				dom.DisplayName, fails, job.parentID, err)
			p.finishJob(job, dom, false)
			return
		}
		delay := PrefetchFolderRetryDelays[min(fails-1, len(PrefetchFolderRetryDelays)-1)]
		job.notBefore = time.Now().Add(delay)
		log.Printf("[fp-cache] prefetch mount=%q folder failed (%d/%d) parent=%s retry-in=%s err=%v",
			dom.DisplayName, fails, cache.PrefetchParkFailures, job.parentID, delay, err)
		p.requeueTail(job)
		p.finishJob(job, nil, false)
		return
	}
	_ = s.deps.DB.FPPrefetchJobResetFailures(job.domainID, job.parentID)
	p.mu.Lock()
	p.errCount[dom.DomainID] = 0
	delete(p.paused, dom.DomainID)
	p.doneDirs[dom.DomainID]++
	done := p.doneDirs[dom.DomainID]
	p.mu.Unlock()
	p.clearPause(dom, "job-ok")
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
	if prevRow != nil && (prevRow.Stale || prevRow.ItemCount != len(items)) &&
		s.deps.SignalEnumerator != nil {
		s.deps.SignalEnumerator(dom.DomainID)
	}
	childPrio := prioFrontier
	if job.prio == prioUser {
		childPrio = prioChildren
	}
	depth := job.depth
	if depth < 0 {
		depth = s.depthOf(dom.DomainID, job.parentID)
	}
	// Expand the frontier before finishing so completion
	// never fires with undiscovered subfolders outstanding.
	s.enqueueChildren(dom, job.parentID, items, childPrio, depth)
	p.finishJob(job, dom, true)
}

// requeue puts a job back behind a timed pause (mount not
// loaded yet) with the pause visible in Settings.
func (p *prefetcher) requeue(job prefetchJob, dom *cache.FPDomain, delay time.Duration, reason string) {
	until := time.Now().Add(delay)
	p.mu.Lock()
	p.paused[job.domainID] = until
	p.mu.Unlock()
	p.notePause(dom, reason, until, nil)
	p.requeueMemory(job)
	p.finishJob(job, nil, false)
}

func (p *prefetcher) requeueMemory(job prefetchJob) {
	dom := &cache.FPDomain{DomainID: job.domainID, MountID: job.mountID}
	queued := p.enqueueMemory(dom, job.parentID, job.prio, job.depth, job.kind, job.seq)
	p.mu.Lock()
	if i, ok := p.index[queued.domainID+"\x00"+queued.parentID]; ok && i < len(p.queue) {
		p.queue[i].failCount = job.failCount
		p.queue[i].notBefore = job.notBefore
	}
	p.mu.Unlock()
}

// requeueTail puts a failed job behind every other queued
// job (fresh sequence number, persisted) so the drive's
// other folders run before its retry.
func (p *prefetcher) requeueTail(job prefetchJob) {
	p.mu.Lock()
	p.seq++
	job.seq = p.seq
	p.mu.Unlock()
	p.requeueMemory(job)
	_ = p.srv.deps.DB.FPPrefetchJobPut(&cache.FPPrefetchJob{
		DomainID: job.domainID, ParentID: job.parentID,
		Prio: job.prio, Depth: job.depth, Kind: job.kind, Seq: job.seq})
}

// isDomainWideErr classifies failures that indict the
// provider/account rather than the one folder: rate
// limiting and expired auth pause the drive; everything
// else (403 on one folder, List timeout on a huge folder)
// degrades per-folder.
func isDomainWideErr(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"429", "too many", "rate limit", "ratelimit",
		"401", "unauthorized", "invalid_grant",
		"token expired", "auth expired", "授权已过期", "授权过期",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func isNotFoundErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "404") ||
		strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "path/not_found") ||
		strings.Contains(msg, "itemnotfound")
}

// noteError pauses a domain's prefetch with backoff; 429
// starts higher and is named rate_limit so Settings can
// say 限流退避 instead of a generic pause. The pause is
// persisted — visible, never a silent freeze.
func (p *prefetcher) noteError(dom *cache.FPDomain, err error) {
	msg := strings.ToLower(err.Error())
	rate := strings.Contains(msg, "429") || strings.Contains(msg, "too many") ||
		strings.Contains(msg, "rate limit") || strings.Contains(msg, "ratelimit")
	p.mu.Lock()
	p.errCount[dom.DomainID]++
	n := p.errCount[dom.DomainID]
	p.mu.Unlock()
	base := 30 * time.Second
	reason := "backoff"
	if rate {
		base = 60 * time.Second
		reason = "rate_limit"
	}
	delay := base
	for i := 1; i < n && delay < 5*time.Minute; i++ {
		delay *= 2
	}
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	until := time.Now().Add(delay)
	p.mu.Lock()
	p.paused[dom.DomainID] = until
	p.mu.Unlock()
	p.notePause(dom, reason, until, err)
}

// depthOf estimates a folder's depth from known parent
// chains (root children = 1) for BFS ordering only.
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

// seeder is the periodic loop: per enabled domain, queue
// the frontier, change-touched (stale) folders, and —
// only for scan-mode drives or a calibration round —
// TTL-expired refreshes. Channel-maintained drives are
// not whole-tree scanned on a timer.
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
	p.noteBatteryPause(domains)
}

// noteBatteryPause makes the battery pause visible (and
// clears it on AC). Battery pause itself is the user's
// standing policy; hiding it was the bug.
func (p *prefetcher) noteBatteryPause(domains []*cache.FPDomain) {
	onAC := onACPower()
	for _, dom := range domains {
		if dom.State == "off" {
			continue
		}
		st, err := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID)
		if err != nil || st == nil || !st.Active {
			continue
		}
		if !onAC && st.PauseReason == "" {
			p.notePause(dom, "battery", time.Time{}, nil)
		}
		if onAC && st.PauseReason == "battery" {
			p.clearPause(dom, "ac-power")
		}
	}
}

func (p *prefetcher) seedDomain(dom *cache.FPDomain) {
	s := p.srv
	mode := p.modeFor(dom)
	p.mu.Lock()
	modeWritten := p.modes[dom.DomainID]
	forceCalib := p.calib[dom.MountID]
	if forceCalib {
		delete(p.calib, dom.MountID)
	}
	p.mu.Unlock()
	if modeWritten != mode {
		_ = s.deps.DB.FPPrefetchSetMode(dom.DomainID, mode)
		p.mu.Lock()
		p.modes[dom.DomainID] = mode
		p.mu.Unlock()
	}

	rows, _ := s.deps.DB.FPDirCacheList(dom.DomainID)
	cached := map[string]*cache.FPDirCache{}
	for _, row := range rows {
		cached[row.ParentID] = row
	}
	known, err := s.deps.DB.FPKnownItems(dom.DomainID)
	if err != nil {
		return
	}
	var frontier []*cache.FPItem
	for _, it := range known {
		if it.IsDir && cached[it.ItemID] == nil {
			frontier = append(frontier, it)
		}
	}
	sort.Slice(frontier, func(i, j int) bool { return frontier[i].Name < frontier[j].Name })

	st, _ := s.deps.DB.FPPrefetchStateGet(dom.DomainID)
	// Parked poison folders stay out of seeding until their
	// cooldown elapses; then they retry in a later round
	// with a fresh failure count (audit item 6).
	parked, _ := s.deps.DB.FPPrefetchParkedJobs(dom.DomainID)
	parkedDue := map[string]bool{}
	for pid, pj := range parked {
		if time.Since(pj.FailedAt) >= PrefetchFailedRetryInterval {
			parkedDue[pid] = true
		}
	}
	// Calibration triggers for channel drives: cursor lost
	// (feed hook), cursor missing while a calibrated cache
	// exists (lost across a restart), or the weekly check.
	// The weekly clock is last_calibrated_at — stamped only
	// by a full round — and it is checked even while a
	// small round is active: the small round upgrades to a
	// calibration round instead of postponing it (audit
	// item 4: any small round completing used to reset the
	// clock, so calibration never fired).
	calibrating := forceCalib
	baseline := st == nil || (st.LastCalibratedAt.IsZero() &&
		st.LastCompletedAt.IsZero() && st.Round <= 1)
	if mode != modeScan && len(rows) > 0 && !baseline {
		if st == nil || st.LastCalibratedAt.IsZero() ||
			time.Since(st.LastCalibratedAt) >= PrefetchCalibrationInterval {
			calibrating = true
		}
		if cursor, cerr := s.deps.DB.FeedCursor(dom.MountID); cerr == nil && cursor == "" {
			calibrating = true
		}
	}
	if st != nil && st.Active && st.Calibrating {
		calibrating = true
	}
	// A full round is a baseline acquisition, a calibration,
	// or a scan-mode timed sweep; only its completion
	// stamps the completion/calibration clocks.
	fullRound := calibrating || baseline || mode == modeScan

	// Refresh work: stale (change-touched) always; TTL-only
	// expiry only for scan drives and calibration rounds.
	// Parked folders are skipped until their cooldown ends.
	var refresh []*cache.FPDirCache
	for _, row := range rows {
		if _, isParked := parked[row.ParentID]; isParked && !parkedDue[row.ParentID] {
			continue
		}
		ttlExpired := time.Since(row.CachedAt) >= DirCacheTTL
		if row.Stale || (ttlExpired && (mode == modeScan || calibrating)) {
			refresh = append(refresh, row)
		}
	}
	keptFrontier := frontier[:0]
	for _, it := range frontier {
		if _, isParked := parked[it.ItemID]; isParked && !parkedDue[it.ItemID] {
			continue
		}
		keptFrontier = append(keptFrontier, it)
	}
	frontier = keptFrontier
	rootRow := cached[""]
	rootParked := false
	if _, isParked := parked[""]; isParked && !parkedDue[""] {
		rootParked = true
	}
	work := len(frontier) > 0 || len(refresh) > 0 || (rootRow == nil && !rootParked)
	if !work {
		p.maybeComplete(dom)
		return
	}
	if _, err := s.deps.DB.FPPrefetchEnsureRound(dom.DomainID); err != nil {
		return
	}
	if calibrating && mode != modeScan {
		_ = s.deps.DB.FPPrefetchMarkCalibrating(dom.DomainID)
	} else if fullRound {
		_ = s.deps.DB.FPPrefetchMarkFullRound(dom.DomainID)
	}
	// Cooldown-elapsed parked folders retry with a clean
	// failure count.
	for pid := range parkedDue {
		_ = s.deps.DB.FPPrefetchJobResetFailures(dom.DomainID, pid)
	}
	if rootRow == nil && !rootParked {
		p.enqueueKind(dom, "", prioFrontier, 0, kindFrontier)
	}
	for _, it := range frontier {
		p.enqueueKind(dom, it.ItemID, prioFrontier, s.depthOf(dom.DomainID, it.ItemID), kindFrontier)
	}
	for _, row := range refresh {
		depth := -1
		if row.ParentID == "" {
			depth = 0
		}
		p.enqueueKind(dom, row.ParentID, prioRefresh, depth, kindRefresh)
	}
}

func (p *prefetcher) logSummary() {
	st := &p.srv.cacheStat
	hits, stale, misses := st.hits.Load(), st.staleHits.Load(), st.misses.Load()
	total := hits + stale + misses
	domains, _ := p.srv.deps.DB.ListFPDomains()
	if total == 0 && st.prefetched.Load() == 0 {
		// Nothing moved: still summarise when a round is
		// active or paused — that is exactly the frozen
		// queue the summary exists to explain.
		interesting := false
		for _, dom := range domains {
			if dom.State == "off" {
				continue
			}
			if pst, err := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID); err == nil &&
				pst != nil && (pst.Active || pst.PauseReason != "") {
				interesting = true
			}
			if p.srv.feedBackingOff(dom.MountID) {
				interesting = true
			}
		}
		if !interesting {
			return
		}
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
	queuedBy := map[string]int{}
	for _, q := range p.queue {
		queuedBy[q.domainID]++
	}
	p.mu.Unlock()
	log.Printf("[fp-cache-summary] enum=%d hit=%d stale=%d miss=%d hitRate=%.1f%% avgEnum=%s prefetched=%d queued=%d",
		total, hits, stale, misses, hitRate, avg.Round(time.Millisecond),
		st.prefetched.Load(), queued)
	// Per-drive progress + pause reason: a frozen queue
	// must say why, in the log as in Settings.
	for _, dom := range domains {
		if dom.State == "off" {
			continue
		}
		pst, err := p.srv.deps.DB.FPPrefetchStateGet(dom.DomainID)
		if err != nil || pst == nil {
			continue
		}
		split, _ := p.srv.deps.DB.FPDirCachePendingSplit(dom.DomainID, time.Now().Add(-DirCacheTTL))
		pause := pst.PauseReason
		if pause == "" && p.srv.feedBackingOff(dom.MountID) {
			// The change feed's own error backoff also
			// holds background jobs (runnableLocked); it
			// has no state-row pause, so name it here.
			pause = "feed_backoff"
		}
		if pause == "" {
			pause = "none"
		}
		if !pst.PauseUntil.IsZero() && time.Now().Before(pst.PauseUntil) {
			pause += " until=" + pst.PauseUntil.Format("15:04:05")
		}
		log.Printf("[fp-cache-summary] mount=%q mode=%s round=%d active=%v calibrating=%v done=%d failed=%d uncached=%d refresh=%d queued=%d pause=%s",
			dom.DisplayName, pst.Mode, pst.Round, pst.Active, pst.Calibrating,
			pst.DoneDirs, pst.FailedDirs, split.Uncached, split.Refresh, queuedBy[dom.DomainID], pause)
	}
}

// --- power state ---

var (
	powerMu     sync.Mutex
	powerCached bool
	powerAt     time.Time
	// onACPowerOverride is a test hook (nil = real probe).
	onACPowerOverride *bool
)

// onACPower reports whether the Mac is on mains power
// (pmset, cached a minute). Non-macOS and probe failures
// count as AC so development and the helper never stall
// prefetch on a guess.
func onACPower() bool {
	if onACPowerOverride != nil {
		return *onACPowerOverride
	}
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
