// 批2 键盘壳纯函数（v0.73.70）：菜单步进跳禁用、网格四向、
// 焦点陷阱回绕、范围选择、输入框判定。
// Run: node --test frontend/tests/keyboard.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  stepIndex,
  stepEnabledIndex,
  gridIndex,
  trapIndex,
  rangeIndices,
  isTypingTarget,
} from '../src/lib/keyboard.ts'

test('stepIndex wraps for menus, clamps when wrap=false', () => {
  assert.equal(stepIndex(0, -1, 3), 2)
  assert.equal(stepIndex(2, 1, 3), 0)
  assert.equal(stepIndex(0, -1, 3, false), 0)
  assert.equal(stepIndex(2, 1, 3, false), 2)
  assert.equal(stepIndex(-1, 1, 3), 0)
  assert.equal(stepIndex(-1, -1, 3), 2)
  assert.equal(stepIndex(0, 1, 0), -1)
})

test('stepEnabledIndex skips disabled menu items', () => {
  const d = [false, true, false, true]
  assert.equal(stepEnabledIndex(0, 1, d), 2)
  assert.equal(stepEnabledIndex(2, 1, d), 0) // wraps past disabled tail
  assert.equal(stepEnabledIndex(0, -1, d), 2)
  assert.equal(stepEnabledIndex(0, 1, [true, true]), -1)
  assert.equal(stepEnabledIndex(-1, 1, d), 0)
})

test('gridIndex four directions with incomplete last row', () => {
  // 3 cols, 7 items: rows [0,1,2][3,4,5][6]
  assert.equal(gridIndex(0, 'ArrowRight', 3, 7), 1)
  assert.equal(gridIndex(2, 'ArrowRight', 3, 7), 3) // Finder linear
  assert.equal(gridIndex(6, 'ArrowRight', 3, 7), 6)
  assert.equal(gridIndex(0, 'ArrowLeft', 3, 7), 0)
  assert.equal(gridIndex(1, 'ArrowDown', 3, 7), 4)
  assert.equal(gridIndex(4, 'ArrowDown', 3, 7), 6) // no cell below col1 -> last
  assert.equal(gridIndex(6, 'ArrowDown', 3, 7), 6) // already last row
  assert.equal(gridIndex(4, 'ArrowUp', 3, 7), 1)
  assert.equal(gridIndex(1, 'ArrowUp', 3, 7), 1)
  assert.equal(gridIndex(4, 'Home', 3, 7), 0)
  assert.equal(gridIndex(4, 'End', 3, 7), 6)
  assert.equal(gridIndex(-1, 'ArrowDown', 3, 7), 0)
})

test('trapIndex wraps both ways and pulls escaped focus back', () => {
  assert.equal(trapIndex(2, false, 3), 0)
  assert.equal(trapIndex(0, true, 3), 2)
  assert.equal(trapIndex(1, false, 3), 2)
  assert.equal(trapIndex(-1, false, 3), 0)
  assert.equal(trapIndex(-1, true, 3), 2)
  assert.equal(trapIndex(0, false, 0), -1)
})

test('rangeIndices inclusive both directions', () => {
  assert.deepEqual(rangeIndices(1, 4), [1, 2, 3, 4])
  assert.deepEqual(rangeIndices(4, 1), [1, 2, 3, 4])
  assert.deepEqual(rangeIndices(2, 2), [2])
  assert.deepEqual(rangeIndices(-1, 2), [2])
})

test('isTypingTarget only for input-like controls', () => {
  assert.equal(isTypingTarget({ tagName: 'INPUT' }), true)
  assert.equal(isTypingTarget({ tagName: 'TEXTAREA' }), true)
  assert.equal(isTypingTarget({ tagName: 'SELECT' }), true)
  assert.equal(isTypingTarget({ tagName: 'DIV', isContentEditable: true }), true)
  assert.equal(isTypingTarget({ tagName: 'BUTTON' }), false)
  assert.equal(isTypingTarget({ tagName: 'INPUT', type: 'checkbox' }), false)
  assert.equal(isTypingTarget({ tagName: 'INPUT', type: 'text' }), true)
  assert.equal(isTypingTarget({ tagName: 'INPUT' }), true)
  assert.equal(isTypingTarget({ tagName: 'DIV' }), false)
  assert.equal(isTypingTarget(null), false)
})
