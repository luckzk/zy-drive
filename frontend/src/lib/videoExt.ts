// SPDX-License-Identifier: MIT
// videoExt — the frontend video-extension sets, split out of
// previewShared so node:test can cover them. VIDEO_EXT is what
// the in-app <video> preview can play; VIDEO_UNPLAYABLE_EXT is
// video the browser cannot play but mpv / external players can
// (builtin-player and external-player entries both key off the
// union). Keep the backend previewMime table in sync
// (internal/app/preview_proxy.go).
export const VIDEO_EXT = new Set(['mp4', 'webm', 'mov', 'm4v'])
export const VIDEO_UNPLAYABLE_EXT = new Set([
  'mkv', 'avi', 'wmv', 'flv', 'rmvb', 'rm',
  // v0.73.23: camera / broadcast / DVD formats external
  // players handle fine; without these they fell to the
  // 'system' tier (whole-file download, no player entries).
  'm2ts', 'mpg', 'mpeg', '3gp', 'vob',
])

export function extOfName(name: string): string {
  const i = name.lastIndexOf('.')
  return i < 0 ? '' : name.slice(i + 1).toLowerCase()
}

export function isVideoFileName(name: string): boolean {
  const ext = extOfName(name)
  return VIDEO_EXT.has(ext) || VIDEO_UNPLAYABLE_EXT.has(ext)
}

/** QuickTime can only open these; the menu hides QuickTime for
 * anything else and a QuickTime default falls back to mpv. */
export function quickTimeCanPlay(name: string): boolean {
  return ['mp4', 'mov', 'm4v'].includes(extOfName(name))
}
