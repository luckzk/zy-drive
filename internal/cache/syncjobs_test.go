// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func TestSyncJobsRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	j := &domain.SyncJob{
		ID: "job-1", Name: "照片备份", SrcMount: "m1", SrcRef: "/照片",
		DstMount: "m2", DstRef: "/备份", Direction: domain.DirectionMirror,
		Compare: domain.CompareSizeTime, Exclude: []string{"*.tmp", ".DS_Store"},
		RunOn: domain.RunOnLocal, AgentID: "", Enabled: true,
	}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	jobs, err := db.ListSyncJobs()
	if err != nil {
		t.Fatalf("ListSyncJobs: %v", err)
	}
	if len(jobs) != 1 || jobs[0].Name != "照片备份" || len(jobs[0].Exclude) != 2 {
		t.Fatalf("unexpected jobs after save: %+v", jobs)
	}
	if jobs[0].Direction != domain.DirectionMirror || jobs[0].RunOn != domain.RunOnLocal {
		t.Fatalf("fields not preserved: %+v", jobs[0])
	}
	// Update in place, then delete.
	j.Name = "照片备份 v2"
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob update: %v", err)
	}
	jobs, _ = db.ListSyncJobs()
	if len(jobs) != 1 || jobs[0].Name != "照片备份 v2" {
		t.Fatalf("update did not stick: %+v", jobs)
	}
	if err := db.DeleteSyncJob("job-1"); err != nil {
		t.Fatalf("DeleteSyncJob: %v", err)
	}
	jobs, _ = db.ListSyncJobs()
	if len(jobs) != 0 {
		t.Fatalf("expected no jobs after delete, got %d", len(jobs))
	}
}

// TestSyncJobsDeleteEnabledRoundTrip: the per-job delete override
// is tri-state — nil follows the global default, true/false
// override it — and survives a save/load cycle.
func TestSyncJobsDeleteEnabledRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	base := &domain.SyncJob{
		ID: "job-del", Name: "删开关", SrcMount: "m1", SrcRef: "/a",
		DstMount: "m2", DstRef: "/b", Direction: domain.DirectionMirror,
		Compare: domain.CompareSizeTime, RunOn: domain.RunOnLocal, Enabled: true,
	}
	// nil: follows global.
	if err := db.SaveSyncJob(base); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	jobs, _ := db.ListSyncJobs()
	if jobs[0].DeleteEnabled != nil {
		t.Fatalf("nil override must round-trip as nil, got %+v", jobs[0].DeleteEnabled)
	}
	// true, then false.
	for _, v := range []bool{true, false} {
		j := *base
		j.DeleteEnabled = domain.BoolPtr(v)
		if err := db.SaveSyncJob(&j); err != nil {
			t.Fatalf("SaveSyncJob(%v): %v", v, err)
		}
		jobs, _ = db.ListSyncJobs()
		if jobs[0].DeleteEnabled == nil || *jobs[0].DeleteEnabled != v {
			t.Fatalf("override %v must round-trip, got %+v", v, jobs[0].DeleteEnabled)
		}
	}
	// Back to nil (clear the override).
	j := *base
	j.DeleteEnabled = nil
	if err := db.SaveSyncJob(&j); err != nil {
		t.Fatalf("SaveSyncJob(nil): %v", err)
	}
	jobs, _ = db.ListSyncJobs()
	if jobs[0].DeleteEnabled != nil {
		t.Fatalf("cleared override must round-trip as nil, got %+v", jobs[0].DeleteEnabled)
	}
}

func TestUpdateSyncJobIfExistsNeverResurrects(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j := &domain.SyncJob{ID: "job-1", Name: "a", SrcMount: "mnt-a", DstMount: "mnt-b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	j.LastRunAt = &now
	j.LastRunOK = true
	if ok, err := db.UpdateSyncJobIfExists(j); err != nil || !ok {
		t.Fatalf("update existing = %v, %v, want true", ok, err)
	}
	if got, err := db.GetSyncJob("job-1"); err != nil || !got.LastRunOK {
		t.Fatalf("job after update = %+v, %v, want LastRunOK", got, err)
	}
	// Deleted rows stay deleted: the conditional update reports
	// false and writes nothing (B5 — no TOCTOU resurrection).
	if err := db.DeleteSyncJob("job-1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.UpdateSyncJobIfExists(j); err != nil || ok {
		t.Fatalf("update deleted = %v, %v, want false", ok, err)
	}
	if _, err := db.GetSyncJob("job-1"); err == nil {
		t.Fatal("conditional update resurrected a deleted job")
	}
}

// TestSaveSyncJobUpsertPreservesNameAndLastRun (v0.72.41): a
// writer that bypasses the desktop SaveSyncJob guard (Agent
// storeJob, bundle import) must not erase a real name or the
// last-run stamp by upserting an empty/placeholder job.
func TestSaveSyncJobUpsertPreservesNameAndLastRun(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	ran := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	j := &domain.SyncJob{ID: "job-1", Name: "AiGo2OD", SrcMount: "m1",
		DstMount: "m2", Direction: domain.DirectionCopy,
		Compare: domain.CompareSizeTime, RunOn: domain.RunOnAgent,
		Enabled: true, LastRunAt: &ran, LastRunOK: true}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	for _, name := range []string{"", "  ", "未命名同步任务"} {
		stale := *j
		stale.Name = name
		stale.LastRunAt = nil
		stale.LastRunOK = false
		if err := db.SaveSyncJob(&stale); err != nil {
			t.Fatalf("SaveSyncJob(%q): %v", name, err)
		}
		got, err := db.GetSyncJob("job-1")
		if err != nil {
			t.Fatalf("GetSyncJob: %v", err)
		}
		if got.Name != "AiGo2OD" || got.LastRunAt == nil || !got.LastRunOK {
			t.Fatalf("upsert with name %q erased fields: %+v", name, got)
		}
	}
	// A real rename still sticks.
	j.Name = "AiGo2OD 新名"
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob rename: %v", err)
	}
	got, _ := db.GetSyncJob("job-1")
	if got.Name != "AiGo2OD 新名" {
		t.Fatalf("rename did not stick: %+v", got)
	}
}

// TestMarkSyncJobRunPreservesMidRunChanges (v0.72.48): stamping
// the run outcome must not revert a rename or pause that landed
// while the run was in flight, and must not resurrect a job
// deleted mid-run.
func TestMarkSyncJobRunPreservesMidRunChanges(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	j := &domain.SyncJob{ID: "job-1", Name: "旧名字", SrcMount: "mnt-a", DstMount: "mnt-b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, Enabled: true}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatal(err)
	}
	// Mid-run: renamed and paused from the desktop, pushed here.
	j.Name = "新名字"
	j.Enabled = false
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatal(err)
	}
	next := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	if ok, err := db.MarkSyncJobRun("job-1", true, &next); err != nil || !ok {
		t.Fatalf("MarkSyncJobRun = %v, %v, want true", ok, err)
	}
	got, err := db.GetSyncJob("job-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "新名字" || got.Enabled {
		t.Fatalf("mid-run changes reverted: name=%q enabled=%v", got.Name, got.Enabled)
	}
	if got.LastRunAt == nil || !got.LastRunOK || got.NextRunAt == nil || !got.NextRunAt.Equal(next) {
		t.Fatalf("run stamp missing: %+v", got)
	}
	// Deleted mid-run stays deleted.
	if err := db.DeleteSyncJob("job-1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.MarkSyncJobRun("job-1", true, &next); err != nil || ok {
		t.Fatalf("MarkSyncJobRun deleted = %v, %v, want false", ok, err)
	}
	if _, err := db.GetSyncJob("job-1"); err == nil {
		t.Fatal("MarkSyncJobRun resurrected a deleted job")
	}
}

// TestSyncJobsNoSpoolRoundTrip (v0.72.68 不落盘流式传输):
// the per-job no-spool switch survives SaveSyncJob (insert +
// upsert flip) and UpdateSyncJobIfExists, defaulting false.
func TestSyncJobsNoSpoolRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	j := &domain.SyncJob{
		ID: "job-nospool", Name: "流式任务", SrcMount: "m1",
		DstMount: "m2", Direction: domain.DirectionCopy,
		Compare: domain.CompareSize, RunOn: domain.RunOnAgent,
		Enabled: true, NoSpool: true,
	}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	jobs, err := db.ListSyncJobs()
	if err != nil || len(jobs) != 1 || !jobs[0].NoSpool {
		t.Fatalf("NoSpool=true not preserved: %+v, %v", jobs, err)
	}
	// Upsert flip back to false.
	j.NoSpool = false
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob upsert: %v", err)
	}
	jobs, _ = db.ListSyncJobs()
	if len(jobs) != 1 || jobs[0].NoSpool {
		t.Fatalf("NoSpool=false upsert not preserved: %+v", jobs)
	}
	// UpdateSyncJobIfExists path.
	j.NoSpool = true
	ok, err := db.UpdateSyncJobIfExists(j)
	if err != nil || !ok {
		t.Fatalf("UpdateSyncJobIfExists: ok=%v err=%v", ok, err)
	}
	jobs, _ = db.ListSyncJobs()
	if len(jobs) != 1 || !jobs[0].NoSpool {
		t.Fatalf("NoSpool via UpdateSyncJobIfExists not preserved: %+v", jobs)
	}
}

// TestListSyncJobsNewestFirst (v0.72.69): the task list is
// newest-first. Jobs saved back-to-back share a created_at
// second, so rowid must break the tie by insertion order —
// last saved on top.
func TestListSyncJobsNewestFirst(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	for _, id := range []string{"job-old", "job-mid", "job-new"} {
		j := &domain.SyncJob{
			ID: id, Name: id, SrcMount: "m1", DstMount: "m2",
			Direction: domain.DirectionCopy, Compare: domain.CompareSize,
			RunOn: domain.RunOnLocal, Enabled: true,
		}
		if err := db.SaveSyncJob(j); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", id, err)
		}
	}
	// Age job-old explicitly so created_at ordering is also
	// exercised, not only the rowid tie-break.
	if _, err := db.SQL.Exec(`UPDATE sync_jobs SET created_at='2026-01-01T00:00:00Z' WHERE id='job-old'`); err != nil {
		t.Fatalf("age job-old: %v", err)
	}
	jobs, err := db.ListSyncJobs()
	if err != nil {
		t.Fatalf("ListSyncJobs: %v", err)
	}
	want := []string{"job-new", "job-mid", "job-old"}
	if len(jobs) != len(want) {
		t.Fatalf("got %d jobs, want %d", len(jobs), len(want))
	}
	for i, id := range want {
		if jobs[i].ID != id {
			t.Fatalf("jobs[%d] = %s, want %s (full order %v)", i, jobs[i].ID, id, []string{jobs[0].ID, jobs[1].ID, jobs[2].ID})
		}
	}
}

// TestSyncJobsConcurrencyRoundTrip (同步任务上传/下载并发分别
// 设置): the per-job upload/download concurrency caps survive
// SaveSyncJob (insert + upsert flip, including back to 0 =
// follow global) and UpdateSyncJobIfExists, defaulting 0.
func TestSyncJobsConcurrencyRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	j := &domain.SyncJob{
		ID: "job-conc", Name: "并发任务", SrcMount: "m1",
		DstMount: "m2", Direction: domain.DirectionCopy,
		Compare: domain.CompareSize, RunOn: domain.RunOnAgent,
		Enabled: true, UploadConcurrency: 3, DownloadConcurrency: 1,
	}
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	jobs, err := db.ListSyncJobs()
	if err != nil || len(jobs) != 1 ||
		jobs[0].UploadConcurrency != 3 || jobs[0].DownloadConcurrency != 1 {
		t.Fatalf("concurrency 3/1 not preserved: %+v, %v", jobs, err)
	}
	// Upsert flip: upload back to 0 (follow global), download up.
	j.UploadConcurrency = 0
	j.DownloadConcurrency = 16
	if err := db.SaveSyncJob(j); err != nil {
		t.Fatalf("SaveSyncJob upsert: %v", err)
	}
	jobs, _ = db.ListSyncJobs()
	if len(jobs) != 1 || jobs[0].UploadConcurrency != 0 || jobs[0].DownloadConcurrency != 16 {
		t.Fatalf("concurrency 0/16 upsert not preserved: %+v", jobs)
	}
	// UpdateSyncJobIfExists path.
	j.UploadConcurrency = 2
	j.DownloadConcurrency = 5
	ok, err := db.UpdateSyncJobIfExists(j)
	if err != nil || !ok {
		t.Fatalf("UpdateSyncJobIfExists: ok=%v err=%v", ok, err)
	}
	got, err := db.GetSyncJob("job-conc")
	if err != nil || got.UploadConcurrency != 2 || got.DownloadConcurrency != 5 {
		t.Fatalf("concurrency via UpdateSyncJobIfExists not preserved: %+v, %v", got, err)
	}
}
