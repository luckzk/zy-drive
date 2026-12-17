// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// PlanItemSide says which side of the sync an item flows from:
// "source" flows left→right (an upload/update from the source),
// "target" flows right→left (a Mirror delete on the target, or a
// bidirectional change made on the target). Conflict items carry
// no side — they involve both sides and are rendered by the
// conflict list above the two preview columns, never inside one.
type PlanItemSide string

const (
	PlanItemSource PlanItemSide = "source"
	PlanItemTarget PlanItemSide = "target"
)

// PlanItem is one line of a plan: what will happen to one file.
type PlanItem struct {
	Path   string               `json:"path"`
	Action domain.RunItemAction `json:"action"`
	Size   int64                `json:"size"`
	Note   string               `json:"note,omitempty"`
	// Side is which side the item flows from (source/target).
	// Empty only for conflict items (see PlanItemSide).
	Side PlanItemSide `json:"side,omitempty"`
	// DstSize / DstModTime are the target side's size and
	// modification time when the target file exists (update
	// rows): the preview shows both sides' numbers on one row
	// (v0.35.0). Empty when the target has no such file
	// (uploads) or the value is unknown — bidirectional items
	// compare against a baseline, not the live target, so they
	// never carry these.
	DstSize    int64  `json:"dstSize,omitempty"`
	DstModTime string `json:"dstModTime,omitempty"`
	// SrcModTime is the flowing side's modification time
	// (RFC3339, v0.72.56): the runner carries it into the
	// upload so a destination that supports preserving mtime
	// stamps the source time instead of the upload time.
	SrcModTime string `json:"srcModTime,omitempty"`
}

// Plan is the full, user-confirmable result of scan+compare. Mirror and
// bidirectional plans may contain deletions; they must be confirmed by
// the user before Execute runs. Copy plans never contain deletions.
type Plan struct {
	JobID       string               `json:"jobId"`
	Direction   domain.SyncDirection `json:"direction"`
	Items       []PlanItem           `json:"items"`
	FilteredOut int                  `json:"filteredOut"`
	// HasDeletes is true when any item deletes a file. The UI must show
	// the deletion list explicitly and require confirmation.
	HasDeletes bool `json:"hasDeletes"`
	// TargetFileCount is how many files the target side holds (used
	// by the §22 gate's percentage rule; 0 = unknown, the rule is
	// then skipped). Set by PreviewJob from the target snapshot.
	TargetFileCount int `json:"targetFileCount"`
	// DeleteCount is the number of delete items currently in the
	// plan (recomputed by ApplyDeletePolicy / the runner — never
	// trust a stored value without recounting).
	DeleteCount int `json:"deleteCount"`
	// GateTriggered / GateReason (§22): the safety gate tripped —
	// deletes exceed the count or percentage threshold. The UI
	// must show the three-way dialog (confirm deletes / sync
	// only the non-delete part / cancel); the engine refuses an
	// unconfirmed triggered plan (see Runner.ExecuteWithPolicy).
	GateTriggered bool   `json:"gateTriggered"`
	GateReason    string `json:"gateReason,omitempty"`
	// DeletesDeferred (§20/§22): deletes were held back from this
	// plan — the switch was off, or (Agent runs) the gate tripped
	// and only the non-delete part was kept. DeferredDeleteCount
	// is how many were held back; the files are untouched.
	DeletesDeferred     bool `json:"deletesDeferred,omitempty"`
	DeferredDeleteCount int  `json:"deferredDeleteCount,omitempty"`
	// ConfirmDeletes is set by the frontend when the user picks
	// "确认删除并执行" in the gate dialog. The engine only honours
	// it together with a freshly recomputed gate check.
	ConfirmDeletes bool `json:"confirmDeletes,omitempty"`
	// SameCount is how many files are identical on both sides.
	// Not rows — same files are never plan items, so the
	// executable plan stays small; the count is only for the
	// preview's "相同" chip (v0.35.0).
	SameCount int `json:"sameCount"`
	// Conflicts (§7) is the per-item conflict list for the plan
	// preview: both sides' info, the options, and the user's
	// per-item choice ("" = default keep-both). Empty when the
	// plan has no conflicts.
	Conflicts []ConflictDetail `json:"conflicts,omitempty"`
	// Resume (v0.72.49) is set when this plan came from reusing
	// a stored scan snapshot instead of rescanning: the panel
	// shows the snapshot's scan counts and the already-done
	// work as cumulative figures, so a resumed run does not
	// read as "scanned 0, succeeded 0, starting over".
	Resume *ResumeInfo `json:"resume,omitempty"`
	// RescanNote (v0.72.49) says why a fresh scan ran instead
	// of reusing the snapshot (settings changed / previous
	// round completed / none stored), for the panel overview —
	// the log already carried it, the overview did not, so a
	// rescan looked unexplained.
	RescanNote string `json:"rescanNote,omitempty"`
	// Incremental (v0.72.51): this plan came from 增量同步 —
	// only the source was rescanned and diffed against the
	// last completed round's baseline; the target was checked
	// per plan item, never fully scanned. Delete items still
	// get the pre-delete recheck (their baseline may be old).
	Incremental bool `json:"incremental,omitempty"`
	// IncrementalNote is the panel/log sentence for an
	// incremental plan (baseline age, changed counts).
	IncrementalNote string `json:"incrementalNote,omitempty"`
}

// ResumeInfo carries the snapshot-reuse facts a resumed run's
// panel needs: how old the reused scan is, what it counted,
// and how much work earlier segments already finished (items,
// bytes, elapsed seconds across the interrupted segments).
type ResumeInfo struct {
	SnapshotAgeMinutes int   `json:"snapshotAgeMinutes"`
	SrcDirs            int   `json:"srcDirs"`
	SrcFiles           int   `json:"srcFiles"`
	DstDirs            int   `json:"dstDirs"`
	DstFiles           int   `json:"dstFiles"`
	PriorDone          int   `json:"priorDone"`
	PriorBytes         int64 `json:"priorBytes,omitempty"`
	PriorElapsedSecs   int64 `json:"priorElapsedSecs,omitempty"`
}

// CountDeletes recounts the delete items actually in the plan.
func (p *Plan) CountDeletes() int {
	n := 0
	for _, it := range p.Items {
		if it.Action == domain.ActionDelete {
			n++
		}
	}
	return n
}

// TotalCopyBytes is the planned transfer volume (v0.48.0): the
// summed Size of every item that moves bytes (upload / update /
// conflict copy). Delete items move nothing and are excluded, so
// this is the denominator for live speed and ETA, not the plan's
// raw file count. A keep-right conflict counts its Size (the left
// version's size) even though the reverse copy moves the right
// version's bytes — the plan cannot know the choice's byte cost
// until execution, so the total is a planned upper bound, not a
// promise. Nil-safe.
func (p *Plan) TotalCopyBytes() int64 {
	if p == nil {
		return 0
	}
	var n int64
	for _, it := range p.Items {
		switch it.Action {
		case domain.ActionUpload, domain.ActionUpdate, domain.ActionConflict:
			n += it.Size
		}
	}
	return n
}

// ConflictFor returns the conflict detail for a path, or nil.
func (p *Plan) ConflictFor(path string) *ConflictDetail {
	for i := range p.Conflicts {
		if p.Conflicts[i].Path == path {
			return &p.Conflicts[i]
		}
	}
	return nil
}

// ApplyDeletePolicy enforces the §20 switch and evaluates the §22
// gate on this plan. Call it once, right after the plan is built,
// with the target file count from the target snapshot:
//   - switch off: delete items are removed, counted as deferred,
//     HasDeletes cleared — deletes never flow, locally or on the
//     Agent. Copy plans are untouched (they never delete).
//   - switch on: deletes stay, DeleteCount is set, and the gate is
//     evaluated (GateTriggered + GateReason).
//
// The gate comparison is strict: exactly the threshold does not trip.
func (p *Plan) ApplyDeletePolicy(policy DeletePolicy, targetFileCount int) {
	policy = policy.Normalize()
	p.TargetFileCount = targetFileCount
	if !policy.Enabled {
		kept := p.Items[:0]
		deferred := 0
		for _, it := range p.Items {
			if it.Action == domain.ActionDelete {
				deferred++
				continue
			}
			kept = append(kept, it)
		}
		p.Items = kept
		p.HasDeletes = false
		p.DeleteCount = 0
		p.GateTriggered = false
		p.GateReason = ""
		p.ConfirmDeletes = false
		if deferred > 0 {
			p.DeletesDeferred = true
			p.DeferredDeleteCount = deferred
		}
		return
	}
	p.DeleteCount = p.CountDeletes()
	p.HasDeletes = p.DeleteCount > 0
	p.GateTriggered, p.GateReason = policy.GateTripped(p.DeleteCount, targetFileCount)
}

// WithoutDeletes returns a copy of the plan with every delete item
// removed and counted as deferred (§22 Agent path: run the
// non-delete part, hold the deletes for confirmation). The
// original plan is untouched. GateTriggered/GateReason are kept so
// the run record still says why the deletes were held back.
func (p *Plan) WithoutDeletes() *Plan {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Items = make([]PlanItem, 0, len(p.Items))
	deferred := p.DeferredDeleteCount
	for _, it := range p.Items {
		if it.Action == domain.ActionDelete {
			deferred++
			continue
		}
		cp.Items = append(cp.Items, it)
	}
	cp.HasDeletes = false
	cp.DeleteCount = 0
	cp.ConfirmDeletes = false
	if deferred > 0 {
		cp.DeletesDeferred = true
		cp.DeferredDeleteCount = deferred
	}
	return &cp
}

// Summary returns the user-visible counts for the plan.
func (p *Plan) Summary() domain.PlanSummary {
	s := domain.PlanSummary{FilteredOut: p.FilteredOut, SameCount: p.SameCount, DeferredDeletes: p.DeferredDeleteCount}
	for _, it := range p.Items {
		switch it.Action {
		case domain.ActionUpload:
			s.ToUpload++
		case domain.ActionUpdate:
			s.ToUpdate++
		case domain.ActionDelete:
			s.ToDelete++
		case domain.ActionConflict:
			s.Conflicts++
		}
	}
	return s
}

// BuildPlan turns comparison changes into an executable plan for the
// given direction. Semantics are frozen:
//   - Copy: new/modified → upload/update; target-only files untouched.
//   - Mirror: target ends up identical to source; target-only → delete.
//   - Bidirectional: handled by BuildBidirectionalPlan (needs baselines).
//
// updateItem builds the update row for a modified file, carrying
// the target side's size/time so the preview can show both sides'
// numbers on one row (v0.35.0). ch.Dst is the live target node
// here — BuildPlan only runs on a single live Compare.
func modTimeStr(n *domain.Node) string {
	if n == nil || n.ModTime.IsZero() {
		return ""
	}
	return n.ModTime.Format(time.RFC3339)
}

func updateItem(ch Change) PlanItem {
	item := PlanItem{Path: ch.Path, Action: domain.ActionUpdate, Size: ch.Src.Size, Note: ch.Reason, Side: PlanItemSource, SrcModTime: modTimeStr(ch.Src)}
	if ch.Dst != nil {
		item.DstSize = ch.Dst.Size
		if !ch.Dst.ModTime.IsZero() {
			item.DstModTime = ch.Dst.ModTime.Format(time.RFC3339)
		}
	}
	return item
}

func BuildPlan(jobID string, dir domain.SyncDirection, changes []Change) *Plan {
	p := &Plan{JobID: jobID, Direction: dir}
	for _, ch := range changes {
		if ch.Kind == ChangeSame {
			// Identical on both sides: never a plan row (the
			// executable plan stays small) — counted only, for
			// the preview's "相同" chip. Directories are not
			// rows either, so only files count.
			if ch.Src != nil && !ch.Src.IsDir {
				p.SameCount++
			}
			continue
		}
		switch dir {
		case domain.DirectionCopy:
			switch ch.Kind {
			case ChangeNew:
				p.Items = append(p.Items, PlanItem{Path: ch.Path, Action: domain.ActionUpload, Size: ch.Src.Size, Note: ch.Reason, Side: PlanItemSource, SrcModTime: modTimeStr(ch.Src)})
			case ChangeModified:
				p.Items = append(p.Items, updateItem(ch))
			}
		case domain.DirectionMirror:
			switch ch.Kind {
			case ChangeNew:
				p.Items = append(p.Items, PlanItem{Path: ch.Path, Action: domain.ActionUpload, Size: ch.Src.Size, Note: ch.Reason, Side: PlanItemSource, SrcModTime: modTimeStr(ch.Src)})
			case ChangeModified:
				p.Items = append(p.Items, updateItem(ch))
			case ChangeDeleted:
				// Carry the target's size/modtime as scanned:
				// when this plan is resumed from an old snapshot,
				// the runner rechecks them before deleting and
				// skips files edited meanwhile (v0.72.50).
				item := PlanItem{Path: ch.Path, Action: domain.ActionDelete, Size: ch.Dst.Size, DstSize: ch.Dst.Size, Note: "target only — will be deleted to match source", Side: PlanItemTarget}
				if !ch.Dst.ModTime.IsZero() {
					item.DstModTime = ch.Dst.ModTime.Format(time.RFC3339)
				}
				p.Items = append(p.Items, item)
				p.HasDeletes = true
			}
		}
	}
	return p
}
