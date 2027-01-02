// SPDX-License-Identifier: MIT
// openActions — the shared "open this file" flows with immediate
// loading feedback (2026-12-26 user report: clicking open gave
// no reaction, then a red box at the list bottom).
// Every open action now puts a spinning loading Toast in the
// top-right the moment it is clicked, and that same Toast
// becomes the success / failure line. No inline error boxes.
import { api, friendlyError, type ExternalPlayer, type OpenWithApp } from '../api/client'
import type { ToastFn } from '../components/Toasts'
import { quickTimeCanPlay } from './videoExt'

export { quickTimeCanPlay }

/** Toast identity for one async reveal download. The backend
 * event JobID is "reveal:<mountID>:<ref>" and App prefixes it
 * with "sysopen:" — this must construct the same string so
 * progress/done/failed update the loading Toast. */
export function revealToastKey(mountID: string, ref: string): string {
  return `sysopen:reveal:${mountID}:${ref}`
}

/** Toast identity for one async open-with-app download; the
 * backend JobID carries the chosen app path so opening the
 * same file in two apps tracks two Toasts. */
export function openWithToastKey(mountID: string, ref: string, appPath: string): string {
  return `sysopen:openwith:${mountID}:${ref}:${appPath}`
}

/** Start 在 Finder 中显示 with a loading Toast. The RPC returns
 * at once; completion arrives as an open-with event and
 * updates the same Toast (App-level listener). */
export async function startReveal(
  onToast: ToastFn | undefined,
  mountID: string,
  ref: string,
  name: string,
): Promise<boolean> {
  const key = revealToastKey(mountID, ref)
  onToast?.(`正在在文件管理器中显示「${name}」…`, 'loading', undefined, key)
  try {
    const res = await api.revealInFinder(mountID, ref, name)
    if (res.already) {
      onToast?.(`「${name}」正在下载，下完自动在文件管理器中显示…`, 'loading', undefined, key)
    }
    return true
  } catch (e) {
    onToast?.(`「${name}」在文件管理器中显示失败：${friendlyError(e)}`, 'error', undefined, key)
    return false
  }
}

/** Start 用其他应用打开 with a loading Toast naming the app.
 * Same async pipeline as reveal: download to the preview
 * cache in the background, open with the chosen app, report
 * through the same Toast. */
export async function startOpenWithApp(
  onToast: ToastFn | undefined,
  mountID: string,
  ref: string,
  name: string,
  app: OpenWithApp,
): Promise<boolean> {
  const key = openWithToastKey(mountID, ref, app.path)
  onToast?.(`正在用 ${app.name} 打开「${name}」…`, 'loading', undefined, key)
  try {
    const res = await api.openWithApp(mountID, ref, name, app.path, app.name)
    if (res.already) {
      onToast?.(`「${name}」正在下载，下完自动用 ${app.name} 打开…`, 'loading', undefined, key)
    }
    return true
  } catch (e) {
    onToast?.(`「${name}」用 ${app.name} 打开失败：${friendlyError(e)}`, 'error', undefined, key)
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
    onToast?.(`「${name}」用 ${player.name} 打开失败：${friendlyError(e)}`, 'error', undefined, key)
    return false
  }
}
