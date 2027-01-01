// SPDX-License-Identifier: MIT
// ContextMenu — 文件列表的右键菜单（v0.10.0）。固定定位在光标处，
// 首次渲染后量一次自身尺寸、clamp 到视口内；点外部、按 Esc 或
// 选一项后关闭。样式走 tokens.css 的 .context-menu（复用侧栏
// 浮层菜单的卡片、圆角、阴影与入场动画）。无 emoji。
import { useEffect, useLayoutEffect, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from 'react'
import { useMenuKeyboard } from './menuKeyboard'

export interface ContextMenuItem {
  label: string
  danger?: boolean
  /** 灰掉不可点（v0.69.0：混选时「解密下载」），hint 写清为什么。 */
  disabled?: boolean
  hint?: string
  onClick: () => void
  /** Hover submenu (用其他播放器打开 -> 已装播放器). The parent
   * item itself does not fire onClick. */
  children?: ContextMenuItem[]
}

export type ContextMenuEntry = ContextMenuItem | 'sep'

export default function ContextMenu({
  x,
  y,
  items,
  onClose,
}: {
  x: number
  y: number
  items: ContextMenuEntry[]
  onClose: () => void
}) {
  const ref = useRef<HTMLDivElement | null>(null)
  // 批2 菜单键盘：打开聚焦首项、上下移动、Esc 关闭回焦；
  // 子菜单项不进上下序列，右键进子菜单、左键回父项。
  const menuKb = useMenuKeyboard(
    true,
    onClose,
    ':scope > [role="menuitem"], :scope > .context-menu-subwrap > [role="menuitem"]',
  )
  const onMenuKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    const active = document.activeElement as HTMLElement | null
    if (e.key === 'ArrowRight' && active?.parentElement?.classList.contains('context-menu-subwrap')) {
      e.preventDefault()
      e.stopPropagation()
      active.parentElement
        .querySelector<HTMLElement>('.context-menu-sub [role="menuitem"]:not([disabled])')
        ?.focus()
      return
    }
    if (e.key === 'ArrowLeft' && active?.closest('.context-menu-sub')) {
      e.preventDefault()
      e.stopPropagation()
      active.closest('.context-menu-subwrap')?.querySelector<HTMLElement>(':scope > [role="menuitem"]')?.focus()
      return
    }
    // 子菜单里上下键只在子菜单内走。
    if ((e.key === 'ArrowDown' || e.key === 'ArrowUp') && active?.closest('.context-menu-sub')) {
      e.preventDefault()
      e.stopPropagation()
      const items = [...active.closest('.context-menu-sub')!.querySelectorAll<HTMLElement>('[role="menuitem"]:not([disabled])')]
      const idx = items.indexOf(active)
      const next = items[(idx + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length]
      next?.focus()
      return
    }
    menuKb.onKeyDown(e)
  }
  // Position BEFORE first paint: the menu renders invisible,
  // a layout effect measures + clamps it into the viewport,
  // then it shows. The old paint-then-clamp flashed the menu
  // at the cursor and jumped it inward near an edge.
  const [pos, setPos] = useState<{ left: number; top: number } | null>(null)
  useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const r = el.getBoundingClientRect()
    setPos({
      left: Math.max(4, Math.min(x, window.innerWidth - r.width - 4)),
      top: Math.max(4, Math.min(y, window.innerHeight - r.height - 4)),
    })
  }, [x, y, items])
  useEffect(() => {
    const onPointer = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) onClose()
    }
    document.addEventListener('mousedown', onPointer)
    return () => {
      document.removeEventListener('mousedown', onPointer)
    }
  }, [onClose])
  const renderItem = (it: ContextMenuItem) => (
    <button
      key={it.label}
      role="menuitem"
      className={it.danger ? 'danger' : undefined}
      disabled={it.disabled}
      title={it.disabled ? it.hint : undefined}
      onClick={() => {
        if (it.disabled || it.children) return
        onClose()
        it.onClick()
      }}
    >
      {it.label}
      {it.disabled && it.hint && <span className="muted">（{it.hint}）</span>}
      {it.children && <span className="context-menu-arrow" aria-hidden>›</span>}
    </button>
  )
  // A submenu opens to the right unless the menu already sits
  // near the right edge, then it flips to the left.
  const flip = pos !== null && pos.left > window.innerWidth - 440
  return (
    <div
      ref={(el) => {
        ref.current = el
        menuKb.ref.current = el
      }}
      onKeyDown={onMenuKeyDown}
      className={flip ? 'context-menu context-menu-flip' : 'context-menu'}
      role="menu"
      style={{
        left: pos?.left ?? x,
        top: pos?.top ?? y,
        visibility: pos ? 'visible' : 'hidden',
      }}
    >
      {items.map((it, i) =>
        it === 'sep' ? (
          <div key={`sep-${i}`} className="context-menu-sep" aria-hidden />
        ) : it.children ? (
          <div key={it.label} className="context-menu-subwrap">
            {renderItem(it)}
            <div className="context-menu context-menu-sub" role="menu">
              {it.children.map((child) => renderItem(child))}
            </div>
          </div>
        ) : (
          renderItem(it)
        ),
      )}
    </div>
  )
}
