// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/version"
)

// menubar.go — the native menu bar's whole data surface,
// aggregated for GET /api/menu-status. One struct, human
// names only: the menu shows drive/task names, never
// internal IDs as display text (IDs ride along only so
// actions can address the right job/mount).
//
// Honesty rules, same as the sync page:
//   - An Agent job whose Agent cannot be reached inside
//     the pull timeout reports running=false and
//     phase="unavailable" — the last observed state is
//     never dressed up as live.
//   - Speeds are the sum of what is actually moving now
//     (running sync jobs' split rates + running manual
//     transfers), not an average over history.
//
// Latency rules (2026-12-27 audit): one aggregation is
// bounded end to end (menuBarTotalTimeout), the FP broker
// wait inside it is short (menuBarFPTimeout) and
// cancellable, concurrent pulls merge into one
// (singleflight), and a completed pull is reused for
// menuBarCacheTTL so the shell's periodic badge poll plus
// a menu open cannot stack full aggregations. A pull cut
// short by cancellation/timeout is never cached. The
// badge poll itself should use the light shape
// (MenuBarStatusLight), which touches neither Agents nor
// the FP broker nor the 图床 history.

// menuBarProgressTimeout bounds the Agent round-trips in
// one menu pull. The menu must open promptly; an Agent
// that cannot answer inside this window reads as
// unavailable for this open, and the next open retries.
const menuBarProgressTimeout = 3 * time.Second

// menuBarTotalTimeout bounds one whole aggregation,
// whatever its parts do.
const menuBarTotalTimeout = 4 * time.Second

// menuBarFPTimeout bounds the FP system-domain query
// (shell broker) inside one pull; on expiry mount
// registration reads "unknown", never confirmed-on.
const menuBarFPTimeout = 800 * time.Millisecond

// menuBarCacheTTL is how long a completed aggregation is
// reused. Short enough that the menu never shows visibly
// stale state, long enough to absorb a badge poll landing
// on top of a menu open. Menu actions and settings saves
// invalidate it immediately.
const menuBarCacheTTL = 2 * time.Second

// menuBarPauseTimeout bounds one job's pause round-trip in
// PauseAllSyncJobs.
const menuBarPauseTimeout = 5 * time.Second

// menuBarDefaultImageHostFolder mirrors the 图床 page's
// DEFAULT_FOLDER (frontend/src/pages/ImageHost.tsx): the
// folder a mount's uploads land in when the user never
// picked one for it. A remembered empty folder is a real
// choice (the mount root), not "never picked".
const menuBarDefaultImageHostFolder = "ZyDrive图床"

// menuBarRecentImageLimit is how many recent 图床 links
// the menu offers for re-copying.
const menuBarRecentImageLimit = 5

// MenuBarStatus is everything the menu renders, in one
// pull. Slices are always non-nil ([] in JSON, never
// null) so the shell needs no null checks.
// UnavailableJobs counts jobs whose live state could not
// be fetched (phase "unavailable"); FailedJobs counts
// jobs whose most recent finished run failed (see
// computeMenuBarStatus for the exact rule) and that are
// not running now. Together with RunningJobs and
// ActiveTransfers they let the shell tell "all idle and
// fine" apart from "something needs attention" without
// re-deriving it from the job list.
type MenuBarStatus struct {
	Version         string         `json:"version"`
	Header          MenuBarHeader  `json:"header"`
	RunningJobs     []MenuBarJob   `json:"runningJobs"`
	UploadBps       int64          `json:"uploadBps"`
	DownloadBps     int64          `json:"downloadBps"`
	MountedCount    int            `json:"mountedCount"`
	Mounts          []MenuBarMount `json:"mounts"`
	ExpiredMounts   []MenuBarMount `json:"expiredMounts"`
	LastSyncAt      string         `json:"lastSyncAt"`
	ActiveTransfers int            `json:"activeTransfers"`
	UnavailableJobs int            `json:"unavailableJobs"`
	FailedJobs      int            `json:"failedJobs"`
	// Classified counts behind Header (menubar_header.go
	// state table). PausableJobs is the 暂停全部 enablement
	// count; the transfer counts partition the unsettled
	// manual queue so the queue row never claims 空 over
	// paused/failed entries.
	WaitingConfirmJobs   int                  `json:"waitingConfirmJobs"`
	PausedJobs           int                  `json:"pausedJobs"`
	PausableJobs         int                  `json:"pausableJobs"`
	AgentMissingJobs     int                  `json:"agentMissingJobs"`
	NeverRanJobs         int                  `json:"neverRanJobs"`
	CancelledJobs        int                  `json:"cancelledJobs"`
	InterruptedJobs      int                  `json:"interruptedJobs"`
	RunningTransfers     int                  `json:"runningTransfers"`
	QueuedTransfers      int                  `json:"queuedTransfers"`
	PausedTransfers      int                  `json:"pausedTransfers"`
	FailedTransfers      int                  `json:"failedTransfers"`
	InterruptedTransfers int                  `json:"interruptedTransfers"`
	MountErrorCount      int                  `json:"mountErrorCount"`
	MountUnknownCount    int                  `json:"mountUnknownCount"`
	MountPendingCount    int                  `json:"mountPendingCount"`
	Jobs                 []MenuBarJob         `json:"jobs"`
	ImageHost            MenuBarImageHost     `json:"imageHost"`
	RecentImages         []MenuBarRecentImage `json:"recentImages"`
}

// MenuBarStatusLight is the badge-poll shape
// (GET /api/menu-status?light=1): just the version and
// the auth-expired drives. It reads loaded mounts only —
// no Agent pull, no FP broker, no 图床 history — so a
// periodic poll stays cheap and can never hang on a slow
// Agent or broker. ExpiredMounts entries carry
// FPState "" (not queried) and FPEnabled false.
type MenuBarStatusLight struct {
	Version       string         `json:"version"`
	ExpiredMounts []MenuBarMount `json:"expiredMounts"`
}

// MenuBarJob is one sync job as the menu shows it.
// Percent is -1 when unknown (scanning, or no totals
// yet); 100 only for a finished-done phase. Phase is
// the JobProgress phase (scanning / comparing /
// waiting-confirm / transferring / done / failed /
// cancelled / interrupted), "running" for a live run
// from an older Agent that reports no phase,
// "unavailable" when the Agent could not be reached,
// and "" for a job that is not running and has no
// recorded phase. LastSuccessAt / LastRunAt are RFC3339
// UTC, "" when never.
type MenuBarJob struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Percent int    `json:"percent"`
	Paused  bool   `json:"paused"`
	Running bool   `json:"running"`
	RunOn   string `json:"runOn"`
	// State is the job's one classified state from the
	// header table (waiting-confirm / running / paused /
	// agent-missing / unavailable / failed / interrupted /
	// cancelled / never-ran / succeeded); CanRun is the
	// menu's 立即运行 availability from the same table —
	// false while running, waiting, unavailable or when
	// the job's Agent is gone.
	State         string `json:"state"`
	CanRun        bool   `json:"canRun"`
	LastSuccessAt string `json:"lastSuccessAt"`
	LastRunAt     string `json:"lastRunAt"`
}

// MenuBarMount is one known drive: loaded, or persisted
// but still loading at startup (Loading — the Finder
// submenu shows it as a 加载中 placeholder instead of
// dropping it while the header counts it unknown).
// FPEnabled/FPState come from the FP status rows (state:
// off / loading / enabling / on / on_readonly /
// system_disabled / auth_expired / daemon_offline /
// error / unknown — "unknown" when the system-domain
// query did not answer inside the menu's short timeout;
// "" in the light shape, which does not query FP at
// all). FPEnabled mirrors the Settings switch (on only
// for registered/enabling states), so an error /
// daemon_offline domain reads FPEnabled=false even
// though the user turned mounting on and it failed;
// FPListed is the Finder-submenu membership instead: a
// domain row exists in any non-off state, so error and
// daemon_offline drives stay listed (named, with their
// state) instead of vanishing from the submenu while
// the header reports a mount error.
type MenuBarMount struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Provider          string `json:"provider"`
	AuthExpired       bool   `json:"authExpired"`
	Loading           bool   `json:"loading"`
	FPEnabled         bool   `json:"fpEnabled"`
	FPListed          bool   `json:"fpListed"`
	FPState           string `json:"fpState"`
	SupportsImageHost bool   `json:"supportsImageHost"`
}

// MenuBarImageHost is the configured 图床 target from
// Settings. Configured is true only when MountID names
// a loaded mount that supports image hosting; a stale
// MountID (mount deleted, or no longer supports it)
// keeps MountID/Folder so the frontend can migrate or
// re-pick, with Configured=false and MountName "" when
// the mount is gone (MountName is the drive's real name
// when it exists but does not support image hosting).
// Folder is the remembered folder for the mount — ""
// means the user picked the mount root — and falls back
// to menuBarDefaultImageHostFolder only when no folder
// was ever remembered for it.
type MenuBarImageHost struct {
	Configured bool   `json:"configured"`
	MountID    string `json:"mountId"`
	MountName  string `json:"mountName"`
	Folder     string `json:"folder"`
	// Status distinguishes the not-configured reasons the
	// shell must word differently: "ready" (picked target
	// loaded and healthy), "default" (never picked — the
	// first healthy supported drive, the same default the
	// 图床 page shows, resolved here so ⌃⌥U works before
	// any pick), "pending" (target/default drive exists
	// but is still loading at startup — not deleted),
	// "expired" (target drive's auth has expired — named
	// in MountName, re-auth instead of uploading into a
	// dead token and surfacing a provider error),
	// "needs_domain" (S3/R2 target without a public
	// domain — cannot mint a link; the default pick
	// skips such drives for a usable one),
	// "missing" (remembered drive deleted or no longer
	// supports image hosting — re-pick, never silently
	// switch), "none" (no supported drive at all).
	Status string `json:"status"`
}

// MenuBarRecentImage is one recent 图床 link, ready to
// copy. Markdown is the same escaping the 图床 page's
// formats() produces for its MD图 entry.
type MenuBarRecentImage struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Markdown  string `json:"markdown"`
	CreatedAt string `json:"createdAt"`
}

// menuStatusCall is one in-flight aggregation that
// concurrent MenuBarStatus callers join. result/cacheable
// are written before done is closed. retry tells joiners
// the leader's own ctx was cancelled (its result is a
// cut-short shell) so one of them should re-lead instead
// of accepting it; a total-timeout result is accepted by
// everyone but not cached.
type menuStatusCall struct {
	done      chan struct{}
	result    MenuBarStatus
	cacheable bool
	retry     bool
	// gen is the invalidation generation the aggregation
	// started in; a later generation means an action
	// (pause-all, run-job, settings save) landed while it
	// was pulling, so its result is pre-action state.
	gen uint64
}

func emptyMenuBarStatus() MenuBarStatus {
	return MenuBarStatus{
		Version:       version.AppVersion,
		RunningJobs:   []MenuBarJob{},
		Mounts:        []MenuBarMount{},
		ExpiredMounts: []MenuBarMount{},
		Jobs:          []MenuBarJob{},
		RecentImages:  []MenuBarRecentImage{},
	}
}

// cloneMenuBarStatus copies the slices so a cached /
// shared result can never be mutated through a returned
// one.
func cloneMenuBarStatus(st MenuBarStatus) MenuBarStatus {
	st.RunningJobs = append([]MenuBarJob{}, st.RunningJobs...)
	st.Mounts = append([]MenuBarMount{}, st.Mounts...)
	st.ExpiredMounts = append([]MenuBarMount{}, st.ExpiredMounts...)
	st.Jobs = append([]MenuBarJob{}, st.Jobs...)
	st.RecentImages = append([]MenuBarRecentImage{}, st.RecentImages...)
	return st
}

// invalidateMenuStatusCache drops the cached aggregation
// (menu actions, settings saves): the next pull recomputes
// instead of showing pre-action state for the TTL.
func (a *App) invalidateMenuStatusCache() {
	a.menuStatusMu.Lock()
	a.menuStatusCachedAt = time.Time{}
	a.menuStatusGen++
	a.menuStatusMu.Unlock()
}

// MenuBarStatus aggregates the menu's data. It never
// errors: a source that fails (Agent unreachable, image
// history unreadable) degrades to its honest empty /
// unavailable shape instead of blanking the whole menu.
// Concurrent calls merge into one aggregation and a
// completed one is reused for menuBarCacheTTL; ctx
// cancellation abandons the wait (and, for the leader,
// the aggregation's Agent/FP waits) without poisoning
// the cache.
func (a *App) MenuBarStatus(ctx context.Context) MenuBarStatus {
	for {
		a.menuStatusMu.Lock()
		if !a.menuStatusCachedAt.IsZero() &&
			time.Since(a.menuStatusCachedAt) < menuBarCacheTTL {
			st := cloneMenuBarStatus(a.menuStatusCache)
			a.menuStatusMu.Unlock()
			return st
		}
		if call := a.menuStatusInflight; call != nil {
			stale := call.gen != a.menuStatusGen
			a.menuStatusMu.Unlock()
			select {
			case <-call.done:
				if (call.retry || stale) && ctx.Err() == nil {
					// Leader was cancelled, or an action
					// invalidated mid-pull: its result is
					// pre-action state — re-lead instead of
					// showing it (暂停全部后重开菜单仍显示
					// 运行中 was exactly this).
					continue
				}
				return cloneMenuBarStatus(call.result)
			case <-ctx.Done():
				return emptyMenuBarStatus()
			}
		}
		call := &menuStatusCall{done: make(chan struct{}), gen: a.menuStatusGen}
		a.menuStatusInflight = call
		a.menuStatusMu.Unlock()

		result, cacheable := func() (result MenuBarStatus, cacheable bool) {
			// A panic in one aggregation must not wedge the
			// singleflight slot (every later pull would join
			// a dead call) or kill the menu request.
			defer func() {
				if r := recover(); r != nil {
					log.Printf("menubar: status aggregation panic: %v", r)
					result, cacheable = emptyMenuBarStatus(), false
				}
			}()
			return a.computeMenuBarStatus(ctx)
		}()

		a.menuStatusMu.Lock()
		if cacheable && call.gen == a.menuStatusGen {
			a.menuStatusCache = cloneMenuBarStatus(result)
			a.menuStatusCachedAt = time.Now()
		}
		if a.menuStatusInflight == call {
			a.menuStatusInflight = nil
		}
		call.result = result
		call.cacheable = cacheable
		call.retry = ctx.Err() != nil
		close(call.done)
		a.menuStatusMu.Unlock()
		return cloneMenuBarStatus(result)
	}
}

// computeMenuBarStatus is one aggregation, bounded by
// menuBarTotalTimeout. cacheable is false when the bound
// (or the caller's ctx) cut it short: a degraded shell
// must not be replayed from cache.
func (a *App) computeMenuBarStatus(ctx context.Context) (MenuBarStatus, bool) {
	ctx, cancel := context.WithTimeout(ctx, menuBarTotalTimeout)
	defer cancel()
	st := emptyMenuBarStatus()

	// --- Jobs + progress (local truth + Agent pulls) ---
	jobs := a.ListSyncJobs()
	progressCtx, progressCancel := context.WithTimeout(ctx, menuBarProgressTimeout)
	progress, _ := a.ListJobProgress(progressCtx)
	progressCancel()
	progressByID := make(map[string]int, len(progress))
	for i, p := range progress {
		progressByID[p.JobID] = i
	}
	var lastSync *time.Time
	var counts menuCounts
	counts.jobs = len(jobs)
	for _, job := range jobs {
		mj := MenuBarJob{
			ID: job.ID, Name: job.Name, Percent: -1,
			RunOn: string(job.RunOn),
		}
		lastRun, lastSuccess, lastRunOK := job.LastRunAt, job.LastSuccessAt, job.LastRunOK
		unavailable := false
		if i, ok := progressByID[job.ID]; ok {
			p := progress[i]
			// The executor's stamps win over the desktop
			// job row (an Agent run finishes over there;
			// ListJobProgress already corrected the row,
			// but prefer the live values when present).
			if p.LastRunAt != nil {
				lastRun, lastRunOK = p.LastRunAt, p.LastRunOK
			}
			if p.LastSuccessAt != nil {
				lastSuccess = p.LastSuccessAt
			}
			if p.Unavailable {
				// Never present the stale copy as live:
				// not running, no percent, no speed, and
				// the phase says why.
				unavailable = true
				mj.Phase = "unavailable"
			} else {
				mj.Running = p.Running
				mj.Paused = p.Running && p.Paused
				mj.Phase = p.Phase
				if mj.Running && mj.Phase == "" {
					mj.Phase = "running"
				}
				mj.Percent = menuBarPercent(p.Done, p.Total, p.BytesDone, p.TotalBytes, p.Phase)
				if p.Running {
					st.DownloadBps += p.DownloadBps
					st.UploadBps += p.UploadBps
				}
			}
		}
		// Classify into exactly one state from the header
		// table (menubar_header.go). Unavailable splits
		// into agent-missing (the job's Agent was deleted /
		// never picked — a known configuration problem)
		// vs unavailable proper (Agent exists, unreachable
		// — state unknown). Failed means the most recent
		// finished run failed and nothing is running now:
		// phase "failed" when the executor reports it, else
		// the run stamps. A known cancelled/interrupted/
		// done phase is not a failure even though its stamp
		// is not-OK; no last run at all means never ran.
		agentMissing := false
		if unavailable && job.RunOn != domain.RunOnLocal {
			if ag, err := a.AgentForJob(job); err != nil || ag == nil {
				agentMissing = true
			}
		}
		switch {
		case agentMissing:
			mj.State = "agent-missing"
			counts.agentMissing++
		case unavailable:
			mj.State = "unavailable"
			counts.unavailable++
		case mj.Running && mj.Phase == "waiting-confirm":
			mj.State = "waiting-confirm"
			counts.waitingConfirm++
		case mj.Running && mj.Paused:
			mj.State = "paused"
			counts.pausedJobs++
		case mj.Running:
			mj.State = "running"
			counts.running++
		case mj.Phase == "failed" ||
			(lastRun != nil && !lastRunOK &&
				mj.Phase != "cancelled" && mj.Phase != "interrupted" && mj.Phase != "done"):
			mj.State = "failed"
			counts.failedJobs++
		case mj.Phase == "interrupted":
			mj.State = "interrupted"
			counts.interrupted++
		case mj.Phase == "cancelled":
			mj.State = "cancelled"
			counts.cancelled++
		case lastRun == nil && lastSuccess == nil && mj.Phase != "done":
			mj.State = "never-ran"
			counts.neverRan++
		default:
			mj.State = "succeeded"
			counts.succeeded++
		}
		switch mj.State {
		case "succeeded", "failed", "interrupted", "cancelled", "never-ran":
			mj.CanRun = true
		}
		mj.LastRunAt = menuBarStamp(lastRun)
		mj.LastSuccessAt = menuBarStamp(lastSuccess)
		if lastSuccess != nil && (lastSync == nil || lastSuccess.After(*lastSync)) {
			t := *lastSuccess
			lastSync = &t
		}
		st.Jobs = append(st.Jobs, mj)
		if mj.Running {
			st.RunningJobs = append(st.RunningJobs, mj)
		}
	}
	st.LastSyncAt = menuBarStamp(lastSync)

	// --- Manual transfers (upload/download/copy queue) ---
	// Sync runs do not ride this queue, so job rates above
	// and transfer rates here never double-count. A copy
	// transfer is one streamed pipe (download+upload at
	// once) with a single SpeedBps that cannot be split
	// honestly; it counts once, as download, so the two
	// menu numbers still sum to real throughput instead
	// of double-counting the pipe.
	if a.Queue != nil {
		for _, t := range a.Queue.List() {
			switch t.Status {
			case domain.TransferRunning:
				counts.transfersRunning++
				st.ActiveTransfers++
				switch t.Kind {
				case domain.TransferUpload:
					st.UploadBps += t.SpeedBps
				default: // download and copy (see above)
					st.DownloadBps += t.SpeedBps
				}
			case domain.TransferQueued:
				counts.transfersQueued++
				st.ActiveTransfers++
			case domain.TransferPaused:
				counts.transfersPaused++
			case domain.TransferFailed:
				counts.transfersFailed++
			case domain.TransferInterrupted:
				counts.transfersInterrupted++
			}
			// Completed / cancelled are settled: counted
			// nowhere, they block no idle claim.
		}
	}

	// --- Mounts + Finder-mount state ---
	// MountedCount counts drives actually mounted in
	// Finder right now: FP rows that are enabled AND in
	// state on / on_readonly. system_disabled (registered
	// but not enabled in macOS), auth_expired, enabling
	// and unknown (broker did not answer in time) do not
	// count — the drive is not confirmed usable in Finder.
	// Light FP rows: no directory-cache stats / pending
	// scan / CloudStorage listing, broker wait bounded.
	fpCtx, fpCancel := context.WithTimeout(ctx, menuBarFPTimeout)
	fpByMount := map[string]FPDomainStatus{}
	for _, fp := range a.getFPStatus(fpCtx, true) {
		fpByMount[fp.MountID] = fp
		if fp.Enabled && (fp.State == "on" || fp.State == "on_readonly") {
			st.MountedCount++
		}
	}
	fpCancel()
	// Every known drive, loaded or still loading: a
	// loading drive is listed (Loading, FPState from its
	// domain row) so the Finder submenu can show a 加载中
	// placeholder in step with the header counting it
	// unknown, instead of the drive simply being absent.
	entries := a.menuMountUniverse()
	for _, e := range entries {
		m := e.mount
		mm := MenuBarMount{
			ID: m.ID, Name: m.DisplayName, Provider: string(m.Provider),
			AuthExpired:       m.Status == domain.MountAuthExpired,
			Loading:           !e.loaded,
			FPState:           "off",
			SupportsImageHost: m.Caps.SupportsImageHost,
		}
		if fp, ok := fpByMount[m.ID]; ok {
			mm.FPEnabled = fp.Enabled
			mm.FPState = fp.State
			// Finder-submenu membership: a domain row in
			// any non-off state. The loading state word
			// alone is not membership (every loading
			// drive reports it, domain or not) — the
			// domain ID is. FPEnabled stays the switch
			// position, which is false for error /
			// daemon_offline; keying the submenu off it
			// made exactly those drives disappear.
			mm.FPListed = fp.DomainID != "" && fp.State != "off" ||
				fp.Enabled && fp.State != "off"
		}
		st.Mounts = append(st.Mounts, mm)
		if e.loaded && (mm.AuthExpired || mm.FPState == "auth_expired") {
			st.ExpiredMounts = append(st.ExpiredMounts, mm)
		}
		// One mount state per drive for the header table.
		// A drive still loading is unknown, not absent and
		// not yet expired/error whatever its persisted row
		// last said: it blocks any idle claim and keeps
		// the aggregation out of the cache until it lands.
		switch {
		case !e.loaded:
			counts.mountsUnknown++
		case mm.AuthExpired || mm.FPState == "auth_expired":
			counts.mountsExpired++
			if counts.firstExpiredName == "" {
				counts.firstExpiredName = m.DisplayName
			}
		case m.Status == domain.MountError || m.Status == domain.MountOffline ||
			mm.FPState == "error" || mm.FPState == "daemon_offline":
			counts.mountsError++
		case mm.FPState == "unknown":
			counts.mountsUnknown++
		case mm.FPState == "system_disabled" || mm.FPState == "enabling" ||
			mm.FPState == "loading":
			counts.mountsPending++
		}
	}
	counts.mounted = st.MountedCount

	// --- 图床 target + recent links ---
	settings, _ := a.GetSettings()
	st.ImageHost = resolveMenuBarImageHost(settings, entries)
	st.RecentImages = a.menuBarRecentImages(time.Now())

	// --- Header + classified counts (one table) ---
	st.Header = computeMenuHeader(counts, st.UploadBps, st.DownloadBps, lastSync, time.Now())
	st.UnavailableJobs = counts.unavailable
	st.FailedJobs = counts.failedJobs
	st.WaitingConfirmJobs = counts.waitingConfirm
	st.PausedJobs = counts.pausedJobs
	st.PausableJobs = counts.pausable()
	st.AgentMissingJobs = counts.agentMissing
	st.NeverRanJobs = counts.neverRan
	st.CancelledJobs = counts.cancelled
	st.InterruptedJobs = counts.interrupted
	st.RunningTransfers = counts.transfersRunning
	st.QueuedTransfers = counts.transfersQueued
	st.PausedTransfers = counts.transfersPaused
	st.FailedTransfers = counts.transfersFailed
	st.InterruptedTransfers = counts.transfersInterrupted
	st.MountErrorCount = counts.mountsError
	st.MountUnknownCount = counts.mountsUnknown
	st.MountPendingCount = counts.mountsPending
	// Cacheable only when every source was actually read:
	// a degraded pull (unavailable jobs, unknown mounts,
	// 图床 target still loading) or a cut-short one must
	// not be replayed for the TTL as if authoritative —
	// closing and reopening the menu re-pulls instead of
	// showing the same wrong header.
	cacheable := ctx.Err() == nil && !counts.degraded() &&
		st.ImageHost.Status != "pending"
	return st, cacheable
}

// menuMountEntry is one known drive: loaded in memory, or
// persisted in the DB but still loading at startup.
type menuMountEntry struct {
	mount  *domain.Mount
	loaded bool
}

// menuMountUniverse lists every known drive in persisted
// (sidebar) order, loaded version winning, plus any
// loaded-only drives after. Existence questions (图床
// target deleted? default target?) answer from this list,
// so "still loading" is never misread as "deleted" — the
// DB row is proof the drive exists before it loads.
func (a *App) menuMountUniverse() []menuMountEntry {
	loaded := a.ListMounts()
	loadedByID := make(map[string]*domain.Mount, len(loaded))
	for _, m := range loaded {
		loadedByID[m.ID] = m
	}
	var out []menuMountEntry
	seen := map[string]bool{}
	if a.DB != nil {
		if persisted, err := a.DB.ListMounts(); err == nil {
			for _, pm := range persisted {
				seen[pm.Mount.ID] = true
				if m, ok := loadedByID[pm.Mount.ID]; ok {
					out = append(out, menuMountEntry{m, true})
				} else {
					out = append(out, menuMountEntry{pm.Mount, false})
				}
			}
		}
	}
	for _, m := range loaded {
		if !seen[m.ID] {
			out = append(out, menuMountEntry{m, true})
		}
	}
	return out
}

// MenuBarStatusLight is the badge poll: auth-expired
// drives from the loaded mounts only. No Agent pull, no
// FP broker, no 图床 history, no cache/singleflight —
// it is already just a memory scan.
func (a *App) MenuBarStatusLight() MenuBarStatusLight {
	st := MenuBarStatusLight{
		Version:       version.AppVersion,
		ExpiredMounts: []MenuBarMount{},
	}
	for _, m := range a.ListMounts() {
		if m.Status != domain.MountAuthExpired {
			continue
		}
		st.ExpiredMounts = append(st.ExpiredMounts, MenuBarMount{
			ID: m.ID, Name: m.DisplayName, Provider: string(m.Provider),
			AuthExpired: true, SupportsImageHost: m.Caps.SupportsImageHost,
		})
	}
	return st
}

// MenuBarImageHostTarget is just the configured 图床
// target (GET /api/menu-image-host), for the clipboard
// upload path: settings + loaded mounts only, no full
// aggregation to wait behind.
func (a *App) MenuBarImageHostTarget() MenuBarImageHost {
	settings, _ := a.GetSettings()
	return a.menuBarImageHost(settings)
}

func (a *App) menuBarImageHost(settings Settings) MenuBarImageHost {
	return resolveMenuBarImageHost(settings, a.menuMountUniverse())
}

// menuBarPercent derives a 0–100 percent, preferring
// item counts and falling back to bytes. -1 = unknown
// (no totals yet — scanning/comparing, or idle). A done
// phase is 100 even when its totals were never filled.
func menuBarPercent(done, total int, bytesDone, totalBytes int64, phase string) int {
	if phase == "done" {
		return 100
	}
	pct := -1
	switch {
	case total > 0:
		pct = done * 100 / total
	case totalBytes > 0:
		pct = int(bytesDone * 100 / totalBytes)
	}
	if pct > 100 {
		pct = 100
	}
	if pct < -1 {
		pct = -1
	}
	return pct
}

// menuBarStamp formats a run stamp as RFC3339 UTC, ""
// for nil/zero.
func menuBarStamp(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// resolveMenuBarImageHost resolves the Settings 图床
// target against every known drive (loaded + still
// loading; see MenuBarImageHost.Status). A remembered
// folder of "" is the mount root the user picked — key
// presence decides, not non-emptiness.
//
// Never picked (MountID "") falls back to the first
// healthy supported drive — the same default the 图床
// page shows (resolveImageHostMount 'default'), resolved
// core-side so ⌃⌥U works before the user ever opens the
// page or picks a drive; the page persists that default
// on entry, so both sides converge. "Healthy" matters:
// pinning the default to the first supported drive even
// when its auth has expired made every ⌃⌥U fail while a
// working drive sat right there. A remembered drive
// that is gone is "missing", never a silent switch to
// the default; a remembered drive whose auth expired is
// "expired" (named, not configured), so the shell can
// say 重新授权 instead of uploading into a dead token.
// A target (picked or default) that exists but has not
// finished loading is "pending", never "missing" — the
// just-started ⌃⌥U misreport this fixes.
// imageHostNeedsDomain: an S3/R2 drive without a public
// domain cannot mint a direct link (the upload preflight
// refuses), so it is proven unusable as a 图床 target
// until the user fills the domain in the mount edit.
func imageHostNeedsDomain(m *domain.Mount) bool {
	return m.Provider == domain.ProviderS3 &&
		strings.TrimSpace(m.PublicDomain) == ""
}

func resolveMenuBarImageHost(settings Settings, entries []menuMountEntry) MenuBarImageHost {
	ih := MenuBarImageHost{
		MountID: settings.ImageHostMountID,
		Folder:  menuBarDefaultImageHostFolder,
		Status:  "none",
	}
	folderFor := func(mountID string) string {
		if folder, ok := settings.ImageHostFolders[mountID]; ok {
			return folder
		}
		return menuBarDefaultImageHostFolder
	}
	if ih.MountID != "" {
		ih.Folder = folderFor(ih.MountID)
		for _, e := range entries {
			if e.mount.ID != ih.MountID {
				continue
			}
			ih.MountName = e.mount.DisplayName
			switch {
			case !e.mount.Caps.SupportsImageHost:
				ih.Status = "missing"
			case !e.loaded:
				ih.Status = "pending"
			case e.mount.Status == domain.MountAuthExpired:
				ih.Status = "expired"
			case imageHostNeedsDomain(e.mount):
				ih.Status = "needs_domain"
			default:
				ih.Status = "ready"
				ih.Configured = true
			}
			return ih
		}
		ih.Status = "missing"
		return ih
	}
	// Default pick in list order, skipping only drives
	// proven unusable (loaded + auth expired, or S3/R2
	// without a public domain): the first
	// supported drive that is still loading decides
	// "pending" even if a later drive is already loaded
	// and healthy — otherwise the never-picked target
	// would depend on which drive happened to finish
	// loading first, and ⌃⌥U at different startup
	// moments would scatter images across drives. An
	// expired drive is remembered (named so the shell
	// can point at re-auth; never configured) but a
	// later healthy or still-loading drive beats it.
	var unusable *menuMountEntry
	unusableStatus := ""
	for i := range entries {
		e := &entries[i]
		if !e.mount.Caps.SupportsImageHost {
			continue
		}
		switch {
		case !e.loaded:
			ih.MountID = e.mount.ID
			ih.MountName = e.mount.DisplayName
			ih.Folder = folderFor(e.mount.ID)
			ih.Status = "pending"
			return ih
		case e.mount.Status == domain.MountAuthExpired:
			if unusable == nil {
				unusable, unusableStatus = e, "expired"
			}
		case imageHostNeedsDomain(e.mount):
			if unusable == nil {
				unusable, unusableStatus = e, "needs_domain"
			}
		default:
			ih.MountID = e.mount.ID
			ih.MountName = e.mount.DisplayName
			ih.Folder = folderFor(e.mount.ID)
			ih.Status = "default"
			ih.Configured = true
			return ih
		}
	}
	if unusable != nil {
		ih.MountID = unusable.mount.ID
		ih.MountName = unusable.mount.DisplayName
		ih.Folder = folderFor(unusable.mount.ID)
		ih.Status = unusableStatus
		return ih
	}
	// No supported drive known. If drives are still
	// loading, one of them may support it — pending, not
	// a definitive "none".
	for _, e := range entries {
		if !e.loaded {
			ih.Status = "pending"
			return ih
		}
	}
	return ih
}

// menuBarRecentImages returns the newest 图床 links that
// are still live (not revoked, not past their expiry),
// capped at menuBarRecentImageLimit by a SQL LIMIT query
// — the whole history is never loaded for five rows. A
// history read failure yields an empty list, never a
// broken menu.
func (a *App) menuBarRecentImages(now time.Time) []MenuBarRecentImage {
	out := []MenuBarRecentImage{}
	if a.DB == nil {
		return out
	}
	records, err := a.DB.ListRecentLiveImageHostLinks(menuBarRecentImageLimit, now)
	if err != nil {
		log.Printf("menubar: recent image host links: %v", err)
		return out
	}
	for _, rec := range records {
		// SQL already filtered; re-check defensively so a
		// malformed stored expiry can never leak a dead
		// link into the menu.
		if rec.Revoked || rec.DirectURL == "" {
			continue
		}
		if !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now) {
			continue
		}
		out = append(out, MenuBarRecentImage{
			Name:      rec.Name,
			URL:       rec.DirectURL,
			Markdown:  menuBarMarkdown(rec.Name, rec.DirectURL),
			CreatedAt: rec.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out
}

// menuBarMarkdown builds ![name](url) with the 图床
// page's formats() escaping: backslash-escape \, [ and
// ] in the alt text, percent-encode ( and ) in the URL
// so neither can close the Markdown wrapper early.
func menuBarMarkdown(name, url string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '\\' || r == '[' || r == ']' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	url = strings.ReplaceAll(url, "(", "%28")
	url = strings.ReplaceAll(url, ")", "%29")
	return "![" + b.String() + "](" + url + ")"
}

// menuAgentName resolves a job's Agent display name for
// human error copy; "" for local jobs and when the Agent
// cannot be resolved (deleted / never picked).
func (a *App) menuAgentName(job *domain.SyncJob) string {
	if job.RunOn == domain.RunOnLocal {
		return ""
	}
	if ag, err := a.AgentForJob(job); err == nil && ag != nil {
		return ag.Name
	}
	return ""
}

// RunSyncJobByID starts one job now, exactly like the
// sync page's 立即同步： a local job runs as a background
// task on this desktop (StartSyncJobAsync, delete gate
// pauses inside the task for confirmation), an Agent job
// is pushed and triggered on its Agent (the push
// health-checks the Agent first, so an unreachable Agent
// fails here, before anything is claimed started).
// Errors are human copy naming the job (and its Agent) —
// never a job ID, Agent address, or raw network error;
// the raw error goes to the log.
func (a *App) RunSyncJobByID(ctx context.Context, jobID string) error {
	defer a.invalidateMenuStatusCache()
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return errUnknownJob
	}
	if job.RunOn == domain.RunOnLocal {
		if err := a.StartSyncJobAsync(job, nil, false); err != nil {
			log.Printf("menubar: run job %q (%s): %v", job.Name, job.ID, err)
			if strings.Contains(err.Error(), "已经在运行") {
				return fmt.Errorf("app: 任务「%s」已经在运行了", job.Name)
			}
			return fmt.Errorf("app: 任务「%s」启动不了，请到同步页检查它的设置后重试", job.Name)
		}
		return nil
	}
	ag, err := a.AgentForJob(job)
	if err != nil || ag == nil {
		log.Printf("menubar: run job %q (%s): resolve agent: %v", job.Name, job.ID, err)
		return fmt.Errorf("app: 任务「%s」找不到它所在的 Agent，请到同步页重新选择执行位置", job.Name)
	}
	if err := a.TriggerAgentJob(ctx, jobID); err != nil {
		log.Printf("menubar: run job %q (%s) on agent %q: %v", job.Name, job.ID, ag.Name, err)
		return fmt.Errorf("app: 任务「%s」没能在 Agent「%s」上启动，请确认 Agent 在线，或到同步页查看原因后重试",
			job.Name, ag.Name)
	}
	return nil
}

// PauseAllSyncJobs pauses every job that is known to be
// running right now (local and Agent alike, via
// ControlSyncJob) and returns how many were newly paused
// plus how many jobs' state is unknown (Agent
// unreachable — not attempted, and never counted as
// paused). Jobs already paused are left alone and not
// counted. Any failure or unknown job makes the error
// non-nil with human copy naming the jobs (and Agents)
// involved — never IDs, addresses, or raw network
// errors, which go to the log — while the counts still
// report what actually happened, so the shell cannot
// claim "已暂停全部" over an unknown remainder.
func (a *App) PauseAllSyncJobs(ctx context.Context) (paused, unknown int, err error) {
	defer a.invalidateMenuStatusCache()
	jobs := a.ListSyncJobs()
	jobByID := make(map[string]*domain.SyncJob, len(jobs))
	for _, j := range jobs {
		jobByID[j.ID] = j
	}
	progressCtx, cancel := context.WithTimeout(ctx, menuBarProgressTimeout)
	progress, _ := a.ListJobProgress(progressCtx)
	cancel()

	// Pause round-trips run in parallel (bounded): each
	// Agent job's pause is an independent network call
	// with its own menuBarPauseTimeout, and serialising
	// them made the total grow with the job count until
	// it outlived the shell's request timeout — the menu
	// then reported 核心没响应 for a core that was still
	// working (and did pause the jobs). Parallel, the
	// whole action is bounded by progress pull + one
	// pause timeout however many jobs are running.
	type pauseTarget struct {
		jobID, name, agentName string
	}
	var targets []pauseTarget
	for _, p := range progress {
		if p.Unavailable {
			unknown++
			continue
		}
		if !p.Running || p.Paused || p.Phase == "waiting-confirm" {
			// Already paused, or held at the delete gate:
			// neither is newly pausable (same table as the
			// header's PausableJobs count).
			continue
		}
		// Never the job ID in user copy: a progress row whose
		// job is not in the list (deleted mid-pull) still gets
		// a human name.
		name, agentName := "一个同步任务", ""
		if job := jobByID[p.JobID]; job != nil {
			name, agentName = job.Name, a.menuAgentName(job)
		}
		targets = append(targets, pauseTarget{p.JobID, name, agentName})
	}
	var failures []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, tg := range targets {
		wg.Add(1)
		go func(tg pauseTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			pauseCtx, pauseCancel := context.WithTimeout(ctx, menuBarPauseTimeout)
			pauseErr := a.ControlSyncJob(pauseCtx, tg.jobID, "pause")
			pauseCancel()
			mu.Lock()
			defer mu.Unlock()
			if pauseErr != nil {
				log.Printf("menubar: pause job %q (%s): %v", tg.name, tg.jobID, pauseErr)
				if tg.agentName != "" {
					failures = append(failures,
						fmt.Sprintf("「%s」（Agent「%s」）", tg.name, tg.agentName))
				} else {
					failures = append(failures, fmt.Sprintf("「%s」", tg.name))
				}
				return
			}
			paused++
		}(tg)
	}
	wg.Wait()
	sort.Strings(failures)
	if len(failures) == 0 && unknown == 0 {
		return paused, unknown, nil
	}
	var parts []string
	if paused > 0 {
		parts = append(parts, fmt.Sprintf("已暂停 %d 个任务", paused))
	}
	if len(failures) > 0 {
		parts = append(parts, fmt.Sprintf("有 %d 个任务没能暂停：%s，请稍后重试",
			len(failures), strings.Join(failures, "、")))
	}
	if unknown > 0 {
		parts = append(parts, fmt.Sprintf(
			"有 %d 个任务没能确认是否已暂停（连不上或找不到它所在的 Agent）", unknown))
	}
	return paused, unknown, fmt.Errorf("app: %s", strings.Join(parts, "；"))
}
