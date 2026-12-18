// SPDX-License-Identifier: MIT
// SyncJobs 运行记录（自 SyncJobs.tsx 机械拆分，行为不变）。
import type { JobProgress, RunResponse, SyncJob } from '../../mygo'
import { formatDurationSecs, formatSize, formatSpeed, formatTime } from '../../lib/format'
import { RunError } from './run-panel'

export function truncateRunPath(path: string): string {
  const chars = Array.from(path)
  if (chars.length <= 48) return path
  return `${chars.slice(0, 24).join('')}…${chars.slice(-20).join('')}`
}

// synthesizeDetail builds a panel view from a run record that
// predates detail persistence (v0.72.39): counts from the plan
// summary, no log — the summary says so instead of inventing.
export function synthesizeDetail(job: SyncJob, r: RunResponse): JobProgress {
  const run = r.run
  const items = r.items ?? []
  const transferred = items.reduce(
    (sum, it) => (it.action === 'upload' || it.action === 'update' || it.action === 'conflict' ? sum + (it.size || 0) : sum),
    0,
  )
  // 刚启动的运行详情可能还没落盘（v0.72.72）：运行记录已是
  // running/pending 时按正在扫描展示，不能落到 failed/已中断。
  const live = run.status === 'running' || run.status === 'pending'
  return {
    jobId: job.id,
    running: live,
    runId: run.id,
    startedAt: run.startedAt,
    endedAt: run.endedAt ?? undefined,
    done: items.filter((it) => it.done).length,
    total: items.length,
    bytesDone: run.status === 'completed' ? transferred : 0,
    totalBytes: transferred,
    phase: live ? 'scanning' : run.status === 'completed' ? 'done' : run.status === 'cancelled' ? 'cancelled' : run.status === 'interrupted' ? 'interrupted' : 'failed',
    toUpload: run.plan?.toUpload ?? 0,
    toUpdate: run.plan?.toUpdate ?? 0,
    toDelete: run.plan?.toDelete ?? 0,
    succeeded: items.filter((it) => it.done).length,
    uploadSucceeded: items.filter((it) => it.done && it.action === 'upload').length,
    updateSucceeded: items.filter((it) => it.done && it.action === 'update').length,
    deleteSucceeded: items.filter((it) => it.done && it.action === 'delete').length,
    deferredDeletes: run.plan?.deferredDeletes ?? run.deferredDeletes ?? 0,
    conflicts: run.plan?.conflicts ?? 0,
    // v0.72.66: plan summary carries same/filtered; without
    // these the synthesized summary read 相同 0 · 排除 0 · 跳过 0.
    sameCount: run.plan?.sameCount ?? 0,
    filteredOut: run.plan?.filteredOut ?? 0,
    skipped: (run.plan?.sameCount ?? 0) + (run.plan?.filteredOut ?? 0) + (run.plan?.deferredDeletes ?? run.deferredDeletes ?? 0),
    failed: items.filter((it) => it.error).length,
    lastError: run.error || undefined,
    failedItems: items.filter((it) => it.error).map((it) => ({ path: it.path, action: it.action, error: it.error as string })),
    log: [{ at: run.startedAt, text: live ? '任务刚开始，正在扫描…' : '这次运行在详情持久化之前，没有保存完整日志；以上为运行记录汇总。' }],
  }
}

export function RunHistory({
  runs,
  loading,
  error,
  onRetry,
  retryBusy,
  selectedRunId,
  onSelect,
}: {
  runs: RunResponse[]
  loading: boolean
  error: string | null
  // v0.52.0: 失败行的重试入口（调卡片的“立即同步”同一路）。
  onRetry?: () => void
  retryBusy?: boolean
  // v0.72.39: 点某条记录切换本任务面板看那次运行。
  selectedRunId?: string | null
  onSelect?: (run: RunResponse) => void
}) {
  if (loading) return <p className="muted">正在拉运行记录…</p>
  if (error) return <div className="error-box">{error}</div>
  if (runs.length === 0) return <p className="muted">还没有运行记录。</p>
  return (
    <div className="plan-list" style={{ marginTop: 8 }}>
      {runs.map((r) => {
        const run = r.run
        const p = run.plan
        // Deferred deletes survive both as Run.deferredDeletes and
        // inside the plan summary — either one is the same number.
        const deferredShown = p?.deferredDeletes ?? run.deferredDeletes ?? 0
        // History stats (v0.48.0): transferred bytes are the copy
        // items' sizes (deletes move nothing); duration is
        // endedAt - startedAt; average speed is bytes / duration
        // — the same formula as the live line, so a finished run
        // reads consistently with how it looked while running.
        // A failed run shows duration only: how much it actually
        // moved is unknown (its items are all marked undone),
        // so neither bytes nor speed is guessed.
        const items = r.items ?? []
        const transferred = items.reduce(
          (s, it) => (it.action === 'upload' || it.action === 'update' || it.action === 'conflict' ? s + (it.size || 0) : s),
          0,
        )
        const durMs =
          run.endedAt != null ? new Date(run.endedAt).getTime() - new Date(run.startedAt).getTime() : null
        const durSecs = durMs != null && durMs >= 0 ? Math.floor(durMs / 1000) : null
        const avgSpeed =
          run.status === 'completed' && transferred > 0 && durSecs != null && durSecs > 0
            ? transferred / durSecs
            : 0
        const statsLine =
          durSecs == null || run.status === 'interrupted'
            ? ''
            : run.status === 'completed' && transferred > 0 && avgSpeed > 0
              ? `共传 ${formatSize(transferred)} · 用时 ${formatDurationSecs(durSecs)} · 平均 ${formatSpeed(avgSpeed)}`
              : durSecs === 0
                ? '用时不到 1 秒'
                : `用时 ${formatDurationSecs(durSecs)}`
        return (
          <div
            key={run.id}
            className="plan-row"
            style={{ display: 'block', cursor: onSelect ? 'pointer' : undefined, outline: selectedRunId === run.id ? '2px solid var(--brand)' : undefined }}
            onClick={() => onSelect?.(r)}
            title="点开在本任务面板查看这次运行"
          >
            <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
              <span className={run.status === 'completed' ? 'badge badge-green' : run.status === 'failed' ? 'badge badge-red' : 'badge badge-amber'}>
                {run.status === 'completed'
                  ? '完成'
                  : run.status === 'failed'
                    ? '失败'
                    : run.status === 'interrupted'
                      ? '已中断'
                      : run.status === 'cancelled'
                        ? '已取消'
                        : run.status === 'pending'
                          ? '等待中'
                          : '运行中'}
              </span>
              <span style={{ fontSize: 13 }}>{formatTime(run.startedAt)}</span>
              {run.endedAt && <span className="muted" style={{ fontSize: 12 }}>→ {formatTime(run.endedAt)}</span>}
              {p && (
                <span className="muted" style={{ fontSize: 12 }}>
                  上传 {p.toUpload} · 更新 {p.toUpdate} · 删除 {p.toDelete}
                  {p.conflicts ? ` · 冲突 ${p.conflicts}` : ''}
                  {deferredShown > 0 ? ` · 暂挂删除 ${deferredShown} 个` : ''}
                </span>
              )}
              {!p && deferredShown > 0 && (
                <span className="muted" style={{ fontSize: 12 }}>
                  暂挂删除 {deferredShown} 个
                </span>
              )}
            </div>
            {statsLine && (
              <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
                {statsLine}
              </div>
            )}
            {run.error && <RunError error={run.error} onRetry={onRetry} retryBusy={retryBusy} />}
            {r.items && r.items.length > 0 && (
              <div className="muted" style={{ fontSize: 12, marginTop: 4, wordBreak: 'break-all' }}>
                {/* 摘要只给计数 + 前 3 项示例，单条路径也截断：
                    一万项计划里前 10 条长文件名就能糊满整卡
                    （2026-12-14 截图）。 */}
                {`共 ${r.items.length} 项：`}
                {r.items
                  .slice(0, 3)
                  .map(
                    (it) =>
                      `${it.action === 'upload' ? '上传' : it.action === 'update' ? '更新' : it.action === 'delete' ? '删除' : it.action === 'conflict' ? '冲突' : it.action} ${truncateRunPath(it.path)}`,
                  )
                  .join(' · ')}
                {r.items.length > 3 && ` · …还有 ${r.items.length - 3} 项`}
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}
