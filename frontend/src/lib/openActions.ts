// SPDX-License-Identifier: MIT
// openActions — the shared "open this file" flows with immediate
// loading feedback (2026-12-26 user report: clicking 用系统应用
// 打开 gave no reaction, then a red box at the list bottom).
// Every open action now puts a spinning loading Toast in the
// top-right the moment it is clicked, and that same Toast
// becomes the success / failure line. No inline error boxes.
import { api, friendlyError, type ExternalPlayer } from '../api/client'
import type { ToastFn } from '../components/Toasts'

/** Toast identity for one async system-open download. The
 * backend event JobID is "<action>:<mountID>:<ref>" and App
 * prefixes it with "sysopen:" — this must construct the same
 * string so progress/done/failed update the loading Toast. */
export function systemOpenToastKey(action: 'open' | 'reveal', mountID: string, ref: string): string {
  return `sysopen:${action}:${mountID}:${ref}`
}

/** Start 用系统应用打开 / 在 Finder 中显示 with a loading Toast.
 * The RPC returns at once; completion arrives as a system-open
 * event and updates the same Toast (App-level listener). An
 * immediate RPC failure turns the loading Toast into the error
 * line. Returns false when the start itself failed. */
export async function startSystemOpen(
  onToast: ToastFn | undefined,
  action: 'open' | 'reveal',
  mountID: string,
  ref: string,
  name: string,
): Promise<boolean> {
  const key = systemOpenToastKey(action, mountID, ref)
  const verb = action === 'reveal' ? '在文件管理器中显示' : '打开'
  onToast?.(`正在${verb}「${name}」…`, 'loading', undefined, key)
  try {
    const res =
      action === 'reveal'
        ? await api.revealInFinder(mountID, ref, name)
        : await api.openWithSystemApp(mountID, ref, name)
    if (res.already) {
      onToast?.(`「${name}」正在下载，下完自动${verb}…`, 'loading', undefined, key)
    }
    return true
  } catch (e) {
    onToast?.(`「${name}」${verb}失败：${friendlyError(e)}`, 'error', undefined, key)
    return false
  }
}

/** Open one video in an external player with a loading Toast.
 * The handoff itself is quick (mint link + launch), but the
 * click must still answer immediately, and a second click
 * while launching is ignored by the caller's in-flight guard
 * plus this keyed Toast. Returns true on a successful launch. */
export async function openInExternalPlayer(
  onToast: ToastFn | undefined,
  mountID: string,
  ref: string,
  dirRef: string,
  name: string,
  player: ExternalPlayer,
): Promise<boolean> {
  const key = `extplay:${mountID}:${ref}`
  onToast?.(`正在用 ${player.name} 打开「${name}」…`, 'loading', undefined, key)
  try {
    const playerName = await api.openInExternalPlayer(mountID, ref, dirRef, player.id)
    onToast?.(`已用 ${playerName} 打开「${name}」。`, 'ok', undefined, key)
    return true
  } catch (e) {
    onToast?.(friendlyError(e), 'error', undefined, key)
    return false
  }
}

/** QuickTime can only open these; the menu hides QuickTime for
 * anything else and a QuickTime default falls back to mpv. */
export function quickTimeCanPlay(name: string): boolean {
  const i = name.lastIndexOf('.')
  if (i < 0) return false
  return ['mp4', 'mov', 'm4v'].includes(name.slice(i + 1).toLowerCase())
}
