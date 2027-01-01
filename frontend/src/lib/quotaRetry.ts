// SPDX-License-Identifier: MIT
// quotaRetry — 容量探活的短重试判定（v0.73.67）。
//
// 启动时配额探活与网盘构建同跑：构建占着同账号锁、代理还没
// 就绪时，Dropbox / Drime 这类要走网络的盘会整批探失败，侧
// 栏只剩「容量暂不可用」，要等 5 分钟定时刷新才恢复（S3/R2
// 不限量不走网络，所以看起来只有它们正常）。这类失败是暂
// 时的：账号锁忙（「稍后再查」）或网络问题，短间隔重试一两
// 次就能接上真实容量。
//
// 不重试的：授权过期 / 缺权限（重试只会再失败，要用户重新授
// 权）、原因不明的通用失败（可能是对方限流，如 Drime 429，
// 不加压，交给 5 分钟定时刷新与手动刷新）。

export const QUOTA_RETRY_DELAY_MS = 30_000
export const QUOTA_RETRY_MAX = 2

// isTransientQuotaError 只认后端 friendlyQuotaError / 锁等待
// 的两类暂时性文案（internal/app/quotas.go）。
export function isTransientQuotaError(error: string | undefined): boolean {
  if (!error) return false
  if (error.includes('授权') || error.includes('权限') || error.includes('account_info')) return false
  return error.includes('稍后再查') || error.includes('网络问题')
}

// shouldRetryQuotas：一轮探活结果里有暂时性失败、且本轮短重
// 试还没用完，才排下一次。attempts 是已经排过的短重试次数。
export function shouldRetryQuotas(
  quotas: readonly { error?: string }[],
  attempts: number,
): boolean {
  if (attempts >= QUOTA_RETRY_MAX) return false
  return quotas.some((q) => isTransientQuotaError(q.error))
}
