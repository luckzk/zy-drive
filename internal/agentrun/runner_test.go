// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	syncengine "github.com/luckzk/zy-drive/internal/sync"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// newRunnerApp builds an App with two local mounts (src/dst dirs)
// for runner tests. The runner executes through the real App +
// sync engine; only the cloud is replaced by local folders.
func newRunnerApp(t *testing.T) (*app.App, *cache.DB, string, string) {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	reg := storage.Default()
	func() {
		defer func() { _ = recover() }()
		reg.Register(domain.ProviderLocal, local.New)
	}()
	a := app.New(db, reg, transfer.NewQueue(db))
	secrets, err := auth.NewSecretsStore("runner-test-password", []byte("runner-salt-16by"))
	if err != nil {
		t.Fatal(err)
	}
	a.SetSecrets(secrets)
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	ctx := context.Background()
	src, err := a.AddMountWithCredentials(ctx, app.AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := a.AddMountWithCredentials(ctx, app.AddMountInput{
		DisplayName: "目标", Provider: domain.ProviderLocal, LocalPath: dstDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = src
	_ = dst
	return a, db, srcDir, dstDir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// saveJobDirect persists a job the way the Agent itself does
// (db.SaveSyncJob, see agentapi storeJob): these tests fake
// cloud mounts with local folders, and the desktop SaveSyncJob
// path now rightly rejects a local-folder job assigned to an
// Agent — that guard is for real desktop saves, not for the
// Agent's own store.
var saveJobDirectSeq int

func saveJobDirect(a *app.App, job *domain.SyncJob) (*domain.SyncJob, error) {
	if job.ID == "" {
		saveJobDirectSeq++
		job.ID = fmt.Sprintf("job-test-%d", saveJobDirectSeq)
	}
	if job.Compare == "" {
		job.Compare = domain.CompareSizeTime
	}
	now := time.Now().UTC()
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	job.UpdatedAt = now
	if err := a.DB.SaveSyncJob(job); err != nil {
		return nil, err
	}
	return job, nil
}

func saveAgentJob(t *testing.T, a *app.App, srcID, dstID string, dir domain.SyncDirection, schedule string) *domain.SyncJob {
	t.Helper()
	j, err := saveJobDirect(a, &domain.SyncJob{
		Name: "runner 测试", SrcMount: srcID, SrcRef: "", DstMount: dstID, DstRef: "",
		Direction: dir, RunOn: domain.RunOnAgent, AgentID: "ag-1",
		Schedule: schedule, Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	return j
}

func mountIDs(t *testing.T, a *app.App) (string, string) {
	t.Helper()
	mounts := a.ListMounts()
	if len(mounts) != 2 {
		t.Fatalf("mounts = %d, want 2", len(mounts))
	}
	return mounts[0].ID, mounts[1].ID
}

// waitRun polls the DB until a run for the job reaches a terminal
// state (or fails the test on timeout).
func waitRun(t *testing.T, db *cache.DB, jobID string, timeout time.Duration) *domain.Run {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		runs, err := db.ListRuns(jobID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) > 0 && runs[0].Status != domain.RunRunning {
			return runs[0]
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no terminal run for job %s in %s", jobID, timeout)
	return nil
}

// TestRunnerImmediateRun: RunNow executes a copy job end to end —
// files land in the destination and the run record (with items) is
// persisted.
func TestRunnerImmediateRun(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	writeFile(t, filepath.Join(srcDir, "sub", "b.txt"), "bbb")
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	r := New(a, db, scheduler.New())
	runID, err := r.RunNow(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if runID == "" {
		t.Fatal("RunNow returned an empty run id")
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v (%q), want completed", run.Status, run.Error)
	}
	if run.Plan == nil || run.Plan.ToUpload != 2 {
		t.Fatalf("run plan = %+v, want 2 uploads", run.Plan)
	}
	items, err := db.ListRunItems(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("run items = %d, want 2", len(items))
	}
	for _, it := range items {
		if !it.Done {
			t.Fatalf("item %+v is not marked done", it)
		}
	}
	for rel, want := range map[string]string{"a.txt": "aaa", "sub/b.txt": "bbb"} {
		got, err := os.ReadFile(filepath.Join(dstDir, rel))
		if err != nil {
			t.Fatalf("read dst %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("dst %s = %q, want %q", rel, got, want)
		}
	}
	// A second immediate run while one is executing is refused.
	// (Start a slow run by blocking the source with many files is
	// overkill; the guard is exercised through the running map
	// directly: mark it and call RunNow.)
	r.mu.Lock()
	r.running[job.ID] = true
	r.mu.Unlock()
	if _, err := r.RunNow(context.Background(), job.ID); err == nil {
		t.Fatal("RunNow during an active run must be refused")
	}
	r.mu.Lock()
	delete(r.running, job.ID)
	r.mu.Unlock()
}

// TestRunnerDeleteSuspendedByDefault: a mirror job whose plan
// wants to delete files, with the delete switch off (the §20
// default), NEVER deletes on an Agent run — the run completes
// with the non-delete part, the file stays, and the delete is
// recorded as deferred ("删除已暂挂，等确认"), with no retry.
// (v0.20.0 changed this from the old behaviour, which failed the
// whole run — roadmap §22:定时任务改跑非删除部分并记“删除已暂挂，等确认”.)
func TestRunnerDeleteSuspendedByDefault(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	writeFile(t, filepath.Join(dstDir, "old.txt"), "keep-me")
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionMirror, "")
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed (non-delete part runs)", run.Status)
	}
	if run.DeferredDeletes != 1 {
		t.Fatalf("run DeferredDeletes = %d, want 1", run.DeferredDeletes)
	}
	// Panel counts (v0.72.65): held deletes read as 暂挂, never
	// as 待删除 0 with no hint (switch-off path).
	if pr, err := r.Progress(context.Background(), job.ID); err != nil || pr.ToDelete != 0 || pr.DeferredDeletes != 1 || pr.Skipped != pr.SameCount+pr.FilteredOut+1 {
		t.Fatalf("progress toDelete=%d deferred=%d skipped=%d same=%d filtered=%d err=%v, want 0/1 and skipped incl. deferred (v0.72.66)", pr.ToDelete, pr.DeferredDeletes, pr.Skipped, pr.SameCount, pr.FilteredOut, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "old.txt")); err != nil {
		t.Fatalf("the suspended file was deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "a.txt")); err != nil {
		t.Fatalf("the non-delete part must still run (a.txt missing): %v", err)
	}
	r.mu.Lock()
	n := len(r.retries)
	r.mu.Unlock()
	if n != 0 {
		t.Fatalf("retries scheduled = %d, want 0 (suspension is not a failure)", n)
	}
}

// TestRunnerDeleteGateSuspended: with the job-level delete switch
// ON and 21 deletes (over the §22 gate), the Agent run completes
// the non-delete part, keeps all 21 files, and records 21
// deferred deletes — it never deletes unattended past the gate.
func TestRunnerDeleteGateSuspended(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	for i := 0; i < 21; i++ {
		writeFile(t, filepath.Join(dstDir, "old"+string(rune('a'+i))+".txt"), "keep-me")
	}
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionMirror, "")
	job.DeleteEnabled = domain.BoolPtr(true)
	if _, err := saveJobDirect(a, job); err != nil {
		t.Fatalf("SaveSyncJob(delete on): %v", err)
	}
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed (gate suspends, not fails)", run.Status)
	}
	if run.DeferredDeletes != 21 {
		t.Fatalf("run DeferredDeletes = %d, want 21", run.DeferredDeletes)
	}
	// Panel counts (v0.72.65): gate-held deletes must not stay
	// 待删除 21 through the finished run.
	if pr, err := r.Progress(context.Background(), job.ID); err != nil || pr.ToDelete != 0 || pr.DeferredDeletes != 21 || pr.Skipped != pr.SameCount+pr.FilteredOut+21 {
		t.Fatalf("progress toDelete=%d deferred=%d skipped=%d same=%d filtered=%d err=%v, want 0/21 and skipped incl. deferred (v0.72.66)", pr.ToDelete, pr.DeferredDeletes, pr.Skipped, pr.SameCount, pr.FilteredOut, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "a.txt")); err != nil {
		t.Fatalf("non-delete part must run: %v", err)
	}
	for i := 0; i < 21; i++ {
		if _, err := os.Stat(filepath.Join(dstDir, "old"+string(rune('a'+i))+".txt")); err != nil {
			t.Fatalf("gated file %d was deleted: %v", i, err)
		}
	}
}

// TestRunnerDeleteAllowedSmall: with the job-level delete switch
// ON and a single delete (under the gate), the Agent run deletes
// it — small, explicitly allowed deletes still flow unattended.
func TestRunnerDeleteAllowedSmall(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	writeFile(t, filepath.Join(dstDir, "old.txt"), "delete-me")
	// 20 files on both sides, so the target holds 21 files and
	// the single delete is ~5% — under both gate thresholds.
	// (With only old.txt on the target, 1 delete would be 100%
	// of the target and the gate would rightly trip.)
	for i := 0; i < 20; i++ {
		name := "common" + string(rune('a'+i)) + ".txt"
		writeFile(t, filepath.Join(srcDir, name), "c")
		writeFile(t, filepath.Join(dstDir, name), "c")
	}
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionMirror, "")
	job.DeleteEnabled = domain.BoolPtr(true)
	if _, err := saveJobDirect(a, job); err != nil {
		t.Fatalf("SaveSyncJob(delete on): %v", err)
	}
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if run.DeferredDeletes != 0 {
		t.Fatalf("run DeferredDeletes = %d, want 0", run.DeferredDeletes)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "old.txt")); err == nil {
		t.Fatalf("allowed small delete must execute")
	}
	if _, err := os.Stat(filepath.Join(dstDir, "a.txt")); err != nil {
		t.Fatalf("a.txt must land: %v", err)
	}
}

// TestRunnerRetryOnce: a failing job schedules exactly one retry;
// a retry that fails again schedules nothing more.
func TestRunnerRetryOnce(t *testing.T) {
	a, db, _, _ := newRunnerApp(t)
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	// Break the job: point it at a mount that does not exist, so
	// the preview fails (transient-looking error).
	broken := *job
	broken.SrcMount = "mnt-does-not-exist"
	if _, err := saveJobDirect(a, &broken); err != nil {
		t.Fatalf("SaveSyncJob(broken): %v", err)
	}
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	// The retry is scheduled synchronously inside the same fail()
	// that saved the failed run, but the poll above can observe
	// the failed status a moment before the timer is registered
	// (the runner goroutine is descheduled between the two) —
	// wait for the registration instead of asserting at once.
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		n := len(r.retries)
		r.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retries scheduled = %d, want exactly 1", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The retry itself failing must not schedule another one.
	r.executeJob(context.Background(), broken, "", true)
	time.Sleep(200 * time.Millisecond)
	r.mu.Lock()
	n := len(r.retries)
	r.mu.Unlock()
	if n != 1 {
		t.Fatalf("retries after a failed retry = %d, want still 1 (the first timer)", n)
	}
	// Clean up the pending timer so the test binary can exit.
	r.mu.Lock()
	for _, timer := range r.retries {
		timer.Stop()
	}
	r.mu.Unlock()
}

// TestRunnerNonRetryableSkipsRetry (G12, scheme (a)): a failure
// carrying the non-retryable marker — e.g. a 189 daily-quota
// error — earns no 10-minute retry; an ordinary transient
// failure still earns exactly one. The quota error is wrapped
// with %w exactly the way fail() wraps a preview failure, so
// the marker must survive the wrap.
func TestRunnerNonRetryableSkipsRetry(t *testing.T) {
	quotaErr := fmt.Errorf("生成同步计划失败：%w",
		fmt.Errorf("cloud189: 今日上传额度已用完，明天再试或换账号/会员: %w", storage.ErrNonRetryable))
	if shouldRetry(quotaErr, true, false) {
		t.Fatal("a quota-exhausted error must not schedule a retry")
	}
	if !shouldRetry(fmt.Errorf("transient network blip"), true, false) {
		t.Fatal("an ordinary transient error must still retry once")
	}
	if shouldRetry(fmt.Errorf("transient network blip"), true, true) {
		t.Fatal("a retry itself must not schedule another retry")
	}
	if shouldRetry(quotaErr, false, false) {
		t.Fatal("a non-retryable failure must not retry")
	}
}

// TestRunnerScheduledRunFires is the item-1 acceptance test: a job
// scheduled "daily HH:MM" one minute ahead fires on the scheduler
// and leaves a completed run record — with the desktop (App)
// untouched. It waits up to ~100s for the next minute boundary.
func TestRunnerScheduledRunFires(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "scheduled")
	srcID, dstID := mountIDs(t, a)
	nextMinute := time.Now().Add(time.Minute).Format("15:04")
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "daily "+nextMinute)
	sched := scheduler.NewWithInterval(time.Second)
	r := New(a, db, sched)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sched.Start(ctx)
	if err := r.RegisterJobs(); err != nil {
		t.Fatalf("RegisterJobs: %v", err)
	}
	run := waitRun(t, db, job.ID, 100*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("scheduled run status = %v (%q), want completed", run.Status, run.Error)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "a.txt"))
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if string(got) != "scheduled" {
		t.Fatalf("dst = %q, want scheduled", got)
	}
}

// TestRunnerSubfolderRoots: a job syncing a source subfolder into
// the destination root must land the files at the destination root
// ("/sub/a.txt" -> "/a.txt"), not recreate the source folder, and
// a mirror job must not treat the destination's existing files as
// deletions just because the roots differ.
func TestRunnerSubfolderRoots(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "sub", "a.txt"), "aaa")
	writeFile(t, filepath.Join(srcDir, "sub", "b.txt"), "bbb")
	srcID, dstID := mountIDs(t, a)
	job, err := saveJobDirect(a, &domain.SyncJob{
		Name: "子文件夹同步", SrcMount: srcID, SrcRef: "/sub", DstMount: dstID, DstRef: "",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
		Schedule: "", Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	plan, err := a.PreviewJob(context.Background(), job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 2 {
		t.Fatalf("plan items = %+v, want the 2 files under /sub", plan.Items)
	}
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v (%q), want completed", run.Status, run.Error)
	}
	for _, rel := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(dstDir, rel)); err != nil {
			t.Fatalf("dst %s missing: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dstDir, "sub")); err == nil {
		t.Fatal("the source subfolder was recreated at the destination")
	}
}

// TestRunnerProgressLive: while a run is executing, Progress
// reports it live (running, total from the plan, current file);
// after it ends, Progress reports not running (v0.44.0). Every
// item's start hook is blocked until the test has read the live
// progress, so Done stays 0 deterministically while the run is
// live — nothing can finish before the release.
func TestRunnerProgressLive(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	for i := 0; i < 4; i++ {
		writeFile(t, filepath.Join(srcDir, fmt.Sprintf("f%d.txt", i)), "x")
	}
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	r := New(a, db, scheduler.New())

	started := make(chan string, 1)
	release := make(chan struct{})
	a.SyncProgressHook = func(jobID, phase, path string, size int64) {
		r.RecordSyncProgress(jobID, phase, path, size)
		if phase == "start" {
			started <- path
			<-release
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := r.RunNow(context.Background(), job.ID)
		done <- err
	}()

	// RunNow returns after triggering, not after the run ends.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunNow: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunNow did not return within 10s")
	}

	// Wait for the first item to start: the run is now live.
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not start within 10s")
	}

	p, err := r.Progress(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if !p.Running || p.RunID == "" || p.StartedAt.IsZero() ||
		p.Total != 4 || p.Done != 0 || p.Current == "" {
		t.Fatalf("live progress = %+v, want running with total 4, done 0, current set", p)
	}

	close(release)
	// The remaining starts queue behind the channel buffer; drain
	// them so the run can finish.
	go func() {
		for range started {
		}
	}()
	// RunNow returns after triggering, not after the run ends —
	// wait for the terminal run row first.
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v (%q), want completed", run.Status, run.Error)
	}
	// The progress entry is dropped by executeJob's defer when it
	// returns, just after the run row is saved — poll until it
	// is gone.
	deadline := time.Now().Add(5 * time.Second)
	for {
		p, err = r.Progress(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("Progress after run: %v", err)
		}
		if !p.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress after run = %+v, want not running", p)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for i := 0; i < 4; i++ {
		if _, err := os.Stat(filepath.Join(dstDir, fmt.Sprintf("f%d.txt", i))); err != nil {
			t.Fatalf("dst f%d.txt missing: %v", i, err)
		}
	}
}

// TestRunnerProgressSpeed (v0.48.0): the live progress endpoint
// reports bytes and the average speed since start. A hand-built
// entry (1 MiB moved over ~10s of a 2 MiB plan) must come back
// with BytesDone/TotalBytes exact and SpeedBps within the
// sampling slop of 1 MiB / 10s — the average formula, not a
// snapshot of one chunk.
func TestRunnerProgressSpeed(t *testing.T) {
	r := &Runner{progress: map[string]*liveProgress{}}
	r.progress["j1"] = &liveProgress{
		runID: "run-1", startedAt: time.Now().Add(-10 * time.Second),
		done: 2, total: 4, current: "c.txt",
		bytesDone: 1024 * 1024, totalBytes: 2 * 1024 * 1024,
	}
	p, err := r.Progress(context.Background(), "j1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if !p.Running || p.RunID != "run-1" || p.Done != 2 || p.Total != 4 || p.Current != "c.txt" {
		t.Errorf("progress counts = %+v, want running run-1 2/4 c.txt", p)
	}
	if p.BytesDone != 1024*1024 || p.TotalBytes != 2*1024*1024 {
		t.Errorf("bytes = %d/%d, want 1048576/2097152", p.BytesDone, p.TotalBytes)
	}
	// 1 MiB over 10s ≈ 104857 B/s; allow ±20% for scheduling slop.
	if p.SpeedBps < 83886 || p.SpeedBps > 125829 {
		t.Errorf("speed = %d B/s, want ~104857 (±20%%)", p.SpeedBps)
	}
}

// TestRunnerProgressNoRunSpeedZero: with no live entry the
// endpoint reports not-running and zero bytes/speed — the
// desktop hides the speed line instead of showing 0 B/s.
func TestRunnerProgressNoRunSpeedZero(t *testing.T) {
	r := &Runner{progress: map[string]*liveProgress{}}
	p, err := r.Progress(context.Background(), "j1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if p.Running || p.BytesDone != 0 || p.TotalBytes != 0 || p.SpeedBps != 0 {
		t.Errorf("idle progress = %+v, want not-running, all zero", p)
	}
}

// TestRunnerProgressDetail (v0.72.35): an Agent run reports the
// full task detail the desktop card shows — phase, scan counts,
// compare counts, succeeded count and a per-step log naming
// scanned folders, created folders and synced files — and the
// finished entry stays readable (Running=false) after the run.
func TestRunnerProgressDetail(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a", "b", "f.txt"), "hi")
	writeFile(t, filepath.Join(dstDir, "same.txt"), "same")
	writeFile(t, filepath.Join(srcDir, "same.txt"), "same")
	mt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(filepath.Join(dstDir, "same.txt"), mt, mt)
	_ = os.Chtimes(filepath.Join(srcDir, "same.txt"), mt, mt)
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	r := New(a, db, scheduler.New())
	a.SyncProgressHook = r.RecordSyncProgress
	a.SyncBytesHook = r.RecordSyncBytes
	a.SyncLogHook = r.RecordSyncLog
	a.SyncResultHook = r.RecordSyncResult
	a.SyncItemBytesHook = r.RecordSyncItemBytes
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v (%q), want completed", run.Status, run.Error)
	}
	// The finished entry is kept; poll until the defer marks it.
	deadline := time.Now().Add(5 * time.Second)
	var prog = func() (phase string, running bool, log string, succeeded, same int) {
		pr, err := r.Progress(context.Background(), job.ID)
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		var b strings.Builder
		for _, e := range pr.Log {
			b.WriteString(e.Text)
			b.WriteByte('\n')
		}
		if pr.Phase == "done" && (pr.CurrentBytes != 2 || pr.QueueRemaining != 0) {
			t.Fatalf("panel extras currentBytes=%d queueRemaining=%d, want 2/0", pr.CurrentBytes, pr.QueueRemaining)
		}
		if pr.SrcFiles != 2 || pr.ToUpload != 1 || (pr.Phase == "done" && pr.UploadSucceeded != 1) {
			t.Fatalf("counts srcFiles=%d toUpload=%d uploadSucceeded=%d phase=%s, want 2/1/1 when done; log:\n%s", pr.SrcFiles, pr.ToUpload, pr.UploadSucceeded, pr.Phase, b.String())
		}
		return pr.Phase, pr.Running, b.String(), pr.Succeeded, pr.SameCount
	}
	for {
		phase, running, log, succeeded, same := prog()
		if phase == "done" && !running {
			if succeeded != 1 || same != 1 {
				t.Fatalf("succeeded=%d same=%d, want 1/1; log:\n%s", succeeded, same, log)
			}
			for _, want := range []string{"任务开始", "扫描源端文件夹", "扫描完成", "比对完成", "创建文件夹", "开始处理", "上传完成", "同步已完成"} {
				if !strings.Contains(log, want) {
					t.Errorf("log missing %q:\n%s", want, log)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("progress never finished: phase=%q running=%v log:\n%s", phase, running, log)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestResumeInterruptedJobs (v0.72.42): after an Agent restart a
// job whose latest run was interrupted resumes on its own (no
// manual 立即同步), a manually cancelled job does not, and the
// stale mid-scan detail replays as interrupted with a real end
// time instead of 正在扫描 / 结束 1-01-01.
func TestResumeInterruptedJobs(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	cancelled := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")
	staleJob := saveAgentJob(t, a, srcID, dstID, domain.DirectionCopy, "")

	started := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	ended := started.Add(18 * time.Minute)
	if err := db.SaveRun(&domain.Run{
		ID: "run-interrupted", JobID: job.ID, Status: domain.RunInterrupted,
		StartedAt: started, EndedAt: &ended, Error: "Agent 重启中断",
	}); err != nil {
		t.Fatal(err)
	}
	// Detail persisted mid-scan by the previous Agent life.
	stale := fmt.Sprintf(`{"jobId":%q,"running":true,"runId":"run-interrupted","startedAt":%q,"endedAt":"0001-01-01T00:00:00Z","phase":"scanning","srcDirs":2190,"dstFiles":219}`,
		job.ID, started.Format(time.RFC3339))
	if err := db.SaveRunDetail("run-interrupted", job.ID, stale); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveRun(&domain.Run{
		ID: "run-cancelled", JobID: cancelled.ID, Status: domain.RunCancelled,
		StartedAt: started, EndedAt: &ended,
	}); err != nil {
		t.Fatal(err)
	}
	// Interrupted long ago and left alone: a later restart that
	// interrupted nothing must not surprise-start it (v0.72.46).
	oldEnded := started.Add(-72 * time.Hour)
	if err := db.SaveRun(&domain.Run{
		ID: "run-stale-interrupted", JobID: staleJob.ID, Status: domain.RunInterrupted,
		StartedAt: oldEnded.Add(-time.Hour), EndedAt: &oldEnded, Error: "Agent 重启中断",
	}); err != nil {
		t.Fatal(err)
	}

	r := New(a, db, scheduler.New())
	prog, err := r.Progress(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if prog.Running || prog.Phase != "interrupted" || !prog.EndedAt.Equal(ended) {
		t.Fatalf("stale detail not reconciled: running=%v phase=%q endedAt=%v", prog.Running, prog.Phase, prog.EndedAt)
	}

	if n := r.ResumeInterruptedJobs([]string{job.ID}); n != 1 {
		t.Fatalf("resumed = %d, want 1 (cancelled and stale-interrupted jobs must not resume)", n)
	}
	if n := r.ResumeInterruptedJobs(nil); n != 0 {
		t.Fatalf("resumed with no interrupted jobs = %d, want 0", n)
	}
	// waitRun would return the old interrupted record until the
	// resumed run saves its own row; poll for a new terminal run.
	var run *domain.Run
	deadline2 := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline2) {
		runs, err := db.ListRuns(job.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) > 0 && runs[0].ID != "run-interrupted" && runs[0].Status != domain.RunRunning {
			run = runs[0]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if run == nil || run.Status != domain.RunCompleted {
		t.Fatalf("resumed run = %+v, want a new completed run", run)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "a.txt")); err != nil {
		t.Fatalf("resumed run did not copy: %v", err)
	}
	runs, err := db.ListRuns(cancelled.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Status != domain.RunCancelled {
		t.Fatalf("cancelled job runs = %+v, want only the cancelled record", runs)
	}
	runs, err = db.ListRuns(staleJob.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].ID != "run-stale-interrupted" {
		t.Fatalf("stale-interrupted job runs = %+v, want only its old record (not surprise-started)", runs)
	}
	// The resumed run's log says why it started.
	deadline := time.Now().Add(5 * time.Second)
	for {
		prog, err = r.Progress(context.Background(), job.ID)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, e := range prog.Log {
			b.WriteString(e.Text)
			b.WriteByte('\n')
		}
		if strings.Contains(b.String(), "自动恢复") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resume log line missing:\n%s", b.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestRunnerGateDeferredDeletesIncremental (v0.72.53): after an
// Agent round whose deletes the safety gate held back, the
// promoted incremental baseline still holds those files on the
// target side and the next incremental plan proposes them
// again — the gate deferral must not make incremental sync
// forget the pending deletes.
func TestRunnerGateDeferredDeletesIncremental(t *testing.T) {
	a, db, srcDir, dstDir := newRunnerApp(t)
	writeFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	for i := 0; i < 21; i++ {
		writeFile(t, filepath.Join(dstDir, "old"+string(rune('a'+i))+".txt"), "keep-me")
	}
	srcID, dstID := mountIDs(t, a)
	job := saveAgentJob(t, a, srcID, dstID, domain.DirectionMirror, "")
	job.DeleteEnabled = domain.BoolPtr(true)
	if _, err := saveJobDirect(a, job); err != nil {
		t.Fatalf("SaveSyncJob(delete on): %v", err)
	}
	r := New(a, db, scheduler.New())
	if _, err := r.RunNow(context.Background(), job.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	run := waitRun(t, db, job.ID, 10*time.Second)
	if run.Status != domain.RunCompleted || run.DeferredDeletes != 21 {
		t.Fatalf("run status=%v deferred=%d, want completed/21", run.Status, run.DeferredDeletes)
	}
	if !a.HasIncrementalBaseline(job) {
		t.Fatal("no incremental baseline after gate-deferred Agent round")
	}
	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatalf("incremental plan: %v", err)
	}
	dels := map[string]bool{}
	for _, it := range plan.Items {
		if it.Action == domain.ActionDelete {
			dels[it.Path] = true
		}
	}
	if len(dels) != 21 {
		t.Fatalf("incremental deletes = %v, want the 21 gate-held files", dels)
	}
	for i := 0; i < 21; i++ {
		if !dels["/old"+string(rune('a'+i))+".txt"] {
			t.Fatalf("incremental plan missing held-back old%c.txt: %v", 'a'+i, dels)
		}
	}
}

// TestRecordSyncResultPerAction (v0.72.64): Agent-side mirror of
// the desktop per-action success counts (remaining 待* cards).
func TestRecordSyncResultPerAction(t *testing.T) {
	r := &Runner{progress: map[string]*liveProgress{
		"j": {toUpload: 10362, toUpdate: 2, toDelete: 1},
	}}
	for i := 0; i < 3; i++ {
		r.RecordSyncResult("j", syncengine.PlanItem{Path: "f", Action: domain.ActionUpload}, nil)
	}
	r.RecordSyncResult("j", syncengine.PlanItem{Path: "d", Action: domain.ActionDelete}, nil)
	r.RecordSyncResult("j", syncengine.PlanItem{Path: "bad", Action: domain.ActionUpdate}, errors.New("boom"))
	p, err := r.Progress(context.Background(), "j")
	if err != nil {
		t.Fatal(err)
	}
	if p.UploadSucceeded != 3 || p.UpdateSucceeded != 0 || p.DeleteSucceeded != 1 {
		t.Fatalf("per-action succeeded = %d/%d/%d, want 3/0/1", p.UploadSucceeded, p.UpdateSucceeded, p.DeleteSucceeded)
	}
	if p.ToUpload != 10362 || p.Succeeded != 4 || p.Failed != 1 {
		t.Fatalf("toUpload=%d succeeded=%d failed=%d, want 10362/4/1", p.ToUpload, p.Succeeded, p.Failed)
	}
}
