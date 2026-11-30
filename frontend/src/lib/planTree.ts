// SPDX-License-Identifier: MIT
// planTree — pure helpers for the dual-pane diff preview tree
// (v0.27.0): group flat plan items into a directory tree, count
// and size each folder, and decide which folders start expanded.
// No React here, so these are unit-testable with plain node.
import type { PlanItem } from '../mygo'

export interface PlanTreeDir {
  name: string
  /** full path from the sync root, e.g. "/photos/2024" (root is "/") */
  path: string
  dirs: Map<string, PlanTreeDir>
  files: PlanItem[]
}

export function baseNameOf(path: string): string {
  const trimmed = path.replace(/\/+$/, '')
  const i = trimmed.lastIndexOf('/')
  return i >= 0 ? trimmed.slice(i + 1) : trimmed
}

// Build a directory tree from plan items: files hang under their
// parent dir, subdirectories nest. Plan order is preserved (Map
// insertion order), so the tree shows items in plan order.
// Root-level files land directly on the root.
export function buildPlanTree(items: PlanItem[]): PlanTreeDir {
  const root: PlanTreeDir = { name: '', path: '/', dirs: new Map(), files: [] }
  for (const it of items) {
    const parts = it.path.split('/').filter((s) => s !== '')
    let cur = root
    for (const seg of parts.slice(0, -1)) {
      let next = cur.dirs.get(seg)
      if (!next) {
        next = { name: seg, path: cur.path === '/' ? `/${seg}` : `${cur.path}/${seg}`, dirs: new Map(), files: [] }
        cur.dirs.set(seg, next)
      }
      cur = next
    }
    cur.files.push(it)
  }
  return root
}

// Total item count + byte size of a directory subtree (its own
// files plus every descendant folder).
export function treeTotals(dir: PlanTreeDir): { count: number; size: number } {
  let count = dir.files.length
  let size = dir.files.reduce((s, f) => s + f.size, 0)
  for (const sub of dir.dirs.values()) {
    const t = treeTotals(sub)
    count += t.count
    size += t.size
  }
  return { count, size }
}

// Default expansion, by displayed item count: few items (<= 20)
// expand everything — the whole tree fits on screen; more than
// that expand only the first level, deeper folders stay collapsed
// until the user opens them.
export function defaultExpanded(items: PlanItem[]): Set<string> {
  const expandAll = items.length <= 20
  const set = new Set<string>()
  const root = buildPlanTree(items)
  const walk = (dir: PlanTreeDir, depth: number) => {
    for (const sub of dir.dirs.values()) {
      if (expandAll || depth === 0) set.add(sub.path)
      walk(sub, depth + 1)
    }
  }
  walk(root, 0)
  return set
}
