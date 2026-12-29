// SPDX-License-Identifier: MIT
// mountList — 全站网盘列表的 stale-while-revalidate 口径。
//
// App 的 mounts 以首屏缓存为种子（lib/firstScreenCache.ts），
// 侧栏/选盘/画廊/图床等都吃同一份；但设置页此前自拉一份
// listMounts、挂载页只认 getFPStatus，冷启动打开就是骨架或
// 假空态，刷新失败还会把已有列表整页换成错误框。这一层把
// 「有旧列表就先显示、后台刷新原地纠正、失败保留并标注」
// 收成纯函数，各界面共用同一判断，不再各写一套。
import type { FPDomainStatus, Mount } from '../mygo'

// 列表呈现状态：
// - skeleton：真没数据且在加载（首次启动无缓存）才骨架；
// - error：真没数据且刷新失败才整页错误；
// - list：有旧列表就显示，loading/error 只作行上标注
//   （updating / staleError），绝不把列表藏起来；
// - empty：确认加载完且确实没有盘，才是空态。
export interface MountListView {
  kind: 'skeleton' | 'error' | 'list' | 'empty'
  updating: boolean
  staleError: boolean
}

export function mountListView(count: number, loading: boolean, error: string | null): MountListView {
  if (count > 0) return { kind: 'list', updating: loading, staleError: !!error }
  if (loading) return { kind: 'skeleton', updating: true, staleError: false }
  if (error) return { kind: 'error', updating: false, staleError: false }
  return { kind: 'empty', updating: false, staleError: false }
}

// fpSeedRows 从已知网盘列表（首屏缓存/App 同一份）播种挂载
// 页行：只列支持 File Provider 的盘，开关位置读缓存的
// fpEnabled（上次确认值），状态一律 loading——真实状态还没
// 读到，开关禁用标注「加载中…」，不许假显示已开启/未开启
// 的结论（shortState 对 loading 只说加载中）。
export function fpSeedRows(mounts: Mount[]): FPDomainStatus[] {
  return mounts
    .filter((m) => m.caps?.supportsFileProvider)
    .map((m) => ({
      mountId: m.id,
      displayName: m.displayName,
      provider: m.provider,
      endpointHost: m.endpointHost,
      supported: true,
      enabled: !!m.fpEnabled,
      state: 'loading',
      stateText: '正在读取挂载状态…',
      proEntitled: false,
      cacheDirs: 0,
      cacheItems: 0,
      cacheBytes: 0,
      cachePendingDirs: 0,
      cacheComplete: false,
      cacheUncachedDirs: 0,
      cacheRefreshDirs: 0,
      cacheRound: 0,
      cacheRoundActive: false,
      cacheRoundDone: 0,
      cacheRoundTotal: 0,
      cacheCalibrating: false,
      feedCursorOk: false,
      localCopiesExist: false,
    }))
}

// mergeFPRows 把 getFPStatus 结果与种子行合并：
// - status 为 null（还没读到/读取失败且无旧结果）：全用种子
//   行，列表第一帧列全，不闪假空态；
// - status 有值：以它为准，但种子里有、结果里缺的可挂载盘
//   （启动中途后端还没建完）补 loading 行追加，不许只显示
//   一部分。
// - pruneToMounts：调用方确认 mounts 是完整集（启动加载已
//   结束、App 列表已纠正）时，结果里不在 mounts 里的行是已
//   删的盘，必须剔除——否则删盘后挂载节留一行已删盘，开关
//   还能点。启动中途 mounts 可能只是部分集，此时不剔除，
//   免得把还没建完的盘误藏。
export function mergeFPRows(
  mounts: Mount[],
  status: FPDomainStatus[] | null,
  pruneToMounts = false,
): FPDomainStatus[] {
  const seed = fpSeedRows(mounts)
  if (!status) return seed
  const base = pruneToMounts
    ? status.filter((e) => mounts.some((m) => m.id === e.mountId))
    : status
  const known = new Set(base.map((e) => e.mountId))
  const missing = seed.filter((e) => !known.has(e.mountId))
  return missing.length > 0 ? [...base, ...missing] : base
}

// fpCacheKnown：这一行的目录缓存数字是不是真读到的。种子行
// 与后端 loading 行的 cacheDirs/cacheItems/cacheBytes 都是
// 占位 0——「?」悬停里把它们说成「已缓存 0 个文件夹」是编
// 数字，未知就说未知。
export function fpCacheKnown(e: FPDomainStatus): boolean {
  return e.state !== 'loading'
}

// FP 状态轮询：正常推进（loading / 目录获取轮次）每 2 秒拉
// 一次；读取失败则退避（2→4→8→16→30 秒封顶），连续失败
// 到上限就停自动重试，只留手动「重试」——核心没起来时不许
// 每 2 秒无限撞。手动重试成功后失败计数清零，恢复正常轮询。
export const FP_POLL_MAX_FAILURES = 8

export function fpPollDelayMs(failStreak: number): number {
  if (failStreak <= 1) return 2000
  return Math.min(2000 * 2 ** (failStreak - 1), 30000)
}

export function fpShouldAutoPoll(failStreak: number): boolean {
  return failStreak < FP_POLL_MAX_FAILURES
}

// mountProxyNotice：代理节每盘下拉的防误改口径。种子行的
// proxyRef 不进首屏缓存、恒为空串——新鲜 listMounts 到达前
// 下拉显示的「跟随全局」是假的，改选会把真值写掉。所以：
// - 还没读到新鲜数据（loading）：禁用，标注更新中；
// - 刷新失败（无论读到过没有）：保持禁用并如实标注失败，
//   不许拿种子/旧值继续改；
// - 新鲜数据在手且无错误：可用（含选回跟随全局）。
export interface MountProxyNotice {
  disabled: boolean
  text: string | null
  retry: boolean
}

export function mountProxyNotice(
  mountsFresh: boolean,
  mountsLoading: boolean,
  mountsError: string | null,
): MountProxyNotice {
  if (mountsError) {
    return {
      disabled: true,
      retry: true,
      text: mountsFresh
        ? `网盘列表刷新失败，先显示上次读到的，代理选择暂不可改：${mountsError}`
        : `网盘列表读取失败，还没确认每个网盘现在的代理，代理选择暂不可改：${mountsError}`,
    }
  }
  if (!mountsFresh) {
    return {
      disabled: true,
      retry: false,
      text: mountsLoading
        ? '网盘列表更新中，确认每个网盘现在的代理后才能改…'
        : '还没确认每个网盘现在的代理，代理选择暂不可改。',
    }
  }
  return { disabled: false, text: null, retry: false }
}
