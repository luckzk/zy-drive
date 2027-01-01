// SPDX-License-Identifier: MIT
// 同步任务健康徽标派生（v0.73.69 审计批1）：徽标必须按最近
// 一次运行结果 + 执行端可用性派生，绝不默认绿色「运行正
// 常」——上次失败、没跑过、Agent 连不上都不许显绿；最近一
// 次失败也不能被更早的「上次成功」藏起来。

export interface JobHealthInput {
  enabled?: boolean
  running: boolean
  /** 执行端状态拿不到（Agent 不可达 / 轮询失败标记的旧状态）。 */
  unavailable?: boolean
  /** 任务在 Agent 上跑（本机任务没有「Agent 不可达」一说）。 */
  agentJob: boolean
  lastRunAt?: string
  lastRunOk?: boolean
  lastSuccessAt?: string
}

export type JobHealthState = 'running' | 'ok' | 'failed' | 'never' | 'unreachable' | 'disabled'

export interface JobHealthBadge {
  state: JobHealthState
  text: string
  /** badge-* 色类后缀（彩色 pill 保留，只换语义色）。 */
  tone: 'green' | 'red' | 'amber' | 'slate'
}

function timeOf(s?: string): number {
  if (!s) return 0
  const t = new Date(s).getTime()
  return Number.isNaN(t) ? 0 : t
}

/**
 * 最近一次运行的合并口径：执行端进度（p）与桌面任务行（job）
 * 两边都可能有记录，取时间更晚的那次为准；同时间取执行端。
 * 返回 null = 两边都没跑过。
 */
export function mergedLastRun(
  job: { lastRunAt?: string; lastRunOk?: boolean },
  p?: { lastRunAt?: string; lastRunOk?: boolean } | null,
): { at: string; ok: boolean } | null {
  const jt = timeOf(job.lastRunAt)
  const pt = timeOf(p?.lastRunAt)
  if (pt > 0 && pt >= jt) return { at: p!.lastRunAt!, ok: p!.lastRunOk === true }
  if (jt > 0) return { at: job.lastRunAt!, ok: job.lastRunOk === true }
  return null
}

/** 合并后的最近成功时间（执行端优先，桌面行兜底）。 */
export function mergedLastSuccessAt(
  job: { lastRunAt?: string; lastRunOk?: boolean; lastSuccessAt?: string },
  p?: { lastRunAt?: string; lastRunOk?: boolean; lastSuccessAt?: string } | null,
): string | undefined {
  if (p?.lastSuccessAt) return p.lastSuccessAt
  if (job.lastSuccessAt) return job.lastSuccessAt
  const last = mergedLastRun(job, p)
  return last?.ok ? last.at : undefined
}

export function jobHealthBadge(input: JobHealthInput): JobHealthBadge {
  if (input.running) return { state: 'running', text: '运行中', tone: 'green' }
  // Agent 连不上：手里只有旧状态，不能冒充正常——哪怕上次
  // 成功，也只能说不可达（旧结果在 meta 胶囊里另行标注）。
  if (input.agentJob && input.unavailable) {
    return { state: 'unreachable', text: 'Agent 不可达', tone: 'amber' }
  }
  if (input.enabled === false) return { state: 'disabled', text: '已停用', tone: 'amber' }
  const lastAt = timeOf(input.lastRunAt)
  if (lastAt === 0) return { state: 'never', text: '还没跑过', tone: 'slate' }
  if (input.lastRunOk !== true) return { state: 'failed', text: '上次失败', tone: 'red' }
  return { state: 'ok', text: '运行正常', tone: 'green' }
}

/**
 * meta 胶囊「上次…」文案：最近一次失败且晚于最近成功时必须
 * 报失败，不能只报更早的成功把失败藏起来。
 */
export function lastRunSummary(
  job: { lastRunAt?: string; lastRunOk?: boolean; lastSuccessAt?: string },
  p?: { lastRunAt?: string; lastRunOk?: boolean; lastSuccessAt?: string } | null,
): { kind: 'success' | 'failed' | 'never'; at?: string } {
  const last = mergedLastRun(job, p)
  if (!last) return { kind: 'never' }
  if (!last.ok) return { kind: 'failed', at: last.at }
  return { kind: 'success', at: mergedLastSuccessAt(job, p) ?? last.at }
}
