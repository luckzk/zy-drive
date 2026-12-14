// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	var logs []string
	reused, err := a.PlanForRun(context.Background(), job, nil, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if len(reused.Items) != 1 || reused.Items[0].Path != "/b.txt" {
		t.Fatalf("reused items = %+v, want only /b.txt", reused.Items)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "复用") {
		t.Fatalf("reuse not logged: %v", logs)
	}
	// Completed outcome forces a rescan (fresh plan sees a.txt
	// still missing on target, both items back).
	a.SetSnapshotOutcome(job.ID, "completed")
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
	if detail.Phase != "done" || detail.Succeeded != 1 || len(detail.Log) == 0 {
		t.Fatalf("detail = %+v", detail)
	}
	if lp, ok := a.latestPersistedDetail(job.ID); !ok || lp.RunID != p.RunID {
		t.Fatalf("latest detail = %+v ok=%v", lp, ok)
	}
}
