// SPDX-License-Identifier: MPL-2.0
package app

// fpdomains.go — File Provider domain lifecycle (v0.73.0,
// architecture §4, plan §6): per-mount switch, domain
// registration through the Swift helper, descriptor file
// for the extension, fpapi server + change-feed wiring.
//
// Signing reality (architecture §8.3): without a paid Apple
// account the App Group / shared Keychain may be
// unavailable, so the descriptor (which carries the
// loopback token) is written 0600 to the first candidate
// location the extension checks that accepts it — the
// group container is touched only when the extension
// container write fails, because touching it raises the
// macOS group-container permission prompt:
//   1. ~/Library/Containers/com.luckzk.zy-drive.fileprovider/Data/
//      (extension's own sandbox container; staging root and
//      descriptor Documents/ copy — v0.73.18, the group
//      container proved unreadable from the extension)
//   2. ~/Library/Group Containers/group.com.luckzk.zy-drive/
//      (descriptor-copy fallback; staging only if the
//      extension container is not writable by the daemon)
// The descriptor carries writtenAt and the extension picks
// the newest copy it can read, so a stale copy in a
// location the daemon can no longer write (TCC denial)
// cannot shadow the fresh one.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/changefeed"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/fileops"
	"github.com/luckzk/zy-drive/internal/fpapi"
	"github.com/luckzk/zy-drive/internal/version"
)

const (
	fpAppGroupID    = "group.com.luckzk.zy-drive"
	fpExtensionID   = "com.luckzk.zy-drive.fileprovider"
	fpHelperName    = "zydrive-fphelper"
	fpEnableTimeout = 30 * time.Second
)

// FPDomainStatus is the Settings-page view of one mount's
// FP state (plan §6.2). State is the state-machine value;
// StateText is the human status word.
type FPDomainStatus struct {
	MountID     string `json:"mountId"`
	DomainID    string `json:"domainId,omitempty"`
	DisplayName string `json:"displayName"`
	Provider    string `json:"provider"`
	// EndpointHost is the host-only S3 endpoint (same
	// display-only derivation as Mount.EndpointHost) so the
	// mount page picks the R2 or S3 brand mark like the
	// sidebar does. Never a full endpoint URL or credential.
	EndpointHost string `json:"endpointHost,omitempty"`
	Supported    bool   `json:"supported"`
	Enabled      bool   `json:"enabled"`
	State        string `json:"state"`
	StateText    string `json:"stateText"`
	LastError    string `json:"lastError,omitempty"`
	ProEntitled  bool   `json:"proEntitled"`
	// Directory-metadata cache footprint (folders/items
	// cached locally, approximate bytes). File contents
	// are not part of it.
	CacheDirs  int   `json:"cacheDirs"`
	CacheItems int   `json:"cacheItems"`
	CacheBytes int64 `json:"cacheBytes"`
	// Whole-tree prefetch progress: folders still owed a
	// fresh listing (frontier + stale). Complete only when
	// the frontier has drained — a big drive shows pending
	// honestly instead of pretending to be done.
	CachePendingDirs int    `json:"cachePendingDirs"`
	CacheComplete    bool   `json:"cacheComplete"`
	CacheWarning     string `json:"cacheWarning,omitempty"`
	// Round progress (2026-12-29): uncached = this round
	// has not acquired them yet (completion looks here
	// only); refresh = cached but owed a re-check. Mode is
	// push / incremental / scan; PauseReason is battery /
	// rate_limit / backoff while acquisition is paused.
	CacheUncachedDirs int    `json:"cacheUncachedDirs"`
	CacheRefreshDirs  int    `json:"cacheRefreshDirs"`
	CacheRound        int    `json:"cacheRound"`
	CacheRoundActive  bool   `json:"cacheRoundActive"`
	CacheRoundDone    int    `json:"cacheRoundDone"`
	CacheRoundTotal   int    `json:"cacheRoundTotal"`
	CacheCalibrating  bool   `json:"cacheCalibrating"`
	CacheMode         string `json:"cacheMode,omitempty"`
	CachePauseReason  string `json:"cachePauseReason,omitempty"`
	CachePauseUntil   string `json:"cachePauseUntil,omitempty"`
	CacheLastDoneAt   string `json:"cacheLastDoneAt,omitempty"`
	// CacheFailedDirs: folders parked after bounded retries
	// (no permission / huge) — the round completed without
	// them and they retry after a cooldown. Reported so a
	// "complete" cache never silently hides them.
	CacheFailedDirs int `json:"cacheFailedDirs,omitempty"`
	// CacheLastCalibratedAt: last full calibration/baseline
	// completion (the weekly clock), separate from small
	// change-driven rounds.
	CacheLastCalibratedAt string `json:"cacheLastCalibratedAt,omitempty"`
	// FeedCursorOK: the delta/longpoll cursor is
	// established (channel maintenance carrying the cache).
	FeedCursorOK bool `json:"feedCursorOk"`
	// LocalCopiesExist is verified against the actual
	// ~/Library/CloudStorage entries (incl. timestamped
	// preserved variants) so the Settings page only shows
	// 删本地副本 while a copy really is on disk — after a
	// successful delete the refreshed status hides it
	// (2026-12-24 user report: button stayed and re-click
	// errored "可能已经被删除").
	LocalCopiesExist bool `json:"localCopiesExist"`
}

type fpRuntime struct {
	server      *fpapi.Server
	feed        *changefeed.Feed
	stagingRoot string
	signalMu    sync.Mutex
	signalTimer map[string]*time.Timer
}

// fpStagingCandidates returns descriptor/staging roots in
// fallback-ladder order. On macOS the extension's own
// sandbox container comes FIRST (ladder rung ②): without
// a Developer Program provisioning profile the app-group
// entitlement is not authorised, and macOS 15+ protects
// group containers, so the sandboxed extension may be
// unable to read the .done file the daemon wrote there
// even though the daemon (unsandboxed) wrote it fine —
// fetchContents then throws, the system retries, and
// Finder sits in "downloading" forever while Sublime
// sees an empty placeholder (2026-12-24 user report:
// daemon log result=done bytes=2127 twice, file never
// materialised). The daemon can write the extension
// container path directly, and the extension always has
// full access to its own container. The group container
// stays as descriptor-copy fallback only.
func fpStagingCandidates() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	if runtime.GOOS == "darwin" {
		return fpStagingCandidatesDarwin(home)
	}
	// Non-macOS (dev/tests): config-dir staging so the whole
	// stack is exercisable without Finder.
	return []string{filepath.Join(home, ".config", "zy-drive", "fp-staging")}
}

func fpStagingCandidatesDarwin(home string) []string {
	return []string{
		filepath.Join(home, "Library", "Containers", fpExtensionID, "Data"),
		filepath.Join(home, "Library", "Group Containers", fpAppGroupID),
	}
}

// fpStagingRootKind names a candidate for logs without
// printing the home path.
func fpStagingRootKind(cand string) string {
	switch {
	case strings.Contains(cand, "Group Containers"):
		return "group-container"
	case strings.Contains(cand, filepath.Join("Containers", fpExtensionID)):
		return "extension-container"
	default:
		return "config-dir"
	}
}

// fpProbeStagingRoot reports whether the daemon can really
// write under cand. MkdirAll succeeding proves nothing:
// the extension container directory already exists once
// the extension has run, so MkdirAll returns nil even when
// TCC denies this process write access to it — the root
// then looks chosen while every download fails creating
// its .part (2026-12-24 audit). A real create/write/remove
// probe is the only honest test; it may surface the macOS
// permission prompt at startup, which is when the user can
// still act on it.
func fpProbeStagingRoot(cand string) error {
	if err := os.MkdirAll(filepath.Join(cand, "staging"), 0o700); err != nil {
		return err
	}
	probe := filepath.Join(cand, "staging", ".fp-write-probe")
	if fi, err := os.Lstat(probe); err == nil {
		if fi.IsDir() {
			return fmt.Errorf("staging probe path is a directory")
		}
		_ = os.Remove(probe) // stale probe from a crashed run
	}
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte{0}); err != nil {
		_ = f.Close()
		_ = os.Remove(probe)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(probe)
		return err
	}
	return os.Remove(probe)
}

// fpPickStagingRoot returns the first candidate the daemon
// can actually write. Falling back to the group container
// re-opens the v0.73.18 handoff risk (extension may not
// read .done files there), but a backend that runs with a
// logged fallback beats one that picks an unwritable root
// and fails every transfer — and the descriptor copy in
// the extension's Documents still points at the live port.
func fpPickStagingRoot(cands []string) (string, error) {
	var lastErr error
	for i, cand := range cands {
		if err := fpProbeStagingRoot(cand); err != nil {
			log.Printf("fp: staging root %s not writable (%v), trying next candidate",
				fpStagingRootKind(cand), err)
			lastErr = err
			continue
		}
		if i > 0 {
			log.Printf("fp: staging root fell back to %s — downloads may not materialise if the extension cannot read it; check the macOS permission prompt for ZyDrive",
				fpStagingRootKind(cand))
		}
		return cand, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no candidates")
	}
	return "", lastErr
}

// fpSweepOldStagingRoots removes day-old .done/.part files
// from staging roots that are no longer chosen (the
// v0.73.18 root switch orphaned whatever the group
// container held; the DB sweep only cleans paths under the
// current root). The 24h age guard matches the terminal
// task sweep and keeps a still-running second backend's
// in-flight files untouched.
func fpSweepOldStagingRoots(cands []string, keepRoot string, cutoff time.Time) int {
	removed := 0
	for _, cand := range cands {
		if cand == keepRoot {
			continue
		}
		// Never touch the group container just to sweep
		// orphans when the extension container is the live
		// root: merely listing it raises the macOS
		// group-container permission prompt on every start.
		// Orphaned staging files there are day-old .done/
		// .part leftovers, bounded and inert.
		if fpStagingRootKind(keepRoot) == "extension-container" &&
			fpStagingRootKind(cand) == "group-container" {
			continue
		}
		base := filepath.Join(cand, "staging")
		domains, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, d := range domains {
			if !d.IsDir() {
				continue
			}
			files, err := os.ReadDir(filepath.Join(base, d.Name()))
			if err != nil {
				continue
			}
			for _, f := range files {
				if f.IsDir() ||
					(!strings.HasSuffix(f.Name(), ".done") &&
						!strings.HasSuffix(f.Name(), ".part")) {
					continue
				}
				info, err := f.Info()
				if err != nil || !info.ModTime().Before(cutoff) {
					continue
				}
				if os.Remove(filepath.Join(base, d.Name(), f.Name())) == nil {
					removed++
				}
			}
		}
	}
	return removed
}

func (a *App) fpRuntime() (*fpRuntime, error) {
	a.fpMu.Lock()
	defer a.fpMu.Unlock()
	if a.fp != nil {
		return a.fp, nil
	}
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库还没初始化")
	}
	cands := fpStagingCandidates()
	root, err := fpPickStagingRoot(cands)
	if err != nil {
		return nil, fmt.Errorf("app: 找不到可写的挂载暂存目录：%w", err)
	}
	if n := fpSweepOldStagingRoots(cands, root, time.Now().Add(-24*time.Hour)); n > 0 {
		log.Printf("fp: swept %d orphaned staging files from the previous staging root", n)
	}
	rt := &fpRuntime{stagingRoot: root, signalTimer: map[string]*time.Timer{}}
	rt.feed = changefeed.New(a.DB, a.ProviderFor, func(mountID string, tail int64) {
		if dom, _ := a.DB.FPDomainByMount(mountID); dom != nil {
			a.fpSignalEnumerator(rt, dom.DomainID)
		}
	})
	// Directory-cache invalidation: every change batch
	// (remote delta or local FP op) marks the touched
	// folders' cached listings stale for SWR refresh.
	rt.feed.OnEntries = func(mountID string, entries []cache.ChangeEntry) {
		if rt.server != nil {
			rt.server.InvalidateForChanges(mountID, entries)
		}
	}
	rt.feed.NameFor = func(mountID string) (string, string) {
		if m, err := a.MountByID(mountID); err == nil && m != nil {
			return m.DisplayName, string(m.Provider)
		}
		return mountID, "unknown"
	}
	rt.server = fpapi.New(fpapi.Deps{
		DB:          a.DB,
		ProviderFor: a.ProviderFor,
		MountInfo:   a.fpMountInfo,
		// Per-mount write gate (fpmountgate.go): Pro =
		// unlimited, free = first 3 enabled mounts
		// writable. This same construction serves the
		// desktop-embedded runtime and the resident
		// helper; the helper has no LicenseManager, so
		// there ProEntitled() is always false and it
		// applies the free ranking even for Pro users
		// (known A-phase limitation, B phase wires the
		// license state into the helper).
		MountWritable: a.fpMountWritable,
		Feed:          rt.feed,
		StagingRoot:   root,
		Version:       version.AppVersion,
		SignalEnumerator: func(domainID string) {
			a.fpSignalEnumerator(rt, domainID)
		},
		VaultPaths: a.fpVaultPaths,
	})
	if err := rt.server.Start(); err != nil {
		return nil, err
	}
	a.fp = rt
	if err := a.writeFPDescriptor(rt); err != nil {
		log.Printf("fp: write descriptor: %v", err)
	}
	return rt, nil
}

// fpDomainName is the Finder-sidebar name for one mount:
// the mount's own display name, nothing else (2026-12-23
// user feedback: sidebar entries must be tellable apart by
// drive name, no ZyDrive prefix). "/" and ":" cannot appear
// in a Finder location name, so they become "-".
func fpDomainName(m *domain.Mount) string {
	name := strings.TrimSpace(m.DisplayName)
	name = strings.NewReplacer("/", "-", ":", "-").Replace(name)
	name = strings.TrimSpace(name)
	if name == "" {
		name = m.Provider.Label()
	}
	return name
}

// fpDesiredDisplayNames computes the sidebar name for every
// registered (non-off) domain. Apple requires domain names
// to be unique — a clash fails registration — so duplicate
// mount names get a provider suffix first ("工作（OneDrive）"),
// then a numeric suffix ("工作（OneDrive）2"). Ordering is by
// domain creation time so the first-registered mount keeps
// the plain name across restarts.
func fpDesiredDisplayNames(domains []*cache.FPDomain, mounts map[string]*domain.Mount) map[string]string {
	type entry struct {
		mountID string
		base    string
		label   string
		created time.Time
	}
	var entries []entry
	for _, d := range domains {
		if d.State == "off" {
			continue
		}
		m := mounts[d.MountID]
		if m == nil {
			continue
		}
		entries = append(entries, entry{d.MountID, fpDomainName(m), m.Provider.Label(), d.CreatedAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].created.Equal(entries[j].created) {
			return entries[i].created.Before(entries[j].created)
		}
		return entries[i].mountID < entries[j].mountID
	})
	baseCount := map[string]int{}
	for _, e := range entries {
		baseCount[e.base]++
	}
	out := map[string]string{}
	taken := map[string]bool{}
	for _, e := range entries {
		name := e.base
		if baseCount[e.base] > 1 {
			name = e.base + "（" + e.label + "）"
		}
		if taken[name] {
			for n := 2; ; n++ {
				cand := name + " " + strconv.Itoa(n)
				if !taken[cand] {
					name = cand
					break
				}
			}
		}
		taken[name] = true
		out[e.mountID] = name
	}
	return out
}

// syncFPDomainNames rewrites each domain row's DisplayName
// to the desired sidebar name (mount renamed since the row
// was created, duplicate names, pre-0.73.9 rows). The next
// register/re-register add with the same domain identifier
// updates the system-side name in place — no toggle needed.
//
// Off domains are skipped on purpose: their stored name is
// the name the CloudStorage local-copy folder was created
// under, and 删本地副本 matches folders by it. Renaming
// the row while off (mount renamed, or a duplicate-name
// suffix appearing/disappearing) orphaned the preserved
// folder — the delete button then hid and the copy became
// undeletable from the UI (2026-12-24 audit). Re-enabling
// re-derives the name in SetFPEnabled.
func (a *App) syncFPDomainNames(domains []*cache.FPDomain) {
	mounts := map[string]*domain.Mount{}
	for _, m := range a.ListMounts() {
		mounts[m.ID] = m
	}
	desired := fpDesiredDisplayNames(domains, mounts)
	for _, d := range domains {
		if d.State == "off" {
			continue
		}
		name, ok := desired[d.MountID]
		if !ok {
			if m := mounts[d.MountID]; m != nil {
				name = fpDomainName(m)
			} else {
				continue
			}
		}
		if d.DisplayName != name {
			d.DisplayName = name
			if a.DB != nil {
				if err := a.DB.UpsertFPDomain(d); err != nil {
					log.Printf("fp: sync domain name %s: %v", d.DomainID, err)
				}
			}
		}
	}
}

func (a *App) fpMountInfo(mountID string) (fpapi.MountInfo, error) {
	m, err := a.MountByID(mountID)
	if err != nil {
		return fpapi.MountInfo{}, err
	}
	return fpapi.MountInfo{
		DisplayName: m.DisplayName, Provider: m.Provider,
		Status: m.Status, Caps: m.Caps, RootRef: m.RootRef,
	}, nil
}

// InitFileProvider starts the mount backend for mounts
// whose FP switch is on. Desktop: re-register domains
// (host-process only), then hand the backend to the
// resident helper when enabled — falling back to the
// embedded runtime when the helper cannot run. Helper
// process: embedded runtime only, no registration.
// Failure is logged by callers, never fatal.
func (a *App) InitFileProvider() error {
	if a.DB == nil {
		return nil
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	if !a.fpHelperProc {
		a.cleanupOrphanFPDomains(domains)
	}
	anyOn := false
	for _, d := range domains {
		if d.State != "off" {
			anyOn = true
			break
		}
	}
	if !anyOn {
		return nil
	}
	// Sidebar names follow the mounts' current display
	// names (rename migration, 2026-12-23): sync the rows
	// first so the re-register below carries the new name;
	// re-adding the same identifier updates it in place.
	a.syncFPDomainNames(domains)
	if !a.fpHelperProc {
		// Re-register on every desktop startup (idempotent
		// add): after an app update/reinstall the system may
		// have dropped the domain, and the sidebar entry must
		// come back without the user toggling the switch
		// (M0 update-retention item). Only the containing
		// app's main process can do this (bridge).
		for _, d := range domains {
			if d.State == "off" {
				continue
			}
			err := a.runFPHelper(context.Background(), "register",
				"--domain-id", d.DomainID,
				"--display-name", d.DisplayName)
			if err != nil {
				log.Printf("fp: re-register domain %s: %v", d.DomainID, err)
			}
			// v0.73.66: a persisted "enabling" row is residue
			// from a crash/quit mid-enable — SetFPEnabled is
			// synchronous, so nothing is still enabling at
			// startup. Converge it here instead of pulsing
			// forever in the sidebar/settings: registered
			// OK -> on, register failed -> error (switch
			// falls back, user can retry).
			if d.State == "enabling" {
				if err == nil {
					d.State = "on"
					d.LastError = ""
				} else {
					d.State = "error"
					d.LastError = fpHumanErrorText(err.Error())
					if _, ok := a.Mount(d.MountID); ok {
						_ = a.saveFPEnabledFlag(d.MountID, false)
					}
				}
				if uerr := a.DB.UpsertFPDomain(d); uerr != nil {
					log.Printf("fp: converge enabling domain %s: %v", d.DomainID, uerr)
				}
			}
		}
		if a.ensureFPHelper() {
			a.reloadFPHelper()
			return nil
		}
	}
	rt, err := a.fpRuntime()
	if err != nil {
		return err
	}
	// Descriptor first: re-registering may make the system
	// enumerate immediately, and the extension needs the
	// port/token before its first call.
	if err := a.writeFPDescriptor(rt); err != nil {
		log.Printf("fp: write descriptor: %v", err)
	}
	for _, d := range domains {
		if d.State == "off" {
			continue
		}
		rt.feed.Start(d.MountID)
	}
	return nil
}

// orphanFPSystemDomains picks system-registered domains
// whose identifier is unknown to our DB (left behind by a
// config reset, a copied config, or an old install).
func orphanFPSystemDomains(system []FPSystemDomain, known []*cache.FPDomain) []FPSystemDomain {
	ids := map[string]bool{}
	for _, d := range known {
		ids[d.DomainID] = true
	}
	var out []FPSystemDomain
	for _, sd := range system {
		if sd.ID != "" && !ids[sd.ID] {
			out = append(out, sd)
		}
	}
	return out
}

// cleanupOrphanFPDomains unregisters system domains we no
// longer know about (2026-12-24 user screenshot: duplicate
// timestamped CloudStorage folders accumulating). Removal
// goes through the normal remove path, which preserves
// unsynced local edits (preserveDirtyUserData) — cloud
// data is never touched. A nil system list means the
// query failed; skip rather than guess.
func (a *App) cleanupOrphanFPDomains(known []*cache.FPDomain) {
	system := a.fpSystemDomains()
	if system == nil {
		return
	}
	for _, sd := range orphanFPSystemDomains(system, known) {
		log.Printf("fp: removing orphan domain id=%s name=%q", sd.ID, sd.DisplayName)
		if err := a.runFPHelper(context.Background(), "remove", "--domain-id", sd.ID); err != nil {
			log.Printf("fp: remove orphan domain %s: %v", sd.ID, err)
		}
	}
}

// fpPreservedSuffix reports whether s is the timestamp
// suffix macOS appends to preserved copies:
// " (2026-12-24 13/08)". Requiring the timestamp shape —
// not just " (" — is load-bearing: a sibling drive named
// "hub (备份)" has the ACTIVE root "ZyDrive-hub (备份)",
// which the old prefix match claimed as hub's preserved
// copy, so deleting hub's local copies RemoveAll'd the
// sibling's live mount root with its dirty edits
// (2026-12-25 audit).
func fpPreservedSuffix(s string) bool {
	// " (YYYY-MM-DD " is 13 bytes.
	if len(s) < 13 || s[0] != ' ' || s[1] != '(' || s[6] != '-' ||
		s[9] != '-' || s[12] != ' ' {
		return false
	}
	for _, i := range []int{2, 3, 4, 5, 7, 8, 10, 11} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// fpCloudStorageFolderMatches reports whether a
// ~/Library/CloudStorage entry belongs to a domain. macOS
// names the root "<AppName>-<displayName>" and appends a
// timestamp to preserved copies ("ZyDrive-hub@inc.mba
// (2026-12-24 13/08)").
func fpCloudStorageFolderMatches(entry, displayName string) bool {
	base := "ZyDrive-" + displayName
	return entry == base ||
		(strings.HasPrefix(entry, base) && fpPreservedSuffix(entry[len(base):]))
}

// fpLocalCopyFolderMatches is fpCloudStorageFolderMatches
// plus the duplicate-name suffixed preserved variant:
// a domain that ran as "工作（OneDrive）" leaves
// "ZyDrive-工作（OneDrive） (2026-12-24 13/08)" behind, which
// the plain-name row no longer matches exactly. Only the
// timestamped preserved shape matches this way — an active
// suffixed root may belong to a sibling domain that is
// still on, and must never be deleted from here.
func fpLocalCopyFolderMatches(entry, displayName string) bool {
	if fpCloudStorageFolderMatches(entry, displayName) {
		return true
	}
	base := "ZyDrive-" + displayName + "（"
	if !strings.HasPrefix(entry, base) {
		return false
	}
	rest := entry[len(base):]
	// "<provider>） (<timestamp>)" or, with the numeric
	// dedupe suffix, "<provider>） 2 (<timestamp>)". The
	// timestamp shape is required (see fpPreservedSuffix):
	// "工作（OneDrive） (备份)" is a sibling's active root.
	if i := strings.Index(rest, "）"); i >= 0 &&
		fpPreservedSuffix(rest[i+len("）"):]) {
		return true
	}
	i := strings.Index(rest, "） ")
	if i < 0 {
		return false
	}
	tail := rest[i+len("） "):]
	j := 0
	for j < len(tail) && tail[j] >= '0' && tail[j] <= '9' {
		j++
	}
	return j > 0 && fpPreservedSuffix(tail[j:])
}

// fpLocalCopiesExistIn reports whether any CloudStorage
// entry is this domain's local copy (active root or a
// timestamped preserved variant).
func fpLocalCopiesExistIn(entryNames []string, displayName string) bool {
	if displayName == "" {
		return false
	}
	for _, name := range entryNames {
		if fpLocalCopyFolderMatches(name, displayName) {
			return true
		}
	}
	return false
}

// fpCloudStorageEntryNames lists ~/Library/CloudStorage
// once per status call. ok=false means existence is
// unknown (read failure on macOS): the delete button is
// the only entry point for removing a local copy, so
// unknown must not hide it — the click then surfaces the
// real error instead of leaving the user no way in
// (2026-12-24 audit). Off macOS there is nothing to
// delete, so ok=true with no entries.
func fpCloudStorageEntryNames() (names []string, ok bool) {
	if runtime.GOOS != "darwin" {
		return nil, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, false
	}
	entries, err := os.ReadDir(filepath.Join(home, "Library", "CloudStorage"))
	if err != nil {
		return nil, false
	}
	names = make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, true
}

// ShutdownFileProvider is desktop exit: with the resident
// helper the backend keeps running (that is the point);
// embedded mode stops discoverers and the server (domains
// stay registered, placeholders remain viewable).
func (a *App) ShutdownFileProvider() {
	if a.fpExternal && !a.fpHelperProc {
		return
	}
	a.ShutdownEmbeddedFileProvider()
}

// fpEnsureBackend returns the embedded runtime, or nil when
// the resident helper owns the backend (external mode).
// First enable with the helper switch on starts the helper.
func (a *App) fpEnsureBackend() (*fpRuntime, error) {
	if a.fpExternal {
		return nil, nil
	}
	if !a.fpHelperProc && a.fpHelperEnabled() && a.ensureFPHelper() {
		return nil, nil
	}
	return a.fpRuntime()
}

// fpAfterDomainChange syncs whichever backend owner exists
// after a domain row change: helper reload (feeds +
// descriptor + signal) or embedded descriptor rewrite.
func (a *App) fpAfterDomainChange(rt *fpRuntime) error {
	if a.fpExternal {
		a.reloadFPHelper()
		return nil
	}
	if rt != nil {
		return a.writeFPDescriptor(rt)
	}
	return nil
}

// fpDescriptor is the JSON the extension reads before every
// call (architecture §2.5). It carries loopback tokens
// (fallback rung ①), so the file is 0600 and treated as a
// secret: never logged, never in diagnostics exports.
type fpDescriptor struct {
	Protocol   int    `json:"protocol"`
	Port       int    `json:"port"`
	StagingDir string `json:"stagingDir"`
	// WrittenAt (unix nano) lets the extension pick the
	// newest descriptor copy it can read. Copies live in
	// two containers; if one becomes unwritable by the
	// daemon (TCC denial after the v0.73.18 root switch)
	// its stale copy — old port, old staging root — must
	// not shadow the fresh one. Pre-v0.73.19 copies have
	// no writtenAt and read as 0, i.e. always older.
	WrittenAt int64                `json:"writtenAt"`
	Domains   []fpDescriptorDomain `json:"domains"`
}

type fpDescriptorDomain struct {
	DomainID    string `json:"domainId"`
	MountID     string `json:"mountId"`
	DisplayName string `json:"displayName"`
	Token       string `json:"token"`
}

func (a *App) writeFPDescriptor(rt *fpRuntime) error {
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	// Root-item filename in Finder comes from the
	// descriptor name; keep it in step with mount renames.
	a.syncFPDomainNames(domains)
	raw, err := json.Marshal(buildFPDescriptor(domains, rt.server.Port(), rt.stagingRoot))
	if err != nil {
		return err
	}
	return writeFPDescriptorCopies(fpStagingCandidates(), raw)
}

// buildFPDescriptor assembles the descriptor for the
// enabled domains. Domains is never nil (see below).
func buildFPDescriptor(domains []*cache.FPDomain, port int, stagingRoot string) fpDescriptor {
	desc := fpDescriptor{
		Protocol: fpapi.Protocol, Port: port,
		StagingDir: stagingRoot, WrittenAt: time.Now().UnixNano(),
		// Never nil: closing the last mount must write
		// "domains":[], not null — a null failed the
		// extension's decode and it fell back to the stale
		// group-container copy, still serving the closed
		// mount (audit item 7).
		Domains: []fpDescriptorDomain{},
	}
	for _, d := range domains {
		if d.State == "off" {
			continue
		}
		desc.Domains = append(desc.Domains, fpDescriptorDomain{
			DomainID: d.DomainID, MountID: d.MountID,
			DisplayName: d.DisplayName, Token: d.Token,
		})
	}
	return desc
}

// writeFPDescriptorCopies writes the descriptor to the
// first location the extension actually reads that accepts
// it (DescriptorLoader.candidateURLs: the extension
// container's Documents/, then the group container root),
// and stops there. The group container is written only
// when the extension-container write fails: merely
// touching it raises the macOS group-container permission
// prompt, and the extension picks the newest copy by
// writtenAt, so a stale group copy never shadows the fresh
// extension-container one. Non-readable copies (extension
// root, group Documents/) are no longer written at all.
func writeFPDescriptorCopies(cands []string, raw []byte) error {
	// Extension/dev candidates first, group container last,
	// whatever order the caller passed.
	ordered := make([]string, 0, len(cands))
	for _, cand := range cands {
		if fpStagingRootKind(cand) != "group-container" {
			ordered = append(ordered, cand)
		}
	}
	for _, cand := range cands {
		if fpStagingRootKind(cand) == "group-container" {
			ordered = append(ordered, cand)
		}
	}
	var lastErr error
	for _, cand := range ordered {
		dir := cand
		if fpStagingRootKind(cand) == "extension-container" {
			dir = filepath.Join(cand, "Documents")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			lastErr = err
			continue
		}
		path := filepath.Join(dir, "descriptor.json")
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			lastErr = err
			continue
		}
		if err := os.Rename(tmp, path); err != nil {
			lastErr = err
			continue
		}
		return nil // fresh readable copy landed; stop here
	}
	if lastErr != nil {
		return fmt.Errorf("descriptor 写不到扩展能读的位置：%w", lastErr)
	}
	return fmt.Errorf("descriptor 写不到扩展能读的位置")
}

// fpHelperPath locates the Swift helper inside the app
// bundle (Contents/Helpers/zydrive-fphelper), falling back
// to PATH for development builds.
func fpHelperPath() (string, error) {
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "..", "Helpers", fpHelperName)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
		cand = filepath.Join(filepath.Dir(exe), fpHelperName)
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if p, err := exec.LookPath(fpHelperName); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到挂载组件（%s），请用含挂载组件的安装包重新安装 ZyDrive", fpHelperName)
}

// runFPHelper invokes the Swift helper; it answers one JSON
// line {"ok":bool,"error":"..."}.
// FPSystemDomain is the system's view of one of our File
// Provider domains (bridge/hook "list" command).
// UserEnabled=false means the user has not enabled the
// provider in macOS yet — the Settings page must not claim
// the mount is live.
type FPSystemDomain struct {
	ID           string `json:"id"`
	DisplayName  string `json:"displayName"`
	UserEnabled  bool   `json:"userEnabled"`
	Disconnected bool   `json:"disconnected"`
}

// SetFPDomainHook installs the Swift-shell domain channel
// (stage 3 compile-Mac finding 2026-12-23): in the shell
// architecture the Go core is a Helpers/ child process, and
// NSFileProviderManager add/remove/getDomains from it fail
// with "no valid file provider (null)" — only the containing
// app's main process may manage domains. cmd/core wires this
// hook to the shell broker so the Swift shell performs the
// operation; without a hook (tests, bare core) the in-process
// bridge dylib path is used instead.
func (a *App) SetFPDomainHook(hook func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error)) {
	a.fpDomainHook = hook
}

// fpSystemDomains returns the system's view of our domains,
// via the shell hook when installed, else the bridge.
func (a *App) fpSystemDomains() []FPSystemDomain {
	domains, _ := a.fpSystemDomainsCtx(context.Background())
	return domains
}

// fpSystemDomainsCtx is fpSystemDomains bounded by ctx. The
// shell hook rides the broker to the shell's main process
// and can wait there (window closed, shell busy), so the
// hook runs on its own goroutine and a ctx expiry abandons
// the wait instead of hanging the caller — the abandoned
// hook call still finishes into its buffered channel and
// exits. known=false means the system's view could not be
// obtained (hook error or ctx expiry): callers that render
// live state must treat registration as unknown rather than
// dressing the DB row up as confirmed. The in-process
// bridge path keeps its historical contract (nil = no
// system view available, known=true) so GetFPStatus without
// a shell hook is unchanged.
func (a *App) fpSystemDomainsCtx(ctx context.Context) (domains []FPSystemDomain, known bool) {
	if a.fpDomainHook == nil {
		return fpBridgeSystemDomains(), true
	}
	type result struct {
		domains []FPSystemDomain
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- result{nil, fmt.Errorf("fp domain hook panic: %v", r)}
			}
		}()
		d, err := a.fpDomainHook(ctx, "list", "", "")
		ch <- result{d, err}
	}()
	select {
	case <-ctx.Done():
		return nil, false
	case r := <-ch:
		if r.err != nil {
			return nil, false
		}
		return r.domains, true
	}
}

func (a *App) runFPHelper(ctx context.Context, args ...string) error {
	// Swift shell: domain ops go to the shell main process
	// via the broker hook (see SetFPDomainHook). Signal
	// tries the hook first too: NSFileProviderManager from
	// the core/helper child process is exactly what failed
	// for add/remove/getDomains, and the shell's signal
	// handler (workingSet + rootContainer) was dead code
	// while signal was excluded here (2026-12-24 audit).
	// The broker rides the page connection, so a closed
	// window makes the hook wait — callers pass a short
	// timeout for signal and any hook failure falls back
	// to the bridge/helper path below instead of dropping
	// the notification.
	if a.fpDomainHook != nil && len(args) > 0 {
		cmd, domainID, displayName := parseFPHelperArgs(args)
		_, err := a.fpDomainHook(ctx, cmd, domainID, displayName)
		if err == nil || cmd != "signal" {
			return err
		}
		if runtime.GOOS != "darwin" {
			return err
		}
	}
	if runtime.GOOS != "darwin" {
		// Dev/test machines have no File Provider; the state
		// machine still runs so the whole stack is testable.
		log.Printf("fp: helper %v skipped on %s (dev mode)", args, runtime.GOOS)
		return nil
	}
	// Domain management must run in the containing app's
	// main process (verified 2026-12-17 on the compile
	// Mac); the Swift bridge dylib is the primary path,
	// the helper subprocess only a development fallback.
	if handled, err := runFPBridge(args); handled {
		return err
	}
	helper, err := fpHelperPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fpEnableTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, helper, args...).Output()
	if err != nil {
		return fmt.Errorf("挂载组件执行失败：%w", err)
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(out, &res) == nil && !res.OK {
		if res.Error != "" {
			return fmt.Errorf("%s", res.Error)
		}
		return fmt.Errorf("挂载组件返回失败")
	}
	return nil
}

// fpSignalCoalesce bounds enumerator-signal latency: the
// first change signals within this window and further
// changes inside it merge into the same signal (throttle,
// not trailing debounce — a steady stream of changes must
// not postpone the signal indefinitely). 1s keeps the
// adaptive 5s poll cadence meaningful (plan §5.3 updated
// 2026-12-18; was 5s trailing debounce).
const fpSignalCoalesce = time.Second

// Signal failures were logged once per process, which hid
// a permanently broken signal path (cloud changes then
// never reach Finder until re-enumeration) behind one
// startup line. Log at most once per fpSignalLogEvery.
const fpSignalLogEvery = 5 * time.Minute

var (
	fpSignalLogMu   sync.Mutex
	fpSignalLogLast time.Time
)

func fpSignalLogDue(now time.Time) bool {
	fpSignalLogMu.Lock()
	defer fpSignalLogMu.Unlock()
	if now.Sub(fpSignalLogLast) < fpSignalLogEvery {
		return false
	}
	fpSignalLogLast = now
	return true
}

// fpSignalEnumerator coalesces enumerator signals and asks
// the bridge/helper to signal the domain.
func (a *App) fpSignalEnumerator(rt *fpRuntime, domainID string) {
	rt.signalMu.Lock()
	defer rt.signalMu.Unlock()
	if _, ok := rt.signalTimer[domainID]; ok {
		return // a signal is already scheduled within the window
	}
	rt.signalTimer[domainID] = time.AfterFunc(fpSignalCoalesce, func() {
		rt.signalMu.Lock()
		delete(rt.signalTimer, domainID)
		rt.signalMu.Unlock()
		// Signal from the resident helper process is best
		// effort (domain management is host-app-only; signal
		// may or may not be). Log failures (throttled) so a
		// permanently broken signal path is visible, not
		// assumed away after one startup line. The short
		// timeout bounds the shell-broker wait when the
		// desktop window is closed; runFPHelper then falls
		// back to the bridge path.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.runFPHelper(ctx, "signal", "--domain-id", domainID); err != nil {
			if fpSignalLogDue(time.Now()) {
				log.Printf("[fp-signal] result=failed helper=%v err=%v (cloud changes will not reach Finder until re-enumeration)", a.fpHelperProc, err)
			}
		}
	})
}

func newFPToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func newFPDomainID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// SetFPEnabled flips one mount's Finder-mount switch
// (plan §6.3). Enabling runs the count gate first
// (fpmountgate.go): free tier up to 3 mounts read-write,
// Pro unlimited; the 4th enable without entitlement gets
// a human upgrade message, not an error state.
func (a *App) SetFPEnabled(ctx context.Context, mountID string, enabled bool) error {
	h, ok := a.Mount(mountID)
	if !ok {
		return errUnknownMount
	}
	m := h.Mount
	if enabled {
		if !m.Caps.SupportsFileProvider {
			return fmt.Errorf("%s 暂不支持 Finder 挂载，目前支持 OneDrive、SharePoint、Google Drive 和 Dropbox", m.Provider.Label())
		}
		if err := a.checkFPEnableAllowed(mountID); err != nil {
			return err
		}
		if m.Status == domain.MountAuthExpired {
			return fmt.Errorf("这个网盘的授权已过期，请先在设置 → 网盘里重新授权")
		}
	}
	// Only enabling needs the backend up. Disabling must
	// work even when the backend cannot start (staging
	// root unwritable, helper down): otherwise the switch
	// is stuck on with no way to unregister the domain
	// (2026-12-25 audit).
	var rt *fpRuntime
	if enabled {
		var err error
		rt, err = a.fpEnsureBackend()
		if err != nil {
			return err
		}
	} else {
		a.fpMu.Lock()
		rt = a.fp
		a.fpMu.Unlock()
	}
	dom, err := a.DB.FPDomainByMount(mountID)
	if err != nil {
		return err
	}
	if dom == nil {
		dom = &cache.FPDomain{
			DomainID: newFPDomainID(), MountID: mountID,
			DisplayName: m.DisplayName, State: "off", Token: newFPToken(),
		}
	}
	if enabled {
		dom.DisplayName = fpDomainName(m)
	}
	// Disabling keeps the registered DisplayName: the
	// preserved local-copy folder carries that name, and
	// overwriting it with a rename made while the mount
	// was on orphaned the copy — 删本地副本 matched by
	// the new name and never found it (2026-12-25 audit).
	if enabled {
		// Unique sidebar name across registered domains:
		// compute with this mount counted as on, and sync
		// the other rows too (a duplicate may need its
		// suffix added/removed by this toggle).
		if all, err := a.DB.ListFPDomains(); err == nil {
			found := false
			for _, d := range all {
				if d.MountID == mountID {
					d.State = "on"
					found = true
				}
			}
			if !found {
				probe := *dom
				probe.State = "on"
				all = append(all, &probe)
			}
			a.syncFPDomainNames(all)
			for _, d := range all {
				if d.MountID == mountID {
					dom.DisplayName = d.DisplayName
				}
			}
		}
	}
	if dom.Token == "" {
		dom.Token = newFPToken()
	}

	if enabled {
		dom.State = "enabling"
		dom.LastError = ""
		if err := a.DB.UpsertFPDomain(dom); err != nil {
			return err
		}
		if err := a.saveFPEnabledFlag(mountID, true); err != nil {
			return err
		}
		if err := a.fpAfterDomainChange(rt); err != nil {
			log.Printf("fp: write descriptor: %v", err)
		}
		if err := a.runFPHelper(ctx, "register",
			"--domain-id", dom.DomainID, "--display-name", dom.DisplayName); err != nil {
			// Registration failed: the switch must fall back
			// to off (2026-12-23 user screenshot: switch stayed
			// green on failure), so clear the persisted flag
			// too, not just the domain state.
			dom.State = "error"
			dom.LastError = fpHumanErrorText(err.Error())
			_ = a.DB.UpsertFPDomain(dom)
			_ = a.saveFPEnabledFlag(mountID, false)
			_ = a.fpAfterDomainChange(rt)
			return fmt.Errorf("%s", dom.LastError)
		}
		// Consumer offset starts at the log tail: no history
		// replay on first enable (plan §6.3 step 4).
		tail, _ := a.DB.ChangeLogTail(mountID)
		_ = a.DB.SetConsumerOffset(mountID, "fp:"+dom.DomainID, tail)
		if rt != nil {
			rt.feed.Start(mountID)
		}
		dom.State = "on"
		if err := a.DB.UpsertFPDomain(dom); err != nil {
			return err
		}
		return a.fpAfterDomainChange(rt)
	}

	// Disable: stop discoverer, unregister (only unsynced
	// local edits are preserved by the system; downloaded
	// clean copies go away, 2026-12-24 user decision), keep
	// the row + surrogate IDs for re-enable.
	if rt != nil {
		rt.feed.Stop(mountID)
	}
	if err := a.runFPHelper(ctx, "remove", "--domain-id", dom.DomainID); err != nil {
		// Do not fake "off": if the system still has the
		// domain, files stay editable/uploadable while the
		// UI shows 未开启 and offers 删本地副本 against
		// the live root (2026-12-25 audit). Only proceed
		// when the system list confirms the domain is
		// really gone (e.g. it was never registered).
		log.Printf("fp: remove domain %s: %v", dom.DomainID, err)
		gone := false
		if system, known := a.fpSystemDomainsCtx(ctx); known && system != nil {
			gone = true
			for _, sd := range system {
				if sd.ID == dom.DomainID {
					gone = false
				}
			}
		}
		if !gone {
			dom.LastError = "关闭挂载失败：" + fpHumanErrorText(err.Error())
			_ = a.DB.UpsertFPDomain(dom)
			if rt != nil {
				rt.feed.Start(mountID)
			}
			return fmt.Errorf("%s", dom.LastError)
		}
	}
	dom.State = "off"
	dom.LastError = ""
	if err := a.DB.UpsertFPDomain(dom); err != nil {
		return err
	}
	if err := a.saveFPEnabledFlag(mountID, false); err != nil {
		return err
	}
	return a.fpAfterDomainChange(rt)
}

func (a *App) saveFPEnabledFlag(mountID string, enabled bool) error {
	h, ok := a.Mount(mountID)
	if !ok {
		return errUnknownMount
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
		newCfg["fp_enabled"] = "1"
	} else {
		newCfg["fp_enabled"] = "0"
	}
	m := *h.Mount
	m.FPEnabled = enabled
	m.UpdatedAt = time.Now().UTC()
	a.setHandle(mountID, MountHandle{Mount: &m, Provider: h.Provider})
	return a.DB.SaveMount(&m, newCfg)
}

// fpSupportedKind reports whether a provider kind supports
// Finder mounting, for mounts not loaded into memory yet
// (their Caps are unknown until the provider is built).
// Must stay in sync with the providers that set
// Caps.SupportsFileProvider: OneDrive, SharePoint,
// Google Drive, Dropbox.
func fpSupportedKind(kind domain.ProviderKind) bool {
	switch kind {
	case domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderDrive, domain.ProviderDropbox:
		return true
	}
	return false
}

// fpCacheModeForKind names a drive's directory-cache
// maintenance channel before the prefetcher has written
// its mode row: Dropbox longpolls (push), OneDrive and
// Google Drive query a delta cursor (incremental; their
// webhook/watch subscriptions need a public callback a
// desktop app does not have), anything else would be a
// timed scan.
func fpCacheModeForKind(kind domain.ProviderKind) string {
	switch kind {
	case domain.ProviderDropbox:
		return "push"
	case domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderDrive:
		return "incremental"
	}
	return "scan"
}

// GetFPStatus returns every mount's FP status for the
// Settings page, deriving auth_expired / on_readonly live.
// The row set comes from the persisted mounts in SQLite
// (like MountSummaries), merged with the in-memory loaded
// mounts: at startup mounts load one by one (provider
// construction / token refresh), and listing only the
// loaded ones made the mount page show a partial drive
// list that never filled in (2026-12-26 user report:
// first open showed only 2 drives). A persisted mount not
// loaded yet gets a "loading" row — switch disabled in
// the UI — and the page re-pulls until none are loading.
func (a *App) GetFPStatus() []FPDomainStatus {
	// v0.73.66: bound the system-domain query — the shell
	// broker wait can run far longer than the sidebar's
	// poll interval, and an unbounded pull stacked up
	// behind it. On expiry the rows degrade to "unknown"
	// below instead of dressing intent up as live state.
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	return a.getFPStatus(ctx, false)
}

// getFPStatus is GetFPStatus with a caller ctx and a light
// mode for the menu bar: light skips the per-domain
// directory-cache stats / pending scan and the
// ~/Library/CloudStorage listing (the menu renders neither,
// and both scan on every pull), and bounds the system-domain
// query by ctx — when that query cannot answer in time the
// registration state is reported "unknown" instead of
// dressing the DB row's "on" up as confirmed live.
func (a *App) getFPStatus(ctx context.Context, light bool) []FPDomainStatus {
	loaded := a.ListMounts()
	loadedByID := make(map[string]*domain.Mount, len(loaded))
	for _, m := range loaded {
		loadedByID[m.ID] = m
	}
	type fpRow struct {
		mount   *domain.Mount
		loading bool
	}
	var rows []fpRow
	seen := map[string]bool{}
	if a.DB != nil {
		if persisted, err := a.DB.ListMounts(); err == nil {
			for _, pm := range persisted {
				seen[pm.Mount.ID] = true
				if m, ok := loadedByID[pm.Mount.ID]; ok {
					rows = append(rows, fpRow{mount: m})
				} else {
					rows = append(rows, fpRow{mount: pm.Mount, loading: true})
				}
			}
		} else {
			log.Printf("fp: status persisted mounts: %v", err)
		}
	}
	// In-memory mounts with no DB row (tests, just-added
	// before persist) still list, after the persisted ones.
	for _, m := range loaded {
		if !seen[m.ID] {
			rows = append(rows, fpRow{mount: m})
		}
	}
	mounts := rows
	out := make([]FPDomainStatus, 0, len(mounts))
	pro := ProEntitled()
	// Free-tier writable set (fpmountgate.go): without Pro
	// the first 3 enabled mounts are read-write and only
	// the ones beyond rank read-only. Entitled = all
	// writable, so the set is only consulted when !pro.
	var writable map[string]bool
	if !pro && a.DB != nil {
		if domains, err := a.DB.ListFPDomains(); err == nil {
			writable = freeWritableMountIDs(domains)
		}
	}
	// 系统真实状态为准：domain 注册了但用户没在 macOS 里
	// 启用（userEnabled=false）时不能假报「已开启」
	// （2026-12-17 编译机实测假阳性）。
	sysByID := map[string]FPSystemDomain{}
	systemDomains, systemKnown := a.fpSystemDomainsCtx(ctx)
	for _, d := range systemDomains {
		sysByID[d.ID] = d
	}
	var cloudStorageNames []string
	cloudStorageKnown := false
	if !light {
		cloudStorageNames, cloudStorageKnown = fpCloudStorageEntryNames()
	}
	for _, row := range mounts {
		m := row.mount
		supported := m.Caps.SupportsFileProvider
		if row.loading {
			supported = fpSupportedKind(m.Provider)
		}
		st := FPDomainStatus{
			MountID: m.ID, DisplayName: m.DisplayName,
			Provider: string(m.Provider), EndpointHost: m.EndpointHost,
			Supported: supported,
			Enabled:   m.FPEnabled, State: "off", ProEntitled: pro,
		}
		if a.DB != nil {
			if dom, _ := a.DB.FPDomainByMount(m.ID); dom != nil {
				st.DomainID = dom.DomainID
				st.State = dom.State
				st.LastError = dom.LastError
				st.Enabled = fpSwitchOn(dom.State)
				copyName := dom.DisplayName
				if copyName == "" {
					copyName = fpDomainName(m)
				}
				if !light {
					// Unknown (CloudStorage unreadable) keeps
					// the button: it is the only way in, and
					// the click reports the real error.
					st.LocalCopiesExist = !cloudStorageKnown ||
						fpLocalCopiesExistIn(cloudStorageNames, copyName)
					if stats, err := a.DB.FPDirCacheStats(dom.DomainID); err == nil {
						st.CacheDirs = stats.Dirs
						st.CacheItems = stats.Items
						st.CacheBytes = stats.Bytes
					}
					if split, err := a.DB.FPDirCachePendingSplit(dom.DomainID,
						time.Now().Add(-fpapi.DirCacheTTL)); err == nil {
						st.CacheUncachedDirs = split.Uncached
						st.CacheRefreshDirs = split.Refresh
						st.CachePendingDirs = split.Uncached + split.Refresh
						// 全部目录已缓存只看未缓存：已缓存待刷新
						// 不再让大盘永远显示没获取完。
						st.CacheComplete = st.CacheDirs > 0 && split.Uncached == 0
					}
					if pst, err := a.DB.FPPrefetchStateGet(dom.DomainID); err == nil && pst != nil {
						st.CacheRound = pst.Round
						st.CacheRoundActive = pst.Active
						st.CacheRoundDone = pst.DoneDirs
						st.CacheRoundTotal = pst.DoneDirs + st.CacheUncachedDirs + st.CacheRefreshDirs
						st.CacheCalibrating = pst.Calibrating
						st.CacheMode = pst.Mode
						st.CachePauseReason = pst.PauseReason
						if !pst.PauseUntil.IsZero() && time.Now().Before(pst.PauseUntil) {
							st.CachePauseUntil = pst.PauseUntil.Format(time.RFC3339)
						} else if pst.PauseReason != "battery" {
							st.CachePauseReason = ""
						}
						if !pst.LastCompletedAt.IsZero() {
							st.CacheLastDoneAt = pst.LastCompletedAt.Format(time.RFC3339)
						}
						if !pst.LastCalibratedAt.IsZero() {
							st.CacheLastCalibratedAt = pst.LastCalibratedAt.Format(time.RFC3339)
						}
						st.CacheFailedDirs = pst.FailedDirs
						if parked, err := a.DB.FPPrefetchParkedCount(dom.DomainID); err == nil && parked > st.CacheFailedDirs {
							st.CacheFailedDirs = parked
						}
						if st.CacheFailedDirs > 0 && st.CacheWarning == "" {
							st.CacheWarning = fmt.Sprintf("有 %d 个文件夹获取失败（可能没权限或太大），其余目录已缓存，稍后会自动再试", st.CacheFailedDirs)
						}
					}
					if st.CacheMode == "" {
						st.CacheMode = fpCacheModeForKind(m.Provider)
					}
					if fi, err := a.DB.FeedStateInfo(m.ID); err == nil {
						st.FeedCursorOK = fi.HasCursor
					}
				}
				if strings.HasPrefix(dom.LastError, "目录预取异常") {
					st.CacheWarning = dom.LastError
				}
			}
		}
		if row.loading {
			// Not loaded yet: the domain row (if any) still
			// decides the switch position above, but the
			// state word is 加载中 and the UI disables the
			// switch until the mount finishes loading.
			st.State = "loading"
			st.LastError = ""
			st.CacheWarning = ""
		}
		if st.State == "on" && m.Status == domain.MountAuthExpired {
			st.State = "auth_expired"
		}
		if st.State == "on" && !pro && !writable[m.ID] {
			st.State = "on_readonly"
		}
		// v0.73.66: live-state honesty in every mode (the
		// menu-bar light path already degraded; Settings
		// and the sidebar icon did not, so intent showed
		// as confirmed mounted). System view unobtainable
		// (hook error / timeout), domain absent from the
		// system list, or system-disconnected all degrade
		// instead of reporting on/on_readonly. A nil system
		// list is the no-shell bridge contract (no system
		// view exists) and keeps the DB state.
		if st.State == "enabling" && st.DomainID != "" && systemKnown {
			// Residue converged at startup; if the system
			// already lists the domain enabled, it is on.
			if sys, ok := sysByID[st.DomainID]; ok && sys.UserEnabled && !sys.Disconnected && m.Status != domain.MountAuthExpired {
				st.State = "on"
				if !pro && !writable[m.ID] {
					st.State = "on_readonly"
				}
			}
		}
		if st.State == "on" || st.State == "on_readonly" {
			switch {
			case !systemKnown:
				st.State = "unknown"
			case st.DomainID != "" && systemDomains != nil:
				sys, ok := sysByID[st.DomainID]
				switch {
				case !ok:
					st.State = "unknown"
				case sys.Disconnected:
					st.State = "disconnected"
				case !sys.UserEnabled:
					st.State = "system_disabled"
				}
			}
		}
		st.StateText = fpStateText(st.State, st.LastError)
		out = append(out, st)
	}
	return out
}

// fpSwitchOn is what the Settings switch shows: on only
// when the domain is actually registered (or on its way).
// An "error" domain is off — the user can flip it on again
// to retry (2026-12-23: switch stayed green after a failed
// enable because error counted as enabled).
func fpSwitchOn(state string) bool {
	switch state {
	case "enabling", "on", "on_readonly", "system_disabled", "auth_expired", "unknown", "disconnected":
		return true
	}
	return false
}

// fpHumanErrorText translates raw system registration
// errors into the action the user should take. Applied
// both when storing LastError and when rendering old rows,
// so an error recorded by an older build also reads as an
// instruction after upgrade.
func fpHumanErrorText(s string) string {
	// App Translocation: launched from Downloads without
	// being moved, macOS runs the app from a quarantined
	// read-only path and File Provider refuses to register
	// domains from there (user hit this 2026-12-23; moving
	// the app into /Applications fixed it).
	if strings.Contains(s, "cannot be used from this location") {
		return "ZyDrive 现在的位置不能开启挂载：请先退出 ZyDrive，把 ZyDrive.app 移到「应用程序」文件夹，再从那里打开后重试"
	}
	return s
}

func fpStateText(state, lastError string) string {
	switch state {
	case "loading":
		return "网盘加载中…"
	case "enabling":
		return "正在开启…"
	case "on":
		return "已开启 · 在 Finder 边栏「位置」里"
	case "on_readonly":
		return "已开启 · 只读（免费版前 3 个挂载可读写，升级 Pro 不限）"
	case "system_disabled":
		return "已注册，还没启用：" + fpEnableGuide()
	case "auth_expired":
		return "授权已过期，文件暂时打不开"
	case "daemon_offline":
		return "ZyDrive 未运行，打开应用后恢复"
	case "unknown":
		return "挂载状态未知（系统没响应）"
	case "disconnected":
		return "已与系统断开连接：在 Finder 边栏「位置」里点这个网盘重新启用"
	case "error":
		if lastError != "" {
			return "开启失败：" + fpHumanErrorText(lastError)
		}
		return "开启失败"
	default:
		return "未开启"
	}
}

// fpEnableGuide: the main path is Finder itself — click
// the drive in the sidebar under Locations and accept the
// enable prompt (user-verified 2026-12-23). System Settings
// stays as a one-line fallback; its pane differs by macOS
// version (Login Items & Extensions is 15+; Sonoma 14 keeps
// extension toggles under Privacy & Security, verified by
// user screenshot 2026-12-17).
func fpEnableGuide() string {
	if macOSMajorVersion() >= 15 {
		return "在 Finder 边栏「位置」里点这个网盘，按提示点「启用」即可（找不到时到「系统设置 → 通用 → 登录项与扩展 → File Provider」打开 ZyDrive 开关）"
	}
	return "在 Finder 边栏「位置」里点这个网盘，按提示点「启用」即可（找不到时到「系统设置 → 隐私与安全性 → 扩展 → File Provider」打开 ZyDrive）"
}

var macOSMajorOnce sync.Once
var macOSMajor int

func macOSMajorVersion() int {
	macOSMajorOnce.Do(func() {
		if runtime.GOOS != "darwin" {
			return
		}
		out, err := exec.Command("sw_vers", "-productVersion").Output()
		if err != nil {
			return
		}
		major, _, _ := strings.Cut(strings.TrimSpace(string(out)), ".")
		macOSMajor, _ = strconv.Atoi(major)
	})
	return macOSMajor
}

// ClearFPCache drops one mount's cached directory listings
// (metadata only; downloaded local copies and their
// surrogate IDs survive). Folders re-cache on next open /
// background prefetch. Works in helper mode too: the cache
// lives in the shared DB.
func (a *App) ClearFPCache(mountID string) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库还没初始化")
	}
	dom, err := a.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil {
		return fmt.Errorf("这个网盘还没开启 Finder 挂载")
	}
	return a.DB.ClearFPDirCache(dom.DomainID)
}

// ResetFPData unregisters every domain and clears all FP
// state (plan §13.2). Local downloaded copies stay on disk
// but detach from the cloud; tokens rotate on next enable.
//
// A domain whose unregister fails keeps its DB row (deleting
// it would orphan the still-registered Finder domain with no
// record to retry from) and is named in the returned error;
// the rest still reset, so a partial success says exactly
// what remains instead of reporting a clean reset that did
// not happen.
func (a *App) ResetFPData(ctx context.Context) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库还没初始化")
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		log.Printf("fp: reset list domains: %v", err)
		return fmt.Errorf("app: 读取挂载状态失败，重置没有进行，请重试")
	}
	var rt *fpRuntime
	if !a.fpExternal {
		rt, _ = a.fpRuntime()
	}
	var failed []string
	reset := 0
	for _, d := range domains {
		if rt != nil {
			rt.feed.Stop(d.MountID)
		}
		name := d.DisplayName
		if name == "" {
			name = "一个网盘"
		}
		if err := a.runFPHelper(ctx, "remove", "--domain-id", d.DomainID); err != nil {
			log.Printf("fp: reset unregister mount=%s: %v", d.MountID, err)
			failed = append(failed, "「"+name+"」")
			continue
		}
		removeContentCacheForDomain(d.DomainID)
		if err := a.DB.DeleteFPDataForMount(d.MountID); err != nil {
			log.Printf("fp: reset delete data mount=%s: %v", d.MountID, err)
			failed = append(failed, "「"+name+"」")
			continue
		}
		if err := a.saveFPEnabledFlag(d.MountID, false); err != nil &&
			!errors.Is(err, errUnknownMount) {
			// The domain is gone and its data cleared; a flag
			// that would not save only means the next start
			// may try to re-enable a mount with no domain —
			// worth naming, not worth undoing the reset.
			log.Printf("fp: reset save flag mount=%s: %v", d.MountID, err)
			failed = append(failed, "「"+name+"」")
			continue
		}
		reset++
	}
	if rt != nil {
		// Clear staging files.
		_ = os.RemoveAll(filepath.Join(rt.stagingRoot, "staging"))
		_ = os.MkdirAll(filepath.Join(rt.stagingRoot, "staging"), 0o700)
	}
	if err := a.fpAfterDomainChange(rt); err != nil {
		log.Printf("fp: reset after domain change: %v", err)
		if len(failed) == 0 {
			return fmt.Errorf("app: 挂载已重置，但同步挂载状态失败，请重启 ZyDrive 后确认 Finder 里是否还留着旧挂载")
		}
	}
	if len(failed) > 0 {
		if reset > 0 {
			return fmt.Errorf("app: 已重置 %d 个挂载，但 %s 没能注销（Finder 里可能还留着），请重试重置",
				reset, strings.Join(failed, "、"))
		}
		return fmt.Errorf("app: %s 没能注销（Finder 里可能还留着），重置没有完成，请重试",
			strings.Join(failed, "、"))
	}
	return nil
}

// RevealFPDomainInFinder opens the domain's CloudStorage
// folder. macOS-only; elsewhere it says so honestly.
func (a *App) RevealFPDomainInFinder(mountID string) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("挂载只在 macOS 上可用")
	}
	dom, err := a.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil || dom.State == "off" {
		return fmt.Errorf("这个网盘还没开启 Finder 挂载")
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library", "CloudStorage")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if fpCloudStorageFolderMatches(e.Name(), dom.DisplayName) && !strings.Contains(e.Name(), " (") {
			return exec.Command("open", filepath.Join(dir, e.Name())).Run()
		}
	}
	return exec.Command("open", dir).Run()
}

// OpenLogFolder opens the app log folder in the system file
// manager so users can self-check mount/prefetch logs
// (2026-12-29 audit: settings had no log entry at all).
func (a *App) OpenLogFolder() error {
	dir := filepath.Join(a.configDir, "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("日志文件夹打不开，请稍后重试")
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", dir).Run()
	case "windows":
		return exec.Command("explorer", dir).Start()
	default:
		return exec.Command("xdg-open", dir).Run()
	}
}

// DeleteFPLocalCopies removes the domain's downloaded local
// copies under ~/Library/CloudStorage (user-invoked from
// Settings; cloud files are untouched).
//
// The Settings page already asks twice ("里面可能有没传到
// 云端的修改，删了找不回" → 确认删除), but that warning is
// generic. The backend checks for actual unuploaded edits
// first and refuses with the specific files when it finds
// any: a confirmed click must not silently throw away the
// only copy of an edit that never reached the cloud. Clean
// copies delete exactly as before.
func (a *App) DeleteFPLocalCopies(mountID string) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("挂载只在 macOS 上可用")
	}
	dom, err := a.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil {
		return fmt.Errorf("这个网盘还没开启 Finder 挂载")
	}
	if dom.State != "off" {
		return fmt.Errorf("请先关闭 Finder 挂载，再删除本地副本")
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library", "CloudStorage")
	return a.deleteFPLocalCopiesFrom(dir, dom)
}

// deleteFPLocalCopiesFrom is DeleteFPLocalCopies against an
// explicit CloudStorage directory (tests).
func (a *App) deleteFPLocalCopiesFrom(dir string, dom *cache.FPDomain) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// Do not report "可能已经被删除" for a folder we
		// could not even list (TCC denial looks identical
		// from here, and the remedy differs).
		return fmt.Errorf("读不到本地副本目录（%s），请在系统设置 → 隐私与安全性里允许 ZyDrive 访问后重试：%w", dir, err)
	}
	var roots []string
	for _, e := range entries {
		if fpLocalCopyFolderMatches(e.Name(), dom.DisplayName) {
			roots = append(roots, filepath.Join(dir, e.Name()))
		}
	}
	if len(roots) == 0 {
		return fmt.Errorf("没找到这个网盘的本地副本，可能已经被删除")
	}
	if dirty := a.fpUnuploadedLocalEdits(dom, roots); len(dirty) > 0 {
		shown := dirty
		if len(shown) > 3 {
			shown = shown[:3]
		}
		more := ""
		if len(dirty) > len(shown) {
			more = fmt.Sprintf(" 等 %d 处", len(dirty))
		}
		return fmt.Errorf("「%s」的本地副本里有还没传到云端的修改（%s%s），这次没有删除，免得把修改弄丢。先重新开启这个网盘的 Finder 挂载，等它传完再删；确认不要这些修改时，也可以在 Finder 里手动删这个本地副本文件夹",
			dom.DisplayName, strings.Join(shown, "、"), more)
	}
	removed := 0
	for _, root := range roots {
		if err := os.RemoveAll(root); err != nil {
			if removed > 0 {
				return fmt.Errorf("已删除 %d 个本地副本文件夹，%s 删除失败：%w",
					removed, filepath.Base(root), err)
			}
			return fmt.Errorf("删除本地副本 %s 失败：%w", filepath.Base(root), err)
		}
		removed++
	}
	return nil
}

// fpUnuploadedLocalEdits lists human-readable signs of
// local edits that have not reached the cloud, across the
// domain's local-copy roots:
//
//   - upload tasks still running or failed without a later
//     success (the daemon saw the edit, the cloud may not
//     have it);
//   - materialised files whose content no longer matches
//     the hash recorded when they were downloaded / last
//     uploaded (the edit may never have reached the daemon
//     — app off, helper off, save queued by the system);
//   - materialised files the item table cannot account for
//     at all (a new local file, or a copy preserved across
//     a reset): cleanliness cannot be proven, so it counts.
//
// Dataless placeholders are skipped without reading them
// (reading would trigger a download, and a placeholder
// holds no edit). A file with a recorded BaseHash is
// always hashed — size+mtime cannot prove a same-size
// edit clean (audit item 8); only hash-less records fall
// back to the size+mtime shape check.
func (a *App) fpUnuploadedLocalEdits(dom *cache.FPDomain, roots []string) []string {
	var dirty []string
	if a.DB == nil {
		return nil
	}
	if n, err := a.DB.FPUnfinishedUploads(dom.DomainID); err == nil && n > 0 {
		dirty = append(dirty, fmt.Sprintf("%d 个文件没传完或上传失败", n))
	}
	items, err := a.DB.FPAllItems(dom.DomainID)
	if err != nil {
		// Cannot verify: say so instead of deleting blind.
		return append(dirty, "本地修改记录读不出来，没法确认是否都已上传")
	}
	byPath := fpItemPathsByDisplayPath(dom.DomainID, items)
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			name := d.Name()
			if name == ".DS_Store" || name == ".localized" ||
				strings.HasPrefix(name, "._") {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil || fpIsDataless(info) {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			cands := byPath[rel]
			if len(cands) == 0 {
				dirty = append(dirty, "「"+rel+"」")
				return nil
			}
			if fpLocalFileMatchesBase(path, info, cands) {
				return nil
			}
			dirty = append(dirty, "「"+rel+"」")
			return nil
		})
	}
	return dirty
}

// fpItemPathsByDisplayPath maps each known item's display
// path (parent-chain names, slash-joined) to the item(s)
// carrying it — same-name siblings share a path on some
// drives, hence the slice.
func fpItemPathsByDisplayPath(domainID string, items []*cache.FPItem) map[string][]*cache.FPItem {
	byID := map[string]*cache.FPItem{}
	for _, it := range items {
		byID[it.ItemID] = it
	}
	out := map[string][]*cache.FPItem{}
	for _, it := range items {
		if it.IsDir {
			continue
		}
		parts := []string{it.Name}
		seen := map[string]bool{it.ItemID: true}
		ok := true
		for pid := cache.NormalizeFPParentID(domainID, it.ParentID); pid != ""; {
			parent := byID[pid]
			if parent == nil || seen[pid] {
				ok = false
				break
			}
			seen[pid] = true
			parts = append([]string{parent.Name}, parts...)
			pid = cache.NormalizeFPParentID(domainID, parent.ParentID)
		}
		if !ok {
			continue
		}
		p := strings.Join(parts, "/")
		out[p] = append(out[p], it)
	}
	return out
}

// fpLocalFileMatchesBase reports whether the local file is
// provably the version recorded at materialisation / last
// upload, for any same-path candidate.
func fpLocalFileMatchesBase(path string, info os.FileInfo, cands []*cache.FPItem) bool {
	for _, it := range cands {
		// A recorded BaseHash is the proof of cleanliness
		// and must be checked first: the size+mtime shortcut
		// below judged a same-size edit with a preserved /
		// backdated mtime as untouched and let 删本地副本
		// delete an unuploaded modification (audit item 8).
		// Hash mismatch or hash failure never falls through
		// to the shortcut for this candidate.
		if it.BaseHash != "" && it.HashKind != "" {
			if h, err := fileops.HashFile(path, it.HashKind); err == nil &&
				strings.EqualFold(h, it.BaseHash) {
				return true
			}
			continue
		}
		// No hash recorded: untouched shape (same size,
		// mtime not past the recorded remote mtime —
		// materialisation stamps it) is the only signal.
		if it.Size == info.Size() && it.ModTime != "" {
			if mt, err := time.Parse(time.RFC3339, it.ModTime); err == nil &&
				!info.ModTime().After(mt.Add(2*time.Second)) {
				return true
			}
		}
		// No recorded hash to compare: an mtime past the
		// recorded remote mtime is the only edit signal.
		if it.ModTime != "" {
			if mt, err := time.Parse(time.RFC3339, it.ModTime); err == nil &&
				!info.ModTime().After(mt.Add(2*time.Second)) &&
				it.Size == info.Size() {
				return true
			}
		}
	}
	return false
}

// fpOnMountRemoved cleans FP state when a mount is deleted.
func (a *App) fpOnMountRemoved(mountID string) {
	if a.DB == nil {
		return
	}
	dom, _ := a.DB.FPDomainByMount(mountID)
	if dom == nil {
		return
	}
	a.fpMu.Lock()
	rt := a.fp
	a.fpMu.Unlock()
	if rt != nil {
		rt.feed.Stop(mountID)
	}
	_ = a.runFPHelper(context.Background(), "remove", "--domain-id", dom.DomainID)
	// The drive's cached content copies go with it.
	removeContentCacheForDomain(dom.DomainID)
	_ = a.DB.DeleteFPDataForMount(mountID)
	_ = a.fpAfterDomainChange(rt)
}

// parseFPHelperArgs splits runFPHelper's argv shape
// (cmd --domain-id X --display-name Y) for the shell hook.
func parseFPHelperArgs(args []string) (cmd, domainID, displayName string) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--domain-id":
			if i+1 < len(args) {
				i++
				domainID = args[i]
			}
		case "--display-name":
			if i+1 < len(args) {
				i++
				displayName = args[i]
			}
		default:
			if cmd == "" {
				cmd = args[i]
			}
		}
	}
	return cmd, domainID, displayName
}
