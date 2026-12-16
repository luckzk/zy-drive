// Remaining 待上传/待更新/待删除 counts for the sync panel
// (v0.72.64). JobProgress.toUpload/toUpdate/toDelete are plan
// totals (the finished summary and the delete-confirm prompt
// want totals); the stat cards labelled 待* must read as
// remaining = total − succeeded. The executor reports
// per-action successes for this segment
// (upload/update/deleteSucceeded); on a resumed run the plan
// already excludes prior segments' done items, so segment
// total − segment successes is the true remaining and lines
// up with the cumulative 成功 figure. Failed, deferred and
// recheck-skipped items never count as successes, so they
// stay in the remaining figure as still-to-handle.
//
// Older Agents (and panel details persisted before v0.72.64)
// report no per-action successes. Remaining is then derived
// only when it is unambiguous: the plan has exactly one
// non-zero category and no conflict items (category totals
// sum to the plan total), so every success must belong to
// that category. Anything else keeps the plan totals rather
// than guessing an attribution.

export interface RemainingInput {
  toUpload?: number
  toUpdate?: number
  toDelete?: number
  total?: number
  succeeded?: number
  uploadSucceeded?: number
  updateSucceeded?: number
  deleteSucceeded?: number
}

export interface RemainingCounts {
  upload: number
  update: number
  delete: number
}

// Cumulative file progress percent for the task-list bar.
// done/total cover only this segment on a resumed run, so the
// bare ratio restarts near 0% after every Agent restart while
// the detail panel already shows cumulative figures
// (v0.72.49). Add priorSucceeded to both sides, same as the
// panel's cumDone/cumTotal. Null when there is no plan yet.
export function cumulativePercent(p: {
  done?: number
  total?: number
  priorSucceeded?: number
}): number | null {
  const prior = p.priorSucceeded ?? 0
  const total = (p.total ?? 0) + prior
  if (total <= 0) return null
  return Math.min(100, Math.floor((((p.done ?? 0) + prior) / total) * 100))
}

export function remainingCounts(p: RemainingInput): RemainingCounts {
  const totals = [p.toUpload ?? 0, p.toUpdate ?? 0, p.toDelete ?? 0]
  const done = [p.uploadSucceeded ?? 0, p.updateSucceeded ?? 0, p.deleteSucceeded ?? 0]
  if (done[0] + done[1] + done[2] === 0 && (p.succeeded ?? 0) > 0) {
    const nonzero = totals.filter((n) => n > 0).length
    if (nonzero === 1 && totals[0] + totals[1] + totals[2] === (p.total ?? 0)) {
      done[totals.findIndex((n) => n > 0)] = p.succeeded ?? 0
    }
  }
  return {
    upload: Math.max(0, totals[0] - done[0]),
    update: Math.max(0, totals[1] - done[1]),
    delete: Math.max(0, totals[2] - done[2]),
  }
}
