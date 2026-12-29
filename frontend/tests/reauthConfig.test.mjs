// Tests for src/lib/reauthConfig.ts: 种子行重授权不许无提示
// 清掉代理/公开域名/Cloudflare 账号——新鲜数据到前拦保存，
// 拉不到也拦（后端空值即清除、无保持哨兵）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  findReauthMount,
  reauthConfigFromMount,
  reauthSaveBlock,
  reauthMountMissingVerdict,
  oauthExchangeDecision,
} from '../src/lib/reauthConfig.ts'

test('reauthConfigFromMount: 三项原样带出，缺字段才为空', () => {
  assert.deepEqual(
    reauthConfigFromMount({
      proxyRef: 'proxy-1',
      publicDomain: 'img.example.com',
      cloudflareAccountId: 'cf-acct',
      hasCloudflareToken: true,
    }),
    {
      proxyRef: 'proxy-1',
      publicDomain: 'img.example.com',
      cloudflareAccountId: 'cf-acct',
      hasCloudflareToken: true,
    },
  )
  assert.deepEqual(reauthConfigFromMount({}), {
    proxyRef: '',
    publicDomain: '',
    cloudflareAccountId: '',
    hasCloudflareToken: false,
  })
})

test('findReauthMount: 按 id 找新鲜盘，找不到返回 null（不拿种子冒充）', () => {
  const mounts = [{ id: 'a' }, { id: 'b' }]
  assert.equal(findReauthMount(mounts, 'b').id, 'b')
  assert.equal(findReauthMount(mounts, 'gone'), null)
  assert.equal(findReauthMount(null, 'a'), null)
})

test('reauthSaveBlock: 加载中/拉不到拦保存并说清，ready/非重授权放行', () => {
  assert.match(reauthSaveBlock('loading'), /正在读取/)
  assert.match(reauthSaveBlock('failed'), /重新读取/)
  assert.match(reauthSaveBlock('failed'), /清掉/)
  assert.equal(reauthSaveBlock('ready'), null)
  assert.equal(reauthSaveBlock('not-reauth'), null)
})

test('reauthMountMissingVerdict: 冷启动缺席是 waiting 不误报移除', () => {
  assert.equal(reauthMountMissingVerdict({ found: true, mountsLoading: true, mountPending: true }), 'ready')
  assert.equal(reauthMountMissingVerdict({ found: false, mountsLoading: true, mountPending: false }), 'waiting')
  assert.equal(reauthMountMissingVerdict({ found: false, mountsLoading: false, mountPending: true }), 'waiting')
  assert.equal(reauthMountMissingVerdict({ found: false, mountsLoading: false, mountPending: false }), 'removed')
})

test('oauthExchangeDecision: 设置未读到时回调排队自动续，读到后立即换', () => {
  assert.equal(oauthExchangeDecision('loading'), 'queue-until-ready')
  assert.equal(oauthExchangeDecision('failed'), 'queue-until-ready')
  assert.equal(oauthExchangeDecision('ready'), 'exchange-now')
  assert.equal(oauthExchangeDecision('not-reauth'), 'exchange-now')
})
