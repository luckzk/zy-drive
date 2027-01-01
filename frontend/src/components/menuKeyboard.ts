// SPDX-License-Identifier: MIT
// menuKeyboard — 菜单类浮层的统一键盘行为（v0.73.70 批2）：
// 打开移焦点到首个可用项、方向键上下移动（跳过禁用项、首尾
// 回绕）、Home/End 跳首尾、Esc 关闭并回焦触发元素、Tab 关
// 闭（焦点继续走页面，不困在菜单里）、回车/空格激活（菜单
// 项都是 button，原生行为，空格只拦页面滚动）。
// 用法：const menu = useMenuKeyboard(open, close)；菜单容器
// 上 spread ref/onKeyDown。右键菜单打开时焦点在菜单项上，
// 方向键只动菜单、不动背后选中行（事件 stopPropagation）。
import { useEffect, useRef, type KeyboardEvent as ReactKeyboardEvent } from 'react'
import { stepEnabledIndex } from '../lib/keyboard'

export function useMenuKeyboard(
  open: boolean,
  onClose: () => void,
  itemSelector = '[role="menuitem"]',
) {
  const ref = useRef<HTMLDivElement | null>(null)
  const triggerRef = useRef<HTMLElement | null>(null)
  const closeRef = useRef(onClose)
  closeRef.current = onClose

  useEffect(() => {
    if (!open) return
    triggerRef.current = document.activeElement as HTMLElement | null
    // 打开移焦点到首项（等一帧：菜单可能先量尺寸定位，
    // 如 ContextMenu 的 visibility 切换）。
    const raf = requestAnimationFrame(() => {
      const items = menuItems(ref.current, itemSelector)
      items.find((el) => !el.hasAttribute('disabled'))?.focus()
    })
    return () => {
      cancelAnimationFrame(raf)
      // 关闭回焦触发元素；焦点已被别处接管（选完打开弹窗
      // 等）就不抢。菜单项卸载后焦点落 body，也算要回焦。
      const active = document.activeElement as HTMLElement | null
      const inMenu = !!ref.current && !!active && ref.current.contains(active)
      const trigger = triggerRef.current
      if ((inMenu || !active || active === document.body) && trigger && document.contains(trigger)) {
        trigger.focus()
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const onKeyDown = (e: ReactKeyboardEvent) => {
    const items = menuItems(ref.current, itemSelector)
    if (items.length === 0) return
    const current = items.indexOf(document.activeElement as HTMLElement)
    const disabled = items.map((el) => el.hasAttribute('disabled'))
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault()
      e.stopPropagation()
      const next = stepEnabledIndex(current, e.key === 'ArrowDown' ? 1 : -1, disabled)
      if (next >= 0) items[next].focus()
    } else if (e.key === 'Home' || e.key === 'End') {
      e.preventDefault()
      e.stopPropagation()
      const idx =
        e.key === 'Home'
          ? disabled.findIndex((d) => !d)
          : disabled.length - 1 - [...disabled].reverse().findIndex((d) => !d)
      if (idx >= 0) items[idx].focus()
    } else if (e.key === 'Escape') {
      e.preventDefault()
      e.stopPropagation()
      closeRef.current()
    } else if (e.key === 'Tab') {
      // Tab 离开菜单即关闭，焦点按浏览器顺序继续走。
      closeRef.current()
    }
    // 回车/空格激活走 button 原生行为，不拦。
  }

  return { ref, onKeyDown }
}

function menuItems(root: HTMLElement | null, selector: string): HTMLElement[] {
  if (!root) return []
  return [...root.querySelectorAll<HTMLElement>(selector)]
}
