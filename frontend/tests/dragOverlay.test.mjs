// Tests for src/lib/dragOverlay.ts: 拖拽遮罩状态机——子元素
// 冒泡计数平衡，原生 drop/选择器完成/失焦等无 DOM drop 的
// 路径必须清遮罩（2026-12-29 真机遮罩卡死）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { dragOverlayIdle, dragOverlayReduce } from '../src/lib/dragOverlay.ts'

const run = (events) => events.reduce(dragOverlayReduce, dragOverlayIdle)

test('enter/leave 计数平衡：穿过子元素不闪、拖出才关', () => {
  assert.deepEqual(run(['enter']), { count: 1, over: true })
  assert.deepEqual(run(['enter', 'enter', 'leave']), { count: 1, over: true })
  assert.deepEqual(run(['enter', 'enter', 'leave', 'leave']), { count: 0, over: false })
  // 多余 leave 不把计数打负
  assert.deepEqual(run(['leave', 'enter']), { count: 1, over: true })
})

test('DOM drop 清遮罩（计数再高也清）', () => {
  assert.deepEqual(run(['enter', 'enter', 'enter', 'drop']), dragOverlayIdle)
})

test('原生 drop 清遮罩：桌面窗口 DOM drop 可能不触发', () => {
  assert.deepEqual(run(['enter', 'enter', 'nativeDrop']), dragOverlayIdle)
})

test('选择器确认/取消、失焦、隐藏、Esc、切盘切页都清遮罩', () => {
  for (const ev of ['pickerDone', 'blur', 'hidden', 'escape', 'navigate']) {
    assert.deepEqual(run(['enter', 'enter', ev]), dragOverlayIdle, ev)
  }
})

test('清完后下一次拖拽从零开始', () => {
  assert.deepEqual(run(['enter', 'enter', 'nativeDrop', 'enter']), { count: 1, over: true })
})
