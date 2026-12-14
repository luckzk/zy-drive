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
import type { ConflictChoice, ConflictDetail, DeletePolicyInfo, Agent, JobProgress, Mount, Plan, PlanItem, RunResponse, SyncJob } from '../mygo'
import { events } from '../mygo'
import { api, friendlyError, friendlyErrorOrNull, type SideSel } from '../api/client'
import { compareLabel, formatDurationSecs, formatSize, formatSpeed, formatTime, newId } from '../lib/format'
import { Accordion, Skeleton, staggerStyle, useClosing } from '../components/motion'
import { IconCheck, IconConflict, IconSync, IconTrash, IconUpload } from '../components/icons'
import DualPane from '../components/DualPane'
import SearchableSelect from '../components/SearchableSelect'
import Segmented from '../components/Segmented'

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
  enabled: boolean
  createdAt: string
  updatedAt: string
}): SyncJob {
  return {
    id: o.id,
    name: o.name.trim() || '未命名同步任务',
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

// stripDeletes mirrors the backend's Plan.WithoutDeletes (§22):
// every delete item is removed and counted as deferred, the
// gate flag/reason are kept so the run record still says why the
// deletes were held back. The original plan is untouched.
function stripDeletes(plan: Plan): Plan {
  let deferred = plan.deferredDeleteCount ?? 0
  const items = plan.items.filter((it) => {
    if (it.action === 'delete') {
      deferred++
      return false
    }
    return true
  })
  return {
    ...plan,
    items,
    hasDeletes: false,
    deleteCount: 0,
    confirmDeletes: false,
    deletesDeferred: deferred > 0,
    deferredDeleteCount: deferred,
  }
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

// ---- §22 safety-gate dialog (declarative, three-way choice).
// Triggered ONLY by plan.gateTriggered — never by hasDeletes.
// The reason line is the backend's gateReason verbatim: when the
// target holds few files, a small delete count can trip the gate
// on percentage, so the dialog must not rephrase it as a count
// threshold. Agent jobs cannot confirm deletes from here (the
// Agent re-previews on its side and holds gated deletes) —
// canConfirmDeletes=false hides that option and says so.
function DeleteGateDialog({
  job,
  plan,
  canConfirmDeletes,
  busy,
  onConfirmDeletes,
  onSyncNonDeletes,
  onCancel,
}: {
  job: SyncJob
  plan: Plan
  canConfirmDeletes: boolean
  busy: boolean
  onConfirmDeletes: () => void
  onSyncNonDeletes: () => void
  onCancel: () => void
}) {
  const [policy, setPolicy] = useState<DeletePolicyInfo | null>(null)
  const [closing, requestClose] = useClosing(onCancel)
  useEffect(() => {
    let live = true
    api
      .deletePolicyForJob(job)
      .then((p) => {
        if (live) setPolicy(p)
      })
      .catch(() => undefined)
    return () => {
      live = false
    }
    // The policy only depends on the job's id + delete override
    // (the rest is read live from Settings by the backend); the
    // caller passes a fresh job object per render, which must
    // not refetch on every keystroke.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [job.id, job.deleteEnabled])
  return (
    <div className={`dialog-backdrop${closing ? ' closing' : ''}`} onClick={requestClose}>
      <div className={`dialog${closing ? ' closing' : ''}`} role="alertdialog" aria-label="删除安全闸" onClick={(e) => e.stopPropagation()}>
        <h1>删除安全闸已触发</h1>
        <p style={{ margin: '0 0 8px' }}>
          本次同步要删除 {deleteCountOf(plan)} 个文件。{plan.gateReason || '删除数量超过了安全闸上限。'}
        </p>
        {policy && (
          <p className="muted" style={{ margin: '0 0 12px', fontSize: 12 }}>
            删除：
            {policy.jobOverride == null
              ? `跟随全局（${policy.globalDefault ? '开' : '关'}）`
              : policy.jobOverride
                ? '本任务单独开'
                : '本任务单独关'}
            {' · '}上限 {policy.gateMaxCount} 个 / {policy.gateMaxPercent}%
          </p>
        )}
        {!canConfirmDeletes && (
          <p className="muted" style={{ margin: '0 0 12px' }}>
            这项任务在 Agent 上跑：删除确认目前只能在本机跑的任务上做。Agent 会先只同步非删除部分，删除暂挂、等确认。
          </p>
        )}
        <div className="dialog-actions">
          {canConfirmDeletes && (
            <button className="btn-danger" disabled={busy} onClick={onConfirmDeletes}>
              确认删除并执行
            </button>
          )}
          <button className="btn" disabled={busy} onClick={onSyncNonDeletes}>
            只同步非删除部分
          </button>
          <button className="btn" disabled={busy} onClick={requestClose}>
            取消本次同步
          </button>
        </div>
      </div>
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
}: {
  initial: SyncJob | null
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
  const [src, setSrc] = useState<SideSel>(
    initial ? { mountId: initial.srcMount, ref: initial.srcRef, label: '' } : mounts[0] ? rootSel(mounts[0]) : LOCAL_ROOT,
  )
  const [dst, setDst] = useState<SideSel>(() => {
    if (initial) return { mountId: initial.dstMount, ref: initial.dstRef, label: '' }
    const second = mounts[1] ?? mounts[0]
    return second ? rootSel(second) : LOCAL_ROOT
  })
  const [direction, setDirection] = useState<SyncJob['direction']>(initial?.direction ?? 'copy')
  const [compare, setCompare] = useState<SyncJob['compare']>(initial?.compare ?? defaultCompare)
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
  const advancedSummary = `比较：${compareLabel(compare)} · 删除：${deleteEnabled === null ? `跟随全局（${globalDeleteDefault ? '开' : '关'}）` : deleteEnabled ? '本任务允许删除' : '本任务不删除'} · 执行：${effectiveRunOn === 'agent' ? '指定 Agent' : '本机'} · 定时：${scheduleKind === 'manual' ? '手动' : scheduleKind === 'hourly' ? '每小时' : `每天 ${dailyTime}`}`

  const buildJob = useCallback((): SyncJob => {
    return jobFromEditor({
      id: jobId,
      name,
      src,
      dst,
      direction,
      compare,
      deleteEnabled,
      exclude,
      schedule,
      runOn: effectiveRunOn,
      agentId: effectiveRunOn === 'agent' ? agentId : '',
      // v0.53.0：编辑已有任务时保留它原来的 enabled——之前
      // 这里写死 true，打开一个已停用的任务点保存会被静默
      // 改回启用。新建任务默认启用。
      enabled: initial?.enabled ?? true,
      createdAt: initial?.createdAt ?? new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobId, name, src, dst, direction, compare, deleteEnabled, excludeText, schedule, effectiveRunOn, agentId])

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
  const [gatePlan, setGatePlan] = useState<Plan | null>(null)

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
  useEffect(() => {
    if (!readyToPreview) {
      setPlan(null)
      setPlanLoading(false)
      setPlanError(null)
      return
    }
    setPlanLoading(true)
    setPlanError(null)
    const t = setTimeout(() => {
      previewJob(buildJob())
        .then((p) => {
          setPlan(applyConflictChoices(p))
          setPlanLoading(false)
        })
        .catch((e) => {
          setPlan(null)
          setPlanError(friendlyError(e))
          setPlanLoading(false)
        })
    }, 600)
    return () => clearTimeout(t)
  }, [buildJob, readyToPreview])

  const save = async (): Promise<SyncJob> => {
    const saved = await api.saveSyncJob(buildJob())
    if (!saved) throw new Error('保存任务失败')
    return saved
  }

  const handleSave = async () => {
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

  // Executes a plan the user has already confirmed (gate /
  // checkbox / deferred handling all decided by the caller).
  // The plan is passed through as-is: confirmDeletes and the
  // per-item conflict choices travel in it, and the engine
  // re-checks the delete policy at execution time.
  const executeRun = async (runPlan: Plan) => {
    const deferred = runPlan.deferredDeleteCount ?? 0
    const deferredNote = deferred > 0 ? `${deferred} 个删除已暂挂（删除开关未开）。` : ''
    if (effectiveRunOn !== 'local') {
      // Agent job: push the latest config, then start it there.
      // The plan was previewed on the desktop (both sides are
      // readable from here); execution + run record live on the
      // Agent. A gated plan never reaches here with deletes: the
      // gate dialog only offers the non-delete part for Agent
      // jobs, and the Agent itself holds gated deletes too.
      const saved = await save()
      await api.triggerAgentJob(saved.id)
      onSaved(saved)
      onRan()
      onToast?.(`已在 Agent 上开始同步。${deferredNote}`)
      return
    }
    const saved = await save()
    const run = await api.runSync(saved, runPlan)
    if (!run) throw new Error('同步没有返回运行记录')
    // Record the outcome on the saved job.
    const done = { ...saved, lastRunAt: new Date().toISOString(), lastRunOk: run.status !== 'failed' }
    await api.saveSyncJob(done)
    onSaved(done)
    onRan()
    onToast?.(`已开始同步。${deferredNote}`)
  }

  const handleRun = async () => {
    if (guardBlocked()) return
    setBusy(true)
    setError(null)
    try {
      let currentPlan = plan
      if (!currentPlan) {
        currentPlan = await previewJob(buildJob())
        setPlan(applyConflictChoices(currentPlan))
      }
      currentPlan = applyConflictChoices(currentPlan)
      // §22 gate first: gateTriggered is the only trigger — never
      // hasDeletes. The dialog decides; nothing runs yet.
      if (currentPlan.gateTriggered) {
        setGatePlan(currentPlan)
        return
      }
      if (currentPlan.items.length === 0) {
        // No silent "完成 0/0/0": say what happened instead of
        // running nothing and recording a hollow "completed".
        if (currentPlan.deletesDeferred) {
          onToast?.(`“${name.trim() || '未命名同步任务'}”：${currentPlan.deferredDeleteCount ?? 0} 个删除已暂挂（删除开关未开），没有其他要同步的内容。`)
        } else {
          onToast?.(`“${name.trim() || '未命名同步任务'}”两边已经一致，没有要同步的内容。`)
        }
        return
      }
      // Gate not tripped + switch on: the existing confirm flow.
      if (currentPlan.hasDeletes && !confirmDeletes) {
        throw new Error('这个计划包含删除操作，请先勾选“确认删除”再开始同步。')
      }
      await executeRun(currentPlan)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  // Gate dialog outcomes (§22): confirm = set confirmDeletes and
  // re-run; non-delete part = strip the deletes and re-run;
  // cancel = run nothing.
  const handleGateConfirm = async () => {
    if (!gatePlan) return
    const p = { ...gatePlan, confirmDeletes: true }
    setGatePlan(null)
    setBusy(true)
    setError(null)
    try {
      await executeRun(p)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }
  const handleGateNonDeletes = async () => {
    if (!gatePlan) return
    const p = stripDeletes(gatePlan)
    setGatePlan(null)
    setBusy(true)
    setError(null)
    try {
      await executeRun(p)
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
    if (guardBlocked()) return
    setBusy(true)
    setError(null)
    try {
      const base = name.trim() || '未命名同步任务'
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
          className="btn btn-sm"
          aria-expanded={showAdvanced}
          onClick={() => setShowAdvanced((v) => !v)}
        >
          {showAdvanced ? '▾ 高级选项' : '▸ 高级选项'}
        </button>
        <span className="muted" style={{ fontSize: 12, marginLeft: 8 }}>
          {advancedSummary}
        </span>
        {showAdvanced && (
          <div style={{ marginTop: 12 }}>
          <div className="field" style={{ marginBottom: 8 }}>
            <label>比较方式</label>
            <SearchableSelect
              value={compare}
              onChange={(v) => setCompare(v as SyncJob['compare'])}
              ariaLabel="比较方式"
              showLabel
              options={(['size+time', 'size', 'checksum'] as const).map((v) => ({
                value: v,
                label: `${compareLabel(v)}${defaultCompare === v ? '（默认）' : ''}`,
              }))}
            />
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

      {error && <div className="error-box">{error}</div>}

      <div className="dialog-actions">
        <button className="btn" onClick={onCancel}>
          取消
        </button>
        {isBatch ? (
          <button className="btn-primary" disabled={busy} title={blockedReason ?? undefined} onClick={() => void handleBatchCreate()}>
            {busy ? '创建中…' : `创建 ${batchCount} 个任务`}
          </button>
        ) : (
          <>
            <button className="btn" disabled={busy} title={blockedReason ?? undefined} onClick={() => void handleSave()}>
              {busy ? '保存中…' : '保存任务'}
            </button>
            <button className="btn-primary" disabled={busy || planLoading} title={blockedReason ?? undefined} onClick={() => void handleRun()}>
              {busy ? '正在比对并开始…' : initial ? '保存并开始同步' : '创建并开始同步'}
            </button>
          </>
        )}
      </div>

      {gatePlan && (
        <DeleteGateDialog
          job={buildJob()}
          plan={gatePlan}
          canConfirmDeletes={effectiveRunOn === 'local'}
          busy={busy}
          onConfirmDeletes={() => void handleGateConfirm()}
          onSyncNonDeletes={() => void handleGateNonDeletes()}
          onCancel={() => setGatePlan(null)}
        />
      )}
    </div>
  )
}

// ---- Run history: real records, newest first. Local jobs read
// the desktop database; Agent jobs ask the Agent — its database is
// the source of truth for runs that happened while the desktop
// was off. ----

// Live progress line (v0.44.0): the poll's in-memory progress
// for a job's current run, shown above the finished records
// while it runs. Total is 0 while the Agent is still generating
// the plan — the line says so instead of showing "0/0".
//
// Speed (v0.48.0): bytes and the average speed since start
// (server-side, stable under the 10s poll — no jittery
// instantaneous sample), plus ETA while a total is known.
// Agents older than v0.48.0 leave the byte fields zero and the
// speed/ETA segments are hidden, not shown as "0 B/s".
function LiveProgressLine({ progress }: { progress?: JobProgress }) {
  if (!progress?.running) return null
  const bytesDone = progress.bytesDone ?? 0
  const totalBytes = progress.totalBytes ?? 0
  const speed = formatSpeed(progress.speedBps ?? 0)
  const eta =
    totalBytes > 0 && (progress.speedBps ?? 0) > 0 && bytesDone < totalBytes
      ? formatDurationSecs(Math.ceil((totalBytes - bytesDone) / (progress.speedBps as number)))
      : ''
  return (
    <p style={{ fontSize: 13, margin: '8px 0 0', color: 'var(--brand)' }}>
      {progress.total > 0
        ? `正在同步：已完成 ${progress.done}/${progress.total} 个${
            totalBytes > 0 ? ` · 已传 ${formatSize(bytesDone)} / 共 ${formatSize(totalBytes)}` : ''
          }${speed ? ` · 平均 ${speed}` : ''}${eta ? ` · 还剩约 ${eta}` : ''}${
            progress.current ? `，当前：${progress.current}` : ''
          }`
        : '正在生成同步计划…'}
    </p>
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
  return (
    <div style={{ fontSize: 12, marginTop: 4 }}>
      <span style={{ color: 'var(--danger, #c0392b)' }}>同步失败。</span>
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

function RunHistory({
  runs,
  loading,
  error,
  onRetry,
  retryBusy,
}: {
  runs: RunResponse[]
  loading: boolean
  error: string | null
  // v0.52.0: 失败行的重试入口（调卡片的“立即同步”同一路）。
  onRetry?: () => void
  retryBusy?: boolean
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
          durSecs == null
            ? ''
            : run.status === 'completed' && transferred > 0 && avgSpeed > 0
              ? `共传 ${formatSize(transferred)} · 用时 ${formatDurationSecs(durSecs)} · 平均 ${formatSpeed(avgSpeed)}`
              : durSecs === 0
                ? '用时不到 1 秒'
                : `用时 ${formatDurationSecs(durSecs)}`
        return (
          <div key={run.id} className="plan-row" style={{ display: 'block' }}>
            <div style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
              <span className={run.status === 'completed' ? 'badge badge-green' : run.status === 'failed' ? 'badge badge-red' : 'badge badge-amber'}>
                {run.status === 'completed' ? '完成' : run.status === 'failed' ? '失败' : '运行中'}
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
              <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
                {r.items.slice(0, 10).map((it) => `${it.action === 'upload' ? '上传' : it.action === 'update' ? '更新' : it.action === 'delete' ? '删除' : it.action === 'conflict' ? '冲突' : it.action}${it.path}`).join(' · ')}
                {r.items.length > 10 && ` · …还有 ${r.items.length - 10} 项`}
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
  const [gatePending, setGatePending] = useState<{ job: SyncJob; plan: Plan } | null>(null)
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
      return [...prev, saved]
    })
    setCreating(false)
    setExpandedId(null)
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
    setJobs((prev) => [...prev, ...created])
    setCreating(false)
    setExpandedId(null)
    onToast?.(`已创建 ${created.length} 个任务，只创建、没有运行，请在列表里逐个确认后再开始同步。`)
    if (created.length > 0) {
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

  // Executes a confirmed plan for "立即同步" (local jobs only).
  const doRunNow = async (job: SyncJob, plan: Plan) => {
    if (runningId === job.id) return // re-entry guard: one run per job at a time
    setRunningId(job.id)
    try {
      const run = await api.runSync(job, plan)
      if (!run) throw new Error('同步没有返回运行记录')
      const done = { ...job, lastRunAt: new Date().toISOString(), lastRunOk: run.status !== 'failed' }
      await api.saveSyncJob(done)
      setJobs((prev) => prev.map((j) => (j.id === job.id ? done : j)))
      await loadRuns(job.id)
      setRunsOpenId(job.id) // the record is visible without hunting for it
      onRan()
      onToast?.(`同步任务“${job.name}”已完成。`)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setRunningId(null)
    }
  }

  const runNow = async (job: SyncJob) => {
    if (runningId === job.id) return // re-entry guard: one run per job at a time
    setError(null)
    setRunningId(job.id)
    try {
      // Preview first (both local and Agent jobs — both sides are
      // readable from the desktop): the gate and the deferred
      // deletes are decided here, before anything runs.
      const plan = await previewJob(job)
      // §22 gate: gateTriggered is the only trigger — never
      // hasDeletes. The dialog decides; nothing runs yet. The
      // switch-off case never reaches here: the preview already
      // stripped those deletes into deletesDeferred.
      if (plan.gateTriggered) {
        setGatePending({ job, plan })
        return
      }
      if (plan.items.length === 0) {
        // No silent "完成 0/0/0": the plan is empty because the
        // source is empty or both sides already match — or every
        // item was a delete held back by the switch. Say which,
        // instead of running nothing and recording a hollow
        // "completed".
        if (plan.deletesDeferred) {
          onToast?.(`“${job.name}”：${plan.deferredDeleteCount ?? 0} 个删除已暂挂（删除开关未开），没有其他要同步的内容。`)
        } else {
          onToast?.(`“${job.name}”两边已经一致，没有要同步的内容。`)
        }
        return
      }
      if (job.runOn !== 'local') {
        // Agent job: push latest config + start it there. The run
        // record lives on the Agent; refresh the history below.
        // A gated plan never reaches here (dialog above); a
        // deferred plan runs its non-delete part on the Agent.
        await api.triggerAgentJob(job.id)
        const deferred = plan.deferredDeleteCount ?? 0
        onToast?.(
          `已在 Agent 上开始同步“${job.name}”。${deferred > 0 ? `${deferred} 个删除已暂挂（删除开关未开）。` : ''}`,
        )
        // The run is now live on the Agent: read its progress
        // right away (the button stays busy on the poll from
        // here) and keep the local busy state for a 5s grace —
        // the Agent saves its run row a moment after the
        // trigger returns.
        await refreshAgentProgress()
        armAgentGrace(job)
        await loadRuns(job.id)
        onRan()
        return
      }
      await doRunNow(job, plan)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      // An armed grace keeps the button busy for its 5s; the
      // timer clears it. Anything else clears right away.
      if (!graceTimersRef.current[job.id]) setRunningId(null)
    }
  }

  // Gate dialog outcomes (§22) for "立即同步": confirm = set
  // confirmDeletes and re-run; non-delete part = strip the
  // deletes and re-run; cancel = run nothing.
  const handleGateConfirm = async () => {
    if (!gatePending) return
    const { job, plan } = gatePending
    setGatePending(null)
    // Defensive: the dialog hides this option for Agent jobs
    // (they cannot confirm deletes from here) — never run an
    // Agent job through the local runner.
    if (job.runOn !== 'local') {
      await handleGateNonDeletesFor(job)
      return
    }
    await doRunNow(job, { ...plan, confirmDeletes: true })
  }
  const handleGateNonDeletesFor = async (job: SyncJob) => {
    setError(null)
    setRunningId(job.id)
    try {
      await api.triggerAgentJob(job.id)
      onToast?.(`已在 Agent 上开始同步“${job.name}”（只同步非删除部分，删除已暂挂）。`)
      await refreshAgentProgress()
      armAgentGrace(job)
      await loadRuns(job.id)
      onRan()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      if (!graceTimersRef.current[job.id]) setRunningId(null)
    }
  }
  const handleGateNonDeletes = async () => {
    if (!gatePending) return
    const { job, plan } = gatePending
    setGatePending(null)
    if (job.runOn !== 'local') {
      await handleGateNonDeletesFor(job)
      return
    }
    await doRunNow(job, stripDeletes(plan))
  }

  // Run history, per job, loaded on demand (and refreshed after a run).
  const [runsOpenId, setRunsOpenId] = useState<string | null>(null)
  const [runsByJob, setRunsByJob] = useState<Record<string, RunResponse[]>>({})
  const [runsLoadingId, setRunsLoadingId] = useState<string | null>(null)
  const [runsError, setRunsError] = useState<Record<string, string>>({})
  const loadRuns = useCallback(async (jobId: string) => {
    setRunsLoadingId(jobId)
    try {
      const runs = await api.listJobRuns(jobId)
      setRunsByJob((prev) => ({ ...prev, [jobId]: runs }))
      setRunsError((prev) => {
        const next = { ...prev }
        delete next[jobId]
        return next
      })
    } catch (e) {
      setRunsError((prev) => ({ ...prev, [jobId]: friendlyError(e) }))
    } finally {
      setRunsLoadingId(null)
    }
  }, [])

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
      let ended = false
      for (const id of Object.keys(prev)) {
        if (prev[id]?.running && next[id] && !next[id].running) {
          ended = true
          if (runsOpenId === id) void loadRuns(id)
        }
      }
      if (ended) {
        void loadQuiet()
        onRan()
      }
    } catch {
      // Best-effort poll: keep the last known state.
    }
  }, [runsOpenId, loadRuns, loadQuiet, onRan])

  // v0.53.0: the 10s poll is no longer gated on hasAgentJob —
  // ListJobProgress serves local runs through the same channel
  // (v0.48.0), so a local run shows live progress on its card
  // without any Agent job present. (A desktop has no scheduler:
  // only Agent jobs run on a timer; local jobs run when the
  // user clicks "立即同步" — the poll only reports those runs.)
  useEffect(() => {
    void refreshAgentProgress()
    const t = window.setInterval(() => void refreshAgentProgress(), 10000)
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
        if (runsOpenId === job.id) void loadRuns(job.id)
        onRan()
        onToast?.(
          ev.type === 'job.done'
            ? `同步任务“${job.name}”已完成。`
            : `同步任务“${job.name}”失败了，原因见下方运行记录。`,
          ev.type === 'job.failed' ? 'error' : undefined,
        )
      })
    } catch {
      // No mygo event source here; the page still reloads on visit.
    }
    return () => {
      off?.()
    }
  }, [jobs, runningId, runsOpenId, loadQuiet, loadRuns, onRan])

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

  const srcLabel = (job: SyncJob) => {
    if (job.srcMount === 'local') return `本地 ${job.srcRef.replace(/^local:\/\//, '')}`
    return mounts.find((m) => m.id === job.srcMount)?.displayName ?? job.srcMount
  }
  const dstLabel = (job: SyncJob) => {
    if (job.dstMount === 'local') return `本地 ${job.dstRef.replace(/^local:\/\//, '')}`
    return mounts.find((m) => m.id === job.dstMount)?.displayName ?? job.dstMount
  }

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

      <Accordion open={creating}>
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
      </Accordion>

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
      ) : jobs.length === 0 && !creating ? (
        <div className="empty">
          <h2>还没有同步任务</h2>
          <p>点右上角“创建同步任务”，左右各选一个文件夹，就能开始同步。也能指定 Agent 跑，桌面关掉也跑。</p>
        </div>
      ) : (
        jobs.map((job, ji) => (
          <div
            key={job.id}
            ref={(el) => {
              highlightRef.current[job.id] = el
            }}
            className={`job-card stagger-item${highlightId === job.id ? ' highlight' : ''}`}
            style={staggerStyle(ji)}
          >
            <div className="job-title">
              {job.name}{' '}
              {/* v0.53.0：运行状态 pill（Demo v8 卡片同款）。 */}
              {job.enabled === false ? (
                <span className="badge badge-amber">已暂停</span>
              ) : (
                <span className="badge badge-green">运行正常</span>
              )}
            </div>
            <div className="job-meta">
              {srcLabel(job)} → {dstLabel(job)}
              {' · '}定时：{scheduleLabel(job.schedule)}
              {job.lastRunAt ? ` · 上次 ${formatTime(job.lastRunAt)}${job.lastRunOk ? '成功' : '失败'}` : ' · 还没跑过'}
              {/* v0.72.10: 下次运行（后端调度器已算好，有才显示；
                  暂停的任务不显示，避免误导）。 */}
              {job.enabled !== false && job.nextRunAt ? ` · 下次 ${formatTime(job.nextRunAt)}` : ''}
            </div>
            {/* v0.53.0：实时进度移到卡片层（本地运行也走同一条
                ListJobProgress 通道）；不运行时 LiveProgressLine
                返回 null，不重复。 */}
            <LiveProgressLine progress={agentProgress[job.id]} />
            <div className="job-actions">
              <button
                className="btn btn-sm"
                onClick={() => setExpandedId(expandedId === job.id ? null : job.id)}
              >
                {expandedId === job.id ? '收起双栏' : '在双栏中打开'}
              </button>
              {/* v0.54.0：删“预览差异”——它与“在双栏中打开”只是展
                  开同一个编辑器，编辑器已展开时点它毫无可见变化，
                  像死按钮（清单漏网项，现补进本批）。 */}
              {/* v0.53.0：暂停/恢复按钮。已暂停时“立即同步”禁
                  用（title 说清原因）。 */}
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
              <button
                className="btn btn-sm"
                onClick={() => {
                  const open = runsOpenId !== job.id
                  setRunsOpenId(open ? job.id : null)
                  if (open && !runsByJob[job.id]) void loadRuns(job.id)
                }}
              >
                {runsOpenId === job.id ? '收起运行记录' : '运行记录'}
              </button>
              {deletingId === job.id ? (
                <>
                  {/* v0.53.0：删除确认态先写清 Agent 上的后果，
                      Toast 只作重复提醒（见 deleteJob）。 */}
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
            <Accordion open={expandedId === job.id}>
              <div className="accordion">
                <SyncJobEditor
                  key={job.id}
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
            <Accordion open={runsOpenId === job.id}>
              <div className="accordion">
                <h3 style={{ margin: '4px 0 0' }}>运行记录</h3>
                <p className="muted" style={{ fontSize: 12, margin: '4px 0 0' }}>
                  {job.runOn === 'local' ? '本机运行记录。' : 'Agent 上的运行记录。'}
                </p>
                <RunHistory
                  runs={runsByJob[job.id] ?? []}
                  loading={runsLoadingId === job.id}
                  error={runsError[job.id] ?? null}
                  onRetry={() => void runNow(job)}
                  retryBusy={isJobRunning(job)}
                />
              </div>
            </Accordion>
          </div>
        ))
      )}

      {deletedAgentJobs.length > 0 && (
        <div style={{ marginTop: 24 }}>
          <h2 style={{ fontSize: 15, margin: '0 0 4px' }}>已删除的 Agent 任务</h2>
          <p className="muted" style={{ fontSize: 12, margin: '0 0 8px' }}>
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
        </div>
      )}

      {gatePending && (
        <DeleteGateDialog
          job={gatePending.job}
          plan={gatePending.plan}
          canConfirmDeletes={gatePending.job.runOn === 'local'}
          busy={runningId === gatePending.job.id}
          onConfirmDeletes={() => void handleGateConfirm()}
          onSyncNonDeletes={() => void handleGateNonDeletes()}
          onCancel={() => setGatePending(null)}
        />
      )}
    </div>
  )
}
