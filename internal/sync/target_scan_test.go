// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// countingProvider wraps fileTreeProvider counting List calls, so
// the targeted-scan tests prove no directory listing happens at
// all. statErr, when set, makes every Stat fail with it — the
// ambiguous-error case.
type countingProvider struct {
	*fileTreeProvider
	listCalls int
	statErr   error
}

func (p *countingProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	p.listCalls++
	return p.fileTreeProvider.List(ctx, ref)
}

func (p *countingProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if p.statErr != nil {
		return domain.Node{}, p.statErr
	}
	return p.fileTreeProvider.Stat(ctx, ref)
}

func targetTree(t *testing.T) *countingProvider {
	t.Helper()
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	return &countingProvider{fileTreeProvider: newFileTreeProvider(map[string]*fileTreeEntry{
		"/backup":           {isDir: true, mtime: now},
		"/backup/a.iso":     {isDir: false, data: []byte("target-bytes"), mtime: now},
		"/backup/other.txt": {isDir: false, data: []byte("unrelated"), mtime: now},
		"/backup/sub":       {isDir: true, mtime: now},
		"/backup/sub/deep":  {isDir: false, data: []byte("deep"), mtime: now},
		"/backup/sub/deep2": {isDir: false, data: []byte("deep2"), mtime: now},
	})}
}

// TestScanShallowOneLevel (v0.33.0): the target tree holds files
// at the top level and files nested under a subdirectory. A
// shallow scan returns exactly the top level — the files and the
// subdirectory node itself — with one List call and no recursion:
// the nested files never enter the snapshot.
func TestScanShallowOneLevel(t *testing.T) {
	p := targetTree(t)
	snap, err := ScanShallow(context.Background(), p, "/backup")
	if err != nil {
		t.Fatalf("ScanShallow: %v", err)
	}
	want := map[string]bool{"/a.iso": true, "/other.txt": true, "/sub": true}
	if len(snap.Nodes) != len(want) {
		t.Fatalf("snapshot keys = %v, want %v", keysOf(snap), want)
	}
	for k := range want {
		if _, ok := snap.Nodes[k]; !ok {
			t.Fatalf("snapshot keys = %v, want %v", keysOf(snap), want)
		}
	}
	if p.listCalls != 1 {
		t.Fatalf("List ran %d times, want exactly 1 — no recursion into subdirectories", p.listCalls)
	}
}

// TestScanTargetForFileExists: the target file is there, among
// many unrelated files and subdirectories. The snapshot holds
// exactly that one node, keyed "/a.iso" with the target's own
// metadata — and no List ran at all.
func TestScanTargetForFileExists(t *testing.T) {
	p := targetTree(t)
	snap, err := ScanTargetForFile(context.Background(), p, "/backup", "a.iso")
	if err != nil {
		t.Fatalf("ScanTargetForFile: %v", err)
	}
	if len(snap.Nodes) != 1 {
		t.Fatalf("snapshot has %d nodes, want exactly 1", len(snap.Nodes))
	}
	if n, ok := snap.Nodes["/a.iso"]; !ok {
		t.Fatalf("snapshot keys = %v, want /a.iso", keysOf(snap))
	} else if n.IsDir || n.Size != int64(len("target-bytes")) {
		t.Fatalf("node = %+v, want the target file with its own size", n)
	}
	if p.listCalls != 0 {
		t.Fatalf("List ran %d times, want 0 — the target folder must not be walked", p.listCalls)
	}
}

// TestScanTargetForFileMissing: the target file is provably
// absent (ErrNotFound) while the folder holds other files. The
// snapshot is empty — the plan is a copy — and again no List ran.
func TestScanTargetForFileMissing(t *testing.T) {
	p := targetTree(t)
	snap, err := ScanTargetForFile(context.Background(), p, "/backup", "nope.iso")
	if err != nil {
		t.Fatalf("ScanTargetForFile missing must not error: %v", err)
	}
	if len(snap.Nodes) != 0 {
		t.Fatalf("snapshot has %d nodes, want empty", len(snap.Nodes))
	}
	if p.listCalls != 0 {
		t.Fatalf("List ran %d times, want 0", p.listCalls)
	}
}

// TestScanTargetForFileTargetDirMissing: the whole target folder
// is gone. The file is certainly missing too, so the snapshot is
// empty (plan: copy) rather than an error.
func TestScanTargetForFileTargetDirMissing(t *testing.T) {
	p := targetTree(t)
	snap, err := ScanTargetForFile(context.Background(), p, "/gone", "a.iso")
	if err != nil {
		t.Fatalf("ScanTargetForFile gone dir must not error: %v", err)
	}
	if len(snap.Nodes) != 0 {
		t.Fatalf("snapshot has %d nodes, want empty", len(snap.Nodes))
	}
}

// TestScanTargetForFileAmbiguousError: a Stat failure that is NOT
// a provable absence must fail the call — never masquerade as an
// empty snapshot, or a bidirectional plan would lose conflict
// detection and silently overwrite the target's newer copy.
func TestScanTargetForFileAmbiguousError(t *testing.T) {
	p := targetTree(t)
	p.statErr = fmt.Errorf("tree: connection reset by peer")
	_, err := ScanTargetForFile(context.Background(), p, "/backup", "a.iso")
	if err == nil {
		t.Fatal("ambiguous Stat error must fail ScanTargetForFile, got an empty snapshot")
	}
	if storage.IsNotFound(err) {
		t.Fatalf("ambiguous error %v must not read as not-found", err)
	}
	if !errors.Is(err, p.statErr) {
		t.Fatalf("error %v must wrap the Stat failure", err)
	}
}

// TestScanTargetForFileDirSameName: the target path is a directory
// with the same name. It is kept as that one directory node —
// exactly what a full scan would report — so Compare flags
// file-vs-directory as modified and the upload fails at execution
// like before. The helper invents no friendlier answer.
func TestScanTargetForFileDirSameName(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	p := &countingProvider{fileTreeProvider: newFileTreeProvider(map[string]*fileTreeEntry{
		"/backup":       {isDir: true, mtime: now},
		"/backup/a.iso": {isDir: true, mtime: now},
	})}
	snap, err := ScanTargetForFile(context.Background(), p, "/backup", "a.iso")
	if err != nil {
		t.Fatalf("ScanTargetForFile: %v", err)
	}
	if len(snap.Nodes) != 1 {
		t.Fatalf("snapshot has %d nodes, want exactly 1", len(snap.Nodes))
	}
	if n := snap.Nodes["/a.iso"]; !n.IsDir {
		t.Fatalf("node = %+v, want the directory", n)
	}
	if p.listCalls != 0 {
		t.Fatalf("List ran %d times, want 0", p.listCalls)
	}
}

// TestScanTargetForFileBadName refuses an empty name instead of
// Stat'ing the target folder itself.
func TestScanTargetForFileBadName(t *testing.T) {
	p := targetTree(t)
	if _, err := ScanTargetForFile(context.Background(), p, "/backup", ""); err == nil {
		t.Fatal("empty name must fail")
	}
	if _, err := ScanTargetForFile(context.Background(), p, "/backup", "/"); err == nil {
		t.Fatal("root name must fail")
	}
}

// TestBidirectionalOneSidedChange is the merge-table half of the
// single-file bidirectional story: the change lists here are
// baseline-style (source unchanged, target modified), and the
// plan must carry the target's version over to the source — one
// update item, no conflict. PreviewJob's live-vs-live compare
// cannot attribute a change to one side, so through PreviewJob a
// differing file is always a conflict (see the app-level test);
// this proves the one-sided rule where it actually lives.
func TestBidirectionalOneSidedChange(t *testing.T) {
	now := time.Now()
	srcChange := []Change{} // source unchanged vs baseline
	dstChange := []Change{{
		Path: "/a.iso", Kind: ChangeModified,
		Src:    &domain.Node{Path: "/a.iso", Size: 20, ModTime: now},
		Dst:    &domain.Node{Path: "/a.iso", Size: 10, ModTime: now.Add(-time.Hour)},
		Reason: "modification time differs",
	}}
	plan := BuildBidirectionalPlanWithLocal("j1", srcChange, dstChange, false)
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionUpdate {
		t.Fatalf("one-sided target change must be one update item, got %+v", plan.Items)
	}
	if len(plan.Conflicts) != 0 {
		t.Fatalf("one-sided change must not conflict, got %d", len(plan.Conflicts))
	}
	if plan.Items[0].Note == "" {
		t.Fatal("update item needs a note saying which side it comes from")
	}
}
