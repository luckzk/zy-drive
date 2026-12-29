// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func modChange(path string, size int64, mod time.Time) Change {
	return Change{
		Path: path, Kind: ChangeModified,
		Src: &domain.Node{Path: path, Size: size, ModTime: mod},
		Dst: &domain.Node{Path: path, Size: size, ModTime: mod},
	}
}

// TestConflictCopyNameFormat: the preserved name is
// "name (conflict copy from <side> <date> <time>).ext" —
// the time-of-day keeps a second same-day conflict from
// overwriting the first preserved copy, and the sequence
// number covers same-second collisions.
func TestConflictCopyNameFormat(t *testing.T) {
	got := ConflictCopyName("/docs/notes.md", "left", time.Date(2026, 11, 28, 9, 30, 5, 0, time.UTC))
	want := "/docs/notes (conflict copy from left 2026-11-28 09-30-05).md"
	if got != want {
		t.Fatalf("ConflictCopyName = %q, want %q", got, want)
	}
	got = ConflictCopyName("/README", "right", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if got != "/README (conflict copy from right 2026-01-02 00-00-00)" {
		t.Fatalf("extensionless name = %q", got)
	}
	got = ConflictCopyNameN("/docs/notes.md", "left", time.Date(2026, 11, 28, 9, 30, 5, 0, time.UTC), 2)
	if got != "/docs/notes (conflict copy from left 2026-11-28 09-30-05 2).md" {
		t.Fatalf("sequenced name = %q", got)
	}
}

// TestExecuteConflictKeepBothSecondCopyNotOverwritten: an
// earlier conflict copy already sitting under the
// timestamped name must survive; the new copy takes the
// next sequence number instead of overwriting it.
func TestExecuteConflictKeepBothSecondCopyNotOverwritten(t *testing.T) {
	srcMod := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	dstMod := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	first := "/a (conflict copy from left 2026-11-28 10-00-00).txt"
	src := newMockProvider(map[string][]byte{"/a.txt": []byte("left-v2")}, 0)
	dst := newMockProvider(map[string][]byte{
		"/a.txt": []byte("right"),
		first:    []byte("left-v1-preserved"),
	}, 0)
	plan := BuildBidirectionalPlanWithLocal("j1",
		[]Change{modChange("/a.txt", 7, srcMod)},
		[]Change{modChange("/a.txt", 5, dstMod)}, true)
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if got := string(dst.files[first]); got != "left-v1-preserved" {
		t.Fatalf("first conflict copy overwritten: %q", got)
	}
	second := "/a (conflict copy from left 2026-11-28 10-00-00 2).txt"
	if got := string(dst.files[second]); got != "left-v2" {
		t.Fatalf("second conflict copy %q = %q, want left-v2 (files: %v)", second, got, dst.files)
	}
}

// TestBidirectionalConflictLocalNoNewer: with a local folder
// involved, the conflict list must NOT offer keep-newer and must
// default to keep-both; nothing is decided by timestamp.
func TestBidirectionalConflictLocalNoNewer(t *testing.T) {
	srcMod := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	dstMod := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	sc := modChange("/a.txt", 10, srcMod)
	dc := modChange("/a.txt", 12, dstMod)
	plan := BuildBidirectionalPlanWithLocal("j1", []Change{sc}, []Change{dc}, true)
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionConflict {
		t.Fatalf("both-changed must be one conflict item, got %+v", plan.Items)
	}
	if len(plan.Conflicts) != 1 {
		t.Fatalf("plan must carry one conflict detail, got %d", len(plan.Conflicts))
	}
	d := plan.Conflicts[0]
	if !d.LocalInvolved || d.AllowNewer {
		t.Fatalf("local conflict must be LocalInvolved=true AllowNewer=false, got %+v", d)
	}
	for _, opt := range d.Options {
		if opt == ConflictKeepNewer {
			t.Fatalf("local conflict must not offer keep-newer, options=%v", d.Options)
		}
	}
	if d.DefaultChoice != ConflictKeepBoth || d.ChoiceOrDefault() != ConflictKeepBoth {
		t.Fatalf("local conflict default must be keep-both, got %+v", d)
	}
	if d.LeftSize != 10 || d.RightSize != 12 {
		t.Fatalf("conflict detail must carry both sizes, got %+v", d)
	}
	if plan.Items[0].Note == "" {
		t.Fatalf("conflict item needs a note")
	}
}

// TestBidirectionalConflictCloudOffersNewer: cloud-vs-cloud offers
// keep-newer as an explicit option (still default keep-both).
func TestBidirectionalConflictCloudOffersNewer(t *testing.T) {
	sc := modChange("/a.txt", 10, time.Now())
	dc := modChange("/a.txt", 12, time.Now())
	plan := BuildBidirectionalPlan("j1", []Change{sc}, []Change{dc})
	d := plan.Conflicts[0]
	if d.LocalInvolved || !d.AllowNewer {
		t.Fatalf("cloud conflict must allow newer, got %+v", d)
	}
	found := false
	for _, opt := range d.Options {
		if opt == ConflictKeepNewer {
			found = true
		}
	}
	if !found {
		t.Fatalf("cloud conflict must offer keep-newer, options=%v", d.Options)
	}
	if d.ChoiceOrDefault() != ConflictKeepBoth {
		t.Fatalf("cloud conflict default must still be keep-both")
	}
}

// TestExecuteConflictKeepBothDefault: the default (no user pick)
// keeps both — the target original is untouched and the source
// version lands as a conflict copy.
func TestExecuteConflictKeepBothDefault(t *testing.T) {
	srcMod := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	dstMod := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	src := newMockProvider(map[string][]byte{"/a.txt": []byte("left-newer")}, 0)
	dst := newMockProvider(map[string][]byte{"/a.txt": []byte("right-older")}, 0)
	plan := BuildBidirectionalPlanWithLocal("j1",
		[]Change{modChange("/a.txt", 10, srcMod)},
		[]Change{modChange("/a.txt", 11, dstMod)}, true)
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	// The newer left version must NOT have silently overwritten
	// the target original — the timestamp decided nothing.
	if got := string(dst.files["/a.txt"]); got != "right-older" {
		t.Fatalf("target original = %q, want right-older untouched", got)
	}
	copyName := "/a (conflict copy from left 2026-11-28 10-00-00).txt"
	if got := string(dst.files[copyName]); got != "left-newer" {
		t.Fatalf("conflict copy %q = %q, want left-newer (files: %v)", copyName, got, dst.files)
	}
}

// TestExecuteConflictChoices: keep-left overwrites the target with
// the source version; keep-right overwrites the source with the
// target version (reverse copy), so both sides converge — the old
// keep-right no-op (target untouched AND source untouched, conflict
// back next sync) is gone.
func TestExecuteConflictChoices(t *testing.T) {
	for _, tc := range []struct {
		choice ConflictChoice
		want   string
	}{
		{ConflictKeepLeft, "left-content"},
		{ConflictKeepRight, "right-content"},
	} {
		src := newMockProvider(map[string][]byte{"/a.txt": []byte("left-content")}, 0)
		dst := newMockProvider(map[string][]byte{"/a.txt": []byte("right-content")}, 0)
		plan := BuildBidirectionalPlanWithLocal("j1",
			[]Change{modChange("/a.txt", 12, time.Now())},
			[]Change{modChange("/a.txt", 13, time.Now())}, true)
		plan.Conflicts[0].Choice = tc.choice
		r := NewRunner(nil, 2, nil)
		if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
			t.Fatalf("Execute %s: %v", tc.choice, err)
		}
		if got := string(dst.files["/a.txt"]); got != tc.want {
			t.Fatalf("choice %s: target = %q, want %q", tc.choice, got, tc.want)
		}
		// Both sides must hold the winning version after the run,
		// whichever side won: the winner propagates to the loser.
		if got := string(src.files["/a.txt"]); got != tc.want {
			t.Fatalf("choice %s: source = %q, want %q (winner must propagate)", tc.choice, got, tc.want)
		}
		if tc.choice == ConflictKeepRight {
			if len(dst.files) != 1 {
				t.Fatalf("keep-right must not create a copy on the target, files=%v", dst.files)
			}
		}
	}
}

// TestExecuteConflictKeepNewerLocalRejected: picking keep-newer on
// a local-involved conflict fails the run before anything runs.
func TestExecuteConflictKeepNewerLocalRejected(t *testing.T) {
	src := newMockProvider(map[string][]byte{"/a.txt": []byte("left")}, 0)
	dst := newMockProvider(map[string][]byte{"/a.txt": []byte("right")}, 0)
	plan := BuildBidirectionalPlanWithLocal("j1",
		[]Change{modChange("/a.txt", 4, time.Now())},
		[]Change{modChange("/a.txt", 5, time.Now())}, true)
	plan.Conflicts[0].Choice = ConflictKeepNewer
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err == nil {
		t.Fatalf("keep-newer on a local conflict must fail")
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	if got := string(dst.files["/a.txt"]); got != "right" {
		t.Fatalf("failed run must not touch the target, got %q", got)
	}
}

// TestExecuteConflictKeepNewerCloud: cloud-vs-cloud keep-newer
// lets the newer ModTime win the name (explicit choice only).
func TestExecuteConflictKeepNewerCloud(t *testing.T) {
	newer := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	older := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	// Source newer: source wins the name.
	src := newMockProvider(map[string][]byte{"/a.txt": []byte("left-newer")}, 0)
	dst := newMockProvider(map[string][]byte{"/a.txt": []byte("right-older")}, 0)
	plan := BuildBidirectionalPlan("j1",
		[]Change{modChange("/a.txt", 10, newer)},
		[]Change{modChange("/a.txt", 11, older)})
	plan.Conflicts[0].Choice = ConflictKeepNewer
	r := NewRunner(nil, 2, nil)
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(dst.files["/a.txt"]); got != "left-newer" {
		t.Fatalf("source newer must win the name, got %q", got)
	}
	// Target newer: target keeps the name, nothing uploaded.
	src = newMockProvider(map[string][]byte{"/a.txt": []byte("left-older")}, 0)
	dst = newMockProvider(map[string][]byte{"/a.txt": []byte("right-newer")}, 0)
	plan = BuildBidirectionalPlan("j1",
		[]Change{modChange("/a.txt", 10, older)},
		[]Change{modChange("/a.txt", 11, newer)})
	plan.Conflicts[0].Choice = ConflictKeepNewer
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got := string(dst.files["/a.txt"]); got != "right-newer" {
		t.Fatalf("target newer must keep the name, got %q", got)
	}
	if len(dst.files) != 1 {
		t.Fatalf("target-newer must not create a copy, files=%v", dst.files)
	}
	// Target-newer is keep-right by another name: the source must
	// be overwritten with the winning version too, or the
	// conflict comes back next sync.
	if got := string(src.files["/a.txt"]); got != "right-newer" {
		t.Fatalf("target-newer must propagate to the source, got %q", got)
	}
}

// TestExecuteConflictKeepRightNoRepeat (regression, P2-6): picking
// keep-right used to be a no-op — the source kept its version, so
// the next preview reported the same conflict again. After the fix
// the winning version propagates to the source, and a re-plan over
// the post-run state reports no conflict and no items.
//
// The re-plan runs under CompareSize and CompareChecksum: those
// are the modes the engine can converge on, because both sides now
// hold byte-identical content. Under CompareSizeTime a copied file
// still differs by mtime — no driver preserves mtime on upload,
// so the two sides' timestamps diverge after ANY copy (keep-left
// has the same property today). Making a resolved conflict stay
// resolved under SizeTime needs baseline-aware detection (the
// known "双向基线 change list 丢 Same+Modified 组合" gap), a
// separate, larger job — not this fix.
func TestExecuteConflictKeepRightNoRepeat(t *testing.T) {
	leftMod := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	rightMod := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	src := newMockProvider(map[string][]byte{"/a.txt": []byte("left-content")}, 0)
	dst := newMockProvider(map[string][]byte{"/a.txt": []byte("right-content")}, 0)
	// Snapshots the preview would build: same path, different
	// size/modtime/hash on each side.
	srcSnap := &Snapshot{Nodes: map[string]domain.Node{
		"/a.txt": {Path: "/a.txt", Size: 12, ModTime: leftMod, HashKind: "sha256", Hash: "left-hash"},
	}}
	dstSnap := &Snapshot{Nodes: map[string]domain.Node{
		"/a.txt": {Path: "/a.txt", Size: 13, ModTime: rightMod, HashKind: "sha256", Hash: "right-hash"},
	}}
	plan := BuildBidirectionalPlanWithLocal("j1",
		Compare(srcSnap, dstSnap, domain.CompareSizeTime, nil),
		Compare(dstSnap, srcSnap, domain.CompareSizeTime, nil), true)
	if len(plan.Conflicts) != 1 {
		t.Fatalf("pre-run plan must carry one conflict, got %+v", plan.Conflicts)
	}
	plan.Conflicts[0].Choice = ConflictKeepRight
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil || run.Status != domain.RunCompleted {
		t.Fatalf("Execute: err=%v run=%+v", err, run)
	}
	// The source now holds the right version: both sides converge.
	if got := string(src.files["/a.txt"]); got != "right-content" {
		t.Fatalf("source after keep-right = %q, want right-content", got)
	}
	if got := string(dst.files["/a.txt"]); got != "right-content" {
		t.Fatalf("target after keep-right = %q, want right-content", got)
	}
	// Re-plan over the post-run state: both sides hold the same
	// bytes (same size, same hash) — no conflict, no items.
	afterSrc := &Snapshot{Nodes: map[string]domain.Node{
		"/a.txt": {Path: "/a.txt", Size: 13, ModTime: rightMod, HashKind: "sha256", Hash: "right-hash"},
	}}
	afterDst := &Snapshot{Nodes: map[string]domain.Node{
		"/a.txt": {Path: "/a.txt", Size: 13, ModTime: rightMod, HashKind: "sha256", Hash: "right-hash"},
	}}
	for _, mode := range []domain.CompareMode{domain.CompareSize, domain.CompareChecksum} {
		replan := BuildBidirectionalPlanWithLocal("j1",
			Compare(afterSrc, afterDst, mode, nil),
			Compare(afterDst, afterSrc, mode, nil), true)
		if len(replan.Conflicts) != 0 {
			t.Fatalf("mode %s: re-plan must have no conflicts, got %+v", mode, replan.Conflicts)
		}
		if len(replan.Items) != 0 {
			t.Fatalf("mode %s: re-plan must have no items, got %+v", mode, replan.Items)
		}
	}
}
