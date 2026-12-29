// SPDX-License-Identifier: MIT
// reauthConfig — 重新授权对话框的现有配置防清口径。
//
// 首屏缓存种子不带 proxyRef / publicDomain /
// cloudflareAccountId（sanitizeMount 剥掉），从种子行打开重
// 授权时这三项初始化成空串；后端 UpdateMountCredentials 把
// 空当清除（proxyRef="" 跟随全局、publicDomain="" 关图床、
// cloudflareAccountId="" 关额度监控），保存即无提示清配置。
// 后端没有「未加载、保持不变」的哨兵值，所以前端口径是：
// 打开时拉新鲜盘数据初始化这三项，拉到前禁用保存；拉不到
// 就拦下保存并明说原因、给重试，绝不拿空值去保存。

export type ReauthConfigState = 'not-reauth' | 'loading' | 'ready' | 'failed'

export interface ReauthMountConfig {
  proxyRef: string
  publicDomain: string
  cloudflareAccountId: string
  hasCloudflareToken: boolean
}

export function reauthConfigFromMount(m: {
  proxyRef?: string
  publicDomain?: string
  cloudflareAccountId?: string
  hasCloudflareToken?: boolean
}): ReauthMountConfig {
  return {
    proxyRef: m.proxyRef ?? '',
    publicDomain: m.publicDomain ?? '',
    cloudflareAccountId: m.cloudflareAccountId ?? '',
    hasCloudflareToken: !!m.hasCloudflareToken,
  }
}

export function findReauthMount<T extends { id: string }>(
  mounts: T[] | null | undefined,
  mountId: string,
): T | null {
  return (mounts ?? []).find((m) => m && m.id === mountId) ?? null
}

// reauthSaveBlock：保存/换 Token/扫码这类会用到现有配置的
// 动作在什么状态下必须拦下，返回人话原因（null = 放行）。
// 文案不露内部 id，只说网盘名由调用方拼。
export function reauthSaveBlock(state: ReauthConfigState): string | null {
  switch (state) {
    case 'loading':
      return '正在读取这个网盘现在的设置（代理、公开域名等），读到后再保存，免得把原来的设置清掉。'
    case 'failed':
      return '还没读到这个网盘现在的设置（代理、公开域名等），先点上面的「重新读取」；没读到就保存会把原来的设置清掉，所以先拦下。'
    default:
      return null
  }
}

// reauthMountMissingVerdict：新鲜 listMounts 里找不到重授权
// 盘时，是真被移除还是冷启动还没建完。启动加载未结束（或
// 该盘还在 pending）时缺席不算数：保持 loading，加载结束
// 后自动重读，绝不误报「可能已被移除」把保存永久拦死；
// 加载已结束还找不到，才是真移除。
export function reauthMountMissingVerdict(input: {
  found: boolean
  mountsLoading: boolean
  mountPending: boolean
}): 'ready' | 'waiting' | 'removed' {
  if (input.found) return 'ready'
  if (input.mountsLoading || input.mountPending) return 'waiting'
  return 'removed'
}

// pendingOAuthExchange：授权回调先于现有设置读到时，code
// 不能丢也不能拿假代理去换——先排队，设置读到（ready）后
// 自动续换。纯决策函数供组件与测试共用。
export type OAuthExchangeDecision = 'exchange-now' | 'queue-until-ready'

export function oauthExchangeDecision(state: ReauthConfigState): OAuthExchangeDecision {
  return state === 'loading' || state === 'failed' ? 'queue-until-ready' : 'exchange-now'
}
