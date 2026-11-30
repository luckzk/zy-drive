// SPDX-License-Identifier: MPL-2.0
package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestPreviewAndRunFileRootLocal is the end-to-end proof for the
// file-root fix, through the real local provider (no fake): a job
// whose source root is a single .iso file previews to exactly one
// upload, runs to completion, and lands the file's bytes on the
// target — the run the user reported as "完成 0/0/0".
func TestPreviewAndRunFileRootLocal(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	iso := []byte("fake-iso-bytes-67MB-would-go-here")
	if err := os.WriteFile(filepath.Join(srcDir, "alpine.iso"), iso, 0o644); err != nil {
		t.Fatalf("write src file: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-file-root", Name: "iso copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "alpine.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob file root: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "/alpine.iso" || plan.Items[0].Action != domain.ActionUpload {
		t.Fatalf("plan = %+v, want one upload of /alpine.iso", plan.Items)
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob file root: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "alpine.iso"))
	if err != nil {
		t.Fatalf("dst file missing after run: %v", err)
	}
	if string(got) != string(iso) {
		t.Fatalf("dst file = %q, want %q", got, iso)
	}
	runs, err := a.DB.ListRuns(job.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns: %v, %d runs, want 1 recorded run", err, len(runs))
	}
	if runs[0].Status != domain.RunCompleted {
		t.Fatalf("recorded run status = %v, want completed", runs[0].Status)
	}
}

// TestPreviewAndRunFileToFileLocal: both roots are single files
// with different names. The target file receives the source
// file's content (one update, not an upload-plus-delete pair),
// and the source file is untouched.
func TestPreviewAndRunFileToFileLocal(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.iso"), []byte("new-content"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "b.iso"), []byte("old"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-file-file", Name: "iso replace",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + filepath.Join(dstDir, "b.iso"),
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob file-to-file: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionUpdate {
		t.Fatalf("plan = %+v, want one update (no spurious delete)", plan.Items)
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob file-to-file: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "b.iso"))
	if err != nil {
		t.Fatalf("dst file missing after run: %v", err)
	}
	if string(got) != "new-content" {
		t.Fatalf("dst file = %q, want %q", got, "new-content")
	}
	if _, err := os.Stat(filepath.Join(srcDir, "a.iso")); err != nil {
		t.Fatalf("source file must survive: %v", err)
	}
}

// TestPreviewFolderSourceFileTarget: a whole folder cannot sync
// into one file — PreviewJob must say so clearly instead of
// planning against a one-entry target snapshot.
func TestPreviewFolderSourceFileTarget(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "single.txt"), []byte("y"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-folder-file", Name: "folder into file",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + filepath.Join(dstDir, "single.txt"),
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	_, err := a.PreviewJob(ctx, job)
	if err == nil {
		t.Fatal("PreviewJob folder-into-file must error, got a plan")
	}
	if !strings.Contains(err.Error(), "single file") {
		t.Fatalf("error %q must say the target is a single file", err)
	}
}

// TestPreviewAndRunMirrorDeleteDefaultOff (§20, local end to end):
// with the global delete switch off (the default), a mirror
// preview strips the delete, counts it deferred, and the run
// completes with the target-only file still on disk.
func TestPreviewAndRunMirrorDeleteDefaultOff(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "stale.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-mirror-off", Name: "mirror off",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if plan.HasDeletes || plan.DeleteCount != 0 {
		t.Fatalf("switch off: plan must not carry deletes, got %+v", plan)
	}
	if !plan.DeletesDeferred || plan.DeferredDeleteCount != 1 {
		t.Fatalf("switch off: plan must defer 1 delete, got deferred=%v count=%d", plan.DeletesDeferred, plan.DeferredDeleteCount)
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if run.DeferredDeletes != 1 {
		t.Fatalf("run DeferredDeletes = %d, want 1", run.DeferredDeletes)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "stale.txt")); err != nil {
		t.Fatalf("switch off: stale.txt must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "keep.txt")); err != nil {
		t.Fatalf("keep.txt must land: %v", err)
	}
}

// TestPreviewAndRunMirrorDeleteJobOn (§20 per-job override): the
// same mirror job with DeleteEnabled=true flows the delete even
// though the global switch is off.
func TestPreviewAndRunMirrorDeleteJobOn(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "stale.txt"), []byte("stale"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	// 20 files on both sides, so the target holds 21 files and
	// the single delete is ~5% — under both gate thresholds.
	// (With only stale.txt on the target, 1 delete would be
	// 100% of the target and the gate would rightly trip.)
	for i := 0; i < 20; i++ {
		name := "common" + string(rune('a'+i)) + ".txt"
		if err := os.WriteFile(filepath.Join(srcDir, name), []byte("c"), 0o644); err != nil {
			t.Fatalf("write src common: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dstDir, name), []byte("c"), 0o644); err != nil {
			t.Fatalf("write dst common: %v", err)
		}
	}
	job := &domain.SyncJob{
		ID: "j-mirror-on", Name: "mirror on",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, DeleteEnabled: domain.BoolPtr(true),
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if !plan.HasDeletes || plan.DeleteCount != 1 {
		t.Fatalf("job override on: plan must carry 1 delete, got %+v", plan)
	}
	if plan.GateTriggered {
		t.Fatalf("1 delete must not trip the gate")
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "stale.txt")); err == nil {
		t.Fatalf("job override on: stale.txt must be deleted")
	}
}

// TestPreviewSingleFileCopyTargetHasOtherFiles (§27, v0.27.0):
// a single-file Copy job whose target folder holds unrelated
// files — including in subdirectories — previews to exactly one
// upload, with TargetFileCount 0 (the target file is absent, so
// the targeted snapshot is empty). The old full-scan preview
// would have listed the whole target tree; the plan is the same,
// the scan is one Stat. Running it lands the file and leaves the
// unrelated files untouched.
func TestPreviewSingleFileCopyTargetHasOtherFiles(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.iso"), []byte("iso-bytes"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "other.txt"), []byte("unrelated"), 0o644); err != nil {
		t.Fatalf("write dst other: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dstDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir dst sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "sub", "deep.txt"), []byte("deep"), 0o644); err != nil {
		t.Fatalf("write dst deep: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-single-copy", Name: "single copy",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "/a.iso" || plan.Items[0].Action != domain.ActionUpload {
		t.Fatalf("plan = %+v, want one upload of /a.iso", plan.Items)
	}
	if plan.TargetFileCount != 0 {
		t.Fatalf("TargetFileCount = %d, want 0 (target file absent, snapshot empty)", plan.TargetFileCount)
	}
	if plan.HasDeletes || plan.DeleteCount != 0 {
		t.Fatalf("copy plan must carry no deletes, got %+v", plan)
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "other.txt")); err != nil {
		t.Fatalf("unrelated target file must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "sub", "deep.txt")); err != nil {
		t.Fatalf("unrelated deep target file must survive: %v", err)
	}
}

// TestPreviewSingleFileCopyTargetIdentical: the target file is
// already there, same bytes and same mtime — the targeted Stat
// sees it, the plan is empty, TargetFileCount is 1.
func TestPreviewSingleFileCopyTargetIdentical(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	for _, dir := range []string{srcDir, dstDir} {
		if err := os.WriteFile(filepath.Join(dir, "a.iso"), []byte("same-bytes"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chtimes(filepath.Join(dir, "a.iso"), mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	job := &domain.SyncJob{
		ID: "j-single-same", Name: "single same",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 0 {
		t.Fatalf("identical target must plan nothing, got %+v", plan.Items)
	}
	if plan.TargetFileCount != 1 {
		t.Fatalf("TargetFileCount = %d, want 1 (target file exists)", plan.TargetFileCount)
	}
}

// TestPreviewSingleFileMirrorDeleteJobOn (§27, v0.27.0 — the hazard
// fix): a single-file Mirror job with the delete switch ON, whose
// target folder holds unrelated files in the top level and in a
// subdirectory. Before the targeted scan, Compare saw every
// target-only node as ChangeDeleted and Mirror turned them into
// delete items — with the switch on, the run would have deleted
// the unrelated files. Now the plan is exactly one update and
// zero deletes, and the run leaves the unrelated files alone.
func TestPreviewSingleFileMirrorDeleteJobOn(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.iso"), []byte("new-longer-content"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "a.iso"), []byte("old"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "other.txt"), []byte("unrelated"), 0o644); err != nil {
		t.Fatalf("write dst other: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dstDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir dst sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "sub", "deep.txt"), []byte("deep"), 0o644); err != nil {
		t.Fatalf("write dst deep: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-single-mirror", Name: "single mirror",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, DeleteEnabled: domain.BoolPtr(true),
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "/a.iso" || plan.Items[0].Action != domain.ActionUpdate {
		t.Fatalf("plan = %+v, want one update of /a.iso", plan.Items)
	}
	if plan.HasDeletes || plan.DeleteCount != 0 {
		t.Fatalf("single-file mirror must carry no deletes, got %+v", plan)
	}
	if plan.GateTriggered {
		t.Fatalf("a plan with no deletes must not trip the gate")
	}
	if plan.TargetFileCount != 1 {
		t.Fatalf("TargetFileCount = %d, want 1", plan.TargetFileCount)
	}
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "other.txt")); err != nil {
		t.Fatalf("unrelated target file must survive the mirror run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "sub", "deep.txt")); err != nil {
		t.Fatalf("unrelated deep target file must survive the mirror run: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dstDir, "a.iso"))
	if err != nil || string(got) != "new-longer-content" {
		t.Fatalf("dst a.iso = %q, want updated content", got)
	}
}

// TestPreviewSingleFileBidirectionalConflict: PreviewJob compares
// the two live snapshots against each other (no baseline is
// loaded — SaveBaseline/LoadBaseline have no production callers),
// so a file that differs on the two sides is a conflict, whichever
// side is newer. The targeted snapshot preserves this exactly:
// one conflict item and one conflict detail, nothing else.
func TestPreviewSingleFileBidirectionalConflict(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.iso"), []byte("src-bytes"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "a.iso"), []byte("dst-bytes-longer"), 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "other.txt"), []byte("unrelated"), 0o644); err != nil {
		t.Fatalf("write dst other: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-single-bidir", Name: "single bidir",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionBidirectional, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionConflict {
		t.Fatalf("plan = %+v, want one conflict item", plan.Items)
	}
	if len(plan.Conflicts) != 1 {
		t.Fatalf("plan must carry one conflict detail, got %d", len(plan.Conflicts))
	}
	if plan.TargetFileCount != 1 {
		t.Fatalf("TargetFileCount = %d, want 1", plan.TargetFileCount)
	}
}

// TestPreviewSingleFileBidirectionalIdentical: both sides already
// agree — the bidirectional plan is empty, and the unrelated
// target file never appears in it.
func TestPreviewSingleFileBidirectionalIdentical(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	for _, dir := range []string{srcDir, dstDir} {
		if err := os.WriteFile(filepath.Join(dir, "a.iso"), []byte("same-bytes"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chtimes(filepath.Join(dir, "a.iso"), mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dstDir, "other.txt"), []byte("unrelated"), 0o644); err != nil {
		t.Fatalf("write dst other: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-single-bidir-same", Name: "single bidir same",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionBidirectional, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 0 || len(plan.Conflicts) != 0 {
		t.Fatalf("identical sides must plan nothing, got items=%+v conflicts=%d", plan.Items, len(plan.Conflicts))
	}
}

// TestPreviewSingleFileTargetStatError: the target Stat fails with
// an error that is NOT a provable absence (here ENOTDIR — the
// target folder sits under a file). PreviewJob must fail, not
// silently plan a copy as if the target file were missing.
func TestPreviewSingleFileTargetStatError(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "a.iso"), []byte("iso-bytes"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "blocker"), []byte("not a dir"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-single-stat-err", Name: "single stat err",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + filepath.Join(srcDir, "a.iso"),
		DstMount: domain.LocalMountID, DstRef: "local://" + filepath.Join(dstDir, "blocker", "sub"),
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	_, err := a.PreviewJob(ctx, job)
	if err == nil {
		t.Fatal("ambiguous target Stat error must fail the preview, got a plan")
	}
	if !strings.Contains(err.Error(), "preview scan target") {
		t.Fatalf("error %q must point at the target scan", err)
	}
}
func TestPreviewMirrorDeleteGateTrips(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	for i := 0; i < 21; i++ {
		name := "stale" + string(rune('a'+i)) + ".txt"
		if err := os.WriteFile(filepath.Join(dstDir, name), []byte("stale"), 0o644); err != nil {
			t.Fatalf("write dst: %v", err)
		}
	}
	job := &domain.SyncJob{
		ID: "j-mirror-gate", Name: "mirror gate",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, DeleteEnabled: domain.BoolPtr(true),
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if !plan.GateTriggered || plan.GateReason == "" {
		t.Fatalf("21 deletes must trip the gate, got %+v", plan)
	}
	if _, err := a.RunJob(ctx, job, plan); err == nil {
		t.Fatalf("unconfirmed gate plan must be refused")
	}
	// Confirmed: the run goes through and deletes.
	plan.ConfirmDeletes = true
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("confirmed RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "stalea.txt")); err == nil {
		t.Fatalf("confirmed run must delete the stale files")
	}
}
