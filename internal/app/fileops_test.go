// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// fileops_test.go — the right-click menu operations (v0.10.0).
// Local-provider tests run against the real filesystem; the
// cross-cloud move test runs against the fake MEGA driver in
// mounts_test.go (in-memory files, OpenRead faults driven by
// fakeMegaFailRead), with the worker simulated by calling
// ExecuteTransfer directly.

func fakeMegaProviderOf(t *testing.T, a *App, id string) *fakeMegaProvider {
	t.Helper()
	p, err := a.ProviderFor(id)
	if err != nil {
		t.Fatalf("ProviderFor(%s): %v", id, err)
	}
	f, ok := p.(*fakeMegaProvider)
	if !ok {
		t.Fatalf("provider for %s is %T, want *fakeMegaProvider", id, p)
	}
	return f
}

func seedFakeMegaFile(p *fakeMegaProvider, ref, content string) {
	p.files[ref] = fakeMegaEntry{name: filepath.Base(ref), content: []byte(content)}
}

func resetFakeMegaFileOps(t *testing.T) {
	t.Helper()
	fakeMegaSessionErr = nil
	fakeMegaExportSID = "test-session-id"
	fakeMegaFailRead = nil
	fakeMegaFailDelete = nil
}

func addLocalMount(t *testing.T, a *App, dir, name string) *domain.Mount {
	t.Helper()
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: name, Provider: domain.ProviderLocal, LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	return m
}

func writeLocal(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteNodesLocal(t *testing.T) {
	dir := t.TempDir()
	writeLocal(t, dir, "a.txt", "a")
	writeLocal(t, dir, "b.txt", "b")
	writeLocal(t, dir, "sub/c.txt", "c")
	a := newTestApp(t)
	m := addLocalMount(t, a, dir, "本地")
	ctx := context.Background()
	res, err := a.DeleteNodes(ctx, m.ID, []string{"a.txt", "sub"})
	if err != nil {
		t.Fatalf("DeleteNodes: %v", err)
	}
	if len(res.Done) != 2 {
		t.Fatalf("Done = %v, want [a.txt sub]", res.Done)
	}
	if len(res.Failed) != 0 {
		t.Fatalf("Failed = %+v, want none", res.Failed)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("a.txt still on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub")); !os.IsNotExist(err) {
		t.Fatalf("sub/ still on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatalf("b.txt must survive: %v", err)
	}
	// Empty selection and unknown mount fail outright.
	if _, err := a.DeleteNodes(ctx, m.ID, nil); err == nil {
		t.Fatal("DeleteNodes with no refs must fail")
	}
	if _, err := a.DeleteNodes(ctx, "mnt-nope", []string{"a.txt"}); err == nil || !strings.Contains(err.Error(), "找不到这个网盘") || strings.Contains(err.Error(), "mnt-nope") {
		t.Fatalf("DeleteNodes on an unknown mount: got %v, want plain-language error", err)
	}
}

// TestDeleteNodesPerItemFailure: one bad ref only fails itself —
// the rest still run. The fake MEGA driver errors on a missing
// ref (its Delete Stats first); the local driver is idempotent
// instead (os.RemoveAll succeeds on a missing path), so the
// failure case lives here, not in TestDeleteNodesLocal.
func TestDeleteNodesPerItemFailure(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	seedFakeMegaFile(p, "a.txt", "a")
	seedFakeMegaFile(p, "b.txt", "b")
	ctx := context.Background()
	res, err := a.DeleteNodes(ctx, m.ID, []string{"a.txt", "missing.txt"})
	if err != nil {
		t.Fatalf("DeleteNodes: %v", err)
	}
	if len(res.Done) != 1 || res.Done[0] != "a.txt" {
		t.Fatalf("Done = %v, want [a.txt]", res.Done)
	}
	if len(res.Failed) != 1 || res.Failed[0].Path != "missing.txt" {
		t.Fatalf("Failed = %+v, want one failure for missing.txt", res.Failed)
	}
	if _, err := p.Stat(ctx, "b.txt"); err != nil {
		t.Fatalf("b.txt must survive: %v", err)
	}
}

func TestRenameNodeLocal(t *testing.T) {
	dir := t.TempDir()
	writeLocal(t, dir, "a.txt", "a")
	a := newTestApp(t)
	m := addLocalMount(t, a, dir, "本地")
	ctx := context.Background()
	dst, err := a.RenameNode(ctx, m.ID, "a.txt", "renamed.txt")
	if err != nil {
		t.Fatalf("RenameNode: %v", err)
	}
	if dst != "renamed.txt" {
		t.Fatalf("new ref = %q, want \"renamed.txt\"", dst)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("old name still on disk after rename")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "renamed.txt")); err != nil || string(b) != "a" {
		t.Fatalf("renamed file: %v %q", err, b)
	}
	// Renaming into a subfolder keeps the directory: "sub/x.txt"
	// renamed to "y.txt" stays "sub/y.txt".
	writeLocal(t, dir, "sub/x.txt", "x")
	dst, err = a.RenameNode(ctx, m.ID, "sub/x.txt", "y.txt")
	if err != nil || dst != "sub/y.txt" {
		t.Fatalf("RenameNode(sub/x.txt): dst=%q err=%v, want sub/y.txt", dst, err)
	}
	// Bad names are rejected, never passed to the driver.
	for _, bad := range []string{"", "  ", "x/y", `x\y`, ".", ".."} {
		if _, err := a.RenameNode(ctx, m.ID, "renamed.txt", bad); err == nil {
			t.Fatalf("RenameNode(%q) must fail", bad)
		}
	}
	// Same name is a no-op, not an error.
	if dst, err := a.RenameNode(ctx, m.ID, "renamed.txt", "renamed.txt"); err != nil || dst != "renamed.txt" {
		t.Fatalf("RenameNode to the same name: dst=%q err=%v", dst, err)
	}
}

// failingRenameProvider is a fakeBaseProvider whose Rename always
// fails with a raw provider error.
type failingRenameProvider struct {
	fakeBaseProvider
	err error
}

func (f *failingRenameProvider) Rename(context.Context, string, string) error { return f.err }

func (f *failingRenameProvider) Caps() domain.Caps { return domain.Caps{CanRename: true} }

// TestRenameNodeHumanErrorLogsRaw: a provider Rename failure must
// reach the UI as a human sentence (no bare 403 / AccessDenied),
// with the raw error in the backend log. A name clash gets the
// rename-specific branch, not a generic retry prompt.
func TestRenameNodeHumanErrorLogsRaw(t *testing.T) {
	a := newTestApp(t)
	p := &failingRenameProvider{err: errors.New("storage: drive.Rename: 403 AccessDenied")}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, p)
	buf := captureLog(t)
	ctx := context.Background()
	if _, err := a.RenameNode(ctx, "m-drive", "a.txt", "b.txt"); err == nil {
		t.Fatal("RenameNode should fail on a provider error")
	} else {
		msg := err.Error()
		if strings.Contains(msg, "403") || strings.Contains(msg, "AccessDenied") {
			t.Fatalf("RenameNode error leaks raw provider text: %q", msg)
		}
		if !strings.Contains(msg, "重命名失败") || !strings.Contains(msg, "没有权限") {
			t.Fatalf("RenameNode error should be human, got %q", msg)
		}
	}
	if !strings.Contains(buf.String(), "403 AccessDenied") {
		t.Fatalf("backend log must keep the raw error, got %q", buf.String())
	}
	p.err = errors.New("storage: drive.Rename: a file with that name already exists")
	if _, err := a.RenameNode(ctx, "m-drive", "a.txt", "b.txt"); err == nil {
		t.Fatal("RenameNode(name clash) should fail")
	} else if msg := err.Error(); !strings.Contains(msg, "已经有同名文件了") {
		t.Fatalf("RenameNode(name clash) should name the clash in plain language, got %q", msg)
	}
}

func TestMoveNodesSameMountLocal(t *testing.T) {
	dir := t.TempDir()
	writeLocal(t, dir, "a.txt", "a")
	if err := os.Mkdir(filepath.Join(dir, "目标"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	m := addLocalMount(t, a, dir, "本地")
	ctx := context.Background()
	res, err := a.MoveNodes(ctx, m.ID, []string{"a.txt"}, m.ID, "目标")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	// Same-mount move is a synchronous Rename: Done, no transfers.
	if len(res.Done) != 1 || len(res.Transfers) != 0 {
		t.Fatalf("MoveNodes same-mount: Done=%v Transfers=%d, want 1 done and no transfers", res.Done, len(res.Transfers))
	}
	if _, err := os.Stat(filepath.Join(dir, "目标", "a.txt")); err != nil {
		t.Fatalf("moved file not at 目标/a.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("source still at a.txt after the move")
	}
}

func TestMoveNodesSameMountGuards(t *testing.T) {
	dir := t.TempDir()
	writeLocal(t, dir, "a.txt", "a")
	writeLocal(t, dir, "照片/x.txt", "x")
	a := newTestApp(t)
	m := addLocalMount(t, a, dir, "本地")
	ctx := context.Background()
	// A file moved to the folder it already sits in is skipped.
	res, err := a.MoveNodes(ctx, m.ID, []string{"a.txt"}, m.ID, "")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	if len(res.Done) != 0 || len(res.Failed) != 1 {
		t.Fatalf("moving a file onto itself: Done=%v Failed=%+v", res.Done, res.Failed)
	}
	// A folder moved into itself is skipped.
	res, err = a.MoveNodes(ctx, m.ID, []string{"照片"}, m.ID, "照片")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	if len(res.Done) != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Reason, "自己") {
		t.Fatalf("moving a folder into itself: Done=%v Failed=%+v", res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(dir, "照片", "x.txt")); err != nil {
		t.Fatalf("folder must be untouched: %v", err)
	}
}

func TestMoveNodesCrossMountOnlyDeletesCopiedSources(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	fakeMegaFailRead = map[string]bool{"坏.txt": true}
	a := newTestApp(t)
	registerFakeMega(t)
	srcM := addFakeMegaMountAs(t, a, "源盘")
	dstM := addFakeMegaMountAs(t, a, "目标盘")
	srcP := fakeMegaProviderOf(t, a, srcM.ID)
	seedFakeMegaFile(srcP, "好.txt", "hello")
	seedFakeMegaFile(srcP, "坏.txt", "world")
	seedFakeMegaFile(srcP, "照片/a.jpg", "pic")
	ctx := context.Background()
	res, err := a.MoveNodes(ctx, srcM.ID, []string{"好.txt", "坏.txt", "照片"}, dstM.ID, "")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	// Three files expanded (the folder contributes its one file);
	// nothing is Done synchronously on the cross-mount path.
	if len(res.Transfers) != 3 {
		t.Fatalf("Transfers = %d, want 3 (好.txt, 坏.txt, 照片/a.jpg)", len(res.Transfers))
	}
	if len(res.Done) != 0 {
		t.Fatalf("cross-mount Done = %v, want none (copies run async)", res.Done)
	}
	for _, tr := range res.Transfers {
		if !tr.DeleteSource {
			t.Fatalf("move transfer %s must carry DeleteSource", tr.ID)
		}
	}
	// Simulate the worker: execute each queued copy.
	for _, tr := range res.Transfers {
		_ = a.ExecuteTransfer(ctx, tr, func(done, speedBps int64) {})
	}
	// The good copy moved: gone from the source, present at the
	// target with its content.
	if _, err := srcP.Stat(ctx, "好.txt"); err == nil {
		t.Fatal("好.txt must be deleted from the source after a successful copy")
	}
	dstP := fakeMegaProviderOf(t, a, dstM.ID)
	if n, err := dstP.Stat(ctx, "好.txt"); err != nil || n.Size != 5 {
		t.Fatalf("好.txt at the target: %+v %v", n, err)
	}
	// The failed copy never deleted its source, and the target
	// never got it.
	if _, err := srcP.Stat(ctx, "坏.txt"); err != nil {
		t.Fatalf("坏.txt must survive a failed copy: %v", err)
	}
	if _, err := dstP.Stat(ctx, "坏.txt"); err == nil {
		t.Fatal("坏.txt must not be at the target after a failed copy")
	}
	// The folder's file moved too.
	if _, err := srcP.Stat(ctx, "照片/a.jpg"); err == nil {
		t.Fatal("照片/a.jpg must be deleted from the source after a successful copy")
	}
	if _, err := dstP.Stat(ctx, "照片/a.jpg"); err != nil {
		t.Fatalf("照片/a.jpg must be at the target: %v", err)
	}
}

func TestMoveNodesCrossMountEmptyFolder(t *testing.T) {
	// An empty folder has no files to copy: the move creates it
	// at the target and deletes the source synchronously, so it
	// is not a silent no-op.
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	a := newTestApp(t)
	registerFakeMega(t)
	srcM := addFakeMegaMountAs(t, a, "源盘")
	dstM := addFakeMegaMountAs(t, a, "目标盘")
	srcP := fakeMegaProviderOf(t, a, srcM.ID)
	ctx := context.Background()
	if err := srcP.Mkdir(ctx, "空文件夹"); err != nil {
		t.Fatalf("seed empty folder: %v", err)
	}
	res, err := a.MoveNodes(ctx, srcM.ID, []string{"空文件夹"}, dstM.ID, "")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	if len(res.Transfers) != 0 {
		t.Fatalf("Transfers = %d, want 0 (no files inside)", len(res.Transfers))
	}
	if len(res.Done) != 1 || res.Done[0] != "空文件夹" {
		t.Fatalf("Done = %v, want [空文件夹]", res.Done)
	}
	if _, err := srcP.Stat(ctx, "空文件夹"); err == nil {
		t.Fatal("空文件夹 must be deleted from the source")
	}
	dstP := fakeMegaProviderOf(t, a, dstM.ID)
	if n, err := dstP.Stat(ctx, "空文件夹"); err != nil || !n.IsDir {
		t.Fatalf("空文件夹 at the target: %+v %v", n, err)
	}
}

func TestFileOpsCapsDenied(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{} // no CanDelete / CanRename
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	ctx := context.Background()
	if _, err := a.DeleteNodes(ctx, m.ID, []string{"a.txt"}); err == nil || !strings.Contains(err.Error(), "不支持删除") {
		t.Fatalf("DeleteNodes without CanDelete: got %v, want 不支持删除", err)
	}
	if _, err := a.RenameNode(ctx, m.ID, "a.txt", "b.txt"); err == nil || !strings.Contains(err.Error(), "不支持重命名") {
		t.Fatalf("RenameNode without CanRename: got %v, want 不支持重命名", err)
	}
	if _, err := a.MoveNodes(ctx, m.ID, []string{"a.txt"}, m.ID, ""); err == nil || !strings.Contains(err.Error(), "不支持移动") {
		t.Fatalf("MoveNodes without CanRename: got %v, want 不支持移动", err)
	}
}

// failMkdirProvider is a fakeBaseProvider whose Mkdir always fails
// with a raw provider error.
type failMkdirProvider struct {
	fakeBaseProvider
	err error
}

func (f *failMkdirProvider) Mkdir(context.Context, string) error { return f.err }

func (f *failMkdirProvider) Caps() domain.Caps {
	return domain.Caps{CanRename: true, CanDelete: true}
}

// assertFailedHuman checks one FileOpResult Failed reason: a human
// sentence (no raw provider text) with the raw error in the log.
func assertFailedHuman(t *testing.T, buf *bytes.Buffer, reason, raw string, wants ...string) {
	t.Helper()
	if strings.Contains(reason, raw) || strings.Contains(reason, "StatusCode") ||
		strings.Contains(reason, "storage:") || strings.Contains(reason, "AccessDenied") ||
		strings.Contains(reason, "Forbidden") || strings.Contains(reason, "mega:") ||
		strings.Contains(reason, "no such file") {
		t.Fatalf("Failed reason leaks raw text: %q", reason)
	}
	for _, want := range wants {
		if !strings.Contains(reason, want) {
			t.Fatalf("Failed reason = %q, want it to contain %q", reason, want)
		}
	}
	if !strings.Contains(buf.String(), raw) {
		t.Fatalf("backend log must keep the raw error %q, got %q", raw, buf.String())
	}
}

// TestDeleteNodesHumanErrorLogsRaw: a provider Delete failure (and
// a missing ref) must reach Failed as a human sentence, with the
// raw error only in the backend log.
func TestDeleteNodesHumanErrorLogsRaw(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	seedFakeMegaFile(p, "a.txt", "a")
	fakeMegaFailDelete = map[string]bool{"a.txt": true}
	ctx := context.Background()
	buf := captureLog(t)
	res, err := a.DeleteNodes(ctx, m.ID, []string{"a.txt", "missing.txt"})
	if err != nil {
		t.Fatalf("DeleteNodes: %v", err)
	}
	if len(res.Failed) != 2 {
		t.Fatalf("Failed = %+v, want 2 (a.txt delete fault, missing.txt)", res.Failed)
	}
	assertFailedHuman(t, buf, res.Failed[0].Reason, "mega: delete", "删除失败", "没有权限")
	assertFailedHuman(t, buf, res.Failed[1].Reason, "no such file", "删除失败", "找不到这个位置")
}

// TestMoveNodesHumanErrorLogsRaw: a same-mount Rename failure, a
// missing ref, a cross-mount Mkdir failure and a cross-mount
// delete-source failure must all land in Failed as human
// sentences, raw errors only in the backend log.
func TestMoveNodesHumanErrorLogsRaw(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	// Same-mount Rename fails with a raw 403.
	p := &failingRenameProvider{err: errors.New("storage: drive.Rename: 403 AccessDenied")}
	addTestMount(t, a, "m-drive", "工作 Drive", domain.ProviderDrive, p)
	buf := captureLog(t)
	res, err := a.MoveNodes(ctx, "m-drive", []string{"a.txt"}, "m-drive", "目标")
	if err != nil {
		t.Fatalf("MoveNodes: %v", err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("Failed = %+v, want 1 (rename fault)", res.Failed)
	}
	if strings.Contains(res.Failed[0].Reason, "403") || strings.Contains(res.Failed[0].Reason, "AccessDenied") {
		t.Fatalf("Failed reason leaks raw text: %q", res.Failed[0].Reason)
	}
	assertFailedHuman(t, buf, res.Failed[0].Reason, "drive.Rename: 403", "移动失败", "没有权限")

	// Missing ref on the same mount: Stat fails with "no such file".
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	buf2 := captureLog(t)
	res, err = a.MoveNodes(ctx, m.ID, []string{"missing.txt"}, m.ID, "目标")
	if err != nil {
		t.Fatalf("MoveNodes(missing): %v", err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("Failed = %+v, want 1 (missing.txt)", res.Failed)
	}
	assertFailedHuman(t, buf2, res.Failed[0].Reason, "no such file", "移动失败", "找不到这个位置")

	// Cross-mount: empty folder, destination Mkdir fails.
	srcP := fakeMegaProviderOf(t, a, m.ID)
	if err := srcP.Mkdir(ctx, "空文件夹"); err != nil {
		t.Fatalf("seed empty folder: %v", err)
	}
	dstP := &failMkdirProvider{err: errors.New("storage: drive.Mkdir: 403 AccessDenied")}
	addTestMount(t, a, "m-dst", "目标 Drive", domain.ProviderDrive, dstP)
	buf3 := captureLog(t)
	res, err = a.MoveNodes(ctx, m.ID, []string{"空文件夹"}, "m-dst", "")
	if err != nil {
		t.Fatalf("MoveNodes(cross-mount mkdir): %v", err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("Failed = %+v, want 1 (mkdir fault)", res.Failed)
	}
	if strings.Contains(res.Failed[0].Reason, "403") || strings.Contains(res.Failed[0].Reason, "AccessDenied") {
		t.Fatalf("Failed reason leaks raw text: %q", res.Failed[0].Reason)
	}
	assertFailedHuman(t, buf3, res.Failed[0].Reason, "drive.Mkdir: 403", "移动失败", "没有权限")

	// Cross-mount: empty folder, Mkdir succeeds but the source
	// delete fails — the target is ready, the source stays.
	dstM := addFakeMegaMountAs(t, a, "目标盘")
	fakeMegaFailDelete = map[string]bool{"空文件夹": true}
	buf4 := captureLog(t)
	res, err = a.MoveNodes(ctx, m.ID, []string{"空文件夹"}, dstM.ID, "")
	if err != nil {
		t.Fatalf("MoveNodes(cross-mount delete): %v", err)
	}
	if len(res.Failed) != 1 {
		t.Fatalf("Failed = %+v, want 1 (delete fault)", res.Failed)
	}
	if strings.Contains(res.Failed[0].Reason, "mega:") || strings.Contains(res.Failed[0].Reason, "403") {
		t.Fatalf("Failed reason leaks raw text: %q", res.Failed[0].Reason)
	}
	if !strings.Contains(res.Failed[0].Reason, "目标文件夹已建好，但删除源文件夹失败（源文件夹还在）") {
		t.Fatalf("Failed reason should say the target is ready and the source stays, got %q", res.Failed[0].Reason)
	}
	if !strings.Contains(buf4.String(), "mega: delete") {
		t.Fatalf("backend log must keep the raw delete error, got %q", buf4.String())
	}
}
