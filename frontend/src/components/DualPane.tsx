// SPDX-License-Identifier: MIT
// DualPane — one side of the sync dual-pane picker (Air Explorer
// style). Each pane is a small file manager: pick an endpoint (a
// mount, or a local folder), navigate into folders, and the folder
// you are standing in IS the sync root — there is no separate "pick
// a folder" step, and navigation never resets the choice. Local
// folders use the 'local' pseudo-mount with 'local://<abs path>' refs.
//
// Selection（v0.50.0，v0.53.0 改）：复选框已拿掉，选中态就是
// 行本身的高亮——
//   - 单击一行：选中它作为同步根目录，并取消其他选中；
//   - 按住 Ctrl（Mac 上 Cmd 也行）点：把这行加进/移出多选，
//     其他选中不动；再点一次取消；
//   - Shift 点：连选上次点到的行到这一行之间的全部行；
//   - “全选本页”按钮：本页行全进/全出多选。
// v0.53.0（方案 B）：单选根与多选不再共用同一套绿色——
// 多选行仍是品牌绿（.pane-row.selected），单选根（当前
// 文件夹，或单选的那一行）是淡蓝底 + 蓝左缘
// （.pane-row.root-selected）。一行同时是根又在多选里时
// 按多选算（创建时它在批量里），只给绿。回显行另写明：
// 多选时差异预览仍对应单选根，批量创建只含多选的项，
// 不含单选根——之前两行同绿 + 回显照常写“源：…/照片”，
// 用户会按错误预期创建任务。
import { useCallback, useEffect, useRef, useState } from 'react'
import { isDesktopShell } from '../rpc'
import { events, type Mount, type Node } from '../rpc'
import { api, friendlyError, type SideSel } from '../api/client'
import { formatSize } from '../lib/format'
import { Skeleton, staggerStyle, useClosing } from './motion'
import { nameRuleHint, validateName } from '../lib/nameRules'
import { BrandLogo, FileTypeIcon, IconDownload, IconHelp, IconUpload, OpenedFolderIcon } from './icons'
import { providerNotes } from '../lib/providerNotes'
import SearchableSelect from './SearchableSelect'
import Dialog from './Dialog'

interface Crumb {
  name: string
  ref: string
}

function refOf(n: Node): string {
  return n.ref || n.path
}

// Drive refs are bare file IDs (node.Ref = f.ID): a ref segment
// with this shape is an ID, never a display name — summaries and
// crumbs must show the row/crumb name instead (v0.72.71: the
// selected-root line showed the raw ID「1gthQM8…」).
const looksLikeDriveID = (s: string) => /^[A-Za-z0-9_-]{16,}$/.test(s)

// Split an initial value ref into the crumbs to browse to and the
// row to select: the last segment is the selected row, the rest are
// the crumbs to its parent. A root ref ("") selects nothing — the
// current folder itself is the root. Local refs are absolute
// ("local:///a/b"): the parent dir is browsed, the full path is
// the selected row.
function splitInitialRef(value: SideSel): { crumbs: Crumb[]; selected: string | null; localAbs: string } {
  if (value.mountId === 'local') {
    const p = value.ref.replace(/^local:\/\//, '') || '/'
    if (p === '/') return { crumbs: [], selected: null, localAbs: '/' }
    const slash = p.lastIndexOf('/')
    return { crumbs: [], selected: `local://${p}`, localAbs: slash <= 0 ? '/' : p.slice(0, slash) }
  }
  const ref = (value.ref || '').replace(/^\/+|\/+$/g, '')
  if (!ref) return { crumbs: [], selected: null, localAbs: '/' }
  const segs = ref.split('/')
  const crumbs: Crumb[] = []
  let cur = ''
  for (const s of segs.slice(0, -1)) {
    cur = cur ? `${cur}/${s}` : s
    crumbs.push({ name: s, ref: cur })
  }
  return { crumbs, selected: ref, localAbs: '/' }
}

export default function DualPane({
  label,
  value,
  onChange,
  mounts,
}: {
  label: string
  value: SideSel
  onChange: (s: SideSel) => void
  mounts: Mount[]
}) {
  const isLocalInit = value.mountId === 'local'
  const [endpoint, setEndpoint] = useState<string>(isLocalInit ? 'local' : value.mountId)
  // Initial crumbs + selected row, recovered from the value (editing
  // an existing job re-opens its exact source/target path selected,
  // not the mount root). State is owned here after mount: the parent
  // only receives the effective selection via onChange.
  const [initial] = useState(() => splitInitialRef(value))
  const [crumbs, setCrumbs] = useState<Crumb[]>(initial.crumbs)
  // Selected row (full ref, file or folder), or null = the folder
  // currently browsed is the sync root. One pane's selection never
  // touches the other pane's.
  const [selectedRef, setSelectedRef] = useState<string | null>(initial.selected)
  const [localAbs, setLocalAbs] = useState<string>(isLocalInit ? initial.localAbs : '/')
  const [localInput, setLocalInput] = useState<string>(isLocalInit ? initial.localAbs : '/')
  // Multi-select: entries checked for the batch (display refs).
  // Persists across navigation inside this pane (entries are full
  // refs); cleared when the endpoint (mount) changes, since the
  // refs belong to the old mount. Editing an existing job starts
  // empty — a saved job has no multi-select.
  const [multi, setMulti] = useState<{ ref: string; label: string; isDir: boolean }[]>([])
  // Shift range anchor: the last row clicked (checkbox or row).
  const lastAnchorRef = useRef<string | null>(null)
  const [nodes, setNodes] = useState<Node[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // 新建文件夹（v0.72.31）：在当前浏览目录下建，弹窗与
  // FileBrowser 同款；建好刷新本栏并选中新文件夹。
  const [newFolderOpen, setNewFolderOpen] = useState(false)
  const [newFolderName, setNewFolderName] = useState('')
  const [newFolderError, setNewFolderError] = useState<string | null>(null)
  const [newFolderBusy, setNewFolderBusy] = useState(false)
  const [newFolderClosing, requestNewFolderClose, resetNewFolderClose] = useClosing(() => setNewFolderOpen(false))
  const onChangeRef = useRef(onChange)
  onChangeRef.current = onChange

  const mount = endpoint === 'local' ? null : mounts.find((m) => m.id === endpoint) ?? null
  // 网盘说明（v0.72.72）：栏头问号悬停展示当前选中网盘的
  // 同步限制说明，内容随选中网盘类型变化（lib/providerNotes
  // 按 kind 索引）；未知 kind 不显示入口。
  const providerNote = providerNotes[endpoint === 'local' ? 'local' : mount?.provider ?? '']
  // The folder currently browsed: mount root / crumb ref / local abs path.
  const currentRef = endpoint === 'local' ? `local://${localAbs}` : crumbs.length > 0 ? crumbs[crumbs.length - 1].ref : mount?.rootRef ?? ''
  // The sync root is the selected row when one is picked, otherwise
  // the folder being browsed (the old "navigation is selection"
  // rule, now visible instead of implicit — the user always sees
  // which path the task will use).
  const effectiveRef = selectedRef ?? currentRef
  // The full ref of a row, for selection identity: local rows are
  // absolute 'local://' paths, cloud rows are driver refs.
  const rowRefOf = (n: Node): string =>
    endpoint === 'local' ? `local://${localAbs === '/' ? `/${n.name}` : `${localAbs}/${n.name}`}` : refOf(n)
  // Selected-root summary shows NAMES, never the ref: for Drive
  // the ref is a bare file ID. The name comes from the selected
  // row itself; before the listing loads (editing a saved ID-ref
  // job) fall back to the ref's last segment unless that segment
  // is ID-shaped, in which case say so generically rather than
  // printing the ID.
  const selectedNode = selectedRef ? nodes.find((n) => rowRefOf(n) === selectedRef) : undefined
  const selectedSeg = selectedRef ? selectedRef.replace(/\/+$/, '').split('/').pop() ?? '' : ''
  const selectedName = selectedNode?.name ?? (looksLikeDriveID(selectedSeg) ? '已选项目' : selectedSeg)
  const crumbName = (c: Crumb) => (looksLikeDriveID(c.name) ? '…' : c.name)
  const browsedPath =
    endpoint === 'local'
      ? `本地 ${localAbs}`
      : `${mount?.displayName ?? ''}${crumbs.length > 0 ? ' / ' + crumbs.map(crumbName).join(' / ') : ''}`
  const displayPath =
    selectedRef == null
      ? browsedPath
      : endpoint === 'local'
        ? `本地 ${selectedRef.replace(/^local:\/\//, '')}`
        : `${browsedPath} / ${selectedName}`

  const load = useCallback(async (mountId: string, ref: string, quiet = false): Promise<Node[]> => {
    if (!quiet) setLoading(true)
    setError(null)
    try {
      const list = await api.browse(mountId, ref)
      setNodes(list)
      return list
    } catch (e) {
      if (!quiet) setNodes([])
      setError(friendlyError(e))
      return []
    } finally {
      if (!quiet) setLoading(false)
    }
  }, [])

  // Load whenever the browsed folder changes.
  useEffect(() => {
    void load(endpoint, currentRef)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [endpoint, currentRef, load])

  // Editing a saved job whose ref is ID-rooted ("<ID>/sub")
  // splits into a crumb named by the raw ID. Resolve its real
  // name once from the mount-root listing (the row whose ref is
  // that ID) so crumbs/summary never print the ID. Best-effort:
  // on failure the crumb shows '…' via crumbName.
  const crumbNameFixedRef = useRef(false)
  useEffect(() => {
    if (crumbNameFixedRef.current || endpoint === 'local') return
    const first = crumbs[0]
    if (!first || !looksLikeDriveID(first.name)) return
    crumbNameFixedRef.current = true
    void (async () => {
      try {
        const rootList = await api.browse(endpoint, mount?.rootRef ?? '')
        const row = rootList.find((n) => refOf(n) === first.ref)
        if (row) setCrumbs((prev) => prev.map((c, i) => (i === 0 ? { ...c, name: row.name } : c)))
      } catch {
        // 保持 '…' 占位，不打扰。
      }
    })()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [endpoint])

  // Browse 暖缓存立即返回旧列表、后台刷新完发
  // browse.refreshed（v0.22.0 机制，FileBrowser 一直在听）；
  // DualPane 以前没听，所以新建文件夹后 load 拿到的是建
  // 之前缓存的列表，新文件夹不出现（v0.72.32 修）。事件
  // 到达后读已刷新的缓存静默换列表；若正等新建的文件夹
  // 出现（pendingNewFolderRef），找到就选中它。
  const pendingNewFolderRef = useRef<{ mountId: string; ref: string; name: string } | null>(null)
  const endpointRef = useRef(endpoint)
  endpointRef.current = endpoint
  const currentRefRef = useRef(currentRef)
  currentRefRef.current = currentRef
  const localAbsRef = useRef(localAbs)
  localAbsRef.current = localAbs
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (ev.type !== 'browse.refreshed') return
        const evMountId = ev.mountId ?? ''
        const evRef = ev.ref ?? ''
        if (evMountId !== endpointRef.current || evRef !== currentRefRef.current) return
        void (async () => {
          try {
            const fresh = await api.browseCached(evMountId, evRef)
            if (evMountId !== endpointRef.current || evRef !== currentRefRef.current) return
            setNodes(fresh)
            setError(null)
            const pending = pendingNewFolderRef.current
            if (pending && pending.mountId === evMountId && pending.ref === evRef) {
              const created = fresh.find((n) => n.isDir && n.name === pending.name)
              if (created) {
                pendingNewFolderRef.current = null
                const r =
                  evMountId === 'local'
                    ? `local://${localAbsRef.current === '/' ? `/${created.name}` : `${localAbsRef.current}/${created.name}`}`
                    : refOf(created)
                setSelectedRef(r)
                setMulti([])
                lastAnchorRef.current = r
              }
            }
          } catch {
            // 缓存读失败就保留旧列表，下次导航/刷新再说。
          }
        })()
      })
    } catch {
      // 非桌面窗口没有事件源；新建后的轮询兜底仍在。
    }
    return () => {
      off?.()
    }
  }, [])

  // Report the effective sync root whenever it changes: the
  // selected row, or the folder being browsed when nothing is
  // selected. The parent's task always uses exactly this ref.
  // The multi-select list rides along: the parent reads it for
  // batch creation, and an empty list reports as undefined (no
  // multi-select) rather than an empty array.
  //
  // picked rides along too: true once the user has explicitly
  // chosen something on this side — a clicked row (selectedRef),
  // a folder entered by double-click (crumbs / localAbs off the
  // root), or multi-selected entries. Untouched at the mount root
  // reports false: the ref is only the default root, not a
  // choice, and the parent must not mistake it for one (the
  // editor gates its auto-preview on this). Editing an existing
  // job reports picked=true whenever its saved ref is off the
  // root, via the initial crumbs/selected split above.
  const picked = selectedRef !== null || crumbs.length > 0 || multi.length > 0 || (endpoint === 'local' && localAbs !== '/')
  const reportedRef = useRef<string | null>(null)
  useEffect(() => {
    const sel: SideSel = { mountId: endpoint, ref: effectiveRef, label: displayPath, multi: multi.length > 0 ? multi : undefined, picked }
    const key = `${sel.mountId}|${sel.ref}|${multi.map((m) => m.ref).join(',')}|${picked}`
    if (reportedRef.current !== key) {
      reportedRef.current = key
      onChangeRef.current(sel)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [endpoint, currentRef, selectedRef, displayPath, multi, picked])

  const pickEndpoint = (ep: string) => {
    setEndpoint(ep)
    setCrumbs([])
    setSelectedRef(null)
    // The multi-select belongs to the old mount's tree.
    setMulti([])
    lastAnchorRef.current = null
    if (ep === 'local') {
      setLocalAbs('/')
      setLocalInput('/')
    }
  }

  // SearchableSelect 输字时也会调 onChange（筛选项），只有值
  // 是已知的网盘/本地、且与当前不同时才算真的换了端点。
  const commitEndpoint = (v: string) => {
    if (v === endpoint) return
    if (v === 'local' || mounts.some((m) => m.id === v)) pickEndpoint(v)
  }

  const goLocal = () => {
    const p = localInput.trim() || '/'
    setLocalAbs(p.startsWith('/') ? p : `/${p}`)
    setSelectedRef(null)
  }

  // 本地文件夹（v0.56.0）：原生文件夹选择器（DesktopService.
  // PickFolders，可多选，取第一个），选完直接跳到该文件夹，
  // 不用再点“前往”。取消返回空数组，什么都不做。
  const pickLocal = async () => {
    if (!isDesktopShell()) {
      setError('选择文件夹仅在 ZyDrive 桌面窗口中可用。')
      return
    }
    try {
      const paths = await api.pickFolders()
      if (paths.length > 0) {
        const p = paths[0]
        setLocalInput(p)
        setLocalAbs(p.startsWith('/') ? p : `/${p}`)
        setSelectedRef(null)
      }
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  // Single click selects a row (file or folder) as the sync root
  // and clears any multi-select: one click = one selection.
  // Double-click on a folder still enters it (and clears the row
  // selection: the folder just entered becomes the root).
  const selectSingle = (n: Node) => {
    const r = rowRefOf(n)
    lastAnchorRef.current = r
    setSelectedRef(r)
    setMulti([])
  }

  // Row click (v0.50.0): plain click = single-select the row as
  // the sync root (clears other selections); Ctrl or Cmd+click
  // toggles just this row in the multi-select; Shift+click adds
  // the range from the last clicked row. Mac 上 Ctrl+点会触发右
  // 键菜单，所以 Cmd（metaKey）也要认，两边行为一致。
  const handleRowClick = (n: Node, e: React.MouseEvent) => {
    if (e.shiftKey) {
      toggleRow(n, true)
      return
    }
    if (e.ctrlKey || e.metaKey) {
      toggleRow(n, false)
      return
    }
    selectSingle(n)
  }

  // Multi-select toggle (v0.50.0: Ctrl/Cmd+click a row toggles
  // just that row; Shift+click adds the range — the checkbox is
  // gone, the row itself is the control). A folder entry is
  // recursive: it contains all its contents, stated in the
  // summary line and the row title.
  const toggleRow = (n: Node, shiftKey: boolean) => {
    const rowRef = rowRefOf(n)
    if (shiftKey && lastAnchorRef.current) {
      const anchorIdx = nodes.findIndex((x) => rowRefOf(x) === lastAnchorRef.current)
      const curIdx = nodes.findIndex((x) => rowRefOf(x) === rowRef)
      if (anchorIdx >= 0 && curIdx >= 0) {
        const [lo, hi] = anchorIdx < curIdx ? [anchorIdx, curIdx] : [curIdx, anchorIdx]
        setMulti((prev) => {
          const next = [...prev]
          for (let i = lo; i <= hi; i++) {
            const r = rowRefOf(nodes[i])
            if (!next.some((m) => m.ref === r)) next.push({ ref: r, label: nodes[i].name, isDir: nodes[i].isDir })
          }
          return next
        })
        lastAnchorRef.current = rowRef
        return
      }
    }
    lastAnchorRef.current = rowRef
    setMulti((prev) => {
      const idx = prev.findIndex((m) => m.ref === rowRef)
      if (idx >= 0) return prev.filter((m) => m.ref !== rowRef)
      return [...prev, { ref: rowRef, label: n.name, isDir: n.isDir }]
    })
  }

  // "全选本页": toggles the rows on the current page only (the
  // list is paged by the backend; selecting the whole tree is
  // what the sync root is for).
  const pageEntries = nodes.map((n) => ({ ref: rowRefOf(n), label: n.name, isDir: n.isDir }))
  const allPageSelected = nodes.length > 0 && nodes.every((n) => multi.some((m) => m.ref === rowRefOf(n)))
  const toggleAllPage = () => {
    if (allPageSelected) {
      setMulti((prev) => prev.filter((m) => !pageEntries.some((p) => p.ref === m.ref)))
    } else {
      setMulti((prev) => [...prev, ...pageEntries.filter((p) => !prev.some((m) => m.ref === p.ref))])
    }
  }
  const clearMulti = () => setMulti([])

  const enterFolder = (n: Node) => {
    if (!n.isDir) return
    setSelectedRef(null)
    if (endpoint === 'local') {
      setLocalAbs(localAbs === '/' ? `/${n.name}` : `${localAbs}/${n.name}`)
    } else {
      setCrumbs([...crumbs, { name: n.name, ref: refOf(n) }])
    }
  }

  // 新建文件夹（v0.72.31）：名字拼到当前目录 ref 上调
  // api.mkdir，与 FileBrowser/UploadTargetDialog 同一拼法；
  // 本地栏走 'local' 伪挂载，ref 是 local:// 绝对路径。
  // 建好刷新本栏，并按名字找到新行直接选中作同步根目录
  // （id 型网盘刷新后的行 ref 与拼出的路径不同，按名找）。
  const handleNewFolderConfirm = async () => {
    if (newFolderBusy) return
    const name = newFolderName.trim().replace(/^\/+|\/+$/g, '')
    const nameErr = validateName(name, mount?.caps)
    if (nameErr) {
      setNewFolderError(nameErr)
      return
    }
    const target =
      endpoint === 'local'
        ? `local://${localAbs === '/' ? `/${name}` : `${localAbs}/${name}`}`
        : currentRef
          ? `${currentRef}/${name}`
          : name
    setNewFolderBusy(true)
    setNewFolderError(null)
    try {
      await api.mkdir(endpoint, target)
      requestNewFolderClose()
      setNewFolderName('')
      // Browse 暖缓存先给旧列表、后台刷新后发事件（见上
      // browse.refreshed 监听）：先记下等谁出现，事件到达
      // 时选中；同时轮询兜底——建之前已在飞的后台刷新可
      // 能列的是建之前的目录、且 load 撞上在飞刷新不会再
      // 触发新的，靠间隔重试 load 把刷新重新触发起来。
      pendingNewFolderRef.current = { mountId: endpoint, ref: currentRef, name }
      const list = await load(endpoint, currentRef, true)
      const created = list.find((n) => n.isDir && n.name === name)
      if (created) {
        pendingNewFolderRef.current = null
        setSelectedRef(rowRefOf(created))
        setMulti([])
        lastAnchorRef.current = rowRefOf(created)
      } else {
        for (let i = 0; i < 8 && pendingNewFolderRef.current; i++) {
          await new Promise((r) => setTimeout(r, 800))
          if (!pendingNewFolderRef.current) break
          if (endpointRef.current !== endpoint || currentRefRef.current !== currentRef) {
            pendingNewFolderRef.current = null
            break
          }
          const fresh = await load(endpoint, currentRef, true)
          const found = fresh.find((n) => n.isDir && n.name === name)
          if (found) {
            pendingNewFolderRef.current = null
            setSelectedRef(rowRefOf(found))
            setMulti([])
            lastAnchorRef.current = rowRefOf(found)
          }
        }
        pendingNewFolderRef.current = null
      }
    } catch (e) {
      setNewFolderError(friendlyError(e))
    } finally {
      setNewFolderBusy(false)
    }
  }

  const parentAbs = localAbs === '/' ? null : localAbs.slice(0, localAbs.lastIndexOf('/')) || '/'

  return (
    <div className="pane">
      <div className="pane-head">
        <span className="pane-head-label">
          {label === '源' ? <IconUpload size={17} /> : <IconDownload size={17} />}
          {label}
        </span>
        {/* 端点选择框（v0.50.0）：Drime 样式的 SearchableSelect
            （输入框 + 自定义下拉卡片），不再用原生 <select>——
            原生下拉弹出的列表是浏览器默认样式，改不掉。showLabel：
            框里显示网盘名，不显示 mount-xxx 机器 id。 */}
        <div style={{ flex: 1, minWidth: 0 }}>
          <SearchableSelect
            value={endpoint}
            onChange={commitEndpoint}
            options={[
              ...mounts.map((m) => ({
                value: m.id,
                label: `${m.displayName}（${m.provider}）`,
                keywords: m.provider,
                icon: <BrandLogo provider={m.provider} endpointHost={m.endpointHost} size={18} />,
              })),
              { value: 'local', label: '本地文件夹', keywords: 'local 本地', icon: <BrandLogo provider="local" size={18} /> },
            ]}
            placeholder="选择网盘，输字可筛"
            showLabel
            ariaLabel={`${label}网盘`}
          />
        </div>
        {providerNote && (
          <span className="provider-note" tabIndex={0} role="note" aria-label={providerNote.title}>
            <IconHelp size={17} />
            <span className="provider-note-tip" role="tooltip">
              <span className="provider-note-title">{providerNote.title}</span>
              {providerNote.lines.map((line) => (
                <span key={line} className="provider-note-line">
                  {line}
                </span>
              ))}
            </span>
          </span>
        )}
      </div>

      {endpoint === 'local' ? (
        <div style={{ display: 'flex', gap: 6, marginTop: 8 }}>
          <input
            className="input"
            value={localInput}
            onChange={(e) => setLocalInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') goLocal()
            }}
            placeholder="/Users/你的名字/照片"
            aria-label="本地文件夹路径"
          />
          <button className="btn" onClick={() => void pickLocal()}>
            选择文件夹
          </button>
          <button className="btn" onClick={goLocal}>
            前往
          </button>
        </div>
      ) : (
        <div className="crumbs" style={{ margin: '8px 0 0' }}>
          <button
            onClick={() => {
              setCrumbs([])
              setSelectedRef(null)
            }}
            disabled={crumbs.length === 0}
            style={{ fontWeight: 400 }}
          >
            {mount?.displayName ?? '根目录'}
          </button>
          {crumbs.map((c, i) => (
            <span key={`${c.ref}-${i}`} style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
              <span className="crumb-sep">/</span>
              <button
                onClick={() => {
                  setCrumbs(crumbs.slice(0, i + 1))
                  setSelectedRef(null)
                }}
              >
                {crumbName(c)}
              </button>
            </span>
          ))}
        </div>
      )}

      <p className="pane-selected-path">
        已选同步根目录：{displayPath}
        {selectedRef == null && multi.length === 0 && '（当前文件夹）'}
        {endpoint === 'local' && '（本地端只能在本机执行）'}
      </p>
      {/* v0.53.0（方案 B）：多选时回显行明确写清——差异预览
          只对应单选根（当前文件夹或单选的那一行），批量创
          建的任务只含下面已选的项，不含它。 */}
      {multi.length > 0 && (
        <p className="muted" style={{ fontSize: 12, margin: '4px 0 0', wordBreak: 'break-all' }}>
          预览仅对应{displayPath}；批量创建的 {multi.length} 个任务只含下面已选的项，不含它。
        </p>
      )}

      {/* Multi-select bar: select-all-this-page + the batch list.
          "全选本页" is a plain button now (v0.50.0: no checkboxes
          left in this pane) — it toggles the current page's rows
          in/out of the multi-select. */}
      <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 8 }}>
        <button className="btn btn-sm" disabled={nodes.length === 0} onClick={toggleAllPage} aria-pressed={allPageSelected}>
          {allPageSelected ? '取消全选' : '全选本页'}
        </button>
        <button
          className="btn btn-sm"
          onClick={() => {
            resetNewFolderClose()
            setNewFolderError(null)
            setNewFolderOpen(true)
          }}
        >
          新建文件夹
        </button>
        <span className="muted" style={{ fontSize: 12 }}>
          单击选中一行，按住 Ctrl 或 Cmd 点多选，Shift 连选；文件夹包含其下全部内容
        </span>
      </div>
      {multi.length > 0 && (
        <div style={{ marginTop: 4 }}>
          <p style={{ fontSize: 12, margin: 0 }}>
            已选 {multi.length} 项{multi.some((m) => m.isDir) ? '（文件夹包含其下全部内容）' : ''}
            <button className="btn btn-sm" style={{ marginLeft: 8 }} onClick={clearMulti}>
              清空选择
            </button>
          </p>
          <p
            className="muted"
            style={{ fontSize: 12, margin: '2px 0 0', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
            title={multi.map((m) => m.label).join('、')}
          >
            {multi.map((m) => m.label).join('、')}
          </p>
        </div>
      )}

      {error ? (
        <div className="pane-list">
          <div className="error-box">
            {error}
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" onClick={() => void load(endpoint, currentRef)}>
                重试
              </button>
            </div>
          </div>
        </div>
      ) : loading ? (
        <div className="pane-list" aria-label="正在加载文件夹">
          {[0, 1, 2, 3].map((i) => (
            <div key={i} style={{ display: 'flex', gap: 8, alignItems: 'center', padding: '8px 0' }}>
              <Skeleton height={14} width={14} />
              <Skeleton height={14} width={`${60 - i * 8}%`} />
            </div>
          ))}
        </div>
      ) : (
        <div className="pane-list" role="listbox" aria-label={`${label}文件夹列表`} aria-multiselectable="true">
          {endpoint === 'local' && parentAbs !== null && (
            <div
              className="pane-row"
              role="option"
              aria-selected="false"
              aria-label="上一级文件夹"
              tabIndex={-1}
              onClick={() => {
                setLocalAbs(parentAbs)
                setSelectedRef(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault()
                  setLocalAbs(parentAbs)
                  setSelectedRef(null)
                } else if (e.key === 'ArrowDown') {
                  e.preventDefault()
                  e.currentTarget.parentElement?.querySelector<HTMLElement>('.pane-row[data-pane-idx="0"]')?.focus()
                }
              }}
            >
              <span className="file-icon" aria-hidden>
                <OpenedFolderIcon />
              </span>
              ..
            </div>
          )}
          {nodes.length === 0 && <p className="muted">这个文件夹是空的。</p>}
          {nodes.map((n, i) => {
            const rowRef = endpoint === 'local' ? `local://${localAbs === '/' ? `/${n.name}` : `${localAbs}/${n.name}`}` : refOf(n)
            const selected = selectedRef === rowRef
            const isMulti = multi.some((m) => m.ref === rowRef)
            // v0.53.0（方案 B）：根行淡蓝（.root-selected），
            // 多选行品牌绿（.selected）；一行同时是根又在多
            // 选里时按多选算，只给绿。
            const isSelected = selected || isMulti
            const rowClass = isMulti ? ' selected' : selected ? ' root-selected' : ''
            return (
              <div
                key={refOf(n)}
                data-pane-idx={i}
                className={`pane-row stagger-item${rowClass}`}
                style={staggerStyle(i)}
                role="option"
                aria-selected={isSelected}
                aria-label={`${n.name}${n.isDir ? '，文件夹' : ''}`}
                tabIndex={isSelected || (i === 0 && !nodes.some((x) => selectedRef === rowRefOf(x) || multi.some((m) => m.ref === rowRefOf(x)))) ? 0 : -1}
                title={n.isDir ? '双击进入' : undefined}
                onClick={(e) => handleRowClick(n, e)}
                onDoubleClick={() => enterFolder(n)}
                onKeyDown={(e) => {
                  // 批2 双栏键盘：上下移动并选中作同步根，
                  // Shift+上下连选进多选，⌘/Ctrl+空格增减
                  // 多选，回车进文件夹（文件回车=选中），
                  // 空格选中。locked 时整栏 inert，不会到这。
                  if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Home' || e.key === 'End') {
                    e.preventDefault()
                    e.stopPropagation()
                    const targetIdx =
                      e.key === 'Home' ? 0
                      : e.key === 'End' ? nodes.length - 1
                      : Math.min(nodes.length - 1, Math.max(0, i + (e.key === 'ArrowDown' ? 1 : -1)))
                    const target = nodes[targetIdx]
                    if (!target) return
                    if (e.shiftKey) toggleRow(target, true)
                    else selectSingle(target)
                    e.currentTarget.parentElement
                      ?.querySelector<HTMLElement>(`.pane-row[data-pane-idx="${targetIdx}"]`)
                      ?.focus()
                  } else if (e.key === 'Enter') {
                    e.preventDefault()
                    if (n.isDir) enterFolder(n)
                    else selectSingle(n)
                  } else if (e.key === ' ') {
                    e.preventDefault()
                    if (e.metaKey || e.ctrlKey) toggleRow(n, false)
                    else selectSingle(n)
                  }
                }}
              >
                <span className="file-icon" aria-hidden>
                  <FileTypeIcon name={n.name} isDir={n.isDir} />
                </span>
                <span style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{n.name}</span>
                {!n.isDir && <span className="muted" style={{ fontSize: 12 }}>{formatSize(n.size)}</span>}
                {n.isDir && <span className="muted">›</span>}
              </div>
            )
          })}
        </div>
      )}

      {/* v0.53.0：每栏底部“用当前文件夹”（Demo v8 同款）——
          清掉行选中与多选，同步根回到正在浏览的文件夹。 */}
      <div style={{ marginTop: 'auto', paddingTop: 8 }}>
        <button
          className="btn btn-sm"
          onClick={() => {
            setSelectedRef(null)
            setMulti([])
          }}
        >
          用当前文件夹
        </button>
      </div>

      {newFolderOpen && (
        <Dialog closing={newFolderClosing} busy={newFolderBusy} onClose={requestNewFolderClose}>
          <div className={`dialog${newFolderClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>新建文件夹</h1>
            <p className="muted" style={{ margin: '0 0 12px', wordBreak: 'break-all' }}>
              在{browsedPath}里新建，建好自动选中它。
            </p>
            <input
              autoFocus
              className="input"
              value={newFolderName}
              onChange={(e) => {
                setNewFolderName(e.target.value)
                setNewFolderError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void handleNewFolderConfirm()
              }}
              placeholder="文件夹名（不能含 /）"
              aria-label="文件夹名"
            />
            {nameRuleHint(mount?.caps) && <p className="muted" style={{ margin: '8px 0 0', fontSize: 13 }}>{nameRuleHint(mount?.caps)}</p>}
            {newFolderError && <div className="error-box" style={{ marginTop: 8 }}>{newFolderError}</div>}
            <div className="dialog-actions">
              <button className="btn" onClick={requestNewFolderClose}>取消</button>
              <button className="btn-primary" disabled={newFolderBusy || newFolderName.trim().length === 0} onClick={() => void handleNewFolderConfirm()}>
                {newFolderBusy ? '新建中…' : '确定'}
              </button>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  )
}
