// SPDX-License-Identifier: MIT
// locate — the shared shape for "jump to this file" from the
// favorites / recents pages (v0.32.0). App owns the navigation
// (it holds the browse mount + search target); the pages only
// describe the item and whether to open it once there.
export interface LocateTarget {
  mountId: string
  ref: string
  path: string
  isDir: boolean
}

/** Parent directory of a display path: "/a/b/c.pdf" -> "/a/b", "/c.pdf" -> "/". */
export function parentDirOf(p: string): string {
  const trimmed = p.replace(/\/+$/, '')
  const i = trimmed.lastIndexOf('/')
  return i <= 0 ? '/' : trimmed.slice(0, i)
}
