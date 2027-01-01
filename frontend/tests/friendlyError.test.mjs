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

test('内部前缀中文句不透传黑话：额度走专用文案', () => {
  // 审计原例：天翼额度句带 cloud189: 前缀与
  // : storage: non-retryable 尾巴，曾原样上屏。
  const quota = 'cloud189: 今日上传额度已用完，明天再试: storage: non-retryable'
  assert.equal(friendlyErrorOrNull(quota), '今日上传额度已用完，明天再试或换账号/会员。')
  assert.equal(friendlyError(new Error(quota)), '今日上传额度已用完，明天再试或换账号/会员。')
  assert.doesNotMatch(friendlyError(new Error(quota)), /cloud189|storage|non-retryable/)
  // 前缀链叠加 + 尾巴变体同样剥净走专用。
  assert.equal(
    friendlyErrorOrNull('app: transfer: cloud189: 每日上传额度已用完 (non-retryable)'),
    '今日上传额度已用完，明天再试或换账号/会员。',
  )
})

test('agentrun/netproxy/drime 等内部前缀中文句剥净后才透传，剥不净不透传', () => {
  for (const [raw, human] of [
    ['agentrun: 同步任务已取消，文件保留', '同步任务已取消，文件保留'],
    ['netproxy: 代理连接失败，请检查代理设置', '代理连接失败，请检查代理设置'],
    ['drime: 工作区列表没拉到，请重试', '工作区列表没拉到，请重试'],
    ['agentapi: Agent 没响应，请确认它在运行', 'Agent 没响应，请确认它在运行'],
    ['cache: 本地缓存已清理完毕', '本地缓存已清理完毕'],
  ]) {
    assert.equal(friendlyErrorOrNull(raw), human, raw)
    assert.doesNotMatch(friendlyError(new Error(raw)), /agentrun|netproxy|drime|agentapi|cache:/, raw)
  }
  // 尾部黑话剥掉后透传人话部分。
  assert.equal(
    friendlyErrorOrNull('删除源文件失败，源文件还在: storage: non-retryable'),
    '删除源文件失败，源文件还在',
  )
  // 剥不净：未知内部前缀 / 英文错误短语 / 内部 ID 残留
  // 一律不通用透传（null，调用方显示通用句）。
  for (const dirty of [
    'somepkg: 上传失败了 operation error',
    '上传失败了，原因 unknown error occurred',
    '同步失败 drive_id=b!AbCdEfGhIjKlMnOp',
    '同步失败 550e8400-e29b-41d4-a716-446655440000',
    '上传失败：空间已满 retryable',
  ]) {
    const out = friendlyErrorOrNull(dirty)
    assert.ok(
      out === null || !/somepkg|operation error|unknown error|drive_id|550e8400|retryable/.test(out),
      `${dirty} -> ${out}`,
    )
  }
  // friendlyError 原始 fallback 也不露内部前缀/尾巴。
  for (const raw of [
    'agentrun: something broke: storage: non-retryable',
    'netproxy: dial failed (non-retryable)',
    'unknownpkg: 内部出错了',
  ]) {
    assert.doesNotMatch(friendlyError(new Error(raw)), /agentrun|netproxy|unknownpkg|storage:|non-retryable/, raw)
  }
})

test('专用翻译优先于通用透传：会话/扫码/GPG/重启中断/授权过期', () => {
  assert.equal(friendlyErrorOrNull('cloud189: 会话已过期，请重新扫码登录'), '会话已过期，请重新扫码登录。')
  assert.equal(friendlyErrorOrNull('扫码已过期，请重新获取二维码'), '扫码已过期，请重新获取二维码。')
  assert.equal(friendlyErrorOrNull('gpg: 私钥密码不对'), '私钥密码不对，请重新输入。')
  assert.equal(
    friendlyErrorOrNull('同步因程序重启中断，已传完的文件保留'),
    '同步因程序重启中断，已传完的文件保留',
  )
  // 授权过期人话仍透传（白名单），带内部前缀剥净透传。
  assert.equal(
    friendlyErrorOrNull('上传失败：授权已过期或无效，请重新授权后再试'),
    '上传失败：授权已过期或无效，请重新授权后再试',
  )
  assert.equal(
    friendlyErrorOrNull('storage: 「zk-dropbox」的授权已过期，请重新授权'),
    '「zk-dropbox」的授权已过期，请重新授权',
  )
  // 令牌不对不被 401 专用分支改写成授权过期。
  assert.equal(
    friendlyErrorOrNull('Agent「家里」拒绝了请求：令牌不对，去设置里核对'),
    'Agent「家里」拒绝了请求：令牌不对，去设置里核对',
  )
})

test('点号形态内部前缀剥净：storage: provider.Op: 中文句不上屏黑话', () => {
  // ProviderError 实际形态（2027-01-01 审计）：剥掉
  // storage: 后剩 cloud189.Upload: 曾原样上屏。
  const quota = 'storage: cloud189.Upload: 今日上传额度已用完，明天再试: storage: non-retryable'
  assert.equal(friendlyErrorOrNull(quota), '今日上传额度已用完，明天再试或换账号/会员。')
  assert.doesNotMatch(friendlyError(new Error(quota)), /cloud189|storage|Upload|non-retryable/)
  // 点号形态 + 中文人话：剥净后透传人话。
  assert.equal(
    friendlyErrorOrNull('storage: onedrive.Upload: 上传失败：网盘空间已满，请清理后再试'),
    '上传失败：网盘空间已满，请清理后再试',
  )
  // 未知包名点号形态同样剥。
  assert.doesNotMatch(
    friendlyError(new Error('somepkg.Upload: 上传失败了')),
    /somepkg|Upload:/,
  )
})

test('Drime 令牌错不整串上屏，MEGA 会话文案不被改写成扫码', () => {
  const drime = 'storage: drime.ListWorkspaces: drime api 401: 令牌不对或已失效，请检查粘贴的个人访问令牌（Unauthorized: token is invalid）'
  assert.equal(friendlyErrorOrNull(drime), '令牌不对或已失效，请检查粘贴的个人访问令牌。')
  assert.doesNotMatch(friendlyError(new Error(drime)), /drime|401|Unauthorized|token is invalid/)
  // 非天翼会话过期：正确动作是重新填写凭证，不是扫码。
  assert.equal(
    friendlyErrorOrNull('app: 保存的会话已过期，请重新填写凭证后再保存'),
    '保存的会话已过期，请重新填写凭证后再保存。',
  )
  // 天翼仍是扫码。
  assert.equal(
    friendlyErrorOrNull('storage: cloud189.List: 会话已过期，请重新扫码登录'),
    '会话已过期，请重新扫码登录。',
  )
})

test('天翼三段点号链剥净：cloud189.cloud189.batch 不剩 batch 上屏', () => {
  // ProviderError{Provider: cloud189, Op: cloud189.batch}
  // 拼出的实际形态，内层还带 cloud189: 前缀。
  const batch = 'storage: cloud189.cloud189.batch: cloud189: 批量任务完成，但 2 项失败'
  assert.equal(friendlyErrorOrNull(batch), '批量任务完成，但 2 项失败')
  assert.doesNotMatch(friendlyError(new Error(batch)), /cloud189|storage|batch/)
  const quota = 'storage: cloud189.cloud189.batch: 今日上传额度已用完，明天再试: storage: non-retryable'
  assert.equal(friendlyErrorOrNull(quota), '今日上传额度已用完，明天再试或换账号/会员。')
  assert.doesNotMatch(friendlyError(new Error(quota)), /cloud189|storage|batch|non-retryable/)
})
