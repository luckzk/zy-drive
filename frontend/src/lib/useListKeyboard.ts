// SPDX-License-Identifier: MIT
// useListKeyboard — shared arrow-key navigation for the file
// list and grid (v0.53.0). Rows used to carry tabIndex + a
// focus ring but ↑/↓ did nothing; both views now share this
// hook so the behaviour cannot drift apart again.
//
// Roving tabindex: the selected row is tabIndex 0, the rest -1
// (first row 0 when nothing is selected). ↑/↓ moves the
// selection and scrolls the new row into view (nearest);
// Home/End jump to the ends. Enter / Space activates the
// current row (the caller decides what "activate" means —
// enter a folder, preview a file). Space on a focused checkbox
// input is left alone so it still toggles the checkbox.
import { useRef } from 'react'
import { gridIndex } from './keyboard'

export function useListKeyboard<T>(opts: {
  items: T[]
  keyOf: (item: T) => string
  selectedKey: string | null
  onSelect: (item: T | null) => void
  onActivate: (item: T) => void
  // 网格模式（v0.73.70 批2）：四向移动，上下按实际列数跳
  // （列数从 DOM 第一行量，窗口宽度变了也准）；列表模式
  // 只上下、左右不劫持。
  grid?: boolean
  // Shift+方向键扩选：回调目标下标，锚点/勾选集合由调用方
  // 管（FileBrowser 的 checked）。不传则 Shift+方向同普通移动。
  onExtendSelect?: (index: number) => void
  // Shift+F10 / ContextMenu 键开右键菜单（批2）：坐标给行
  // 左下，菜单键盘行为由 ContextMenu 自己管。
  onMenuKey?: (item: T, x: number, y: number) => void
}) {
  const { items, keyOf, selectedKey, onSelect, onActivate, grid, onExtendSelect, onMenuKey } = opts
  const rowRefs = useRef<(HTMLElement | null)[]>([])

  const focusRow = (index: number) => {
    const el = rowRefs.current[index]
    if (!el) return
    el.focus()
    el.scrollIntoView({ block: 'nearest' })
  }

  const selectIndex = (index: number) => {
    if (index < 0 || index >= items.length) return
    onSelect(items[index])
    focusRow(index)
  }

  // 网格列数：第一行（offsetTop 相同）的卡片数。
  const columnCount = () => {
    const els = rowRefs.current.filter(Boolean) as HTMLElement[]
    if (els.length === 0) return 1
    const top = els[0].offsetTop
    const n = els.findIndex((el) => el.offsetTop !== top)
    return n === -1 ? els.length : n
  }

  const move = (key: string, extend: boolean) => {
    const cur = items.findIndex((it) => keyOf(it) === selectedKey)
    let next: number
    if (grid) {
      next = gridIndex(cur, key, columnCount(), items.length)
    } else if (key === 'ArrowDown') {
      next = cur < 0 ? 0 : Math.min(items.length - 1, cur + 1)
    } else if (key === 'ArrowUp') {
      next = cur < 0 ? items.length - 1 : Math.max(0, cur - 1)
    } else if (key === 'Home') {
      next = 0
    } else if (key === 'End') {
      next = items.length - 1
    } else {
      return
    }
    if (next < 0) return
    if (extend && onExtendSelect) {
      onExtendSelect(next)
      focusRow(next)
    } else {
      selectIndex(next)
    }
  }

  const getRowProps = (index: number, item: T) => {
    const isSelected = selectedKey !== null && keyOf(item) === selectedKey
    // 选中行被筛选掉时第一行兜底作 Tab 落点，列表不能
    // 一个可聚焦行都没有。
    const selectedVisible = selectedKey !== null && items.some((it) => keyOf(it) === selectedKey)
    return {
      ref: (el: HTMLElement | null) => {
        rowRefs.current[index] = el
      },
      tabIndex: isSelected || (!selectedVisible && index === 0) ? 0 : -1,
      onKeyDown: (e: React.KeyboardEvent) => {
        // 输入框里不劫持方向键（行内没有文本框，但勾选框
        // 的空格/回车在下面单独让行）。
        const tag = (e.target as HTMLElement).tagName
        if (tag === 'TEXTAREA' || (tag === 'INPUT' && (e.target as HTMLInputElement).type === 'text')) return
        if (
          e.key === 'ArrowDown' ||
          e.key === 'ArrowUp' ||
          e.key === 'Home' ||
          e.key === 'End' ||
          (grid && (e.key === 'ArrowLeft' || e.key === 'ArrowRight'))
        ) {
          e.preventDefault()
          e.stopPropagation()
          move(e.key, e.shiftKey)
        } else if (e.key === 'ContextMenu' || (e.shiftKey && e.key === 'F10')) {
          e.preventDefault()
          const r = (e.currentTarget as HTMLElement).getBoundingClientRect()
          onMenuKey?.(item, r.left + 24, r.bottom)
        } else if (e.key === 'Enter') {
          e.preventDefault()
          onActivate(item)
        } else if (e.key === ' ') {
          // Space on the row's checkbox toggles the checkbox,
          // never the preview — the input is its own focus
          // target, so let the event through untouched.
          if ((e.target as HTMLElement).tagName === 'INPUT') return
          e.preventDefault()
          onActivate(item)
        }
      },
    }
  }

  return { getRowProps }
}
