// Regression tests for src/lib/friendlyError.ts: an interrupted
// request ("Load failed" after a long synchronous download)
// must not be reported as "not connected to the desktop
// backend" (2026-12-26 user report).
// Run: node --test frontend/tests/friendlyError.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { friendlyError, friendlyErrorOrNull } from '../src/lib/friendlyError.ts'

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


test('后端已翻译的人话原因透传，不被二次过滤吞掉', () => {
  // humanCloudError 的原样输出（传输队列行显示的就是它）：
  // 旧逻辑只认英文信号，这三句全落 null，行里只剩「失败」。
  for (const human of [
    '上传失败：授权已过期或无效，请重新授权后再试',
    '下载失败：对方限流了，请等一会儿再试，不要频繁重试——限流后可能封一段时间，越试越久',
    '上传失败：网盘空间已满，请清理后再试（回收站也占空间）',
    '下载失败：没有权限，请检查账号授权范围是否包含读取文件',
    '上传失败：本地磁盘空间不足，请清理后再试',
    '下载失败：网络不通，请检查网络或代理设置后再试',
    '上传失败，请重试',
  ]) {
    assert.equal(friendlyErrorOrNull(human), human, human)
    assert.equal(friendlyError(new Error(`app: ${human}`)), human, human)
  }
})

test('原始英文/内部 ID 仍不露：人话短语带原始尾巴也不透传', () => {
  // 纯原始错误：无翻译给 null（调用方显示通用句），不糊屏。
  assert.equal(friendlyErrorOrNull('storage: onedrive.Upload: operation error'), null)
  // 人话短语 + 原始尾巴（状态码/内部 ID）：绝不原样透传。
  for (const dirty of [
    '上传失败：网盘空间已满 StatusCode: 507 quotaLimitReached',
    '下载失败：授权已过期 unauthorized invalid_token',
    '上传失败：对方限流了 https://graph.microsoft.com/v1.0/me/drive',
  ]) {
    const out = friendlyErrorOrNull(dirty)
    assert.ok(out === null || !/StatusCode|unauthorized|invalid_token|https?:\/\//.test(out), dirty)
  }
  // 内部 mount ID 被洗掉，不上屏。
  const scrubbed = friendlyErrorOrNull('mnt-abc123 的授权已过期，请重新授权')
  assert.ok(scrubbed && !scrubbed.includes('mnt-abc123'), scrubbed)
})

test('删源失败/GPG 人话透传，不只剩「失败」', () => {
  // 跨云移动已复制成功、删源失败：吞掉这句会误判没传。
  for (const human of [
    '已复制到目标，但删除源文件失败（源文件还在），请稍后重试',
    '文件损坏或不是 GPG 文件',
    '这个文件没有加密，不需要解密',
    '没有对应的私钥，或这把私钥解不开这个文件',
    '没有对应的私钥，请先导入',
    '密码不对，请重试',
    '这个文件是密码加密的，请输入解密密码',
    '写入解密文件失败',
  ]) {
    assert.equal(friendlyErrorOrNull(human), human, human)
    assert.equal(friendlyError(new Error(`app: ${human}`)), human, human)
  }
  // 中文句带原始英文尾巴仍不透传。
  const dirty = friendlyErrorOrNull('删除源文件失败 operation error AccessDenied')
  assert.ok(dirty === null || !/operation error|AccessDenied/.test(dirty), dirty)
})
