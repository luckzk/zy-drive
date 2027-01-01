// SPDX-License-Identifier: MIT
// toastTiming — pure auto-dismiss rules for Toasts.tsx, split
// out so node:test can cover them without rendering React.
// v0.73.72 批4：错误 Toast 也自动消失（8 秒，悬停暂停、移走
// 继续剩余时间），不再永久堆在右上角挡工具栏；loading 仍不
// 消失，等操作把自己更新成 ok/error。失败原因在传输队列/
// 任务日志里仍可查，Toast 不是唯一记录处。
export type ToastToneLike = 'ok' | 'error' | 'loading' | undefined

export const TOAST_OK_MS = 5000
export const TOAST_ERROR_MS = 8000

export function toastAutoDismisses(tone: ToastToneLike): boolean {
  return tone !== 'loading'
}

/** Hover pause/resume only applies to countdown toasts. */
export function toastHoverPauses(tone: ToastToneLike): boolean {
  return toastAutoDismisses(tone)
}

export function toastDurationMs(tone: ToastToneLike): number {
  return tone === 'error' ? TOAST_ERROR_MS : TOAST_OK_MS
}
