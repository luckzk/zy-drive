// SPDX-License-Identifier: MPL-2.0
// Package app is the application layer: the only business-orchestration
// entry point. The UI (frontend via mygo.Bind), the CLI and the Agent
// all call into App. App only talks to the storage.Provider interface,
// the sync/transfer engines and the cache — it never imports a concrete
// driver package and never contains a vendor name.
package app

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/mount"
	"github.com/luckzk/zy-drive/internal/storage"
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
	// the startup load runs in the background while the mygo
	// thread serves ListMounts concurrently, so every map access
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
	agents         map[string]*domain.Agent
	// SyncProgressHook, when set (Agent process only), receives
	// per-file progress from the sync runner: job ID, phase
	// ("start"/"done") and item path. The desktop leaves it nil
	// — local runs already show their progress in the transfer
	// queue. Guarded by nothing: set once at startup, read only
	// while a run executes.
	SyncProgressHook func(runID, phase, path string)
	// runningJobs tracks jobs with a run in flight on this
	// process (v0.44.0): the sync page reads it so "立即同步"
	// stays disabled while a run executes even after navigating
	// away and back. Guarded by runningMu.
	runningJobs map[string]bool
	runningMu   sync.Mutex
	// secrets encrypts mount credentials at rest (AES-256-GCM, key
	// from the config dir's master.key). Nil until SetSecrets is
	// called at startup; cloud mounts cannot be added without it.
	secrets *auth.SecretsStore
	// loginGet/loginSet are installed by cmd/desktop (mygo shell)
	// and call mygo.App.OpenAtLogin / SetOpenAtLogin. Nil anywhere
	// else (dev shell, tests): Get/SetOpenAtLogin then report
	// honestly that the setting is unavailable in this run mode.
	loginGet func() (bool, error)
	loginSet func(bool) error
	// pickFiles is installed by cmd/desktop (mygo shell) and calls
	// mygo.Dialog.Open. Nil anywhere else (dev shell, tests):
	// PickFiles then reports honestly that the picker is
	// unavailable in this run mode.
	pickFiles func(ctx context.Context) ([]string, error)
	// pickFolders is installed by cmd/desktop (mygo shell) and calls
	// mygo.Dialog.Open with Directory: true (v0.32.0, folder
	// upload). Nil anywhere else (dev shell, tests): PickFolders
	// then reports honestly that the picker is unavailable in
	// this run mode, same as PickFiles.
	pickFolders func(ctx context.Context) ([]string, error)
	// quitHook is installed by cmd/desktop (mygo shell) and quits
	// the app (mygo.App.Quit). Nil anywhere else (dev shell,
	// tests, Agent): ConfirmExit(true) then only sets the flag
	// below and does nothing, instead of pretending to quit.
	quitHook func()
	// exitConfirmed is set by ConfirmExit(true) before the quit
	// hook runs, so the second Quit does not trip OnBeforeQuit
	// again (cmd/desktop reads it via ExitConfirmed). Guarded by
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
	// mountSvc is the FUSE volume service (v0.19.0): the
	// ~/ZyDrive volume, per-mount switches, write-back cache
	// and upload worker. Built lazily by mountService() so
	// tests and the Agent (which never mounts) pay nothing.
	mountSvc   *mount.Service
	mountSvcMu sync.Mutex
	// transferLimiter is the single shared rate limiter for the
	// whole app (Settings speed limit is a global cap, not
	// per-transfer: 4 transfers at 1 MB/s each would otherwise
	// total 4 MB/s). Created once by ApplyTransferSettings and
	// re-rated live on every settings save.
	transferLimiter *transfer.Limiter
	// searchIndexEnabled gates the local search index population
	// from sync scans (v0.21.0, §21): only the desktop sets it
	// (cmd/desktop/main.go) — the Agent runs the same PreviewJob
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
		DB:          db,
		Registry:    registry,
		Queue:       queue,
		mounts:      map[string]MountHandle{},
		agents:      map[string]*domain.Agent{},
		runningJobs: map[string]bool{},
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
