// Tests for src/lib/flowBatch.ts + toastTiming.ts (v0.73.72 批4).
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  abbrevPath,
  batchPairKey,
  dragMoveRejectReason,
  settingsDescGoesToHelp,
  transferRouteLabel,
  validateAgentAddress,
} from '../src/lib/flowBatch.ts'
import { toastAutoDismisses, toastDurationMs, toastHoverPauses } from '../src/lib/toastTiming.ts'

test('agent address: valid forms pass', () => {
  for (const ok of ['agent.example.com', 'https://agent.example.com', '192.168.1.10:8080', 'http://127.0.0.1:18080', '[::1]:8080', 'host.local:443/path']) {
    assert.equal(validateAgentAddress(ok), null, ok)
  }
})

test('agent address: invalid forms get human errors', () => {
  for (const bad of ['', '  ', 'ftp://x.com', 'a b.com', 'x.com:99999', 'x.com:abc', 'https://', 'user@x.com', 'x.com?token=1', '..x.com', 'a:b:c']) {
    const err = validateAgentAddress(bad)
    assert.ok(err && err.length > 4, `${JSON.stringify(bad)} -> ${err}`)
    assert.ok(!err.includes('myahs'), 'error must not carry a real domain example')
  }
})

test('drag move: self/descendant/current/vault/read-only rejected in human words', () => {
  const base = { targetName: '目标', targetPath: '/目标', currentPath: '/', vault: false, canMove: true, mountName: '我的盘' }
  assert.equal(dragMoveRejectReason({ ...base, dragged: [{ name: 'a.txt', path: '/a.txt', isDir: false }] }), null)
  assert.match(dragMoveRejectReason({ ...base, vault: true, dragged: [{ name: 'a', path: '/a', isDir: false }] }), /保险库/)
  assert.match(dragMoveRejectReason({ ...base, canMove: false, dragged: [{ name: 'a', path: '/a', isDir: false }] }), /我的盘.*不支持移动/)
  assert.match(
    dragMoveRejectReason({ ...base, targetPath: '/', targetName: '根目录', dragged: [{ name: 'a', path: '/a', isDir: false }] }),
    /已经在/,
  )
  assert.match(
    dragMoveRejectReason({ ...base, targetPath: '/照片/2024', dragged: [{ name: '照片', path: '/照片', isDir: true }] }),
    /子文件夹/,
  )
  assert.match(
    dragMoveRejectReason({ ...base, targetPath: '/照片', dragged: [{ name: '照片', path: '/照片', isDir: true }] }),
    /自己/,
  )
})

test('transfer route: mount names + abbreviated path, no internal ids', () => {
  assert.equal(
    transferRouteLabel({ kind: 'copy', srcMountName: 'Dropbox', dstMountName: 'R2 备份', srcRef: 'a/b/c.txt', dstRef: 'x/y/z/c.txt' }),
    'Dropbox → R2 备份 / …/z/c.txt',
  )
  assert.equal(
    transferRouteLabel({ kind: 'upload', srcMountName: null, dstMountName: 'OneDrive', srcRef: '/tmp/a.png', dstRef: '图床/2027' }),
    '本机 → OneDrive / 图床/2027',
  )
  assert.equal(
    transferRouteLabel({ kind: 'download', srcMountName: '天翼云盘', dstMountName: null, srcRef: '', dstRef: '/tmp' }),
    '天翼云盘 / 根目录 → 本机',
  )
  assert.equal(abbrevPath(''), '根目录')
})

test('batch pair key distinguishes pairs', () => {
  assert.notEqual(batchPairKey('a', 'b'), batchPairKey('a', 'c'))
  assert.equal(batchPairKey('a', 'b'), batchPairKey('a', 'b'))
})

test('settings long desc goes to help, short stays inline', () => {
  assert.equal(settingsDescGoesToHelp('短说明。'), false)
  assert.equal(settingsDescGoesToHelp('这是一段很长的说明文字'.repeat(6)), true)
  assert.equal(settingsDescGoesToHelp(undefined), false)
})

test('toast timing: error auto-dismisses slower than ok, loading never', () => {
  assert.equal(toastAutoDismisses('error'), true)
  assert.equal(toastAutoDismisses('ok'), true)
  assert.equal(toastAutoDismisses('loading'), false)
  assert.equal(toastHoverPauses('error'), true)
  assert.equal(toastHoverPauses('loading'), false)
  assert.ok(toastDurationMs('error') > toastDurationMs('ok'))
})
