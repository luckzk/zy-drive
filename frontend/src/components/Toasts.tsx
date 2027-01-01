// SPDX-License-Identifier: MIT
// Toasts — top-right transient notifications (v0.13.0).
//
// One ok toast auto-dismisses after 5s, an error toast after 8s
// (v0.73.72 批4: errors used to stay forever and pile up over the
// toolbar). Hovering pauses the countdown, mouse-leave resumes
// it (the remaining time is kept, not restarted), the X button
// closes immediately, and several toasts stack vertically. The
// same message+tone again does not stack: it bumps a ×N counter
// on the existing toast and restarts its countdown (App dedupe).
// The host itself is pointer-events: none so toasts never block
// clicks on the page underneath — only the toast cards themselves
// receive pointer events.
import { useEffect, useRef, useState } from 'react'
import { IconAlert, IconClose } from './icons'
import { toastAutoDismisses, toastDurationMs, toastHoverPauses } from '../lib/toastTiming'

// v0.54.0: Toast 分 tone——ok 5 秒自动消失；error 红色左沿 +
// 错误图标，批4 起 8 秒自动消失（悬停暂停），失败原因在传输
// 队列/任务日志里仍可查。调用方传第二个参数选 tone，不传
// 默认 ok；旧的单参数调用全部仍是 ok，不用改。
export type ToastTone = 'ok' | 'error' | 'loading'

/** The one Toast callback shape used across the app. key, when
 * given, identifies a long-running toast (open-with download,
 * external-player launch): a later call with the same key
 * updates that toast in place instead of stacking a new one. */
export type ToastFn = (message: string, tone?: ToastTone, action?: ToastAction, key?: string) => void

// v0.61.0 (Phase 3): Toast 里的一个可点动作，例如 mpv 未安装
// 时的“查看安装指引”——点下跳到设置页播放器一节，同时关掉
// 这条 Toast。action 不改变自动消失规则。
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
  /** 同文案去重计数（批4）：>1 时显示 ×N。 */
  count?: number
  /** 去重命中时更新，重启消失倒计时。 */
  updatedAt?: number
}


function Toast({
  toast,
  onDismiss,
  leaving,
}: {
  toast: ToastItem
  onDismiss: (id: number) => void
  leaving?: boolean
}) {
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const remainingRef = useRef(toastDurationMs(toast.tone))
  const startedAtRef = useRef(0)
  const [paused, setPaused] = useState(false)
  const rootRef = useRef<HTMLDivElement | null>(null)
  const [collapse, setCollapse] = useState(false)
  // Height collapse for the exit: pin the measured height,
  // then transition to 0 so the stack below glides up instead
  // of jumping when this toast unmounts.
  useEffect(() => {
    if (!leaving || !rootRef.current) return
    rootRef.current.style.height = `${rootRef.current.offsetHeight}px`
    const raf = requestAnimationFrame(() => setCollapse(true))
    return () => cancelAnimationFrame(raf)
  }, [leaving])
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

  // Loading toasts never auto-dismiss: they stay until the
  // operation reports done/failed and updates in place. ok/error
  // count down (5s/8s); a dedupe hit (updatedAt changes) or a
  // tone change restarts the countdown from the full duration.
  useEffect(() => {
    if (!toastAutoDismisses(toast.tone)) return clearTimer
    remainingRef.current = toastDurationMs(toast.tone)
    startTimer(remainingRef.current)
    return clearTimer
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [toast.tone, toast.updatedAt])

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
      ref={rootRef}
      className={`toast${isError ? ' toast-error' : ''}${leaving ? ' toast-leaving' : ''}`}
      style={collapse ? { height: 0, paddingTop: 0, paddingBottom: 0, marginBottom: -8 } : undefined}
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
      <span className="toast-msg">
        {toast.message}
        {(toast.count ?? 1) > 1 && <span className="toast-count" aria-label={`共 ${toast.count} 次`}>×{toast.count}</span>}
      </span>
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

const TOAST_LEAVE_MS = 260

export default function ToastHost({ toasts, onDismiss }: { toasts: ToastItem[]; onDismiss: (id: number) => void }) {
  const hostRef = useRef<HTMLDivElement | null>(null)
  // 错误 Toast 堆满后 host 滚动，新条加在底部、视口还停在
  // 顶部就看不见。新条到达时滚到底——但用户正悬停阅读或
  // 手动滚上去看旧条时不抢：pinned 表示视口本来就在底部
  // 附近，手动上滚即解除，滚回底部或鼠标离开后恢复跟随。
  const hoveredRef = useRef(false)
  const pinnedRef = useRef(true)
  const maxSeenIdRef = useRef(0)
  const scrollToBottom = () => {
    const host = hostRef.current
    if (host) host.scrollTop = host.scrollHeight
  }
  // Leaving toasts stay mounted for one exit animation
  // (fade/slide + height collapse, tokens.css .toast-leaving)
  // instead of vanishing and letting the stack jump up.
  const [rendered, setRendered] = useState<(ToastItem & { leaving?: boolean })[]>(toasts)
  useEffect(() => {
    setRendered((prev) => {
      const liveIds = new Set(toasts.map((t) => t.id))
      const next: (ToastItem & { leaving?: boolean })[] = []
      for (const t of prev) {
        if (liveIds.has(t.id)) {
          next.push(toasts.find((x) => x.id === t.id)!)
        } else if (!t.leaving) {
          next.push({ ...t, leaving: true })
          window.setTimeout(() => {
            setRendered((cur) => cur.filter((x) => x.id !== t.id))
          }, TOAST_LEAVE_MS)
        } else {
          next.push(t)
        }
      }
      for (const t of toasts) {
        if (!prev.some((x) => x.id === t.id)) next.push(t)
      }
      return next
    })
  }, [toasts])
  useEffect(() => {
    const maxId = rendered.reduce((n, t) => Math.max(n, t.id), 0)
    const isNew = maxId > maxSeenIdRef.current
    maxSeenIdRef.current = Math.max(maxSeenIdRef.current, maxId)
    if (!isNew || hoveredRef.current || !pinnedRef.current) return
    const raf = requestAnimationFrame(scrollToBottom)
    return () => cancelAnimationFrame(raf)
  }, [rendered])
  if (rendered.length === 0) return null
  return (
    <div
      ref={hostRef}
      className={`toast-host${rendered.length > 3 ? ' toast-host-scroll' : ''}`}
      aria-live="polite"
      onMouseEnter={() => {
        hoveredRef.current = true
      }}
      onMouseLeave={() => {
        hoveredRef.current = false
        if (pinnedRef.current) scrollToBottom()
      }}
      onScroll={() => {
        const host = hostRef.current
        if (!host) return
        pinnedRef.current = host.scrollHeight - host.scrollTop - host.clientHeight < 24
      }}
    >
      {rendered.map((t) => (
        <Toast key={t.id} toast={t} onDismiss={onDismiss} leaving={t.leaving} />
      ))}
    </div>
  )
}
