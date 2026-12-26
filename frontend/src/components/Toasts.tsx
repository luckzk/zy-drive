// SPDX-License-Identifier: MIT
// Toasts — top-right transient notifications (v0.13.0).
//
// One ok toast auto-dismisses after 5s. Hovering pauses the
// countdown, mouse-leave resumes it (the remaining time is kept,
// not restarted), the X button closes immediately, and several
// toasts stack vertically. An error toast (tone 'error', v0.54.0)
// never auto-dismisses and carries a red left edge + error icon,
// so a failure reason stays on screen until the user closes it.
// The host itself is pointer-events: none so toasts never block
// clicks on the page underneath — only the toast cards themselves
// receive pointer events.
import { useEffect, useRef, useState } from 'react'
import { IconAlert, IconClose } from './icons'
import { toastAutoDismisses, toastHoverPauses } from '../lib/toastTiming'

// v0.54.0: Toast 分 tone——ok 是原来的深色 pill，5 秒自动消失；
// error 用红色左沿 + 错误图标，且不自动消失（必须点 X 关掉，
// 失败原因不能 5 秒后就无处可查）。调用方传第二个参数选 tone，
// 不传默认 ok；旧的单参数调用全部仍是 ok，不用改。
export type ToastTone = 'ok' | 'error' | 'loading'

/** The one Toast callback shape used across the app. key, when
 * given, identifies a long-running toast (system-open download,
 * external-player launch): a later call with the same key
 * updates that toast in place instead of stacking a new one. */
export type ToastFn = (message: string, tone?: ToastTone, action?: ToastAction, key?: string) => void

// v0.61.0 (Phase 3): Toast 里的一个可点动作，例如 mpv 未安装
// 时的“查看安装指引”——点下跳到设置页播放器一节，同时关掉
// 这条 Toast。action 不改变自动消失规则：ok 照样 5 秒走，
// error 照样留到手动关。
export interface ToastAction {
  label: string
  onClick: () => void
}

export interface ToastItem {
  id: number
  message: string
  tone?: ToastTone
  action?: ToastAction
  /** Update-in-place identity for loading -> done/failed flows. */
  key?: string
}

const TOAST_DURATION_MS = 5000

function Toast({ toast, onDismiss }: { toast: ToastItem; onDismiss: (id: number) => void }) {
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const remainingRef = useRef(TOAST_DURATION_MS)
  const startedAtRef = useRef(0)
  const [paused, setPaused] = useState(false)
  const isError = toast.tone === 'error'
  const isLoading = toast.tone === 'loading'

  const clearTimer = () => {
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current)
      timerRef.current = null
    }
  }

  const startTimer = (ms: number) => {
    clearTimer()
    startedAtRef.current = Date.now()
    timerRef.current = setTimeout(() => onDismiss(toast.id), ms)
  }

  // Error and loading toasts never auto-dismiss: the failure
  // reason must stay on screen until the user closes it
  // (v0.54.0), and a loading toast stays until its operation
  // reports done/failed and updates it in place. When a loading
  // toast becomes ok, the 5s countdown starts from then.
  useEffect(() => {
    if (!toastAutoDismisses(toast.tone)) return clearTimer
    remainingRef.current = TOAST_DURATION_MS
    startTimer(remainingRef.current)
    return clearTimer
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [toast.tone])

  const onMouseEnter = () => {
    // Loading toasts never count down (toastTiming): hovering
    // one must not arm a timer that dismisses it mid-download.
    if (!toastHoverPauses(toast.tone)) return
    // Pause: stop the clock and remember what's left.
    remainingRef.current = Math.max(0, remainingRef.current - (Date.now() - startedAtRef.current))
    clearTimer()
    setPaused(true)
  }

  const onMouseLeave = () => {
    if (!toastHoverPauses(toast.tone)) return
    // Resume from the remaining time, not from scratch.
    setPaused(false)
    startTimer(remainingRef.current)
  }

  return (
    <div
      className={`toast${isError ? ' toast-error' : ''}`}
      role={isError ? 'alert' : 'status'}
      data-paused={paused ? 'true' : undefined}
      onMouseEnter={onMouseEnter}
      onMouseLeave={onMouseLeave}
    >
      {isLoading && <span className="toast-spinner" aria-hidden="true" />}
      {isError && (
        <span className="toast-icon" aria-hidden="true">
          <IconAlert size={16} />
        </span>
      )}
      <span className="toast-msg">{toast.message}</span>
      {toast.action && (
        <button
          className="toast-action"
          type="button"
          onClick={() => {
            toast.action?.onClick()
            onDismiss(toast.id)
          }}
        >
          {toast.action.label}
        </button>
      )}
      <button className="toast-close" type="button" aria-label="关闭通知" onClick={() => onDismiss(toast.id)}>
        <IconClose size={14} />
      </button>
    </div>
  )
}

export default function ToastHost({ toasts, onDismiss }: { toasts: ToastItem[]; onDismiss: (id: number) => void }) {
  if (toasts.length === 0) return null
  return (
    <div className="toast-host" aria-live="polite">
      {toasts.map((t) => (
        <Toast key={t.id} toast={t} onDismiss={onDismiss} />
      ))}
    </div>
  )
}
