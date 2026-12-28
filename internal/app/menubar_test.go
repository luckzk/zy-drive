// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// menuBarFixture builds an App holding: one running local
// job (50%, split rates seeded), one idle local job, one
// Agent job with no Agent configured (unavailable), three
// loaded mounts (image-host target mounted in Finder, one
// auth-expired, one plain), manual transfers in every
// relevant state, a configured 图床 target, and a 图床
// history mixing revoked/expired/live rows.
func menuBarFixture(t *testing.T) *App {
	t.Helper()
	a := newTestApp(t)
	now := time.Now().UTC().Truncate(time.Second)
	older := now.Add(-2 * time.Hour)
	newer := now.Add(-30 * time.Minute)

	jobs := []*domain.SyncJob{
		{ID: "job-run", Name: "照片同步", RunOn: domain.RunOnLocal, Enabled: true,
			LastRunAt: &older, LastSuccessAt: &older, CreatedAt: older, UpdatedAt: older},
		{ID: "job-idle", Name: "文档备份", RunOn: domain.RunOnLocal, Enabled: true,
			CreatedAt: older, UpdatedAt: older},
		{ID: "job-agent", Name: "服务器任务", RunOn: domain.RunOnAgent, Enabled: true,
			LastRunAt: &newer, LastSuccessAt: &newer, CreatedAt: older, UpdatedAt: older},
	}
	for _, j := range jobs {
		if err := a.DB.SaveSyncJob(j); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", j.ID, err)
		}
	}
	// Live local progress for job-run: 5/10 items, split
	// counters seeded so the sampler reports ~1 MB/s down
	// and ~0.5 MB/s up over the trailing window.
	a.initLocalProgress("job-run", 10, 4_000_000)
	a.markJobRunning("job-run", true)
	a.runningMu.Lock()
	p := a.localProgress["job-run"]
	p.done = 5
	p.bytesDone = 1_000_000
	p.phases.Down = 2_000_000
	p.phases.Up = 1_000_000
	p.sampler.RecordPhases(now.Add(-2*time.Second), 0, 0, 0)
	p.sampler.RecordPhases(now, 1_000_000, 2_000_000, 1_000_000)
	a.runningMu.Unlock()

	mounts := []*domain.Mount{
		{ID: "mnt-od", DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive,
			Status: domain.MountOK, Caps: domain.Caps{SupportsImageHost: true, SupportsFileProvider: true},
			CreatedAt: older, UpdatedAt: older},
		{ID: "mnt-exp", DisplayName: "过期盘", Provider: domain.ProviderDropbox,
			Status: domain.MountAuthExpired, Caps: domain.Caps{SupportsFileProvider: true},
			CreatedAt: older, UpdatedAt: older},
		{ID: "mnt-s3", DisplayName: "图床桶", Provider: domain.ProviderS3,
			Status: domain.MountOK, Caps: domain.Caps{SupportsImageHost: true},
			CreatedAt: older, UpdatedAt: older},
	}
	for _, m := range mounts {
		a.setHandle(m.ID, MountHandle{Mount: m})
	}
	// Finder-mount domains: target on, expired drive's
	// domain still registered "on" (GetFPStatus derives
	// auth_expired live; it must not count as mounted).
	for _, d := range []*cache.FPDomain{
		{DomainID: "dom-od", MountID: "mnt-od", DisplayName: "我的 OneDrive", State: "on", CreatedAt: older, UpdatedAt: older},
		{DomainID: "dom-exp", MountID: "mnt-exp", DisplayName: "过期盘", State: "on", CreatedAt: older, UpdatedAt: older},
	} {
		if err := a.DB.UpsertFPDomain(d); err != nil {
			t.Fatalf("UpsertFPDomain %s: %v", d.DomainID, err)
		}
	}

	// Manual transfers: running upload/download/copy, one
	// queued, one done (excluded everywhere).
	transfers := []struct {
		id     string
		kind   domain.TransferKind
		status domain.TransferStatus
		speed  int64
	}{
		{"tr-up", domain.TransferUpload, domain.TransferRunning, 300},
		{"tr-down", domain.TransferDownload, domain.TransferRunning, 200},
		{"tr-copy", domain.TransferCopy, domain.TransferRunning, 100},
		{"tr-queue", domain.TransferDownload, domain.TransferQueued, 0},
		{"tr-done", domain.TransferDownload, domain.TransferCompleted, 999},
	}
	for _, tr := range transfers {
		if err := a.Queue.Enqueue(&domain.Transfer{
			ID: tr.id, Kind: tr.kind, Status: domain.TransferQueued,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", tr.id, err)
		}
		if tr.status != domain.TransferQueued {
			if err := a.Queue.SetStatus(tr.id, tr.status, ""); err != nil {
				t.Fatalf("SetStatus %s: %v", tr.id, err)
			}
		}
		if tr.speed > 0 {
			a.Queue.RecordProgress(tr.id, 1024, tr.speed)
		}
	}

	// 图床 target via the settings flow.
	s, err := a.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	s.ImageHostMountID = "mnt-od"
	s.ImageHostFolders = map[string]string{"mnt-od": "图片/图床"}
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}

	// 图床 history, newest first: revoked and expired rows
	// must be skipped, then live rows fill the 5 slots.
	links := []cache.ImageHostLink{
		{ID: "img-revoked", MountID: "mnt-od", Ref: "revoked.png", Name: "revoked.png", DirectURL: "https://x/revoked.png",
			Revoked: true, CreatedAt: now},
		{ID: "img-expired", MountID: "mnt-od", Ref: "expired.png", Name: "expired.png", DirectURL: "https://x/expired.png",
			CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Hour)},
		{ID: "img-1", MountID: "mnt-od", Ref: "a.png", Name: `a[b]\c.png`, DirectURL: "https://x/a(1).png",
			CreatedAt: now.Add(-2 * time.Minute)},
	}
	for i := 2; i <= 6; i++ {
		links = append(links, cache.ImageHostLink{
			ID: "img-" + string(rune('0'+i)), MountID: "mnt-od", Ref: "p" + string(rune('0'+i)) + ".png",
			Name:      "p" + string(rune('0'+i)) + ".png",
			DirectURL: "https://x/p" + string(rune('0'+i)) + ".png",
			CreatedAt: now.Add(-time.Duration(i+1) * time.Minute),
		})
	}
	for _, l := range links {
		if err := a.DB.RecordImageHostLink(l); err != nil {
			t.Fatalf("RecordImageHostLink %s: %v", l.ID, err)
		}
		// RecordImageHostLink upserts per mount+ref; the
		// revoked flag is set through the revoke path in
		// production, so flip it directly here.
		if l.Revoked {
			if _, err := a.DB.SQL.Exec(
				`UPDATE image_host_links SET revoked = 1 WHERE id = ?`, l.ID); err != nil {
				t.Fatalf("mark revoked: %v", err)
			}
		}
	}
	return a
}

func TestMenuBarStatusAggregates(t *testing.T) {
	a := menuBarFixture(t)
	st := a.MenuBarStatus(context.Background())

	if st.Version == "" {
		t.Fatal("version empty")
	}
	if len(st.Jobs) != 3 {
		t.Fatalf("jobs = %d, want 3 (%+v)", len(st.Jobs), st.Jobs)
	}
	byID := map[string]MenuBarJob{}
	for _, j := range st.Jobs {
		byID[j.ID] = j
	}
	run := byID["job-run"]
	if !run.Running || run.Paused || run.Phase != "transferring" || run.Percent != 50 || run.RunOn != "local" {
		t.Fatalf("running job = %+v, want running transferring 50%% local", run)
	}
	if run.LastSuccessAt == "" || run.LastRunAt == "" {
		t.Fatalf("running job stamps empty: %+v", run)
	}
	idle := byID["job-idle"]
	if idle.Running || idle.Percent != -1 || idle.LastSuccessAt != "" {
		t.Fatalf("idle job = %+v, want not running, percent -1, no success stamp", idle)
	}
	agent := byID["job-agent"]
	if agent.Running || agent.Phase != "unavailable" || agent.Percent != -1 {
		t.Fatalf("agent job = %+v, want running=false phase=unavailable percent=-1", agent)
	}
	if len(st.RunningJobs) != 1 || st.RunningJobs[0].ID != "job-run" {
		t.Fatalf("runningJobs = %+v, want only job-run", st.RunningJobs)
	}
	// The fixture Agent job names no Agent at all: that is
	// agent-missing (known config problem), not unavailable
	// (Agent exists but unreachable). The expired drive
	// still wins the header.
	if st.UnavailableJobs != 0 || st.AgentMissingJobs != 1 || st.FailedJobs != 0 {
		t.Fatalf("unavailable=%d missing=%d failed=%d, want 0/1/0",
			st.UnavailableJobs, st.AgentMissingJobs, st.FailedJobs)
	}
	if st.Header.State != "expired" || st.Header.Tone != "orange" {
		t.Fatalf("header = %+v, want expired/orange", st.Header)
	}
	if agent.State != "agent-missing" || agent.CanRun {
		t.Fatalf("agent job state = %q canRun=%v, want agent-missing/false", agent.State, agent.CanRun)
	}
	if idle.State != "never-ran" || !idle.CanRun {
		t.Fatalf("idle job state = %q canRun=%v, want never-ran/true", idle.State, idle.CanRun)
	}
	if st.PausableJobs != 1 {
		t.Fatalf("pausableJobs = %d, want 1 (the running local job)", st.PausableJobs)
	}
	// LastSyncAt is the newest success across jobs (the
	// Agent job's, even though its Agent is unreachable —
	// the stamp is a recorded fact, not live state).
	if st.LastSyncAt != agent.LastSuccessAt || st.LastSyncAt == "" {
		t.Fatalf("lastSyncAt = %q, want agent job's %q", st.LastSyncAt, agent.LastSuccessAt)
	}

	// Speeds: job split rates (~1MB/s down, ~0.5MB/s up
	// from the seeded sampler) + running transfers
	// (download 200 + copy 100 counted as download,
	// upload 300). Ranges, because the sampler averages
	// over its trailing window.
	if st.DownloadBps < 600_000 || st.UploadBps < 300_000 {
		t.Fatalf("speeds down=%d up=%d, want job rates included (seeded ~2MB/1MB over the window)", st.DownloadBps, st.UploadBps)
	}
	if st.ActiveTransfers != 4 {
		t.Fatalf("activeTransfers = %d, want 4 (3 running + 1 queued)", st.ActiveTransfers)
	}

	if len(st.Mounts) != 3 {
		t.Fatalf("mounts = %d, want 3", len(st.Mounts))
	}
	mountByID := map[string]MenuBarMount{}
	for _, m := range st.Mounts {
		mountByID[m.ID] = m
	}
	od := mountByID["mnt-od"]
	if od.AuthExpired || !od.SupportsImageHost || !od.FPEnabled ||
		(od.FPState != "on" && od.FPState != "on_readonly") {
		t.Fatalf("onedrive mount = %+v, want mounted image-host drive", od)
	}
	exp := mountByID["mnt-exp"]
	if !exp.AuthExpired || exp.FPState != "auth_expired" {
		t.Fatalf("expired mount = %+v, want authExpired + fpState auth_expired", exp)
	}
	if len(st.ExpiredMounts) != 1 || st.ExpiredMounts[0].ID != "mnt-exp" {
		t.Fatalf("expiredMounts = %+v, want only mnt-exp", st.ExpiredMounts)
	}
	// Only the OneDrive is actually mounted in Finder;
	// the auth-expired domain does not count.
	if st.MountedCount != 1 {
		t.Fatalf("mountedCount = %d, want 1", st.MountedCount)
	}
	if s3 := mountByID["mnt-s3"]; s3.FPEnabled || s3.FPState != "off" || !s3.SupportsImageHost {
		t.Fatalf("s3 mount = %+v, want fp off + supportsImageHost", s3)
	}

	ih := st.ImageHost
	if !ih.Configured || ih.MountID != "mnt-od" || ih.MountName != "我的 OneDrive" || ih.Folder != "图片/图床" {
		t.Fatalf("imageHost = %+v, want configured mnt-od 图片/图床", ih)
	}

	if len(st.RecentImages) != 5 {
		t.Fatalf("recentImages = %d, want 5 (revoked/expired skipped)", len(st.RecentImages))
	}
	first := st.RecentImages[0]
	if first.Name != `a[b]\c.png` {
		t.Fatalf("first recent = %+v, want the bracket name first", first)
	}
	if want := `![a\[b\]\\c.png](https://x/a%281%29.png)`; first.Markdown != want {
		t.Fatalf("markdown = %q, want %q", first.Markdown, want)
	}
	for _, img := range st.RecentImages {
		if img.Name == "revoked.png" || img.Name == "expired.png" {
			t.Fatalf("recentImages leaked %s", img.Name)
		}
	}
}

func TestMenuBarStatusEmptyAndStaleTarget(t *testing.T) {
	a := newTestApp(t)
	st := a.MenuBarStatus(context.Background())
	// Slices are [] in JSON, never null.
	if st.RunningJobs == nil || st.Mounts == nil || st.ExpiredMounts == nil ||
		st.Jobs == nil || st.RecentImages == nil {
		t.Fatalf("empty status has nil slices: %+v", st)
	}
	if st.LastSyncAt != "" || st.MountedCount != 0 || st.ActiveTransfers != 0 {
		t.Fatalf("empty status = %+v", st)
	}
	if st.ImageHost.Configured || st.ImageHost.MountID != "" ||
		st.ImageHost.Folder != menuBarDefaultImageHostFolder ||
		st.ImageHost.Status != "none" {
		t.Fatalf("unset imageHost = %+v, want unconfigured/none + default folder", st.ImageHost)
	}

	// Stale target: mount deleted since it was picked —
	// mountId/folder are kept for migration, configured
	// drops to false.
	s, _ := a.GetSettings()
	s.ImageHostMountID = "mnt-gone"
	s.ImageHostFolders = map[string]string{"mnt-gone": "旧文件夹"}
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	st = a.MenuBarStatus(context.Background())
	if st.ImageHost.Configured || st.ImageHost.MountID != "mnt-gone" ||
		st.ImageHost.MountName != "" || st.ImageHost.Folder != "旧文件夹" ||
		st.ImageHost.Status != "missing" {
		t.Fatalf("stale imageHost = %+v, want kept id/folder, unconfigured/missing", st.ImageHost)
	}

	// Mount exists but does not support image hosting.
	a.setHandle("mnt-local", MountHandle{Mount: &domain.Mount{
		ID: "mnt-local", DisplayName: "本地盘", Provider: domain.ProviderLocal,
		Status: domain.MountOK,
	}})
	s, _ = a.GetSettings()
	s.ImageHostMountID = "mnt-local"
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	st = a.MenuBarStatus(context.Background())
	if st.ImageHost.Configured || st.ImageHost.MountName != "本地盘" ||
		st.ImageHost.Folder != menuBarDefaultImageHostFolder ||
		st.ImageHost.Status != "missing" {
		t.Fatalf("unsupported imageHost = %+v, want named, unconfigured/missing, default folder", st.ImageHost)
	}
}

func TestMenuBarPercent(t *testing.T) {
	cases := []struct {
		done, total           int
		bytesDone, totalBytes int64
		phase                 string
		want                  int
	}{
		{0, 0, 0, 0, "scanning", -1},
		{5, 10, 0, 0, "transferring", 50},
		{0, 0, 25, 100, "transferring", 25},
		{12, 10, 0, 0, "transferring", 100},
		{0, 0, 0, 0, "done", 100},
		{3, 10, 0, 0, "failed", 30},
	}
	for _, c := range cases {
		if got := menuBarPercent(c.done, c.total, c.bytesDone, c.totalBytes, c.phase); got != c.want {
			t.Errorf("menuBarPercent(%d,%d,%d,%d,%q) = %d, want %d",
				c.done, c.total, c.bytesDone, c.totalBytes, c.phase, got, c.want)
		}
	}
}

func TestRunSyncJobByIDUnknownAndPauseAll(t *testing.T) {
	a := menuBarFixture(t)
	if err := a.RunSyncJobByID(context.Background(), "no-such-job"); err == nil ||
		!strings.Contains(err.Error(), "找不到这个同步任务") {
		t.Fatalf("RunSyncJobByID unknown: err = %v", err)
	}

	// job-run is running locally but has no registered
	// control in this fixture, so pausing it fails
	// honestly; the unavailable Agent job is not
	// attempted and counts as unknown, never as paused.
	// Result: 0 paused, 1 unknown + a human summary
	// naming the job and the unknown remainder.
	paused, unknown, err := a.PauseAllSyncJobs(context.Background())
	if paused != 0 || unknown != 1 || err == nil ||
		!strings.Contains(err.Error(), "照片同步") ||
		!strings.Contains(err.Error(), "没能确认是否已暂停") {
		t.Fatalf("PauseAllSyncJobs = %d, %d, %v; want 0, 1 + summary naming 照片同步/没能确认",
			paused, unknown, err)
	}

	// With a control registered the pause lands. The
	// unknown Agent job still makes the result not-ok —
	// "已暂停全部" must not be claimed over it.
	_, gate, cleanup := a.ensureJobControl(context.Background(), "job-run")
	defer cleanup()
	paused, unknown, err = a.PauseAllSyncJobs(context.Background())
	if paused != 1 || unknown != 1 || err == nil || !gate.Paused() ||
		!strings.Contains(err.Error(), "没能确认是否已暂停") {
		t.Fatalf("PauseAllSyncJobs = %d, %d, %v, gate paused=%v; want 1, 1, 没能确认 error, true",
			paused, unknown, err, gate.Paused())
	}
	// A second pause-all counts nothing new (already
	// held is not newly paused); unknown stays unknown.
	paused, unknown, err = a.PauseAllSyncJobs(context.Background())
	if paused != 0 || unknown != 1 || err == nil {
		t.Fatalf("second PauseAllSyncJobs = %d, %d, %v; want 0, 1, 没能确认 error", paused, unknown, err)
	}
	// The menu now shows the job paused but still running.
	st := a.MenuBarStatus(context.Background())
	if len(st.RunningJobs) != 1 || !st.RunningJobs[0].Paused {
		t.Fatalf("runningJobs after pause = %+v, want job-run paused", st.RunningJobs)
	}
}

// TestMenuBarStatusCounts: failedJobs counts a phase-failed
// Agent job and a stamp-failed local job; a cancelled run
// (stamp not-OK, phase cancelled), a running job whose
// previous run failed, and a never-ran job do not count;
// an unreachable job is unavailable, never failed.
func TestMenuBarStatusCounts(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC().Truncate(time.Second)
	last := now.Add(-time.Hour)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/health":
			_ = json.NewEncoder(w).Encode(agentapi.HealthResponse{
				Online: true, ProtocolVersion: agentapi.ProtocolVersion,
				EngineVersion: agentapi.EngineVersion, Time: now,
			})
		case strings.Contains(r.URL.Path, "/job-failed/"):
			_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
				JobID: "job-failed", Phase: "failed",
				LastRunAt: &last, LastRunOK: false,
			})
		case strings.Contains(r.URL.Path, "/job-cancelled/"):
			_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
				JobID: "job-cancelled", Phase: "cancelled",
				LastRunAt: &last, LastRunOK: false,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "服务器甲", Address: srv.URL}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	if err := a.AddAgent(&domain.Agent{ID: "ag-dead", Name: "死机", Address: "http://127.0.0.1:1"}); err != nil {
		t.Fatalf("AddAgent dead: %v", err)
	}
	jobs := []*domain.SyncJob{
		{ID: "job-failed", Name: "失败任务", RunOn: domain.RunOnAgent, AgentID: "ag-1", Enabled: true},
		{ID: "job-cancelled", Name: "取消任务", RunOn: domain.RunOnAgent, AgentID: "ag-1", Enabled: true},
		{ID: "job-stamp-failed", Name: "本地失败", RunOn: domain.RunOnLocal, Enabled: true,
			LastRunAt: &last, LastRunOK: false},
		{ID: "job-running", Name: "运行中", RunOn: domain.RunOnLocal, Enabled: true,
			LastRunAt: &last, LastRunOK: false},
		{ID: "job-never", Name: "没跑过", RunOn: domain.RunOnLocal, Enabled: true},
		{ID: "job-unavailable", Name: "连不上", RunOn: domain.RunOnAgent, AgentID: "ag-dead", Enabled: true,
			LastRunAt: &last, LastRunOK: false},
		{ID: "job-missing", Name: "找不到", RunOn: domain.RunOnAgent, AgentID: "ag-gone", Enabled: true,
			LastRunAt: &last, LastRunOK: false},
	}
	for _, j := range jobs {
		j.CreatedAt, j.UpdatedAt = last, last
		if err := a.DB.SaveSyncJob(j); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", j.ID, err)
		}
	}
	a.initLocalProgress("job-running", 10, 1000)
	a.markJobRunning("job-running", true)

	st := a.MenuBarStatus(context.Background())
	if st.UnavailableJobs != 1 || st.AgentMissingJobs != 1 {
		t.Fatalf("unavailable=%d missing=%d, want 1/1 (%+v)",
			st.UnavailableJobs, st.AgentMissingJobs, st.Jobs)
	}
	if st.NeverRanJobs != 1 || st.CancelledJobs != 1 || st.PausableJobs != 1 {
		t.Fatalf("never=%d cancelled=%d pausable=%d, want 1/1/1",
			st.NeverRanJobs, st.CancelledJobs, st.PausableJobs)
	}
	if st.FailedJobs != 2 {
		t.Fatalf("failedJobs = %d, want 2 (phase-failed + stamp-failed; cancelled/running/never/unavailable excluded) jobs=%+v",
			st.FailedJobs, st.Jobs)
	}
}

// TestMenuBarImageHostRootFolder: a remembered empty folder
// is the mount root the user picked and must survive; only
// a missing key falls back to the default folder.
func TestMenuBarImageHostRootFolder(t *testing.T) {
	a := newTestApp(t)
	a.setHandle("mnt-od", MountHandle{Mount: &domain.Mount{
		ID: "mnt-od", DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, Caps: domain.Caps{SupportsImageHost: true},
	}})
	save := func(folders map[string]string) {
		t.Helper()
		s, err := a.GetSettings()
		if err != nil {
			t.Fatalf("GetSettings: %v", err)
		}
		s.ImageHostMountID = "mnt-od"
		s.ImageHostFolders = folders
		if err := a.SaveSettings(s); err != nil {
			t.Fatalf("SaveSettings: %v", err)
		}
	}
	save(map[string]string{"mnt-od": ""})
	if ih := a.MenuBarImageHostTarget(); !ih.Configured || ih.Folder != "" || ih.MountName != "我的 OneDrive" {
		t.Fatalf("root-folder target = %+v, want configured, folder \"\" (root)", ih)
	}
	if ih := a.MenuBarStatus(context.Background()).ImageHost; ih.Folder != "" {
		t.Fatalf("status imageHost folder = %q, want \"\" (root)", ih.Folder)
	}
	save(map[string]string{})
	if ih := a.MenuBarImageHostTarget(); ih.Folder != menuBarDefaultImageHostFolder {
		t.Fatalf("unset-folder target = %+v, want default folder %q", ih, menuBarDefaultImageHostFolder)
	}
	save(map[string]string{"mnt-od": "图片"})
	if ih := a.MenuBarImageHostTarget(); ih.Folder != "图片" {
		t.Fatalf("named-folder target = %+v, want 图片", ih)
	}
}

// TestMenuBarLightAndImageHostSkipBroker: the light poll
// and the 图床-target pull never touch the FP broker hook.
func TestMenuBarLightAndImageHostSkipBroker(t *testing.T) {
	a := newTestApp(t)
	var hookCalls atomic.Int32
	a.SetFPDomainHook(func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error) {
		hookCalls.Add(1)
		return nil, nil
	})
	a.setHandle("mnt-exp", MountHandle{Mount: &domain.Mount{
		ID: "mnt-exp", DisplayName: "过期盘", Provider: domain.ProviderDropbox,
		Status: domain.MountAuthExpired, Caps: domain.Caps{SupportsFileProvider: true},
	}})
	a.setHandle("mnt-ok", MountHandle{Mount: &domain.Mount{
		ID: "mnt-ok", DisplayName: "好盘", Provider: domain.ProviderS3,
		Status: domain.MountOK, Caps: domain.Caps{SupportsImageHost: true},
	}})
	light := a.MenuBarStatusLight()
	if light.Version == "" || len(light.ExpiredMounts) != 1 || light.ExpiredMounts[0].ID != "mnt-exp" {
		t.Fatalf("light = %+v, want version + only mnt-exp", light)
	}
	if light.ExpiredMounts[0].FPState != "" || light.ExpiredMounts[0].FPEnabled {
		t.Fatalf("light expired mount = %+v, want FP not queried (fpState \"\")", light.ExpiredMounts[0])
	}
	_ = a.MenuBarImageHostTarget()
	if n := hookCalls.Load(); n != 0 {
		t.Fatalf("FP hook called %d times by light/image-host pulls, want 0", n)
	}
}

// TestMenuBarStatusSingleflightAndCache: concurrent pulls
// merge into one aggregation (one broker call), a completed
// pull is reused inside the TTL, and after the TTL the
// next pull recomputes.
func TestMenuBarStatusSingleflightAndCache(t *testing.T) {
	a := newTestApp(t)
	var hookCalls atomic.Int32
	a.SetFPDomainHook(func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error) {
		hookCalls.Add(1)
		time.Sleep(250 * time.Millisecond)
		return []FPSystemDomain{}, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = a.MenuBarStatus(context.Background())
		}()
	}
	wg.Wait()
	if n := hookCalls.Load(); n != 1 {
		t.Fatalf("broker calls for 5 concurrent pulls = %d, want 1 (singleflight)", n)
	}
	_ = a.MenuBarStatus(context.Background())
	if n := hookCalls.Load(); n != 1 {
		t.Fatalf("broker calls inside cache TTL = %d, want still 1 (cached)", n)
	}
	a.menuStatusMu.Lock()
	a.menuStatusCachedAt = time.Now().Add(-menuBarCacheTTL - time.Second)
	a.menuStatusMu.Unlock()
	_ = a.MenuBarStatus(context.Background())
	if n := hookCalls.Load(); n != 2 {
		t.Fatalf("broker calls after cache TTL = %d, want 2 (recomputed)", n)
	}
}

// TestMenuBarStatusSlowBrokerUnknownAndCancel: a broker
// that does not answer inside the short FP timeout reads
// as state "unknown" (not mounted) without hanging the
// pull; caller cancellation abandons the wait promptly
// and does not poison the cache.
func TestMenuBarStatusSlowBrokerUnknownAndCancel(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	a.setHandle("mnt-od", MountHandle{Mount: &domain.Mount{
		ID: "mnt-od", DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, Caps: domain.Caps{SupportsFileProvider: true},
		FPEnabled: true, CreatedAt: now, UpdatedAt: now,
	}})
	if err := a.DB.UpsertFPDomain(&cache.FPDomain{
		DomainID: "dom-od", MountID: "mnt-od", DisplayName: "我的 OneDrive",
		State: "on", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertFPDomain: %v", err)
	}
	release := make(chan struct{})
	var hookCalls atomic.Int32
	a.SetFPDomainHook(func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error) {
		hookCalls.Add(1)
		<-release // ignore ctx entirely, like a stuck broker
		return []FPSystemDomain{{ID: "dom-od", DisplayName: "我的 OneDrive", UserEnabled: true}}, nil
	})

	start := time.Now()
	st := a.MenuBarStatus(context.Background())
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("slow-broker pull took %v, want bounded by the %v FP timeout", elapsed, menuBarFPTimeout)
	}
	if len(st.Mounts) != 1 || st.Mounts[0].FPState != "unknown" || st.MountedCount != 0 {
		t.Fatalf("slow-broker status mounts=%+v mounted=%d, want fpState unknown, mountedCount 0",
			st.Mounts, st.MountedCount)
	}

	// Caller cancellation cuts the wait well before the FP
	// timeout, and the cut-short result is not cached: the
	// next pull asks the broker again.
	a.invalidateMenuStatusCache()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan MenuBarStatus, 1)
	start = time.Now()
	go func() { done <- a.MenuBarStatus(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("cancelled pull took %v, want prompt abandonment of the broker wait", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled pull did not return")
	}
	before := hookCalls.Load()
	close(release)
	st = a.MenuBarStatus(context.Background())
	if hookCalls.Load() == before {
		t.Fatal("pull after cancellation served the cut-short result from cache")
	}
	if len(st.Mounts) != 1 || st.Mounts[0].FPState != "on" || st.MountedCount != 1 {
		t.Fatalf("recovered status mounts=%+v mounted=%d, want on/1", st.Mounts, st.MountedCount)
	}
}

// TestMenuActionErrorsSanitized: run-job / pause failures
// name the job and Agent in human copy and never leak the
// job ID, Agent address, or raw network error; the raw
// error still reaches the log.
func TestMenuActionErrorsSanitized(t *testing.T) {
	a := newTestApp(t)
	logs := captureLog(t)
	if err := a.AddAgent(&domain.Agent{
		ID: "ag-secret", Name: "服务器甲", Address: "http://127.0.0.1:1",
	}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	job := &domain.SyncJob{
		ID: "job-secret-id-123", Name: "照片同步", RunOn: domain.RunOnAgent,
		AgentID: "ag-secret", Enabled: true,
		SrcMount: "mnt-1", DstMount: "mnt-2", Direction: domain.DirectionCopy,
	}
	if err := a.DB.SaveSyncJob(job); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	err := a.RunSyncJobByID(context.Background(), job.ID)
	if err == nil {
		t.Fatal("RunSyncJobByID against a dead Agent succeeded")
	}
	for _, leak := range []string{"job-secret-id-123", "127.0.0.1", "dial", "connection refused", "ag-secret"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("run-job error leaks %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "照片同步") || !strings.Contains(err.Error(), "服务器甲") {
		t.Fatalf("run-job error = %v, want job + Agent names", err)
	}
	if !strings.Contains(logs.String(), "127.0.0.1") {
		t.Fatalf("raw run-job error missing from log: %q", logs.String())
	}
}

// TestPauseAllFailureSanitized: a known-running Agent job
// whose pause round-trip fails reports paused=0/unknown=0
// with human copy naming job + Agent; the raw control
// error (path with job ID, body with an IP) stays in the
// log only.
func TestPauseAllFailureSanitized(t *testing.T) {
	a := newTestApp(t)
	logs := captureLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/health":
			_ = json.NewEncoder(w).Encode(agentapi.HealthResponse{
				Online: true, ProtocolVersion: agentapi.ProtocolVersion,
				EngineVersion: agentapi.EngineVersion, Time: time.Now().UTC(),
			})
		case strings.HasSuffix(r.URL.Path, "/progress"):
			_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
				JobID: "job-secret-id-456", Running: true, Phase: "transferring",
			})
		case strings.HasSuffix(r.URL.Path, "/control"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("dial tcp 203.0.113.7:9999: connection refused"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "服务器乙", Address: srv.URL}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	if err := a.DB.SaveSyncJob(&domain.SyncJob{
		ID: "job-secret-id-456", Name: "文档备份", RunOn: domain.RunOnAgent,
		AgentID: "ag-1", Enabled: true, SrcMount: "mnt-1", DstMount: "mnt-2",
		Direction: domain.DirectionCopy,
	}); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	paused, unknown, err := a.PauseAllSyncJobs(context.Background())
	if paused != 0 || unknown != 0 || err == nil {
		t.Fatalf("PauseAllSyncJobs = %d, %d, %v; want 0, 0, failure", paused, unknown, err)
	}
	for _, leak := range []string{"job-secret-id-456", "203.0.113.7", "dial", "connection refused", "/api/jobs/"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("pause error leaks %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "文档备份") || !strings.Contains(err.Error(), "服务器乙") {
		t.Fatalf("pause error = %v, want job + Agent names", err)
	}
	if !strings.Contains(logs.String(), "203.0.113.7") {
		t.Fatalf("raw pause error missing from log: %q", logs.String())
	}
}

// TestMenuBarImageHostExpiredAndDefaultHealthy: a
// remembered target whose auth expired resolves
// "expired" (named, unconfigured — never silently
// switched), and the never-picked default skips an
// expired first drive for the first healthy one; with
// only expired drives the default is "expired", not a
// configured upload into a dead token.
func TestMenuBarImageHostExpiredAndDefaultHealthy(t *testing.T) {
	a := newTestApp(t)
	a.setHandle("mnt-exp", MountHandle{Mount: &domain.Mount{
		ID: "mnt-exp", DisplayName: "过期图床盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountAuthExpired, Caps: domain.Caps{SupportsImageHost: true},
	}})
	a.setHandle("mnt-ok", MountHandle{Mount: &domain.Mount{
		ID: "mnt-ok", DisplayName: "健康图床盘", Provider: domain.ProviderS3,
		PublicDomain: "img.example.com",
		Status:       domain.MountOK, Caps: domain.Caps{SupportsImageHost: true},
	}})

	// Never picked: default is the healthy drive, not the
	// expired first one.
	if ih := a.MenuBarImageHostTarget(); ih.Status != "default" || !ih.Configured ||
		ih.MountID != "mnt-ok" || ih.MountName != "健康图床盘" {
		t.Fatalf("default target = %+v, want default/configured 健康图床盘", ih)
	}

	// Remembered expired target: named, unconfigured, and
	// NOT silently switched to the healthy drive.
	s, err := a.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	s.ImageHostMountID = "mnt-exp"
	if err := a.SaveSettings(s); err != nil {
		t.Fatalf("SaveSettings: %v", err)
	}
	if ih := a.MenuBarImageHostTarget(); ih.Status != "expired" || ih.Configured ||
		ih.MountID != "mnt-exp" || ih.MountName != "过期图床盘" {
		t.Fatalf("remembered expired target = %+v, want expired/unconfigured 过期图床盘", ih)
	}

	// Only expired drives, never picked: expired, named.
	b := newTestApp(t)
	b.setHandle("mnt-exp", MountHandle{Mount: &domain.Mount{
		ID: "mnt-exp", DisplayName: "过期图床盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountAuthExpired, Caps: domain.Caps{SupportsImageHost: true},
	}})
	if ih := b.MenuBarImageHostTarget(); ih.Status != "expired" || ih.Configured ||
		ih.MountName != "过期图床盘" {
		t.Fatalf("only-expired default = %+v, want expired/unconfigured named", ih)
	}
}

// TestMenuBarFinderListingErrorAndLoading: error /
// daemon_offline domains stay FPListed (the Finder
// submenu must not drop exactly the drives the header
// reports as mount errors), and a persisted drive still
// loading is listed as Loading instead of absent.
func TestMenuBarFinderListingErrorAndLoading(t *testing.T) {
	a := newTestApp(t)
	now := time.Now().UTC()
	a.setHandle("mnt-err", MountHandle{Mount: &domain.Mount{
		ID: "mnt-err", DisplayName: "挂载失败盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, Caps: domain.Caps{SupportsFileProvider: true},
		CreatedAt: now, UpdatedAt: now,
	}})
	a.setHandle("mnt-off", MountHandle{Mount: &domain.Mount{
		ID: "mnt-off", DisplayName: "后台没跑盘", Provider: domain.ProviderDropbox,
		Status: domain.MountOK, Caps: domain.Caps{SupportsFileProvider: true},
		CreatedAt: now, UpdatedAt: now,
	}})
	for _, d := range []*cache.FPDomain{
		{DomainID: "dom-err", MountID: "mnt-err", DisplayName: "挂载失败盘", State: "error", CreatedAt: now, UpdatedAt: now},
		{DomainID: "dom-off", MountID: "mnt-off", DisplayName: "后台没跑盘", State: "daemon_offline", CreatedAt: now, UpdatedAt: now},
	} {
		if err := a.DB.UpsertFPDomain(d); err != nil {
			t.Fatalf("UpsertFPDomain %s: %v", d.DomainID, err)
		}
	}
	// Persisted but not loaded (still loading at startup),
	// with a mount domain: listed as a loading placeholder.
	if err := a.DB.SaveMount(&domain.Mount{
		ID: "mnt-loading", DisplayName: "加载中盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, CreatedAt: now, UpdatedAt: now,
	}, nil); err != nil {
		t.Fatalf("SaveMount loading: %v", err)
	}
	if err := a.DB.UpsertFPDomain(&cache.FPDomain{
		DomainID: "dom-loading", MountID: "mnt-loading", DisplayName: "加载中盘",
		State: "on", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertFPDomain loading: %v", err)
	}

	st := a.MenuBarStatus(context.Background())
	byID := map[string]MenuBarMount{}
	for _, m := range st.Mounts {
		byID[m.ID] = m
	}
	if m := byID["mnt-err"]; !m.FPListed || m.FPState != "error" || m.FPEnabled {
		t.Fatalf("error mount = %+v, want fpListed, state error, switch off", m)
	}
	if m := byID["mnt-off"]; !m.FPListed || m.FPState != "daemon_offline" {
		t.Fatalf("daemon_offline mount = %+v, want fpListed daemon_offline", m)
	}
	if m, ok := byID["mnt-loading"]; !ok || !m.Loading || !m.FPListed {
		t.Fatalf("loading mount = %+v (present %v), want listed Loading placeholder", m, ok)
	}
	if st.MountErrorCount != 2 {
		t.Fatalf("mountErrorCount = %d, want 2 (error + daemon_offline)", st.MountErrorCount)
	}
}
