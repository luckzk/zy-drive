// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func sideNode(p string, size int64) domain.Node {
	return domain.Node{Path: p, Ref: p, Name: p, Size: size, ModTime: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}
}

// TestPlanItemSideCopy: Copy items all flow left→right — uploads
// and updates carry side "source", and the "source: " Note prefix
// is kept for the runner and the run history.
func TestPlanItemSideCopy(t *testing.T) {
	src := &Snapshot{Nodes: map[string]domain.Node{
		"/new.txt": sideNode("/new.txt", 10),
		"/chg.txt": sideNode("/chg.txt", 20),
	}}
	dst := &Snapshot{Nodes: map[string]domain.Node{
		"/chg.txt":   sideNode("/chg.txt", 5),
		"/other.txt": sideNode("/other.txt", 7),
	}}
	plan := BuildPlan("j1", domain.DirectionCopy, Compare(src, dst, domain.CompareSizeTime, nil))
	if len(plan.Items) != 2 {
		t.Fatalf("copy plan = %+v, want 2 items", plan.Items)
	}
	for _, it := range plan.Items {
		if it.Side != PlanItemSource {
			t.Errorf("copy item %q side = %q, want source", it.Path, it.Side)
		}
		if it.Action != domain.ActionUpload && it.Action != domain.ActionUpdate {
			t.Errorf("copy item %q action = %q, want upload/update", it.Path, it.Action)
		}
	}
}

// TestPlanItemSideMirror: Mirror uploads/updates come from the
// source, deletes are target-side items — the split the dual-pane
// preview renders.
func TestPlanItemSideMirror(t *testing.T) {
	src := &Snapshot{Nodes: map[string]domain.Node{
		"/new.txt":  sideNode("/new.txt", 10),
		"/keep.txt": sideNode("/keep.txt", 4),
	}}
	dst := &Snapshot{Nodes: map[string]domain.Node{
		"/keep.txt":  sideNode("/keep.txt", 4),
		"/stale.txt": sideNode("/stale.txt", 7),
	}}
	plan := BuildPlan("j1", domain.DirectionMirror, Compare(src, dst, domain.CompareSizeTime, nil))
	if len(plan.Items) != 2 {
		t.Fatalf("mirror plan = %+v, want 1 upload + 1 delete", plan.Items)
	}
	byPath := map[string]PlanItem{}
	for _, it := range plan.Items {
		byPath[it.Path] = it
	}
	up, ok := byPath["/new.txt"]
	if !ok || up.Action != domain.ActionUpload || up.Side != PlanItemSource {
		t.Errorf("mirror upload = %+v, want upload from source", up)
	}
	del, ok := byPath["/stale.txt"]
	if !ok || del.Action != domain.ActionDelete || del.Side != PlanItemTarget {
		t.Errorf("mirror delete = %+v, want delete on target", del)
	}
}

// TestPlanItemSideBidirectional covers every branch of the merge
// table: one-sided changes keep their side (and their Note
// prefix), both-changed is a conflict with no side — conflicts
// are rendered by the conflict list above the columns, never
// inside one.
func TestPlanItemSideBidirectional(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	newSrc := Change{Path: "/a.txt", Kind: ChangeNew, Src: ptrNode(sideNode("/a.txt", 10)), Reason: "only on source"}
	modDst := Change{Path: "/b.txt", Kind: ChangeModified, Src: ptrNode(sideNode("/b.txt", 12)), Dst: ptrNode(sideNode("/b.txt", 9)), Reason: "size differs"}
	plan := BuildBidirectionalPlanWithLocal("j1", []Change{newSrc}, []Change{modDst}, false)
	if len(plan.Items) != 2 {
		t.Fatalf("plan = %+v, want 2 items", plan.Items)
	}
	byPath := map[string]PlanItem{}
	for _, it := range plan.Items {
		byPath[it.Path] = it
	}
	if it := byPath["/a.txt"]; it.Side != PlanItemSource || !strings.HasPrefix(it.Note, "source: ") {
		t.Errorf("source-only item = %+v, want side source + 'source: ' note", it)
	}
	if it := byPath["/b.txt"]; it.Side != PlanItemTarget || it.Action != domain.ActionUpdate || !strings.HasPrefix(it.Note, "target: ") {
		t.Errorf("target-only change = %+v, want update from target + 'target: ' note", it)
	}

	// Both sides changed: one conflict item, no side.
	sc := modChange("/c.txt", 10, now)
	dc := modChange("/c.txt", 12, now)
	plan = BuildBidirectionalPlanWithLocal("j1", []Change{sc}, []Change{dc}, false)
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionConflict {
		t.Fatalf("both-changed must be one conflict item, got %+v", plan.Items)
	}
	if plan.Items[0].Side != "" {
		t.Errorf("conflict item side = %q, want empty (both sides)", plan.Items[0].Side)
	}
	if len(plan.Conflicts) != 1 {
		t.Fatalf("plan must carry one conflict detail, got %d", len(plan.Conflicts))
	}

	// Deleted on one side, modified on the other: the kept version
	// flows from the side that still has it.
	delSrc := Change{Path: "/d.txt", Kind: ChangeDeleted, Dst: ptrNode(sideNode("/d.txt", 8))}
	modDst2 := Change{Path: "/d.txt", Kind: ChangeModified, Src: ptrNode(sideNode("/d.txt", 9)), Dst: ptrNode(sideNode("/d.txt", 8)), Reason: "size differs"}
	plan = BuildBidirectionalPlanWithLocal("j1", []Change{delSrc}, []Change{modDst2}, false)
	if len(plan.Items) != 1 || plan.Items[0].Side != PlanItemTarget || plan.Items[0].Action != domain.ActionUpdate {
		t.Fatalf("deleted-on-source + modified-on-target = %+v, want update from target", plan.Items)
	}
	modSrc := Change{Path: "/e.txt", Kind: ChangeModified, Src: ptrNode(sideNode("/e.txt", 9)), Dst: ptrNode(sideNode("/e.txt", 8)), Reason: "size differs"}
	delDst := Change{Path: "/e.txt", Kind: ChangeDeleted, Dst: ptrNode(sideNode("/e.txt", 8))}
	plan = BuildBidirectionalPlanWithLocal("j1", []Change{modSrc}, []Change{delDst}, false)
	if len(plan.Items) != 1 || plan.Items[0].Side != PlanItemSource || plan.Items[0].Action != domain.ActionUpdate {
		t.Fatalf("modified-on-source + deleted-on-target = %+v, want update from source", plan.Items)
	}
}

func ptrNode(n domain.Node) *domain.Node { return &n }

// TestBuildPlanSameCountAndDstFields (v0.35.0): identical files
// are counted in SameCount but never become plan rows, and an
// update row carries the target side's size/time so the preview
// can show both sides' numbers on one row. Upload rows carry no
// target numbers (the target has no such file).
func TestBuildPlanSameCountAndDstFields(t *testing.T) {
	src := &Snapshot{Nodes: map[string]domain.Node{
		"/new.txt":  sideNode("/new.txt", 10),
		"/chg.txt":  sideNode("/chg.txt", 20),
		"/same.txt": sideNode("/same.txt", 4),
	}}
	dst := &Snapshot{Nodes: map[string]domain.Node{
		"/chg.txt":  sideNode("/chg.txt", 5),
		"/same.txt": sideNode("/same.txt", 4),
	}}
	plan := BuildPlan("j1", domain.DirectionCopy, Compare(src, dst, domain.CompareSizeTime, nil))
	if plan.SameCount != 1 {
		t.Errorf("SameCount = %d, want 1 (only /same.txt is identical)", plan.SameCount)
	}
	if len(plan.Items) != 2 {
		t.Fatalf("plan items = %+v, want 2 (upload + update, no same row)", plan.Items)
	}
	for _, it := range plan.Items {
		switch it.Action {
		case domain.ActionUpdate:
			if it.DstSize != 5 {
				t.Errorf("update %q DstSize = %d, want 5 (target's size)", it.Path, it.DstSize)
			}
			if it.DstModTime == "" {
				t.Errorf("update %q DstModTime is empty, want the target's modtime", it.Path)
			}
		case domain.ActionUpload:
			if it.DstSize != 0 || it.DstModTime != "" {
				t.Errorf("upload %q carries target numbers %+v, want none", it.Path, it)
			}
		}
	}
}

// TestBidirectionalPlanSameCount (v0.35.0): a file unchanged on
// both sides since the baseline counts as same and produces no
// row; a file unchanged on one side but changed on the other is
// a real update, not same.
func TestBidirectionalPlanSameCount(t *testing.T) {
	same := Change{Path: "/s.txt", Kind: ChangeSame, Src: ptrNode(sideNode("/s.txt", 3)), Dst: ptrNode(sideNode("/s.txt", 3))}
	plan := BuildBidirectionalPlanWithLocal("j1", []Change{same}, []Change{same}, false)
	if plan.SameCount != 1 {
		t.Errorf("SameCount = %d, want 1", plan.SameCount)
	}
	if len(plan.Items) != 0 {
		t.Errorf("same-only plan has %d items, want 0", len(plan.Items))
	}

	modSrc := Change{Path: "/m.txt", Kind: ChangeModified, Src: ptrNode(sideNode("/m.txt", 12)), Dst: ptrNode(sideNode("/m.txt", 9)), Reason: "size differs"}
	sameDst := Change{Path: "/m.txt", Kind: ChangeSame, Src: ptrNode(sideNode("/m.txt", 9)), Dst: ptrNode(sideNode("/m.txt", 9))}
	plan = BuildBidirectionalPlanWithLocal("j1", []Change{modSrc}, []Change{sameDst}, false)
	if plan.SameCount != 0 {
		t.Errorf("SameCount = %d, want 0 (source changed, so it is an update)", plan.SameCount)
	}
	if len(plan.Items) != 1 || plan.Items[0].Action != domain.ActionUpdate || plan.Items[0].Side != PlanItemSource {
		t.Errorf("plan items = %+v, want one update from source", plan.Items)
	}
}
