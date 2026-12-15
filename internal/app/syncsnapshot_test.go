// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestSnapshotReuse: a stopped task restarts from the stored
// snapshot+plan (completed items filtered), a completed one
// rescans, and the finished run's panel detail persists.
func TestSnapshotReuse(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	job := &domain.SyncJob{
		ID: "j-snap", Name: "snap copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	plan, err := a.PreviewJob(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 2 {
		t.Fatalf("plan items = %d, want 2", len(plan.Items))
	}
	// Simulate a stopped run: a.txt completed, then cancelled.
	if err := a.DB.MarkSnapshotItemDone(job.ID, "/a.txt", "upload", 5); err != nil {
		t.Fatal(err)
	}
	a.SetSnapshotOutcome(job.ID, "cancelled")
	// v0.72.50: an unfinished round's snapshot never expires —
	// backdate it 3 days (a 24h transfer interrupted over a
	// weekend) and it must still be reused, not rescanned.
	if _, err := a.DB.SQL.Exec(`UPDATE sync_snapshots SET scanned_at = ? WHERE job_id = ?`,
		time.Now().UTC().Add(-72*time.Hour).Format(time.RFC3339), job.ID); err != nil {
		t.Fatal(err)
	}
	// An interrupted segment that ran 10 minutes: cumulative
	// elapsed must include it.
	ended := time.Now().UTC()
	if err := a.DB.SaveRun(&domain.Run{
		ID: "run-interrupted", JobID: job.ID, Status: domain.RunInterrupted,
		StartedAt: ended.Add(-10 * time.Minute), EndedAt: &ended,
	}); err != nil {
		t.Fatal(err)
	}
	var logs []string
	reused, err := a.PlanForRun(context.Background(), job, nil, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if len(reused.Items) != 1 || reused.Items[0].Path != "/b.txt" {
		t.Fatalf("reused items = %+v, want only /b.txt", reused.Items)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "未重新扫描") {
		t.Fatalf("reuse not logged as no-rescan: %v", logs)
	}
	// Resume accounting (v0.72.49): snapshot scan counts and
	// prior successes ride along for the panel's cumulative
	// figures instead of reading as scanned 0 / succeeded 0.
	if reused.Resume == nil {
		t.Fatal("reused plan has no Resume info")
	}
	if reused.Resume.SrcFiles != 2 || reused.Resume.PriorDone != 1 || reused.Resume.PriorBytes != 5 || reused.Resume.PriorElapsedSecs < 590 || reused.Resume.PriorElapsedSecs > 610 {
		t.Fatalf("resume info = %+v, want srcFiles=2 priorDone=1 priorBytes=5 priorElapsed~600", reused.Resume)
	}
	if note := ResumeNoteFor(reused, true); !strings.Contains(note, "自动续跑") || !strings.Contains(note, "未重新扫描") || !strings.Contains(note, "已完成 1 项跳过") || !strings.Contains(note, "3 天") {
		t.Fatalf("resume note = %q", note)
	}
	// Completed outcome invalidates the snapshot outright
	// (v0.72.50: row + done-marks deleted), forcing a rescan
	// (fresh plan sees a.txt still missing on target, both
	// items back).
	a.SetSnapshotOutcome(job.ID, "completed")
	if _, ok, err := a.DB.GetSyncSnapshot(job.ID); err != nil || ok {
		t.Fatalf("snapshot after completion: ok=%v err=%v, want deleted", ok, err)
	}
	if done, err := a.DB.ListSnapshotDone(job.ID); err != nil || len(done) != 0 {
		t.Fatalf("done marks after completion: %v err=%v, want none", done, err)
	}
	logs = nil
	fresh, err := a.PlanForRun(context.Background(), job, nil, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Items) != 2 {
		t.Fatalf("fresh items = %d, want 2", len(fresh.Items))
	}
	if !strings.Contains(strings.Join(logs, "\n"), "重新扫描") {
		t.Fatalf("rescan not logged: %v", logs)
	}
	if fresh.RescanNote == "" || !strings.Contains(ResumeNoteFor(fresh, true), "自动续跑") {
		t.Fatalf("rescan reason not surfaced: note=%q", fresh.RescanNote)
	}

	// Run it for real; the detail must persist and be readable
	// as history (resident panel after restart).
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	p := waitPhase(t, a, job.ID, "done")
	if p.RunID == "" {
		t.Fatal("no run id")
	}
	detail, err := a.GetJobRunDetail(context.Background(), job.ID, p.RunID)
	if err != nil || detail == nil {
		t.Fatalf("detail = %v, err = %v", detail, err)
	}
	// Both items succeed: completion cleared the done-marks,
	// so this round's fresh scan plan runs in full.
	if detail.Phase != "done" || detail.Succeeded != 2 || len(detail.Log) == 0 {
		t.Fatalf("detail = %+v", detail)
	}
	if lp, ok := a.latestPersistedDetail(job.ID); !ok || lp.RunID != p.RunID {
		t.Fatalf("latest detail = %+v ok=%v", lp, ok)
	}
}
