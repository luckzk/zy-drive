// SPDX-License-Identifier: MIT
// SearchableSelect — Drime 样式的可搜索选择框（v0.41.0）：一个
// .input 输入框 + 下面一张下拉卡片（复用 .context-menu 的卡片、
// 圆角与阴影）。输字即筛（按值 + 显示名 + 关键词子串匹配，不分
// 大小写），上下键 + 回车选、Esc 收起，点外面收起。下拉用 fixed
// 定位（量输入框 rect、clamp 到视口内，和 ContextMenu 同一套
// 做法），免得被 .dialog-body 的滚动裁掉。allowCustom 时输入框
// 里的自由值本身就是合法值（S3 区域、bucket 都允许自定义），
// 不拦；否则只允许选列表里的值。
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'

// icon（v0.72.73）：选项可带图标（双栏选网盘时展示品牌图标），
// 下拉行与输入框左侧（当前选中项）都展示；不传则与旧版一致。
export type SearchableOption = { value: string; label: string; keywords?: string; disabled?: boolean; icon?: ReactNode }

export default function SearchableSelect({
  value,
  onChange,
  options,
  placeholder,
  disabled,
  allowCustom,
  ariaLabel,
  // showLabel（v0.50.0）：输入框里显示选中项的 label 而不是
  // value——value 是机器 id（例如网盘 mount-xxx）时，直接显示
  // value 没法看；label 才是人话。onChange 仍传 value。
  showLabel,
}: {
  value: string
  onChange: (v: string) => void
  options: SearchableOption[]
  placeholder?: string
  disabled?: boolean
  allowCustom?: boolean
  ariaLabel?: string
  showLabel?: boolean
}) {
  const displayOf = (v: string) => {
    if (!showLabel) return v
    const o = options.find((x) => x.value === v)
    return o ? o.label : v
  }
  const [text, setText] = useState(() => displayOf(value))
  const [open, setOpen] = useState(false)
  const [active, setActive] = useState(0)
  // filtering (v0.52.0): the input shows the current selection's
  // label, so filtering by its text on open would hide every
  // other option (the 定时 dropdown opened with only "手动" in
  // it). Standard combobox behaviour: opening shows all options;
  // only typing filters. Focus/blur/pick reset the flag.
  const [filtering, setFiltering] = useState(false)
  const [pos, setPos] = useState({ left: 0, top: 0, width: 0 })
  const inputRef = useRef<HTMLInputElement | null>(null)
  const listRef = useRef<HTMLDivElement | null>(null)

  // 外部改了 value（例如 bucket 列表拉回来后自动选上）时跟进。
  useEffect(() => {
    setText(displayOf(value))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value])

  const q = filtering ? text.trim().toLowerCase() : ''
  const filtered =
    q === ''
      ? options
      : options.filter((o) => `${o.value} ${o.label} ${o.keywords ?? ''}`.toLowerCase().includes(q))

  const measure = () => {
    const el = inputRef.current
    if (!el) return
    const r = el.getBoundingClientRect()
    const estH = Math.min(240, filtered.length * 40 + 8)
    const below = r.bottom + 4 + estH <= window.innerHeight - 4
    setPos({
      left: Math.max(4, Math.min(r.left, window.innerWidth - r.width - 4)),
      top: below ? r.bottom + 4 : Math.max(4, r.top - 4 - estH),
      width: r.width,
    })
  }

  // 打开时量位置；滚动 / 缩放时重算（fixed 定位不跟滚动走）。
  useLayoutEffect(() => {
    if (!open) return
    measure()
    window.addEventListener('resize', measure)
    document.addEventListener('scroll', measure, true)
    return () => {
      window.removeEventListener('resize', measure)
      document.removeEventListener('scroll', measure, true)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, filtered.length])

  // 点外面、按 Esc 收起。
  useEffect(() => {
    if (!open) return
    const onPointer = (e: MouseEvent) => {
      if (inputRef.current?.contains(e.target as Node)) return
      if (listRef.current?.contains(e.target as Node)) return
      setOpen(false)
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

  // 键盘选中行保持可见。
  useEffect(() => {
    if (!open) return
    listRef.current
      ?.querySelector<HTMLElement>(`[data-idx="${active}"]`)
      ?.scrollIntoView({ block: 'nearest' })
  }, [open, active])

  const pick = (o: SearchableOption) => {
    if (o.disabled) return
    onChange(o.value)
    setText(showLabel ? o.label : o.value)
    setFiltering(false)
    setOpen(false)
  }

  // Arrow keys skip disabled options (v0.52.0: the Agent picker
  // keeps offline agents visible-but-disabled, like the native
  // select it replaces).
  const stepActive = (dir: 1 | -1) => {
    setActive((a) => {
      let next = a
      for (let i = 0; i < filtered.length; i++) {
        next += dir
        if (next < 0 || next >= filtered.length) return a
        if (!filtered[next].disabled) return next
      }
      return a
    })
  }

  const exact = options.some((o) => o.value === text.trim() || (showLabel && o.label === text.trim()))
  const selectedIcon = options.find((o) => o.value === value)?.icon
  return (
    <div className="combo">
      {selectedIcon && (
        <span className="combo-leading-icon" aria-hidden="true">
          {selectedIcon}
        </span>
      )}
      <input
        ref={inputRef}
        className={`input${selectedIcon ? ' combo-input-icon' : ''}`}
        value={text}
        placeholder={placeholder}
        disabled={disabled}
        aria-label={ariaLabel}
        autoComplete="off"
        // 非自由值模式下，框里输了一串没选中的字、焦点一走就
        // 恢复成当前值的显示文本，别留一串没提交的野字。
        onBlur={() => {
          if (!allowCustom) setText(displayOf(value))
          setFiltering(false)
        }}
        onFocus={() => {
          setFiltering(false)
          setActive(Math.max(0, options.findIndex((o) => o.value === value)))
          setOpen(true)
        }}
        onChange={(e) => {
          const v = e.target.value
          setText(v)
          setFiltering(true)
          onChange(v)
          setActive(0)
          setOpen(true)
        }}
        onKeyDown={(e) => {
          if (e.key === 'ArrowDown') {
            e.preventDefault()
            if (!open) {
              setOpen(true)
              setActive(0)
            } else {
              stepActive(1)
            }
          } else if (e.key === 'ArrowUp') {
            e.preventDefault()
            stepActive(-1)
          } else if (e.key === 'Enter') {
            if (open && filtered[active] && !filtered[active].disabled) {
              e.preventDefault()
              pick(filtered[active])
            } else {
              setOpen(false)
            }
          } else if (e.key === 'Escape' && open) {
            // Esc 先收下拉，不连带关外层弹窗；焦点留在输入框。
            e.preventDefault()
            e.stopPropagation()
            setOpen(false)
          }
        }}
      />
      {open && !disabled && (
        <div
          ref={listRef}
          className="combo-list"
          role="listbox"
          style={{ left: pos.left, top: pos.top, width: pos.width }}
        >
          {filtered.map((o, i) => (
            <button
              key={o.value}
              type="button"
              data-idx={i}
              role="option"
              aria-selected={i === active}
              aria-disabled={o.disabled ? true : undefined}
              disabled={o.disabled}
              className={`combo-item${i === active ? ' active' : ''}`}
              onMouseDown={(e) => {
                e.preventDefault()
                pick(o)
              }}
              onMouseEnter={() => setActive(i)}
            >
              {o.icon && (
                <span className="combo-item-icon" aria-hidden="true">
                  {o.icon}
                </span>
              )}
              <span className="combo-item-label">
                {o.label}
                {!showLabel && o.label !== o.value && <span className="muted"> · {o.value}</span>}
              </span>
            </button>
          ))}
          {filtered.length === 0 && (
            <div className="combo-empty">
              {allowCustom
                ? `没有匹配的选项，将使用输入的值“${text.trim()}”。`
                : '没有匹配的选项。'}
            </div>
          )}
          {allowCustom && !exact && text.trim() !== '' && filtered.length > 0 && (
            <div className="combo-empty">列表里没有“{text.trim()}”也没关系，直接用输入的值。</div>
          )}
        </div>
      )}
    </div>
  )
}
