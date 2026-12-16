// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	syncengine "github.com/luckzk/zy-drive/internal/sync"
)

func waitPhase(t *testing.T, a *App, jobID string, phases ...string) agentapi.JobProgress {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := a.localProgressSnapshot(jobID); ok {
			for _, want := range phases {
				if p.Phase == want {
					return p
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	p, _ := a.localProgressSnapshot(jobID)
	t.Fatalf("job %s never reached %v; last phase %q log %v", jobID, phases, p.Phase, p.Log)
	return p
}

func logText(p agentapi.JobProgress) string {
	var b strings.Builder
	for _, e := range p.Log {
		b.WriteString(e.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestStartSyncJobAsyncEmptyTarget: 开始即建任务 — nil plan, the
// task scans/compares/transfers itself into an empty target and
// the card state carries phase counts + a timestamped log.
func TestStartSyncJobAsyncEmptyTarget(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a", "b", "f.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := &domain.SyncJob{
		ID: "j-async", Name: "async copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatalf("StartSyncJobAsync: %v", err)
	}
	p := waitPhase(t, a, job.ID, "done", "failed")
	if p.Phase != "done" || p.Running {
		t.Fatalf("phase=%q running=%v log:\n%s", p.Phase, p.Running, logText(p))
	}
	if p.SrcFiles != 1 || p.ToUpload != 1 || p.UploadSucceeded != 1 {
		t.Fatalf("counts srcFiles=%d toUpload=%d uploadSucceeded=%d, want 1/1/1 (total stays, remaining derives to 0)", p.SrcFiles, p.ToUpload, p.UploadSucceeded)
	}
	if p.Succeeded != 1 || p.Failed != 0 || p.EndedAt.IsZero() {
		t.Fatalf("succeeded=%d failed=%d endedAt=%v, want 1/0/set", p.Succeeded, p.Failed, p.EndedAt)
	}
	for _, want := range []string{"任务开始", "扫描源端文件夹", "扫描完成", "比对完成", "创建文件夹", "开始处理", "上传完成", "同步完成"} {
		if !strings.Contains(logText(p), want) {
			t.Errorf("log missing %q:\n%s", want, logText(p))
		}
	}
	if got, err := os.ReadFile(filepath.Join(dstDir, "a", "b", "f.txt")); err != nil || string(got) != "hi" {
		t.Fatalf("dst file = %q, %v", got, err)
	}
}

// TestStartSyncJobAsyncGatePauses: a mirror plan deleting more
// than the gate threshold pauses inside the task; answering
// non-deletes finishes without touching the target files.
func TestStartSyncJobAsyncGatePauses(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for i := 0; i < 25; i++ {
		name := filepath.Join(dstDir, strings.Repeat("x", i+1)+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	job := &domain.SyncJob{
		ID: "j-async-gate", Name: "async mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, DeleteEnabled: &yes,
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatalf("StartSyncJobAsync: %v", err)
	}
	p := waitPhase(t, a, job.ID, "waiting-confirm")
	if !p.GateTriggered || p.ToDelete != 25 {
		t.Fatalf("gate=%v toDelete=%d, want true/25; log:\n%s", p.GateTriggered, p.ToDelete, logText(p))
	}
	if err := a.ResolveSyncConfirm(job.ID, "non-deletes"); err != nil {
		t.Fatalf("ResolveSyncConfirm: %v", err)
	}
	p = waitPhase(t, a, job.ID, "done", "failed")
	if p.Phase != "done" {
		t.Fatalf("phase=%q log:\n%s", p.Phase, logText(p))
	}
	entries, _ := os.ReadDir(dstDir)
	if len(entries) != 25 {
		t.Fatalf("dst files = %d, want 25 untouched", len(entries))
	}
}

// TestSyncJobPauseResumeCancel (v0.72.37): panel pause holds
// the task in place (scan included), resume lets it finish,
// and cancel while paused ends it as cancelled, not failed.
func TestSyncJobPauseResumeCancel(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "f.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := &domain.SyncJob{
		ID: "j-async-pause", Name: "pause copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	// Pre-register a held gate so the pause is deterministic:
	// StartSyncJobAsync reuses this control.
	ctx, gate, cleanup := a.ensureJobControl(context.Background(), job.ID)
	_ = ctx
	defer cleanup()
	gate.SetPaused(true)
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatalf("StartSyncJobAsync: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	p, ok := a.localProgressSnapshot(job.ID)
	if !ok || !p.Running || !p.Paused {
		t.Fatalf("paused snapshot running=%v paused=%v phase=%q", p.Running, p.Paused, p.Phase)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "f.txt")); !os.IsNotExist(err) {
		t.Fatalf("file copied while paused (stat err=%v)", err)
	}
	if err := a.ControlLocalJob(job.ID, "resume"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	p = waitPhase(t, a, job.ID, "done", "failed", "cancelled")
	if p.Phase != "done" {
		t.Fatalf("phase=%q log:\n%s", p.Phase, logText(p))
	}
	if p.CurrentBytes != 2 || p.QueueRemaining != 0 {
		t.Fatalf("currentBytes=%d queueRemaining=%d, want 2/0", p.CurrentBytes, p.QueueRemaining)
	}

	// Second run: cancel while paused. PrevRun must now report
	// the first completed run.
	ctx2, gate2, cleanup2 := a.ensureJobControl(context.Background(), job.ID)
	_ = ctx2
	defer cleanup2()
	gate2.SetPaused(true)
	if err := os.WriteFile(filepath.Join(srcDir, "g.txt"), []byte("yo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatalf("StartSyncJobAsync 2: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	p, _ = a.localProgressSnapshot(job.ID)
	if p.PrevRun == nil || p.PrevRun.Status != "completed" || p.PrevRun.Bytes != 2 {
		t.Fatalf("prevRun = %+v, want completed/2 bytes", p.PrevRun)
	}
	if err := a.ControlLocalJob(job.ID, "cancel"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	p = waitPhase(t, a, job.ID, "cancelled", "done", "failed")
	if p.Phase != "cancelled" {
		t.Fatalf("phase=%q log:\n%s", p.Phase, logText(p))
	}
}

// TestRecordLocalResultPerAction (v0.72.64): per-action success
// counts feed the panel's remaining 待上传/待更新/待删除 cards.
// Failures and conflicts must not decrement any of the three.
func TestRecordLocalResultPerAction(t *testing.T) {
	a := newTestApp(t)
	a.localProgress["j"] = &localLiveProgress{toUpload: 10, toUpdate: 4, toDelete: 3}
	ok := func(action domain.RunItemAction) {
		a.recordLocalResult("j", syncengine.PlanItem{Path: "f", Action: action}, nil)
	}
	ok(domain.ActionUpload)
	ok(domain.ActionUpload)
	ok(domain.ActionUpdate)
	ok(domain.ActionDelete)
	ok(domain.ActionConflict)
	a.recordLocalResult("j", syncengine.PlanItem{Path: "bad", Action: domain.ActionUpdate}, errors.New("boom"))
	p, found := a.localProgressSnapshot("j")
	if !found {
		t.Fatal("no snapshot")
	}
	if p.UploadSucceeded != 2 || p.UpdateSucceeded != 1 || p.DeleteSucceeded != 1 {
		t.Fatalf("per-action succeeded = %d/%d/%d, want 2/1/1", p.UploadSucceeded, p.UpdateSucceeded, p.DeleteSucceeded)
	}
	if p.Succeeded != 5 || p.Failed != 1 {
		t.Fatalf("succeeded=%d failed=%d, want 5/1", p.Succeeded, p.Failed)
	}
	if p.ToUpload != 10 || p.ToUpdate != 4 || p.ToDelete != 3 {
		t.Fatalf("plan totals changed: %d/%d/%d, want 10/4/3", p.ToUpload, p.ToUpdate, p.ToDelete)
	}
}
