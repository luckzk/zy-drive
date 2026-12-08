// SPDX-License-Identifier: MIT
// mountRestore — 启动选盘判定（v0.72.7）。
// 网盘是异步逐个加载的，最后浏览的网盘可能晚到；恢复查询
// （getLastActiveMount）本身也可能比第一批网盘列表慢。
// v0.72.6 的竞态：2 秒轮询的 loadMounts 抢在恢复查询返回前
// 先选了第一个已加载网盘，恢复值到达后因已有选中盘而不再
// 切换，重开永远落在第一个盘。
// 判定规则：恢复查询未返回、或最后网盘还没加载出来且加载
// 未完成时一律等（不先选第一个）；最后网盘出现即选它；
// 加载完成仍没有才回退第一个。用户手动选的盘不被覆盖。
export interface MountRestoreInput {
  // getLastActiveMount 是否已返回（成功或失败都算已知）。
  restoreKnown: boolean
  // 最后浏览的网盘 id；无记录为 null。
  restoredId: string | null
  // 当前已加载的网盘 id 列表（可能只是部分）。
  mountIds: readonly string[]
  // 网盘列表是否已加载完成（轮询确认结束并做完最终刷新）。
  mountsLoadComplete: boolean
  // 当前已选中的网盘 id（手动选或已定选）。
  activeId: string | null
}

export type MountRestoreDecision =
  | { action: 'wait'; reason: 'restore-unknown' | 'restored-not-loaded' | 'mounts-loading' }
  | { action: 'select'; id: string; reason: 'restored' | 'fallback-first' | 'no-record-first' }
  | { action: 'none'; reason: 'already-selected' | 'no-mounts' }

export function decideMountSelection(input: MountRestoreInput): MountRestoreDecision {
  const { restoreKnown, restoredId, mountIds, mountsLoadComplete, activeId } = input
  if (activeId) {
    if (mountIds.includes(activeId)) return { action: 'none', reason: 'already-selected' }
    // 已选盘不在列表里：加载未完成时可能只是还没到（或用户
    // 刚手动选了尚未刷进列表的盘），等；加载完成仍不在说明
    // 它已被删，回退第一个。
    if (!mountsLoadComplete) return { action: 'wait', reason: 'mounts-loading' }
    if (mountIds.length === 0) return { action: 'none', reason: 'no-mounts' }
    return { action: 'select', id: mountIds[0], reason: 'fallback-first' }
  }
  if (!restoreKnown) return { action: 'wait', reason: 'restore-unknown' }
  if (restoredId && mountIds.includes(restoredId)) {
    return { action: 'select', id: restoredId, reason: 'restored' }
  }
  if (!mountsLoadComplete) {
    return { action: 'wait', reason: restoredId ? 'restored-not-loaded' : 'mounts-loading' }
  }
  if (mountIds.length === 0) return { action: 'none', reason: 'no-mounts' }
  return { action: 'select', id: mountIds[0], reason: restoredId ? 'fallback-first' : 'no-record-first' }
}
