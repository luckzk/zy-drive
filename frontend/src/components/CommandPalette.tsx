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
import type { Mount } from '../mygo'
import { api, friendlyError, type SearchGroup } from '../api/client'
import { formatSize, formatTime } from '../lib/format'
import { useClosing } from './motion'
import { FileTypeIcon } from './icons'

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
function sourceLabel(g: SearchGroup): string {
  if (!g.liveSupported) return '仅本地索引'
  if (g.source === 'live') return '实时搜索'
  if (g.rateLimited) return '本地索引 · 实时搜索已限流，重启后恢复'
  return g.liveEnabled ? '本地索引 · 可能不全' : '本地索引 · 实时搜索已关'
}

export default function CommandPalette({
  mounts,
  onClose,
  onPick,
}: {
  mounts: Mount[]
  onClose: () => void
  onPick: (mount: Mount, result: PaletteResult) => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [query, setQuery] = useState('')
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
  // #15: the in-flight search's AbortController. mygo aborts the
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
      const res = await api.searchAll(query, controller.signal)
      if (seq !== searchSeq.current) return
      setGroups(res?.groups ?? [])
      setMasterLiveEnabled(res?.masterLiveEnabled ?? true)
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
    // run reads the query through its argument; only the query
    // (and the mount list) restart the timer.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [query, mounts])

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

  return (
    <div className={`dialog-backdrop${closing ? ' closing' : ''}`} onClick={closePalette}>
      <div className={`palette${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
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
          placeholder={mounts.length === 0 ? '先添加一个网盘才能搜索' : '搜索全部网盘的文件名…'}
        />
        <div style={{ marginTop: 12 }}>
          {mounts.length === 0 && <p className="muted">还没有网盘。先添加网盘，再回来搜索。</p>}
          {mounts.length > 0 && !query.trim() && (
            <p className="muted">只搜文件名，不搜文件内容；一次覆盖全部已挂载的网盘。</p>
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
                  return (
                    <div
                      key={r.ref}
                      className={`palette-row${idx === activeIdx ? ' active' : ''}`}
                      onClick={() => pickFlat(idx)}
                      onMouseEnter={() => setActiveIdx(idx)}
                    >
                      <span className="file-icon" aria-hidden>
                        <FileTypeIcon name={r.name} isDir={r.isDir} />
                      </span>
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{highlight(r.name, query)}</span>
                      <span className="muted">· {r.path}</span>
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
            <>
              <p className="muted">
                在 {mounts.length} 个网盘里都没有找到“{query.trim()}”。
              </p>
              <p className="muted" style={{ fontSize: 12 }}>
                已搜：{mounts.map((m) => m.displayName).join('、')}。本地索引可能不全，没找到不代表文件不存在，换个关键词试试。
              </p>
            </>
          )}
        </div>
        <div className="muted" style={{ marginTop: 12, fontSize: 12 }}>
          ↑↓ 选择 · 回车 打开 · Esc 关闭
        </div>
      </div>
    </div>
  )
}
