// Regression tests for src/lib/friendlyError.ts: an interrupted
// request ("Load failed" after a long synchronous download)
// must not be reported as "not connected to the desktop
// backend" (2026-12-26 user report).
// Run: node --test frontend/tests/friendlyError.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { friendlyError } from '../src/lib/friendlyError.ts'

test('Load failed is an interrupted request, not a missing backend', () => {
  const msg = friendlyError(new Error('Load failed'))
  assert.match(msg, /请求中断/)
  assert.doesNotMatch(msg, /未能连接到桌面后端/)
  assert.match(friendlyError(new Error('Failed to fetch')), /请求中断/)
  assert.match(friendlyError(new Error('NetworkError when attempting to fetch resource')), /请求中断/)
})

test('missing shell bridge still says open the desktop window', () => {
  const msg = friendlyError(new Error('桌面壳桥未注入：请在 ZyDrive 桌面窗口中打开。'))
  assert.match(msg, /未能连接到桌面后端/)
})
