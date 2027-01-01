// SPDX-License-Identifier: MPL-2.0
// Package app is the application layer: the only business-orchestration
// entry point. The UI (frontend via the DesktopService RPC), the CLI and the Agent
// all call into App. App only talks to the storage.Provider interface,
// the sync/transfer engines and the cache — it never imports a concrete
// driver package and never contains a vendor name.
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/player"
	"github.com/luckzk/zy-drive/internal/storage"
	syncengine "github.com/luckzk/zy-drive/internal/sync"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// App assembles the whole backend. Entry points (cmd/*) build it and
// hand it to the UI shell, the Agent server or the CLI.
type App struct {
	DB       *cache.DB
	Registry *storage.Registry
	Queue    *transfer.Queue
	Worker   *transfer.Worker
	Agent    *agentapi.Client // nil when no Agent is configured

	mounts map[string]MountHandle
	// mountsMu guards mounts (and mountsLoading): since v0.18.0
	// the startup load runs in the background while RPC
	// handlers serve ListMounts concurrently, so every map access
	// — read or write — goes through it. Mount structs themselves
	// are copy-on-write on the rebuild paths (TestMount,
	// UpdateMountRoot, ...): a rebuild mutates a copy and swaps
	// the handle under the lock, never the shared pointer in
	// place. The two exceptions are UpdateMountGroup / MoveMount /
	// RemoveMount's renumbering, which mutate SortOrder in place
	// while holding the write lock (ListMounts takes the read lock,
	// so no reader can observe a half-renumbered group).
	mountsMu sync.RWMutex
	// mountsLoading reports whether a background LoadMountsAsync
	// is still running (v0.18.0): the frontend polls it while the
	// sidebar fills in mount by mount. Guarded by mountsMu.
	mountsLoading bool
	// mountsLoadDone reports whether a LoadMountsAsync has ever
	// completed (v0.40.0): MountsLoading() stays true until the
	// first load finishes, so "load hasn't started yet" can never
	// be mistaken for "load finished" (the old zero-value false
	// let the frontend's first poll tick stop the chain before
	// any mount was loaded). Guarded by mountsMu.
	mountsLoadDone bool
	// agents is the Agent registry, guarded by agentsMu. The
	// sidebar/dashboard poll it while Settings can add, remove
	// or re-default an Agent on another goroutine; unguarded,
	// that overlap is a Go fatal throw (concurrent map
	// iteration and map write), not a recoverable panic.
	// Stored Agents are never mutated in place — updates
	// replace the map entry with a fresh copy, and readers
	// get copies, so a poll's JSON encoding can never race a
	// field write either.
	agents   map[string]*domain.Agent
	agentsMu sync.RWMutex
	// SyncProgressHook, when set (Agent process only), receives
	// per-file progress from the sync runner: job ID, phase
	// ("start"/"done"), item path and item size (v0.72.35, for
	// the card's current-file line). The desktop leaves it nil
	// — local runs already show their progress in the transfer
	// queue. Guarded by nothing: set once at startup, read only
	// while a run executes.
	SyncProgressHook func(jobID, phase, path string, size int64)
	// SyncBytesHook, when set (Agent process only), receives the
	// bytes read from the source by the sync runner's copy pipe
	// (v0.48.0): job ID and chunk size. Same nil-on-desktop rule
	// as SyncProgressHook.
	SyncBytesHook func(jobID string, n int64)
	// SyncPhaseBytesHook (Agent process only) receives the
	// per-side split of SyncBytesHook's traffic: phase
	// "download" (read from source) / "upload" (consumed by
	// destination), for the panel's split rates + backlog.
	SyncPhaseBytesHook func(jobID, phase string, n int64)
	// SyncPhaseSeedHook (Agent process only) receives resume
	// seed bytes for the split counters (reused spool /
	// server-held bytes), delta-only per item.
	SyncPhaseSeedHook func(jobID string, down, up int64)
	// SyncLogHook, when set (Agent process only, v0.72.35),
	// receives the run log's per-step lines from runJob (item
	// start/result, folder creation) keyed by job ID, so the
	// Agent runner can serve them in its progress. The desktop
	// leaves it nil — local runs log into localProgress instead.
	SyncLogHook func(jobID, text string)
	// SyncResultHook, when set (Agent process only, v0.72.35),
	// receives each finished item's outcome (nil error =
	// success) so the Agent runner can count succeeded/failed
	// and keep the most recent error for the card. The desktop
	// leaves it nil — local runs count into localProgress.
	SyncResultHook func(jobID string, item syncengine.PlanItem, err error)
	// SyncItemBytesHook, when set (Agent process only,
	// v0.72.37), receives per-file moved bytes for the panel's
	// current-file percentage. Desktop nil — localProgress.
	SyncItemBytesHook func(jobID, path string, n int64)
	// SyncSpoolDir, when set (Agent process only, v0.72.67), is
	// where large sync copies stage source files for resumable
	// upload: a subdirectory of the Agent's config dir
	// (<config-dir>/sync-spool, i.e. /var/lib/zy-drive-agent/
	// sync-spool under systemd). The desktop leaves it empty
	// and runJob falls back to the cache-dir default. The Agent
	// must not use that default: its service user's home may
	// not exist at all, so ~/.cache spooling failed per file
	// and resumable upload silently never engaged on the Agent.
	// Set once at startup, like the hooks above.
	SyncSpoolDir string
	// controls holds pause/cancel switches of live runs
	// (v0.72.37, synccontrol.go), keyed by job ID.
	controls  map[string]*jobControl
	controlMu sync.Mutex
	// runningJobs tracks jobs with a run in flight on this
	// process (v0.44.0): the sync page reads it so "立即同步"
	// stays disabled while a run executes even after navigating
	// away and back. Guarded by runningMu.
	runningJobs map[string]bool
	// localProgress tracks live progress of desktop (local) runs
	// (v0.48.0): the sync page's poll reads it so a local run
	// shows the same bytes/speed line as an Agent run. Agent
	// runs never land here — the Agent process reports its own
	// progress. Guarded by runningMu; entries are created when
	// runJob starts and dropped when it ends.
	localProgress map[string]*localLiveProgress
	runningMu     sync.Mutex
	// agentProgressSeen is this desktop session's last
	// successfully fetched progress per Agent job (v0.72.43),
	// memory only — never persisted. It exists solely so an
	// unreachable Agent can be reported honestly: "连不上
	// Agent，以下是上次看到的状态（ObservedAt）", instead of
	// the job silently vanishing from the poll and the panel
	// replaying a stale copy as if it were live. The Agent
	// remains the source of truth; this cache is display-only
	// and dies with the process. Guarded by agentProgressMu.
	agentProgressSeen map[string]agentapi.JobProgress
	agentProgressMu   sync.Mutex
	// menuStatusMu guards the menu-bar aggregate cache +
	// singleflight slot (menubar.go): menuStatusCache is the
	// last completed MenuBarStatus with its completion time
	// (zero = none), menuStatusInflight the in-flight
	// aggregation concurrent callers join instead of each
	// re-pulling Agents / the FP broker. Zero value usable.
	menuStatusMu       sync.Mutex
	menuStatusCache    MenuBarStatus
	menuStatusCachedAt time.Time
	menuStatusInflight *menuStatusCall
	// menuStatusGen bumps on every invalidation (menu
	// actions, settings saves): an aggregation that started
	// before the bump must neither be joined by later
	// callers nor written into the cache when it lands —
	// that is how 暂停全部 used to resurrect "运行中" for
	// the cache TTL.
	menuStatusGen uint64
	// continuous is the desktop's 持续同步 watcher set for
	// local jobs (v0.72.57), created lazily by
	// StartContinuousWatchers. Guarded by continuousMu.
	continuousMu sync.Mutex
	continuous   *ContinuousWatcher
	// secrets encrypts mount credentials at rest (AES-256-GCM, key
	// from the config dir's master.key). Nil until SetSecrets is
	// called at startup; cloud mounts cannot be added without it.
	secrets *auth.SecretsStore
	// loginGet/loginSet are installed by cmd/core and relay to
	// the Swift shell's LaunchAgent management. Nil anywhere
	// else (tests, Agent): Get/SetOpenAtLogin then report
	// honestly that the setting is unavailable in this run mode.
	loginGet func() (bool, error)
	loginSet func(bool) error
	// pickFiles is installed by cmd/core and relays to the
	// Swift shell's NSOpenPanel. Nil anywhere else (tests):
	// PickFiles then reports honestly that the picker is
	// unavailable in this run mode.
	pickFiles func(ctx context.Context) ([]string, error)
	// pickFolders is installed by cmd/core and relays to the
	// Swift shell's folder panel (v0.32.0, folder upload).
	// Nil anywhere else (tests): PickFolders
	// then reports honestly that the picker is unavailable in
	// this run mode, same as PickFiles.
	pickFolders func(ctx context.Context) ([]string, error)
	// quitHook is installed by cmd/core and shuts the core
	// down gracefully (the shell then exits). Nil anywhere
	// else (tests, Agent): ConfirmExit(true) then only sets the flag
	// below and does nothing, instead of pretending to quit.
	quitHook func()
	// exitConfirmed is set by ConfirmExit(true) before the quit
	// hook runs, so the second Quit does not trip OnBeforeQuit
	// again (the shell reads it via ExitConfirmed). Guarded by
	// exitMu; never reset — one confirmed exit per process run.
	exitMu        sync.Mutex
	exitConfirmed bool
	// localProv is the on-demand local-filesystem provider for the
	// "local" pseudo-mount, rooted at "/" so absolute local:// paths
	// resolve. Built lazily; local jobs never leave this machine.
	localProv storage.Provider
	events    *EventBus
	// pproxy serves preview token URLs (v0.9.1): the loopback
	// preview proxy for drivers without a direct URL. Created
	// lazily by previewProxy(); never nil after first use.
	pproxy *previewProxy
	// pcache manages the preview cache (v0.9.1): downloaded copies
	// for "open with system app". Created lazily by
	// previewCacheManager(); never nil after first use.
	pcache *previewCache
	// galleryScan tracks in-flight gallery source scans;
	// galleryThumb is the unified thumbnail service
	// (gallery_thumb.go). Both lazy, guarded by galleryMu.
	galleryMu    sync.Mutex
	galleryScan  *galleryScanState
	galleryThumb *galleryThumbService
	// playerSvc is the built-in player service (v0.60.0):
	// one mpv subprocess per playback session. Built lazily
	// by player(); guarded by playerMu. Desktop-only; the
	// Agent never creates one.
	playerSvc *player.Service
	playerMu  sync.Mutex
	// ploopAddr is the loopback HTTP server for mpv (v0.60.0):
	// the preview proxy served on 127.0.0.1:<ephemeral> so the
	// external mpv process can fetch token URLs (the
	// zydrive-preview:// scheme only exists inside the webview).
	// Started lazily by playbackLoopbackBase(); guarded by
	// ploopMu; lives as long as the App.
	ploopAddr   string
	ploopServer *http.Server
	ploopMu     sync.Mutex
	// extPlayersDetect / extPlayerLaunch are the external-player
	// detection and launch hooks (external_player.go). Nil in
	// production (real detection / real `open`); tests inject
	// fakes so no player process is ever started.
	extPlayersDetect func() []ExternalPlayer
	extPlayerLaunch  func(playerID, target string) error
	// sysOpenJobs dedupes in-flight async "用其他应用打开" /
	// "在 Finder 中显示" downloads (preview_open.go): key is
	// action + mount + ref (+ app path for open-with), value
	// present while the background download runs. Guarded by
	// sysOpenMu.
	sysOpenMu   sync.Mutex
	sysOpenJobs map[string]bool
	// imageHostUploads counts in-flight 图床 uploads (page and
	// shell clipboard alike — both enter through
	// DesktopService.ImageHostUpload), for the exit summary:
	// quitting mid-upload kills it with no link to show.
	imageHostUploads atomic.Int64
	// openWithAppFn / revealInFinderFn are the OS-open hooks
	// for the async open-with path. Nil in production; tests
	// inject fakes.
	openWithAppFn    func(path, appPath string) error
	revealInFinderFn func(path string) error
	// openWithAppsHook asks the Swift shell (LaunchServices)
	// which apps can open a file name (open_with.go). Nil
	// without the shell: the list degrades to the OS default.
	openWithAppsHook func(ctx context.Context, fileName string) ([]OpenWithApp, error)
	// fp is the File Provider runtime (v0.73.0): fpapi server
	// + change feed, built lazily by fpRuntime(). Guarded by
	// fpMu. With the resident helper (2026-12-18) the runtime
	// normally lives in the helper process: fpExternal marks
	// "helper owns it, desktop must not start its own";
	// fpHelperProc marks "this process IS the helper".
	// configDir is set by the entry points (SetConfigDir).
	fp           *fpRuntime
	fpDomainHook func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error)
	fpMu         sync.Mutex
	fpExternal   bool
	fpHelperProc bool
	configDir    string
	// transferLimiter is the single shared rate limiter for the
	// whole app (Settings speed limit is a global cap, not
	// per-transfer: 4 transfers at 1 MB/s each would otherwise
	// total 4 MB/s). Created once by ApplyTransferSettings and
	// re-rated live on every settings save.
	transferLimiter *transfer.Limiter
	// uploadParentMu guards uploadParentInflight: concurrent
	// uploads into the same not-yet-existing folder share one
	// Mkdir instead of one round-trip per file (a dropped
	// folder of small files used to pay a Mkdir each). Only
	// in-flight calls are shared — nothing is cached after
	// completion, so a folder deleted between batches is
	// recreated by the next batch as before.
	uploadParentMu       sync.Mutex
	uploadParentInflight map[string]*uploadParentCall
	// searchIndexEnabled gates the local search index population
	// from sync scans (v0.21.0, §21): only the desktop sets it
	// (cmd/core/main.go) — the Agent runs the same PreviewJob
	// code but must not build a search index on the server, and
	// the CLI never scans. Default false.
	searchIndexEnabled bool
	// searchMu guards the cross-mount search state below: the
	// per-mount in-flight map, the session 429 set and the
	// global live-search semaphore (v0.21.0, §21).
	searchMu sync.Mutex
	// searchInflight tracks one live query per mount: a second
	// SearchAll for the same mount+query joins the running one
	// instead of issuing a duplicate request, and a different
	// query waits its turn (at most 1 in flight per mount).
	searchInflight map[string]*searchCall
	// searchRateLimited marks mounts whose live search hit a 429
	// this session (v0.21.0, §21): live search stays off for
	// them until restart — never retried in a loop (Drime 429s
	// have meant a ~15-hour penalty ban).
	searchRateLimited map[string]bool
	// searchSem caps live searches across ALL mounts (2–3
	// concurrent, §21 "多盘错峰"); per-mount singleflight
	// above caps each mount at 1. Lazily created, cap 3.
	searchSem chan struct{}
	// testedOK remembers configs TestMountConfig probed
	// successfully (in-component test, wizard step 2): a save
	// within 5 minutes for the same config is stored Verified
	// without probing again — the wizard must not test twice.
	// Only SHA-256 hashes of the config are kept, in memory;
	// no secret is stored or logged here.
	testedMu sync.Mutex
	testedOK map[string]time.Time
	// mountSaveMu serialises Add/Update mount saves: the
	// duplicate-library guard and the persist are far apart
	// (validate + probe between them), so a double-clicked
	// save could otherwise land two mounts — or redeem the
	// same refresh token twice and strand one on a dead RT.
	mountSaveMu sync.Mutex
	// tokenRotationMu guards the OAuth rotation stashes
	// (tokenrotation.go): rotations reported during a save
	// probe, and pending pairs keyed by the hash of the
	// refresh token they replaced, so a failed save never
	// loses a rotated refresh token the frontend does not
	// hold yet. Memory only, pruned after an hour.
	tokenRotationMu     sync.Mutex
	tokenRotations      map[string]pendingTokenRotation
	pendingTokenByOldRT map[string]pendingTokenRotation
	// tokenSaveWindows marks mounts with a save probe in
	// flight: only a refresh chained from the credentials
	// being saved may stash a rotation for merge (a runtime
	// refresh of the old provider never stashes).
	tokenSaveWindows map[string]tokenSaveWindow
	// recentAdds dedupes a double-clicked Add: the same
	// input landing again within a minute returns the mount
	// the first click created instead of a duplicate.
	// Fingerprint hashes only.
	recentAddsMu sync.Mutex
	recentAdds   map[string]recentAdd
	// gpgMu guards the two GPG in-memory maps below (v0.69.0).
	// Neither ever touches disk: unlocked private-key entities
	// and symmetric-decrypt passphrases live only for this
	// process run.
	gpgMu sync.Mutex
	// gpgUnlocked caches passphrase-unlocked OpenPGP entities by
	// key ID, each with its remember-me expiry (zero = until
	// exit). Lazily created by gpgStateLocked.
	gpgUnlocked map[string]*gpgUnlockedEntry
	// gpgSymPass holds symmetric-decrypt passphrases by transfer
	// ID between DecryptDownload enqueue and executeDownload;
	// the executor deletes its entry when the transfer runs.
	gpgSymPass map[string]string
	// gpgTransferEntities parks an unlocked entity against one
	// transfer when the user said "don't remember" (remember=0)
	// but still queued a decrypt download with a passphrase:
	// usable for that transfer only, deleted by the executor.
	gpgTransferEntities map[string]*openpgp.Entity
	// vaultMu guards vaultUnlocked (v0.70.0): master keys of
	// unlocked end-to-end vaults, memory only, zeroed on lock.
	vaultMu       sync.Mutex
	vaultUnlocked map[string]*vaultUnlocked
	// cloud189Mu guards cloud189Login.
	// desktopUpdate is the GitHub desktop-update download/
	// staging state (desktopupdate.go), guarded by
	// desktopUpdateMu. Zero value usable (idle).
	desktopUpdateMu sync.Mutex
	desktopUpdate   desktopUpdateState
	cloud189Mu      sync.Mutex
	// cloud189Login holds the in-flight 189 login state (plan
	// §4.1/§4.2a, G5): pending QR/password logins, held sessions
	// waiting for the wizard save, and stashed token rotations.
	// Lazily created by cloud189Logins(); never nil after that.
	cloud189Login *cloud189LoginStore
}

// Events returns the app event bus.
func (a *App) Events() *EventBus {
	if a.events == nil {
		a.events = NewEventBus()
	}
	return a.events
}

// MountHandle binds a Mount to its live provider instance.
type MountHandle struct {
	Mount    *domain.Mount
	Provider storage.Provider
}

// New returns an App. The transfer worker is started by the caller.
func New(db *cache.DB, registry *storage.Registry, queue *transfer.Queue) *App {
	return &App{
		DB:                db,
		Registry:          registry,
		Queue:             queue,
		mounts:            map[string]MountHandle{},
		agents:            map[string]*domain.Agent{},
		runningJobs:       map[string]bool{},
		localProgress:     map[string]*localLiveProgress{},
		agentProgressSeen: map[string]agentapi.JobProgress{},
		// Cross-mount search state (v0.21.0, §21): maps are
		// created here so SearchAll never touches a nil map;
		// the semaphore is created lazily on first use.
		searchInflight:    map[string]*searchCall{},
		searchRateLimited: map[string]bool{},
	}
}

// markJobRunning records a job's run as in flight (or finished)
// on this process. runJob calls it around execution so the sync
// page can ask whether a job is running without guessing from
// the run history — a local run has no row until it finishes,
// and an Agent run's row lives on the Agent.
func (a *App) markJobRunning(jobID string, running bool) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	if running {
		a.runningJobs[jobID] = true
		return
	}
	delete(a.runningJobs, jobID)
}

// isJobRunning reports whether a job has a run in flight on this
// process right now.
func (a *App) isJobRunning(jobID string) bool {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	return a.runningJobs[jobID]
}

// localLiveProgress is one desktop run's in-memory progress
// (v0.48.0), mirroring agentrun.liveProgress: done/total count
// plan items, bytesDone/totalBytes count transfer volume.
type localLiveProgress struct {
	runID      string
	startedAt  time.Time
	endedAt    time.Time
	done       int
	total      int
	current    string
	bytesDone  int64
	totalBytes int64
	// v0.72.33 task detail: phase + scan/compare counts + log
	// stream + waiting-confirm state. finished keeps the entry
	// (and its log) readable after the run ends until the next
	// start replaces it; Running reports !finished.
	phase       string
	finished    bool
	srcDirs     int
	srcFiles    int
	dstDirs     int
	dstFiles    int
	toUpload    int
	toUpdate    int
	toDelete    int
	sameCount   int
	filteredOut int
	succeeded   int
	// Per-action successes (v0.72.64), mirroring
	// JobProgress.Upload/Update/DeleteSucceeded.
	uploadSucceeded int
	updateSucceeded int
	deleteSucceeded int
	// Deferred deletes / conflicts (v0.72.65), mirroring
	// JobProgress.DeferredDeletes / Conflicts.
	deferredDeletes int
	conflicts       int
	failed          int
	lastError       string
	currentSize     int64
	hasDeletes      bool
	gateTriggered   bool
	gateReason      string
	log             []agentapi.RunLogEntry
	logTruncated    int
	confirmCh       chan string
	// v0.72.37 panel extras: per-file moved bytes (current
	// file %), recent-speed sampler, upcoming queue, previous
	// run summary. Paused is read off the job's gate at
	// snapshot time, not stored here.
	currentBytes int64
	failedItems  []agentapi.FailedItem
	lastPersist  time.Time
	itemBytes    map[string]int64
	sampler      agentapi.SpeedSampler
	phases       agentapi.PhaseCounters
	queue        agentapi.QueueTracker
	prevRun      *agentapi.PrevRunSummary
	// v0.72.49 resume accounting, mirroring JobProgress.
	resumed            bool
	resumeNote         string
	snapshotAgeMinutes int
	priorSucceeded     int
	priorBytesDone     int64
	priorElapsedSecs   int64
}

// initLocalProgress creates the live entry for a desktop run
// before execution starts, so the sync page's poll sees the run
// from the very start — including the plan-generation window,
// when Total is still 0 (same shape as the Agent's).
func (a *App) initLocalProgress(jobID string, total int, totalBytes int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	if p, ok := a.localProgress[jobID]; ok && !p.finished {
		// The async task wrapper (v0.72.33) created the entry at
		// start and has been logging scan/compare into it —
		// execution only fills in the plan totals, never wipes
		// the phase/log the card is showing.
		p.total = total
		p.totalBytes = totalBytes
		if p.phase == "" || p.phase == "comparing" || p.phase == "waiting-confirm" {
			p.phase = "transferring"
		}
		return
	}
	a.localProgress[jobID] = &localLiveProgress{startedAt: time.Now().UTC(), total: total, totalBytes: totalBytes, phase: "transferring"}
}

// recordLocalProgress is the desktop-side per-file hook: same
// phase/path shape as the Agent's RecordSyncProgress, plus the
// run ID the runner created internally (recorded on first sight
// — runJob never learns it beforehand). A run with no live entry
// (already ended) is ignored.
func (a *App) recordLocalProgress(jobID, runID, phase, path string, size int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	if p.runID == "" {
		p.runID = runID
	}
	if phase == "start" {
		p.current = path
		p.currentSize = size
		p.queue.MarkStarted(path)
		if p.itemBytes == nil {
			p.itemBytes = map[string]int64{}
		}
		p.itemBytes[path] = 0
		p.currentBytes = 0
		return
	}
	p.done++
	p.current = path
	p.currentSize = size
	p.currentBytes = p.itemBytes[path]
}

// recordLocalItemBytes adds moved bytes for one file
// (v0.72.37) and mirrors them into currentBytes when that file
// is the one the panel is showing.
func (a *App) recordLocalItemBytes(jobID, path string, n int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	if p.itemBytes == nil {
		p.itemBytes = map[string]int64{}
	}
	p.itemBytes[path] += n
	if p.current == path {
		p.currentBytes = p.itemBytes[path]
	}
}

// recordLocalBytes adds chunk bytes to a desktop run's live
// entry (v0.48.0). Same ignore rule as recordLocalProgress.
func (a *App) recordLocalBytes(jobID string, n int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	p.bytesDone += n
	if p.phases.TransferStart.IsZero() {
		p.phases.TransferStart = time.Now()
	}
	p.sampler.RecordPhases(time.Now(), p.bytesDone, p.phases.Down, p.phases.Up)
}

// recordLocalPhaseBytes adds per-side bytes to a desktop run.
func (a *App) recordLocalPhaseBytes(jobID, phase string, n int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	p.phases.Add(phase, n, time.Now())
	p.sampler.RecordPhases(time.Now(), p.bytesDone, p.phases.Down, p.phases.Up)
}

// recordLocalPhaseSeed adds resume-seed bytes to a desktop run.
func (a *App) recordLocalPhaseSeed(jobID string, down, up int64) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	p.phases.AddSeed(down, up, time.Now())
}

// recordLocalResult counts one finished item into a desktop
// run's live entry (v0.72.35) and keeps the most recent error.
func (a *App) recordLocalResult(jobID string, item syncengine.PlanItem, err error) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	p, ok := a.localProgress[jobID]
	if !ok {
		return
	}
	if err != nil {
		p.failed++
		p.lastError = err.Error()
		p.failedItems = append(p.failedItems, agentapi.FailedItem{Path: item.Path, Action: string(item.Action), Error: err.Error()})
		if len(p.failedItems) > 200 {
			p.failedItems = append([]agentapi.FailedItem(nil), p.failedItems[len(p.failedItems)-200:]...)
		}
	} else {
		p.succeeded++
		switch item.Action {
		case domain.ActionUpload:
			p.uploadSucceeded++
		case domain.ActionUpdate:
			p.updateSucceeded++
		case domain.ActionDelete:
			p.deleteSucceeded++
		}
	}
}

// clearLocalProgress drops a desktop run's live entry when the
// run ends; the finished record is read from /runs afterwards.
func (a *App) clearLocalProgress(jobID string) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	if p, ok := a.localProgress[jobID]; ok && len(p.log) > 0 {
		// Async task (v0.72.33): keep the finished entry so the
		// card can show the final phase + log; the next start
		// replaces it. The async wrapper sets the terminal
		// phase; here we only stop reporting it as running.
		p.finished = true
		if p.endedAt.IsZero() {
			p.endedAt = time.Now().UTC()
		}
		return
	}
	delete(a.localProgress, jobID)
}

// localProgressSnapshot renders a desktop run's live entry as a
// JobProgress for the sync page's poll (v0.48.0). False when no
// run is live — the caller then falls back to the running-only
// shape. Speed is the average since start, same formula as the
// Agent's (agentapi.AverageSpeedBps).
func (a *App) localProgressSnapshot(jobID string) (agentapi.JobProgress, bool) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	return a.localProgressSnapshotLocked(jobID)
}

// localProgressSnapshotLocked is localProgressSnapshot for
// callers already holding runningMu (detail persistence).
func (a *App) localProgressSnapshotLocked(jobID string) (agentapi.JobProgress, bool) {
	p, ok := a.localProgress[jobID]
	if !ok {
		return agentapi.JobProgress{}, false
	}
	logCopy := make([]agentapi.RunLogEntry, len(p.log))
	copy(logCopy, p.log)
	queue, queueRemaining := p.queue.Upcoming(5)
	paused := false
	if g := a.jobGate(jobID); g != nil {
		paused = g.Paused()
	}
	prog := agentapi.JobProgress{
		JobID: jobID, Running: !p.finished, RunID: p.runID, StartedAt: p.startedAt, EndedAt: p.endedAt,
		Done: p.done, Total: p.total, Current: p.current,
		BytesDone: p.bytesDone, TotalBytes: p.totalBytes,
		SpeedBps: agentapi.AverageSpeedBps(p.bytesDone, func() time.Duration {
			if !p.endedAt.IsZero() {
				return p.endedAt.Sub(p.startedAt)
			}
			return time.Since(p.startedAt)
		}()),
		Phase:           p.phase,
		SrcDirs:         p.srcDirs,
		SrcFiles:        p.srcFiles,
		DstDirs:         p.dstDirs,
		DstFiles:        p.dstFiles,
		ToUpload:        p.toUpload,
		ToUpdate:        p.toUpdate,
		ToDelete:        p.toDelete,
		UploadSucceeded: p.uploadSucceeded,
		UpdateSucceeded: p.updateSucceeded,
		DeleteSucceeded: p.deleteSucceeded,
		DeferredDeletes: p.deferredDeletes,
		Conflicts:       p.conflicts,
		SameCount:       p.sameCount,
		FilteredOut:     p.filteredOut,
		Succeeded:       p.succeeded,
		Failed:          p.failed,
		LastError:       p.lastError,
		CurrentSize:     p.currentSize,
		HasDeletes:      p.hasDeletes,
		GateTriggered:   p.gateTriggered,
		GateReason:      p.gateReason,
		Log:             logCopy,
		LogTruncated:    p.logTruncated,
		Paused:          paused && !p.finished,
		CurrentBytes:    p.currentBytes,
		SpeedSamples:    p.sampler.Samples(),
		Queue:           queue,
		QueueRemaining:  queueRemaining,
		PrevRun:         p.prevRun,
		FailedItems:     append([]agentapi.FailedItem(nil), p.failedItems...),
		Skipped:         p.sameCount + p.filteredOut + p.deferredDeletes, // v0.72.66: deferred deletes are skipped items too
		Resumed:         p.resumed, ResumeNote: p.resumeNote,
		SnapshotAgeMinutes: p.snapshotAgeMinutes,
		PriorSucceeded:     p.priorSucceeded, PriorBytesDone: p.priorBytesDone,
		PriorElapsedSecs: p.priorElapsedSecs,
	}
	p.phases.Fill(&prog, &p.sampler, p.finished, time.Now())
	return prog, true
}

// persistLocalDetail writes the run's panel detail to the DB
// (v0.72.39), throttled unless force: the resident panel must
// survive app restarts, but per-folder log lines must not
// become per-folder DB writes of a 1000-line JSON.
func (a *App) persistLocalDetail(jobID string, force bool) {
	if a.DB == nil {
		return
	}
	a.runningMu.Lock()
	p, ok := a.localProgress[jobID]
	if !ok || p.runID == "" {
		a.runningMu.Unlock()
		return
	}
	if !force && time.Since(p.lastPersist) < 2*time.Second {
		a.runningMu.Unlock()
		return
	}
	p.lastPersist = time.Now()
	snap, _ := a.localProgressSnapshotLocked(jobID)
	a.runningMu.Unlock()
	if b, err := json.Marshal(snap); err == nil {
		_ = a.DB.SaveRunDetail(snap.RunID, jobID, string(b))
	}
}

// Mount returns the live handle for a mount ID.
func (a *App) Mount(id string) (MountHandle, bool) {
	a.mountsMu.RLock()
	defer a.mountsMu.RUnlock()
	h, ok := a.mounts[id]
	return h, ok
}

// setHandle swaps one live handle in. Callers do the slow work
// (build, probe) before this call and never hold the lock across
// it: the swap itself is the only critical section.
func (a *App) setHandle(id string, h MountHandle) {
	a.mountsMu.Lock()
	defer a.mountsMu.Unlock()
	a.mounts[id] = h
}

// listMountsLocked returns the mounts in creation order. The caller
// must hold mountsMu (read or write): ListMounts takes the read
// lock, MoveMount holds the write lock while it renumbers.
func (a *App) listMountsLocked() []*domain.Mount {
	out := make([]*domain.Mount, 0, len(a.mounts))
	for _, h := range a.mounts {
		out = append(out, h.Mount)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}
