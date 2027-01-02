// SPDX-License-Identifier: MIT
// SyncJobs 双栏编辑器（自 SyncJobs.tsx 机械拆分，行为不变）。
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { ConflictChoice, Agent, Mount, Plan, SyncJob } from '../../rpc'
import { api, friendlyError } from '../../api/client'
import type { SideSel } from '../../api/client'
import { compareLabel, newId } from '../../lib/format'
import { batchPairKey } from '../../lib/flowBatch'
import { Skeleton } from '../../components/motion'
import { IconCheck, IconHelp } from '../../components/icons'
import DualPane from '../../components/DualPane'
import SearchableSelect from '../../components/SearchableSelect'
import Segmented from '../../components/Segmented'
import { defaultJobName, LOCAL_ROOT, DEFAULT_EXCLUDE_RULES, EXCLUDE_RULE_NOTES, rootSel, isRootTarget, parseExclude, parseSchedule, buildSchedule, jobFromEditor, previewJob, planCounts, jobSideDisplay } from './utils'
import { ConflictList, PlanGrid } from './plan'

export function resolveEditorAgentId(wanted: string | undefined, list: Agent[]): string {
  if (wanted && list.some((a) => a.id === wanted)) return wanted
  return list.find((a) => a.default)?.id ?? list[0]?.id ?? ''
}

// 高级选项说明悬停问号：标签右侧「？」悬停/键盘聚焦展示
// 浮层，复用 DualPane 网盘说明的 provider-note 模式；标签在
// 左侧，浮层用左对齐变体向右展开防裁剪。纯说明进浮层，
// 校验/风险警告仍行内显示，不走这里。
function HelpTip({ title, help }: { title: string; help: string }) {
  return (
    <span className="provider-note" tabIndex={0} role="note" aria-label={`${title}说明：${help}`}>
      <IconHelp size={15} />
      <span className="provider-note-tip provider-note-tip-start" role="tooltip">
        <span className="provider-note-title">{title}</span>
        <span className="provider-note-line">{help}</span>
      </span>
    </span>
  )
}

// 字段标签行：label 与问号同行，不撑高表单。
function FieldLabel({ text, help }: { text: string; help: string }) {
  return (
    <div className="field-label-row">
      <label>{text}</label>
      <HelpTip title={text} help={help} />
    </div>
  )
}

// ---- Editor: dual-pane + options + plan preview + save/run ----
export function SyncJobEditor({
  initial,
  mounts,
  agents,
  defaultCompare,
  globalDeleteDefault,
  globalConcurrency,
  onSaved,
  onBatchSaved,
  onCancel,
  onRan,
  onToast,
  onDirtyChange,
  onBusyChange,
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
  // Settings → 同步默认 concurrency, for the per-job 上传/下载
  // 并发 "跟随全局（当前 N）" placeholder.
  globalConcurrency: number
  onSaved: (job: SyncJob) => void
  // Batch creation (multi-select): all created jobs at once, so the
  // page can add them and close the editor in one step.
  onBatchSaved?: (jobs: SyncJob[]) => void
  onCancel: () => void
  onRan: () => void
  // v0.31.0：编辑器内的 doneMsg（开始同步 / 无内容 / 已创建）
  // 改走右上角 Toast，不再行内显示。
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  // 批4 草稿护：有未保存改动/保存中时上报父级，弹窗壳据此
  // 在 Esc/背景点时先确认丢弃、busy 时不关。
  onDirtyChange?: (dirty: boolean) => void
  onBusyChange?: (busy: boolean) => void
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
  // 网盘列表晚到（无首屏缓存冷启动就打开新建）：源/目标先落
  // 本地，列表到了且用户没动过这两栏时补默认盘；动过的不覆
  // 盖（用户选本地就是本地）。
  const srcTouchedRef = useRef(false)
  const dstTouchedRef = useRef(false)
  useEffect(() => {
    if (initial || mounts.length === 0) return
    if (!srcTouchedRef.current && src.mountId === 'local') setSrc(rootSel(mounts[0]))
    const second = mounts[1] ?? mounts[0]
    if (!dstTouchedRef.current && dst.mountId === 'local' && second) setDst(rootSel(second))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mounts])
  const [direction, setDirection] = useState<SyncJob['direction']>(initial?.direction ?? 'copy')
  const [continuous, setContinuous] = useState(initial?.continuous ?? false)
  const [noSpool, setNoSpool] = useState(initial?.noSpool ?? false)
  // 本任务上传/下载并发：文本 state 才能留空（空 = 0 跟随
  // 全局默认并发）；回显时 0/缺省显示空。填值须 1–16 整数，
  // 超范围行内红字 + guardBlocked 阻止保存。
  const [uploadConcurrencyText, setUploadConcurrencyText] = useState(
    initial?.uploadConcurrency ? String(initial.uploadConcurrency) : '',
  )
  const [downloadConcurrencyText, setDownloadConcurrencyText] = useState(
    initial?.downloadConcurrency ? String(initial.downloadConcurrency) : '',
  )
  const parseConcurrency = (text: string): { value: number; invalid: boolean } => {
    const t = text.trim()
    if (t === '') return { value: 0, invalid: false }
    if (!/^\d+$/.test(t)) return { value: 0, invalid: true }
    const n = Number(t)
    return n >= 1 && n <= 16 ? { value: n, invalid: false } : { value: 0, invalid: true }
  }
  const uploadConcurrency = parseConcurrency(uploadConcurrencyText)
  const downloadConcurrency = parseConcurrency(downloadConcurrencyText)
  const concurrencyError = uploadConcurrency.invalid
    ? '上传并发要填 1–16 的整数，留空 = 跟随全局。'
    : downloadConcurrency.invalid
      ? '下载并发要填 1–16 的整数，留空 = 跟随全局。'
      : null
  // 任务启用（v0.72.74）：详情头停用/启用按钮去掉后，编辑器
  // 高级选项是唯一入口；新建默认启用，编辑回显原值。
  const [enabled, setEnabled] = useState(initial?.enabled ?? true)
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
  // Dropbox（有变更游标）或本地文件夹（文件系统监听）才能
  // 开，执行端监听变更自动增量。srcIsLocal 在下方定义，
  // 这里先按 provider 判一次供 continuousOn 使用。
  const srcSupportsDelta = mounts.find((mm) => mm.id === src.mountId)?.caps.supportsDelta ?? false
  const srcSupportsContinuous = srcSupportsDelta || providerOf(src.mountId) === 'local'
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
  // 删除确认绑定计划指纹（v0.73.69 批1）：勾选只对当时那份
  // 计划（源/目标/方向/比较/规则/删除开关 + 待删清单）有效；
  // 改源/目标触发新预览后指纹变了，勾选自动失效，必须对新
  // 清单重新确认，绝不跨计划沿用。
  const [confirmDeletesFor, setConfirmDeletesFor] = useState<string | null>(null)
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

  // 本地侧含伪挂载 'local' 与本地文件夹挂载（provider=local，
  // mnt-…）：两者都只能本机跑，执行位置/不落盘对它们无意义，
  // 高级选项里直接隐藏（用户要求），保存时存量值清掉/切回。
  const hasLocalSide = providerOf(src.mountId) === 'local' || providerOf(dst.mountId) === 'local'
  const srcIsLocal = providerOf(src.mountId) === 'local'
  const effectiveRunOn: SyncJob['runOn'] = hasLocalSide ? 'local' : runOn === 'agent' ? 'agent' : 'local'
  const exclude = parseExclude(excludeText)

  // 高级选项折叠（v0.53.0）：比较方式、删除、执行位置/Agent、
  // 定时默认收起；摘要行写清当前值，首屏只留名称、双栏、
  // 方向、过滤规则。
  const [showAdvanced, setShowAdvanced] = useState(false)
  // 持续同步与定时互斥（v0.72.59）：持续开着时定时隐藏且不
  // 生效，摘要也不报定时；关掉持续同步恢复原定时设置（编辑器
  // 状态和已存 schedule 都保留，只是持续期间调度不注册）。
  const continuousOn = continuous && srcSupportsContinuous
  // 并发摘要：任一非 0（单独设了）才显示，只设一个只报那个。
  const concurrencySummary =
    uploadConcurrency.value > 0 && downloadConcurrency.value > 0
      ? ` · 并发 下载${downloadConcurrency.value}/上传${uploadConcurrency.value}`
      : uploadConcurrency.value > 0
        ? ` · 并发 上传${uploadConcurrency.value}`
        : downloadConcurrency.value > 0
          ? ` · 并发 下载${downloadConcurrency.value}`
          : ''
  const advancedSummary = `比较：${compareLabel(compare)}${compareRisky ? '（跨盘易重复传，建议仅大小）' : ''} · 删除：${deleteEnabled === null ? `跟随全局（${globalDeleteDefault ? '开' : '关'}）` : deleteEnabled ? '本任务允许删除' : '本任务不删除'} ${hasLocalSide ? '' : ` · 执行：${effectiveRunOn === 'agent' ? '指定 Agent' : '本机'}`}${continuousOn ? ' · 持续同步开（定时不生效）' : ` · 定时：${scheduleKind === 'manual' ? '手动' : scheduleKind === 'hourly' ? '每小时' : `每天 ${dailyTime}`}`}${noSpool && !hasLocalSide ? ' · 不落盘' : ''}${concurrencySummary}${enabled ? '' : ' · 已停用（不自动跑）'}`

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
      continuous: continuous && srcSupportsContinuous,
      noSpool: hasLocalSide ? false : noSpool,
      uploadConcurrency: uploadConcurrency.value,
      downloadConcurrency: downloadConcurrency.value,
      enabled,
      createdAt: initial?.createdAt ?? new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobId, name, src, dst, direction, compare, deleteEnabled, excludeText, schedule, effectiveRunOn, agentId, continuous, srcSupportsContinuous, noSpool, hasLocalSide, uploadConcurrency.value, downloadConcurrency.value, enabled])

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

  // 错误 Toast 带任务名：编辑器关掉/切页后也能分辨是哪个任务。
  const editorJobName = () => name.trim() || initial?.name || '这个同步任务'
  const save = async (): Promise<SyncJob> => {
    // 存量任务选了 Agent 又含本地侧：保存自动切回本机并明说，
    // 不静默改执行位置。
    if (hasLocalSide && (initial?.runOn === 'agent' || initial?.runOn === 'server')) {
      onToast?.(`任务“${editorJobName()}”含本地文件夹，只能在本机执行，已切回本机。`)
    }
    const saved = await api.saveSyncJob(buildJob())
    if (!saved) throw new Error('保存任务失败')
    return saved
  }

  const handleSave = async () => {
    if (locked) {
      onToast?.(`任务“${editorJobName()}”运行中，结束或取消后再修改。`, 'error')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
    try {
      onSaved(await save())
    } catch (e) {
      onToast?.(`任务“${editorJobName()}”保存失败：${friendlyError(e)}`, 'error')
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
      onToast?.(`任务“${editorJobName()}”运行中，结束或取消后再修改。`, 'error')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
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
      onToast?.(`任务“${editorJobName()}”没能开始同步：${friendlyError(e)}`, 'error')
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
  const blockedReason = dstIsRoot
    ? '目标没有选择文件夹，请新建一个文件夹并选择它，再创建同步任务'
    : concurrencyError
      ? `${concurrencyError}在高级选项里改好再保存。`
      : null
  const guardBlocked = (): boolean => {
    if (blockedReason) {
      // 并发填错时顺手展开高级选项，红字提示直接露出来，
      // 不用用户自己找字段在哪。
      if (concurrencyError) setShowAdvanced(true)
      onToast?.(blockedReason)
      return true
    }
    return false
  }

  // 批4 批量创建幂等：同一编辑会话里每个（源,目标）对固定
  // 一个任务 id，部分失败后重试只建没成功的、已建的跳过，
  // 绝不重复建。已建数进 state，按钮文案明示剩余。
  const batchIdsRef = useRef(new Map<string, string>())
  const batchCreatedRef = useRef(new Map<string, SyncJob>())
  const [batchCreatedCount, setBatchCreatedCount] = useState(0)
  const handleBatchCreate = async () => {
    if (locked) {
      onToast?.(`任务“${editorJobName()}”运行中，结束或取消后再修改。`, 'error')
      return
    }
    if (guardBlocked()) return
    setBusy(true)
    try {
      const base = name.trim() || initial?.name || defaultJobName()
      const failures: string[] = []
      for (const srcItem of batchSources) {
        for (const dstItem of batchTargets) {
          const key = batchPairKey(srcItem.ref, dstItem.ref)
          if (batchCreatedRef.current.has(key)) continue
          const jobName =
            batchCount > 1
              ? batchTargets.length > 1
                ? `${base} — ${srcItem.label} → ${dstItem.label}`
                : `${base} — ${srcItem.label}`
              : base
          let id = batchIdsRef.current.get(key)
          if (!id) {
            id = newId('job')
            batchIdsRef.current.set(key, id)
          }
          const job = jobFromEditor({
            id,
            name: jobName,
            src: { ...src, ref: srcItem.ref, label: srcItem.label },
            dst: { ...dst, ref: dstItem.ref, label: dstItem.label },
            direction,
            compare,
            deleteEnabled,
            exclude,
            schedule,
            runOn: effectiveRunOn,
            agentId: effectiveRunOn === 'agent' ? agentId : '',
            continuous: continuous && srcSupportsContinuous,
            noSpool: hasLocalSide ? false : noSpool,
            uploadConcurrency: uploadConcurrency.value,
            downloadConcurrency: downloadConcurrency.value,
            enabled,
            createdAt: new Date().toISOString(),
            updatedAt: new Date().toISOString(),
          })
          try {
            const saved = await api.saveSyncJob(job)
            if (!saved) throw new Error('保存任务失败')
            batchCreatedRef.current.set(key, saved)
            setBatchCreatedCount(batchCreatedRef.current.size)
          } catch (e) {
            failures.push(`「${jobName}」：${friendlyError(e)}`)
          }
        }
      }
      const created = [...batchCreatedRef.current.values()]
      if (failures.length > 0) {
        onToast?.(
          `已创建 ${created.length} 个任务，${failures.length} 个没创建（${failures.join('；')}）。再点创建只重试没成功的，不会重复建已成功的。`,
          'error',
        )
        return
      }
      if (onBatchSaved) onBatchSaved(created)
      else for (const c of created) onSaved(c)
      // No Toast here: the page's afterBatchSaved reports the
      // batch once (two Toasts used to stack — screenshot 03f).
    } finally {
      setBusy(false)
    }
  }

  const counts = plan ? planCounts(plan) : null
  const deletes = plan?.items.filter((it) => it.action === 'delete') ?? []
  // 当前计划指纹：计划本身的指纹（planMeta.key）+ 待删清单；
  // 预览加载中/计划与当前编辑值对不上时指纹为空，确认不成立。
  const planFingerprint =
    plan && planMeta && !planLoading && planMeta.key === planKeyOf(buildJob())
      ? `${planMeta.key}\n${deletes.map((d) => d.path).join('\n')}`
      : null
  const confirmDeletes = planFingerprint !== null && confirmDeletesFor === planFingerprint
  const srcName = src.label || jobSideDisplay(mounts, src.mountId, src.ref).name || '左侧'
  const dstName = dst.label || jobSideDisplay(mounts, dst.mountId, dst.ref).name || '右侧'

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

  // 高级选项说明文案（进标签旁问号浮层）：沿用原行内 hint
  // 文案，动态部分（置灰原因、自动仅大小、定时执行端差异）
  // 按当前选择生成。compareRisky 的重复传警告是风险提示，
  // 仍行内显示，不进这里。
  const compareHelp = [
    '大小 + 修改时间：大小或修改时间不同就算待更新；仅大小：只比大小；校验值：比文件校验值。',
    timeCompareUnavailable
      ? '「大小 + 修改时间」已置灰：目标网盘不支持上传保留源修改时间，它的修改时间是上传时间，和源端对不上，用了会把已传文件判成待更新重复传。'
      : '',
    checksumUnavailable ? '「校验值」已置灰：源和目标是不同厂商，校验算法不同、比不了。' : '',
    !compareRisky && crossMount && !dstPreservesTime && compare === 'size' && initial == null && !compareTouched
      ? '目标网盘不支持上传保留源修改时间，已自动用「仅大小」：它的修改时间是上传时间，用大小 + 修改时间会把已传文件判成待更新重复传。'
      : '',
    crossMount && dstPreservesTime && compare === 'size+time'
      ? '目标网盘支持上传保留源修改时间，跨盘用「大小 + 修改时间」对比成立，不会重复传已传好的文件。'
      : '',
  ]
    .filter(Boolean)
    .join('\n')
  const scheduleHelp =
    scheduleKind === 'daily'
      ? effectiveRunOn === 'agent'
        ? '每天固定时间跑，Agent 上按这个时间跑。'
        : '每天固定时间跑，本机按这个时间跑（桌面要开着）。'
      : scheduleKind === 'hourly'
        ? effectiveRunOn === 'agent'
          ? 'Agent 上每小时跑一次。'
          : '本机每小时跑一次（桌面要开着）。'
        : '手动：只在点“立即同步”时跑。选每小时或每天后，Agent 任务在 Agent 上按时跑，本机任务要桌面开着。'

  // 批4 草稿判定：与已存任务（编辑）或新建默认值（新建）比，
  // 自动填充的默认盘/Agent/比较方式不算草稿，用户亲手改的才算。
  const dirty =
    (initial ? name !== initial.name : name.trim() !== '') ||
    (initial
      ? src.mountId !== initial.srcMount || src.ref !== initial.srcRef || dst.mountId !== initial.dstMount || dst.ref !== initial.dstRef
      : !!src.picked || !!dst.picked || (src.multi?.length ?? 0) > 0 || (dst.multi?.length ?? 0) > 0) ||
    direction !== (initial?.direction ?? 'copy') ||
    (initial ? compare !== initial.compare : compareTouched) ||
    deleteEnabled !== (initial?.deleteEnabled ?? null) ||
    excludeText !== (initial ? (initial.exclude ?? []).join('\n') : DEFAULT_EXCLUDE_RULES.join('\n')) ||
    schedule !== (initial?.schedule ?? '') ||
    runOn !== (initial?.runOn === 'agent' || initial?.runOn === 'server' ? 'agent' : 'local') ||
    (initial ? agentId !== (initial.agentId ?? '') && runOn === 'agent' : false) ||
    continuous !== (initial?.continuous ?? false) ||
    noSpool !== (initial?.noSpool ?? false) ||
    enabled !== (initial?.enabled ?? true) ||
    uploadConcurrencyText !== (initial?.uploadConcurrency ? String(initial.uploadConcurrency) : '') ||
    downloadConcurrencyText !== (initial?.downloadConcurrency ? String(initial.downloadConcurrency) : '')
  useEffect(() => {
    onDirtyChange?.(dirty)
  }, [dirty, onDirtyChange])
  useEffect(() => {
    onBusyChange?.(busy)
  }, [busy, onBusyChange])
  // 预览失败走 Toast（批4 同步页错误不走行内红框）；行内只留
  // 一句灰字说明预览没出来，表单校验（目标未选等）仍原地。
  useEffect(() => {
    if (planError) onToast?.(`任务“${editorJobName()}”预览比对失败（${srcName} → ${dstName}）：${planError}`, 'error')
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [planError])

  return (
    <div className="dual-box">
      {locked && (
        <div className="error-box" role="alert" style={{ marginBottom: 12 }}>
          任务运行中，结束或取消后再修改。下面是当前任务的设置，只能看不能改。
        </div>
      )}
      <div
        aria-disabled={locked || undefined}
        // 批2 locked 真锁键盘：inert 让整区不可聚焦、不可
        // 操作（Tab 跳过、回车/空格不触发重扫等按钮），
        // 与 pointerEvents 的鼠标锁一致；只看不能改。
        ref={(el) => {
          if (el) (el as HTMLElement & { inert: boolean }).inert = locked
        }}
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
          <DualPane key={`src-${initial?.id ?? 'new'}`} label="源" value={src} onChange={(v) => { srcTouchedRef.current = true; setSrc(v) }} mounts={mounts} />
          <div className="dual-arrow" aria-hidden>→</div>
          <DualPane key={`dst-${initial?.id ?? 'new'}`} label="目标" value={dst} onChange={(v) => { dstTouchedRef.current = true; setDst(v) }} mounts={mounts} />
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
            <FieldLabel text="比较方式" help={compareHelp} />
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
          </div>
          <div className="field" style={{ marginBottom: 8 }}>
            <FieldLabel text="删除目标端文件" help="关着时同步永远不删文件：目标端删掉的文件，下次同步会从源端拷回来。" />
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
          </div>
          {!hasLocalSide && (
          <div className="field">
            <FieldLabel
              text="执行位置"
              help="本机：在这台电脑上跑，桌面要开着；指定 Agent：推到服务器上的 Agent 跑，桌面关掉也跑。"
            />
            <Segmented
              ariaLabel="执行位置"
              value={effectiveRunOn === 'agent' ? 'agent' : 'local'}
              onChange={(v) => setRunOn(v)}
              options={[
                { value: 'local' as const, label: '本机' },
                { value: 'agent' as const, label: '指定 Agent' },
              ]}
            />
          </div>
          )}
          {effectiveRunOn === 'agent' && (
            <div className="field">
              <FieldLabel
                text="Agent"
                help={`点“立即同步”时，任务配置和用到的网盘凭证会自动一起推到 Agent（不用导文件、不用口令）；桌面关掉也跑。${agents.length === 0 ? '\n还没添加 Agent：先去设置 → Agent 添加一个，再回来选。' : ''}`}
              />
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
            </div>
          )}
          <div className="field">
            <FieldLabel
              text="持续同步"
              help={
                srcIsLocal
                  ? `监听本地源文件夹（文件系统监听，秒级触发），攒一批（静默 5 秒）自动跑增量同步；删除按上面的删除开关和安全闸。桌面开着才监听，启动时会先增量一轮补齐关机期间的变更；子目录太多（超过 8192 个）会暂停监听并在任务详情报错，改用定时。先完整同步一轮建基线，之后持续接力。${continuousOn ? '持续同步与定时互斥：定时已隐藏且不生效，关掉持续同步恢复原定时设置。' : ''}`
                  : srcSupportsDelta
                    ? `监听源端变更（Google Drive / OneDrive / Dropbox 变更游标），攒一批自动跑增量同步；删除按上面的删除开关和安全闸。先完整同步一轮建基线，之后持续接力。${continuousOn ? '持续同步与定时互斥：定时已隐藏且不生效，关掉持续同步恢复原定时设置。' : ''}`
                    : '源端网盘没有变更通知接口（只有 Google Drive / OneDrive / Dropbox 和本地文件夹支持），持续同步不可用，可用定时或增量同步。'
              }
            />
            <Segmented
              ariaLabel="持续同步"
              value={continuous && srcSupportsContinuous ? 'on' : 'off'}
              onChange={(v) => setContinuous(v === 'on')}
              options={[
                { value: 'off' as const, label: '关' },
                { value: 'on' as const, label: '开：源端有变化自动同步', disabled: !srcSupportsContinuous },
              ]}
            />
          </div>
          {!hasLocalSide && (
          <div className="field">
            <FieldLabel
              text="不落盘流式传输"
              help="边下边传不占磁盘，适合磁盘慢的执行机；代价是没有断点续传，失败的文件从头重传。关着时大文件先落盘再上传，断了能续。"
            />
            <Segmented
              ariaLabel="不落盘流式传输"
              value={noSpool ? 'on' : 'off'}
              onChange={(v) => setNoSpool(v === 'on')}
              options={[
                { value: 'off' as const, label: '关：落盘断点续传' },
                { value: 'on' as const, label: '开：边下边传' },
              ]}
            />
          </div>
          )}
          <div className="field">
            <FieldLabel
              text="上传并发"
              help={`同时往目标端上传几个文件。留空 = 跟随全局默认并发（设置 → 同步默认，当前 ${globalConcurrency}）；单独填 1–16 只影响本任务。并发太高可能触发网盘限流（429），拿不准就留空。`}
            />
            <input
              className="input"
              style={{ width: 220, maxWidth: '100%' }}
              type="number"
              min={1}
              max={16}
              step={1}
              value={uploadConcurrencyText}
              onChange={(e) => setUploadConcurrencyText(e.target.value)}
              placeholder={`跟随全局（当前 ${globalConcurrency}）`}
              aria-label="上传并发"
              aria-invalid={uploadConcurrency.invalid || undefined}
            />
            {uploadConcurrency.invalid && (
              <div className="field-error" role="alert">上传并发要填 1–16 的整数，留空 = 跟随全局。</div>
            )}
          </div>
          <div className="field">
            <FieldLabel
              text="下载并发"
              help={`同时从源端下载几个文件。留空 = 跟随全局默认并发（设置 → 同步默认，当前 ${globalConcurrency}）；单独填 1–16 只影响本任务。并发太高可能触发网盘限流（429），拿不准就留空。`}
            />
            <input
              className="input"
              style={{ width: 220, maxWidth: '100%' }}
              type="number"
              min={1}
              max={16}
              step={1}
              value={downloadConcurrencyText}
              onChange={(e) => setDownloadConcurrencyText(e.target.value)}
              placeholder={`跟随全局（当前 ${globalConcurrency}）`}
              aria-label="下载并发"
              aria-invalid={downloadConcurrency.invalid || undefined}
            />
            {downloadConcurrency.invalid && (
              <div className="field-error" role="alert">下载并发要填 1–16 的整数，留空 = 跟随全局。</div>
            )}
          </div>
          <div className="field">
            <FieldLabel
              text="任务启用"
              help={
                enabled
                  ? '启用时定时和持续同步按上面的设置自动跑。'
                  : '停用后定时和持续同步都不自动跑；手动点「立即同步」仍可用。'
              }
            />
            <Segmented
              ariaLabel="任务启用"
              value={enabled ? 'on' : 'off'}
              onChange={(v) => setEnabled(v === 'on')}
              options={[
                { value: 'on' as const, label: '开：启用' },
                { value: 'off' as const, label: '关：停用' },
              ]}
            />
          </div>
          {!continuousOn && (
          <div className="field">
            <FieldLabel text="定时" help={scheduleHelp} />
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
              <div style={{ marginTop: 6 }}>
                <input
                  className="input"
                  style={{ width: 96 }}
                  type="time"
                  value={dailyTime}
                  onChange={(e) => setDailyTime(e.target.value)}
                  aria-label="每天运行时间"
                />
              </div>
            )}
          </div>
          )}
          </div>
        )}
      </div>

      <div style={{ display: 'flex', alignItems: 'center', gap: 6, marginTop: 8 }}>
        <h3 style={{ margin: 0 }}>差异预览</h3>
        <HelpTip
          title="差异预览"
          help="按当前选择（源/目标、方向、比较方式、过滤规则等）比对出的计划：新增、更新、删除、冲突各多少。保存或开始同步时，设置没变且 5 分钟内的预览会复用，否则在任务里重新扫描比对。"
        />
      </div>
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
          {planError && <p className="muted">预览没比对出来，原因见右上角提示；改一下选择会自动重试比对。</p>}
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
                  <input type="checkbox" checked={confirmDeletes} disabled={planFingerprint === null} onChange={(e) => setConfirmDeletesFor(e.target.checked ? planFingerprint : null)} />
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


      <div className="dialog-actions">
        <button className="btn" onClick={onCancel}>
          取消
        </button>
        {isBatch ? (
          <button className="btn-primary" disabled={busy || locked} title={locked ? '任务运行中，结束或取消后再修改' : (blockedReason ?? undefined)} onClick={() => void handleBatchCreate()}>
            {busy ? '创建中…' : batchCreatedCount > 0 && batchCreatedCount < batchCount ? `重试创建剩余 ${batchCount - batchCreatedCount} 个任务` : `创建 ${batchCount} 个任务`}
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
