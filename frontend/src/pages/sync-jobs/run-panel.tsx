// SPDX-License-Identifier: MIT
// SyncJobs 运行详情面板（自 SyncJobs.tsx 机械拆分，行为不变）。
import { useEffect, useRef, useState } from 'react'
import type { Agent, JobProgress, Mount, SyncJob } from '../../rpc'
import { friendlyErrorOrNull } from '../../api/client'
import { compareLabel, directionLabel, formatDurationSecs, formatSize, formatSpeed, formatTime, runOnLabel } from '../../lib/format'
import { remainingCounts } from '../../lib/syncRemaining'
import { bottleneckLabel } from '../../lib/bottleneck'
import SyncCloudAnimation from '../../components/SyncCloudAnimation'
import { scheduleLabel } from './utils'
import type { MetaTone } from './utils'
import { MetaPills, JobRoute } from './meta'
import type { MetaItem } from './meta'
import { truncateRunPath } from './history'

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
export function RunTaskPanel({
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
  const [showAllLog, setShowAllLog] = useState(false)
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
  // 平均速度口径：优先传输阶段平均（不含扫描/比对，含暂停），
  // 旧 Agent 无此字段才退回全程平均——长扫描后全程平均会低得
  // 误导（当前 53MB/s、平均 91KB/s 那种）。
  const avgBps = progress.transferAvgBps ?? progress.speedBps ?? 0
  const speed = formatSpeed(avgBps)
  const downBps = progress.downloadBps ?? 0
  const upBps = progress.uploadBps ?? 0
  const backlog = progress.backlogBytes ?? 0
  const hasSplit = (progress.downloadBytes ?? 0) + (progress.uploadBytes ?? 0) > 0
  // 瓶颈判读（lib/bottleneck，有单测）：积压等上传=目标端慢
  // （含 spool 复用/尾段下载为 0 的情形）；上传等下载且无
  // 积压=源端慢；两边都低=两端/网络。只在传输中给判读。
  const bottleneck = bottleneckLabel({
    // 连不上 Agent 时 progress 是上次看到的旧状态，不给实时判读。
    running: progress.running && !unavailable,
    paused: progress.paused === true,
    phase: progress.phase,
    hasSplit,
    downBps,
    upBps,
    backlog,
    uploadBytes: progress.uploadBytes ?? 0,
  })
  const percent =
    totalBytes > 0 ? Math.min(100, Math.floor((bytesDone / totalBytes) * 100)) : cumTotal > 0 ? Math.floor((cumDone / cumTotal) * 100) : 0
  const etaBps = hasSplit && downBps > 0 && upBps > 0 ? Math.min(downBps, upBps) : avgBps
  const eta =
    !unavailable && progress.running && !progress.paused && totalBytes > 0 && etaBps > 0 && bytesDone < totalBytes
      ? formatDurationSecs(Math.ceil((totalBytes - bytesDone) / etaBps))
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
    {
      label: progress.transferAvgBps ? '传输平均' : '平均速度',
      value: speed || '—',
      sub: progress.transferAvgBps ? '不含扫描 · 含暂停' : undefined,
    },
    {
      label: priorElapsedSecs > 0 ? '已用时 · 累计' : '已用时',
      value: elapsed || '—',
      sub: [
        // 暂停时已用时仍按墙钟走（含暂停时长），明说已暂停，
        // 不让数字自己涨看起来像还在推进。
        progress.paused && progress.running ? '已暂停（计时含暂停时长，恢复后继续）' : '',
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
  const peakBps = samples.reduce((m, x) => Math.max(m, x.bps, x.downBps ?? 0, x.upBps ?? 0), 0)
  const line = (pick: (x: (typeof samples)[number]) => number) =>
    samples.length >= 2 && peakBps > 0
      ? samples.map((x, i) => `${(i / (samples.length - 1)) * 100},${34 - (pick(x) / peakBps) * 30}`).join(' ')
      : ''
  const sparkPoints = line((x) => x.bps)
  const downPoints = hasSplit ? line((x) => x.downBps ?? 0) : ''
  const upPoints = hasSplit ? line((x) => x.upBps ?? 0) : ''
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
  // 分类配色（v0.72.74，与卡片/详情头 jobMetaItems 同一口径）：
  // 单向复制绿、单向镜像黄（会删目标多余）、双向橙；比较蓝灰
  // （有风险仍黄）；定时蓝、持续青；执行端靛；删除允许黄、
  // 跟随全局灰、不删绿；排除灰；不落盘紫。
  const directionTone: MetaTone =
    job.direction === 'bidirectional' ? 'orange' : job.direction === 'mirror' ? 'amber' : 'green'
  const settingsItems: MetaItem[] = [
    { text: directionLabel(job.direction), tone: directionTone },
    { text: `比较：${compareLabel(job.compare)}${compareRiskNote}`, tone: compareRiskNote ? 'amber' : 'slate' },
    // 持续同步与定时互斥（v0.72.59）：持续开着时各处都不再
    // 报定时，免得编辑器藏了、列表/详情/面板还写着定时。
    job.continuous ? { text: '持续同步开（定时不生效）', tone: 'cyan' } : { text: `定时：${scheduleLabel(job.schedule)}`, tone: 'blue' },
    { text: `执行：${runOnLabel(job, agents)}`, tone: 'indigo' },
    job.deleteEnabled == null
      ? { text: '删除：跟随全局', tone: 'gray' as MetaTone }
      : job.deleteEnabled
        ? { text: '删除：本任务允许', tone: 'amber' }
        : { text: '删除：本任务不删', tone: 'green' },
    { text: `排除规则 ${(job.exclude ?? []).length} 条`, tone: 'gray' },
    ...(job.noSpool ? [{ text: '不落盘流式传输', tone: 'purple' as MetaTone }] : []),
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
        <span className={`run-phase-badge${unavailable || phase === 'failed' || phase === 'interrupted' ? ' bad' : phase === 'waiting-confirm' || (progress.paused && progress.running) ? ' warn' : ''}`}>
          {!unavailable && progress.running && <span className={`run-live-dot${progress.paused ? ' paused' : ''}`} />}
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
              <div className={`run-bar${indeterminate ? ' indeterminate' : ''}${indeterminate && progress.paused ? ' paused' : ''}`}>
                <div className="run-bar-fill" style={indeterminate ? undefined : { width: `${percent}%` }} />
              </div>
              <div className="run-bar-sub">
                {showBar
                  ? `文件 ${cumDone}/${cumTotal}${priorSucceeded > 0 ? `（含之前已完成 ${priorSucceeded}）` : ''}${totalBytes > 0 ? ` · 已传 ${formatSize(bytesDone)} / 共 ${formatSize(totalBytes)}` : ''}`
                  : phase === 'comparing' ? '正在比对两边差异…' : '正在扫描文件夹…'}
              </div>
            </div>
          )}
          {(sparkPoints || (hasSplit && progress.running)) && (
            <div className="run-speed">
              <div className="run-speed-head">
                <span className="run-stat-label">最近速度（约 3 分钟）</span>
                <span className="run-stat-sub">
                  {hasSplit
                    ? progress.running
                      ? `下载 ${formatSpeed(downBps)} · 上传 ${formatSpeed(upBps)} · 积压 ${formatSize(backlog)}${bottleneck ? ` · ${bottleneck}` : ''}`
                      : // 已结束：实时速率/积压已清零，显示本段累计，不留假的 0 速率行。
                        `本段累计下载 ${formatSize(progress.downloadBytes ?? 0)} · 上传 ${formatSize(progress.uploadBytes ?? 0)}`
                    : `当前 ${formatSpeed(samples[samples.length - 1].bps)} · 峰值 ${formatSpeed(peakBps)}`}
                </span>
              </div>
              <svg className="run-spark" viewBox="0 0 100 36" preserveAspectRatio="none" aria-hidden="true">
                {hasSplit ? (
                  <>
                    <polyline className="spark-down" points={downPoints} fill="none" strokeWidth="1.6" vectorEffect="non-scaling-stroke" />
                    <polyline className="spark-up" points={upPoints} fill="none" strokeWidth="1.6" vectorEffect="non-scaling-stroke" />
                  </>
                ) : (
                  <polyline points={sparkPoints} fill="none" strokeWidth="1.6" vectorEffect="non-scaling-stroke" />
                )}
              </svg>
              {hasSplit && (
                <div className="run-stat-sub">
                  <span className="spark-legend spark-legend-down">下载（源端）</span>
                  <span className="spark-legend spark-legend-up">上传（目标端）</span>
                </div>
              )}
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
                  <span className="muted">{friendlyErrorOrNull(f.error) ?? '这一项失败了，原因没能翻译成人话，详情见任务日志。'}</span>
                </div>
              ))}
              {Math.max(progress.failed ?? 0, progress.failedItems!.length) > 50 && <div className="muted">…还有 {Math.max(progress.failed ?? 0, progress.failedItems!.length) - 50} 项，见日志。</div>}
            </div>
          )}
        </div>
      )}
      {view === 'overview' && progress.lastError && (
        <p className="run-last-error">
          最近错误：{friendlyErrorOrNull(progress.lastError) ?? '上次运行失败了，原因没能翻译成人话，详情见任务日志。'}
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
            {/* 批4 日志截断明示：默认只显最近 200 条并说清省略
                了多少，可展开全部（导出日志一直是全量）。 */}
            {!showAllLog && filteredLog.length > 200 && (
              <div className="muted" style={{ marginBottom: 6 }}>
                只显示最近 200 条，省略了更早的 {filteredLog.length - 200} 条。
                <button type="button" className="btn btn-sm" style={{ marginLeft: 8 }} onClick={() => setShowAllLog(true)}>
                  显示全部 {filteredLog.length} 条
                </button>
              </div>
            )}
            {(showAllLog ? filteredLog : filteredLog.slice(-200)).map((e, i) => (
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
export function RunError({ error, onRetry, retryBusy }: { error: string; onRetry?: () => void; retryBusy?: boolean }) {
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
    // 翻译不成人话的原因不原样上屏（内部前缀/英文黑话）：
    // 原文在「查看原始错误」里，行内只说清哪一步失败。
    return '原因没能翻译成人话，点「查看原始错误」看详情。'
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
