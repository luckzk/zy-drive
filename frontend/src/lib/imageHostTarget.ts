// SPDX-License-Identifier: MIT
// 图床 target resolution (menu-bar full batch): the remembered
// mount + per-mount folder used to live only in the page's
// localStorage; they now persist in core Settings
// (imageHostMountId / imageHostFolders) so the menu-bar
// clipboard upload can find the target with the page closed.
// localStorage stays as a mirror/fallback, and the page merges
// the three sources through here:
//
//   patch (the pick the user just made)
//     > core (Settings, the authority once written)
//       > local (the pre-core remembered values)
//
// Mount: "" means unset at every level, so the first non-empty
// wins. Folders merge per mount — a folder remembered only
// locally (never migrated, or for a mount the core map has no
// entry for) is kept, while a core entry beats a stale local
// mirror for the same mount. A folder of "" is a real pick
// (the mount root), not "unset", and survives the merge.

export interface ImageHostTarget {
  mountId: string
  folders: Record<string, string>
}

export function mergeImageHostTarget(
  core: ImageHostTarget,
  local: ImageHostTarget,
  patch?: Partial<ImageHostTarget>,
): ImageHostTarget {
  return {
    mountId: patch?.mountId || core.mountId || local.mountId || '',
    folders: { ...local.folders, ...core.folders, ...(patch?.folders ?? {}) },
  }
}

// imageHostTargetEquals decides whether a merged target differs
// from what the core already holds — equal means the page skips
// the save (no write churn on every page entry once migrated).
export function imageHostTargetEquals(a: ImageHostTarget, b: ImageHostTarget): boolean {
  if (a.mountId !== b.mountId) return false
  const aKeys = Object.keys(a.folders)
  const bKeys = Object.keys(b.folders)
  if (aKeys.length !== bKeys.length) return false
  return aKeys.every((k) => a.folders[k] === b.folders[k])
}
