// Tests for src/lib/quotaRetry.ts （容量探活短重试判定）.
// Run: node --test frontend/tests/quotaRetry.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  QUOTA_RETRY_MAX,
  isTransientQuotaError,
  shouldRetryQuotas,
} from '../src/lib/quotaRetry.ts'

test('账号锁忙与网络问题是暂时性失败', () => {
  assert.equal(isTransientQuotaError('同账号的另一个网盘正在处理，容量稍后再查'), true)
  assert.equal(isTransientQuotaError('容量查询正忙，稍后再查'), true)
  assert.equal(
    isTransientQuotaError('网络问题，容量暂时查不到：请检查网络或代理设置（设置 → 网络）'),
    true,
  )
})

test('授权/权限/不明原因不短重试', () => {
  assert.equal(isTransientQuotaError('授权已过期或被撤销：请重新授权这个网盘'), false)
  assert.equal(
    isTransientQuotaError(
      '容量接口需要 account_info.read 权限：请先在 Dropbox 应用控制台 → Permissions 里勾选 account_info.read 并提交，然后在设置页 → 网盘 → 重新授权这个网盘',
    ),
    false,
  )
  assert.equal(isTransientQuotaError('容量暂时查不到，请稍后再试'), false)
  assert.equal(isTransientQuotaError(undefined), false)
  assert.equal(isTransientQuotaError(''), false)
})

test('有暂时性失败且次数未用完才重试', () => {
  const busy = [{ error: '容量查询正忙，稍后再查' }]
  assert.equal(shouldRetryQuotas(busy, 0), true)
  assert.equal(shouldRetryQuotas(busy, QUOTA_RETRY_MAX - 1), true)
  assert.equal(shouldRetryQuotas(busy, QUOTA_RETRY_MAX), false)
  assert.equal(shouldRetryQuotas([{ error: undefined }, {}], 0), false)
  assert.equal(shouldRetryQuotas([], 0), false)
})
