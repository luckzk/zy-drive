// SPDX-License-Identifier: MIT
// keyboard — 批2 键盘壳的纯函数（v0.73.70）：菜单/列表/网格的
// 方向键落点、焦点陷阱回绕、范围选择。DOM 操作留在组件里，
// 这里只算下标，方便 node --test 直接断言。

/** 上下键在 count 项里移动（菜单/列表用），wrap 时首尾回绕。 */
export function stepIndex(current: number, dir: 1 | -1, count: number, wrap = true): number {
  if (count <= 0) return -1
  if (current < 0) return dir > 0 ? 0 : count - 1
  const next = current + dir
  if (next < 0) return wrap ? count - 1 : 0
  if (next >= count) return wrap ? 0 : count - 1
  return next
}

/** 跳过 disabled 项的上下移动（菜单项有灰掉的）。全禁用返回 -1。 */
export function stepEnabledIndex(
  current: number,
  dir: 1 | -1,
  disabled: readonly boolean[],
  wrap = true,
): number {
  const count = disabled.length
  if (count === 0 || disabled.every(Boolean)) return -1
  let idx = current
  for (let i = 0; i < count; i++) {
    idx = stepIndex(idx, dir, count, wrap)
    if (idx < 0) return -1
    if (!disabled[idx]) return idx
    if (!wrap && (idx === 0 || idx === count - 1)) return current >= 0 && !disabled[current] ? current : -1
  }
  return -1
}

/** 网格四向移动：左右 ±1（不跨行回绕到上一行尾？Finder 是
 *  线性走，行尾右键进下一行首，这里照 Finder），上下 ±cols，
 *  越界停在原地（不跳到不完整末行的错位格）。 */
export function gridIndex(current: number, key: string, cols: number, count: number): number {
  if (count <= 0) return -1
  if (current < 0) return 0
  const c = Math.max(1, cols)
  switch (key) {
    case 'ArrowRight':
      return Math.min(current + 1, count - 1)
    case 'ArrowLeft':
      return Math.max(current - 1, 0)
    case 'ArrowDown': {
      const next = current + c
      if (next < count) return next
      // 末行不完整：落到末行最后一格（同列下方没有格时
      // Finder 落到最后一项），已在末行则不动。
      const lastRowStart = Math.floor((count - 1) / c) * c
      return current < lastRowStart ? count - 1 : current
    }
    case 'ArrowUp': {
      const next = current - c
      return next >= 0 ? next : current
    }
    case 'Home':
      return 0
    case 'End':
      return count - 1
    default:
      return current
  }
}

/** 焦点陷阱：Tab/Shift+Tab 时下一个该聚焦的下标。
 *  current=-1（焦点在陷阱外）时 Tab 进首个、Shift+Tab 进末个。 */
export function trapIndex(current: number, shift: boolean, count: number): number {
  if (count <= 0) return -1
  if (current < 0) return shift ? count - 1 : 0
  if (shift) return current === 0 ? count - 1 : current - 1
  return current === count - 1 ? 0 : current + 1
}

/** Shift 点选/方向键扩选的范围下标（含两端）。 */
export function rangeIndices(anchor: number, target: number): number[] {
  if (anchor < 0 || target < 0) return target >= 0 ? [target] : []
  const [lo, hi] = anchor <= target ? [anchor, target] : [target, anchor]
  const out: number[] = []
  for (let i = lo; i <= hi; i++) out.push(i)
  return out
}

/** 按键目标是不是输入类控件——是则全局快捷键不劫持
 *  （Delete/⌘A/方向键等归输入框自己）。只看结构字段，
 *  纯函数可测；组件传 e.target。 */
export function isTypingTarget(t: unknown): boolean {
  if (!t || typeof t !== 'object') return false
  const el = t as { tagName?: string; type?: string; isContentEditable?: boolean }
  if (el.isContentEditable) return true
  const tag = (el.tagName ?? '').toUpperCase()
  if (tag === 'TEXTAREA' || tag === 'SELECT') return true
  if (tag === 'INPUT') {
    // 勾选框/单选/按钮不是打字控件：焦点在行勾选框上时
    // Delete/⌘A 照样该作用于文件列表。
    const type = (el.type ?? 'text').toLowerCase()
    return !['checkbox', 'radio', 'button', 'submit', 'reset', 'file', 'range', 'color'].includes(type)
  }
  return false
}
