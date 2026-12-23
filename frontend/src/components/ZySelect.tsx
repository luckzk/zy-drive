// SPDX-License-Identifier: MIT
// ZySelect — ZyDrive 风格的选择框（v0.73.6）：按钮触发器 +
// 自定义下拉卡片，替代原生 <select>。原生下拉菜单是操作系统
// 画的（macOS 蓝色高亮那套），跟 ZyDrive 的 Drime 色系完全
// 不搭，用户 2026-12-21 明确要求不用自带样式做选择。
//
// 卡片与 SearchableSelect 的 .combo-list 同一套：--paper 底、
// 1px 边框、8px 圆角、0 8px 32px 阴影，行高 40px，悬停 /
// 键盘行 var(--selected) 淡绿，当前项左侧绿色对勾。区别是
// 这里不做输入筛选——选项少、点选即走的场景（个人云 / 家庭云
// 切换、代理、倍速等）用按钮更像人手操作；要输字筛选的仍用
// SearchableSelect。
//
// 下拉 fixed 定位（量触发器 rect、clamp 到视口、下方不够翻
// 上方），免得被对话框 / 侧栏滚动裁掉。键盘：上下键移动、
// 回车 / 空格选、Esc 收起、Home / End 跳首尾；点外面收起。
import { useEffect, useId, useLayoutEffect, useRef, useState, type CSSProperties } from 'react'
import { IconCheck, IconChevronDown } from './icons'

export type ZySelectOption = { value: string; label: string; disabled?: boolean }

export default function ZySelect({
  value,
  onChange,
  options,
  disabled,
  busy,
  ariaLabel,
  title,
  id,
  fit,
  tone,
  menuMinWidth,
  style,
}: {
  value: string
  onChange: (v: string) => void
  options: ZySelectOption[]
  disabled?: boolean
  // busy：异步切换中（例如首次切家庭云要建挂载）——触发器
  // 禁用 + aria-busy，标签保持当前项，不假装已切过去。
  busy?: boolean
  ariaLabel?: string
  title?: string
  id?: string
  // fit：宽度随内容（工具栏 / 行内小选择框）；不传则整行宽
  // （表单字段）。
  fit?: boolean
  // dark：深色浮层（预览倍速）上的触发器与菜单。
  tone?: 'dark'
  menuMinWidth?: number
  style?: CSSProperties
}) {
  const [open, setOpen] = useState(false)
  const [active, setActive] = useState(0)
  const [pos, setPos] = useState({ left: 0, top: 0, width: 0 })
  const rootRef = useRef<HTMLDivElement | null>(null)
  const triggerRef = useRef<HTMLButtonElement | null>(null)
  const listRef = useRef<HTMLDivElement | null>(null)
  const listId = useId()
  const current = options.find((o) => o.value === value)
  const isDisabled = disabled || busy

  const measure = () => {
    const el = triggerRef.current
    if (!el) return
    const r = el.getBoundingClientRect()
    const width = Math.min(Math.max(r.width, menuMinWidth ?? 200), Math.max(120, window.innerWidth - 8))
    const estH = Math.min(288, options.length * 40 + 8)
    const below = r.bottom + 4 + estH <= window.innerHeight - 4
    setPos({
      left: Math.max(4, Math.min(r.left, window.innerWidth - width - 4)),
      top: below ? r.bottom + 4 : Math.max(4, r.top - 4 - estH),
      width,
    })
  }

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
  }, [open, options.length])

  useEffect(() => {
    if (!open) return
    const onPointer = (e: MouseEvent) => {
      if (rootRef.current?.contains(e.target as Node)) return
      setOpen(false)
    }
    document.addEventListener('mousedown', onPointer)
    return () => document.removeEventListener('mousedown', onPointer)
  }, [open])

  useEffect(() => {
    if (!open) return
    listRef.current
      ?.querySelector<HTMLElement>(`[data-idx="${active}"]`)
      ?.scrollIntoView({ block: 'nearest' })
  }, [open, active])

  // 禁用（含 busy）时若菜单还开着，立刻收起，别留一个点不动的浮层。
  useEffect(() => {
    if (isDisabled) setOpen(false)
  }, [isDisabled])

  const openMenu = () => {
    if (isDisabled) return
    const idx = options.findIndex((o) => o.value === value && !o.disabled)
    setActive(idx >= 0 ? idx : Math.max(0, options.findIndex((o) => !o.disabled)))
    setOpen(true)
  }

  const pick = (o: ZySelectOption) => {
    if (o.disabled || isDisabled) return
    setOpen(false)
    triggerRef.current?.focus()
    if (o.value !== value) onChange(o.value)
  }

  const stepActive = (dir: 1 | -1) => {
    setActive((a) => {
      let next = a
      for (let i = 0; i < options.length; i++) {
        next += dir
        if (next < 0 || next >= options.length) return a
        if (!options[next].disabled) return next
      }
      return a
    })
  }

  return (
    <div ref={rootRef} className={`zy-select${fit ? ' zy-select-fit' : ''}`} style={style}>
      <button
        ref={triggerRef}
        id={id}
        type="button"
        className={`zy-select-trigger${tone === 'dark' ? ' zy-select-trigger-dark' : ''}${open ? ' open' : ''}`}
        disabled={isDisabled}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={open ? listId : undefined}
        aria-activedescendant={open ? `${listId}-${active}` : undefined}
        aria-busy={busy || undefined}
        title={title ?? current?.label}
        onClick={() => (open ? setOpen(false) : openMenu())}
        onKeyDown={(e) => {
          // 菜单开着时按键只归菜单：别让 Esc 顺带关掉预览浮层、
          // 左右键顺带切文件、字母键触发外层快捷键。Tab 除外，
          // 它要继续走外层的焦点循环。
          if (open && e.key !== 'Tab') e.stopPropagation()
          if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
            e.preventDefault()
            if (!open) openMenu()
            else stepActive(e.key === 'ArrowDown' ? 1 : -1)
          } else if (e.key === 'Home' && open) {
            e.preventDefault()
            setActive(Math.max(0, options.findIndex((o) => !o.disabled)))
          } else if (e.key === 'End' && open) {
            e.preventDefault()
            for (let i = options.length - 1; i >= 0; i--) {
              if (!options[i].disabled) {
                setActive(i)
                break
              }
            }
          } else if ((e.key === 'Enter' || e.key === ' ') && open) {
            e.preventDefault()
            if (options[active]) pick(options[active])
          } else if (e.key === 'Escape' && open) {
            e.preventDefault()
            setOpen(false)
          } else if (e.key === 'Tab' && open) {
            setOpen(false)
          }
        }}
      >
        <span className="zy-select-label">{current?.label ?? value}</span>
        <span className="zy-select-chevron" aria-hidden="true">
          <IconChevronDown size={16} open={open} />
        </span>
      </button>
      {open && !isDisabled && (
        <div
          ref={listRef}
          id={listId}
          className={`zy-select-menu${tone === 'dark' ? ' zy-select-menu-dark' : ''}`}
          role="listbox"
          aria-label={ariaLabel}
          style={{ left: pos.left, top: pos.top, width: pos.width }}
        >
          {options.map((o, i) => (
            <button
              key={o.value}
              id={`${listId}-${i}`}
              type="button"
              data-idx={i}
              role="option"
              aria-selected={o.value === value}
              disabled={o.disabled}
              className={`zy-select-item${i === active ? ' active' : ''}${o.value === value ? ' selected' : ''}`}
              title={o.label}
              onMouseDown={(e) => {
                e.preventDefault()
                pick(o)
              }}
              onMouseEnter={() => {
                if (!o.disabled) setActive(i)
              }}
            >
              <span className="zy-select-check" aria-hidden="true">
                {o.value === value && <IconCheck size={16} />}
              </span>
              <span className="zy-select-item-label">{o.label}</span>
            </button>
          ))}
        </div>
      )}
    </div>
  )
}
