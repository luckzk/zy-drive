// SPDX-License-Identifier: MIT
// SyncJobs page — scheme A (Air Explorer full-screen dual-pane),
// as confirmed 2026-11-24. The page first shows the saved jobs list;
// "创建同步任务" opens the dual-pane editor in a dialog. A job's
// "在双栏中打开" opens the same editor in the same dialog (editing
// the existing job) — inline expansion squeezed the dual pane into
// the detail panel, so both paths share the dialog container.
// The selected folder in each pane IS the sync root. Compare is
// recursive (backend sync.Scan) and applies the exclude rules; it
// re-runs automatically when path / direction / mode / filters
// change, without clearing. Direction and compare mode never mutate
// each other. "创建并开始同步" really saves the job, runs the plan
// and lands transfers in the dock.
//
// Jobs are persisted in SQLite via listSyncJobs/saveSyncJob. There is
// no demo data: an empty list is an honest empty state.
import { useCallback, useEffect, useRef, useState } from 'react'
import type { Agent, JobProgress, Mount, RunResponse, SyncJob } from '../rpc'
import { events } from '../rpc'
import { api, friendlyError, friendlyErrorOrNull } from '../api/client'
import { formatTime } from '../lib/format'
import { cumulativePercent } from '../lib/syncRemaining'
import { Skeleton, staggerStyle } from '../components/motion'
import { IconTrash } from '../components/icons'
import SyncCloudAnimation from '../components/SyncCloudAnimation'
import { mergedSuccessAt } from './sync-jobs/utils'
import { jobHealthBadge, mergedLastRun } from '../lib/syncHealth'
import type { MetaTone, DeletedAgentJob } from './sync-jobs/utils'
import { MetaPills, jobMetaItems, JobRoute } from './sync-jobs/meta'
import { SyncJobEditor } from './sync-jobs/editor'
import { RunTaskPanel } from './sync-jobs/run-panel'
import { synthesizeDetail, RunHistory } from './sync-jobs/history'
import Dialog from '../components/Dialog'

// 健康徽标（v0.73.69 批1）：按最近结果+可用性派生四态
// （运行正常/上次失败/还没跑过/Agent 不可达），失败/未跑/
// 不可达不显绿；运行中与已停用单独成态，停用与运行中并存
// 时两枚都报（停用不影响正在跑的这一轮）。
function JobHealthBadges({ job, progress, running }: { job: SyncJob; progress?: JobProgress; running: boolean }) {
  const last = mergedLastRun(job, progress)
  const badge = jobHealthBadge({
    enabled: job.enabled,
    running,
    unavailable: progress?.unavailable,
    agentJob: job.runOn !== 'local',
    lastRunAt: last?.at,
    lastRunOk: last?.ok,
    lastSuccessAt: mergedSuccessAt(job, progress),
  })
  return (
    <>
      <span className={`badge badge-${badge.tone}`}>
        {badge.state === 'running' && (
          <span className="pulse-dot" aria-hidden style={{ display: 'inline-block', width: 6, height: 6, borderRadius: '50%', background: 'currentColor', marginRight: 5 }} />
        )}
        {badge.text}
      </span>
      {running && job.enabled === false && <span className="badge badge-amber">已停用</span>}
    </>
  )
}

// ---- Page ----
export default function SyncJobsPage({
  mounts,
  agents,
  onRan,
  onToast,
  focusJob,
  onFocusJobConsumed,
}: {
  mounts: Mount[]
  agents: Agent[]
  onRan: () => void
  // v0.31.0：通知类消息走右上角 Toast（本页的 info 与编辑器
  // 的 doneMsg 都改走这里；App 传 pushToast）。
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  // Menu-bar "sync-job" (menu-bar full batch): select + scroll
  // to this job once the list is in. The nonce distinguishes
  // repeat requests for the same job; the page reports back
  // through onFocusJobConsumed once resolved either way.
  focusJob?: { jobId: string; nonce: number } | null
  onFocusJobConsumed?: () => void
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
  const [editingId, setEditingId] = useState<string | null>(null)
  // 批4 草稿护：编辑器上报 dirty/busy，弹窗壳 Esc/背景先确认。
  const [editorDirty, setEditorDirty] = useState(false)
  const [editorBusy, setEditorBusy] = useState(false)
  const [confirmDiscardEditor, setConfirmDiscardEditor] = useState(false)
  const [highlightId, setHighlightId] = useState<string | null>(null)
  const [deletingId, setDeletingId] = useState<string | null>(null)
  // 停用/启用进行中的任务（v0.53.0）：按钮在保存+推送期间禁用。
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
  // Global default concurrency, same source — for the editor's
  // per-job 上传/下载并发 "跟随全局（当前 N）" placeholder.
  const [globalConcurrency, setGlobalConcurrency] = useState(4)
  // Safety-gate dialog (§22) for "立即同步": the job + plan
  // awaiting the user's three-way choice.
  const highlightRef = useRef<Record<string, HTMLDivElement | null>>({})

  const jobsRef = useRef<SyncJob[]>([])
  useEffect(() => { jobsRef.current = jobs }, [jobs])
  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      setJobs(await api.listSyncJobs())
    } catch (e) {
      // 已有列表时刷新失败走 Toast 不顶列表；空列表才留整页
      // 错误态（批1 不拿假空态盖失败）。
      if (jobsRef.current.length > 0) onToast?.(`同步任务刷新失败，先显示上次的列表：${friendlyError(e)}`, 'error')
      else setError(friendlyError(e))
    } finally {
      setLoading(false)
    }
  }, [onToast])

  useEffect(() => {
    void load()
    void api
      .getSettings()
      .then((s) => {
        setDefaultCompare(s.syncCompare)
        setGlobalDeleteDefault(s.syncDeleteDefault ?? false)
        setGlobalConcurrency(s.syncConcurrency || 4)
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
    setEditingId(null)
    setEditorDirty(false)
    setEditorBusy(false)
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
    setEditingId(null)
    setEditorDirty(false)
    setEditorBusy(false)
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
  // Agent 名解析（任务卡/墓碑/错误 Toast 共用）：指定台优先，
  // 没指定用默认台，都查不到才写「默认 Agent」，不露 id。
  const agentNameOf = (job: SyncJob) =>
    // 指定台被删：明说指定台没了，绝不回退默认台名指错机器
    // （74 审计；后端报「指定的 Agent 找不到」时口径一致）。
    job.agentId
      ? (agents.find((a) => a.id === job.agentId)?.name ?? '指定的 Agent（已被删除）')
      : (agents.find((a) => a.default)?.name ?? '默认 Agent')
  const runNow = async (job: SyncJob) => {
    if (runningId === job.id) return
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
      onToast?.(`任务“${job.name}”没能开始同步${job.runOn !== 'local' ? `（Agent「${agentNameOf(job)}」）` : ''}：${friendlyError(e)}`, 'error')
    } finally {
      if (!graceTimersRef.current[job.id]) setRunningId(null)
    }
  }

  // 增量同步（v0.72.51）：上一轮完成之后，只传源端新变化；
  // 没有基线时后端人话报错，提示先完整同步一次。
  const runIncremental = async (job: SyncJob) => {
    if (runningId === job.id) return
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
      onToast?.(`任务“${job.name}”没能开始增量同步${job.runOn !== 'local' ? `（Agent「${agentNameOf(job)}」）` : ''}：${friendlyError(e)}`, 'error')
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
      onToast?.(`任务“${job.name}”${action === 'pause' ? '暂停' : action === 'resume' ? '恢复' : '取消'}失败：${friendlyError(e)}`, 'error')
    }
  }

  // 任务内暂停确认（删除闸/未确认删除）：三选一答给后台任务。
  const resolveConfirm = async (job: SyncJob, choice: string) => {
    try {
      await api.resolveSyncConfirm(job.id, choice)
      await refreshAgentProgress()
    } catch (e) {
      onToast?.(`任务“${job.name}”的删除确认没能提交：${friendlyError(e)}`, 'error')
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

  // Menu-bar focus request: wait for the first list load (a job
  // missing from an empty, still-loading list is not "deleted"),
  // then select + highlight + scroll like afterSaved does. A job
  // that truly is gone gets one human Toast, no internal ID. A
  // failed list load already shows its error box — consume
  // silently instead of blaming the job.
  const consumedFocusNonceRef = useRef<number | null>(null)
  useEffect(() => {
    if (!focusJob || loading) return
    if (consumedFocusNonceRef.current === focusJob.nonce) return
    consumedFocusNonceRef.current = focusJob.nonce
    const job = jobs.find((j) => j.id === focusJob.jobId)
    if (job) {
      setSelectedJobId(job.id)
      setHighlightId(job.id)
      void loadRuns(job.id)
      setTimeout(() => {
        highlightRef.current[job.id]?.scrollIntoView({ behavior: 'smooth', block: 'center' })
      }, 100)
    } else if (!error) {
      onToast?.('这个同步任务找不到了，可能已经被删除。', 'error')
    }
    onFocusJobConsumed?.()
  }, [focusJob, jobs, loading, error, loadRuns, onToast, onFocusJobConsumed])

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
  // "zydrive:app-event" shell event as browse refreshes.
  // A job run from this page ("立即同步")
  // already reports inline with its counts in doRunNow, so its
  // event is skipped — otherwise the generic line would
  // overwrite the detailed one. Runs started elsewhere (Agent,
  // scheduled) have no inline reporter: reload the list (+ the
  // open run history, the source of truth for the failure reason
  // — the record stores the raw engine error, but the page
  // renders it through friendlyErrorOrNull and only shows the raw
  // text behind a "查看原始错误" toggle, never verbatim) and
  // leave an info line naming the job.
  // Outside the desktop window there is no event source and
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
      // No shell event source here; the page still reloads on visit.
    }
    return () => {
      off?.()
    }
  }, [jobs, runningId, loadQuiet, loadRuns, onRan])

  // 持续同步手动停止/开启（v0.72.57）：翻转 continuous 并
  // 保存+推送，执行端监听随之停/启，与停用/启用同一条路。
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
          onToast?.(`任务“${job.name}”持续同步已${next.continuous ? '开启' : '停止'}，但推送到 Agent「${agentNameOf(job)}」失败（${friendlyError(e)}），Agent 上还是旧状态。`, 'error')
          return
        }
      }
      onToast?.(next.continuous ? `任务“${job.name}”持续同步已开启，源端有变化会自动增量同步。` : `任务“${job.name}”持续同步已停止。`)
      await refreshAgentProgress()
    } catch (e) {
      onToast?.(`任务“${job.name}”持续同步${next.continuous ? '开启' : '停止'}失败：${friendlyError(e)}`, 'error')
    } finally {
      setTogglingId(null)
    }
  }

  // 停用/启用（v0.73.69 批1）：详情头给入口，不再只能进双栏
  // 编辑器高级选项里找；与持续同步同一条路（保存+推送 Agent，
  // 推送失败明说 Agent 上还是旧状态）。停用只停定时/持续，
  // 正在跑的这一轮不受影响，文案与按钮状态保持一致。
  const toggleEnabled = async (job: SyncJob) => {
    if (togglingId === job.id) return
    const next: SyncJob = { ...job, enabled: job.enabled === false, updatedAt: new Date().toISOString() }
    setTogglingId(job.id)
    try {
      const saved = await api.saveSyncJob(next)
      if (!saved) throw new Error('保存任务失败')
      setJobs((prev) => prev.map((j) => (j.id === job.id ? saved : j)))
      if (next.runOn !== 'local') {
        try {
          await api.pushJobToAgent(job.id)
        } catch (e) {
          onToast?.(`任务“${job.name}”已${next.enabled ? '启用' : '停用'}，但推送到 Agent「${agentNameOf(job)}」失败（${friendlyError(e)}），Agent 上还是旧状态。`, 'error')
          return
        }
      }
      onToast?.(
        next.enabled
          ? `任务“${job.name}”已启用，定时/持续同步恢复。`
          : `任务“${job.name}”已停用，不再定时/持续运行${isJobRunning(job) ? '（正在跑的这一轮不受影响）' : ''}。`,
      )
      await refreshAgentProgress()
    } catch (e) {
      onToast?.(`任务“${job.name}”${next.enabled ? '启用' : '停用'}失败：${friendlyError(e)}`, 'error')
    } finally {
      setTogglingId(null)
    }
  }

  // 双击重命名保存：走现有保存接口，Agent 任务连带推送，
  // 与停用/启用同一条路。空名拦截并留在编辑状态。
  const commitRename = async (job: SyncJob) => {
    if (renameSavingRef.current) return
    const name = renameText.trim()
    if (!name) {
      onToast?.(`任务“${job.name}”的名称不能为空，起个名字再保存。`, 'error')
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
          onToast?.(`任务已改名为“${name}”，但推送到 Agent「${agentNameOf(job)}」失败（${friendlyError(e)}），Agent 上还是旧名字，请稍后在设置页重试推送。`, 'error')
          return
        }
      }
      onToast?.(`任务已改名为“${name}”。`)
    } catch (e) {
      onToast?.(`任务“${job.name}”改名失败：${friendlyError(e)}`, 'error')
    } finally {
      renameSavingRef.current = false
    }
  }

  const deleteJob = async (job: SyncJob) => {
    try {
      await api.deleteSyncJob(job.id)
      setJobs((prev) => prev.filter((j) => j.id !== job.id))
      setDeletingId(null)
      if (editingId === job.id) setEditingId(null)
      // Agent jobs keep running on the Agent after the desktop
      // delete (no remote channel yet): keep a tombstone with the
      // task ID + which Agent it went to, so the user can still
      // clean it up with `zy-drive-agent delete --task <id>`.
      if (job.runOn !== 'local') {
        const agentName = agentNameOf(job)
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
      onToast?.(`任务“${job.name}”删除失败：${friendlyError(e)}`, 'error')
    }
  }

  // "立即同步" is busy while the local trigger is in flight
  // (runningId) OR the progress poll says the job has a live run
  // — an Agent run outlives the desktop trigger by minutes, so
  // the local state alone used to re-enable the button while the
  // run was still going (2026-12-01 screenshot).
  const isJobRunning = (job: SyncJob) => runningId === job.id || agentProgress[job.id]?.running === true

  // 正在弹窗里编辑的任务（「在双栏中打开」）；保存后 afterSaved
  // 关弹窗并用保存结果刷新列表与详情。
  const editingJob = editingId ? (jobs.find((j) => j.id === editingId) ?? null) : null
  const closeEditor = () => {
    setCreating(false)
    setEditingId(null)
    setEditorDirty(false)
    setEditorBusy(false)
    setConfirmDiscardEditor(false)
  }
  // X/取消是显式关闭：有草稿同样先确认（误点 X 与误点背景
  // 一样丢草稿）；busy 时不关。
  const requestCloseEditor = () => {
    if (editorBusy) return
    if (editorDirty) {
      setConfirmDiscardEditor(true)
      return
    }
    closeEditor()
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 12 }}>
        <span style={{ flex: 1 }} />
        <button className="btn-primary" onClick={() => setCreating(true)} disabled={creating}>
          创建同步任务
        </button>
      </div>

      {/* 批4：同步页动作错误走右上角 Toast，不再行内红框顶列表；
          只有列表为空时的加载失败保留整页错误态+重试（下方）。 */}

      {/* 创建与编辑共用同一个大弹窗（编辑不再挤在详情区内联展开） */}
      {(creating || editingJob) && (
        <Dialog busy={editorBusy} dirty={editorDirty} dirtyMessage="同步任务的修改还没保存，关掉就会丢掉。" onClose={closeEditor}>
          <div
            className="dialog dialog-xwide dialog-flex"
            role="dialog"
            aria-modal="true"
            aria-label={editingJob ? '编辑同步任务' : '创建同步任务'}
            onClick={(e) => e.stopPropagation()}
          >
            <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
              <h1 style={{ margin: 0, fontSize: 20 }}>{editingJob ? '编辑同步任务' : '创建同步任务'}</h1>
              <span style={{ flex: 1 }} />
              <button
                className="btn-ghost"
                onClick={requestCloseEditor}
                aria-label="关闭"
              >
                ✕
              </button>
            </div>
            <div className="dialog-body">
              <SyncJobEditor
                key={editingJob ? editingJob.id : 'new'}
                locked={editingJob ? isJobRunning(editingJob) : false}
                initial={editingJob ?? null}
                mounts={mounts}
                agents={agents}
                defaultCompare={defaultCompare}
                globalDeleteDefault={globalDeleteDefault}
                globalConcurrency={globalConcurrency}
                onSaved={afterSaved}
                onBatchSaved={afterBatchSaved}
                onCancel={requestCloseEditor}
                onDirtyChange={setEditorDirty}
                onBusyChange={setEditorBusy}
                onRan={onRan}
                onToast={onToast}
              />
            </div>
          </div>
        </Dialog>
      )}

      {confirmDiscardEditor && (
        <Dialog onClose={() => setConfirmDiscardEditor(false)}>
          <div className="dialog" role="alertdialog" aria-modal="true" aria-label="放弃未保存的修改？">
            <h1>放弃未保存的修改？</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>同步任务的修改还没保存，关掉就会丢掉。</p>
            <div className="dialog-actions">
              <button type="button" className="btn" autoFocus onClick={() => setConfirmDiscardEditor(false)}>
                继续编辑
              </button>
              <button type="button" className="btn-danger" onClick={closeEditor}>
                放弃修改
              </button>
            </div>
          </div>
        </Dialog>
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
      ) : jobs.length === 0 && error ? (
        // 加载失败不是「还没有任务」（批1）：错误态+重试，
        // 不拿假空态盖住失败原因。
        <div className="empty" role="alert">
          <h2>同步任务没加载出来</h2>
          <p>{error}</p>
          <button type="button" className="btn-primary btn-sm" style={{ width: 'fit-content' }} onClick={() => void load()}>
            重试
          </button>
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
                    role="button"
                    aria-current={j.id === job.id ? 'true' : undefined}
                    aria-label={`同步任务 ${j.name}`}
                    tabIndex={j.id === job.id ? 0 : -1}
                    onClick={() => selectJob(j)}
                    onKeyDown={(e) => {
                      if (e.target !== e.currentTarget) return
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault()
                        selectJob(j)
                      } else if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Home' || e.key === 'End') {
                        e.preventDefault()
                        const rows = [...e.currentTarget.parentElement!.querySelectorAll<HTMLElement>('.sync-list-item')]
                        const idx = rows.indexOf(e.currentTarget)
                        const next =
                          e.key === 'Home' ? rows[0]
                          : e.key === 'End' ? rows[rows.length - 1]
                          : rows[Math.min(rows.length - 1, Math.max(0, idx + (e.key === 'ArrowDown' ? 1 : -1)))]
                        if (next && next !== e.currentTarget) {
                          const target = jobs[rows.indexOf(next)]
                          if (target) selectJob(target)
                          next.focus()
                        }
                      }
                    }}
                    title="点开本任务详情"
                  >
                    <div className="sync-list-title">
                      <span className="sync-list-name">{j.name}</span>
                      <JobHealthBadges job={j} progress={p} running={isJobRunning(j)} />
                    </div>
                    <div className="sync-list-route">
                      <JobRoute mounts={mounts} job={j} compact />
                    </div>
                    <MetaPills className="sync-list-meta" items={jobMetaItems(j, p, agents)} />
                    {isJobRunning(j) && pct != null && (
                      <div className="run-bar run-bar-sm">
                        <div className="run-bar-fill" style={{ width: `${pct}%` }} />
                      </div>
                    )}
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
                    <JobHealthBadges job={job} progress={agentProgress[job.id]} running={isJobRunning(job)} />
                  </div>
                  <div className="job-route-head">
                    <JobRoute mounts={mounts} job={job} />
                  </div>
                  <MetaPills
                    className="job-meta"
                    items={[
                      ...jobMetaItems(job, agentProgress[job.id]),
                      ...(!job.continuous && job.enabled !== false && job.nextRunAt
                        ? [{ text: `下次 ${formatTime(job.nextRunAt)}`, tone: 'blue' as MetaTone }]
                        : []),
                    ]}
                  />
                  {job.continuous && (
                    <MetaPills
                      className="job-meta"
                      items={[
                        {
                          text: `持续同步：${agentProgress[job.id]?.continuousWatching ? '监听中' : job.enabled === false ? '任务已停用' : agentProgress[job.id]?.continuousError ? '未监听（见下方错误）' : '未监听（执行端未启动）'}`,
                          tone: agentProgress[job.id]?.continuousWatching ? 'cyan' : 'amber',
                        },
                        ...(agentProgress[job.id]?.continuousLastCheck
                          ? [{ text: `上次检查 ${formatTime(agentProgress[job.id].continuousLastCheck!)}`, tone: 'gray' as MetaTone }]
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
                    disabled={isJobRunning(job)}
                    title={isJobRunning(job) ? '任务运行中，结束或取消后再修改' : undefined}
                    onClick={() => setEditingId(job.id)}
                  >
                    在双栏中打开
                  </button>
                  <button
                    className="btn-primary btn-sm"
                    onClick={() => void runNow(job)}
                    disabled={isJobRunning(job) || job.enabled === false}
                    title={job.enabled === false ? '任务已停用，启用后才能同步' : undefined}
                  >
                    {isJobRunning(job) ? '运行中…' : '立即同步'}
                  </button>
                  <button
                    className="btn btn-sm"
                    disabled={togglingId === job.id}
                    title={job.enabled === false ? '启用后定时/持续同步恢复' : '停用后不再定时/持续运行，正在跑的这一轮不受影响'}
                    onClick={() => void toggleEnabled(job)}
                  >
                    {togglingId === job.id ? '处理中…' : job.enabled === false ? '启用任务' : '停用任务'}
                  </button>
                  {(job.continuous || job.srcMount === 'local' || (mounts.find((m) => m.id === job.srcMount)?.provider === 'local') || (mounts.find((m) => m.id === job.srcMount)?.caps.supportsDelta ?? false)) && (
                    <button
                      className="btn btn-sm"
                      disabled={togglingId === job.id || job.enabled === false}
                      onClick={() => void toggleContinuous(job)}
                      title={job.enabled === false ? '任务已停用，先启用任务再开持续同步' : job.continuous ? '停止监听源端变更，不再自动增量同步' : '监听源端变更，有变化自动增量同步'}
                    >
                      {job.continuous ? '停止持续同步' : '开启持续同步'}
                    </button>
                  )}
                  {mergedSuccessAt(job, agentProgress[job.id]) && !isJobRunning(job) && (
                    <button
                      className="btn btn-sm"
                      onClick={() => void runIncremental(job)}
                      disabled={job.enabled === false}
                      title={job.enabled === false ? '任务已停用，启用后才能同步' : '只同步上一轮完成之后源端新增/改动的文件，目标端不全扫'}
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
                    {runsLoadingId === job.id
                      ? '正在拉最近一次运行…'
                      : mergedLastRun(job, agentProgress[job.id])
                        ? '最近一次运行的详情没拉到（运行记录页签里可能有），重新跑一次后这里会显示扫描、比对、传输进度和完整日志。'
                        : '这个任务还没跑过，跑起来后这里会显示扫描、比对、传输进度和完整日志。'}
                  </p>
                  <button
                    className="btn-primary btn-sm"
                    disabled={isJobRunning(job) || job.enabled === false}
                    title={job.enabled === false ? '任务已停用，启用后才能同步' : undefined}
                    onClick={() => void runNow(job)}
                  >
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
