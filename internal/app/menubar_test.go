// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"strings"
	"testing"
	"time"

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
		st.ImageHost.Folder != menuBarDefaultImageHostFolder {
		t.Fatalf("unset imageHost = %+v, want unconfigured + default folder", st.ImageHost)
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
		st.ImageHost.MountName != "" || st.ImageHost.Folder != "旧文件夹" {
		t.Fatalf("stale imageHost = %+v, want kept id/folder, unconfigured", st.ImageHost)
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
		st.ImageHost.Folder != menuBarDefaultImageHostFolder {
		t.Fatalf("unsupported imageHost = %+v, want named, unconfigured, default folder", st.ImageHost)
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
	// honestly; the unavailable Agent job was never
	// observed running, so it is not attempted. Result:
	// 0 paused + a human summary naming the job.
	paused, err := a.PauseAllSyncJobs(context.Background())
	if paused != 0 || err == nil || !strings.Contains(err.Error(), "照片同步") {
		t.Fatalf("PauseAllSyncJobs = %d, %v; want 0 + summary naming 照片同步", paused, err)
	}

	// With a control registered the pause lands, and a
	// second pause-all counts nothing new (already held).
	_, gate, cleanup := a.ensureJobControl(context.Background(), "job-run")
	defer cleanup()
	paused, err = a.PauseAllSyncJobs(context.Background())
	if paused != 1 || err != nil || !gate.Paused() {
		t.Fatalf("PauseAllSyncJobs = %d, %v, gate paused=%v; want 1, nil, true", paused, err, gate.Paused())
	}
	paused, err = a.PauseAllSyncJobs(context.Background())
	if paused != 0 || err != nil {
		t.Fatalf("second PauseAllSyncJobs = %d, %v; want 0, nil (already paused)", paused, err)
	}
	// The menu now shows the job paused but still running.
	st := a.MenuBarStatus(context.Background())
	if len(st.RunningJobs) != 1 || !st.RunningJobs[0].Paused {
		t.Fatalf("runningJobs after pause = %+v, want job-run paused", st.RunningJobs)
	}
}
