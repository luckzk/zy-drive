// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/version"
)

// menubar.go — the native menu bar's whole data surface,
// aggregated fresh on every menu open (the shell pulls
// GET /api/menu-status; nothing is cached or pushed). One
// struct, human names only: the menu shows drive/task
// names, never internal IDs as display text (IDs ride
// along only so actions can address the right job/mount).
//
// Honesty rules, same as the sync page:
//   - An Agent job whose Agent cannot be reached inside
//     the pull timeout reports running=false and
//     phase="unavailable" — the last observed state is
//     never dressed up as live.
//   - Speeds are the sum of what is actually moving now
//     (running sync jobs' split rates + running manual
//     transfers), not an average over history.

// menuBarProgressTimeout bounds the Agent round-trips in
// one menu pull. The menu must open promptly; an Agent
// that cannot answer inside this window reads as
// unavailable for this open, and the next open retries.
const menuBarProgressTimeout = 3 * time.Second

// menuBarDefaultImageHostFolder mirrors the 图床 page's
// DEFAULT_FOLDER (frontend/src/pages/ImageHost.tsx): the
// folder a mount's uploads land in when the user never
// picked one for it.
const menuBarDefaultImageHostFolder = "ZyDrive图床"

// menuBarRecentImageLimit is how many recent 图床 links
// the menu offers for re-copying.
const menuBarRecentImageLimit = 5

// MenuBarStatus is everything the menu renders, in one
// pull. Slices are always non-nil ([] in JSON, never
// null) so the shell needs no null checks.
type MenuBarStatus struct {
	Version         string               `json:"version"`
	RunningJobs     []MenuBarJob         `json:"runningJobs"`
	UploadBps       int64                `json:"uploadBps"`
	DownloadBps     int64                `json:"downloadBps"`
	MountedCount    int                  `json:"mountedCount"`
	Mounts          []MenuBarMount       `json:"mounts"`
	ExpiredMounts   []MenuBarMount       `json:"expiredMounts"`
	LastSyncAt      string               `json:"lastSyncAt"`
	ActiveTransfers int                  `json:"activeTransfers"`
	Jobs            []MenuBarJob         `json:"jobs"`
	ImageHost       MenuBarImageHost     `json:"imageHost"`
	RecentImages    []MenuBarRecentImage `json:"recentImages"`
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
	ID            string `json:"id"`
	Name          string `json:"name"`
	Phase         string `json:"phase"`
	Percent       int    `json:"percent"`
	Paused        bool   `json:"paused"`
	Running       bool   `json:"running"`
	RunOn         string `json:"runOn"`
	LastSuccessAt string `json:"lastSuccessAt"`
	LastRunAt     string `json:"lastRunAt"`
}

// MenuBarMount is one loaded drive. FPEnabled/FPState
// come from GetFPStatus (state: off / loading /
// enabling / on / on_readonly / system_disabled /
// auth_expired / daemon_offline / error).
type MenuBarMount struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Provider          string `json:"provider"`
	AuthExpired       bool   `json:"authExpired"`
	FPEnabled         bool   `json:"fpEnabled"`
	FPState           string `json:"fpState"`
	SupportsImageHost bool   `json:"supportsImageHost"`
}

// MenuBarImageHost is the configured 图床 target from
// Settings. Configured is true only when MountID names
// a loaded mount that supports image hosting; a stale
// MountID (mount deleted, or no longer supports it)
// keeps MountID/Folder so the frontend can migrate or
// re-pick, with Configured=false and MountName "" when
// the mount is gone. Folder falls back to
// menuBarDefaultImageHostFolder when none is remembered
// for the mount.
type MenuBarImageHost struct {
	Configured bool   `json:"configured"`
	MountID    string `json:"mountId"`
	MountName  string `json:"mountName"`
	Folder     string `json:"folder"`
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

// MenuBarStatus aggregates the menu's data. It never
// errors: a source that fails (Agent unreachable, image
// history unreadable) degrades to its honest empty /
// unavailable shape instead of blanking the whole menu.
func (a *App) MenuBarStatus(ctx context.Context) MenuBarStatus {
	st := MenuBarStatus{
		Version:       version.AppVersion,
		RunningJobs:   []MenuBarJob{},
		Mounts:        []MenuBarMount{},
		ExpiredMounts: []MenuBarMount{},
		Jobs:          []MenuBarJob{},
		RecentImages:  []MenuBarRecentImage{},
	}

	// --- Jobs + progress (local truth + Agent pulls) ---
	jobs := a.ListSyncJobs()
	progressCtx, cancel := context.WithTimeout(ctx, menuBarProgressTimeout)
	progress, _ := a.ListJobProgress(progressCtx)
	cancel()
	progressByID := make(map[string]int, len(progress))
	for i, p := range progress {
		progressByID[p.JobID] = i
	}
	var lastSync *time.Time
	for _, job := range jobs {
		mj := MenuBarJob{
			ID: job.ID, Name: job.Name, Percent: -1,
			RunOn: string(job.RunOn),
		}
		lastRun, lastSuccess := job.LastRunAt, job.LastSuccessAt
		if i, ok := progressByID[job.ID]; ok {
			p := progress[i]
			// The executor's stamps win over the desktop
			// job row (an Agent run finishes over there;
			// ListJobProgress already corrected the row,
			// but prefer the live values when present).
			if p.LastRunAt != nil {
				lastRun = p.LastRunAt
			}
			if p.LastSuccessAt != nil {
				lastSuccess = p.LastSuccessAt
			}
			if p.Unavailable {
				// Never present the stale copy as live:
				// not running, no percent, no speed, and
				// the phase says why.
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
				st.ActiveTransfers++
				switch t.Kind {
				case domain.TransferUpload:
					st.UploadBps += t.SpeedBps
				default: // download and copy (see above)
					st.DownloadBps += t.SpeedBps
				}
			case domain.TransferQueued:
				st.ActiveTransfers++
			}
		}
	}

	// --- Mounts + Finder-mount state ---
	// MountedCount counts drives actually mounted in
	// Finder right now: GetFPStatus rows that are enabled
	// AND in state on / on_readonly. system_disabled
	// (registered but not enabled in macOS), auth_expired
	// and enabling do not count — the drive is not
	// usable in Finder yet/anymore.
	fpByMount := map[string]FPDomainStatus{}
	for _, fp := range a.GetFPStatus() {
		fpByMount[fp.MountID] = fp
		if fp.Enabled && (fp.State == "on" || fp.State == "on_readonly") {
			st.MountedCount++
		}
	}
	mounts := a.ListMounts()
	for _, m := range mounts {
		mm := MenuBarMount{
			ID: m.ID, Name: m.DisplayName, Provider: string(m.Provider),
			AuthExpired:       m.Status == domain.MountAuthExpired,
			FPState:           "off",
			SupportsImageHost: m.Caps.SupportsImageHost,
		}
		if fp, ok := fpByMount[m.ID]; ok {
			mm.FPEnabled = fp.Enabled
			mm.FPState = fp.State
		}
		st.Mounts = append(st.Mounts, mm)
		if mm.AuthExpired {
			st.ExpiredMounts = append(st.ExpiredMounts, mm)
		}
	}

	// --- 图床 target + recent links ---
	settings, _ := a.GetSettings()
	st.ImageHost = menuBarImageHost(settings, mounts)
	st.RecentImages = a.menuBarRecentImages(time.Now())
	return st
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

// menuBarImageHost resolves the Settings 图床 target
// against the loaded mounts (see MenuBarImageHost).
func menuBarImageHost(settings Settings, mounts []*domain.Mount) MenuBarImageHost {
	ih := MenuBarImageHost{
		MountID: settings.ImageHostMountID,
		Folder:  menuBarDefaultImageHostFolder,
	}
	if folder := settings.ImageHostFolders[ih.MountID]; folder != "" {
		ih.Folder = folder
	}
	if ih.MountID == "" {
		return ih
	}
	for _, m := range mounts {
		if m.ID == ih.MountID {
			ih.MountName = m.DisplayName
			ih.Configured = m.Caps.SupportsImageHost
			return ih
		}
	}
	return ih
}

// menuBarRecentImages returns the newest 图床 links that
// are still live (not revoked, not past their expiry),
// capped at menuBarRecentImageLimit. A history read
// failure yields an empty list, never a broken menu.
func (a *App) menuBarRecentImages(now time.Time) []MenuBarRecentImage {
	out := []MenuBarRecentImage{}
	records, err := a.ListImageHostRecords()
	if err != nil {
		return out
	}
	for _, rec := range records {
		if len(out) >= menuBarRecentImageLimit {
			break
		}
		if rec.Revoked || rec.URL == "" {
			continue
		}
		if rec.ExpiresAt != "" {
			if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil && !exp.After(now) {
				continue
			}
		}
		out = append(out, MenuBarRecentImage{
			Name:      rec.Name,
			URL:       rec.URL,
			Markdown:  menuBarMarkdown(rec.Name, rec.URL),
			CreatedAt: rec.CreatedAt,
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

// RunSyncJobByID starts one job now, exactly like the
// sync page's 立即同步： a local job runs as a background
// task on this desktop (StartSyncJobAsync, delete gate
// pauses inside the task for confirmation), an Agent job
// is pushed and triggered on its Agent.
func (a *App) RunSyncJobByID(ctx context.Context, jobID string) error {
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
		return a.StartSyncJobAsync(job, nil, false)
	}
	return a.TriggerAgentJob(ctx, jobID)
}

// PauseAllSyncJobs pauses every job that is running right
// now (local and Agent alike, via ControlSyncJob) and
// returns how many were newly paused. Jobs already
// paused are left alone and not counted. An Agent job
// last observed running whose Agent is now unreachable
// is still attempted — the attempt fails honestly and
// lands in the summary instead of being silently
// skipped. Partial failure returns the count that did
// pause plus one human summary naming each job that did
// not.
func (a *App) PauseAllSyncJobs(ctx context.Context) (int, error) {
	jobs := a.ListSyncJobs()
	nameByID := make(map[string]string, len(jobs))
	for _, j := range jobs {
		nameByID[j.ID] = j.Name
	}
	progressCtx, cancel := context.WithTimeout(ctx, menuBarProgressTimeout)
	progress, _ := a.ListJobProgress(progressCtx)
	cancel()

	paused := 0
	var failures []string
	for _, p := range progress {
		if !p.Running {
			continue
		}
		if p.Paused && !p.Unavailable {
			continue // already held; not newly paused
		}
		if err := a.ControlSyncJob(ctx, p.JobID, "pause"); err != nil {
			failures = append(failures, fmt.Sprintf("「%s」%s",
				nameByID[p.JobID], strings.TrimPrefix(err.Error(), "app: ")))
			continue
		}
		paused++
	}
	if len(failures) > 0 {
		return paused, fmt.Errorf("app: 有 %d 个任务没能暂停：%s",
			len(failures), strings.Join(failures, "；"))
	}
	return paused, nil
}
