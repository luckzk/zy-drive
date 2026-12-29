// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Conflict is a path both sides changed since the last sync.
// Rule (roadmap §7, replacing the frozen V0.1 "newer wins the
// name" rule): never silently delete, never silently overwrite the
// loser's content, and never let a timestamp decide a winner on its
// own —
//   - When either side is a local folder, the conflict goes into
//     the plan's per-item list for the user to pick per item
//     (keep left / keep right / keep both, default keep both).
//     Local OS mtime is incomparable with cloud server time, so
//     "keep newer" is not even offered.
//   - Only when both sides are cloud drives is "keep newer"
//     offered as a batch shortcut — and only as an explicit choice
//     the user picks in the preview, never a silent automatic.
//   - The losing side's copy is always preserved under
//     "name (conflict copy from <side> <date> <time>).ext";
//     nothing is quietly deleted.
type Conflict struct {
	Path     string
	SrcMod   time.Time
	DstMod   time.Time
	Decision string // human-readable, shown in the run report
}

// ResolveConflict describes what happens to the losing side's copy
// once a winner has been chosen (by the user, or keep-both by
// default): the loser is preserved under its conflict-copy name.
// It does NOT pick a winner — the V0.1 behaviour of letting
// ModTime pick one is gone.
func ResolveConflict(path, losingSide string, losingMod time.Time) Conflict {
	losingName := ConflictCopyName(path, losingSide, losingMod)
	return Conflict{
		Path:     path,
		Decision: fmt.Sprintf("both sides changed; losing copy kept as %q (nothing deleted, winner chosen in preview)", losingName),
	}
}

// ConflictCopyName builds the preserved name for the losing copy:
// "name (conflict copy from <side> <date> <time>).ext", e.g.
// "notes (conflict copy from left 2026-11-28 09-30-05).md".
// <side> is "left"/"right" (or a mount name); the timestamp is
// the losing copy's modification time (now when unknown). The
// time-of-day is load-bearing: a date-only name made a second
// same-day conflict overwrite the first preserved copy — the
// exact silent loss the conflict rule exists to prevent.
func ConflictCopyName(path, side string, mod time.Time) string {
	return ConflictCopyNameN(path, side, mod, 1)
}

// ConflictCopyNameN is ConflictCopyName with a sequence number
// for the case even the timestamped name is taken (two
// conflicts inside the same second, or a retry): n>=2 appends
// " <n>" inside the parentheses. Callers that write the copy
// must pick n by checking existence (freeConflictCopyName),
// never by assuming the first name is free.
func ConflictCopyNameN(path, side string, mod time.Time, n int) string {
	ext := ""
	base := path
	if i := strings.LastIndex(path, "."); i > strings.LastIndex(path, "/") {
		ext, base = path[i:], path[:i]
	}
	if mod.IsZero() {
		mod = time.Now()
	}
	seq := ""
	if n >= 2 {
		seq = fmt.Sprintf(" %d", n)
	}
	return fmt.Sprintf("%s (conflict copy from %s %s%s)%s",
		base, side, mod.Format("2006-01-02 15-04-05"), seq, ext)
}

// freeConflictCopyName returns the first conflict-copy name
// that does not exist on dst yet, incrementing the sequence
// number past taken names. A Stat failure that is not a
// provable not-found aborts: writing anyway could overwrite
// an earlier preserved copy, which is worse than failing the
// item for a retry.
func freeConflictCopyName(ctx context.Context, dst storage.Provider, path, side string, mod time.Time) (string, error) {
	for n := 1; n <= 1000; n++ {
		name := ConflictCopyNameN(path, side, mod, n)
		if _, err := dst.Stat(ctx, name); err == nil {
			continue // taken; next sequence number
		} else if isConflictNameFree(err) {
			return name, nil
		} else {
			return "", err
		}
	}
	return "", fmt.Errorf("冲突副本太多，找不到没被占用的名字，请先清理旧的冲突副本后重试")
}

// isConflictNameFree classifies a Stat error as provably
// absent (mirrors fileops.IsNotFound; kept local so the sync
// engine does not import the FP file-operations layer).
func isConflictNameFree(err error) bool {
	if errors.Is(err, storage.ErrNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "notfound") ||
		strings.Contains(msg, "not_found") ||
		strings.Contains(msg, "no such") ||
		strings.Contains(msg, "itemnotfound")
}

// BuildBidirectionalPlan merges two change lists (source-vs-baseline and
// target-vs-baseline) into one plan. Rules:
//   - Changed on one side only → copy that side's version over.
//   - Changed on both sides → conflict: NO automatic winner. The
//     item goes into the plan with ActionConflict plus a
//     ConflictDetail (both sides' size/modtime, options, default
//     keep-both). Unattended runs default to keep-both; the
//     runner preserves the losing copy under its conflict-copy
//     name and never overwrites silently.
//   - Deleted on one side, modified on the other → keep the modified
//     side and flag it loudly in the report; never apply the delete.
//   - Deleted on both sides → nothing to do.
//
// Full baseline-aware detection (comparing ModTime against the stored
// baseline snapshot) is wired through state.go; this merge is the
// decision table that consumes those change lists.
//
// BuildBidirectionalPlan keeps the old signature and assumes both
// sides are cloud drives (keep-newer offered). Callers that know a
// local folder is involved must use BuildBidirectionalPlanWithLocal.
func BuildBidirectionalPlan(jobID string, srcChanges, dstChanges []Change) *Plan {
	return BuildBidirectionalPlanWithLocal(jobID, srcChanges, dstChanges, false)
}

// BuildBidirectionalPlanWithLocal is BuildBidirectionalPlan with
// the local-folder flag: when localInvolved is true, "keep newer"
// is not offered for any conflict in the plan.
func BuildBidirectionalPlanWithLocal(jobID string, srcChanges, dstChanges []Change, localInvolved bool) *Plan {
	p := &Plan{JobID: jobID, Direction: domain.DirectionBidirectional}
	dstByPath := map[string]Change{}
	for _, c := range dstChanges {
		dstByPath[c.Path] = c
	}
	seen := map[string]bool{}
	for _, sc := range srcChanges {
		seen[sc.Path] = true
		dc, hasDst := dstByPath[sc.Path]
		if !hasDst {
			p.Items = append(p.Items, changeToItem(sc, "source")...)
			continue
		}
		switch {
		case sc.Kind == ChangeSame && dc.Kind == ChangeSame:
			// Unchanged on both sides since the baseline: the two
			// sides are identical, so no row — counted only (see
			// Plan.SameCount). Directories are not rows either.
			if sc.Src != nil && !sc.Src.IsDir {
				p.SameCount++
			}
		case sc.Kind == ChangeModified && dc.Kind == ChangeModified:
			// Both sides changed: conflict, no automatic
			// winner. Default keep-both: the target side keeps
			// the original name, the source side is preserved
			// as a conflict copy (see the runner).
			detail := newConflictDetail(sc, dc, localInvolved)
			p.Conflicts = append(p.Conflicts, detail)
			p.Items = append(p.Items, PlanItem{
				Path:   sc.Path,
				Action: domain.ActionConflict,
				Size:   detail.LeftSize,
				Note:   "两边都改了：默认保留双方（左侧另存为冲突副本），可在预览里逐项改选",
			})
		case sc.Kind == ChangeDeleted && dc.Kind == ChangeModified:
			// Deleted on source, modified on target: keep the modified
			// side, flag it. Never apply the delete. The kept
			// version flows from the target.
			p.Items = append(p.Items, PlanItem{
				Path: sc.Path, Action: domain.ActionUpdate, Size: dc.Src.Size,
				Note: "deleted on source but modified on target — kept, not deleted",
				Side: PlanItemTarget,
			})
		case sc.Kind == ChangeModified && dc.Kind == ChangeDeleted:
			// Deleted on target but modified on source: keep the
			// source's version, which flows left→right.
			p.Items = append(p.Items, PlanItem{
				Path: sc.Path, Action: domain.ActionUpdate, Size: sc.Src.Size,
				Note: "deleted on target but modified on source — kept, not deleted",
				Side: PlanItemSource,
			})
		default:
			p.Items = append(p.Items, changeToItem(sc, "source")...)
		}
	}
	for _, dc := range dstChanges {
		if seen[dc.Path] {
			continue
		}
		p.Items = append(p.Items, changeToItem(dc, "target")...)
	}
	return p
}

// newConflictDetail builds the per-item conflict entry for the plan
// preview. Left = source side, Right = target side.
func newConflictDetail(sc, dc Change, localInvolved bool) ConflictDetail {
	d := ConflictDetail{
		Path:          sc.Path,
		LeftLabel:     "left",
		RightLabel:    "right",
		LocalInvolved: localInvolved,
		AllowNewer:    !localInvolved,
		DefaultChoice: ConflictKeepBoth,
	}
	d.Options = conflictOptions(localInvolved)
	if sc.Src != nil {
		d.LeftSize = sc.Src.Size
		if !sc.Src.ModTime.IsZero() {
			d.LeftModTime = sc.Src.ModTime.Format(time.RFC3339)
		}
	}
	if dc.Src != nil {
		d.RightSize = dc.Src.Size
		if !dc.Src.ModTime.IsZero() {
			d.RightModTime = dc.Src.ModTime.Format(time.RFC3339)
		}
	}
	return d
}

func changeToItem(c Change, side PlanItemSide) []PlanItem {
	switch c.Kind {
	case ChangeNew, ChangeModified:
		action := domain.ActionUpload
		if c.Kind == ChangeModified {
			action = domain.ActionUpdate
		}
		size := int64(0)
		if c.Src != nil {
			size = c.Src.Size
		}
		// Note keeps the "source: "/"target: " prefix: the runner
		// and the run history read it, and the side field is new.
		return []PlanItem{{Path: c.Path, Action: action, Size: size, Note: string(side) + ": " + c.Reason, Side: side, SrcModTime: modTimeStr(c.Src)}}
	default:
		return nil
	}
}
