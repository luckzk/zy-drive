// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/sync"
)

// baselineDstPaths reads the promoted baseline's target listing.
func baselineDstPaths(t *testing.T, a *App, jobID string) map[string]bool {
	t.Helper()
	row, ok, err := a.DB.GetSyncBaseline(jobID)
	if err != nil || !ok {
		t.Fatalf("baseline: ok=%v err=%v", ok, err)
	}
	var dst sync.Snapshot
	if err := json.Unmarshal([]byte(row.DstJSON), &dst); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for p, n := range dst.Nodes {
		if !n.IsDir {
			out[p] = true
		}
	}
	return out
}

func deletePaths(plan *sync.Plan) map[string]bool {
	out := map[string]bool{}
	for _, it := range plan.Items {
		if it.Action == domain.ActionDelete {
			out[it.Path] = true
		}
	}
	return out
}

// TestIncrementalSync (v0.72.51): completing a round promotes
// its snapshot to the incremental baseline; 增量同步 then plans
// only source changes since that round (new / modified /
// vanished), and a target file changed since the baseline is
// not deleted. No baseline → human-word error.
func TestIncrementalSync(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deleteOn := true
	job := &domain.SyncJob{
		DeleteEnabled: &deleteOn,
		ID:            "j-inc", Name: "inc mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	// No baseline yet: incremental refuses in human words.
	if _, err := a.PlanForRunMode(context.Background(), job, nil, nil, true); err == nil ||
		!strings.Contains(err.Error(), "先完整同步一次") {
		t.Fatalf("incremental without baseline err = %v", err)
	}
	// Full round completes → baseline promoted.
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	if !a.HasIncrementalBaseline(job) {
		t.Fatal("no baseline after completed round")
	}
	// Source changes during/after the round: a modified,
	// b vanished, c new.
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("a.txt-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(srcDir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	plan, err := a.PlanForRunMode(context.Background(), job, nil,
		func(s string) { logs = append(logs, s) }, true)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Incremental || plan.IncrementalNote == "" {
		t.Fatalf("plan not marked incremental: %+v", plan)
	}
	got := map[string]domain.RunItemAction{}
	for _, it := range plan.Items {
		got[it.Path] = it.Action
	}
	want := map[string]domain.RunItemAction{
		"/a.txt": domain.ActionUpdate,
		"/b.txt": domain.ActionDelete,
		"/c.txt": domain.ActionUpload,
	}
	if len(got) != len(want) {
		t.Fatalf("incremental items = %v, want %v", got, want)
	}
	for p, act := range want {
		if got[p] != act {
			t.Fatalf("incremental item %s = %s, want %s (all: %v)", p, got[p], act, got)
		}
	}
	if !strings.Contains(strings.Join(logs, "\n"), "增量同步") {
		t.Fatalf("incremental not logged: %v", logs)
	}
	// Target-side edit since the baseline protects b.txt from
	// the incremental delete (plan-time recheck).
	if err := a.DB.DeleteSyncSnapshot(job.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "b.txt"), []byte("b-edited-on-target"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan2, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan2.Items {
		if it.Action == domain.ActionDelete {
			t.Fatalf("delete planned for target-edited file: %+v", plan2.Items)
		}
	}
}

// TestIncrementalGateDeferredDeletesReproposed (v0.72.53): a
// mirror round whose deletes the safety gate held back (local
// "只同步非删除部分", non-delete part empty — the finishRunTask
// path that never reaches runJob) must keep those files in the
// baseline target listing, and the next incremental plan must
// propose them again. A file added to the target after the
// baseline and an excluded target file are never proposed.
func TestIncrementalGateDeferredDeletesReproposed(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("old%02d.txt", i)
		if err := os.WriteFile(filepath.Join(dstDir, name), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dstDir, "excluded.tmp"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	deleteOn := true
	job := &domain.SyncJob{
		DeleteEnabled: &deleteOn,
		ID:            "j-inc-gate", Name: "inc gate mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		Exclude: []string{"*.tmp"},
		RunOn:   domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "waiting-confirm")
	if err := a.ResolveSyncConfirm(job.ID, "non-deletes"); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	if !a.HasIncrementalBaseline(job) {
		t.Fatal("no baseline after gate-deferred round")
	}
	base := baselineDstPaths(t, a, job.ID)
	for i := 0; i < 25; i++ {
		if !base[fmt.Sprintf("/old%02d.txt", i)] {
			t.Fatalf("baseline target listing forgot held-back /old%02d.txt: %v", i, base)
		}
	}
	// Added to the target only after the baseline: not in the
	// baseline listing, so incremental must not propose it.
	if err := os.WriteFile(filepath.Join(dstDir, "manual.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	dels := deletePaths(plan)
	if len(dels) != 25 {
		t.Fatalf("incremental deletes = %v, want the 25 held-back files", dels)
	}
	for i := 0; i < 25; i++ {
		if !dels[fmt.Sprintf("/old%02d.txt", i)] {
			t.Fatalf("incremental plan missing held-back /old%02d.txt: %v", i, dels)
		}
	}
	if dels["/manual.txt"] || dels["/excluded.tmp"] || dels["/keep.txt"] {
		t.Fatalf("incremental proposed a protected file: %v", dels)
	}
}

// TestIncrementalRecheckSkippedDeleteReproposed (v0.72.53): an
// incremental delete the runner's pre-delete recheck skips
// (target edited after the plan was built) stays in the
// baseline target listing and is proposed again by the next
// incremental plan once the target matches the baseline again;
// the run record counts it as held back.
func TestIncrementalRecheckSkippedDeleteReproposed(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for _, dir := range []string{srcDir, dstDir} {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("aaa"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("bbb"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deleteOn := true
	job := &domain.SyncJob{
		DeleteEnabled: &deleteOn,
		ID:            "j-inc-recheck", Name: "inc recheck mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	if err := os.Remove(filepath.Join(srcDir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !deletePaths(plan)["/b.txt"] {
		t.Fatalf("incremental plan missing /b.txt delete: %+v", plan.Items)
	}
	// Target edited between plan and execution: the runner's
	// recheck must skip the delete, not execute it.
	if err := os.WriteFile(filepath.Join(dstDir, "b.txt"), []byte("bbb-edited-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan.ConfirmDeletes = true // 1 of 2 target files trips the gate
	run, err := a.RunJob(context.Background(), job, plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "b.txt")); err != nil {
		t.Fatalf("recheck-skipped file was deleted: %v", err)
	}
	if run.DeferredDeletes != 1 {
		t.Fatalf("run DeferredDeletes = %d, want 1 (recheck skip)", run.DeferredDeletes)
	}
	if !baselineDstPaths(t, a, job.ID)["/b.txt"] {
		t.Fatal("baseline target listing forgot the recheck-skipped /b.txt")
	}
	// Target back to the baseline content: the pending delete
	// is proposed again instead of being forgotten.
	if err := os.WriteFile(filepath.Join(dstDir, "b.txt"), []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan2, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if !deletePaths(plan2)["/b.txt"] {
		t.Fatalf("next incremental plan forgot the skipped delete: %+v", plan2.Items)
	}
}

// TestIncrementalDeleteSwitchOffKeepsPending (v0.72.53): with
// the delete switch off the stored plan is stripped before it
// is saved; the round still promotes a baseline (uploads can
// go incremental) and the target-only file stays pending in
// the baseline listing — proposed by incremental, stripped
// again by the policy, never deleted and never forgotten.
func TestIncrementalDeleteSwitchOffKeepsPending(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	job := &domain.SyncJob{
		ID: "j-inc-switchoff", Name: "inc switch-off mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	if !a.HasIncrementalBaseline(job) {
		t.Fatal("no baseline after switch-off round")
	}
	if !baselineDstPaths(t, a, job.ID)["/old.txt"] {
		t.Fatal("baseline target listing forgot the switch-off pending /old.txt")
	}
	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(deletePaths(plan)) != 0 || plan.DeferredDeleteCount != 1 {
		t.Fatalf("switch-off incremental: deletes=%v deferred=%d, want none/1",
			deletePaths(plan), plan.DeferredDeleteCount)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "old.txt")); err != nil {
		t.Fatalf("switch-off pending file was deleted: %v", err)
	}
}

// TestIncrementalSameSizeEditUnderSizeOnly (v0.72.55): the
// incremental diff is source vs its own baseline (same side),
// so a same-size edit must be caught even when the job's
// cross-side compare is size-only — and the target check must
// not skip it just because the target's upload stamp is newer
// than the source edit. Skipping either way would promote the
// edited listing to the baseline and forget the edit forever.
func TestIncrementalSameSizeEditUnderSizeOnly(t *testing.T) {
	a := newTestApp(t)
	srcDir, dstDir := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.txt", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	job := &domain.SyncJob{
		ID: "j-inc-samesize", Name: "inc same-size copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSize,
		RunOn: domain.RunOnLocal, Enabled: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	if err := a.StartSyncJobAsync(job, nil, false); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, a, job.ID, "done")
	// Same-size edit on the source; target keeps the old bytes
	// with a LATER mtime (cross-disk upload stamp).
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("ABCDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(filepath.Join(srcDir, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	later := srcInfo.ModTime().Add(2 * 60 * 60 * 1e9)
	if err := os.Chtimes(filepath.Join(dstDir, "a.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	plan, err := a.PlanForRunMode(context.Background(), job, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]domain.RunItemAction{}
	for _, it := range plan.Items {
		got[it.Path] = it.Action
	}
	if len(got) != 1 || got["/a.txt"] != domain.ActionUpdate {
		t.Fatalf("incremental items = %v, want only /a.txt update", got)
	}
}
