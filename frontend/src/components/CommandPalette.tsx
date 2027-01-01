// SPDX-License-Identifier: MIT
// CommandPalette — Ctrl+K. Cross-mount search (roadmap §21,
// v0.21.0): one query covers every mounted drive via
// api.searchAll; results are grouped per drive, and each group
// header says where its results came from (live search vs the
// local filename index, which may be incomplete) and whether
// that drive hit rate limiting. It never shows invented results.
//
// Honest copy: only filename search is promised — content
// search is not claimed anywhere (audit §1.1: the old "搜索全部
// 网盘" placeholder lied, because the palette only searched the
// active mount; now the search really is cross-mount, and the
// placeholder says filenames).
//
// v0.15.0: live search, arrow-key navigation (↑/↓ + Enter to
// open), match highlighting (<mark> on the hit substring), and
// size/date per result. v0.21.0: 400ms debounce (was 150ms),
// stale-response guard kept (a slower earlier response never
// overwrites a newer one), per-group source + rate-limit notes,
// honest empty state naming the drives searched.
import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import type { Mount } from '../rpc'
import { api, friendlyError, type SearchGroup } from '../api/client'
import { formatSize, formatTime } from '../lib/format'
import { useClosing } from './motion'
import { FileTypeIcon } from './icons'
import TypePill from './TypePill'
import Dialog from './Dialog'

export interface PaletteResult {
  name: string
  path: string
  ref: string
  isDir: boolean
  size: number
  modTime: string
}

// highlight wraps the matched substring in <mark>
// (case-insensitive; the query is escaped before becoming a RegExp,
// so a query like "a+b" never breaks the pattern).
function highlight(name: string, query: string): ReactNode {
  const q = query.trim()
  if (!q) return name
  const escaped = q.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const parts = name.split(new RegExp(`(${escaped})`, 'ig'))
  return parts.map((p, i) =>
    p.toLowerCase() === q.toLowerCase() ? <mark key={i}>{p}</mark> : <span key={i}>{p}</span>,
  )
}

function toPaletteResult(n: SearchGroup['nodes'][number]): PaletteResult {
  return {
    name: n.name,
    path: n.path,
    ref: n.ref || n.path,
    isDir: n.isDir,
    size: n.size,
    modTime: n.modTime ?? '',
  }
}

// sourceLabel says, in plain words, where one group's results
// came from. "本地索引" always carries "可能不全": the local
// index is a background crawl, so a miss there does not mean
// the file does not exist. Rate limiting is NOT "已关" (S12):
// the switch is still on, the server throttled the mount this
// session, and live search resumes after a restart.
// v0.53.0: the rate-limit sentence lives in exactly one place —
// the red paragraph under the group header (see below) — so
// this label no longer repeats it.
function sourceLabel(g: SearchGroup): string {
  if (!g.liveSupported) return '仅本地索引'
  if (g.source === 'live') return '实时搜索'
  return g.liveEnabled ? '本地索引 · 可能不全' : '本地索引 · 实时搜索已关'
}

export default function CommandPalette({
  mounts,
  activeMount,
  onClose,
  onPick,
}: {
  mounts: Mount[]
  // v0.53.0：搜索范围切换的“当前网盘”——App 传正在浏览的
  // 盘。没有当前盘时切换按钮禁用，只能搜全部。
  activeMount?: Mount | null
  onClose: () => void
  onPick: (mount: Mount, result: PaletteResult) => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [query, setQuery] = useState('')
  // 搜索范围（v0.53.0）：全部网盘走 api.searchAll，当前网盘
  // 走已有的单盘 api.search。
  const [scope, setScope] = useState<'all' | 'current'>('all')
  const currentMount = scope === 'current' ? (activeMount ?? null) : null
  const [groups, setGroups] = useState<SearchGroup[]>([])
  const [masterLiveEnabled, setMasterLiveEnabled] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [searching, setSearching] = useState(false)
  const [searched, setSearched] = useState(false)
  const [activeIdx, setActiveIdx] = useState(0)
  // Stale-response guard: every search gets a sequence number; a
  // slower earlier response never overwrites a newer one.
  const searchSeq = useRef(0)
  const debounceTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // #15: the in-flight search's AbortController. The bridge aborts the
  // Go call's context when the signal fires, so a superseded
  // search stops on the backend too — the seq guard alone only
  // hid its result while the call kept running (and kept holding
  // a search semaphore slot).
  const searchAbort = useRef<AbortController | null>(null)
  // The query the last started search actually ran for. Enter opens
  // the highlighted result only when the results match the current
  // input; otherwise it searches immediately instead of opening a
  // stale result.
  const lastSearchedQuery = useRef('')

  // Flat list for ↑/↓ navigation across groups: each entry
  // remembers its group so Enter can resolve the mount.
  const flat = useMemo(
    () =>
      groups.flatMap((g) =>
        (g.nodes ?? []).map((n) => ({ group: g, result: toPaletteResult(n) })),
      ),
    [groups],
  )
  const totalResults = flat.length

  const run = async (q: string) => {
    const query = q.trim()
    if (mounts.length === 0 || !query) return
    lastSearchedQuery.current = query
    const seq = ++searchSeq.current
    // #15: a new search cancels the previous one in flight — the
    // backend call is aborted, not just its display discarded.
    searchAbort.current?.abort()
    const controller = new AbortController()
    searchAbort.current = controller
    setSearching(true)
    setError(null)
    try {
      if (currentMount) {
        // 当前网盘：单盘搜索，结果包成一个 SearchGroup 复用
        // 下面的渲染；localOnly 时来源标本地索引。
        const res = await api.search(currentMount.id, query, controller.signal)
        if (seq !== searchSeq.current) return
        setGroups([
          {
            mountId: currentMount.id,
            displayName: currentMount.displayName,
            provider: currentMount.provider,
            liveSupported: !(res?.localOnly ?? false),
            liveEnabled: true,
            source: res?.localOnly ? 'local' : 'live',
            rateLimited: false,
            nodes: res?.nodes ?? [],
          },
        ])
        setMasterLiveEnabled(true)
      } else {
        const res = await api.searchAll(query, controller.signal)
        if (seq !== searchSeq.current) return
        setGroups(res?.groups ?? [])
        setMasterLiveEnabled(res?.masterLiveEnabled ?? true)
      }
      setSearched(true)
      setActiveIdx(0)
    } catch (e) {
      // Aborted by a newer search / by closing the palette: the
      // replacement (or the close) owns the UI now, so an abort
      // is never an error to show.
      if (controller.signal.aborted || (e instanceof Error && e.name === 'AbortError')) return
      if (seq !== searchSeq.current) return
      setError(friendlyError(e))
      setGroups([])
      setSearched(true)
    } finally {
      if (seq === searchSeq.current) setSearching(false)
    }
  }

  // Unmount (the palette closes) cancels any in-flight search.
  useEffect(
    () => () => {
      searchAbort.current?.abort()
    },
    [],
  )

  // 搜索依赖只认盘 id 集合，不认 mounts 数组身份：启动期
  // 800ms 轮询每轮都换新数组，身份变化会反复 abort 正在跑
  // 的搜索、重启防抖，搜索永远出不来。新盘加入（id 集合
  // 变）仍会重搜，能搜到新盘。
  const mountIdsKey = mounts.map((m) => m.id).join('\n')
  const currentMountId = currentMount?.id ?? null

  // Live search: 400ms after the user stops typing (roadmap §21
  // rate guard — no duplicate queries on fast continuous input).
  useEffect(() => {
    if (debounceTimer.current) clearTimeout(debounceTimer.current)
    const q = query.trim()
    if (mounts.length === 0 || !q) {
      lastSearchedQuery.current = ''
      setGroups([])
      setError(null)
      setSearching(false)
      setSearched(false)
      return
    }
    debounceTimer.current = setTimeout(() => void run(q), 400)
    return () => {
      if (debounceTimer.current) clearTimeout(debounceTimer.current)
      // #15: the query changed while a search was still running —
      // cancel it now instead of letting it run to completion
      // behind the debounce.
      searchAbort.current?.abort()
    }
    // run reads the query through its argument; only the query,
    // the scope and the mount id set restart the timer.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [query, mountIdsKey, scope, currentMountId])

  // Closing the palette cancels any in-flight search at once
  // (#15) — not only when the component unmounts after the
  // closing animation.
  const closePalette = () => {
    searchAbort.current?.abort()
    requestClose()
  }

  const pickFlat = (idx: number) => {
    const entry = flat[idx]
    if (!entry) return
    const mount = mounts.find((m) => m.id === entry.group.mountId)
    if (!mount) return
    // #4: the whole result goes to App — it needs the path and
    // isDir, not just the ref, to open the file's directory (and
    // to enter a folder hit directly).
    onPick(mount, entry.result)
    closePalette()
  }

  const pickActive = () => pickFlat(activeIdx)

  // The results area is height-capped and scrolls (tokens.css
  // .palette-results); keep the ↑/↓ highlight inside it.
  const resultsRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
    resultsRef.current
      ?.querySelector(`[data-palette-idx="${activeIdx}"]`)
      ?.scrollIntoView({ block: 'nearest' })
  }, [activeIdx, groups])

  return (
    <Dialog closing={closing} label="搜索全部网盘" onClose={closePalette}>
      <div
        className={`palette${closing ? ' closing' : ''}`}
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => {
          // 批2：焦点不在输入框（Tab 到范围按钮等）时上下键
          // 照样选结果、回车打开；Esc 由 Dialog 壳全局处理。
          if ((e.target as HTMLElement).tagName === 'INPUT') return
          if (e.key === 'ArrowDown') {
            e.preventDefault()
            setActiveIdx((i) => (totalResults === 0 ? 0 : Math.min(i + 1, totalResults - 1)))
          } else if (e.key === 'ArrowUp') {
            e.preventDefault()
            setActiveIdx((i) => Math.max(i - 1, 0))
          } else if (e.key === 'Enter' && (e.target as HTMLElement).tagName !== 'BUTTON') {
            if (totalResults > 0 && query.trim() === lastSearchedQuery.current) pickActive()
          }
        }}
      >
        {/* 搜索范围（v0.53.0）：当前网盘 / 全部网盘。没有当前
            盘时“当前网盘”禁用。 */}
        <div style={{ display: 'flex', gap: 8, marginBottom: 12 }} role="group" aria-label="搜索范围">
          <button
            type="button"
            className={`plan-chip${scope === 'all' ? ' active' : ''}`}
            aria-pressed={scope === 'all'}
            onClick={() => setScope('all')}
          >
            全部网盘
          </button>
          <button
            type="button"
            className={`plan-chip${scope === 'current' ? ' active' : ''}`}
            aria-pressed={scope === 'current'}
            disabled={!activeMount}
            title={activeMount ? undefined : '先在文件浏览里选一张网盘'}
            onClick={() => setScope('current')}
          >
            当前网盘{activeMount ? `（${activeMount.displayName}）` : ''}
          </button>
        </div>
        <input
          className="input"
          autoFocus
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'ArrowDown') {
              e.preventDefault()
              setActiveIdx((i) => (totalResults === 0 ? 0 : Math.min(i + 1, totalResults - 1)))
            } else if (e.key === 'ArrowUp') {
              e.preventDefault()
              setActiveIdx((i) => Math.max(i - 1, 0))
            } else if (e.key === 'Enter') {
              if (totalResults > 0 && query.trim() === lastSearchedQuery.current) pickActive()
              else void run(query)
            } else if (e.key === 'Escape') closePalette()
          }}
          placeholder={
            mounts.length === 0
              ? '先添加一个网盘才能搜索'
              : currentMount
                ? `搜索 ${currentMount.displayName} 的文件名…`
                : '搜索全部网盘的文件名…'
          }
        />
        <div className="palette-results" ref={resultsRef}>
          {mounts.length === 0 && <p className="muted">还没有网盘。先添加网盘，再回来搜索。</p>}
          {mounts.length > 0 && !query.trim() && (
            <p className="muted">
              只搜文件名，不搜文件内容；{currentMount ? `这次只搜 ${currentMount.displayName}。` : '一次覆盖全部已挂载的网盘。'}
            </p>
          )}
          {searching && <p className="muted">搜索中…</p>}
          {error && <div className="error-box">{error}</div>}
          {searched && !searching && !error && !masterLiveEnabled && (
            <p className="muted">跨盘实时搜索已关，这次只搜了本地索引（设置 → 搜索里可以打开）。</p>
          )}
          {groups.map((g) => {
            const nodes = g.nodes ?? []
            // S13: a group with no nodes but a failure reason
            // still renders — otherwise a live search that failed
            // and found nothing locally would vanish without a
            // word about why.
            if (nodes.length === 0 && !g.error) return null
            return (
              <div key={g.mountId} style={{ marginTop: 8 }}>
                <div
                  style={{
                    display: 'flex',
                    alignItems: 'baseline',
                    gap: 8,
                    padding: '4px 8px',
                    fontSize: 13,
                  }}
                >
                  <span style={{ fontWeight: 400 }}>{g.displayName}</span>
                  <span className="muted" style={{ fontSize: 12 }}>
                    {sourceLabel(g)}
                  </span>
                  <span className="muted" style={{ marginLeft: 'auto', fontSize: 12, flexShrink: 0 }}>
                    {nodes.length} 个结果
                  </span>
                </div>
                {g.rateLimited && (
                  <p style={{ margin: '0 8px 4px', fontSize: 12, color: 'var(--danger)' }}>
                    触发限流，实时搜索已暂停，重启后恢复；这次只显示了本地索引结果。
                  </p>
                )}
                {g.error && (
                  <p style={{ margin: '0 8px 4px', fontSize: 12 }} className="muted">
                    {g.error}
                  </p>
                )}
                {g.source === 'local' && g.indexUpdatedAt && (
                  <p style={{ margin: '0 8px 4px', fontSize: 12 }} className="muted">
                    本地索引更新于 {formatTime(g.indexUpdatedAt)}
                  </p>
                )}
                {nodes.map((n) => {
                  const r = toPaletteResult(n)
                  const idx = flat.findIndex((f) => f.group.mountId === g.mountId && f.result.ref === r.ref)
                  // v0.53.0：Drive 的搜索结果没有父路径，path
                  // 就是 '/'+name、与名字重复——不渲染路径栏。
                  const showPath = !(g.provider === 'drive' && r.path === `/${r.name}`)
                  return (
                    <div
                      key={r.ref}
                      data-palette-idx={idx}
                      className={`palette-row${idx === activeIdx ? ' active' : ''}`}
                      onClick={() => pickFlat(idx)}
                      onMouseEnter={() => setActiveIdx(idx)}
                    >
                      <span className="file-icon" aria-hidden>
                        <FileTypeIcon name={r.name} isDir={r.isDir} />
                      </span>
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{highlight(r.name, query)}</span>
                      <TypePill name={r.name} isDir={r.isDir} />
                      {showPath && <span className="muted">· {r.path}</span>}
                      <span className="muted" style={{ marginLeft: 'auto', flexShrink: 0, fontSize: 12 }}>
                        {!r.isDir && `${formatSize(r.size)} · `}
                        {formatTime(r.modTime)}
                      </span>
                    </div>
                  )
                })}
              </div>
            )
          })}
          {mounts.length > 0 && query.trim() && searched && !searching && !error && totalResults === 0 && (
            <p className="muted">
              在{currentMount ? ` ${currentMount.displayName} 里` : ` ${mounts.length} 个网盘里`}都没有找到“{query.trim()}”，换个关键词试试。
            </p>
          )}
        </div>
        <div className="muted" style={{ marginTop: 12, fontSize: 12 }}>
          ↑↓ 选择 · 回车 打开 · Esc 关闭
        </div>
      </div>
    </Dialog>
  )
}
