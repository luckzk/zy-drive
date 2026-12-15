// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func TestRunsRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second)
	run := &domain.Run{
		ID: "run-1", JobID: "job-1", Status: domain.RunRunning,
		StartedAt: now, Plan: &domain.PlanSummary{ToUpload: 2, ToDelete: 1},
	}
	if err := db.SaveRun(run); err != nil {
		t.Fatalf("SaveRun: %v", err)
	}
	items := []domain.RunItem{
		{RunID: "run-1", Path: "a.txt", Action: domain.ActionUpload, Size: 3},
		{RunID: "run-1", Path: "old.txt", Action: domain.ActionDelete, Size: 0},
	}
	if err := db.SaveRunItems("run-1", items); err != nil {
		t.Fatalf("SaveRunItems: %v", err)
	}
	// Finish the run: same ID upserts.
	ended := now.Add(time.Minute)
	run.Status = domain.RunCompleted
	run.EndedAt = &ended
	if err := db.SaveRun(run); err != nil {
		t.Fatalf("SaveRun (finish): %v", err)
	}
	runs, err := db.ListRuns("job-1", 0)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("ListRuns = %d runs, want 1", len(runs))
	}
	got := runs[0]
	if got.Status != domain.RunCompleted || got.Plan == nil || got.Plan.ToUpload != 2 || got.Plan.ToDelete != 1 {
		t.Fatalf("run = %+v, want completed with plan 2/1", got)
	}
	if got.EndedAt == nil || !got.EndedAt.Equal(ended) {
		t.Fatalf("run EndedAt = %v, want %v", got.EndedAt, ended)
	}
	gotItems, err := db.ListRunItems("run-1")
	if err != nil {
		t.Fatalf("ListRunItems: %v", err)
	}
	if len(gotItems) != 2 || gotItems[0].Path != "a.txt" || gotItems[1].Path != "old.txt" {
		t.Fatalf("items = %+v, want [a.txt old.txt]", gotItems)
	}
	// A second run lists newest first.
	run2 := &domain.Run{ID: "run-2", JobID: "job-1", Status: domain.RunFailed, StartedAt: now.Add(2 * time.Minute), Error: "boom"}
	if err := db.SaveRun(run2); err != nil {
		t.Fatalf("SaveRun(run2): %v", err)
	}
	runs, err = db.ListRuns("job-1", 1)
	if err != nil || len(runs) != 1 || runs[0].ID != "run-2" {
		t.Fatalf("ListRuns(limit 1) = %+v, %v, want [run-2]", runs, err)
	}
	// Deleting the job's runs removes rows + items.
	if err := db.DeleteRunsForJob("job-1"); err != nil {
		t.Fatalf("DeleteRunsForJob: %v", err)
	}
	runs, err = db.ListRuns("job-1", 0)
	if err != nil || len(runs) != 0 {
		t.Fatalf("runs after delete = %d, %v, want 0", len(runs), err)
	}
	if items, err := db.ListRunItems("run-1"); err != nil || len(items) != 0 {
		t.Fatalf("items after delete = %d, %v, want 0", len(items), err)
	}
}

// TestMarkInterruptedRuns (v0.72.38): startup cleanup rewrites
// stock running/pending rows (left by a restarted Agent) to
// interrupted with the human reason, and leaves finished rows —
// including their error — untouched. Idempotent: a second call
// corrects nothing.
func TestMarkInterruptedRuns(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "runs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second)
	ended := now.Add(-time.Hour)
	seed := []*domain.Run{
		{ID: "stuck-running", JobID: "job-1", Status: domain.RunRunning, StartedAt: now.Add(-2 * time.Hour)},
		{ID: "stuck-pending", JobID: "job-1", Status: domain.RunPending, StartedAt: now.Add(-90 * time.Minute)},
		{ID: "done", JobID: "job-1", Status: domain.RunCompleted, StartedAt: now.Add(-3 * time.Hour), EndedAt: &ended},
		{ID: "failed", JobID: "job-1", Status: domain.RunFailed, StartedAt: now.Add(-4 * time.Hour), EndedAt: &ended, Error: "boom"},
	}
	for _, r := range seed {
		if err := db.SaveRun(r); err != nil {
			t.Fatalf("SaveRun(%s): %v", r.ID, err)
		}
	}
	jobIDs, err := db.MarkInterruptedRuns("Agent 重启中断：测试原因。", now)
	if err != nil {
		t.Fatalf("MarkInterruptedRuns: %v", err)
	}
	if len(jobIDs) != 1 || jobIDs[0] != "job-1" {
		t.Fatalf("corrected job ids = %v, want [job-1] (deduped)", jobIDs)
	}
	runs, err := db.ListRuns("job-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]*domain.Run{}
	for _, r := range runs {
		byID[r.ID] = r
	}
	for _, id := range []string{"stuck-running", "stuck-pending"} {
		r := byID[id]
		if r.Status != domain.RunInterrupted {
			t.Errorf("%s status = %q, want interrupted", id, r.Status)
		}
		if r.Error != "Agent 重启中断：测试原因。" {
			t.Errorf("%s error = %q, want the human reason", id, r.Error)
		}
		if r.EndedAt == nil || !r.EndedAt.Equal(now) {
			t.Errorf("%s EndedAt = %v, want %v", id, r.EndedAt, now)
		}
	}
	if byID["done"].Status != domain.RunCompleted || byID["failed"].Status != domain.RunFailed || byID["failed"].Error != "boom" {
		t.Errorf("finished rows touched: done=%+v failed=%+v", byID["done"], byID["failed"])
	}
	if jobIDs, err := db.MarkInterruptedRuns("again", now); err != nil || len(jobIDs) != 0 {
		t.Errorf("second call = %v, %v; want empty, nil", jobIDs, err)
	}
}

// TestRunStamps (v0.72.61): last-run / last-success derive from
// run records; a later failed run does not erase last success.
func TestRunStamps(t *testing.T) {
	db := openTestDB(t)
	end := func(h int) *time.Time {
		v := time.Date(2026, 12, 15, h, 0, 0, 0, time.UTC)
		return &v
	}
	for _, r := range []*domain.Run{
		{ID: "r1", JobID: "job-1", Status: domain.RunCompleted, StartedAt: *end(13), EndedAt: end(14)},
		{ID: "r2", JobID: "job-1", Status: domain.RunFailed, StartedAt: *end(15), EndedAt: end(16)},
		{ID: "r3", JobID: "job-1", Status: domain.RunRunning, StartedAt: *end(17)},
	} {
		if err := db.SaveRun(r); err != nil {
			t.Fatalf("SaveRun: %v", err)
		}
	}
	last, ok, success, err := db.RunStamps("job-1")
	if err != nil || last == nil || !last.Equal(*end(16)) || ok || success == nil || !success.Equal(*end(14)) {
		t.Fatalf("RunStamps = %v %v %v %v, want 16:00 failed, success 14:00", last, ok, success, err)
	}
	if err := db.SaveSyncJob(&domain.SyncJob{ID: "job-1", Name: "b", Enabled: true}); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	if err := db.SyncJobRunStamps("job-1", last, ok, success); err != nil {
		t.Fatalf("SyncJobRunStamps: %v", err)
	}
	j, err := db.GetSyncJob("job-1")
	if err != nil || j.LastSuccessAt == nil || !j.LastSuccessAt.Equal(*end(14)) || j.LastRunOK {
		t.Fatalf("corrected job = %+v, %v", j, err)
	}
}
