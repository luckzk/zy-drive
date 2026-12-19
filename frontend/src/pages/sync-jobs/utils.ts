// SPDX-License-Identifier: MIT
// SyncJobs 纯工具函数与常量（自 SyncJobs.tsx 机械拆分，行为不变）。
import type { Agent, JobProgress, Mount, Plan, SyncJob } from '../../mygo'
import { api } from '../../api/client'
import type { SideSel } from '../../api/client'
import { formatTime } from '../../lib/format'
import DualPane from '../../components/DualPane'
import { MetaPills } from './meta'

// 「还没跑过」）。有成功显示上次成功时间；没成功过显示
// 上次运行；都没才还没跑过。
// mergedSuccessAt: 合并后的最近成功时间——执行端进度
// （Agent 任务的运行真相在 Agent）优先，桌面任务行兜底。
// 卡片文案与增量同步按钮显隐共用这一口径（v0.72.72 修：
// 按钮曾只看桌面 job.lastRunOk，Agent 上跑成功的任务桌面行
// 不更新，按钮不出现）。
export function mergedSuccessAt(job: SyncJob, p?: JobProgress): string | undefined {
  return p?.lastSuccessAt ?? job.lastSuccessAt ?? (p?.lastRunOk ? p.lastRunAt : job.lastRunOk ? job.lastRunAt : undefined)
}

export function lastRunLabel(job: SyncJob, p?: JobProgress): string {
  const success = mergedSuccessAt(job, p)
  if (success) return `上次成功 ${formatTime(success)}`
  const last = p?.lastRunAt ?? job.lastRunAt
  if (last) return `上次 ${formatTime(last)}${(p?.lastRunAt ? p.lastRunOk : job.lastRunOk) ? '成功' : '未成功'}`
  return '还没跑过'
}

// lastRunTone: 上次运行胶囊的色调——成功绿、未成功红、没跑过中性。
export function lastRunTone(job: SyncJob, p?: JobProgress): MetaTone {
  if (mergedSuccessAt(job, p)) return 'green'
  if (p?.lastRunAt ?? job.lastRunAt) return 'red'
  return undefined
}

// defaultJobName (v0.72.73): 创建时没起名不再都叫「未命名同步
// 任务」分不清谁是谁，带上创建时间戳（精确到秒，同分钟连建
// 也不重名）。存量任务名不改。
export function defaultJobName(now = new Date()): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `未命名同步任务 ${now.getFullYear()}-${pad(now.getMonth() + 1)}-${pad(now.getDate())} ${pad(now.getHours())}:${pad(now.getMinutes())}:${pad(now.getSeconds())}`
}

// MetaPills (v0.72.73): 任务卡片/详情的 meta 不再是一串点分隔
// 小字（不明显、扫不出重点），逐项做成胶囊标签，关键状态带色。

// 分类配色（v0.72.74）：胶囊按类别上色，一眼分得出是哪类信息——
// 定时蓝、持续同步青、不落盘紫、比较蓝灰（slate）、执行端靛、
// 排除/跟随全局灰、单向复制绿、双向橙；状态色仍是成功绿、
// 未成功红、已停用/已暂停/删除允许黄（amber）。色板在
// tokens.css 胶囊段（--pill-* 变量，含暗色变体）。
export type MetaTone =
  | 'green' | 'red' | 'amber' | 'brand'
  | 'blue' | 'cyan' | 'purple' | 'slate' | 'indigo' | 'gray' | 'orange'
  | undefined

export const LOCAL_ROOT: SideSel = { mountId: 'local', ref: 'local:///', label: '本地 /' }

// The default exclude rules a NEW job starts with (v0.8.3): the
// junk every cloud folder accumulates — OS thumbnails, Office
// locks, temp files, VCS and dependency trees, logs. The user can
// edit or delete any of them; empty = sync everything. These are
// not display-only: they run in the engine's compare stage
// (internal/sync/scan.go Matches, tested in scan_test.go) —
// folder rules (.git/, node_modules/) recursively exclude the
// whole subtree. Existing jobs keep their own saved rules
// (initial wins, never overwritten by these defaults).
export const DEFAULT_EXCLUDE_RULES = ['.DS_Store', 'Thumbs.db', 'desktop.ini', '._*', '*.tmp', '~$*', '.git/', 'node_modules/', '*.log']

// Plain-language note per default rule, shown under the textarea
// so the list is not just a string of symbols.
export const EXCLUDE_RULE_NOTES: Record<string, string> = {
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
export type DeletedAgentJob = {
  id: string
  name: string
  agentId: string
  agentName: string
  deletedAt: string
}

export function rootSel(m: Mount): SideSel {
  return { mountId: m.id, ref: m.rootRef, label: m.displayName }
}

// jobSideDisplay 把任务一侧的 (mountId, ref) 变成可读的
// 「网盘名 + 文件夹路径」。多数网盘的 ref 就是相对路径
// （"照片/2024"，不带前导斜杠——旧展示只认 "/…" 开头，
// 路径全被丢掉，只剩网盘到网盘）；Google Drive / Box 的
// ref 是文件 ID，解析不出路径，只显示网盘名，悬停里带 ID
// 作为已有信息。空 ref / 根 ref 显示「根目录」。
export type JobSideDisplay = {
  mount?: Mount
  name: string
  path: string
  full: string
}

// localSideDisplay: 本地文件夹一侧的友好名——卷名/文件夹名
// + 相对路径，内部挂载 ID（mnt-…）永不露给用户。
// /Volumes/zkdata/AiGo → zkdata /AiGo；/Users/x/备份 → 备份。
function localSideDisplay(abs: string, mount?: Mount): JobSideDisplay {
  const clean = abs.replace(/\/+$/, '') || '/'
  const friendly = mount?.displayName && !/^mnt-/.test(mount.displayName) ? mount.displayName : ''
  if (friendly) return { mount, name: friendly, path: clean, full: `${friendly} ${clean}` }
  const segs = clean.split('/').filter(Boolean)
  if (segs[0] === 'Volumes' && segs.length >= 2) {
    const rest = segs.slice(2)
    return { mount, name: segs[1], path: rest.length ? `/${rest.join('/')}` : '', full: clean }
  }
  const name = segs[segs.length - 1] ?? '本地'
  return { mount, name, path: '', full: clean }
}

export function jobSideDisplay(mounts: Mount[], mountId: string, ref: string): JobSideDisplay {
  const raw = (ref ?? '').trim()
  const mount = mounts.find((m) => m.id === mountId)
  if (mountId === 'local' || raw.startsWith('local://')) {
    return localSideDisplay(raw.replace(/^local:\/\//, '') || '/', mount)
  }
  // 本地挂载（provider local / mnt- 内部 ID / 挂载已删找不到
  // 但 ref 是绝对路径）：友好名解析，不显示内部 ID。
  if (mount?.provider === 'local' || /^mnt-/.test(mountId) || (!mount && raw.startsWith('/'))) {
    const abs = raw.startsWith('/') ? raw : mount?.rootRef || '/'
    return localSideDisplay(abs, mount)
  }
  const name = mount?.displayName ?? '未知网盘'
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

export function isRootTarget(mounts: Mount[], sel: { mountId: string; ref: string }): boolean {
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

export function parseExclude(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '')
}

export function parseSchedule(s: string | undefined): { kind: 'manual' | 'hourly' | 'daily'; time: string } {
  if (!s) return { kind: 'manual', time: '02:00' }
  if (s === 'hourly') return { kind: 'hourly', time: '02:00' }
  const m = /^daily (\d{1,2}:\d{2})$/.exec(s)
  if (m) return { kind: 'daily', time: m[1] }
  return { kind: 'manual', time: '02:00' }
}

export function buildSchedule(kind: 'manual' | 'hourly' | 'daily', time: string): string {
  if (kind === 'hourly') return 'hourly'
  if (kind === 'daily') return `daily ${time}`
  return ''
}

export function scheduleLabel(s: string | undefined): string {
  const p = parseSchedule(s)
  if (p.kind === 'hourly') return '每小时'
  if (p.kind === 'daily') return `每天 ${p.time}`
  return '手动'
}

export function jobFromEditor(o: {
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
  // 0 = 跟随全局默认并发，落盘时省略（与 noSpool 同款）。
  uploadConcurrency: number
  downloadConcurrency: number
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
    uploadConcurrency: o.uploadConcurrency || undefined,
    downloadConcurrency: o.downloadConcurrency || undefined,
    enabled: o.enabled,
    lastRunAt: undefined,
    lastRunOk: false,
    createdAt: o.createdAt,
    updatedAt: o.updatedAt,
  }
}

export async function previewJob(job: SyncJob): Promise<Plan> {
  await api.validateJob(job)
  const plan = await api.previewSync(job)
  if (!plan) throw new Error('未能生成同步计划')
  return plan
}

export function planCounts(plan: Plan) {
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


export function deleteCountOf(plan: Plan): number {
  if (plan.deleteCount > 0) return plan.deleteCount
  return plan.items.filter((it) => it.action === 'delete').length
}
