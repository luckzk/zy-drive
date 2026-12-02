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

export function useListKeyboard<T>(opts: {
  items: T[]
  keyOf: (item: T) => string
  selectedKey: string | null
  onSelect: (item: T | null) => void
  onActivate: (item: T) => void
}) {
  const { items, keyOf, selectedKey, onSelect, onActivate } = opts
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

  const getRowProps = (index: number, item: T) => {
    const isSelected = selectedKey !== null && keyOf(item) === selectedKey
    return {
      ref: (el: HTMLElement | null) => {
        rowRefs.current[index] = el
      },
      tabIndex: selectedKey === null ? (index === 0 ? 0 : -1) : isSelected ? 0 : -1,
      onKeyDown: (e: React.KeyboardEvent) => {
        if (e.key === 'ArrowDown') {
          e.preventDefault()
          const cur = items.findIndex((it) => keyOf(it) === selectedKey)
          selectIndex(cur < 0 ? 0 : Math.min(items.length - 1, cur + 1))
        } else if (e.key === 'ArrowUp') {
          e.preventDefault()
          const cur = items.findIndex((it) => keyOf(it) === selectedKey)
          selectIndex(cur < 0 ? items.length - 1 : Math.max(0, cur - 1))
        } else if (e.key === 'Home') {
          e.preventDefault()
          selectIndex(0)
        } else if (e.key === 'End') {
          e.preventDefault()
          selectIndex(items.length - 1)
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
