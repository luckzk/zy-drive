// SPDX-License-Identifier: MIT
import type { DragEvent } from 'react'
import type { Node } from '../../rpc'
import type { SortDir, SortKey } from '../FileTable'

export interface Crumb {
  name: string
  ref: string
}

// buildCrumbs — v0.43.0: rebuild the crumb stack for a directory
// from its (ref, display path). Path-based mounts get one crumb
// per path segment (so Back walks up the real hierarchy); Drive
// gets a single ID-addressed crumb (its refs are folder IDs,
// not paths, and its search results carry no parent path).
// Shared by the search-target effect and the browse-state
// restore, so both navigate identically.
export function buildCrumbs(provider: string, dirRef: string, dirPath: string, dirName?: string): Crumb[] {
  if (!dirPath || dirPath === '/') return []
  const segments = dirPath.split('/').filter(Boolean)
  if (provider === 'drive') {
    return [{ name: dirName ?? segments[segments.length - 1] ?? '', ref: dirRef }]
  }
  const built: Crumb[] = []
  let acc = ''
  for (const seg of segments) {
    acc += `/${seg}`
    built.push({ name: seg, ref: acc })
  }
  return built
}

// Sorting preference (v0.15.0): stored per mount in localStorage
// (zydrive.sort.<mountId>), default name asc. A corrupt value
// falls back to the default — never crashes the page.
export function readSortPref(mountId: string): { key: SortKey; dir: SortDir } {
  try {
    const raw = window.localStorage.getItem(`zydrive.sort.${mountId}`)
    if (raw) {
      const p = JSON.parse(raw) as { key?: unknown; dir?: unknown }
      if (p.key === 'name' || p.key === 'size' || p.key === 'modTime') {
        return { key: p.key, dir: p.dir === 'desc' ? 'desc' : 'asc' }
      }
    }
  } catch {
    // Corrupt value / storage blocked: fall through to default.
  }
  return { key: 'name', dir: 'asc' }
}

// sortNodes orders one directory listing: folders first (Finder
// habit), then each group sorted by the key. Sizes of folders
// count as 0 (their size is -1/unknown); modTime sorts by instant.
export function sortNodes(nodes: Node[], key: SortKey, dir: SortDir): Node[] {
  const cmp = (a: Node, b: Node): number => {
    if (key === 'name') return a.name.localeCompare(b.name, 'zh')
    if (key === 'size') return Math.max(0, a.size) - Math.max(0, b.size)
    return new Date(a.modTime ?? '').getTime() - new Date(b.modTime ?? '').getTime()
  }
  const sign = dir === 'asc' ? 1 : -1
  const dirs = nodes.filter((n) => n.isDir).sort((a, b) => sign * cmp(a, b))
  const files = nodes.filter((n) => !n.isDir).sort((a, b) => sign * cmp(a, b))
  return [...dirs, ...files]
}

// SearchTarget — v0.25.0 #4: one search result to open, handed
// from App (which got the full palette result). dirRef is the List
// ref of the directory to open — a folder ID for Drive, a path for
// every other provider; dirPath is that directory's display path
// ("/" for the root); selectRef is the node to select once the
// directory loads (null when the hit IS the directory). nonce is a
// one-shot token: each pick gets a fresh one so the same file
// picked twice still navigates twice.
export interface SearchTarget {
  mountId: string
  dirRef: string
  dirPath: string
  dirName?: string
  selectRef?: string | null
  nonce: number
  // v0.32.0: open the selected file once its directory loads
  // (favorites / recents "打开") — previewable files open the
  // fullscreen overlay, the rest go to the system app.
  openFile?: boolean
}

// FileDnd — 批4 拖拽移动的父子契约：FileBrowser 持有拖拽状态
// 与移动执行，列表/网格只负责把行/卡片设为可拖、文件夹设为
// 落点并按 dropKey/dropValid 高亮。dropKey 是当前悬停落点的
// nodeKey（ref||path）或面包屑 key（crumb:<ref>）。
export interface FileDnd {
  dropKey: string | null
  dropValid: boolean
  onDragStart: (n: Node, e: DragEvent) => void
  onDragEnd: () => void
  onDragOverFolder: (n: Node, e: DragEvent) => void
  onDragLeaveFolder: (n: Node, e: DragEvent) => void
  onDropFolder: (n: Node, e: DragEvent) => void
}

export interface CrumbDnd {
  dropKey: string | null
  dropValid: boolean
  onDragOverCrumb: (ref: string, name: string, path: string, e: DragEvent) => void
  onDragLeaveCrumb: () => void
  onDropCrumb: (ref: string, name: string, path: string, e: DragEvent) => void
}

/** 内部拖拽的 DataTransfer 类型：与外部文件拖入（Files）区分。 */
export const ZY_DRAG_TYPE = 'application/x-zydrive-nodes'
