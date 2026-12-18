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

// TestEffectiveDstRef (v0.33.0): the Copy default-target
// resolution, without any provider involved. A picked DstRef
// always wins; Copy falls back to the current folder; Mirror /
// bidirectional never consult DstCurrentRef — an empty DstRef
// there still means the mount root.
func TestEffectiveDstRef(t *testing.T) {
	cases := []struct {
		name string
		job  *domain.SyncJob
		want string
	}{
		{"picked wins", &domain.SyncJob{Direction: domain.DirectionCopy, DstRef: "/picked", DstCurrentRef: "/current"}, "/picked"},
		{"copy default", &domain.SyncJob{Direction: domain.DirectionCopy, DstCurrentRef: "/current"}, "/current"},
		{"copy neither", &domain.SyncJob{Direction: domain.DirectionCopy}, ""},
		{"mirror ignores current", &domain.SyncJob{Direction: domain.DirectionMirror, DstCurrentRef: "/current"}, ""},
		{"bidirectional ignores current", &domain.SyncJob{Direction: domain.DirectionBidirectional, DstCurrentRef: "/current"}, ""},
		{"nil job", nil, ""},
	}
	for _, tc := range cases {
		if got := EffectiveDstRef(tc.job); got != tc.want {
			t.Errorf("%s: EffectiveDstRef = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// writeDated writes content under dir/name and pins its mtime, so
// two copies compare equal under CompareSizeTime.
func writeDated(t *testing.T, dir, name, content string, mtime time.Time) {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	if err := os.Chtimes(full, mtime, mtime); err != nil {
		t.Fatalf("chtimes %s: %v", full, err)
	}
}

// TestPreviewCopyDefaultTargetRecursive (v0.53.0, was
// TestPreviewCopyDefaultTargetShallow in v0.33.0): a Copy job
// whose target was never picked previews against the right
// pane's current folder, scanned in full like every other
// direction. The top-level file that already matches plans
// nothing — and now the nested file that already matches
// plans nothing too (the shallow scan used to plan it as a
// fresh upload, re-uploading every nested file). The
// target-only nested file is never a delete (Copy never
// deletes). TargetFileCount counts the whole tree (3: the top
// file + both nested files).
func TestPreviewCopyDefaultTargetRecursive(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	writeDated(t, srcDir, "top.txt", "top", mtime)
	writeDated(t, srcDir, filepath.Join("sub", "nested.txt"), "nested", mtime)
	writeDated(t, dstDir, "top.txt", "top", mtime)
	writeDated(t, dstDir, filepath.Join("sub", "nested.txt"), "nested", mtime)
	writeDated(t, dstDir, filepath.Join("sub", "other.txt"), "other", mtime)

	job := &domain.SyncJob{
		ID: "j-copy-default", Name: "copy default",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "", DstCurrentRef: "local://" + dstDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 0 {
		t.Fatalf("plan = %+v, want empty (nested file already matches)", plan.Items)
	}
	if plan.TargetFileCount != 3 {
		t.Fatalf("TargetFileCount = %d, want 3 (whole tree)", plan.TargetFileCount)
	}
	if plan.HasDeletes || plan.DeleteCount != 0 {
		t.Fatalf("copy plan must carry no deletes, got %+v", plan)
	}
	// The run executes the same plan into the same default
	// target: nothing is re-uploaded, the target-only file
	// survives, and the top-level file is untouched.
	run, err := a.RunJob(ctx, job, plan)
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "sub", "other.txt")); err != nil {
		t.Fatalf("target-only file must survive a copy run: %v", err)
	}
}

// TestPreviewCopyExplicitTargetDeep (v0.33.0): the same tree, but
// the target was explicitly picked — DstCurrentRef (a different,
// emptier folder) is ignored and the full recursive scan applies,
// so the nested file that already matches plans nothing and the
// preview is empty. TargetFileCount proves the deep scan saw the
// nested files (3).
func TestPreviewCopyExplicitTargetDeep(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	otherDir := t.TempDir()
	writeDated(t, srcDir, "top.txt", "top", mtime)
	writeDated(t, srcDir, filepath.Join("sub", "nested.txt"), "nested", mtime)
	writeDated(t, dstDir, "top.txt", "top", mtime)
	writeDated(t, dstDir, filepath.Join("sub", "nested.txt"), "nested", mtime)
	writeDated(t, dstDir, filepath.Join("sub", "other.txt"), "other", mtime)

	job := &domain.SyncJob{
		ID: "j-copy-explicit", Name: "copy explicit",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir, DstCurrentRef: "local://" + otherDir,
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 0 {
		t.Fatalf("identical sides must plan nothing, got %+v", plan.Items)
	}
	if plan.TargetFileCount != 3 {
		t.Fatalf("TargetFileCount = %d, want 3 (deep scan saw the nested files)", plan.TargetFileCount)
	}
}

// TestPreviewMirrorIgnoresDstCurrentRef (v0.33.0): Mirror with an
// explicitly picked target never consults DstCurrentRef — the
// plan is built against DstRef. The picked target holds keep.txt
// (identical) and nothing else; the "current" folder is empty.
// A plan built against the current folder would upload keep.txt
// as well; the real plan uploads only the file the picked target
// lacks.
func TestPreviewMirrorIgnoresDstCurrentRef(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	mtime := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	otherDir := t.TempDir()
	writeDated(t, srcDir, "keep.txt", "keep", mtime)
	writeDated(t, srcDir, "only-src.txt", "only", mtime)
	writeDated(t, dstDir, "keep.txt", "keep", mtime)

	job := &domain.SyncJob{
		ID: "j-mirror-current", Name: "mirror current",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "local://" + dstDir, DstCurrentRef: "local://" + otherDir,
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob: %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "/only-src.txt" || plan.Items[0].Action != domain.ActionUpload {
		t.Fatalf("plan = %+v, want exactly one upload of /only-src.txt", plan.Items)
	}
	if plan.TargetFileCount != 1 {
		t.Fatalf("TargetFileCount = %d, want 1 (picked target only)", plan.TargetFileCount)
	}
}

// TestSaveSyncJobMaterializesCopyDefaultTarget (v0.33.0): saving
// a Copy job with no picked target stores the folder that was
// current when it was saved as DstRef and clears the transient
// field — the stored job is self-contained, so a later run
// targets that same folder. Mirror keeps the old meaning: an
// empty DstRef stays empty (mount root), and the transient field
// is still cleared.
func TestSaveSyncJobMaterializesCopyDefaultTarget(t *testing.T) {
	a := newTestApp(t)

	job := &domain.SyncJob{
		Name:     "copy default",
		SrcMount: domain.LocalMountID, SrcRef: "local:///tmp/src",
		DstMount: domain.LocalMountID, DstRef: "", DstCurrentRef: "local:///tmp/dst",
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	saved, err := a.SaveSyncJob(job)
	if err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	if saved.DstRef != "local:///tmp/dst" {
		t.Fatalf("saved DstRef = %q, want the materialized current folder", saved.DstRef)
	}
	if saved.DstCurrentRef != "" {
		t.Fatalf("saved DstCurrentRef = %q, want empty (transient)", saved.DstCurrentRef)
	}
	jobs := a.ListSyncJobs()
	if len(jobs) != 1 || jobs[0].DstRef != "local:///tmp/dst" {
		t.Fatalf("stored jobs = %+v, want one job with DstRef local:///tmp/dst", jobs)
	}

	// Mirror with an empty DstRef keeps the old meaning (mount
	// root) and the transient field is still cleared. A cloud
	// target is used here: a local target with an empty DstRef
	// never validated, before this change either.
	mirror := &domain.SyncJob{
		Name:     "mirror default",
		SrcMount: domain.LocalMountID, SrcRef: "local:///tmp/src",
		DstMount: "m1", DstRef: "", DstCurrentRef: "/photos",
		Direction: domain.DirectionMirror, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	savedMirror, err := a.SaveSyncJob(mirror)
	if err != nil {
		t.Fatalf("SaveSyncJob mirror: %v", err)
	}
	if savedMirror.DstRef != "" || savedMirror.DstCurrentRef != "" {
		t.Fatalf("mirror saved DstRef=%q DstCurrentRef=%q, want both empty", savedMirror.DstRef, savedMirror.DstCurrentRef)
	}
}

// TestValidateJobCopyDefaultTargetLocal (v0.33.0): ValidateJob
// judges the effective target — a local Copy job with no picked
// target validates against DstCurrentRef: a proper local:// ref
// passes, a bare path fails, and the current folder equalling
// the source fails as same-folder.
func TestValidateJobCopyDefaultTargetLocal(t *testing.T) {
	base := &domain.SyncJob{
		ID: "j-validate-default", Name: "validate default",
		SrcMount: domain.LocalMountID, SrcRef: "local:///tmp/src",
		DstMount: domain.LocalMountID, DstRef: "", DstCurrentRef: "local:///tmp/dst",
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal,
	}
	if err := ValidateJob(base); err != nil {
		t.Fatalf("copy with local current folder must validate: %v", err)
	}
	bad := *base
	bad.DstCurrentRef = "/tmp/dst"
	if err := ValidateJob(&bad); err == nil {
		t.Fatal("a non-local:// target ref must be rejected")
	}
	same := *base
	same.DstCurrentRef = "local:///tmp/src"
	if err := ValidateJob(&same); err == nil {
		t.Fatal("current folder equalling the source must be rejected as same-folder")
	}
}

// TestPreviewCopyDefaultTargetRecursiveLocal (v0.53.0): the Copy
// default target — nothing picked, the right pane's current
// folder stands in via DstCurrentRef — is now scanned
// recursively, like every other direction. The source holds a
// file nested under a subfolder, and the target folder holds an
// identical copy of it (same bytes, same size): the plan must
// NOT propose an upload for it. Under the old shallow scan
// (v0.33.0) the nested target file never entered the snapshot
// and Compare reported a fresh upload.
func TestPreviewCopyDefaultTargetRecursiveLocal(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	content := []byte("nested-bytes")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir src sub: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dstDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir dst sub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "deep.txt"), content, 0o644); err != nil {
		t.Fatalf("write src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "sub", "deep.txt"), content, 0o644); err != nil {
		t.Fatalf("write dst: %v", err)
	}
	// A file that really is new on the target, so the plan is
	// not empty and the test proves the nested one — and only
	// the nested one — was matched.
	if err := os.WriteFile(filepath.Join(srcDir, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatalf("write src new: %v", err)
	}
	job := &domain.SyncJob{
		ID: "j-copy-default-recursive", Name: "copy default recursive",
		SrcMount: domain.LocalMountID, SrcRef: "local://" + srcDir,
		DstMount: domain.LocalMountID, DstRef: "",
		DstCurrentRef: "local://" + dstDir,
		Direction:     domain.DirectionCopy, Compare: domain.CompareSize,
		RunOn: domain.RunOnLocal,
	}
	plan, err := a.PreviewJob(ctx, job)
	if err != nil {
		t.Fatalf("PreviewJob copy default: %v", err)
	}
	for _, it := range plan.Items {
		if it.Path == "/sub/deep.txt" {
			t.Fatalf("plan contains %s as %v — the nested target file must be matched, not re-uploaded", it.Path, it.Action)
		}
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "/new.txt" || plan.Items[0].Action != domain.ActionUpload {
		t.Fatalf("plan = %+v, want exactly one upload of /new.txt", plan.Items)
	}
}

// TestListSyncJobsNextRunAt (v0.72.10): the desktop card's
// 下次运行 is computed fresh in ListSyncJobs — enabled+scheduled
// jobs get a future NextRunAt, manual and disabled jobs get nil
// (never an invented time).
func TestListSyncJobsNextRunAt(t *testing.T) {
	a := newTestApp(t)
	save := func(id, schedule string, enabled bool) {
		t.Helper()
		if _, err := a.SaveSyncJob(&domain.SyncJob{
			ID: id, Name: id, SrcMount: "mnt-1", DstMount: "mnt-2",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnLocal,
			Schedule: schedule, Enabled: enabled,
		}); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", id, err)
		}
	}
	save("job-daily", "daily 02:00", true)
	save("job-manual", "", true)
	save("job-paused", "daily 02:00", false)
	byID := map[string]*domain.SyncJob{}
	for _, j := range a.ListSyncJobs() {
		byID[j.ID] = j
	}
	if j := byID["job-daily"]; j == nil || j.NextRunAt == nil || !j.NextRunAt.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("job-daily NextRunAt = %v, want a future time", j)
	}
	if j := byID["job-manual"]; j == nil || j.NextRunAt != nil {
		t.Fatalf("job-manual NextRunAt = %v, want nil", j.NextRunAt)
	}
	if j := byID["job-paused"]; j == nil || j.NextRunAt != nil {
		t.Fatalf("job-paused NextRunAt = %v, want nil", j.NextRunAt)
	}
}

// TestSaveSyncJobPreservesNameAndLastRun (v0.72.40): saving an
// existing job with an empty/placeholder name and no lastRun
// (editor or old client) must not wipe the stored name or
// last-run state.
func TestSaveSyncJobPreservesNameAndLastRun(t *testing.T) {
	a := newTestApp(t)
	last := time.Now().UTC().Add(-time.Hour)
	job := &domain.SyncJob{
		ID: "job-keep", Name: "AiGo2OD",
		SrcMount: domain.LocalMountID, SrcRef: "local:///tmp/src",
		DstMount: domain.LocalMountID, DstRef: "local:///tmp/dst",
		Direction: domain.DirectionCopy, Compare: domain.CompareSizeTime,
		RunOn: domain.RunOnLocal, LastRunAt: &last, LastRunOK: true,
	}
	if _, err := a.SaveSyncJob(job); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	again := *job
	again.Name = "未命名同步任务"
	again.LastRunAt = nil
	again.LastRunOK = false
	saved, err := a.SaveSyncJob(&again)
	if err != nil {
		t.Fatalf("SaveSyncJob again: %v", err)
	}
	if saved.Name != "AiGo2OD" {
		t.Fatalf("name = %q, want preserved AiGo2OD", saved.Name)
	}
	if saved.LastRunAt == nil || !saved.LastRunOK {
		t.Fatalf("lastRun wiped: %+v", saved)
	}
}

// TestJobConcurrencyResolve (同步任务上传/下载并发分别设置):
// 0 follows the global Settings concurrency, a per-job value
// wins per direction independently.
func TestJobConcurrencyResolve(t *testing.T) {
	cases := []struct {
		name             string
		job              *domain.SyncJob
		global           int
		wantDown, wantUp int
	}{
		{"both follow global", &domain.SyncJob{}, 4, 4, 4},
		{"nil job follows global", nil, 4, 4, 4},
		{"both per-job", &domain.SyncJob{DownloadConcurrency: 1, UploadConcurrency: 3}, 4, 1, 3},
		{"only download per-job", &domain.SyncJob{DownloadConcurrency: 2}, 4, 2, 4},
		{"only upload per-job", &domain.SyncJob{UploadConcurrency: 8}, 4, 4, 8},
	}
	for _, tc := range cases {
		down, up := jobConcurrency(tc.job, tc.global)
		if down != tc.wantDown || up != tc.wantUp {
			t.Fatalf("%s: jobConcurrency = (%d, %d), want (%d, %d)",
				tc.name, down, up, tc.wantDown, tc.wantUp)
		}
	}
}

// TestValidateJobConcurrencyRange: per-job concurrency must be
// 0 (follow global) or 1–16, rejected in plain words otherwise.
func TestValidateJobConcurrencyRange(t *testing.T) {
	base := domain.SyncJob{
		SrcMount: "m1", SrcRef: "/a", DstMount: "m2", DstRef: "/b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnLocal,
	}
	for _, v := range []int{0, 1, 16} {
		j := base
		j.UploadConcurrency, j.DownloadConcurrency = v, v
		if err := ValidateJob(&j); err != nil {
			t.Fatalf("concurrency %d must validate: %v", v, err)
		}
	}
	for _, tc := range []struct {
		up, down int
		want     string
	}{
		{17, 0, "上传并发"},
		{-1, 0, "上传并发"},
		{0, 17, "下载并发"},
		{0, -1, "下载并发"},
	} {
		j := base
		j.UploadConcurrency, j.DownloadConcurrency = tc.up, tc.down
		err := ValidateJob(&j)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("up=%d down=%d: err = %v, want mention of %s", tc.up, tc.down, err, tc.want)
		}
	}
}
