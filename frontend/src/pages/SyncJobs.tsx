// SPDX-License-Identifier: MIT
// SyncJobs page — scheme A (Air Explorer full-screen dual-pane),
// as confirmed 2026-11-24. The page first shows the saved jobs list;
// "创建同步任务" opens the dual-pane box at the top. Clicking a
// job's "在双栏中打开" / "预览差异" expands the same dual-pane editor
// directly below that job's card, like an accordion — never at the
// top. The selected folder in each pane IS the sync root. Compare is
// recursive (backend sync.Scan) and applies the exclude rules; it
// re-runs automatically when path / direction / mode / filters
// change, without clearing. Direction and compare mode never mutate
// each other. "创建并开始同步" really saves the job, runs the plan
// and lands transfers in the dock.
//
// Jobs are persisted in SQLite via listSyncJobs/saveSyncJob. There is
// no demo data: an empty list is an honest empty state.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { ConflictChoice, ConflictDetail, Agent, JobProgress, Mount, Plan, PlanItem, RunResponse, SyncJob } from '../mygo'
import { events } from '../mygo'
import { api, friendlyError, friendlyErrorOrNull, type SideSel } from '../api/client'
import { compareLabel, directionLabel, formatDurationSecs, formatSize, formatSpeed, formatTime, newId, runOnLabel } from '../lib/format'
import { cumulativePercent, remainingCounts } from '../lib/syncRemaining'
import { Accordion, Skeleton, staggerStyle } from '../components/motion'
import { BrandLogo, IconCheck, IconConflict, IconSync, IconTrash, IconUpload } from '../components/icons'
import DualPane from '../components/DualPane'
import SyncCloudAnimation from '../components/SyncCloudAnimation'
import SearchableSelect from '../components/SearchableSelect'
import Segmented from '../components/Segmented'


// lastRunLabel (v0.72.61): 列表/详情的运行戳记以执行端运行
// 记录为准——进度轮询带回的 lastSuccessAt/lastRunAt 优先于
// 桌面任务行（Agent 任务跑完桌面行不会自己更新，曾显示
// 「还没跑过」）。有成功显示上次成功时间；没成功过显示
// 上次运行；都没才还没跑过。
// mergedSuccessAt: 合并后的最近成功时间——执行端进度
// （Agent 任务的运行真相在 Agent）优先，桌面任务行兜底。
// 卡片文案与增量同步按钮显隐共用这一口径（v0.72.72 修：
// 按钮曾只看桌面 job.lastRunOk，Agent 上跑成功的任务桌面行
// 不更新，按钮不出现）。
function mergedSuccessAt(job: SyncJob, p?: JobProgress): string | undefined {
  return p?.lastSuccessAt ?? job.lastSuccessAt ?? (p?.lastRunOk ? p.lastRunAt : job.lastRunOk ? job.lastRunAt : undefined)
}

function lastRunLabel(job: SyncJob, p?: JobProgress): string {
  const success = mergedSuccessAt(job, p)
  if (success) return `上次成功 ${formatTime(success)}`
  const last = p?.lastRunAt ?? job.lastRunAt
  if (last) return `上次 ${formatTime(last)}${(p?.lastRunAt ? p.lastRunOk : job.lastRunOk) ? '成功' : '未成功'}`
  return '还没跑过'
}

// lastRunTone: 上次运行胶囊的色调——成功绿、未成功红、没跑过中性。
function lastRunTone(job: SyncJob, p?: JobProgress): MetaTone {
  if (mergedSuccessAt(job, p)) return 'green'
  if (p?.lastRunAt ?? job.lastRunAt) return 'red'
  return undefined
}

// defaultJobName (v0.72.73): 创建时没起名不再都叫「未命名同步
// 任务」分不清谁是谁，带上创建时间戳（精确到秒，同分钟连建
// 也不重名）。存量任务名不改。
function defaultJobName(now = new Date()): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `未命名同步任务 ${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${pad(now.getHours())}:${pad(now.getMinutes())}:${pad(now.getSeconds())}`
}

// MetaPills (v0.72.73): 任务卡片/详情的 meta 不再是一串点分隔
// 小字（不明显、扫不出重点），逐项做成胶囊标签，关键状态带色。
type MetaTone = 'green' | 'red' | 'amber' | 'brand' | undefined
type MetaItem = { text: string; tone?: MetaTone }

function MetaPills({ items, className }: { items: MetaItem[]; className?: string }) {
  return (
    <div className={`meta-pills${className ? ` ${className}` : ''}`}>
      {items.map((it, i) => (
        <span key={`${i}-${it.text}`} className={`meta-pill${it.tone ? ` meta-pill-${it.tone}` : ''}`}>
          {it.text}
        </span>
      ))}
    </div>
  )
}

// jobMetaItems: 卡片与详情头共用的 meta 胶囊（定时/持续、不落盘、
// 上次运行），两处同一口径不再分叉。
function jobMetaItems(job: SyncJob, p?: JobProgress): MetaItem[] {
  return [
    job.continuous
      ? { text: '持续同步', tone: 'brand' as MetaTone }
      : { text: `定时：${scheduleLabel(job.schedule)}` },
    ...(job.noSpool ? [{ text: '不落盘', tone: 'brand' as MetaTone }] : []),
    { text: lastRunLabel(job, p), tone: lastRunTone(job, p) },
  ]
}

const LOCAL_ROOT: SideSel = { mountId: 'local', ref: 'local:///', label: '本地 /' }

// The default exclude rules a NEW job starts with (v0.8.3): the
// junk every cloud folder accumulates — OS thumbnails, Office
// locks, temp files, VCS and dependency trees, logs. The user can
// edit or delete any of them; empty = sync everything. These are
// not display-only: they run in the engine's compare stage
// (internal/sync/scan.go Matches, tested in scan_test.go) —
// folder rules (.git/, node_modules/) recursively exclude the
// whole subtree. Existing jobs keep their own saved rules
// (initial wins, never overwritten by these defaults).
const DEFAULT_EXCLUDE_RULES = ['.DS_Store', 'Thumbs.db', 'desktop.ini', '._*', '*.tmp', '~$*', '.git/', 'node_modules/', '*.log']

// Plain-language note per default rule, shown under the textarea
// so the list is not just a string of symbols.
const EXCLUDE_RULE_NOTES: Record<string, string> = {
  '.DS_Store': 'macOS 文件夹配置文件（图标位置、显示方式），同步了也没用',
  'Thumbs.db': 'Windows 缩略图缓存',
  'desktop.ini': 'Windows 文件夹配置文件',
  '._*': 'macOS 在外置盘 / 网盘上留下的资源叉文件',
  '*.tmp': '临时文件',
  '~$*': 'Office 打开文档时生成的临时锁文件',
  '.git/': 'Git 仓库目录（含全部历史），整个排除',
  'node_modules/': 'Node.js 依赖目录，整个排除（可重新安装）',
  '*.log': '日志文件',
}

// DeletedAgentJob is a tombstone for a job deleted on the desktop
// that was running on an Agent (B11): the desktop has no remote
// delete channel yet, so the Agent keeps the job until someone runs
// `zy-drive-agent delete --task <id>` on the server. The ID is
// kept here because a rebuilt job (even with the same name) gets a
// new ID, and without the tombstone the cleanup entry is lost.
type DeletedAgentJob = {
  id: string
  name: string
  agentId: string
  agentName: string
  deletedAt: string
}

function rootSel(m: Mount): SideSel {
  return { mountId: m.id, ref: m.rootRef, label: m.displayName }
}

// jobSideDisplay 把任务一侧的 (mountId, ref) 变成可读的
// 「网盘名 + 文件夹路径」。多数网盘的 ref 就是相对路径
// （"照片/2024"，不带前导斜杠——旧展示只认 "/…" 开头，
// 路径全被丢掉，只剩网盘到网盘）；Google Drive / Box 的
// ref 是文件 ID，解析不出路径，只显示网盘名，悬停里带 ID
// 作为已有信息。空 ref / 根 ref 显示「根目录」。
type JobSideDisplay = {
  mount?: Mount
  name: string
  path: string
  full: string
}

function jobSideDisplay(mounts: Mount[], mountId: string, ref: string): JobSideDisplay {
  const raw = (ref ?? '').trim()
  if (mountId === 'local' || raw.startsWith('local://')) {
    const abs = raw.replace(/^local:\/\//, '') || '/'
    return { name: '本地', path: abs, full: `本地 ${abs}` }
  }
  const mount = mounts.find((m) => m.id === mountId)
  const name = mount?.displayName ?? mountId
  const trimmed = raw.replace(/^\/+|\/+$/g, '')
  if (trimmed === '' || (mount && raw === mount.rootRef)) {
    return { mount, name, path: '根目录', full: `${name} 根目录` }
  }
  if (mount && (mount.provider === 'drive' || mount.provider === 'box')) {
    return { mount, name, path: '', full: `${name}（文件夹 ID：${trimmed}）` }
  }
  const path = `/${trimmed}`
  return { mount, name, path, full: `${name} ${path}` }
}

// JobRoute 源→目标一行：图标 + 网盘名 + 文件夹路径，过长
// 省略号截断、悬停看完整。compact（左侧任务卡片）上下两行
// 小字，源一行、目标一行。
function JobRoute({ mounts, job, compact = false }: { mounts: Mount[]; job: SyncJob; compact?: boolean }) {
  const src = jobSideDisplay(mounts, job.srcMount, job.srcRef)
  const dst = jobSideDisplay(mounts, job.dstMount, job.dstRef || job.dstCurrentRef || '')
  const side = (s: JobSideDisplay) => (
    <span className="job-route-side" title={s.full}>
      {s.mount ? (
        <BrandLogo provider={s.mount.provider} endpointHost={s.mount.endpointHost} size={compact ? 15 : 18} />
      ) : (
        <BrandLogo provider="local" size={compact ? 15 : 18} />
      )}
      <span className="job-route-text">
        <span className="job-route-name">{s.name}</span>
        {s.path && <span className="job-route-path"> {s.path}</span>}
      </span>
    </span>
  )
  if (compact) {
    return (
      <div className="job-route job-route-compact">
        {side(src)}
        <span className="job-route-arrow" aria-hidden>↓</span>
        {side(dst)}
      </div>
    )
  }
  return (
    <div className="job-route">
      {side(src)}
      <span className="job-route-arrow" aria-hidden>→</span>
      {side(dst)}
    </div>
  )
}

// isRootTarget: the target selection is the mount root — no folder
// picked. Cloud mounts address their root as "" (rootRef); local
// mounts as "local://<abs path>" against rootRef <abs path>; the
// pseudo-local root is "local:///". A single file is NOT a root:
// file-to-file sync is legitimate and must not trip this.
function isRootTarget(mounts: Mount[], sel: { mountId: string; ref: string }): boolean {
  const ref = (sel.ref ?? '').trim()
  if (ref === '' || ref === '/') return true
  const m = mounts.find((x) => x.id === sel.mountId)
  const root = (m?.rootRef ?? '').trim()
  if (sel.mountId === 'local' || ref.startsWith('local://') || ref.startsWith('local:')) {
    const abs = ref.replace(/^local:\/\//, '').replace(/^local:/, '')
    if (abs === '' || abs === '/') return true
    if (root !== '' && abs === root) return true
    return false
  }
  if (root !== '' && ref === root) return true
  return false
}

function parseExclude(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '')
}

function parseSchedule(s: string | undefined): { kind: 'manual' | 'hourly' | 'daily'; time: string } {
  if (!s) return { kind: 'manual', time: '02:00' }
  if (s === 'hourly') return { kind: 'hourly', time: '02:00' }
  const m = /^daily (\d{1,2}:\d{2})$/.exec(s)
  if (m) return { kind: 'daily', time: m[1] }
  return { kind: 'manual', time: '02:00' }
}

function buildSchedule(kind: 'manual' | 'hourly' | 'daily', time: string): string {
  if (kind === 'hourly') return 'hourly'
  if (kind === 'daily') return `daily ${time}`
  return ''
}

function scheduleLabel(s: string | undefined): string {
  const p = parseSchedule(s)
  if (p.kind === 'hourly') return '每小时'
  if (p.kind === 'daily') return `每天 ${p.time}`
  return '手动'
}

function jobFromEditor(o: {
  id: string
  name: string
  src: SideSel
  dst: SideSel
  direction: SyncJob['direction']
  compare: SyncJob['compare']
  deleteEnabled: boolean | null
  exclude: string[]
  schedule: string
  runOn: SyncJob['runOn']
  agentId: string
  continuous: boolean
  noSpool: boolean
  enabled: boolean
  createdAt: string
  updatedAt: string
}): SyncJob {
  return {
    id: o.id,
    name: o.name.trim() || defaultJobName(),
    srcMount: o.src.mountId,
    srcRef: o.src.ref,
    dstMount: o.dst.mountId,
    // Copy default target (v0.33.0, v0.53.0 改递归)：an unpicked
    // target sends no DstRef — the backend resolves the target
    // from DstCurrentRef (the right pane's current folder) and
    // scans it recursively, like mirror/bidirectional. A picked
    // target sends its ref as before. When nothing is picked,
    // dst.ref IS the current folder (DualPane reports the
    // browsed folder as the effective ref), so it doubles as
    // the default.
    dstRef: o.dst.picked ? o.dst.ref : '',
    dstCurrentRef: o.dst.picked ? undefined : o.dst.ref,
    direction: o.direction,
    compare: o.compare,
    // null = follow the global default (omitted on the wire so the
    // backend sees a nil override, never a false override).
    deleteEnabled: o.deleteEnabled ?? undefined,
    exclude: o.exclude,
    schedule: o.schedule,
    runOn: o.runOn,
    agentId: o.runOn === 'local' ? '' : o.agentId || undefined,
    continuous: o.continuous || undefined,
    noSpool: o.noSpool || undefined,
    enabled: o.enabled,
    lastRunAt: undefined,
    lastRunOk: false,
    createdAt: o.createdAt,
    updatedAt: o.updatedAt,
  }
}

async function previewJob(job: SyncJob): Promise<Plan> {
  await api.validateJob(job)
  const plan = await api.previewSync(job)
  if (!plan) throw new Error('未能生成同步计划')
  return plan
}

function planCounts(plan: Plan) {
  let upload = 0
  let update = 0
  let del = 0
  let conflict = 0
  for (const it of plan.items) {
    if (it.action === 'upload') upload++
    else if (it.action === 'update') update++
    else if (it.action === 'delete') del++
    else if (it.action === 'conflict') conflict++
  }
  return { upload, update, del, conflict }
}


function deleteCountOf(plan: Plan): number {
  if (plan.deleteCount > 0) return plan.deleteCount
  return plan.items.filter((it) => it.action === 'delete').length
}

// ---- §7 conflict choices: labels + honest per-choice notes.
// "keep right" (and a keep-newer that lands on the right) copies
// the target version back over the source copy, so both sides end
// up holding the same version and the conflict does not come back
// next sync. "keep both" is the one choice that leaves the two
// sides different on purpose — the target keeps both versions —
// so that conflict may be reported again on the next preview.
const CONFLICT_CHOICE_LABELS: Record<ConflictChoice, string> = {
  'keep-both': '保留双方',
  'keep-left': '保留源（左）',
  'keep-right': '保留目标（右）',
  'keep-newer': '保留较新的',
}

function conflictChoiceNote(choice: ConflictChoice): string {
  switch (choice) {
    case 'keep-left':
      return '源端版本覆盖目标端原名。'
    case 'keep-right':
      return '目标端版本覆盖源端：两边变成同一份，下次同步不再提示这个冲突。'
    case 'keep-newer':
      return '按修改时间，新的那份占原名。'
    case 'keep-both':
    default:
      return '两边都留着：目标端 keep 原名，源端版本另存为冲突副本。'
  }
}

function ConflictList({
  conflicts,
  onChoice,
  onApplyNewerAll,
}: {
  conflicts: ConflictDetail[]
  onChoice: (path: string, choice: ConflictChoice) => void
  onApplyNewerAll: () => void
}) {
  const anyNewer = conflicts.some((c) => c.allowNewer && c.options.includes('keep-newer'))
  return (
    <div style={{ marginTop: 12 }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, flexWrap: 'wrap' }}>
        <h4 style={{ margin: 0 }}>冲突（{conflicts.length} 个）</h4>
        {anyNewer && (
          <button className="btn btn-sm" onClick={onApplyNewerAll}>
            全部保留较新的
          </button>
        )}
      </div>
      <p className="muted" style={{ fontSize: 12, margin: '4px 0 8px' }}>
        两边都改过的文件，默认保留双方。
      </p>
      {conflicts.map((c) => {
        const effective = c.choice || c.defaultChoice
        return (
          <div key={c.path} className="plan-row" style={{ display: 'block', marginBottom: 8 }}>
            <div className="path" style={{ wordBreak: 'break-all' }}>
              {c.path}
              {c.localInvolved && <span className="muted">（含本地文件夹）</span>}
            </div>
            <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
              源（左）：{formatSize(c.leftSize)}
              {c.leftModTime ? ` · ${formatTime(c.leftModTime)}` : ' · 修改时间未知'}
              {'　｜　'}目标（右）：{formatSize(c.rightSize)}
              {c.rightModTime ? ` · ${formatTime(c.rightModTime)}` : ' · 修改时间未知'}
            </div>
            <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap', marginTop: 6 }}>
              {c.options.map((opt) => (
                <label key={opt} className="radio-row" style={{ margin: 0 }}>
                  <input
                    type="radio"
                    name={`conflict-${c.path}`}
                    checked={effective === opt}
                    onChange={() => onChoice(c.path, opt)}
                  />
                  <span>{CONFLICT_CHOICE_LABELS[opt]}</span>
                </label>
              ))}
            </div>
            <div className="hint" style={{ marginTop: 4 }}>
              {conflictChoiceNote(effective)}
            </div>
          </div>
        )
      })}
    </div>
  )
}

// ---- Dual-pane diff preview (v0.35.0): one flat three-column grid
// (FreeFileSync style) — left file | middle action | right file,
// one row per file pair, with the reason each row has its state.
// Replaces the v0.27.0 two-column tree (PlanColumn + planTree):
// the old split read as "nothing happened on the right" for a
// one-way copy, where every action lives on the left. Conflict
// items stay in the grid too (their choices live in the
// ConflictList above); the old columns filtered them out because
// a conflict belongs to neither side — the unified grid has no
// such problem.

// baseNameOf: the last segment of a path ("a/b/c.txt" → "c.txt").
// Plan item paths are relative to the sync root; a file root
// seeds "/name" (leading slash), which this also handles.
function baseNameOf(path: string): string {
  const trimmed = path.replace(/\/+$/, '')
  const i = trimmed.lastIndexOf('/')
  return i >= 0 ? trimmed.slice(i + 1) : trimmed
}

// relPath strips the file-root seed's leading slash ("/name" →
// "name") so display strings and label joins never double it.
function relPath(p: string): string {
  return p.replace(/^\/+/, '')
}

// joinLabel joins a side's human label ("sp@sdyun / folder")
// with a plan item's relative path. File-to-file: the target
// label already ends with this file, so it is used as-is — the
// one display-only edge is a target folder coincidentally named
// exactly like the source file, which then reads one level short.
function joinLabel(label: string, rel: string): string {
  const r = relPath(rel)
  if (r === '') return label
  if (label.endsWith(` / ${r}`) || label === r) return label
  return `${label} / ${r}`
}

// reasonFor maps the backend's compare reason to plain words.
// Notes arrive in three shapes: the bare compareReason
// ("only on source", "size differs", ...), the same with a
// "source: "/"target: " prefix (bidirectional items), and
// already-Chinese notes (conflict rows, delete rows) that pass
// through untouched. Raw English is never shown: an unknown
// string falls back to the action's generic reason.
function reasonFor(item: PlanItem): string {
  const raw = (item.note ?? '').replace(/^(source|target):\s*/, '')
  const known: Record<string, string> = {
    'only on source': '目标端没有此文件',
    'size differs': '大小不同',
    'modification time differs': '大小相同，修改时间不同',
    'checksum differs': '校验值不同',
    'target only — will be deleted to match source': '目标端多余的文件',
    'deleted on source but modified on target — kept, not deleted': '源端已删除、目标端改过，保留目标端、不删除',
    'deleted on target but modified on source — kept, not deleted': '目标端已删除、源端改过，保留源端',
  }
  if (known[raw]) return known[raw]
  if (raw !== '' && /[^\x00-\x7F]/.test(raw)) return raw
  switch (item.action) {
    case 'upload':
      return '目标端没有此文件'
    case 'update':
      return '两边内容不同'
    case 'delete':
      return '目标端多余的文件'
    case 'conflict':
      return '两边都改了'
    default:
      return '相同，不处理'
  }
}

// ActionCell: the middle column — a coloured flat-color-icons
// glyph plus a text label, never icon-only. Update carries no
// text colour of its own: the orange synchronize glyph is the
// distinction (the palette has no blue to spend here).
function ActionCell({ action }: { action: PlanItem['action'] }) {
  switch (action) {
    case 'upload':
      return (
        <span className="plan-action plan-action-upload">
          <IconUpload size={16} />
          <span>新增 → 目标</span>
        </span>
      )
    case 'update':
      return (
        <span className="plan-action">
          <IconSync size={16} />
          <span>更新 → 目标</span>
        </span>
      )
    case 'delete':
      return (
        <span className="plan-action plan-action-delete">
          <IconTrash size={16} />
          <span>删除目标文件</span>
        </span>
      )
    case 'conflict':
      return (
        <span className="plan-action plan-action-conflict">
          <IconConflict size={16} />
          <span>冲突</span>
        </span>
      )
    default:
      return (
        <span className="plan-action plan-action-same">
          <IconCheck size={16} />
          <span>相同，不处理</span>
        </span>
      )
  }
}

// PlanGrid: one row per file pair. Left cell is the source file
// (name + size); right cell is the target file (name + the
// target's size/time when the backend knows them, i.e. update
// rows). A delete row has no source file, so the left cell says
// so instead of showing the target's size as if it were the
// source's. Conflict rows point at the ConflictList above for
// the per-side numbers and the choice.
function PlanGrid({ items, srcLabel, dstLabel }: { items: PlanItem[]; srcLabel: string; dstLabel: string }) {
  return (
    <div className="plan-grid" role="table" aria-label="差异预览">
      <div className="plan-grid-head" role="row">
        <span>{srcLabel}</span>
        <span>动作</span>
        <span>{dstLabel}</span>
      </div>
      {items.map((it) => {
        const rel = relPath(it.path)
        const srcFull = joinLabel(srcLabel, rel)
        const dstFull = joinLabel(dstLabel, rel)
        const name = baseNameOf(it.path)
        return (
          <div key={`${it.action}-${it.path}`} className="plan-grid-row" role="row">
            <div className="plan-cell" title={srcFull}>
              {it.action === 'delete' ? (
                <span className="muted">源端没有此文件</span>
              ) : (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">{formatSize(it.size)}</span>
                </>
              )}
            </div>
            <div className="plan-cell">
              <ActionCell action={it.action} />
              <span className="muted plan-reason">{reasonFor(it)}</span>
            </div>
            <div className="plan-cell" title={dstFull}>
              {it.action === 'upload' ? (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">目标端没有</span>
                </>
              ) : it.action === 'conflict' ? (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">见上方冲突详情</span>
                </>
              ) : (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">
                    {it.action === 'delete' ? (
                      formatSize(it.size)
                    ) : it.action === 'update' && it.dstSize != null ? (
                      <>
                        {formatSize(it.dstSize)}
                        {it.dstModTime ? ` · ${formatTime(it.dstModTime)}` : ''}
                      </>
                    ) : (
                      '目标端已有'
                    )}
                  </span>
                </>
              )}
            </div>
          </div>
        )
      })}
    </div>
  )
}


// Resolve the editor's Agent pick to a concrete id (v0.38.0:
// the "默认 Agent" empty option is gone, so the select must
// never hold a value that matches no option): keep the saved
// id when it still names an Agent, else the default Agent,
// else the first Agent in the list, else '' (no Agents at all
// — the field then shows a "go add one" hint instead of a
// blank select).
function resolveEditorAgentId(wanted: string | undefined, list: Agent[]): string {
  if (wanted && list.some((a) => a.id === wanted)) return wanted
  return list.find((a) => a.default)?.id ?? list[0]?.id ?? ''
}

// ---- Editor: dual-pane + options + plan preview + save/run ----
function SyncJobEditor({
  initial,
  mounts,
  agents,
  defaultCompare,
  globalDeleteDefault,
  onSaved,
  onBatchSaved,
  onCancel,
  onRan,
  onToast,
  locked = false,
}: {
  initial: SyncJob | null
  // 任务运行中锁定编辑（v0.72.47）：已打开编辑器时任务开始
  // 跑，源/目标/方式改了会与正在跑的计划冲突，整表锁住，
  // 结束或取消后自动解锁。
  locked?: boolean
  mounts: Mount[]
  agents: Agent[]
  // New jobs start from the Settings → 同步默认 comparison; existing
  // jobs keep their own value (initial wins, never overwritten).
  defaultCompare: SyncJob['compare']
  // Settings → 同步默认 delete switch, for the "跟随全局" label.
  globalDeleteDefault: boolean
  onSaved: (job: SyncJob) => void
  // Batch creation (multi-select): all created jobs at once, so the
  // page can add them and close the editor in one step.
  onBatchSaved?: (jobs: SyncJob[]) => void
  onCancel: () => void
  onRan: () => void
  // v0.31.0：编辑器内的 doneMsg（开始同步 / 无内容 / 已创建）
  // 改走右上角 Toast，不再行内显示。
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [jobId] = useState(initial?.id ?? newId('job'))
  const [name, setName] = useState(initial?.name ?? '')
  // 头部双击改名同步（v0.72.47）：编辑器开着时在详情头部
  // 改名，initial.name 会变成新名，但上面 name 只在挂载时
  // 取一次——不同步的话名称框还显示旧名，点保存还会把旧名
  // 写回覆盖刚改的新名。外部名字一变就同步进名称框（渲染期
  // 调整状态，与本文件 planFilter 同款写法，绘制/点击保存前
  // 就已是新名）；用户随后在框里再改，保存以框里为准。
  const externalName = initial?.name
  const [syncedExternalName, setSyncedExternalName] = useState(externalName)
  if (externalName !== undefined && externalName !== syncedExternalName) {
    setSyncedExternalName(externalName)
    setName(externalName)
  }
  const [src, setSrc] = useState<SideSel>(
    initial ? { mountId: initial.srcMount, ref: initial.srcRef, label: '' } : mounts[0] ? rootSel(mounts[0]) : LOCAL_ROOT,
  )
  const [dst, setDst] = useState<SideSel>(() => {
    if (initial) return { mountId: initial.dstMount, ref: initial.dstRef, label: '' }
    const second = mounts[1] ?? mounts[0]
    return second ? rootSel(second) : LOCAL_ROOT
  })
  const [direction, setDirection] = useState<SyncJob['direction']>(initial?.direction ?? 'copy')
  const [continuous, setContinuous] = useState(initial?.continuous ?? false)
  const [noSpool, setNoSpool] = useState(initial?.noSpool ?? false)
  const [compare, setCompare] = useState<SyncJob['compare']>(initial?.compare ?? defaultCompare)
  // 跨盘比较（v0.72.53）：源和目标是不同网盘时，各盘的修改
  // 时间是各自的上传时间，永远对不上——「大小 + 修改时间」
  // 会把已传好的文件全判成待更新、每轮重复传（用户实测一轮
  // 3971 个假待更新）。新建任务跨盘自动用「仅大小」，用户
  // 手动选过就尊重手动选择；已有任务不擅自改，只在高级
  // 选项里提醒并给一键改。校验值同厂商算法一致可用，跨
  // 厂商算法不同会回退大小+时间，同样提醒。
  const [compareTouched, setCompareTouched] = useState(false)
  const crossMount = src.mountId !== dst.mountId
  const providerOf = (mountId: string) =>
    mountId === 'local' ? 'local' : mounts.find((m) => m.id === mountId)?.provider
  const crossProvider = crossMount && providerOf(src.mountId) !== providerOf(dst.mountId)
  // v0.72.56：目标盘支持上传保留源修改时间时，跨盘大小+时间
  // 对比成立（OneDrive/Google Drive/Dropbox/Box/pCloud/Drime/
  // 本地）；不支持的目标（S3/R2、MEGA、天翼云盘）时间是上传
  // 时间，跨盘自动仅大小并提醒。
  const dstPreservesTime =
    dst.mountId === 'local' ||
    (mounts.find((m) => m.id === dst.mountId)?.caps.supportsPreserveModTime ?? false)
  const srcPreservesTime =
    src.mountId === 'local' ||
    (mounts.find((m) => m.id === src.mountId)?.caps.supportsPreserveModTime ?? false)
  // v0.72.59：目标不支持保留源修改时间时，「大小 + 修改时间」
  // 直接置灰不可选（用户要求默认不给选），不是选了再提醒；
  // 双向同步两边都是目标，任一边不支持都置灰。校验值跨厂商
  // 算法不同、会回退大小+时间，同样置灰。已有任务已选了
  // 不可用方式时保留原值并提示改仅大小，不擅自改。
  const timeCompareUnavailable =
    crossMount && (!dstPreservesTime || (direction === 'bidirectional' && !srcPreservesTime))
  const checksumUnavailable = crossProvider
  const compareRisky =
    (compare === 'size+time' && timeCompareUnavailable) ||
    (compare === 'checksum' && checksumUnavailable)
  // 持续同步（v0.72.57）：源端是 Google Drive / OneDrive /
  // Dropbox（有变更游标）才能开，执行端监听变更自动增量。
  const srcSupportsDelta = mounts.find((mm) => mm.id === src.mountId)?.caps.supportsDelta ?? false
  useEffect(() => {
    if (initial == null && !compareTouched) {
      setCompare(crossMount && !dstPreservesTime ? 'size' : defaultCompare)
    }
  }, [initial, compareTouched, crossMount, dstPreservesTime, defaultCompare])
  // 新建任务换目标后当前比较方式变不可用（选项已置灰）：自动
  // 落回仅大小，不留一个选不回去的选中值。已有任务不擅自改，
  // 靠下方提示 + 一键改。
  useEffect(() => {
    if (initial == null && compareRisky) {
      setCompare('size')
    }
  }, [initial, compareRisky])
  // Per-job delete switch (v0.20.0, §20): null = follow the global
  // default, true/false override it for this job alone.
  const [deleteEnabled, setDeleteEnabled] = useState<boolean | null>(initial?.deleteEnabled ?? null)
  const [excludeText, setExcludeText] = useState(
    initial ? (initial?.exclude ?? []).join('\n') : DEFAULT_EXCLUDE_RULES.join('\n'),
  )
  const [runOn, setRunOn] = useState<'local' | 'agent'>(initial?.runOn === 'agent' || initial?.runOn === 'server' ? 'agent' : 'local')
  const [agentId, setAgentId] = useState(() => resolveEditorAgentId(initial?.agentId, agents))
  // Agents can arrive after the editor mounts: fill the
  // default only while nothing is picked — never override a
  // choice the user (or the saved job) made.
  useEffect(() => {
    if (agentId === '' && agents.length > 0) {
      setAgentId(resolveEditorAgentId(undefined, agents))
    }
  }, [agents, agentId])
  const [scheduleKind, setScheduleKind] = useState<'manual' | 'hourly' | 'daily'>(() => parseSchedule(initial?.schedule).kind)
  const [dailyTime, setDailyTime] = useState(() => parseSchedule(initial?.schedule).time)
  const schedule = buildSchedule(scheduleKind, dailyTime)
  const [plan, setPlan] = useState<Plan | null>(null)
  const [planLoading, setPlanLoading] = useState(false)
  const [planError, setPlanError] = useState<string | null>(null)
  const [confirmDeletes, setConfirmDeletes] = useState(false)
  // Default-rules notes are folded by default: nine lines of
  // commentary used to sit open under the filter textarea.
  const [showDefaultRules, setShowDefaultRules] = useState(false)
  // 过滤规则区块可折叠（v0.72.32 层级重排）：默认收起只露
  // 摘要（几条规则/全部同步）；编辑已有任务且规则非默认时
  // 展开，免得改过的规则被藏起来看不见。
  const [showFilters, setShowFilters] = useState(
    () => initial != null && (initial.exclude ?? []).join('\n') !== DEFAULT_EXCLUDE_RULES.join('\n'),
  )
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const hasLocalSide = src.mountId === 'local' || dst.mountId === 'local'
  const effectiveRunOn: SyncJob['runOn'] = hasLocalSide ? 'local' : runOn === 'agent' ? 'agent' : 'local'
  const exclude = parseExclude(excludeText)

  // 高级选项折叠（v0.53.0）：比较方式、删除、执行位置/Agent、
  // 定时默认收起；摘要行写清当前值，首屏只留名称、双栏、
  // 方向、过滤规则。
  const [showAdvanced, setShowAdvanced] = useState(false)
  // 持续同步与定时互斥（v0.72.59）：持续开着时定时隐藏且不
  // 生效，摘要也不报定时；关掉持续同步恢复原定时设置（编辑器
  // 状态和已存 schedule 都保留，只是持续期间调度不注册）。
  const continuousOn = continuous && srcSupportsDelta
  const advancedSummary = `比较：${compareLabel(compare)}${compareRisky ? '（跨盘易重复传，建议仅大小）' : ''} · 删除：${deleteEnabled === null ? `跟随全局（${globalDeleteDefault ? '开' : '关'}）` : deleteEnabled ? '本任务允许删除' : '本任务不删除'} · 执行：${effectiveRunOn === 'agent' ? '指定 Agent' : '本机'}${continuousOn ? ' · 持续同步开（定时不生效）' : ` · 定时：${scheduleKind === 'manual' ? '手动' : scheduleKind === 'hourly' ? '每小时' : `每天 ${dailyTime}`}`}${noSpool ? ' · 不落盘' : ''}`

  const buildJob = useCallback((): SyncJob => {
    return jobFromEditor({
      id: jobId,
      // 编辑已有任务时把名字清空不算改名：保留原名（后端防抹名
      // 只认旧哨兵「未命名同步任务」，带时间戳的新默认名会绕过
      // 它直接覆盖）。新建留空才走 defaultJobName 时间戳命名。
      name: name.trim() ? name : (initial?.name ?? ''),
      src,
      dst,
      direction,
      compare,
      deleteEnabled,
      exclude,
      schedule,
      runOn: effectiveRunOn,
      agentId: effectiveRunOn === 'agent' ? agentId : '',
      continuous: continuous && srcSupportsDelta,
      noSpool,
      // v0.53.0：编辑已有任务时保留它原来的 enabled——之前
      // 这里写死 true，打开一个已停用的任务点保存会被静默
      // 改回启用。新建任务默认启用。
      enabled: initial?.enabled ?? true,
      createdAt: initial?.createdAt ?? new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobId, name, src, dst, direction, compare, deleteEnabled, excludeText, schedule, effectiveRunOn, agentId, continuous, srcSupportsDelta, noSpool])

  // Per-item conflict choices (§7): kept in a ref so a fresh
  // preview (debounced re-compare) re-applies the user's picks
  // instead of dropping them back to the default.
  const conflictChoicesRef = useRef<Record<string, ConflictChoice>>({})
  const applyConflictChoices = (p: Plan): Plan => {
    const ch = conflictChoicesRef.current
    if (!p.conflicts?.length || Object.keys(ch).length === 0) return p
    return { ...p, conflicts: p.conflicts.map((c) => (ch[c.path] ? { ...c, choice: ch[c.path] } : c)) }
  }
  const setConflictChoice = (path: string, choice: ConflictChoice) => {
    conflictChoicesRef.current = { ...conflictChoicesRef.current, [path]: choice }
    setPlan((prev) =>
      prev && prev.conflicts
        ? { ...prev, conflicts: prev.conflicts.map((c) => (c.path === path ? { ...c, choice } : c)) }
        : prev,
    )
  }
  const applyNewerToAll = () => {
    if (!plan?.conflicts) return
    const next: Record<string, ConflictChoice> = { ...conflictChoicesRef.current }
    for (const c of plan.conflicts) {
      if (c.allowNewer && c.options.includes('keep-newer')) next[c.path] = 'keep-newer'
    }
    conflictChoicesRef.current = next
    setPlan((prev) =>
      prev && prev.conflicts
        ? { ...prev, conflicts: prev.conflicts.map((c) => (next[c.path] ? { ...c, choice: next[c.path] } : c)) }
        : prev,
    )
  }

  // Safety-gate dialog (§22): the plan awaiting the user's
  // three-way choice. Only set when plan.gateTriggered is true.

  // Auto re-compare on any input change (debounced). Only once
  // both sides have a folder picked (DualPane reports picked on
  // the SideSel): the default root-on-both-sides state must not
  // trigger a full scan of two drive roots — that was the
  // slow-preview complaint, and the root warning above says the
  // same thing. Copy mode (v0.33.0) needs only the source picked:
  // the target defaults to the right pane's current folder, so
  // an unpicked target is not a missing target. While unpicked,
  // no scan runs and any stale plan is cleared, never shown for
  // a selection that no longer holds. Once picked, navigation
  // keeps the old plan until the new one lands (no clearing on
  // navigation).
  const readyToPreview = !!src.picked && (direction === 'copy' || !!dst.picked)
  // 预览计划复用（v0.72.33）：计划带指纹（源/目标/方向/比较/
  // 规则/删除开关）和时间戳。开始时指纹一致且 5 分钟内才复用，
  // 否则传 null 让任务内自己扫——不再在页面上重扫一遍。序号
  // 守卫防旧预览晚到覆盖新结果。
  const planKeyOf = (j: SyncJob) =>
    JSON.stringify([j.srcMount, j.srcRef, j.dstMount, j.dstRef, j.dstCurrentRef ?? '', j.direction, j.compare, j.exclude ?? [], j.deleteEnabled ?? null])
  const [planMeta, setPlanMeta] = useState<{ key: string; at: number } | null>(null)
  const previewSeqRef = useRef(0)
  useEffect(() => {
    if (!readyToPreview) {
      setPlan(null)
      setPlanMeta(null)
      setPlanLoading(false)
      setPlanError(null)
      return
    }
    setPlanLoading(true)
    setPlanError(null)
    const seq = ++previewSeqRef.current
    const job = buildJob()
    const t = setTimeout(() => {
      previewJob(job)
        .then((p) => {
          if (previewSeqRef.current !== seq) return
          setPlan(applyConflictChoices(p))
          setPlanMeta({ key: planKeyOf(job), at: Date.now() })
          setPlanLoading(false)
        })
        .catch((e) => {
          if (previewSeqRef.current !== seq) return
          setPlan(null)
          setPlanMeta(null)
          setPlanError(friendlyError(e))
          setPlanLoading(false)
        })
    }, 600)
    return () => clearTimeout(t)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [buildJob, readyToPreview])

  const save = async (): Promise<SyncJob> => {
    const saved = await api.saveSyncJob(buildJob())
    if (!saved) throw new Error('保存任务失败')
    return saved
  }

  const handleSave = async () => {
    if (locked) {
      onToast?.('任务运行中，结束或取消后再修改。')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
    setError(null)
    try {
      onSaved(await save())
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  // 开始即建任务（v0.72.33，MultCloud 式）：保存后立刻启动
  // 后台任务并关编辑器，扫描/比对/传输都在任务里，卡片上看
  // 阶段进度和日志。刚预览的新鲜计划复用（指纹一致、5 分钟
  // 内），否则任务内自己扫。删除闸/未确认删除在任务里暂停等
  // 确认（卡片上三选一），语义不变。Agent 任务直接触发，
  // 它本来就在 Agent 上异步跑、闸门删除由 Agent 暂挂。
  const handleRun = async () => {
    if (locked) {
      onToast?.('任务运行中，结束或取消后再修改。')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
    setError(null)
    try {
      const saved = await save()
      if (effectiveRunOn !== 'local') {
        await api.triggerAgentJob(saved.id)
        onSaved(saved)
        onRan()
        onToast?.('已在 Agent 上开始同步，进度见任务卡片。')
        return
      }
      const reusable =
        plan && planMeta && !planLoading && planMeta.key === planKeyOf(buildJob()) && Date.now() - planMeta.at < 5 * 60 * 1000
          ? applyConflictChoices(plan)
          : null
      await api.startSync(saved, reusable, !confirmDeletes)
      onSaved(saved)
      onRan()
      onToast?.('同步任务已开始，进度和日志见任务卡片。')
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  // ---- Batch creation (multi-select, v0.8.3) ----
  // Semantics, decided against the existing model rather than
  // changing it: SyncJob is single-source / single-target, so a
  // batch is one job per selected entry — never one job holding
  // many entries. Source multi-select drives the batch (each
  // selected source entry = one job, all to the same target
  // root); target multi-select adds destinations (each selected
  // target entry = one more destination); both multi-selected
  // means the cartesian product, one job per (source, target)
  // pair. Folder entries are recursive (contain all contents),
  // like the sync compare itself. Job names are the typed name
  // plus " — entry name" (and " → target name" when there are
  // several targets), so the list stays readable.
  //
  // A batch is created only — never run immediately: the preview
  // above only covers the root pair, and running an un-previewed
  // batch (mirror deletes!) blind would be unsafe. The user runs
  // each created job from the list, where its own preview and
  // delete confirmation apply.
  const srcMulti = src.multi ?? []
  const dstMulti = dst.multi ?? []
  const batchSources = srcMulti.length > 0 ? srcMulti : [{ ref: src.ref, label: src.label }]
  const batchTargets = dstMulti.length > 0 ? dstMulti : [{ ref: dst.ref, label: dst.label }]
  const batchCount = batchSources.length * batchTargets.length
  const isBatch = srcMulti.length > 0 || dstMulti.length > 0

  // Target-must-be-a-folder guard (v0.27.0): a job whose target is
  // the mount root would mirror/delete against the whole drive.
  // The editor shows a red banner and blocks saving until the user
  // picks a folder on the target side. Mirror / bidirectional
  // only — Copy mode (v0.33.0) is exempt: an unpicked target
  // means "the folder currently browsed on the right", so there
  // is no missing-folder state to warn about or block saving on.
  // Batch: every effective target is checked (multi empty = the
  // single root above, so the same rule covers it). Backend
  // ValidateJob is untouched: jobs saved before this version keep
  // running, and editing one shows the same guard until a folder
  // is picked.
  const dstIsRoot = direction !== 'copy' && batchTargets.some((d) => isRootTarget(mounts, { mountId: dst.mountId, ref: d.ref }))

  // v0.53.0：目标未选时按钮保持可点，点后 Toast 说清原因，
  // 而不是直接置灰（置灰的按钮点不动，原因只能靠旁边的
  // error-box 猜）。保存按钮同时不再被比对进行中禁用（第
  // 31 项）——正在比对时保存用的是当前编辑值，不用等预览。
  const blockedReason = dstIsRoot ? '目标没有选择文件夹，请新建一个文件夹并选择它，再创建同步任务' : null
  const guardBlocked = (): boolean => {
    if (blockedReason) {
      onToast?.(blockedReason)
      return true
    }
    return false
  }

  const handleBatchCreate = async () => {
    if (locked) {
      onToast?.('任务运行中，结束或取消后再修改。')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
    setError(null)
    try {
      const base = name.trim() || initial?.name || defaultJobName()
      const created: SyncJob[] = []
      for (const s of batchSources) {
        for (const d of batchTargets) {
          const jobName =
            batchCount > 1
              ? batchTargets.length > 1
                ? `${base} — ${s.label} → ${d.label}`
                : `${base} — ${s.label}`
              : base
          const job = jobFromEditor({
            id: newId('job'),
            name: jobName,
            src: { ...src, ref: s.ref, label: s.label },
            dst: { ...dst, ref: d.ref, label: d.label },
            direction,
            compare,
            deleteEnabled,
            exclude,
            schedule,
            runOn: effectiveRunOn,
            agentId: effectiveRunOn === 'agent' ? agentId : '',
      continuous: continuous && srcSupportsDelta,
            noSpool,
            enabled: true,
            createdAt: new Date().toISOString(),
            updatedAt: new Date().toISOString(),
          })
          const saved = await api.saveSyncJob(job)
          if (!saved) throw new Error('保存任务失败')
          created.push(saved)
        }
      }
      if (onBatchSaved) onBatchSaved(created)
      else for (const c of created) onSaved(c)
      // No Toast here: the page's afterBatchSaved reports the
      // batch once (two Toasts used to stack — screenshot 03f).
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  const counts = plan ? planCounts(plan) : null
  const deletes = plan?.items.filter((it) => it.action === 'delete') ?? []
  const srcName = src.label || mounts.find((m) => m.id === src.mountId)?.displayName || '左侧'
  const dstName = dst.label || mounts.find((m) => m.id === dst.mountId)?.displayName || '右侧'

  // Grid filter (v0.35.0): which action the chips show. 'all' is
  // the default — and the only view that shows everything, since
  // same files are never rows (see Plan.SameCount). The filter
  // resets when a fresh preview lands (new items array) — the
  // documented "adjust state during render" pattern — but
  // survives conflict-choice clicks, which replace the plan
  // object while keeping the same items array.
  type PlanFilter = 'all' | 'upload' | 'update' | 'delete' | 'conflict'
  const [planFilter, setPlanFilter] = useState<PlanFilter>('all')
  // planNote is the info line under the chips for the two
  // categories that have counts but no rows: same files (counted
  // in plan.sameCount, never listed) and excluded files
  // (plan.filteredOut). Clicking either chip toggles its note.
  const [planNote, setPlanNote] = useState<'same' | 'excluded' | null>(null)
  const [prevPlanItems, setPrevPlanItems] = useState(plan?.items)
  if (prevPlanItems !== plan?.items) {
    setPrevPlanItems(plan?.items)
    setPlanFilter('all')
    setPlanNote(null)
  }
  const visibleItems = useMemo(() => {
    const items = plan?.items ?? []
    if (planFilter === 'all') return items
    return items.filter((it) => it.action === planFilter)
  }, [plan?.items, planFilter])
  const shownItems = visibleItems.slice(0, 100)

  return (
    <div className="dual-box">
      {locked && (
        <div className="error-box" role="alert" style={{ marginBottom: 12 }}>
          任务运行中，结束或取消后再修改。下面是当前任务的设置，只能看不能改。
        </div>
      )}
      <div
        aria-disabled={locked || undefined}
        style={locked ? { pointerEvents: 'none', opacity: 0.55 } : undefined}
      >
      {/* 层级重排（v0.72.32）：四区块卡片 1 任务名称 /
          2 选择源和目标 / 3 同步方式 / 4 过滤规则（可折
          叠），区块标题+说明小字，不再全平铺。 */}
      <section className="sync-section">
        <div className="sync-section-head">
          <span className="sync-step">1</span>
          <div>
            <h2>任务名称</h2>
            <p className="sync-section-desc">给这个任务起个好认的名字，列表里靠它区分。</p>
          </div>
        </div>
        <input className="input" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：照片备份到 R2" aria-label="任务名称" />
      </section>

      <section className="sync-section">
        <div className="sync-section-head">
          <span className="sync-step">2</span>
          <div>
            <h2>选择源和目标</h2>
            <p className="sync-section-desc">左右各选一个文件夹：单击选中一行作同步根目录，双击进入文件夹；没选行时用当前打开的文件夹。</p>
          </div>
        </div>
        <div className="dual-panes">
          <DualPane key={`src-${initial?.id ?? 'new'}`} label="源" value={src} onChange={setSrc} mounts={mounts} />
          <div className="dual-arrow" aria-hidden>→</div>
          <DualPane key={`dst-${initial?.id ?? 'new'}`} label="目标" value={dst} onChange={setDst} mounts={mounts} />
        </div>
        {isBatch && (
          <p className="sync-sel-echo" style={{ fontSize: 13, margin: '10px 0 0', wordBreak: 'break-all' }}>
            多选批量：将创建 {batchCount} 个任务（源 {srcMulti.length > 0 ? `${srcMulti.length} 项` : '根目录'} × 目标 {dstMulti.length > 0 ? `${dstMulti.length} 项` : '根目录'}）
          </p>
        )}
        {dstIsRoot && (
          <div className="error-box" role="alert" style={{ marginTop: 12 }}>
            目标没有选择文件夹，请新建一个文件夹并选择它，再创建同步任务
          </div>
        )}
      </section>

      <section className="sync-section">
        <div className="sync-section-head">
          <span className="sync-step">3</span>
          <div>
            <h2>同步方式</h2>
            <p className="sync-section-desc">决定文件往哪边走、会不会删。拿不准就选单向复制，只加不删。</p>
          </div>
        </div>
        <div className="direction-cards" role="radiogroup" aria-label="同步方向">
          {(
            [
              ['copy', '单向复制', '源 → 目标，只加不删，最安全'],
              ['mirror', '单向镜像', '目标与源完全一致，多出来的会删'],
              ['bidirectional', '双向同步', '两边互相补齐，冲突各留一份'],
            ] as const
          ).map(([v, title, desc]) => (
            <button
              key={v}
              type="button"
              role="radio"
              aria-checked={direction === v}
              className={`direction-card${direction === v ? ' selected' : ''}`}
              onClick={() => setDirection(v)}
            >
              <span className="direction-card-title">
                {title}
                {direction === v && <IconCheck size={15} />}
              </span>
              <span className="direction-card-desc">{desc}</span>
            </button>
          ))}
        </div>
      </section>

      <section className="sync-section">
        <div className="sync-section-head">
          <span className="sync-step">4</span>
          <div style={{ flex: 1, minWidth: 0 }}>
            <h2>过滤规则</h2>
            <p className="sync-section-desc">
              {exclude.length === 0 ? '全部同步，没有排除任何文件。' : `排除 ${exclude.length} 条规则匹配的文件，不参与同步。`}
            </p>
          </div>
          <button type="button" className="btn btn-sm" aria-expanded={showFilters} onClick={() => setShowFilters((v) => !v)}>
            {showFilters ? '收起' : '展开编辑'}
          </button>
        </div>
        {showFilters && (
          <div className="field" style={{ marginBottom: 0 }}>
            <label>排除规则（一行一个，留空 = 全部同步）</label>
            <textarea
              className="textarea"
              value={excludeText}
              onChange={(e) => setExcludeText(e.target.value)}
              placeholder={'*.tmp\n.DS_Store\nnode_modules'}
            />
            <div style={{ display: 'flex', gap: 8, marginTop: 6 }}>
              <button className="btn btn-sm" onClick={() => setExcludeText(DEFAULT_EXCLUDE_RULES.join('\n'))}>
                恢复默认
              </button>
              <button className="btn btn-sm" onClick={() => setExcludeText('')}>
                清空（全部同步）
              </button>
              <button
                type="button"
                className="btn btn-sm"
                aria-expanded={showDefaultRules}
                onClick={() => setShowDefaultRules((v) => !v)}
              >
                {showDefaultRules ? '▾ 默认规则说明' : '▸ 默认规则说明'}
              </button>
            </div>
            {showDefaultRules && (
              <ul style={{ margin: '8px 0 0', paddingLeft: 16, fontSize: 12 }} className="muted">
                {DEFAULT_EXCLUDE_RULES.map((r) => (
                  <li key={r} style={{ marginBottom: 2 }}>
                    <code>{r}</code> — {EXCLUDE_RULE_NOTES[r]}
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </section>

      {/* 高级选项（v0.53.0）：比较方式、删除、执行位置/Agent、
          定时收进折叠区，默认收起；摘要行写清当前值。首屏只留
          名称、双栏、方向、过滤规则。 */}
      <div style={{ marginTop: 16 }}>
        <button
          type="button"
          className="advanced-toggle"
          aria-expanded={showAdvanced}
          onClick={() => setShowAdvanced((v) => !v)}
        >
          <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
            <circle cx="12" cy="12" r="3" />
            <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z" />
          </svg>
          高级选项
          <span className="advanced-summary">{advancedSummary}</span>
          <span className="advanced-chevron" aria-hidden="true">▾</span>
        </button>
        {showAdvanced && (
          <div style={{ marginTop: 12 }}>
          <div className="field" style={{ marginBottom: 8 }}>
            <label>比较方式</label>
            <SearchableSelect
              value={compare}
              onChange={(v) => {
                setCompareTouched(true)
                setCompare(v as SyncJob['compare'])
              }}
              ariaLabel="比较方式"
              showLabel
              options={(['size+time', 'size', 'checksum'] as const).map((v) => ({
                value: v,
                label: `${compareLabel(v)}${defaultCompare === v ? '（默认）' : ''}${
                  v === 'size+time' && timeCompareUnavailable
                    ? '（目标不支持保留修改时间，不可用）'
                    : v === 'checksum' && checksumUnavailable
                      ? '（跨厂商校验算法不同，不可用）'
                      : ''
                }`,
                disabled:
                  (v === 'size+time' && timeCompareUnavailable) ||
                  (v === 'checksum' && checksumUnavailable),
              }))}
            />
            {compareRisky && (
              <div className="hint" style={{ marginTop: 6 }}>
                {compare === 'checksum'
                  ? '源和目标是不同厂商，校验值算法不同、比不了，会回退到大小 + 修改时间'
                  : '目标网盘不支持上传保留源修改时间，它的修改时间是上传时间，和源端对不上'}
                ，已传好的文件会被判成「待更新」每轮重复传。这个任务已选的比较方式在当前源/目标下不可用，建议改成「仅大小」。
                <button
                  type="button"
                  className="btn btn-sm"
                  style={{ marginLeft: 8 }}
                  onClick={() => {
                    setCompareTouched(true)
                    setCompare('size')
                  }}
                >
                  改成仅大小
                </button>
              </div>
            )}
            {!compareRisky && (timeCompareUnavailable || checksumUnavailable) && (
              <div className="hint" style={{ marginTop: 6 }}>
                {timeCompareUnavailable
                  ? '「大小 + 修改时间」已置灰：目标网盘不支持上传保留源修改时间，它的修改时间是上传时间，和源端对不上，用了会把已传文件判成待更新重复传。'
                  : ''}
                {checksumUnavailable ? '「校验值」已置灰：源和目标是不同厂商，校验算法不同、比不了。' : ''}
              </div>
            )}
            {!compareRisky && crossMount && compare === 'size' && initial == null && !compareTouched && (
              <div className="hint" style={{ marginTop: 6 }}>
                目标网盘不支持上传保留源修改时间，已自动用「仅大小」：它的修改时间是上传时间，用大小 + 修改时间会把已传文件判成待更新重复传。
              </div>
            )}
            {crossMount && dstPreservesTime && compare === 'size+time' && (
              <div className="hint" style={{ marginTop: 6 }}>
                目标网盘支持上传保留源修改时间，跨盘用「大小 + 修改时间」对比成立，不会重复传已传好的文件。
              </div>
            )}
          </div>
          <div className="field" style={{ marginBottom: 8 }}>
            <label>删除目标端文件</label>
            <SearchableSelect
              value={deleteEnabled === null ? 'follow' : deleteEnabled ? 'on' : 'off'}
              onChange={(v) => setDeleteEnabled(v === 'follow' ? null : v === 'on')}
              ariaLabel="删除目标端文件"
              showLabel
              options={[
                { value: 'follow', label: `跟随全局（当前全局：${globalDeleteDefault ? '开' : '关'}）` },
                { value: 'on', label: '本任务允许删除' },
                { value: 'off', label: '本任务不删除' },
              ]}
            />
            <div className="hint">关着时同步永远不删文件：目标端删掉的文件，下次同步会从源端拷回来。</div>
          </div>
          <div className="field">
            <label>执行位置</label>
            <Segmented
              ariaLabel="执行位置"
              value={effectiveRunOn === 'agent' ? 'agent' : 'local'}
              onChange={(v) => setRunOn(v)}
              options={[
                { value: 'local' as const, label: '本机' },
                { value: 'agent' as const, label: '指定 Agent', disabled: hasLocalSide },
              ]}
            />
            {hasLocalSide && <div className="hint">含本地文件夹，只能在本机执行，Agent 选项已置灰。</div>}
          </div>
          {effectiveRunOn === 'agent' && (
            <div className="field">
              <label>Agent</label>
              {agents.length === 0 ? (
                <div className="hint">还没添加 Agent：先去设置 → Agent 添加一个，再回来选。</div>
              ) : (
                <SearchableSelect
                  value={agentId}
                  onChange={(v) => setAgentId(v)}
                  ariaLabel="Agent"
                  showLabel
                  options={agents.map((a) => ({
                    value: a.id,
                    label: `${a.name}（${a.online ? '在线' : '离线'}）`,
                    disabled: !a.online,
                  }))}
                />
              )}
              <div className="hint">点“立即同步”时，任务配置和用到的网盘凭证会自动一起推到 Agent（不用导文件、不用口令）；桌面关掉也跑。</div>
            </div>
          )}
          <div className="field">
            <label>持续同步</label>
            <Segmented
              ariaLabel="持续同步"
              value={continuous && srcSupportsDelta ? 'on' : 'off'}
              onChange={(v) => setContinuous(v === 'on')}
              options={[
                { value: 'off' as const, label: '关' },
                { value: 'on' as const, label: '开：源端有变化自动同步', disabled: !srcSupportsDelta },
              ]}
            />
            <div className="hint">
              {srcSupportsDelta
                ? `监听源端变更（Google Drive / OneDrive / Dropbox 变更游标），攒一批自动跑增量同步；删除按上面的删除开关和安全闸。先完整同步一轮建基线，之后持续接力。${continuousOn ? '持续同步与定时互斥：定时已隐藏且不生效，关掉持续同步恢复原定时设置。' : ''}`
                : '源端网盘没有变更通知接口（只有 Google Drive / OneDrive / Dropbox 支持），持续同步不可用，可用定时或增量同步。'}
            </div>
          </div>
          <div className="field">
            <label>不落盘流式传输</label>
            <Segmented
              ariaLabel="不落盘流式传输"
              value={noSpool ? 'on' : 'off'}
              onChange={(v) => setNoSpool(v === 'on')}
              options={[
                { value: 'off' as const, label: '关：落盘断点续传' },
                { value: 'on' as const, label: '开：边下边传' },
              ]}
            />
            <div className="hint">
              边下边传不占磁盘，适合磁盘慢的执行机；代价是没有断点续传，失败的文件从头重传。关着时大文件先落盘再上传，断了能续。
            </div>
          </div>
          {!continuousOn && (
          <div className="field">
            <label>定时</label>
            <SearchableSelect
              value={scheduleKind}
              onChange={(v) => setScheduleKind(v as 'manual' | 'hourly' | 'daily')}
              ariaLabel="定时"
              showLabel
              options={[
                { value: 'manual', label: '手动：只在点“立即同步”时跑' },
                { value: 'hourly', label: '每小时跑一次' },
                { value: 'daily', label: '每天固定时间跑' },
              ]}
            />
            {scheduleKind === 'daily' && (
              <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 6 }}>
                <input
                  className="input"
                  style={{ width: 96 }}
                  type="time"
                  value={dailyTime}
                  onChange={(e) => setDailyTime(e.target.value)}
                />
                <span className="hint" style={{ margin: 0 }}>
                  {effectiveRunOn === 'agent' ? 'Agent 上按这个时间跑。' : '本机按这个时间跑（桌面要开着）。'}
                </span>
              </div>
            )}
            {scheduleKind === 'hourly' && (
              <div className="hint">{effectiveRunOn === 'agent' ? 'Agent 上每小时跑一次。' : '本机每小时跑一次（桌面要开着）。'}</div>
            )}
          </div>
          )}
          </div>
        )}
      </div>

      <h3 style={{ marginTop: 8 }}>差异预览</h3>
      {!readyToPreview ? (
        <p className="muted">
          {direction === 'copy'
            ? '请先在左侧选一个文件夹，开始差异预览（目标默认是右侧当前文件夹）'
            : '请在两边各选一个文件夹，开始差异预览'}
        </p>
      ) : (
        <>
          {planLoading && !plan && (
            <div aria-label="正在比对">
              <p className="muted">正在比对…</p>
              <div className="plan-list" aria-hidden="true">
                {[0, 1, 2].map((i) => (
                  <div key={i} style={{ display: 'flex', gap: 8, alignItems: 'center', padding: '8px 0' }}>
                    <Skeleton height={14} width={14} />
                    <Skeleton height={14} width={`${60 - i * 10}%`} />
                    <Skeleton height={14} width={90} />
                  </div>
                ))}
              </div>
            </div>
          )}
          {planLoading && plan && <p className="muted">旧的预览，正在重新比对…</p>}
          {planError && <div className="error-box">{planError}</div>}
          {plan && counts && (
            <div className={planLoading ? 'plan-stale' : undefined}>
              {/* Filter chips (v0.35.0): counts are real rows, except
                  相同 (plan.sameCount — counted by the backend, never
                  listed as rows) and 已排除 (plan.filteredOut) — those
                  two chips toggle an info line instead of filtering. */}
              <div className="plan-chips" role="group" aria-label="按动作筛选">
                {(
                  [
                    ['all', `全部 ${plan.items.length}`],
                    ['upload', `新增 ${counts.upload}`],
                    ['update', `更新 ${counts.update}`],
                    ['delete', `删除 ${counts.del}`],
                    ['conflict', `冲突 ${counts.conflict}`],
                  ] as const
                ).map(([key, label]) => (
                  <button
                    key={key}
                    type="button"
                    className={`plan-chip${planFilter === key ? ' active' : ''}`}
                    aria-pressed={planFilter === key}
                    disabled={planLoading}
                    onClick={() => {
                      setPlanFilter(key)
                      setPlanNote(null)
                    }}
                  >
                    {label}
                  </button>
                ))}
                <button
                  type="button"
                  className={`plan-chip${planNote === 'same' ? ' active' : ''}`}
                  aria-pressed={planNote === 'same'}
                  disabled={planLoading}
                  onClick={() => setPlanNote(planNote === 'same' ? null : 'same')}
                >
                  相同 {plan.sameCount ?? 0}
                </button>
                <button
                  type="button"
                  className={`plan-chip${planNote === 'excluded' ? ' active' : ''}`}
                  aria-pressed={planNote === 'excluded'}
                  disabled={planLoading}
                  onClick={() => setPlanNote(planNote === 'excluded' ? null : 'excluded')}
                >
                  已排除 {plan.filteredOut}
                </button>
              </div>
              {planNote === 'same' && (
                <p className="muted" style={{ fontSize: 12, margin: '4px 0 0' }}>
                  {plan.sameCount ?? 0} 个文件两边完全相同（大小与修改时间一致），不处理，未逐行列出。
                </p>
              )}
              {planNote === 'excluded' && (
                <p className="muted" style={{ fontSize: 12, margin: '4px 0 0' }}>
                  {plan.filteredOut} 个文件被过滤规则排除，未列出、不参与同步。
                </p>
              )}
              {plan.conflicts && plan.conflicts.length > 0 && (
                <ConflictList conflicts={plan.conflicts} onChoice={setConflictChoice} onApplyNewerAll={applyNewerToAll} />
              )}
              {plan.items.length > 0 && (
                <>
                  <PlanGrid items={shownItems} srcLabel={srcName} dstLabel={dstName} />
                  {visibleItems.length > 100 && <p className="muted">仅显示前 100 项，共 {visibleItems.length} 项。</p>}
                  {visibleItems.length === 0 && <p className="muted">没有符合筛选的项。</p>}
                </>
              )}
              {plan.items.length === 0 && !plan.deletesDeferred && <p className="muted">两边已经一致，没有要同步的内容。</p>}
              {plan.deletesDeferred && (plan.deferredDeleteCount ?? 0) > 0 && (
                <div className="notice-box" style={{ borderColor: 'var(--brand)', marginTop: 8 }}>
                  {plan.deferredDeleteCount} 个删除已暂挂（删除开关未开）：这些文件不会被删，仍留在目标端。
                </div>
              )}
              {deletes.length > 0 && (
                <label className="radio-row" style={{ marginTop: 8 }}>
                  <input type="checkbox" checked={confirmDeletes} onChange={(e) => setConfirmDeletes(e.target.checked)} />
                  <span>
                    我确认删除上面列出的 {deletes.length} 个文件（镜像/双向同步才会删文件，复制不会）。
                  </span>
                </label>
              )}
            </div>
          )}
        </>
      )}

      </div>

      {error && <div className="error-box">{error}</div>}

      <div className="dialog-actions">
        <button className="btn" onClick={onCancel}>
          取消
        </button>
        {isBatch ? (
          <button className="btn-primary" disabled={busy || locked} title={locked ? '任务运行中，结束或取消后再修改' : (blockedReason ?? undefined)} onClick={() => void handleBatchCreate()}>
            {busy ? '创建中…' : `创建 ${batchCount} 个任务`}
          </button>
        ) : (
          <>
            <button className="btn" disabled={busy || locked} title={locked ? '任务运行中，结束或取消后再修改' : (blockedReason ?? undefined)} onClick={() => void handleSave()}>
              {busy ? '保存中…' : '保存任务'}
            </button>
            <button className="btn-primary" disabled={busy || locked} title={locked ? '任务运行中，结束或取消后再修改' : (blockedReason ?? undefined)} onClick={() => void handleRun()}>
              {busy ? '正在创建任务…' : initial ? '保存并开始同步' : '创建并开始同步'}
            </button>
          </>
        )}
      </div>

    </div>
  )
}

// ---- Run history: real records, newest first. Local jobs read
// the desktop database; Agent jobs ask the Agent — its database is
// the source of truth for runs that happened while the desktop
// was off. ----

// 任务信息面板（v0.72.33 MultCloud 式，v0.72.35 做全，
// v0.72.36 层级重做：阶段步进+大进度条+统计卡片网格）：
// 当前阶段、扫描计数、比对结果（待传/更新/删除/相同/排除）、
// 传输进度（文件 x/y、字节、百分比、平均速度、已用时、预计
// 剩余）、当前文件+大小、成功/失败计数、最近错误 + 时间戳
// 日志流 + 删除闸暂停时的三选一。本地与 Agent 同一面板；
// 旧 Agent 无 phase/log 时退回一行进度并提示更新 Agent。
function RunTaskPanel({
  progress,
  job,
  mounts,
  agents,
  onResolve,
  onControl,
  onRetry,
  retryBusy,
  view = 'overview',
}: {
  // v0.72.44 层级重排：详情三页签，概览/日志分开渲染，
  // 同一份 progress 数据、同一面板语义，只拆展示层。
  view?: 'overview' | 'log'
  progress?: JobProgress
  job: SyncJob
  mounts: Mount[]
  agents: Agent[]
  onResolve: (job: SyncJob, choice: string) => void
  onControl: (job: SyncJob, action: string) => void
  onRetry?: () => void
  retryBusy?: boolean
}) {
  const logRef = useRef<HTMLDivElement>(null)
  const [logFilter, setLogFilter] = useState<'all' | 'fail' | 'phase'>('all')
  const [confirmCancel, setConfirmCancel] = useState(false)
  const logLen = progress?.log?.length ?? 0
  const running = progress?.running ?? false
  useEffect(() => {
    const el = logRef.current
    if (el && running) el.scrollTop = el.scrollHeight
  }, [logLen, running])
  // 连不上 Agent（v0.72.43 数据分工）：Agent 是执行真相，桌面
  // 不拿旧副本冒充实时——unavailable 时明确标注，以下字段至多
  // 是本次会话上次看到的状态（observedAt），不是实时进度。
  const unavailable = progress?.unavailable === true
  if (!progress || (!unavailable && !progress.running && !progress.phase && !(progress.log && progress.log.length > 0))) return null
  // 续跑累计口径（v0.72.49）：复用快照续跑时 succeeded/
  // bytesDone/done/total 只算本次这一段，之前段已完成的在
  // prior* 里。面板主数字显示累计，拆分写在小字里，不再
  // 看起来像从零重来。
  const priorSucceeded = progress.priorSucceeded ?? 0
  const priorBytes = progress.priorBytesDone ?? 0
  const priorElapsedSecs = progress.priorElapsedSecs ?? 0
  const isResume = progress.resumed === true || priorSucceeded > 0 || (progress.snapshotAgeMinutes ?? 0) > 0
  const bytesDone = (progress.bytesDone ?? 0) + priorBytes
  const totalBytes = (progress.totalBytes ?? 0) + priorBytes
  const cumDone = progress.done + priorSucceeded
  const cumTotal = progress.total + priorSucceeded
  const speed = formatSpeed(progress.speedBps ?? 0)
  const percent =
    totalBytes > 0 ? Math.min(100, Math.floor((bytesDone / totalBytes) * 100)) : cumTotal > 0 ? Math.floor((cumDone / cumTotal) * 100) : 0
  const eta =
    !unavailable && progress.running && totalBytes > 0 && (progress.speedBps ?? 0) > 0 && bytesDone < totalBytes
      ? formatDurationSecs(Math.ceil((totalBytes - bytesDone) / (progress.speedBps as number)))
      : ''
  // 终态以最新运行记录为准（v0.72.42）：详情是运行中落盘的，
  // Agent 重启中断后旧详情还写着 scanning + endedAt 零值
  // （0001-01-01），面板曾显示「正在扫描 / 已用时 0 秒 / 结束
  // 1-01-01」。后端已按运行记录对账；这里再守一层：不 running
  // 的进行中阶段一律按已中断展示，零值日期不当真实时间。
  const validMs = (v?: string) => {
    const ms = v ? Date.parse(v) : NaN
    return Number.isFinite(ms) && new Date(ms).getFullYear() > 2000 ? ms : NaN
  }
  const startedMs = validMs(progress.startedAt)
  const endedMs = validMs(progress.endedAt)
  const observedMs = validMs(progress.observedAt)
  const staleLivePhase =
    !progress.running &&
    (progress.phase === 'scanning' || progress.phase === 'comparing' ||
      progress.phase === 'transferring' || progress.phase === 'waiting-confirm')
  const phase = staleLivePhase ? 'interrupted' : progress.phase
  // 已用时：连不上时冻结在上次看到的时刻，不随桌面时钟假装
  // 还在实时推进。
  const elapsedEndMs = Number.isFinite(endedMs) ? endedMs : unavailable && Number.isFinite(observedMs) ? observedMs : Date.now()
  const segmentElapsedSecs = Number.isFinite(startedMs) && (progress.running || Number.isFinite(endedMs))
    ? Math.max(0, (elapsedEndMs - startedMs) / 1000)
    : NaN
  const elapsed = Number.isFinite(segmentElapsedSecs)
    ? formatDurationSecs(segmentElapsedSecs + priorElapsedSecs)
    : ''
  const phaseText = unavailable
    ? '连不上 Agent'
    : progress.paused && progress.running
    ? '已暂停'
    : phase === 'scanning'
      ? '正在扫描'
      : phase === 'comparing'
        ? '正在比对差异…'
        : phase === 'waiting-confirm'
          ? '已暂停，等待删除确认'
          : phase === 'transferring'
            ? '正在传输'
            : phase === 'done'
              ? '同步完成'
              : phase === 'failed'
                ? '同步失败'
                : phase === 'cancelled'
                  ? '已取消'
                  : phase === 'interrupted'
                    ? '已中断'
                    : progress.total > 0
                      ? '正在同步'
                      : '正在生成同步计划…'
  const oldAgent = !unavailable && !progress.phase && !(progress.log && progress.log.length > 0)
  const hasCompare =
    phase !== undefined &&
    phase !== 'scanning' &&
    phase !== 'comparing' &&
    (phase !== 'interrupted' || progress.total > 0)
  // 阶段步进（v0.72.36）：扫描→比对→传输→完成。waiting-confirm
  // 停在传输步前（琥珀色暂停）；failed/cancelled 不点亮步进，
  // 由顶部状态徽标说明。
  const stepIndex =
    phase === 'scanning' ? 0
    : phase === 'comparing' ? 1
    : phase === 'waiting-confirm' || phase === 'transferring' ? 2
    : phase === 'done' ? 3
    : -1
  const steps = ['扫描', '比对', '传输', '完成']
  const showBar = progress.total > 0 || phase === 'transferring' || phase === 'done'
  const indeterminate = !unavailable && progress.running && !showBar && !oldAgent
  type Stat = { label: string; value: string; sub?: string; tone?: 'ok' | 'bad' | 'warn' }
  const scanSub = (dirs?: number) =>
    `个文件 · ${dirs ?? 0} 个文件夹${isResume && (progress.snapshotAgeMinutes ?? 0) >= 0 && progress.resumeNote?.includes('未重新扫描') ? ' · 复用快照' : ''}`
  const stats: Stat[] = [
    { label: '已扫描 · 源端', value: `${progress.srcFiles ?? 0}`, sub: scanSub(progress.srcDirs) },
    { label: '已扫描 · 目标端', value: `${progress.dstFiles ?? 0}`, sub: scanSub(progress.dstDirs) },
  ]
  if (hasCompare) {
    // 待* 是剩余口径（v0.72.64）：计划总数减本段已成功，
    // 不再传了两千多个还显示待上传一万多。计划总数仍在
    // 汇总「比对」行和删除确认里用。
    const remaining = remainingCounts(progress)
    stats.push(
      { label: '待上传', value: `${remaining.upload}`, sub: '个文件' },
      { label: '待更新', value: `${remaining.update}`, sub: '个文件' },
      { label: '待删除', value: `${remaining.delete}`, sub: (progress.deferredDeletes ?? 0) > 0 ? `个文件 · 暂挂 ${progress.deferredDeletes} 个（本次不删）` : '个文件', tone: remaining.delete > 0 || (progress.deferredDeletes ?? 0) > 0 ? 'warn' : undefined },
      { label: '相同 / 已排除', value: `${progress.sameCount ?? 0}`, sub: `相同 · 排除 ${progress.filteredOut ?? 0}` },
    )
  }
  stats.push(
    {
      label: priorSucceeded > 0 ? '成功 · 累计' : '成功',
      value: `${(progress.succeeded ?? 0) + priorSucceeded}`,
      sub: priorSucceeded > 0 ? `本次 ${progress.succeeded ?? 0} · 之前已完成 ${priorSucceeded}` : '个文件',
      tone: 'ok',
    },
    { label: '失败', value: `${progress.failed ?? 0}`, sub: '个文件', tone: (progress.failed ?? 0) > 0 ? 'bad' : undefined },
    { label: '平均速度', value: speed || '—' },
    {
      label: priorElapsedSecs > 0 ? '已用时 · 累计' : '已用时',
      value: elapsed || '—',
      sub: [
        priorElapsedSecs > 0 && Number.isFinite(segmentElapsedSecs)
          ? `本次 ${formatDurationSecs(segmentElapsedSecs)} · 中断前 ${formatDurationSecs(priorElapsedSecs)}`
          : '',
        eta ? `预计还剩约 ${eta}` : '',
      ].filter(Boolean).join(' · ') || undefined,
    },
  )
  const log = progress.log ?? []
  // v0.72.37 面板加全：速度曲线 / 当前文件% / 待传队列 /
  // 源→目标行 / 和上次对比。旧 Agent 无这些字段时整块隐藏。
  const samples = progress.speedSamples ?? []
  const peakBps = samples.reduce((m, x) => Math.max(m, x.bps), 0)
  const sparkPoints =
    samples.length >= 2 && peakBps > 0
      ? samples.map((x, i) => `${(i / (samples.length - 1)) * 100},${34 - (x.bps / peakBps) * 30}`).join(' ')
      : ''
  const currentPct =
    (progress.currentSize ?? 0) > 0
      ? Math.min(100, Math.floor(((progress.currentBytes ?? 0) / (progress.currentSize as number)) * 100))
      : null
  const queue = progress.queue ?? []
  const actionLabel = (a: string) =>
    a === 'upload' ? '上传' : a === 'update' ? '更新' : a === 'delete' ? '删除' : a === 'conflict' ? '冲突' : a
  // 详情设置摘要胶囊化（v0.72.73）：逐项标签，删除允许/比较
  // 有风险带警示色、不落盘/持续带品牌色，一眼扫得出关键项。
  const compareRiskNote =
    job.srcMount !== job.dstMount && job.compare === 'size+time' && (!(job.dstMount === 'local' || (mounts.find((m) => m.id === job.dstMount)?.caps.supportsPreserveModTime ?? false)) || (job.direction === 'bidirectional' && !(job.srcMount === 'local' || (mounts.find((m) => m.id === job.srcMount)?.caps.supportsPreserveModTime ?? false))))
      ? '（目标不支持保留修改时间，易重复传，建议仅大小）'
      : job.srcMount !== job.dstMount && job.compare === 'checksum' && (job.srcMount === 'local' ? 'local' : mounts.find((m) => m.id === job.srcMount)?.provider) !== (job.dstMount === 'local' ? 'local' : mounts.find((m) => m.id === job.dstMount)?.provider)
        ? '（跨厂商校验算法不同，建议仅大小）'
        : ''
  const settingsItems: MetaItem[] = [
    { text: directionLabel(job.direction) },
    { text: `比较：${compareLabel(job.compare)}${compareRiskNote}`, tone: compareRiskNote ? 'amber' : undefined },
    // 持续同步与定时互斥（v0.72.59）：持续开着时各处都不再
    // 报定时，免得编辑器藏了、列表/详情/面板还写着定时。
    job.continuous ? { text: '持续同步开（定时不生效）', tone: 'brand' } : { text: `定时：${scheduleLabel(job.schedule)}` },
    { text: `执行：${runOnLabel(job, agents)}` },
    job.deleteEnabled == null
      ? { text: '删除：跟随全局' }
      : job.deleteEnabled
        ? { text: '删除：本任务允许', tone: 'amber' }
        : { text: '删除：本任务不删', tone: 'green' },
    { text: `排除规则 ${(job.exclude ?? []).length} 条` },
    ...(job.noSpool ? [{ text: '不落盘流式传输', tone: 'brand' as MetaTone }] : []),
  ]
  const prev = progress.prevRun
  const filteredLog = log.filter((e) =>
    logFilter === 'all' ? true : logFilter === 'fail' ? /失败|错误/.test(e.text) : /^(任务开始|扫描完成|比对完成|开始传输|同步完成|同步失败|已取消|已中断|删除安全闸|已暂停|已恢复|等待|正在取消|复用|自动续跑|续跑|跳过删除|任务设置已变|上次同步已完成)/.test(e.text),
  )
  const exportLog = () => {
    const text = log.map((e) => `${new Date(e.at).toLocaleString()} ${e.text}`).join('\n')
    const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }))
    const a = document.createElement('a')
    a.href = url
    a.download = `${job.name}-同步日志.log`
    a.click()
    URL.revokeObjectURL(url)
  }
  const logClass = (text: string) =>
    /失败|错误/.test(text) ? 'run-log-fail'
    : /^(任务开始|扫描完成|比对完成|开始传输|同步完成|同步失败|已取消|已中断|删除安全闸|已暂停|等待)/.test(text) ? 'run-log-phase'
    : /完成/.test(text) ? 'run-log-ok'
    : ''
  return (
    <div className="run-panel">
      <div className="run-panel-head">
        <span className={`run-phase-badge${unavailable || phase === 'failed' || phase === 'interrupted' ? ' bad' : phase === 'waiting-confirm' ? ' warn' : ''}`}>
          {!unavailable && progress.running && <span className="run-live-dot" />}
          {phaseText}
        </span>
        <span className="run-head-right">
          {!unavailable && progress.running && phase !== 'waiting-confirm' && (
            <>
              <button className="btn btn-sm" onClick={() => onControl(job, progress.paused ? 'resume' : 'pause')}>
                {progress.paused ? '恢复' : '暂停'}
              </button>
              {confirmCancel ? (
                <>
                  <button className="btn-danger btn-sm" onClick={() => { setConfirmCancel(false); onControl(job, 'cancel') }}>
                    确认取消？
                  </button>
                  <button className="btn btn-sm" onClick={() => setConfirmCancel(false)}>不取消</button>
                </>
              ) : (
                <button className="btn btn-sm" onClick={() => setConfirmCancel(true)}>取消任务</button>
              )}
            </>
          )}
          {showBar && <span className="run-percent">{percent}%</span>}
        </span>
      </div>
      {view === 'overview' && (
      <>
      <div className="run-route">
        <JobRoute mounts={mounts} job={job} />
      </div>
      <MetaPills className="run-settings" items={settingsItems} />
      {progress.resumeNote && <div className="run-resume-note">{progress.resumeNote}</div>}
      </>
      )}
      {unavailable && (
        <div className="error-box" style={{ marginTop: 8 }}>
          {progress.unavailableReason || '连不上 Agent，拿不到实时状态。'}
          {Number.isFinite(observedMs)
            ? `以下为上次看到的状态（${formatTime(progress.observedAt as string)}），不是实时进度；Agent 上的任务不受桌面影响，连上后自动刷新。`
            : '本次打开还没拿到过它的状态；Agent 上的任务不受桌面影响，连上后自动刷新。'}
        </div>
      )}
      {view === 'overview' && progress.running && !unavailable && (
        <div className="run-anim-strip">
          <SyncCloudAnimation
            size={150}
            paused={progress.paused === true || phase === 'waiting-confirm'}
          />
          <div className="run-anim-text">
            <div className="run-anim-phase">{phaseText}</div>
            <div className="run-anim-sub">
              {phase === 'waiting-confirm'
                ? '等你确认要不要删除，确认后继续。'
                : progress.paused
                  ? '已暂停，恢复后继续传。'
                  : progress.current
                    ? `当前文件：${progress.current}`
                    : phase === 'scanning'
                      ? '正在扫描两边的文件夹…'
                      : phase === 'comparing'
                        ? '正在比对两边差异…'
                        : progress.total > 0
                          ? `文件 ${cumDone}/${cumTotal}${speed ? ` · 平均 ${speed}` : ''}`
                          : '正在生成同步计划…'}
            </div>
          </div>
        </div>
      )}
      {view === 'overview' && (oldAgent ? (
        <p className="muted" style={{ fontSize: 12, margin: '6px 0 0' }}>
          Agent 版本较旧，没有阶段与日志信息；更新服务器上的 Agent 后这里会显示完整进度。
        </p>
      ) : (
        <>
          <ol className="run-steps">
            {steps.map((label, i) => (
              <li
                key={label}
                className={`run-step${i < stepIndex || phase === 'done' ? ' done' : ''}${i === stepIndex && phase !== 'done' ? ' current' : ''}${i === stepIndex && phase === 'waiting-confirm' ? ' paused' : ''}`}
              >
                <span className="run-step-dot">{i < stepIndex || phase === 'done' ? '✓' : i + 1}</span>
                <span className="run-step-label">{label}</span>
              </li>
            ))}
          </ol>
          {(showBar || indeterminate) && (
            <div className="run-bar-wrap">
              <div className={`run-bar${indeterminate ? ' indeterminate' : ''}`}>
                <div className="run-bar-fill" style={indeterminate ? undefined : { width: `${percent}%` }} />
              </div>
              <div className="run-bar-sub">
                {showBar
                  ? `文件 ${cumDone}/${cumTotal}${priorSucceeded > 0 ? `（含之前已完成 ${priorSucceeded}）` : ''}${totalBytes > 0 ? ` · 已传 ${formatSize(bytesDone)} / 共 ${formatSize(totalBytes)}` : ''}`
                  : phase === 'comparing' ? '正在比对两边差异…' : '正在扫描文件夹…'}
              </div>
            </div>
          )}
          {sparkPoints && (
            <div className="run-speed">
              <div className="run-speed-head">
                <span className="run-stat-label">最近速度（约 3 分钟）</span>
                <span className="run-stat-sub">
                  当前 {formatSpeed(samples[samples.length - 1].bps)} · 峰值 {formatSpeed(peakBps)}
                </span>
              </div>
              <svg className="run-spark" viewBox="0 0 100 36" preserveAspectRatio="none" aria-hidden="true">
                <polyline points={sparkPoints} fill="none" strokeWidth="1.6" vectorEffect="non-scaling-stroke" />
              </svg>
            </div>
          )}
          <div className="run-stats">
            {stats.map((st) => (
              <div key={st.label} className="run-stat">
                <div className="run-stat-label">{st.label}</div>
                <div className={`run-stat-value${st.tone ? ` ${st.tone}` : ''}`}>{st.value}</div>
                {st.sub && <div className="run-stat-sub">{st.sub}</div>}
              </div>
            ))}
          </div>
          {!unavailable && progress.current && progress.running && (
            <div className="run-current-wrap">
              <div className="run-current">
                <span className="run-stat-label">当前文件</span>
                <span className="run-current-path">{progress.current}</span>
                {(progress.currentSize ?? 0) > 0 && (
                  <span className="run-stat-sub">
                    {formatSize(progress.currentBytes ?? 0)} / {formatSize(progress.currentSize as number)}
                    {currentPct != null ? ` · ${currentPct}%` : ''}
                  </span>
                )}
              </div>
              {currentPct != null && (
                <div className="run-bar run-bar-sm">
                  <div className="run-bar-fill" style={{ width: `${currentPct}%` }} />
                </div>
              )}
            </div>
          )}
          {!unavailable && progress.running && queue.length > 0 && (
            <div className="run-queue">
              <div className="run-stat-label">接下来要传（还剩 {progress.queueRemaining ?? queue.length} 项）</div>
              {queue.map((q, i) => (
                <div key={i} className="run-queue-row">
                  <span className={`run-queue-action${q.action === 'delete' ? ' warn' : ''}`}>{actionLabel(q.action)}</span>
                  <span className="run-current-path">{q.path}</span>
                  {(q.size ?? 0) > 0 && <span className="run-stat-sub">{formatSize(q.size as number)}</span>}
                </div>
              ))}
            </div>
          )}
          {prev && (
            <div className="run-prev">
              和上次对比：上次 {formatTime(prev.startedAt)} {prev.status === 'completed' ? '完成' : prev.status === 'interrupted' ? '已中断' : prev.status === 'cancelled' ? '已取消' : '失败'}，用时{' '}
              {formatDurationSecs(prev.durationSecs)}
              {(prev.bytes ?? 0) > 0 ? `，共传 ${formatSize(prev.bytes as number)}` : ''}；本次已用时 {elapsed || '—'}
              {bytesDone > 0 ? `，已传 ${formatSize(bytesDone)}` : ''}。
            </div>
          )}
        </>
      ))}
      {view === 'overview' && !progress.running && progress.phase && (
        <div className="run-summary">
          <div className="run-stat-label">本次汇总</div>
          <div className="run-summary-grid">
            <span>结果：{phaseText}</span>
            <span>开始：{Number.isFinite(startedMs) ? formatTime(progress.startedAt as string) : '—'}</span>
            <span>结束：{Number.isFinite(endedMs) ? formatTime(progress.endedAt as string) : '—'}</span>
            <span>总用时：{elapsed || '—'}{priorElapsedSecs > 0 ? `（含中断前 ${formatDurationSecs(priorElapsedSecs)}）` : ''}</span>
            <span>扫描：源端 {progress.srcFiles ?? 0} 个文件 / {progress.srcDirs ?? 0} 个文件夹 · 目标端 {progress.dstFiles ?? 0} 个文件 / {progress.dstDirs ?? 0} 个文件夹</span>
            <span>比对：上传 {progress.toUpload ?? 0} · 更新 {progress.toUpdate ?? 0} · 删除 {progress.toDelete ?? 0}{(progress.deferredDeletes ?? 0) > 0 ? ` · 暂挂删除 ${progress.deferredDeletes}（本次没删）` : ''}{(progress.conflicts ?? 0) > 0 ? ` · 冲突 ${progress.conflicts}` : ''} · 相同 {progress.sameCount ?? 0} · 排除 {progress.filteredOut ?? 0}</span>
            <span>成功 {(progress.succeeded ?? 0) + priorSucceeded}{priorSucceeded > 0 ? `（本次 ${progress.succeeded ?? 0} · 之前已完成 ${priorSucceeded}）` : ''} · 失败 {progress.failed ?? 0} · 跳过 {progress.skipped ?? ((progress.sameCount ?? 0) + (progress.filteredOut ?? 0) + (progress.deferredDeletes ?? 0))}</span>
            <span>传输：{formatSize(bytesDone)}{totalBytes > 0 ? ` / 共 ${formatSize(totalBytes)}` : ''} · 平均 {speed || '—'}</span>
          </div>
          {(progress.failedItems?.length ?? 0) > 0 && (
            <div className="run-failed-list">
              <div className="run-stat-label">
                失败清单（共 {Math.max(progress.failed ?? 0, progress.failedItems!.length)} 项）
                {onRetry && (
                  <button className="btn btn-sm" style={{ marginLeft: 8 }} disabled={retryBusy} onClick={onRetry}>
                    {retryBusy ? '运行中…' : '重试同步'}
                  </button>
                )}
              </div>
              {progress.failedItems!.slice(0, 50).map((f, i) => (
                <div key={i} className="run-failed-row">
                  <span>{actionLabel(f.action)} {truncateRunPath(f.path)}</span>
                  <span className="muted">{friendlyErrorOrNull(f.error) ?? f.error}</span>
                </div>
              ))}
              {Math.max(progress.failed ?? 0, progress.failedItems!.length) > 50 && <div className="muted">…还有 {Math.max(progress.failed ?? 0, progress.failedItems!.length) - 50} 项，见日志。</div>}
            </div>
          )}
        </div>
      )}
      {view === 'overview' && progress.lastError && (
        <p className="run-last-error">
          最近错误：{friendlyErrorOrNull(progress.lastError) ?? progress.lastError}
        </p>
      )}
      {!unavailable && phase === 'waiting-confirm' && (
        <div className="notice-box" style={{ borderColor: 'var(--brand)', marginTop: 10 }}>
          <p style={{ margin: '0 0 8px', fontSize: 13 }}>
            {progress.gateTriggered
              ? `删除安全闸已触发：本次要删除 ${progress.toDelete ?? 0} 个文件。${progress.gateReason || ''}`
              : `本次同步要删除 ${progress.toDelete ?? 0} 个文件，请确认。`}
          </p>
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
            <button className="btn-danger" onClick={() => onResolve(job, 'confirm')}>确认删除并执行</button>
            <button className="btn" onClick={() => onResolve(job, 'non-deletes')}>只同步非删除部分</button>
            <button className="btn" onClick={() => onResolve(job, 'cancel')}>取消本次同步</button>
          </div>
        </div>
      )}
      {view === 'log' && (log.length > 0 ? (
        <div className="run-log-details">
          <div className="run-stat-label">
            任务日志（{log.length} 条{(progress.logTruncated ?? 0) > 0 ? `，更早的 ${progress.logTruncated} 条已省略` : ''}）
          </div>
          <div className="run-log-tools">
            {(['all', 'fail', 'phase'] as const).map((f) => (
              <button
                key={f}
                className={`btn btn-sm${logFilter === f ? ' run-chip-on' : ''}`}
                onClick={() => setLogFilter(f)}
              >
                {f === 'all' ? '全部' : f === 'fail' ? '只看失败' : '只看阶段'}
              </button>
            ))}
            <span style={{ flex: 1 }} />
            <button className="btn btn-sm" onClick={exportLog}>导出日志</button>
          </div>
          <div ref={logRef} className="run-log run-log-tall">
            {filteredLog.length === 0 && <div className="muted">没有符合筛选的日志。</div>}
            {filteredLog.slice(-200).map((e, i) => (
              <div key={i} className={`run-log-line ${logClass(e.text)}`}>
                <span className="run-log-time">{formatTime(e.at)}</span>
                <span>{e.text}</span>
              </div>
            ))}
          </div>
        </div>
      ) : (
        <p className="muted" style={{ fontSize: 13, margin: '8px 0 0' }}>这次运行还没有日志。</p>
      ))}
    </div>
  )
}

// RunError (v0.52.0): a failed run's reason in human words. The
// record stores the raw engine error (needed for diagnosis —
// backend run.go keeps err.Error() verbatim); the page renders
// friendlyErrorOrNull of it. When no human wording applies, only
// "同步失败。" is shown, with a retry button and a "查看原始错误"
// toggle — the raw text is one click away, never pasted on screen
// unasked.
function RunError({ error, onRetry, retryBusy }: { error: string; onRetry?: () => void; retryBusy?: boolean }) {
  const [showRaw, setShowRaw] = useState(false)
  const friendly = friendlyErrorOrNull(error)
  if (friendly !== null) {
    return <div style={{ fontSize: 12, color: 'var(--danger, #c0392b)', marginTop: 4 }}>{friendly}</div>
  }
  // 具体化（v0.72.38）：引擎错误带动作+路径+原因
  // （sync: copy /path: <cause> / app: preview scan source:
  // <cause>），拆出来说清哪一步、哪个文件、什么原因，
  // 不再只写一句“同步失败”。
  const causeText = (cause: string) => {
    const f = friendlyErrorOrNull(cause)
    if (f !== null) return f
    const chars = Array.from(cause.trim())
    return chars.length > 160 ? `${chars.slice(0, 160).join('')}…` : cause.trim()
  }
  const scanMatch = error.match(/preview scan (source|target):\s*(.+)$/s)
  const itemMatch = error.match(/sync: (copy|read|delete|conflict) (.+?):\s*(.+)$/s)
  const specific = scanMatch
    ? `扫描${scanMatch[1] === 'source' ? '源端' : '目标端'}时失败：${causeText(scanMatch[2])}`
    : itemMatch
      ? `${{ copy: '复制', read: '读取', delete: '删除', conflict: '处理冲突' }[itemMatch[1] as 'copy' | 'read' | 'delete' | 'conflict']} ${truncateRunPath(itemMatch[2])} 时失败：${causeText(itemMatch[3])}`
      : null
  return (
    <div style={{ fontSize: 12, marginTop: 4 }}>
      <span style={{ color: 'var(--danger, #c0392b)', wordBreak: 'break-all' }}>{specific ?? '同步失败。'}</span>
      {onRetry && (
        <button className="btn btn-sm" style={{ marginLeft: 8 }} disabled={retryBusy} onClick={onRetry}>
          {retryBusy ? '运行中…' : '重新同步'}
        </button>
      )}
      <button className="btn btn-sm" style={{ marginLeft: 8 }} onClick={() => setShowRaw((v) => !v)}>
        {showRaw ? '收起原始错误' : '查看原始错误'}
      </button>
      {showRaw && (
        <div className="muted" style={{ marginTop: 4, wordBreak: 'break-all' }}>
          {error}
        </div>
      )}
    </div>
  )
}

// truncateRunPath caps one plan path in the run-history summary
// (v0.72.38): keep the head (folder) and tail (file name), elide
// the middle — a single very long file name must not dump the
// whole card.
function truncateRunPath(path: string): string {
  const chars = Array.from(path)
  if (chars.length <= 48) return path
  return `${chars.slice(0, 24).join('')}…${chars.slice(-20).join('')}`
}

// synthesizeDetail builds a panel view from a run record that
// predates detail persistence (v0.72.39): counts from the plan
// summary, no log — the summary says so instead of inventing.
function synthesizeDetail(job: SyncJob, r: RunResponse): JobProgress {
  const run = r.run
  const items = r.items ?? []
  const transferred = items.reduce(
    (sum, it) => (it.action === 'upload' || it.action === 'update' || it.action === 'conflict' ? sum + (it.size || 0) : sum),
    0,
  )
  // 刚启动的运行详情可能还没落盘（v0.72.72）：运行记录已是
  // running/pending 时按正在扫描展示，不能落到 failed/已中断。
  const live = run.status === 'running' || run.status === 'pending'
  return {
    jobId: job.id,
    running: live,
    runId: run.id,
    startedAt: run.startedAt,
    endedAt: run.endedAt ?? undefined,
    done: items.filter((it) => it.done).length,
    total: items.length,
    bytesDone: run.status === 'completed' ? transferred : 0,
    totalBytes: transferred,
    phase: live ? 'scanning' : run.status === 'completed' ? 'done' : run.status === 'cancelled' ? 'cancelled' : run.status === 'interrupted' ? 'interrupted' : 'failed',
    toUpload: run.plan?.toUpload ?? 0,
    toUpdate: run.plan?.toUpdate ?? 0,
    toDelete: run.plan?.toDelete ?? 0,
    succeeded: items.filter((it) => it.done).length,
    uploadSucceeded: items.filter((it) => it.done && it.action === 'upload').length,
    updateSucceeded: items.filter((it) => it.done && it.action === 'update').length,
    deleteSucceeded: items.filter((it) => it.done && it.action === 'delete').length,
    deferredDeletes: run.plan?.deferredDeletes ?? run.deferredDeletes ?? 0,
    conflicts: run.plan?.conflicts ?? 0,
    // v0.72.66: plan summary carries same/filtered; without
    // these the synthesized summary read 相同 0 · 排除 0 · 跳过 0.
    sameCount: run.plan?.sameCount ?? 0,
    filteredOut: run.plan?.filteredOut ?? 0,
    skipped: (run.plan?.sameCount ?? 0) + (run.plan?.filteredOut ?? 0) + (run.plan?.deferredDeletes ?? run.deferredDeletes ?? 0),
    failed: items.filter((it) => it.error).length,
    lastError: run.error || undefined,
    failedItems: items.filter((it) => it.error).map((it) => ({ path: it.path, action: it.action, error: it.error as string })),
    log: [{ at: run.startedAt, text: live ? '任务刚开始，正在扫描…' : '这次运行在详情持久化之前，没有保存完整日志；以上为运行记录汇总。' }],
  }
}

function RunHistory({
  runs,
  loading,
  error,
  onRetry,
  retryBusy,
  selectedRunId,
  onSelect,
}: {
  runs: RunResponse[]
  loading: boolean
  error: string | null
  // v0.52.0: 失败行的重试入口（调卡片的“立即同步”同一路）。
  onRetry?: () => void
  retryBusy?: boolean
  // v0.72.39: 点某条记录切换本任务面板看那次运行。
  selectedRunId?: string | null
  onSelect?: (run: RunResponse) => void
}) {
  if (loading) return <p className="muted">正在拉运行记录…</p>
  if (error) return <div className="error-box">{error}</div>
  if (runs.length === 0) return <p className="muted">还没有运行记录。</p>
  return (
    <div className="plan-list" style={{ marginTop: 8 }}>
      {runs.map((r) => {
        const run = r.run
        const p = run.plan
        // Deferred deletes survive both as Run.deferredDeletes and
        // inside the plan summary — either one is the same number.
        const deferredShown = p?.deferredDeletes ?? run.deferredDeletes ?? 0
        // History stats (v0.48.0): transferred bytes are the copy
        // items' sizes (deletes move nothing); duration is
        // endedAt - startedAt; average speed is bytes / duration
        // — the same formula as the live line, so a finished run
        // reads consistently with how it looked while running.
        // A failed run shows duration only: how much it actually
        // moved is unknown (its items are all marked undone),
        // so neither bytes nor speed is guessed.
        const items = r.items ?? []
        const transferred = items.reduce(
          (s, it) => (it.action === 'upload' || it.action === 'update' || it.action === 'conflict' ? s + (it.size || 0) : s),
          0,
        )
        const durMs =
          run.endedAt != null ? new Date(run.endedAt).getTime() - new Date(run.startedAt).getTime() : null
        const durSecs = durMs != null && durMs >= 0 ? Math.floor(durMs / 1000) : null
        const avgSpeed =
          run.status === 'completed' && transferred > 0 && durSecs != null && durSecs > 0
            ? transferred / durSecs
            : 0
        const statsLine =
          durSecs == null || run.status === 'interrupted'
            ? ''
            : run.status === 'completed' && transferred > 0 && avgSpeed > 0
              ? `共传 ${formatSize(transferred)} · 用时 ${formatDurationSecs(durSecs)} · 平均 ${formatSpeed(avgSpeed)}`
              : durSecs === 0
                ? '用时不到 1 秒'
                : `用时 ${formatDurationSecs(durSecs)}`
        return (
          <div
            key={run.id}
            className="plan-row"
            style={{ display: 'block', cursor: onSelect ? 'pointer' : undefined, outline: selectedRunId === run.id ? '2px solid var(--brand)' : undefined }}
            onClick={() => onSelect?.(r)}
            title="点开在本任务面板查看这次运行"
          >
            <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
              <span className={run.status === 'completed' ? 'badge badge-green' : run.status === 'failed' ? 'badge badge-red' : 'badge badge-amber'}>
                {run.status === 'completed'
                  ? '完成'
                  : run.status === 'failed'
                    ? '失败'
                    : run.status === 'interrupted'
                      ? '已中断'
                      : run.status === 'cancelled'
                        ? '已取消'
                        : run.status === 'pending'
                          ? '等待中'
                          : '运行中'}
              </span>
              <span style={{ fontSize: 13 }}>{formatTime(run.startedAt)}</span>
              {run.endedAt && <span className="muted" style={{ fontSize: 12 }}>→ {formatTime(run.endedAt)}</span>}
              {p && (
                <span className="muted" style={{ fontSize: 12 }}>
                  上传 {p.toUpload} · 更新 {p.toUpdate} · 删除 {p.toDelete}
                  {p.conflicts ? ` · 冲突 ${p.conflicts}` : ''}
                  {deferredShown > 0 ? ` · 暂挂删除 ${deferredShown} 个` : ''}
                </span>
              )}
              {!p && deferredShown > 0 && (
                <span className="muted" style={{ fontSize: 12 }}>
                  暂挂删除 {deferredShown} 个
                </span>
              )}
            </div>
            {statsLine && (
              <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
                {statsLine}
              </div>
            )}
            {run.error && <RunError error={run.error} onRetry={onRetry} retryBusy={retryBusy} />}
            {r.items && r.items.length > 0 && (
              <div className="muted" style={{ fontSize: 12, marginTop: 4, wordBreak: 'break-all' }}>
                {/* 摘要只给计数 + 前 3 项示例，单条路径也截断：
                    一万项计划里前 10 条长文件名就能糊满整卡
                    （2026-12-14 截图）。 */}
                {`共 ${r.items.length} 项：`}
                {r.items
                  .slice(0, 3)
                  .map(
                    (it) =>
                      `${it.action === 'upload' ? '上传' : it.action === 'update' ? '更新' : it.action === 'delete' ? '删除' : it.action === 'conflict' ? '冲突' : it.action} ${truncateRunPath(it.path)}`,
                  )
                  .join(' · ')}
                {r.items.length > 3 && ` · …还有 ${r.items.length - 3} 项`}
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}

// ---- Page ----
export default function SyncJobsPage({
  mounts,
  agents,
  onRan,
  onToast,
}: {
  mounts: Mount[]
  agents: Agent[]
  onRan: () => void
  // v0.31.0：通知类消息走右上角 Toast（本页的 info 与编辑器
  // 的 doneMsg 都改走这里；App 传 pushToast）。
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [jobs, setJobs] = useState<SyncJob[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [creating, setCreating] = useState(false)
  // Job currently running via "立即同步" (list button): its button
  // is disabled and labelled 运行中…, and a second click on the
  // same job is ignored — a run with no feedback used to look like
  // nothing happened, so users clicked again and got two identical
  // run records for one intention. Agent jobs keep this set for a
  // 5s grace after the trigger (see armAgentGrace) until the
  // progress poll reports the live run; isJobRunning also checks
  // the poll, so the button stays busy for the whole run.
  const [runningId, setRunningId] = useState<string | null>(null)
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const [highlightId, setHighlightId] = useState<string | null>(null)
  const [deletingId, setDeletingId] = useState<string | null>(null)
  // 暂停/恢复进行中的任务（v0.53.0）：按钮在保存+推送期间禁用。
  const [togglingId, setTogglingId] = useState<string | null>(null)
  // 详情面板双击名称重命名（v0.72.47）。
  const [renamingId, setRenamingId] = useState<string | null>(null)
  const [renameText, setRenameText] = useState('')
  const renameSavingRef = useRef(false)
  // Deleted Agent jobs (B11, v0.25.0): deleting a job here only
  // deletes it on the desktop — there is no remote channel yet,
  // so the Agent keeps running it at 02:00 until someone runs
  // `zy-drive-agent delete --task <id>` on the server. The
  // desktop forgets the ID on delete (a rebuilt job gets a new
  // one), so the ID + which Agent it was pushed to are kept here
  // as a tombstone, in localStorage, until the user clears it.
  // Local jobs never reach an Agent and get no tombstone.
  const [deletedAgentJobs, setDeletedAgentJobs] = useState<DeletedAgentJob[]>(() => {
    try {
      const raw = window.localStorage.getItem('zydrive.deleted-agent-jobs')
      if (!raw) return []
      const parsed: unknown = JSON.parse(raw)
      if (!Array.isArray(parsed)) return []
      return parsed.filter(
        (x): x is DeletedAgentJob =>
          typeof x === 'object' && x !== null && typeof (x as DeletedAgentJob).id === 'string',
      )
    } catch {
      return []
    }
  })
  useEffect(() => {
    try {
      window.localStorage.setItem('zydrive.deleted-agent-jobs', JSON.stringify(deletedAgentJobs))
    } catch {
      // Storage full/blocked: the tombstone is a convenience,
      // losing it must not break the delete itself.
    }
  }, [deletedAgentJobs])
  // Live progress (v0.44.0): one ListJobProgress poll every 10s,
  // keyed by job ID — the source of truth for the "立即同步"
  // button's running state (an Agent run outlives the desktop
  // trigger) and for the live progress line under a running
  // record. The ref mirrors the state so the poll callback can
  // spot a running→not-running transition without re-subscribing.
  const [agentProgress, setAgentProgress] = useState<Record<string, JobProgress>>({})
  const agentProgressRef = useRef<Record<string, JobProgress>>({})
  // Grace timers for Agent triggers: after triggerAgentJob
  // returns, the Agent saves its run row a moment later, so the
  // button stays busy for 5s until the poll picks the live state
  // up. The timer clears the busy state; see armAgentGrace.
  const graceTimersRef = useRef<Record<string, number>>({})
  useEffect(() => {
    const timers = graceTimersRef.current
    return () => {
      for (const t of Object.values(timers)) window.clearTimeout(t)
    }
  }, [])
  // New-job compare default, from Settings → 同步默认 (falls back to
  // size+time when settings can't be read, e.g. dev shell).
  const [defaultCompare, setDefaultCompare] = useState<SyncJob['compare']>('size+time')
  // Global delete default, same source — for the editor's
  // "跟随全局" label.
  const [globalDeleteDefault, setGlobalDeleteDefault] = useState(false)
  // Safety-gate dialog (§22) for "立即同步": the job + plan
  // awaiting the user's three-way choice.
  const highlightRef = useRef<Record<string, HTMLDivElement | null>>({})

  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      setJobs(await api.listSyncJobs())
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
    void api
      .getSettings()
      .then((s) => {
        setDefaultCompare(s.syncCompare)
        setGlobalDeleteDefault(s.syncDeleteDefault ?? false)
      })
      .catch(() => undefined)
  }, [load])

  const afterSaved = (saved: SyncJob) => {
    setJobs((prev) => {
      const i = prev.findIndex((j) => j.id === saved.id)
      if (i >= 0) {
        const next = [...prev]
        next[i] = saved
        return next
      }
      // 新任务插到最前（v0.72.72）：后端列表是创建时间倒序，
      // append 会让刚创建的任务沉在最下面直到刷新页面。
      return [saved, ...prev]
    })
    setCreating(false)
    setExpandedId(null)
    setSelectedJobId(saved.id)
    setHighlightId(saved.id)
    setTimeout(() => {
      highlightRef.current[saved.id]?.scrollIntoView({ behavior: 'smooth', block: 'center' })
    }, 100)
  }

  // Batch creation (multi-select): all created jobs land at once,
  // the editor closes, the first new job is highlighted, and a
  // notice says how many were created (they are created only —
  // the user runs each from the list).
  const afterBatchSaved = (created: SyncJob[]) => {
    // 同 afterSaved：整批新任务插到最前，批内保持创建顺序。
    setJobs((prev) => [...created, ...prev])
    setCreating(false)
    setExpandedId(null)
    onToast?.(`已创建 ${created.length} 个任务，只创建、没有运行，请在列表里逐个确认后再开始同步。`)
    if (created.length > 0) {
      setSelectedJobId(created[0].id)
      setHighlightId(created[0].id)
      setTimeout(() => {
        highlightRef.current[created[0].id]?.scrollIntoView({ behavior: 'smooth', block: 'center' })
      }, 100)
    }
  }

  // Grace after an Agent trigger (v0.44.0): triggerAgentJob
  // returns before the Agent saves its run row, so the button
  // stays busy for 5s until the progress poll reports the live
  // run. The timer clears the busy state; runNow's finally only
  // clears it when no grace is armed.
  const armAgentGrace = (job: SyncJob) => {
    window.clearTimeout(graceTimersRef.current[job.id])
    graceTimersRef.current[job.id] = window.setTimeout(() => {
      delete graceTimersRef.current[job.id]
      setRunningId((cur) => (cur === job.id ? null : cur))
    }, 5000)
  }

  // 立即同步 = 建任务（v0.72.33）：本机任务扫描/比对/传输全在
  // 后台任务里，卡片看阶段+日志，删除闸在任务里暂停等确认；
  // Agent 任务直接触发（闸门删除由 Agent 暂挂，语义不变）。
  const runNow = async (job: SyncJob) => {
    if (runningId === job.id) return
    setError(null)
    setRunningId(job.id)
    try {
      if (job.runOn !== 'local') {
        await api.triggerAgentJob(job.id)
        setSelectedJobId(job.id)
        setTabByJob((prev) => ({ ...prev, [job.id]: 'overview' }))
        setSelectedRunByJob((prev) => ({ ...prev, [job.id]: null }))
        onToast?.(`已在 Agent 上开始同步“${job.name}”。`)
        await refreshAgentProgress()
        armAgentGrace(job)
        await loadRuns(job.id)
        onRan()
        return
      }
      await api.startSync(job, null, false)
      onToast?.(`同步任务“${job.name}”已开始，进度和日志见右侧详情面板。`)
      setSelectedJobId(job.id)
        setTabByJob((prev) => ({ ...prev, [job.id]: 'overview' }))
      setSelectedRunByJob((prev) => ({ ...prev, [job.id]: null }))
      await refreshAgentProgress()
      onRan()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      if (!graceTimersRef.current[job.id]) setRunningId(null)
    }
  }

  // 增量同步（v0.72.51）：上一轮完成之后，只传源端新变化；
  // 没有基线时后端人话报错，提示先完整同步一次。
  const runIncremental = async (job: SyncJob) => {
    if (runningId === job.id) return
    setError(null)
    setRunningId(job.id)
    try {
      if (job.runOn !== 'local') {
        await api.triggerAgentJobIncremental(job.id)
        onToast?.(`已在 Agent 上开始增量同步“${job.name}”。`)
        armAgentGrace(job)
      } else {
        await api.startSyncIncremental(job)
        onToast?.(`增量同步“${job.name}”已开始，进度和日志见右侧详情面板。`)
      }
      setSelectedJobId(job.id)
      setTabByJob((prev) => ({ ...prev, [job.id]: 'overview' }))
      setSelectedRunByJob((prev) => ({ ...prev, [job.id]: null }))
      await refreshAgentProgress()
      if (job.runOn !== 'local') await loadRuns(job.id)
      onRan()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      if (!graceTimersRef.current[job.id]) setRunningId(null)
    }
  }

  // 面板内暂停/恢复/取消（v0.72.37）。
  const controlJob = async (job: SyncJob, action: string) => {
    try {
      await api.controlSyncJob(job.id, action)
      onToast?.(
        action === 'pause'
          ? `任务“${job.name}”已暂停。`
          : action === 'resume'
            ? `任务“${job.name}”已恢复。`
            : `任务“${job.name}”正在取消。`,
      )
      await refreshAgentProgress()
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  // 任务内暂停确认（删除闸/未确认删除）：三选一答给后台任务。
  const resolveConfirm = async (job: SyncJob, choice: string) => {
    try {
      await api.resolveSyncConfirm(job.id, choice)
      await refreshAgentProgress()
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  // 一任务一面板（v0.72.39）+ 层级重排（v0.72.44）：
  // 左侧紧凑任务列表点选，右侧详情面板只展示选中任务，
  // 页签（概览/日志/运行记录）按 jobId 各记各的。
  const [selectedJobId, setSelectedJobId] = useState<string | null>(() => {
    try { return localStorage.getItem('zydrive.syncSelectedJob') } catch { return null }
  })
  useEffect(() => {
    try {
      if (selectedJobId) localStorage.setItem('zydrive.syncSelectedJob', selectedJobId)
    } catch { /* ignore */ }
  }, [selectedJobId])
  const selectedJobRef = useRef<string | null>(null)
  selectedJobRef.current = selectedJobId
  const [tabByJob, setTabByJob] = useState<Record<string, 'overview' | 'log' | 'runs'>>({})
  const [deletedOpen, setDeletedOpen] = useState(false)
  const [selectedRunByJob, setSelectedRunByJob] = useState<Record<string, string | null>>({})
  const [detailByKey, setDetailByKey] = useState<Record<string, JobProgress | null>>({})
  const selectJob = (job: SyncJob) => {
    setSelectedJobId(job.id)
    void loadRuns(job.id)
  }
  const [runsByJob, setRunsByJob] = useState<Record<string, RunResponse[]>>({})
  const [runsLoadingId, setRunsLoadingId] = useState<string | null>(null)
  const [runsError, setRunsError] = useState<Record<string, string>>({})
  const loadRuns = useCallback(async (jobId: string) => {
    setRunsLoadingId(jobId)
    try {
      const runs = await api.listJobRuns(jobId)
      setRunsByJob((prev) => ({ ...prev, [jobId]: runs }))
      // v0.72.40: 打开面板默认看最近一次运行——live 详情缺失
      // （旧运行/重启后）时拉最近一次的持久化详情，没有就由
      // 渲染层用运行记录合成，不再误报「还没跑过」。
      const latest = runs[0]
      if (latest) {
        const key = `${jobId}/${latest.run.id}`
        // 每次拉记录都重新拉最近一次详情（v0.72.43 数据分工）：
        // Agent 任务以 Agent 上的详情为准，不回放前端旧缓存。
        void api.getJobRunDetail(jobId, latest.run.id)
          .then((detail) => setDetailByKey((cur) => ({ ...cur, [key]: detail })))
          .catch(() => setDetailByKey((cur) => ({ ...cur, [key]: null })))
      }
      setRunsError((prev) => {
        const next = { ...prev }
        delete next[jobId]
        return next
      })
      return runs
    } catch (e) {
      setRunsError((prev) => ({ ...prev, [jobId]: friendlyError(e) }))
      return []
    } finally {
      setRunsLoadingId(null)
    }
  }, [])

  const selectRun = async (job: SyncJob, r: RunResponse) => {
    setSelectedRunByJob((prev) => ({ ...prev, [job.id]: r.run.id }))
    const key = `${job.id}/${r.run.id}`
    // 每次打开都重新拉（v0.72.43）：Agent 任务详情以 Agent 为准，
    // 不用前端缓存的旧详情冒充当前状态。
    try {
      const detail = await api.getJobRunDetail(job.id, r.run.id)
      setDetailByKey((prev) => ({ ...prev, [key]: detail }))
    } catch {
      setDetailByKey((prev) => ({ ...prev, [key]: null }))
    }
    // 点记录切回概览看那次运行（v0.72.44）。
    setTabByJob((prev) => ({ ...prev, [job.id]: 'overview' }))
  }

  // 选中任务（或默认第一个）打开即拉运行记录，详情面板
  // 默认展示最近一次运行。
  const loadedRunsRef = useRef<Set<string>>(new Set())
  useEffect(() => {
    const target = jobs.find((j) => j.id === selectedJobId) ?? jobs[0]
    if (target && !loadedRunsRef.current.has(target.id)) {
      loadedRunsRef.current.add(target.id)
      void loadRuns(target.id)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobs, selectedJobId])

  // Quiet reload for job.done / job.failed events (v0.22.0):
  // same listing, no page skeleton — a background completion
  // must not flash the page away.
  const loadQuiet = useCallback(async () => {
    try {
      setJobs(await api.listSyncJobs())
    } catch {
      // Keep the old list; the next visit reloads it.
    }
  }, [])

  // Live progress poll (v0.44.0): one bulk call every 10s while
  // the page is open and at least one Agent job exists — the
  // source of truth for the "立即同步" button's running state
  // and the live progress line under a running record. 10s is
  // timely for a run that lasts minutes without hammering the
  // SSH tunnel (the mounts poll beside it runs every 2s). A
  // failed poll keeps the last known state — a transient tunnel
  // blip must not flash the buttons back to clickable. A job
  // that disappears from the reply (Agent unreachable / predates
  // the endpoint) is NOT treated as finished: only a reply that
  // still names the job with running=false ends the busy state.
  // A running→not-running transition with the history open
  // refreshes it (the finished record) and the list (lastRunAt).
  const refreshAgentProgress = useCallback(async () => {
    try {
      const list = await api.listJobProgress()
      const next: Record<string, JobProgress> = {}
      for (const p of list) next[p.jobId] = p
      const prev = agentProgressRef.current
      agentProgressRef.current = next
      setAgentProgress(next)
      // 还没选任务时，默认选中正在跑的那个（不抢用户已选的）。
      const runningIds = list.filter((p) => p.running && !p.unavailable).map((p) => p.jobId)
      if (runningIds.length > 0 && !selectedJobRef.current) {
        setSelectedJobId(runningIds[0])
      }
      let ended = false
      for (const id of Object.keys(prev)) {
        if (prev[id]?.running && !prev[id]?.unavailable && next[id] && !next[id].running && !next[id].unavailable) {
          ended = true
          if (selectedJobRef.current === id) void loadRuns(id)
        }
      }
      if (ended) {
        void loadQuiet()
        onRan()
      }
    } catch {
      // 轮询本身失败（v0.72.43）：已有状态一律标为连不上+
      // 上次看到时间，不继续冒充实时。
      setAgentProgress((cur) => {
        const next: Record<string, JobProgress> = {}
        for (const [id, p] of Object.entries(cur)) {
          next[id] = p.unavailable ? p : { ...p, unavailable: true, unavailableReason: '连不上 Agent，拿不到实时状态。' }
        }
        agentProgressRef.current = next
        return next
      })
    }
  }, [loadRuns, loadQuiet, onRan])

  // v0.53.0: the 10s poll is no longer gated on hasAgentJob —
  // ListJobProgress serves local runs through the same channel
  // (v0.48.0), so a local run shows live progress on its card
  // without any Agent job present. (A desktop has no scheduler:
  // only Agent jobs run on a timer; local jobs run when the
  // user clicks "立即同步" — the poll only reports those runs.)
  useEffect(() => {
    void refreshAgentProgress()
    const t = window.setInterval(() => void refreshAgentProgress(), 2000)
    return () => window.clearInterval(t)
  }, [refreshAgentProgress])

  // Sync completion events (v0.22.0): the same
  // "zydrive:app-event" mygo event as browse refreshes
  // (cmd/desktop/mygo.go). A job run from this page ("立即同步")
  // already reports inline with its counts in doRunNow, so its
  // event is skipped — otherwise the generic line would
  // overwrite the detailed one. Runs started elsewhere (Agent,
  // scheduled) have no inline reporter: reload the list (+ the
  // open run history, the source of truth for the failure reason
  // — the record stores the raw engine error, but the page
  // renders it through friendlyErrorOrNull and only shows the raw
  // text behind a "查看原始错误" toggle, never verbatim) and
  // leave an info line naming the job.
  // Outside a mygo window there is no event source and
  // subscribing throws; the page still reloads on visit.
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (ev.type !== 'job.done' && ev.type !== 'job.failed') return
        const job = jobs.find((j) => j.id === ev.jobId)
        if (!job || runningId === job.id) return
        void loadQuiet()
        if (selectedJobRef.current === job.id) void loadRuns(job.id)
        onRan()
        onToast?.(
          ev.type === 'job.done'
            ? `同步任务“${job.name}”已完成。`
            : `同步任务“${job.name}”失败了，原因见详情面板的运行记录。`,
          ev.type === 'job.failed' ? 'error' : undefined,
        )
      })
    } catch {
      // No mygo event source here; the page still reloads on visit.
    }
    return () => {
      off?.()
    }
  }, [jobs, runningId, loadQuiet, loadRuns, onRan])

  // 暂停/恢复（v0.53.0，Demo v8 卡片同款）：翻转 enabled 并
  // 保存。Agent 任务要把新配置推过去——Agent 的调度器收到
  // 已停用的任务会把它移除（JobUpserted），否则 Agent 上
  // 还会继续定时跑。推送失败时不静默：保存已生效，Toast 说
  // 清推送没过去。
  const toggleEnabled = async (job: SyncJob) => {
    const next: SyncJob = { ...job, enabled: !(job.enabled ?? true), updatedAt: new Date().toISOString() }
    setTogglingId(job.id)
    try {
      const saved = await api.saveSyncJob(next)
      if (!saved) throw new Error('保存任务失败')
      setJobs((prev) => prev.map((j) => (j.id === job.id ? saved : j)))
      if (next.runOn !== 'local') {
        try {
          await api.pushJobToAgent(job.id)
        } catch (e) {
          onToast?.(`任务“${job.name}”已${next.enabled ? '恢复' : '暂停'}，但推送到 Agent 失败（${friendlyError(e)}），Agent 上还是旧状态，请稍后在设置页重试推送。`, 'error')
          return
        }
      }
      onToast?.(`任务“${job.name}”已${next.enabled ? '恢复' : '暂停'}。`)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setTogglingId(null)
    }
  }

  // 持续同步手动停止/开启（v0.72.57）：翻转 continuous 并
  // 保存+推送，执行端监听随之停/启，与暂停同一条路。
  const toggleContinuous = async (job: SyncJob) => {
    const next: SyncJob = { ...job, continuous: !job.continuous, updatedAt: new Date().toISOString() }
    setTogglingId(job.id)
    try {
      const saved = await api.saveSyncJob(next)
      if (!saved) throw new Error('保存任务失败')
      setJobs((prev) => prev.map((j) => (j.id === job.id ? saved : j)))
      if (next.runOn !== 'local') {
        try {
          await api.pushJobToAgent(job.id)
        } catch (e) {
          onToast?.(`持续同步已${next.continuous ? '开启' : '停止'}，但推送到 Agent 失败（${friendlyError(e)}），Agent 上还是旧状态。`, 'error')
          return
        }
      }
      onToast?.(next.continuous ? `任务“${job.name}”持续同步已开启，源端有变化会自动增量同步。` : `任务“${job.name}”持续同步已停止。`)
      await refreshAgentProgress()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setTogglingId(null)
    }
  }

  // 双击重命名保存：走现有保存接口，Agent 任务连带推送，
  // 与暂停/恢复同一条路。空名拦截并留在编辑状态。
  const commitRename = async (job: SyncJob) => {
    if (renameSavingRef.current) return
    const name = renameText.trim()
    if (!name) {
      onToast?.('任务名称不能为空，起个名字再保存。', 'error')
      return
    }
    if (name === job.name) {
      setRenamingId(null)
      return
    }
    renameSavingRef.current = true
    try {
      const saved = await api.saveSyncJob({ ...job, name, updatedAt: new Date().toISOString() })
      if (!saved) throw new Error('保存任务失败')
      setJobs((prev) => prev.map((j) => (j.id === job.id ? saved : j)))
      setRenamingId(null)
      if (job.runOn !== 'local') {
        try {
          await api.pushJobToAgent(job.id)
        } catch (e) {
          onToast?.(`任务已改名为“${name}”，但推送到 Agent 失败（${friendlyError(e)}），Agent 上还是旧名字，请稍后在设置页重试推送。`, 'error')
          return
        }
      }
      onToast?.(`任务已改名为“${name}”。`)
    } catch (e) {
      onToast?.(`改名失败：${friendlyError(e)}`, 'error')
    } finally {
      renameSavingRef.current = false
    }
  }

  const deleteJob = async (job: SyncJob) => {
    try {
      await api.deleteSyncJob(job.id)
      setJobs((prev) => prev.filter((j) => j.id !== job.id))
      setDeletingId(null)
      if (expandedId === job.id) setExpandedId(null)
      // Agent jobs keep running on the Agent after the desktop
      // delete (no remote channel yet): keep a tombstone with the
      // task ID + which Agent it went to, so the user can still
      // clean it up with `zy-drive-agent delete --task <id>`.
      if (job.runOn !== 'local') {
        const agentName =
          agents.find((a) => a.id === (job.agentId ?? ''))?.name ??
          agents.find((a) => a.default)?.name ??
          '默认 Agent'
        const tomb: DeletedAgentJob = {
          id: job.id,
          name: job.name,
          agentId: job.agentId ?? '',
          agentName,
          deletedAt: new Date().toISOString(),
        }
        setDeletedAgentJobs((prev) => [tomb, ...prev.filter((x) => x.id !== job.id)])
        onToast?.(`任务“${job.name}”已从本机删除，Agent 上还会继续定时跑。`)
      }
    } catch (e) {
      setError(friendlyError(e))
    }
  }

  // "立即同步" is busy while the local trigger is in flight
  // (runningId) OR the progress poll says the job has a live run
  // — an Agent run outlives the desktop trigger by minutes, so
  // the local state alone used to re-enable the button while the
  // run was still going (2026-12-01 screenshot).
  const isJobRunning = (job: SyncJob) => runningId === job.id || agentProgress[job.id]?.running === true

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 12 }}>
        <h1 style={{ margin: 0 }}>同步任务</h1>
        <span style={{ flex: 1 }} />
        <button className="btn-primary" onClick={() => setCreating(true)} disabled={creating}>
          创建同步任务
        </button>
      </div>

      {error && <div className="error-box">{error}</div>}

      {creating && (
        <div className="dialog-backdrop" onClick={() => setCreating(false)}>
          <div
            className="dialog dialog-xwide dialog-flex"
            role="dialog"
            aria-modal="true"
            aria-label="创建同步任务"
            onClick={(e) => e.stopPropagation()}
          >
            <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
              <h1 style={{ margin: 0, fontSize: 20 }}>创建同步任务</h1>
              <span style={{ flex: 1 }} />
              <button className="btn-ghost" onClick={() => setCreating(false)} aria-label="关闭">
                ✕
              </button>
            </div>
            <div className="dialog-body">
              <SyncJobEditor
                initial={null}
                mounts={mounts}
                agents={agents}
                defaultCompare={defaultCompare}
                globalDeleteDefault={globalDeleteDefault}
                onSaved={afterSaved}
                onBatchSaved={afterBatchSaved}
                onCancel={() => setCreating(false)}
                onRan={onRan}
                onToast={onToast}
              />
            </div>
          </div>
        </div>
      )}

      {loading ? (
        <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载同步任务">
          {[0, 1].map((i) => (
            <div key={i} className="job-card">
              <Skeleton height={16} width="40%" />
              <div style={{ marginTop: 8 }}>
                <Skeleton height={12} width="75%" />
              </div>
              <div style={{ marginTop: 12, display: 'flex', gap: 8 }}>
                <Skeleton height={28} width={96} />
                <Skeleton height={28} width={96} />
              </div>
            </div>
          ))}
        </div>
      ) : jobs.length === 0 ? (
        <div className="empty">
          <div className="sync-empty-anim">
            <SyncCloudAnimation size={320} />
          </div>
          <h2>还没有同步任务</h2>
          <p>点右上角“创建同步任务”，左右各选一个文件夹，就能开始同步。也能指定 Agent 跑，桌面关掉也跑。</p>
        </div>
      ) : (
        (() => {
          const job = jobs.find((j) => j.id === selectedJobId) ?? jobs[0]
          const live = agentProgress[job.id]
          const tab = tabByJob[job.id] ?? 'overview'
          const selectedRunId = selectedRunByJob[job.id] ?? null
          const selectedRun = selectedRunId ? (runsByJob[job.id] ?? []).find((r) => r.run.id === selectedRunId) : undefined
          const selectedDetail = selectedRunId ? detailByKey[`${job.id}/${selectedRunId}`] : undefined
          const latestRun = (runsByJob[job.id] ?? [])[0]
          const latestDetail = latestRun ? detailByKey[`${job.id}/${latestRun.run.id}`] : undefined
          const liveHasData = !!live && (!!live.phase || (live.log?.length ?? 0) > 0 || live.running || live.unavailable === true)
          const panelProgress =
            selectedRunId && !live?.running
              ? (selectedDetail ?? (selectedRun ? synthesizeDetail(job, selectedRun) : undefined))
              : liveHasData
                ? live
                : (latestDetail ?? (latestRun ? synthesizeDetail(job, latestRun) : live))
          const hasPanelData = !!panelProgress && (!!panelProgress.phase || (panelProgress.log?.length ?? 0) > 0 || panelProgress.running || panelProgress.unavailable === true)
          const runningCount = jobs.filter((j) => isJobRunning(j)).length
          return (
          <div className="sync-layout">
            {/* 第一层：紧凑任务列表，只留名称/源→目标/状态/主操作 */}
            <div className="sync-list">
              <div className="sync-list-head">
                <span>全部任务 {jobs.length}</span>
                {runningCount > 0 && <span className="badge badge-green">{runningCount} 个运行中</span>}
              </div>
              {jobs.map((j, ji) => {
                const p = agentProgress[j.id]
                // 累计口径（v0.72.64）：续跑时 done/total 只算本段，
                // 裸比值会让列表进度条在 Agent 重启后掉回接近 0，
                // 与详情面板的累计数字对不上。
                const pct = p ? cumulativePercent(p) : null
                return (
                  <div
                    key={j.id}
                    ref={(el) => {
                      highlightRef.current[j.id] = el
                    }}
                    className={`sync-list-item stagger-item${j.id === job.id ? ' selected' : ''}${highlightId === j.id ? ' highlight' : ''}`}
                    style={staggerStyle(ji)}
                    onClick={() => selectJob(j)}
                    title="点开本任务详情"
                  >
                    <div className="sync-list-title">
                      <span className="sync-list-name">{j.name}</span>
                      {j.enabled === false ? (
                        <span className="badge badge-amber">已暂停</span>
                      ) : isJobRunning(j) ? (
                        <span className="badge badge-green">运行中</span>
                      ) : (
                        <span className="badge badge-green">运行正常</span>
                      )}
                    </div>
                    <div className="sync-list-route">
                      <JobRoute mounts={mounts} job={j} compact />
                    </div>
                    <MetaPills className="sync-list-meta" items={jobMetaItems(j, p)} />
                    {isJobRunning(j) && pct != null && (
                      <div className="run-bar run-bar-sm">
                        <div className="run-bar-fill" style={{ width: `${pct}%` }} />
                      </div>
                    )}
                    <div className="sync-list-actions">
                      <button
                        className="btn-primary btn-sm"
                        onClick={(e) => {
                          e.stopPropagation()
                          void runNow(j)
                        }}
                        disabled={isJobRunning(j) || j.enabled === false}
                        title={j.enabled === false ? '任务已暂停，恢复后才能同步' : undefined}
                      >
                        {isJobRunning(j) ? '运行中…' : '立即同步'}
                      </button>
                    </div>
                  </div>
                )
              })}
            </div>

            {/* 第二层：选中任务的详情面板（一任务一面板） */}
            <div className="sync-detail">
              <div className="sync-detail-head">
                <div style={{ minWidth: 0 }}>
                  <div className="job-title">
                    {renamingId === job.id ? (
                      <input
                        className="input"
                        style={{ width: 260, maxWidth: '70%', display: 'inline-block', verticalAlign: 'middle' }}
                        value={renameText}
                        autoFocus
                        aria-label="任务名称"
                        onFocus={(e) => e.target.select()}
                        onChange={(e) => setRenameText(e.target.value)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter') {
                            e.preventDefault()
                            void commitRename(job)
                          } else if (e.key === 'Escape') {
                            e.preventDefault()
                            setRenamingId(null)
                          }
                        }}
                        onBlur={() => void commitRename(job)}
                      />
                    ) : (
                      <span
                        title="双击重命名"
                        style={{ cursor: 'text' }}
                        onDoubleClick={() => {
                          setRenameText(job.name)
                          setRenamingId(job.id)
                        }}
                      >
                        {job.name}
                      </span>
                    )}{' '}
                    {job.enabled === false ? (
                      <span className="badge badge-amber">已暂停</span>
                    ) : (
                      <span className="badge badge-green">运行正常</span>
                    )}
                  </div>
                  <div className="job-route-head">
                    <JobRoute mounts={mounts} job={job} />
                  </div>
                  <MetaPills
                    className="job-meta"
                    items={[
                      ...jobMetaItems(job, agentProgress[job.id]),
                      ...(!job.continuous && job.enabled !== false && job.nextRunAt
                        ? [{ text: `下次 ${formatTime(job.nextRunAt)}` }]
                        : []),
                    ]}
                  />
                  {job.continuous && (
                    <MetaPills
                      className="job-meta"
                      items={[
                        {
                          text: `持续同步：${agentProgress[job.id]?.continuousWatching ? '监听中' : job.enabled === false ? '任务已暂停' : '未监听（源端不支持或执行端未启动）'}`,
                          tone: agentProgress[job.id]?.continuousWatching ? 'green' : 'amber',
                        },
                        ...(agentProgress[job.id]?.continuousLastCheck
                          ? [{ text: `上次检查 ${formatTime(agentProgress[job.id].continuousLastCheck!)}` }]
                          : []),
                        ...((agentProgress[job.id]?.continuousPending ?? 0) > 0
                          ? [{ text: `待处理变更 ${agentProgress[job.id].continuousPending} 项`, tone: 'amber' as MetaTone }]
                          : []),
                        ...(agentProgress[job.id]?.continuousError
                          ? [{ text: agentProgress[job.id].continuousError!, tone: 'red' as MetaTone }]
                          : []),
                      ]}
                    />
                  )}
                </div>
                <span style={{ flex: 1 }} />
                <div className="job-actions" style={{ marginTop: 0 }}>
                  <button
                    className="btn btn-sm"
                    disabled={isJobRunning(job) && expandedId !== job.id}
                    title={isJobRunning(job) && expandedId !== job.id ? '任务运行中，结束或取消后再修改' : undefined}
                    onClick={() => setExpandedId(expandedId === job.id ? null : job.id)}
                  >
                    {expandedId === job.id ? '收起双栏' : '在双栏中打开'}
                  </button>
                  <button
                    className="btn btn-sm"
                    disabled={togglingId === job.id}
                    onClick={() => void toggleEnabled(job)}
                  >
                    {togglingId === job.id ? '保存中…' : job.enabled === false ? '恢复' : '暂停'}
                  </button>
                  <button
                    className="btn-primary btn-sm"
                    onClick={() => void runNow(job)}
                    disabled={isJobRunning(job) || job.enabled === false}
                    title={job.enabled === false ? '任务已暂停，恢复后才能同步' : undefined}
                  >
                    {isJobRunning(job) ? '运行中…' : '立即同步'}
                  </button>
                  {(job.continuous || (mounts.find((m) => m.id === job.srcMount)?.caps.supportsDelta ?? false)) && (
                    <button
                      className="btn btn-sm"
                      disabled={togglingId === job.id}
                      onClick={() => void toggleContinuous(job)}
                      title={job.continuous ? '停止监听源端变更，不再自动增量同步' : '监听源端变更，有变化自动增量同步'}
                    >
                      {job.continuous ? '停止持续同步' : '开启持续同步'}
                    </button>
                  )}
                  {mergedSuccessAt(job, agentProgress[job.id]) && !isJobRunning(job) && (
                    <button
                      className="btn btn-sm"
                      onClick={() => void runIncremental(job)}
                      disabled={job.enabled === false}
                      title="只同步上一轮完成之后源端新增/改动的文件，目标端不全扫"
                    >
                      增量同步
                    </button>
                  )}
                  {deletingId === job.id ? (
                    <>
                      {job.runOn !== 'local' && (
                        <span style={{ fontSize: 12, color: 'var(--danger)' }}>
                          注意：删了本机这条，Agent 上还会继续定时跑。
                        </span>
                      )}
                      <button className="btn-danger btn-sm" onClick={() => void deleteJob(job)}>
                        确认删除？
                      </button>
                      <button className="btn btn-sm" onClick={() => setDeletingId(null)}>
                        取消
                      </button>
                    </>
                  ) : (
                    <button className="icon-btn" title="删除" aria-label="删除" onClick={() => setDeletingId(job.id)}>
                      <IconTrash size={18} />
                    </button>
                  )}
                </div>
              </div>

              <Accordion open={expandedId === job.id}>
                <div className="accordion">
                  <SyncJobEditor
                    key={job.id}
                    locked={isJobRunning(job)}
                    initial={job}
                    mounts={mounts}
                    agents={agents}
                    defaultCompare={defaultCompare}
                    globalDeleteDefault={globalDeleteDefault}
                    onSaved={afterSaved}
                    onBatchSaved={afterBatchSaved}
                    onCancel={() => setExpandedId(null)}
                    onRan={onRan}
                    onToast={onToast}
                  />
                </div>
              </Accordion>

              {/* 第三层：概览 / 日志 / 运行记录三页签 */}
              <div className="sync-tabs" role="tablist">
                {(
                  [
                    ['overview', '概览'],
                    ['log', '日志'],
                    ['runs', '运行记录'],
                  ] as const
                ).map(([key, label]) => (
                  <button
                    key={key}
                    role="tab"
                    aria-selected={tab === key}
                    className={`sync-tab${tab === key ? ' on' : ''}`}
                    onClick={() => {
                      setTabByJob((prev) => ({ ...prev, [job.id]: key }))
                      if (key === 'runs') void loadRuns(job.id)
                    }}
                  >
                    {label}
                  </button>
                ))}
              </div>

              {selectedRunId && !live?.running && tab !== 'runs' && (
                <div style={{ display: 'flex', gap: 8, alignItems: 'center', margin: '10px 0 0' }}>
                  <span className="muted" style={{ fontSize: 12 }}>正在看历史运行{selectedRun ? `（${formatTime(selectedRun.run.startedAt)}）` : ''}</span>
                  <button className="btn btn-sm" onClick={() => setSelectedRunByJob((prev) => ({ ...prev, [job.id]: null }))}>
                    回到最近一次
                  </button>
                </div>
              )}

              {tab === 'runs' ? (
                <div>
                  <p className="muted" style={{ fontSize: 12, margin: '10px 0 0' }}>
                    {job.runOn === 'local' ? '本机运行记录。' : 'Agent 上的运行记录。'}点某条切到概览查看那次运行。
                  </p>
                  <RunHistory
                    runs={runsByJob[job.id] ?? []}
                    loading={runsLoadingId === job.id}
                    error={runsError[job.id] ?? null}
                    onRetry={() => void runNow(job)}
                    retryBusy={isJobRunning(job)}
                    selectedRunId={selectedRunId}
                    onSelect={(r) => void selectRun(job, r)}
                  />
                </div>
              ) : hasPanelData ? (
                <RunTaskPanel
                  progress={panelProgress}
                  job={job}
                  mounts={mounts}
                  agents={agents}
                  view={tab}
                  onResolve={(j, c) => void resolveConfirm(j, c)}
                  onControl={(j, a) => void controlJob(j, a)}
                  onRetry={() => void runNow(job)}
                  retryBusy={isJobRunning(job)}
                />
              ) : (
                <div className="run-panel">
                  <p className="muted" style={{ margin: '4px 0 10px', fontSize: 13 }}>
                    {runsLoadingId === job.id ? '正在拉最近一次运行…' : '这个任务还没跑过，跑起来后这里会显示扫描、比对、传输进度和完整日志。'}
                  </p>
                  <button className="btn-primary btn-sm" disabled={isJobRunning(job) || job.enabled === false} onClick={() => void runNow(job)}>
                    立即同步
                  </button>
                </div>
              )}
            </div>
          </div>
          )
        })()
      )}

      {deletedAgentJobs.length > 0 && (
        <div className="sync-deleted">
          <button className="sync-deleted-head" onClick={() => setDeletedOpen((v) => !v)} aria-expanded={deletedOpen}>
            <span>{deletedOpen ? '▾' : '▸'} 已删除的 Agent 任务（{deletedAgentJobs.length}）</span>
            <span className="muted" style={{ fontSize: 12 }}>本机已删、Agent 上还在跑，点开看清理命令</span>
          </button>
          {deletedOpen && (
          <>
          <p className="muted" style={{ fontSize: 12, margin: '8px 0' }}>
            下面这些任务已从本机删除，但桌面还没有远程删除通道，它们在 Agent 上还会继续定时跑、继续写运行记录。
            去服务器上跑对应的删除命令才能停掉；清掉后点“已清理”从这里移除。
          </p>
          {deletedAgentJobs.map((tomb) => (
            <div key={tomb.id} className="job-card" style={{ marginBottom: 8 }}>
              <div className="job-title">{tomb.name}</div>
              <div className="job-meta">
                任务 ID：{tomb.id} · Agent：{tomb.agentName} · 删除于 {formatTime(tomb.deletedAt)}
              </div>
              <div className="job-actions">
                <code style={{ fontSize: 12 }}>zy-drive-agent delete --task {tomb.id}</code>
                <button
                  className="btn btn-sm"
                  onClick={() => setDeletedAgentJobs((prev) => prev.filter((x) => x.id !== tomb.id))}
                >
                  已清理
                </button>
              </div>
            </div>
          ))}
          </>
          )}
        </div>
      )}

    </div>
  )
}
