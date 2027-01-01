// SPDX-License-Identifier: MIT
// OpenWithButton — "用其他应用打开" for the preview surfaces
// (Inspector pane, fullscreen overlay, failure panels). Click
// fetches the apps that can open this file type (LaunchServices
// via the backend, default first) and drops them down in the
// same card style as the right-click menu; picking one starts
// the async download-to-preview-cache open with the spinning
// top-right Toast. Video files never render this — they keep
// the streaming "用其他播放器打开" submenu.
import { useEffect, useRef, useState } from 'react'
import { api, friendlyError, type OpenWithApp } from '../api/client'
import { startOpenWithApp } from '../lib/openActions'
import type { ToastFn } from './Toasts'
import { useMenuKeyboard } from './menuKeyboard'

export default function OpenWithButton({
  mountID,
  nodeRef,
  name,
  size,
  isDir,
  onToast,
  variant = 'btn',
  disabled,
  children,
}: {
  mountID: string
  nodeRef: string
  name: string
  size?: number
  isDir?: boolean
  onToast?: ToastFn
  /** 'btn' text button, 'btn-sm' small text button, 'icon'
      icon-only (children is the icon). */
  variant?: 'btn' | 'btn-sm' | 'icon'
  disabled?: boolean
  children?: React.ReactNode
}) {
  const [open, setOpen] = useState(false)
  const menuKb = useMenuKeyboard(open, () => setOpen(false))
  const [apps, setApps] = useState<OpenWithApp[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const wrapRef = useRef<HTMLSpanElement | null>(null)

  useEffect(() => {
    if (!open) return
    const onPointer = (e: MouseEvent) => {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) setOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setOpen(false)
    }
    document.addEventListener('mousedown', onPointer)
    window.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      window.removeEventListener('keydown', onKey)
    }
  }, [open])

  const toggle = async () => {
    if (open) {
      setOpen(false)
      return
    }
    setOpen(true)
    setApps(null)
    setError(null)
    try {
      setApps(await api.listOpenWithApps(name))
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  const pick = async (app: OpenWithApp) => {
    setOpen(false)
    const started = await startOpenWithApp(onToast, mountID, nodeRef, name, app)
    if (started) {
      void api.recordRecent(mountID, nodeRef, name, 'open', size ?? 0, isDir ?? false).catch(() => {})
    }
  }

  return (
    <span ref={wrapRef} style={{ position: 'relative', display: 'inline-flex' }}>
      {variant === 'icon' ? (
        <button
          type="button"
          className="preview-icon-btn"
          aria-label="用其他应用打开"
          title="用其他应用打开"
          aria-haspopup="menu"
          aria-expanded={open}
          disabled={disabled}
          onClick={() => void toggle()}
        >
          {children}
        </button>
      ) : (
        <button
          type="button"
          className={variant === 'btn-sm' ? 'btn btn-sm' : 'btn'}
          aria-haspopup="menu"
          aria-expanded={open}
          disabled={disabled}
          onClick={() => void toggle()}
        >
          用其他应用打开
        </button>
      )}
      {open && (
        <div
          className="context-menu"
          role="menu"
          ref={menuKb.ref}
          onKeyDown={menuKb.onKeyDown}
          style={{
            position: 'absolute',
            top: 'calc(100% + 4px)',
            ...(variant === 'icon' ? { right: 0 } : { left: 0 }),
            zIndex: 60,
            minWidth: 200,
          }}
        >
          {error ? (
            <button role="menuitem" disabled>
              {error}
            </button>
          ) : apps === null ? (
            <button role="menuitem" disabled>
              正在查找应用…
            </button>
          ) : apps.length === 0 ? (
            <button role="menuitem" disabled>
              没有找到能打开它的应用
            </button>
          ) : (
            apps.map((app) => (
              <button key={app.path || 'default'} role="menuitem" onClick={() => void pick(app)}>
                {app.name}
                {app.isDefault && <span className="muted">（默认）</span>}
              </button>
            ))
          )}
        </div>
      )}
    </span>
  )
}
