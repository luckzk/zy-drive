// SPDX-License-Identifier: MIT
// transferFeedback — 上传反馈跟手（2026-12-29 用户真机：小文件
// 拖过去，右下角传输胶囊还没反应就传好了，感知不到发生了
// 什么）。胶囊数据来自 App 的 5 秒轮询，小文件在轮询间隙
// 里开始又结束，胶囊全程没动静。
//
// 口径：确认上传的瞬间先乐观显示「正在上传 N 个文件」（不
// 等后端首报），完成转成功态停留 successHoldMs 再收起；
// 真实传输在跑时以真实进度为准（乐观数与真实数是同一批，
// 不能叠加）；失败不进成功态，靠 Toast + 行内重试。连传
// 合并计数，成功停留期间又来一批先显示新一批的进行中。

export interface TransferFeedback {
  // 已确认、还没等到终态的文件数（乐观计数）。文件夹入队
  // 后按展开的文件数 adjust 对账，胶囊按文件数推进。
  pending: number
  // 最近一批完成数（真上传 + 秒传）与停留截止（epoch
  // ms）；0 = 无成功态。successInstant 是其中秒传（目标
  // 已有相同文件、未重复传输）的个数，successFailed 是
  // 同批失败数——完成汇总三者分开报，不混成一个「成功」。
  successCount: number
  successInstant: number
  successFailed: number
  successUntil: number
}

// 传输终态：completed/failed/cancelled/interrupted 都不会
// 再自己动了。interrupted（进程重启/被打断后标记）必须认
// 终态——漏了它，上传轮询会把已中断的文件当还在传，胶囊
// 「正在上传」假报到 30 分钟超时才收。
export function isTransferTerminal(status: string): boolean {
  return (
    status === 'completed' ||
    status === 'failed' ||
    status === 'cancelled' ||
    status === 'interrupted'
  )
}

// 计失败的终态：failed + interrupted。用户自己取消的
// cancelled 不算失败（不亮红点、不进失败汇总）。
export function isTransferFailure(status: string): boolean {
  return status === 'failed' || status === 'interrupted'
}

export const transferFeedbackIdle: TransferFeedback = {
  pending: 0,
  successCount: 0,
  successInstant: 0,
  successFailed: 0,
  successUntil: 0,
}

// 成功态停留：够看清「传好了」又不挡路。
export const successHoldMs = 2500

export type TransferFeedbackEvent =
  | { type: 'start'; count: number }
  // 入队返回后把乐观计数从「拖入项数」对账到「展开文件
  // 数」（文件夹展开变多、跳过/排除变少）。
  | { type: 'adjust'; from: number; to: number }
  | {
      type: 'settled'
      count: number
      ok: number
      instant?: number
      failed?: number
      now: number
    }
  | { type: 'tick'; now: number }

export function transferFeedbackReduce(
  s: TransferFeedback,
  ev: TransferFeedbackEvent,
): TransferFeedback {
  switch (ev.type) {
    case 'start':
      if (ev.count <= 0) return s
      // 新一批开始：成功态让位给进行中，不闪两段文案。
      return {
        pending: s.pending + ev.count,
        successCount: 0,
        successInstant: 0,
        successFailed: 0,
        successUntil: 0,
      }
    case 'adjust':
      return { ...s, pending: Math.max(0, s.pending + (ev.to - ev.from)) }
    case 'settled': {
      const pending = Math.max(0, s.pending - ev.count)
      if (ev.ok > 0) {
        return {
          pending,
          successCount: s.successCount + ev.ok,
          successInstant: s.successInstant + Math.min(ev.instant ?? 0, ev.ok),
          successFailed: s.successFailed + (ev.failed ?? 0),
          successUntil: ev.now + successHoldMs,
        }
      }
      return { ...s, pending }
    }
    case 'tick':
      if (s.successUntil > 0 && ev.now >= s.successUntil) {
        return { ...s, successCount: 0, successInstant: 0, successFailed: 0, successUntil: 0 }
      }
      return s
  }
}

// 胶囊文案优先级：真实进行中 > 乐观进行中 > 成功停留 >
// 失败计数 > 默认。返回 null 表示用默认「传输」。
export function transferCapsuleLabel(
  s: TransferFeedback,
  runningCount: number,
  totalPct: number,
  failedCount: number,
  now: number,
): string {
  if (runningCount > 0) return `传输中 ${runningCount} · ${totalPct}%`
  if (s.pending > 0) return `正在上传 ${s.pending} 个文件…`
  if (s.successCount > 0 && now < s.successUntil) {
    const uploaded = s.successCount - s.successInstant
    const parts: string[] = []
    if (uploaded > 0) parts.push(`已上传 ${uploaded} 个`)
    if (s.successInstant > 0) parts.push(`秒传 ${s.successInstant} 个`)
    if (s.successFailed > 0) parts.push(`${s.successFailed} 个失败`)
    return `${parts.join(' · ')} ✓`
  }
  if (failedCount > 0) return `传输 · ${failedCount} 个失败`
  return '传输'
}
