// SPDX-License-Identifier: MIT
// 图床 page (v0.72.20, 目标文件夹可指定 v0.72.21): drop / pick /
// paste images, they upload into the folder picked on the chosen
// mount (remembered per mount) and each result card
// offers the direct link in the usual embed formats. Pilot:
// only mounts with caps.supportsImageHost (OneDrive) can be the
// target; other mounts are listed greyed with 暂不支持 so the
// picker shows the whole picture instead of silently hiding
// drives. The image becomes publicly reachable by anyone holding
// the link — the page says so up front, and revoking goes
// through the file's share controls like any share link.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { Mount } from '../mygo'
import { api, friendlyError } from '../api/client'
import { formatSize, providerLabel } from '../lib/format'
import { BrandLogo } from '../components/icons'
import SearchableSelect from '../components/SearchableSelect'
import UploadTargetDialog from '../components/UploadTargetDialog'

interface HostedItem {
  id: number
  name: string
  size: number
  thumb: string // object URL of the local file, for the card
  status: 'uploading' | 'done' | 'error'
  url?: string
  error?: string
}

const IMAGE_EXT = /\.(png|jpe?g|gif|webp|bmp|svg|avif|heic|heif|ico|tiff?)$/i

// First-run default folder; once the user picks a folder (or a
// mount) the choice is remembered and becomes the default.
const DEFAULT_FOLDER = 'ZyDrive图床'
const MOUNT_KEY = 'zydrive.imagehost.mount'
const folderKey = (mountId: string) => `zydrive.imagehost.folder.${mountId}`

function rememberedFolder(mountId: string): string {
  try {
    return window.localStorage.getItem(folderKey(mountId)) ?? DEFAULT_FOLDER
  } catch {
    return DEFAULT_FOLDER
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
// the backend bind takes base64 (mygo has no binary channel).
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
  return [
    { label: 'MD图', value: `![${name}](${url})` },
    { label: 'MD链', value: `[${name}](${url})` },
    { label: 'HTML', value: `<img src="${url}" alt="${name}">` },
    { label: 'HTML链', value: `<a href="${url}">${name}</a>` },
    { label: 'BBCode', value: `[img]${url}[/img]` },
    { label: 'BB链', value: `[url=${url}]${name}[/url]` },
    { label: 'UBB', value: `[IMG]${url}[/IMG]` },
    { label: 'CSS', value: `background-image: url("${url}");` },
    { label: 'JSON', value: JSON.stringify({ name, url }) },
  ]
}

export default function ImageHostPage({
  mounts,
  onToast,
}: {
  mounts: Mount[]
  onToast: (message: string, tone?: 'ok' | 'error') => void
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
  const [pickingFolder, setPickingFolder] = useState(false)
  const [items, setItems] = useState<HostedItem[]>([])
  const [dragging, setDragging] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)
  const nextId = useRef(0)

  const target = supported.find((m) => m.id === mountId) ?? supported[0] ?? null
  const folder = target ? (folders[target.id] ?? rememberedFolder(target.id)) : DEFAULT_FOLDER

  const pickMount = (id: string) => {
    setMountId(id)
    try {
      window.localStorage.setItem(MOUNT_KEY, id)
    } catch {
      // Remembering is best-effort; the pick still applies now.
    }
  }
  const pickFolder = (ref: string) => {
    if (!target) return
    setFolders((prev) => ({ ...prev, [target.id]: ref }))
    try {
      window.localStorage.setItem(folderKey(target.id), ref)
    } catch {
      // Best-effort, as above.
    }
    setPickingFolder(false)
  }

  const upload = useCallback(
    async (files: File[]) => {
      const images = files.filter(isImageFile)
      if (images.length === 0) {
        onToast('只支持图片文件（PNG、JPG、GIF、WebP 等）。', 'error')
        return
      }
      if (!target) {
        onToast('还没有支持图床的网盘，先添加一个 OneDrive。', 'error')
        return
      }
      for (const f of images) {
        const id = ++nextId.current
        const name = f.name || 'pasted-image.png'
        setItems((prev) => [
          { id, name, size: f.size, thumb: URL.createObjectURL(f), status: 'uploading' },
          ...prev,
        ])
        try {
          const data = await fileToBase64(f)
          const r = await api.imageHostUpload(target.id, folder, name, data)
          setItems((prev) =>
            prev.map((it) => (it.id === id ? { ...it, status: 'done', url: r.url, name: r.name, size: r.size } : it)),
          )
        } catch (e) {
          setItems((prev) =>
            prev.map((it) => (it.id === id ? { ...it, status: 'error', error: friendlyError(e) } : it)),
          )
        }
      }
    },
    [target, folder, onToast],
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

  const copy = (value: string, label: string) => {
    void navigator.clipboard.writeText(value).then(
      () => onToast(`已复制${label}。`),
      () => onToast('复制失败，请手动选中复制。', 'error'),
    )
  }

  return (
    <div className="imagehost">
      <h1 className="imagehost-title">图床</h1>
      <p className="muted imagehost-sub">
        图片存到你自己的网盘里，生成可直接嵌进网页和 Markdown 的直链。拿到链接的人都能打开图片，不用时可在文件详情里撤销分享。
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
        <div className="muted">支持 Ctrl+V 粘贴 · 可多张批量上传</div>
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
          <span className="muted">还没有网盘，先添加一个 OneDrive。</span>
        ) : (
          <>
            {target && <BrandLogo provider={target.provider} endpointHost={target.endpointHost} size={20} />}
            <div className="imagehost-target-select">
              <SearchableSelect
                value={target?.id ?? ''}
                showLabel
                ariaLabel="存到哪个网盘"
                placeholder="选择网盘"
                options={[...mounts]
                  .sort((a, b) => Number(!!b.caps.supportsImageHost) - Number(!!a.caps.supportsImageHost))
                  .map((m) => {
                    const ok = !!m.caps.supportsImageHost
                    return {
                      value: m.id,
                      label: `${m.displayName} · ${providerLabel(m.provider)}${ok ? '' : ' · 暂不支持'}`,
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
            {it.status === 'error' && <div className="error-box">{it.error}</div>}
            {it.status === 'done' && it.url && (
              <>
                <div className="imagehost-status">上传成功</div>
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
    </div>
  )
}
