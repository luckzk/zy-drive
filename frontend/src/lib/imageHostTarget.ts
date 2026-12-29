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

// Which mount the page may upload to. The distinction that
// matters: "never set" (no remembered mount anywhere) keeps
// the old first-run experience — default to the first
// supported drive — while "remembered mount is gone" (deleted,
// or no longer supports image hosting) must NOT silently
// switch the upload target to some other drive: status
// 'missing', no mount, until the user re-picks. 'pending'
// covers the windows where absence is not yet proven (core
// Settings not read yet, mounts still loading): no target and
// no missing warning yet, uploads wait instead of guessing.
export type ImageHostMountResolution =
  | { status: 'ready'; mountId: string }
  // persistable=false：默认盘是授权过期的（无健康盘时只能先
  // 指着它显示重新授权提示），绝不能把它持久化成记住的目
  // 标——否则之后加了健康盘/别的盘恢复，过期盘仍被钉死。
  | { status: 'default'; mountId: string; persistable: boolean }
  | { status: 'missing'; mountId: null; rememberedMountId: string }
  | { status: 'pending' | 'none'; mountId: null }

export function resolveImageHostMount(input: {
  rememberedMountId: string | null | undefined
  supportedMountIds: string[]
  // Supported mounts whose auth is currently healthy, in
  // the same order. The never-picked default prefers the
  // first healthy drive: pinning it to an auth-expired
  // first drive made every upload fail while a working
  // drive sat right there (the core resolves the menu
  // default the same way). Omitted = health unknown,
  // fall back to plain first-supported. A remembered
  // mount is never swapped for a healthy one — expired
  // remembered targets stay 'ready' here and the page
  // blocks with a named re-auth prompt instead.
  healthySupportedMountIds?: string[]
  // Core Settings read settled (success or failure — on
  // failure the local mirror is the authority). Before that,
  // a remembered mount may still be overridden by the core.
  rememberedKnown: boolean
  mountsLoading: boolean
}): ImageHostMountResolution {
  const remembered = input.rememberedMountId || ''
  if (remembered) {
    if (input.supportedMountIds.includes(remembered)) {
      return { status: 'ready', mountId: remembered }
    }
    if (!input.rememberedKnown || input.mountsLoading) {
      return { status: 'pending', mountId: null }
    }
    return { status: 'missing', mountId: null, rememberedMountId: remembered }
  }
  if (!input.rememberedKnown) return { status: 'pending', mountId: null }
  const firstHealthy = input.healthySupportedMountIds?.find((id) =>
    input.supportedMountIds.includes(id),
  )
  const first = firstHealthy ?? input.supportedMountIds[0]
  if (first) {
    // 健康名单没给（未知）按旧行为可持久化；给了且选中的不
    // 在名单里（无健康盘、只能指过期盘）则不可持久化。
    const persistable =
      input.healthySupportedMountIds === undefined || input.healthySupportedMountIds.includes(first)
    return { status: 'default', mountId: first, persistable }
  }
  return input.mountsLoading
    ? { status: 'pending', mountId: null }
    : { status: 'none', mountId: null }
}

// Folder for a mount: a remembered "" is the mount root, a
// real pick, and beats both the local mirror and the
// first-run default. Only a mount with no entry anywhere
// (local mirror null/undefined = key absent, not "") falls
// back to the default folder.
export function resolveImageHostFolder(
  folders: Record<string, string>,
  mountId: string,
  localFolder: string | null | undefined,
  defaultFolder: string,
): string {
  if (Object.prototype.hasOwnProperty.call(folders, mountId)) {
    return folders[mountId]
  }
  return localFolder ?? defaultFolder
}

// S3/R2 公开域名三态：种子盘（首屏缓存、还没被本次刷新确
// 认）的 publicDomain 不进缓存、恒为空——那是「还不知道」
// 不是「没填」。第一帧就报「还没填公开域名」是假报，还会把
// 默认目标误判成不健康跳过它。pending = 还没确认：显示读
// 取中、上传先等确认，不下结论；确认后没填才是 missing。
export type ImageHostDomainState = 'not-s3' | 'ready' | 'missing' | 'pending'

export function imageHostDomainState(
  mount: { provider: string; publicDomain?: string } | null | undefined,
  pending: boolean,
): ImageHostDomainState {
  if (!mount || mount.provider !== 's3') return 'not-s3'
  if (mount.publicDomain) return 'ready'
  return pending ? 'pending' : 'missing'
}
