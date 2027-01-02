// SPDX-License-Identifier: MIT
// Dialog — 全站模态弹窗的统一外壳（v0.73.70 批2 键盘壳）。
// 迁移前每个弹窗自己写 .dialog-backdrop + onClick，键盘行为
// 各缺各的：多数没有 Esc、没有焦点陷阱、关掉不回焦。壳只管
// 键盘与无障碍语义，不改各弹窗的业务与视觉形态：backdrop
// 仍是 .dialog-backdrop（closing 动画照旧），子元素仍是各
// 弹窗自己的 .dialog 卡片（玻璃/圆角不动），壳给它补
// role=dialog / aria-modal / aria-label（已有则不覆盖，
// alertdialog 保留）。
//
// 行为：
// - Esc 关闭（busy 时不关：操作在后台继续而人不知是最坏的）；
//   弹窗里开着菜单/下拉（role=menu/listbox）时 Esc 先关菜单，
//   不连带关弹窗。
// - Tab 焦点陷阱：只在弹窗内循环，焦点逃出去（点背景后
//   body 聚焦等）也会被拉回来。
// - 初始焦点：已有 autoFocus 的不抢；否则第一个输入框，
//   再否则第一个非危险按钮（删除确认先落在「取消」上），
//   都没有就落在卡片本身。
// - 关闭回焦：卸载时把焦点还给打开弹窗前的元素（触发
//   按钮/行），它已不在文档里就不硬抢。
// - 背景点关闭：busy 时不关；点卡片内部不关（不再靠每个
//   弹窗自己 stopPropagation，旧的 stopPropagation 留着也
//   无害）。
// - 草稿护（v0.73.72 批4）：dirty=true 时 Esc/背景点不直接
//   关，先弹「放弃未保存的修改？」确认（继续编辑/放弃修改）；
//   确认开着时 Esc 只关确认。busy 优先于 dirty。显式取消/X
//   按钮要走同一道护：children 写成函数即可拿到受控关闭
//   requestClose（busy 不关、dirty 先确认、无内容直接关），
//   不要再直连 onClose 绕过——误点取消与误点背景一样丢草稿
//   （同步编辑器批4 已是这个口径）。保存成功等「真关闭」
//   仍直连 onClose，不走受控关闭。
// - 嵌套弹窗（添加网盘里的工作区挪移确认等）：栈顶才响应
//   Esc/Tab，下层不跟上层抢。
import {
  useEffect,
  useRef,
  useState,
  type MouseEvent as ReactMouseEvent,
  type ReactNode,
} from 'react'
import { trapIndex } from '../lib/keyboard'

const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]), textarea:not([disabled]), ' +
  'select:not([disabled]), [tabindex]:not([tabindex="-1"])'

// 弹窗栈：只有栈顶响应 Esc/Tab。id 用自增数，卸载出栈。
let nextId = 1
const stack: number[] = []

// 弹窗外最后聚焦的元素：菜单里选一项打开弹窗时，菜单项
// 先卸载、焦点落 body，弹窗挂载时已找不到触发元素——靠
// 这个记录回焦到菜单的触发按钮。菜单/下拉/弹窗内部的
// 焦点不记录（它们都是临时层）。
let lastOutsideFocus: HTMLElement | null = null
if (typeof document !== 'undefined') {
  document.addEventListener('focusin', (e) => {
    const el = e.target as HTMLElement | null
    if (!el || el === document.body) return
    if (el.closest('.dialog-backdrop, [role="menu"], [role="listbox"], .preview-overlay')) return
    lastOutsideFocus = el
  })
}

function focusablesIn(root: HTMLElement): HTMLElement[] {
  return [...root.querySelectorAll<HTMLElement>(FOCUSABLE)].filter(
    (el) => el.offsetParent !== null || el === document.activeElement,
  )
}

export default function Dialog({
  closing,
  onClose,
  busy,
  dirty,
  dirtyMessage,
  dirtyContinueLabel,
  dirtyDiscardLabel,
  label,
  children,
}: {
  closing?: boolean
  onClose: () => void
  /** 操作进行中：Esc 与背景点都不关，避免后台继续而人不知。 */
  busy?: boolean
  /** 有未保存草稿：Esc/背景点先确认丢弃，不直接关。 */
  dirty?: boolean
  dirtyMessage?: string
  /** 确认框按钮文案覆盖（默认 继续编辑/放弃修改）；外部流程
   *  进行中这类场景换成人话，如 继续等待授权/放弃这次授权。 */
  dirtyContinueLabel?: string
  dirtyDiscardLabel?: string
  /** aria-label；不传则取卡片里第一个 h1 的文字。 */
  label?: string
  /** 普通节点，或函数：参数是受控关闭（busy 不关、dirty 先
   *  确认），取消/X 按钮用它与 Esc/背景走同一道草稿护。 */
  children: ReactNode | ((requestClose: () => void) => ReactNode)
}) {
  const [confirmDiscard, setConfirmDiscard] = useState(false)
  const confirmRef = useRef(false)
  confirmRef.current = confirmDiscard
  const backdropRef = useRef<HTMLDivElement | null>(null)
  const idRef = useRef(0)
  if (idRef.current === 0) idRef.current = nextId++
  // onClose/busy 每次渲染都可能是新闭包，事件处理读 ref
  // 里的最新值，监听只挂一次。
  const stateRef = useRef({ onClose, busy, dirty })
  stateRef.current = { onClose, busy, dirty }
  // 确认框打开前弹窗内的焦点（多半是取消按钮/输入框）：
  // 点「继续编辑」后还回去，不让焦点掉到 body。
  const confirmTriggerRef = useRef<HTMLElement | null>(null)
  const closeConfirm = () => {
    setConfirmDiscard(false)
    const trigger = confirmTriggerRef.current
    confirmTriggerRef.current = null
    if (trigger && document.contains(trigger)) {
      // 等确认框卸载后再聚焦，否则 autoFocus 的余波会抢走。
      window.setTimeout(() => {
        if (document.contains(trigger)) trigger.focus()
      }, 0)
    }
  }
  const closeConfirmRef = useRef(closeConfirm)
  closeConfirmRef.current = closeConfirm
  // Esc/背景点/取消按钮的统一关闭请求：busy 不关；dirty 先确认。
  const requestClose = () => {
    if (stateRef.current.busy) return
    if (stateRef.current.dirty) {
      const active = document.activeElement as HTMLElement | null
      confirmTriggerRef.current =
        active && active !== document.body && backdropRef.current?.contains(active) ? active : null
      setConfirmDiscard(true)
      return
    }
    stateRef.current.onClose()
  }
  const requestCloseRef = useRef(requestClose)
  requestCloseRef.current = requestClose

  useEffect(() => {
    const id = idRef.current
    const nested = stack.length > 0
    stack.push(id)
    const backdrop = backdropRef.current
    const active = document.activeElement as HTMLElement | null
    // 嵌套弹窗回焦到外层弹窗里打开它的元素；顶层弹窗的
    // 触发元素可能是刚卸载的菜单项（焦点已落 body），
    // 这时用弹窗外最后焦点记录。
    // autoFocus 在 commit 阶段就把焦点放进弹窗了，effect
    // 里看到的 active 可能已是弹窗内输入框——那不是触发
    // 元素。active 在自己 backdrop 内（或菜单/下拉里、或
    // body）时用弹窗外记录；在外层弹窗里时用 active。
    const activeBackdrop = active?.closest('.dialog-backdrop')
    const trigger =
      active &&
      active !== document.body &&
      activeBackdrop !== backdrop &&
      (nested ? !!activeBackdrop : !active.closest('[role="menu"], [role="listbox"]'))
        ? active
        : lastOutsideFocus
    // 给卡片补语义（不覆盖已有的 role/aria-label）。
    const panel = backdrop?.firstElementChild as HTMLElement | null
    if (panel) {
      if (!panel.getAttribute('role')) panel.setAttribute('role', 'dialog')
      panel.setAttribute('aria-modal', 'true')
      if (!panel.getAttribute('aria-label')) {
        const text = label ?? panel.querySelector('h1')?.textContent?.trim()
        if (text) panel.setAttribute('aria-label', text)
      }
      if (!panel.hasAttribute('tabindex')) panel.setAttribute('tabindex', '-1')
    }
    // 初始焦点：autoFocus 已把焦点放进来了就不抢。
    if (backdrop && !backdrop.contains(document.activeElement)) {
      const items = focusablesIn(backdrop)
      const target =
        backdrop.querySelector<HTMLElement>('[data-autofocus]') ??
        items.find((el) => el.tagName === 'INPUT' || el.tagName === 'TEXTAREA') ??
        items.find((el) => !el.classList.contains('btn-danger')) ??
        panel
      target?.focus()
    }
    const isTop = () => stack[stack.length - 1] === id
    const onKey = (e: KeyboardEvent) => {
      if (!isTop() || e.defaultPrevented) return
      const root = backdropRef.current
      if (!root) return
      if (e.key === 'Escape') {
        // 弹窗里开着菜单/下拉：Esc 归菜单（它自己的处理
        // 在同一轮冒泡里关掉自己），弹窗不连带关。
        // 只让行弹层菜单/下拉；双栏文件夹列表也是 role=listbox
        // 但常驻 DOM，不能让它吞掉 Esc（批4 草稿护实测暴露）。
        // 菜单可能 portal 到 body（面包屑「…」菜单）：不在
        // 弹窗 DOM 里也要先关菜单——它是最上层，Esc 顺序
        // 不能反（74 审计：菜单 z 高于弹窗时 Esc 先关了弹窗）。
        if (document.querySelector('[role="menu"], .combo-list, .zy-select-menu')) return
        e.preventDefault()
        e.stopPropagation()
        // 丢弃确认开着时 Esc 只关确认，回到编辑。
        if (confirmRef.current) {
          closeConfirmRef.current()
          return
        }
        requestCloseRef.current()
        return
      }
      if (e.key === 'Tab') {
        // 丢弃确认开着时只在确认框内循环，不让 Tab 走到
        // 被它盖住的表单里。
        const confirmEl = confirmRef.current
          ? root.querySelector<HTMLElement>('.dialog-discard-confirm')
          : null
        const items = focusablesIn(confirmEl ?? root)
        if (items.length === 0) {
          e.preventDefault()
          panel?.focus()
          return
        }
        const current = items.indexOf(document.activeElement as HTMLElement)
        const next = trapIndex(current, e.shiftKey, items.length)
        // 焦点在陷阱内且不是首尾：放行浏览器默认 Tab，
        // 顺序与视觉一致；只在回绕/逃逸时接管。
        const wraps = current === -1 || (e.shiftKey ? current === 0 : current === items.length - 1)
        if (wraps) {
          e.preventDefault()
          items[next]?.focus()
        }
      }
    }
    // 捕获阶段：比页面级快捷键（文件页 Delete/Esc 清选中
    // 等）先到，弹窗开着时按键只归弹窗；菜单的 Esc 在
    // 上面已让行。ZySelect 的 Esc 在触发器 onKeyDown 里
    // stopPropagation，但那是冒泡阶段、晚于这里——所以
    // 上面查 listbox 让行是必须的。
    document.addEventListener('keydown', onKey, true)
    return () => {
      document.removeEventListener('keydown', onKey, true)
      const i = stack.indexOf(id)
      if (i >= 0) stack.splice(i, 1)
      // 关闭回焦触发元素；它已被删（列表刷新等）就不抢。
      if (trigger && trigger !== document.body && document.contains(trigger)) {
        trigger.focus()
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const onBackdropClick = (e: ReactMouseEvent<HTMLDivElement>) => {
    if (e.target !== e.currentTarget) return
    requestClose()
  }

  return (
    <div
      ref={backdropRef}
      className={`dialog-backdrop${closing ? ' closing' : ''}`}
      onClick={onBackdropClick}
    >
      {typeof children === 'function' ? children(requestClose) : children}
      {confirmDiscard && (
        <div className="dialog-discard-confirm" role="alertdialog" aria-modal="true" aria-label="放弃未保存的修改？">
          <div className="dialog dialog-discard-card">
            <h1>放弃未保存的修改？</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              {dirtyMessage ?? '这个弹窗里有还没保存的修改，关掉就会丢掉。'}
            </p>
            <div className="dialog-actions">
              <button type="button" className="btn" autoFocus onClick={closeConfirm}>
                {dirtyContinueLabel ?? '继续编辑'}
              </button>
              <button
                type="button"
                className="btn-danger"
                onClick={() => {
                  // 确认框开着时 busy 可能刚变 true（OAuth
                  // 授权恰好回来开始换 Token）：执行放弃前
                  // 复查，busy 就只关确认框回到等待，绝不
                  // 关窗丢单次 code（74 审计）。
                  if (stateRef.current.busy) {
                    closeConfirm()
                    return
                  }
                  setConfirmDiscard(false)
                  confirmTriggerRef.current = null
                  onClose()
                }}
              >
                {dirtyDiscardLabel ?? '放弃修改'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
