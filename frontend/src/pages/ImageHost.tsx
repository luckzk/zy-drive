// SPDX-License-Identifier: MIT
// 图床 page (v0.72.20, 目标文件夹可指定 v0.72.21, 链接记录
// v0.72.24): drop / pick /
// paste images, they upload into the folder picked on the chosen
// mount (remembered per mount) and each result card
// offers the direct link in the usual embed formats. Pilot:
// only mounts with caps.supportsImageHost (OneDrive) can be the
// target; other mounts are listed greyed with 暂不支持 so the
// picker shows the whole picture instead of silently hiding
// drives. The image becomes publicly reachable by anyone holding
// the link — the page says so up front, and revoking goes
// through the file's share controls like any share link.
//
// The remembered target (mount + folder per mount) lives in core
// Settings since the menu-bar batch — the menu-bar clipboard
// upload needs it with this page closed. localStorage is now a
// mirror/fallback: first load migrates the old remembered
// values into Settings, picks write both, and a failed core
// save still leaves the local pick working (lib/imageHostTarget
// owns the merge rules).
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { ImageHostRecord, Mount } from '../rpc'
import { api, friendlyError } from '../api/client'
import {
  imageHostDomainState,
  imageHostTargetEquals,
  mergeImageHostTarget,
  resolveImageHostFolder,
  resolveImageHostMount,
  type ImageHostTarget,
} from '../lib/imageHostTarget'
import { formatSize, formatTime, providerLabel } from '../lib/format'
import { mapLimit } from '../lib/parallel'
import { useClosing } from '../components/motion'
import { BrandLogo } from '../components/icons'
import SearchableSelect from '../components/SearchableSelect'
import UploadTargetDialog from '../components/UploadTargetDialog'
import { usePreviewSource } from '../components/previewShared'
import Dialog from '../components/Dialog'

// RecordThumb (v0.72.27): history thumbnails come from the
// same preview pipeline as the file list (mount + ref →
// previewURL, DirectURL first, else zydrive-preview://), NOT
// from the direct link — a SharePoint download=1 link is an
// attachment response and <img> cannot render it (broken-image
// box). Revoked / expired rows keep the placeholder, as does
// any fetch or load failure (mount gone, file deleted).
function RecordThumb({ rec }: { rec: ImageHostRecord }) {
  const [failed, setFailed] = useState(false)
  const expired = !!rec.expiresAt && new Date(rec.expiresAt).getTime() < Date.now()
  const dead = rec.revoked || expired
  const source = usePreviewSource(rec.mountId, rec.ref, dead ? 'system' : 'image', 0)
  if (dead) {
    return (
      <div className="imagehost-thumb imagehost-thumb-dead" aria-hidden="true">
        {rec.revoked ? '已失效' : '已到期'}
      </div>
    )
  }
  if (failed || source.status !== 'ready' || !source.url) {
    return <div className="imagehost-thumb imagehost-thumb-dead" aria-hidden="true" />
  }
  return <img className="imagehost-thumb" src={source.url} alt="" loading="lazy" onError={() => setFailed(true)} />
}

interface HostedItem {
  /** 失败重试用：原文件留着，点重试只重传这一张。 */
  file?: File
  id: number
  name: string
  size: number
  thumb: string // object URL of the local file, for the card
  status: 'uploading' | 'done' | 'error'
  url?: string
  error?: string
  expireDays?: number
  expiresAt?: string
}

// 有效期选项 (v0.72.26): S3/R2 lifecycle expiry; other
// drives only offer 不过期.
const EXPIRY_OPTIONS = [
  { days: 0, label: '不过期' },
  { days: 1, label: '1 天' },
  { days: 7, label: '7 天' },
  { days: 30, label: '30 天' },
]

const IMAGE_EXT = /\.(png|jpe?g|gif|webp|bmp|svg|avif|heic|heif|ico|tiff?)$/i

// Single-image cap, checked against File.size BEFORE the
// file is read into base64: a 48–50 MB image used to be
// read whole, encoded, and then die at the transport
// limit misreported as 没连上核心. Same 50 MB the core
// enforces (imageHostMaxBytes) and the shell pre-checks.
const IMAGE_HOST_MAX_BYTES = 50 * 1024 * 1024

// First-run default folder; once the user picks a folder (or a
// mount) the choice is remembered and becomes the default.
const DEFAULT_FOLDER = 'ZyDrive图床'
const MOUNT_KEY = 'zydrive.imagehost.mount'
const FOLDER_PREFIX = 'zydrive.imagehost.folder.'
const folderKey = (mountId: string) => `${FOLDER_PREFIX}${mountId}`

// Raw local mirror value: null = never picked for this mount,
// "" = the mount root was picked. The distinction must survive
// (resolveImageHostFolder), so no defaulting happens here.
function localFolderValue(mountId: string): string | null {
  try {
    return window.localStorage.getItem(folderKey(mountId))
  } catch {
    return null
  }
}

// The whole locally remembered target: the mount plus every
// per-mount folder ever picked (scanned by key prefix — the
// mount list may not have loaded yet, and folders for mounts
// not currently listed still deserve migration).
function localTarget(): ImageHostTarget {
  const folders: Record<string, string> = {}
  let mountId = ''
  try {
    mountId = window.localStorage.getItem(MOUNT_KEY) ?? ''
    for (let i = 0; i < window.localStorage.length; i++) {
      const k = window.localStorage.key(i)
      if (k?.startsWith(FOLDER_PREFIX)) {
        folders[k.slice(FOLDER_PREFIX.length)] = window.localStorage.getItem(k) ?? ''
      }
    }
  } catch {
    // Storage blocked: no remembered target, defaults apply.
  }
  return { mountId, folders }
}

function mirrorMount(mountId: string) {
  try {
    window.localStorage.setItem(MOUNT_KEY, mountId)
  } catch {
    // Mirror is best-effort; the pick still applies now.
  }
}

function mirrorFolder(mountId: string, folder: string) {
  try {
    window.localStorage.setItem(folderKey(mountId), folder)
  } catch {
    // Best-effort, as above.
  }
}

// Path型 ref 拆面包屑，给选择框定位到记住的文件夹。
function crumbsOf(folder: string): { name: string; ref: string }[] {
  if (!folder) return []
  const parts = folder.split('/').filter(Boolean)
  return parts.map((name, i) => ({ name, ref: parts.slice(0, i + 1).join('/') }))
}

function isImageFile(f: File): boolean {
  return f.type.startsWith('image/') || IMAGE_EXT.test(f.name)
}

// fileToBase64 reads the picked / pasted blob in the webview;
// the backend RPC takes base64 (the bridge has no binary channel).
function fileToBase64(f: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const r = new FileReader()
    r.onload = () => {
      const s = String(r.result ?? '')
      resolve(s.slice(s.indexOf(',') + 1))
    }
    r.onerror = () => reject(new Error('图片读不出来，请重新选择'))
    r.readAsDataURL(f)
  })
}

// The embed formats, same set the hosted-image cards elsewhere
// offer. name is the hosted file name (alt text), url the link.
function formats(name: string, url: string): { label: string; value: string }[] {
  // Escape per format so a file name containing ] " < etc. does
  // not break the copied snippet. The URL itself is already a
  // direct link (path-escaped or token form); only the few
  // characters that would close a Markdown/BBCode wrapper are
  // percent-encoded there.
  const mdName = name.replace(/([\\[\]])/g, '\\$1')
  const mdUrl = url.replace(/\(/g, '%28').replace(/\)/g, '%29')
  const htmlName = name
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
  const bbName = name.replace(/\[/g, '&#91;').replace(/\]/g, '&#93;')
  const bbUrl = url.replace(/\[/g, '%5B').replace(/\]/g, '%5D')
  return [
    { label: 'MD图', value: `![${mdName}](${mdUrl})` },
    { label: 'MD链', value: `[${mdName}](${mdUrl})` },
    { label: 'HTML', value: `<img src="${url}" alt="${htmlName}">` },
    { label: 'HTML链', value: `<a href="${url}">${htmlName}</a>` },
    { label: 'BBCode', value: `[img]${bbUrl}[/img]` },
    { label: 'BB链', value: `[url=${bbUrl}]${bbName}[/url]` },
    { label: 'UBB', value: `[IMG]${bbUrl}[/IMG]` },
    { label: 'CSS', value: `background-image: url("${url}");` },
    { label: 'JSON', value: JSON.stringify({ name, url }) },
  ]
}

export default function ImageHostPage({
  mounts,
  mountsLoading = false,
  pendingMountIds = [],
  onToast,
  onReauth,
  onUploadInFlightChange,
  focusRecordsNonce,
  onFocusRecordsConsumed,
}: {
  mounts: Mount[]
  // True while the mount list is still filling in at startup:
  // a remembered target absent from a partial list is not yet
  // proven deleted.
  mountsLoading?: boolean
  // 还没被本次刷新确认的种子盘 id：它们的 publicDomain 不
  // 进首屏缓存、恒为空，只能说「还不知道」不能报「没填」。
  pendingMountIds?: string[]
  onToast: (message: string, tone?: 'ok' | 'error') => void
  // 目标盘授权过期时就地重新授权（App 的重授权弹窗）。
  onReauth?: (m: Mount) => void
  // 页面内上传 in-flight 计数增减（编码阶段后端还不知道）：
  // App 合并进退出汇总，编码间隙退出也会提醒。
  onUploadInFlightChange?: (delta: number) => void
  // Menu-bar "imagehost-records": scroll the history into view
  // once, then report consumed so a later plain visit to the
  // page does not scroll again.
  focusRecordsNonce?: number
  onFocusRecordsConsumed?: () => void
}) {
  const supported = useMemo(() => mounts.filter((m) => m.caps.supportsImageHost), [mounts])
  const [mountId, setMountId] = useState<string | null>(() => {
    try {
      return window.localStorage.getItem(MOUNT_KEY)
    } catch {
      return null
    }
  })
  const [folders, setFolders] = useState<Record<string, string>>({})
  const [expireDays, setExpireDays] = useState(0)
  const [pickingFolder, setPickingFolder] = useState(false)
  const [items, setItems] = useState<HostedItem[]>([])
  // 历史记录 (v0.72.24): every minted link, newest first.
  // null = not loaded yet (no empty-state flash).
  const [records, setRecords] = useState<ImageHostRecord[] | null>(null)
  const [recordsError, setRecordsError] = useState<string | null>(null)
  const [confirm, setConfirm] = useState<{ kind: 'revoke' | 'delete'; rec: ImageHostRecord } | null>(null)
  const [confirmBusy, setConfirmBusy] = useState(false)
  const [closing, requestClose, resetClosing] = useClosing(() => setConfirm(null))
  const [dragging, setDragging] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)
  const nextId = useRef(0)

  // Core Settings read settled (either way): only then is the
  // remembered mount authoritative enough to call it missing
  // or to fall back to the first-run default.
  const [coreTargetKnown, setCoreTargetKnown] = useState(false)
  const resolution = resolveImageHostMount({
    rememberedMountId: mountId,
    supportedMountIds: supported.map((m) => m.id),
    // Default pick skips auth-expired drives (same rule
    // as the core's menu default); a remembered expired
    // target is kept and blocked by name below.
    healthySupportedMountIds: supported
      .filter(
        (m) =>
          m.status !== 'auth_expired' &&
          imageHostDomainState(m, pendingMountIds.includes(m.id)) !== 'missing',
      )
      .map((m) => m.id),
    rememberedKnown: coreTargetKnown,
    mountsLoading,
  })
  const target = resolution.mountId
    ? (supported.find((m) => m.id === resolution.mountId) ?? null)
    : null
  const targetExpired = !!target && target.status === 'auth_expired'
  // S3/R2 图床需要公开访问域名 (v0.72.26); 没填先提示,
  // 不上传。有效期只有 S3/R2 能做 (桶生命周期规则)。
  const targetDomainState = imageHostDomainState(
    target,
    !!target && pendingMountIds.includes(target.id),
  )
  const targetNeedsPublicDomain = targetDomainState === 'missing'
  const targetDomainPending = targetDomainState === 'pending'
  const targetCanExpire = !!target && target.provider === 's3'
  const effectiveExpireDays = targetCanExpire ? expireDays : 0
  const folder = target
    ? resolveImageHostFolder(folders, target.id, localFolderValue(target.id), DEFAULT_FOLDER)
    : DEFAULT_FOLDER

  // Core-target sync (menu-bar batch). Every write goes through
  // one serial chain and re-reads Settings inside its turn, so
  // a pick made while the initial load (or an earlier pick's
  // save) is still in flight merges against fresh core values
  // instead of clobbering them with a stale snapshot. The merge
  // itself (patch > core > local) is lib/imageHostTarget; a
  // merged target equal to the core's skips the save entirely.
  const coreSyncChainRef = useRef<Promise<void>>(Promise.resolve())
  const enqueueCoreSync = useCallback(
    (patch?: Partial<ImageHostTarget>, toastOnError = false, targetName?: string) => {
      const task = async () => {
        try {
          const s = await api.getSettings()
          const core: ImageHostTarget = {
            mountId: s.imageHostMountId ?? '',
            folders: s.imageHostFolders ?? {},
          }
          const merged = mergeImageHostTarget(core, localTarget(), patch)
          if (imageHostTargetEquals(merged, core)) return
          await api.saveSettings({ ...s, imageHostMountId: merged.mountId, imageHostFolders: merged.folders })
        } catch (e) {
          console.error('[imagehost] save target to settings failed', e)
          if (toastOnError) {
            onToast(
              `图床目标${targetName ? `「${targetName}」` : ''}没能同步保存：${friendlyError(e)}。这次选择已记在这台电脑上，下次打开图床页会再尝试。`,
              'error',
            )
          }
        }
      }
      coreSyncChainRef.current = coreSyncChainRef.current.then(task)
    },
    [onToast],
  )

  // Picks made before the initial core read lands must not be
  // overwritten by it (state or local mirror) — these remember
  // what the user already touched this visit.
  const userPickedMountRef = useRef(false)
  const userPickedFoldersRef = useRef<Set<string>>(new Set())

  // Entry: core Settings are authoritative. Apply them over the
  // local first paint (unless the user already picked), mirror
  // them back to localStorage, then reconcile: a core that is
  // still empty (or missing locally remembered folders) gets
  // the local values migrated in by the queued sync, which
  // re-reads and merges — so nothing remembered is lost and an
  // already-aligned core costs no write. A failed read keeps
  // the local target working, silently (dev shell / no backend
  // must not toast on page entry).
  useEffect(() => {
    let cancelled = false
    void (async () => {
      try {
        const s = await api.getSettings()
        const core: ImageHostTarget = {
          mountId: s.imageHostMountId ?? '',
          folders: s.imageHostFolders ?? {},
        }
        if (!cancelled) {
          if (core.mountId && !userPickedMountRef.current) {
            setMountId(core.mountId)
            mirrorMount(core.mountId)
          }
          if (Object.keys(core.folders).length > 0) {
            setFolders((prev) => ({ ...core.folders, ...prev }))
            for (const [id, folder] of Object.entries(core.folders)) {
              if (!userPickedFoldersRef.current.has(id)) mirrorFolder(id, folder)
            }
          }
        }
        enqueueCoreSync()
      } catch (e) {
        console.error('[imagehost] load settings failed, keep local target', e)
      } finally {
        if (!cancelled) setCoreTargetKnown(true)
      }
    })()
    return () => {
      cancelled = true
    }
  }, [enqueueCoreSync])

  // Default-target self-heal: never picked anywhere, the
  // page defaults to the first supported drive — persist
  // that default to core Settings (and the local mirror)
  // once mounts have finished loading, so the menu-bar
  // ⌃⌥U target and the page agree instead of the page
  // working while ⌃⌥U forever says 还没设置好. The core
  // also resolves the same default on its own, so ⌃⌥U
  // works even before this page is ever opened; this
  // write just makes the choice explicit and stable if
  // drive order later changes. A remembered-but-deleted
  // target is 'missing', never healed over.
  const healedDefaultRef = useRef('')
  useEffect(() => {
    if (resolution.status !== 'default' || mountsLoading) return
    // 无健康盘时默认指着过期盘只是为了显示重新授权提示，
    // 不能持久化成记住的目标钉死它；等有健康盘（或它重授
    // 权恢复）后这里会再跑并落盘。
    if (!resolution.persistable) return
    // 只钉确认过的盘：种子盘还没被本次刷新确认（状态/公开
    // 域名都可能是缓存旧值），钉下去会把未确认的盘写成记住
    // 的目标；等它确认（pending 清掉）effect 再跑。
    if (pendingMountIds.includes(resolution.mountId)) return
    if (healedDefaultRef.current === resolution.mountId) return
    healedDefaultRef.current = resolution.mountId
    setMountId(resolution.mountId)
    mirrorMount(resolution.mountId)
    enqueueCoreSync({ mountId: resolution.mountId })
  }, [resolution, mountsLoading, pendingMountIds, enqueueCoreSync])

  const pickMount = (id: string) => {
    userPickedMountRef.current = true
    setMountId(id)
    mirrorMount(id)
    enqueueCoreSync({ mountId: id }, true, supported.find((m) => m.id === id)?.displayName)
  }
  const pickFolder = (ref: string) => {
    if (!target) return
    userPickedFoldersRef.current.add(target.id)
    setFolders((prev) => ({ ...prev, [target.id]: ref }))
    mirrorFolder(target.id, ref)
    enqueueCoreSync({ folders: { [target.id]: ref } }, true, target.displayName)
    setPickingFolder(false)
  }

  const loadRecords = useCallback(async () => {
    try {
      setRecords(await api.listImageHostRecords())
      setRecordsError(null)
    } catch (e) {
      console.error('[imagehost] list records failed', e)
      setRecordsError(friendlyError(e))
    }
  }, [])

  useEffect(() => {
    void loadRecords()
  }, [loadRecords])

  // 历史刷新时机：进页拉一次之外，菜单栏「历史记录」跳过来
  // 时先重拉再滚动（⌃⌥U 在别处传的图这时才进历史，不能
  // 滚到一份旧列表）；窗口重新聚焦也重拉（切去别的 App
  // 传完图切回来同理）。
  const recordsTitleRef = useRef<HTMLHeadingElement>(null)
  useEffect(() => {
    if (!focusRecordsNonce) return
    void loadRecords()
    const timer = window.setTimeout(() => {
      recordsTitleRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })
      onFocusRecordsConsumed?.()
    }, 60)
    return () => window.clearTimeout(timer)
  }, [focusRecordsNonce, onFocusRecordsConsumed, loadRecords])

  useEffect(() => {
    const onFocus = () => void loadRecords()
    window.addEventListener('focus', onFocus)
    return () => window.removeEventListener('focus', onFocus)
  }, [loadRecords])

  const upload = useCallback(
    async (files: File[]) => {
      const images = files.filter(isImageFile)
      if (images.length === 0) {
        onToast('只支持图片文件（PNG、JPG、GIF、WebP 等）。', 'error')
        return
      }
      if (images.length < files.length) {
        // Mixed selection: say what was left out instead
        // of silently uploading only part of the pick.
        onToast(
          `有 ${files.length - images.length} 个不是图片文件，没上传；其余 ${images.length} 张图片继续上传。`,
          'error',
        )
      }
      if (!target) {
        if (resolution.status === 'missing') {
          onToast(
            '之前选的图床目标盘已不在（可能已删除或不再支持图床），图片没上传，也没有自动换到其他盘。请先在图床页重新选择网盘。',
            'error',
          )
        } else if (resolution.status === 'pending') {
          onToast('正在确认图床目标盘，稍等一下再上传。', 'error')
        } else {
          onToast('还没有支持图床的网盘，先添加一个 OneDrive 或 S3/R2。', 'error')
        }
        return
      }
      if (targetExpired) {
        onToast(
          `「${target.displayName}」的授权已过期，图片没上传。重新授权后再试，或在上面换一个网盘。`,
          'error',
        )
        return
      }
      if (targetDomainPending) {
        onToast(`「${target.displayName}」的信息还在更新，公开域名确认后再上传。`, 'error')
        return
      }
      if (targetNeedsPublicDomain) {
        onToast(`「${target.displayName}」还没填公开访问域名：编辑这个网盘，填上绑定的自定义域名或 pub-xxx.r2.dev 地址。`, 'error')
        return
      }
      // Cards first, in pick order, then bounded-parallel
      // uploads (3 wide on the one target drive): a paste
      // of ten images used to upload strictly one by one.
      type Pending = { id: number; f: File; name: string }
      const pending: Pending[] = []
      const cards = images.map((f) => {
        const id = ++nextId.current
        const name = f.name || 'pasted-image.png'
        if (f.size > IMAGE_HOST_MAX_BYTES) {
          // Refused by size before any read/encode: the
          // card names the file, its size and the limit.
          return {
            id,
            name,
            size: f.size,
            thumb: URL.createObjectURL(f),
            status: 'error' as const,
            error: `图片超过 50 MB（这张 ${formatSize(f.size)}），图床暂不支持这么大的图，请压缩或换一张小一点的。`,
          }
        }
        pending.push({ id, f, name })
        return { id, name, size: f.size, thumb: URL.createObjectURL(f), status: 'uploading' as const, file: f }
      })
      setItems((prev) => [...cards, ...prev])
      await mapLimit(pending, 3, async ({ id, f, name }) => {
        // 编码（fileToBase64）阶段后端计数还是 0，先报给
        // App，退出汇总能算上这段间隙；finally 里减回，
        // 切页卸载后闭包仍会减，不留假计数。
        onUploadInFlightChange?.(1)
        try {
          const data = await fileToBase64(f)
          const r = await api.imageHostUpload(target.id, folder, name, data, effectiveExpireDays)
          setItems((prev) =>
            prev.map((it) =>
              it.id === id
                ? { ...it, status: 'done', url: r.url, name: r.name, size: r.size, expireDays: r.expireDays, expiresAt: r.expiresAt }
                : it,
            ),
          )
          void loadRecords()
        } catch (e) {
          setItems((prev) =>
            prev.map((it) => (it.id === id ? { ...it, status: 'error', error: friendlyError(e) } : it)),
          )
        } finally {
          onUploadInFlightChange?.(-1)
        }
      })
      if (pending.length > 0) void loadRecords()
    },
    [target, folder, onToast, loadRecords, targetNeedsPublicDomain, targetDomainPending, targetExpired, effectiveExpireDays, resolution.status, onUploadInFlightChange],
  )

  // Ctrl+V anywhere on the page: clipboard images upload
  // directly, like the hosted-image sites this page follows.
  useEffect(() => {
    const onPaste = (e: ClipboardEvent) => {
      const files = Array.from(e.clipboardData?.files ?? [])
      if (files.length > 0) {
        e.preventDefault()
        void upload(files)
      }
    }
    window.addEventListener('paste', onPaste)
    return () => window.removeEventListener('paste', onPaste)
  }, [upload])

  const runConfirm = async () => {
    if (!confirm || confirmBusy) return
    setConfirmBusy(true)
    try {
      if (confirm.kind === 'revoke') {
        await api.revokeImageHostRecord(confirm.rec.id)
        onToast('分享已撤销，这条直链已失效。')
      } else {
        await api.deleteImageHostRecord(confirm.rec.id)
        onToast('记录已删除，分享链接本身不受影响。')
      }
      setConfirm(null)
      await loadRecords()
    } catch (e) {
      console.error('[imagehost] confirm failed', confirm.kind, e)
      const rec = confirm.rec
      setConfirm(null)
      onToast(`「${rec.mountName || '图床网盘'}」的「${rec.name}」${confirm.kind === 'revoke' ? '撤销分享' : '删除记录'}失败：${friendlyError(e)}`, 'error')
    } finally {
      setConfirmBusy(false)
    }
  }

  const copy = (value: string, label: string) => {
    void navigator.clipboard.writeText(value).then(
      () => onToast(`已复制${label}。`),
      () => onToast('复制失败，请手动选中复制。', 'error'),
    )
  }

  return (
    <div className="imagehost">
      {/* 批3：页标题上移顶栏（App main-toolbar），内容区不再重复。 */}
      <p className="muted imagehost-sub">
        图片存到你自己的网盘里，生成可直接嵌进网页和 Markdown 的直链。拿到链接的人都能打开图片。OneDrive 可在文件详情里撤销分享；S3/R2 直链靠桶的公开访问域名，删文件或关公开访问才失效。
      </p>

      <div
        className={`imagehost-drop${dragging ? ' dragging' : ''}`}
        role="button"
        tabIndex={0}
        onClick={() => fileInput.current?.click()}
        onKeyDown={(e) => {
          if (e.key === 'Enter' || e.key === ' ') fileInput.current?.click()
        }}
        onDragOver={(e) => {
          e.preventDefault()
          setDragging(true)
        }}
        onDragLeave={() => setDragging(false)}
        onDrop={(e) => {
          e.preventDefault()
          setDragging(false)
          void upload(Array.from(e.dataTransfer.files))
        }}
      >
        <div className="imagehost-drop-icon" aria-hidden="true">
          <svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
            <path d="M12 16V4m0 0 4 4m-4-4L8 8" />
            <path d="M4 16v3a1 1 0 0 0 1 1h14a1 1 0 0 0 1-1v-3" />
          </svg>
        </div>
        <div>
          拖拽图片到这里，或<span className="imagehost-pick">点击选择</span>
        </div>
        <div className="muted">支持 Ctrl+V 粘贴 · 可多张批量上传 · 单张不超过 50 MB</div>
        <div className="imagehost-drop-dest" role="status">
          {target
            ? `存到「${target.displayName}」${folder ? ` / ${folder}` : ' / 根目录'}（按日期分子文件夹）`
            : resolution.status === 'missing'
              ? '目标盘已不在，先在下面重新选择网盘'
              : '还没有选目标网盘，先在下面选一个'}
        </div>
        <input
          ref={fileInput}
          type="file"
          accept="image/*"
          multiple
          hidden
          onChange={(e) => {
            void upload(Array.from(e.target.files ?? []))
            e.target.value = ''
          }}
        />
      </div>

      <div className="imagehost-targets">
        <span className="muted">存到</span>
        {mounts.length === 0 ? (
          <span className="muted">{mountsLoading ? '网盘列表加载中…' : '还没有网盘，先添加一个 OneDrive 或 S3/R2。'}</span>
        ) : (
          <>
            {target && <BrandLogo provider={target.provider} endpointHost={target.endpointHost} size={20} />}
            <div className="imagehost-target-select">
              <SearchableSelect
                value={target?.id ?? ''}
                showLabel
                ariaLabel="存到哪个网盘"
                placeholder={resolution.status === 'missing' ? '重新选择网盘' : '选择网盘'}
                options={[...mounts]
                  .sort((a, b) => Number(!!b.caps.supportsImageHost) - Number(!!a.caps.supportsImageHost))
                  .map((m) => {
                    const ok = !!m.caps.supportsImageHost
                    const expired = m.status === 'auth_expired'
                    return {
                      value: m.id,
                      label: `${m.displayName} · ${providerLabel(m.provider)}${ok ? (expired ? ' · 授权已过期' : '') : ' · 暂不支持'}`,
                      keywords: `${m.displayName} ${providerLabel(m.provider)}`,
                      disabled: !ok,
                    }
                  })}
                onChange={(id) => {
                  // 输入筛选时 onChange 也会带出半截文字，只认
                  // 真实选中的支持盘。
                  if (supported.some((m) => m.id === id)) pickMount(id)
                }}
              />
            </div>
          </>
        )}
      </div>

      {resolution.status === 'missing' && (
        <div className="error-box">
          之前选的图床目标盘已不在（可能已删除或不再支持图床）。已暂停上传，不会自动换到其他盘——请在上面重新选择一个网盘，选好后恢复上传。
        </div>
      )}

      {target && (
        <div className="imagehost-folder">
          <span className="muted">文件夹</span>
          <span className="imagehost-folder-path" title={`${target.displayName}${folder ? ` / ${folder}` : ''}`}>
            {target.displayName}
            {folder ? ` / ${folder}` : ' / 根目录'}
          </span>
          <button className="btn btn-sm" onClick={() => setPickingFolder(true)}>
            选择文件夹
          </button>
          <span className="muted">上传时自动按日期分子文件夹</span>
        </div>
      )}

      {target && (
        <div className="imagehost-folder">
          <span className="muted">有效期</span>
          {EXPIRY_OPTIONS.map((o) => (
            <button
              key={o.days}
              className={`imagehost-chip${effectiveExpireDays === o.days ? ' selected' : ''}`}
              disabled={o.days > 0 && !targetCanExpire}
              title={o.days > 0 && !targetCanExpire ? '只有 S3/R2 支持有效期（桶生命周期规则）' : undefined}
              onClick={() => setExpireDays(o.days)}
            >
              {o.label}
            </button>
          ))}
          {effectiveExpireDays > 0 && (
            <span className="muted">到期自动删除（存到日期文件夹下的 expire-{effectiveExpireDays}d 子目录，需 Admin 权限密钥挂生命周期规则）</span>
          )}
        </div>
      )}

      {targetExpired && target && (
        <div className="error-box">
          「{target.displayName}」的授权已过期，暂时不能上传。重新授权后再试，或在上面换一个网盘。
          {onReauth && (
            <div style={{ marginTop: 8 }}>
              <button
                className="btn-primary btn-sm"
                style={{ width: 'fit-content' }}
                onClick={() => onReauth(target)}
              >
                重新授权「{target.displayName}」
              </button>
            </div>
          )}
        </div>
      )}

      {targetDomainPending && (
        <p className="muted" style={{ margin: '0 0 12px' }}>
          这个网盘的信息还在更新，公开域名确认后就能上传…
        </p>
      )}

      {targetNeedsPublicDomain && (
        <div className="error-box">
          这个 S3/R2 网盘还没填公开访问域名，暂时不能当图床：编辑这个网盘，填上绑定的自定义域名或 pub-xxx.r2.dev
          地址。桶需开启公开访问，建议单独建一个桶放图床，不要把私人文件桶公开。
        </div>
      )}

      {pickingFolder && target && (
        <UploadTargetDialog
          mount={target}
          initialRef={folder}
          initialCrumbs={crumbsOf(folder)}
          fileCount={0}
          title="图床存到哪个文件夹？"
          description="点文件夹进入，点网盘名回根目录，也可以新建一个。选好后记住，下次默认存到这里；文件夹不存在时上传会自动创建。"
          confirmLabel="选这个文件夹"
          onConfirm={pickFolder}
          onCancel={() => setPickingFolder(false)}
        />
      )}

      {items.map((it) => (
        <div key={it.id} className="imagehost-card">
          <img className="imagehost-thumb" src={it.thumb} alt="" />
          <div className="imagehost-card-main">
            <div className="muted">
              {it.name} · {formatSize(it.size)}
            </div>
            {it.status === 'uploading' && <div className="imagehost-status">上传中…</div>}
            {it.status === 'error' && (
              <>
                <div className="error-box">{it.error}</div>
                {it.file && it.size <= IMAGE_HOST_MAX_BYTES && (
                  <div style={{ marginTop: 6 }}>
                    <button
                      type="button"
                      className="btn btn-sm"
                      onClick={() => {
                        const f = it.file!
                        setItems((prev) => prev.filter((x) => x.id !== it.id))
                        void upload([f])
                      }}
                    >
                      重试这张
                    </button>
                  </div>
                )}
              </>
            )}
            {it.status === 'done' && it.url && (
              <>
                <div className="imagehost-status">
                  上传成功{it.expireDays ? ` · ${it.expireDays} 天后到期${it.expiresAt ? `（${formatTime(it.expiresAt)}）` : ''}` : ''}
                </div>
                <div className="imagehost-linkrow">
                  <input className="imagehost-link" readOnly value={it.url} onFocus={(e) => e.target.select()} />
                  <button className="btn-primary" onClick={() => copy(it.url!, '直链')}>
                    复制
                  </button>
                </div>
                <div className="imagehost-chips">
                  {formats(it.name, it.url).map((f) => (
                    <button key={f.label} className="imagehost-chip" title={f.value} onClick={() => copy(f.value, f.label)}>
                      {f.label}
                    </button>
                  ))}
                </div>
              </>
            )}
          </div>
        </div>
      ))}

      <h2 className="imagehost-history-title" ref={recordsTitleRef}>历史记录</h2>
      {recordsError ? (
        <div className="error-box">
          {recordsError}
          <div style={{ marginTop: 8 }}>
            <button type="button" className="btn btn-sm" onClick={() => void loadRecords()}>
              重试读取记录
            </button>
          </div>
        </div>
      ) : records === null ? (
        <p className="muted">正在读取记录…</p>
      ) : records.length === 0 ? (
        <p className="muted">还没有图床记录。上传图片或在文件列表里右键生成图床直链后，链接都会记在这里。</p>
      ) : (
        records.map((rec) => (
          <div key={rec.id} className={`imagehost-card${rec.revoked ? ' revoked' : ''}`}>
            <RecordThumb rec={rec} />
            <div className="imagehost-card-main">
              <div className="muted">
                {rec.name}
                {rec.size >= 0 ? ` · ${formatSize(rec.size)}` : ''} · {rec.mountName || '未知网盘'} ·{' '}
                {formatTime(rec.createdAt)}
                {rec.expireDays
                  ? ` · 有效期 ${rec.expireDays} 天${rec.expiresAt ? `，${formatTime(rec.expiresAt)} 到期` : ''}${rec.expiresAt && new Date(rec.expiresAt).getTime() < Date.now() ? '（已到期）' : ''}`
                  : ''}
                {rec.revoked ? ' · 已失效' : ''}
              </div>
              <div className="imagehost-linkrow">
                <input className="imagehost-link" readOnly value={rec.url} onFocus={(e) => e.target.select()} />
                <button className="btn-primary" onClick={() => copy(rec.url, '直链')}>
                  复制
                </button>
              </div>
              <div className="imagehost-chips">
                {formats(rec.name, rec.url).map((f) => (
                  <button key={f.label} className="imagehost-chip" title={f.value} onClick={() => copy(f.value, f.label)}>
                    {f.label}
                  </button>
                ))}
                {rec.shareUrl && (
                  <button className="imagehost-chip" title={rec.shareUrl} onClick={() => copy(rec.shareUrl!, '分享链接')}>
                    分享链接
                  </button>
                )}
              </div>
              <div className="imagehost-record-actions">
                {!rec.revoked && !rec.canRevoke && (
                  <span className="muted">公开域名直链：删文件或关公开访问才失效</span>
                )}
                {!rec.revoked && rec.canRevoke && (
                  <button
                    className="btn btn-sm"
                    onClick={() => {
                      resetClosing()
                      setConfirm({ kind: 'revoke', rec })
                    }}
                  >
                    撤销分享
                  </button>
                )}
                <button
                  className="btn btn-sm"
                  onClick={() => {
                    resetClosing()
                    setConfirm({ kind: 'delete', rec })
                  }}
                >
                  删除记录
                </button>
              </div>
            </div>
          </div>
        ))
      )}

      {confirm && (
        <Dialog closing={closing} busy={confirmBusy} onClose={requestClose}>
          <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>{confirm.kind === 'revoke' ? '撤销分享？' : '删除这条记录？'}</h1>
            <p style={{ margin: '0 0 8px' }}>
              {confirm.kind === 'revoke'
                ? `撤销后，“${confirm.rec.name}”的直链就打不开了，别人手里的链接也会失效。`
                : `只删本地记录，“${confirm.rec.name}”的分享链接本身不受影响，拿到链接的人仍能打开。`}
            </p>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              {confirm.kind === 'revoke' ? '文件本身不受影响，只删链接；记录会保留并标记已失效。' : '删掉后这条链接就找不回来了。'}
            </p>
            <div className="dialog-actions">
              <button className="btn" disabled={confirmBusy} onClick={requestClose}>
                取消
              </button>
              <button className="btn-danger" disabled={confirmBusy} onClick={() => void runConfirm()}>
                {confirmBusy ? '处理中…' : confirm.kind === 'revoke' ? '确认撤销' : '确认删除'}
              </button>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  )
}
