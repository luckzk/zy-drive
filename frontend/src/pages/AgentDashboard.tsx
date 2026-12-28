// SPDX-License-Identifier: MIT
// Agent Dashboard: left column is the persistent Agent list,
// right column is the selected Agent — health hero, four
// metric cards, then tabs (jobs / speed / update / system)
// holding every operation. Everything shown comes from the
// Agent API; an
// unreachable Agent shows its offline reason, never stale
// data dressed as live. Notifications go through the
// top-right Toast (onToast), errors inside a card stay there.
import { useCallback, useEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react'
import type { AgentCard, AgentGitHubCheck, AgentSpeedTestResult, JobResponse, SystemInfo } from '../api/client'
import { api, friendlyError } from '../api/client'
import { IconAgentServer } from '../components/icons'
import { formatSize, formatTime } from '../lib/format'
import { FRONTEND_VERSION } from '../version'

function formatUptime(secs: number): string {
  if (secs < 60) return `${secs} 秒`
  if (secs < 3600) return `${Math.floor(secs / 60)} 分钟`
  if (secs < 86400) return `${Math.floor(secs / 3600)} 小时 ${Math.floor((secs % 3600) / 60)} 分`
  return `${Math.floor(secs / 86400)} 天 ${Math.floor((secs % 86400) / 3600)} 小时`
}

function compareVersion(a: string, b: string): number {
  const pa = a.split('.').map((x) => parseInt(x, 10) || 0)
  const pb = b.split('.').map((x) => parseInt(x, 10) || 0)
  for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
    if ((pa[i] ?? 0) !== (pb[i] ?? 0)) return (pa[i] ?? 0) - (pb[i] ?? 0)
  }
  return 0
}

export default function AgentDashboardPage({
  onToast,
  onManageAgents,
}: {
  onToast: (message: string, tone?: 'ok' | 'error') => void
  // 跳设置 → Agent 节增删改（Dashboard 只管运行态）。
  onManageAgents: () => void
}) {
  const [cards, setCards] = useState<AgentCard[]>([])
  const [loading, setLoading] = useState(true)
  const [selectedId, setSelectedId] = useState<string | null>(null)
  // Detail state is tagged with the Agent it belongs to.
  // Switching Agents used to keep showing the previous
  // machine's metrics/jobs until the new fetch landed (and a
  // slow fetch for the old Agent could overwrite the new one's
  // data); first entry flashed 还没有任务 before jobs arrived.
  // Now: data only renders for its own Agent, everything else
  // reads as loading.
  const [detail, setDetail] = useState<{
    forId: string
    system: SystemInfo | null
    systemError: string
    jobs: JobResponse[]
    jobsError: string
    loaded: boolean
  } | null>(null)
  // 结果与 busy 都按台标记：切台后别台的测速/检查/更新不能
  // 串到当前台呈现，异步完成也只作用于发起台。busy 用 id
  // 集合——A 在跑时切到 B，B 不显示忙、也能自己发起；切回
  // A 仍如实显示 A 在忙。
  const [speed, setSpeed] = useState<{ forId: string; result: AgentSpeedTestResult } | null>(null)
  const [speedBusyIds, setSpeedBusyIds] = useState<ReadonlySet<string>>(new Set())
  const [updatePath, setUpdatePath] = useState('')
  const [updateVersion, setUpdateVersion] = useState('')
  const [updateBusyIds, setUpdateBusyIds] = useState<ReadonlySet<string>>(new Set())
  const [ghCheck, setGhCheck] = useState<{ forId: string; check: AgentGitHubCheck } | null>(null)
  const [ghBusyIds, setGhBusyIds] = useState<ReadonlySet<string>>(new Set())
  const [confirmDeleteJob, setConfirmDeleteJob] = useState<string | null>(null)
  // 低频操作收进页签：任务 / 测速 / 更新 / 系统。
  const [tab, setTab] = useState<'jobs' | 'speed' | 'update' | 'system'>('jobs')
  const selectedRef = useRef<string | null>(null)
  selectedRef.current = selectedId

  const loadCards = useCallback(async () => {
    try {
      const list = await api.agentDashboardCards()
      setCards(list)
      if (!selectedRef.current && list.length > 0) {
        const firstOnline = list.find((c) => c.online) ?? list[0]
        setSelectedId(firstOnline.agent!.id)
      }
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setLoading(false)
    }
  }, [onToast])

  const loadDetail = useCallback(async (id: string) => {
    // Merge into the tagged slot; a result for an Agent the
    // user has since switched away from is dropped, never
    // dressed up as the selected machine's data.
    const merge = (patch: Partial<NonNullable<typeof detail>>) =>
      setDetail((prev) =>
        prev && prev.forId === id
          ? { ...prev, ...patch }
          : prev && prev.forId !== id
            ? prev
            : { forId: id, system: null, systemError: '', jobs: [], jobsError: '', loaded: false, ...patch },
      )
    try {
      merge({ system: await api.agentSystem(id), systemError: '' })
    } catch (e) {
      merge({ system: null, systemError: friendlyError(e) })
    }
    try {
      merge({ jobs: await api.agentJobs(id), jobsError: '', loaded: true })
    } catch (e) {
      merge({ jobs: [], jobsError: friendlyError(e), loaded: true })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  useEffect(() => {
    void loadCards()
    const t = setInterval(() => void loadCards(), 15000)
    return () => clearInterval(t)
  }, [loadCards])

  useEffect(() => {
    if (!selectedId) return
    // speed/ghCheck 带 forId 标记、只渲染当前台的，切台不用
    // 清（切回来还在）；busy 按台派生，切台自动不串。
    setConfirmDeleteJob(null)
    // Clear the previous Agent's detail up front: the panel
    // shows loading for THIS machine, not the last one's data.
    setDetail({ forId: selectedId, system: null, systemError: '', jobs: [], jobsError: '', loaded: false })
    void loadDetail(selectedId)
    const t = setInterval(() => void loadDetail(selectedId), 10000)
    return () => clearInterval(t)
  }, [selectedId, loadDetail])

  const selected = cards.find((c) => c.agent!.id === selectedId) ?? null
  const mine = detail && detail.forId === selectedId ? detail : null
  const system = mine?.system ?? null
  const systemError = mine?.systemError ?? ''
  const jobs = mine?.jobs ?? []
  const jobsError = mine?.jobsError ?? ''
  const jobsLoaded = mine?.loaded ?? false
  const speedBusy = !!selectedId && speedBusyIds.has(selectedId)
  const ghBusy = !!selectedId && ghBusyIds.has(selectedId)
  const updateBusy = !!selectedId && updateBusyIds.has(selectedId)
  const speedResult = speed && speed.forId === selectedId ? speed.result : null
  const ghResult = ghCheck && ghCheck.forId === selectedId ? ghCheck.check : null
  const markBusy = (
    setter: Dispatch<SetStateAction<ReadonlySet<string>>>,
    id: string,
    on: boolean,
  ) =>
    setter((prev) => {
      const next = new Set(prev)
      if (on) next.add(id)
      else next.delete(id)
      return next
    })

  const jobAction = async (jobID: string, action: 'run' | 'stop' | 'delete', name: string) => {
    if (!selectedId) return
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    try {
      if (action === 'run') await api.agentJobRun(forId, jobID)
      if (action === 'stop') await api.agentJobStop(forId, jobID)
      if (action === 'delete') await api.agentJobDelete(forId, jobID)
      onToast(
        action === 'run'
          ? `任务「${name}」已在「${forName}」上启动`
          : action === 'stop'
            ? `任务「${name}」已在「${forName}」上停止`
            : `任务「${name}」已从「${forName}」删除`,
      )
      if (selectedRef.current === forId) setConfirmDeleteJob(null)
      await loadDetail(forId)
      await loadCards()
    } catch (e) {
      onToast(`「${forName}」上任务「${name}」操作失败：${friendlyError(e)}`, 'error')
    }
  }

  const runSpeedTest = async () => {
    if (!selectedId || speedBusy) return
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    markBusy(setSpeedBusyIds, forId, true)
    try {
      const r = await api.agentSpeedTest(forId)
      setSpeed({ forId, result: r })
    } catch (e) {
      onToast(`「${forName}」测速失败：${friendlyError(e)}`, 'error')
    } finally {
      markBusy(setSpeedBusyIds, forId, false)
    }
  }

  const pickBinary = async () => {
    const forId = selectedId
    try {
      const paths = await api.pickFiles()
      // 选文件期间切了台：路径是给发起台选的，别填到别台。
      if (paths.length > 0 && selectedRef.current === forId) setUpdatePath(paths[0])
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const doUpdate = async () => {
    if (!selectedId || updateBusy) return
    if (!updatePath.trim() || !updateVersion.trim()) {
      onToast('先选新版 Agent 二进制文件，并填它的版本号', 'error')
      return
    }
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    markBusy(setUpdateBusyIds, forId, true)
    try {
      const resp = await api.agentUpdate(forId, updatePath.trim(), updateVersion.trim())
      onToast(`「${forName}」：${resp.message}`)
      // 切换是进程 exec，几秒后版本才变；延迟刷新两轮。
      setTimeout(() => void loadCards(), 3000)
      setTimeout(() => {
        void loadCards()
        void loadDetail(forId)
      }, 8000)
    } catch (e) {
      onToast(`「${forName}」更新失败：${friendlyError(e)}`, 'error')
    } finally {
      markBusy(setUpdateBusyIds, forId, false)
    }
  }

  const checkGitHub = async () => {
    if (!selectedId || ghBusy) return
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    markBusy(setGhBusyIds, forId, true)
    try {
      const r = await api.agentCheckGitHubUpdate(forId)
      setGhCheck({ forId, check: r })
      onToast(
        r.hasUpdate
          ? `「${forName}」：GitHub 最新版 ${r.latestVersion}，可更新`
          : `「${forName}」已是 GitHub 最新版 ${r.latestVersion}`,
      )
    } catch (e) {
      // 只清发起台自己的检查结果，别抹别台的。
      setGhCheck((prev) => (prev?.forId === forId ? null : prev))
      onToast(`「${forName}」检查 GitHub 更新失败：${friendlyError(e)}`, 'error')
    } finally {
      markBusy(setGhBusyIds, forId, false)
    }
  }

  const updateFromGitHub = async () => {
    if (!selectedId || updateBusy) return
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    markBusy(setUpdateBusyIds, forId, true)
    try {
      const resp = await api.agentUpdateFromGitHub(forId)
      onToast(`「${forName}」：${resp.message}`)
      // 更新完成只清发起台的检查结果，别抹别台的 ghCheck。
      setGhCheck((prev) => (prev?.forId === forId ? null : prev))
      setTimeout(() => void loadCards(), 3000)
      setTimeout(() => {
        void loadCards()
        void loadDetail(forId)
      }, 8000)
    } catch (e) {
      onToast(`「${forName}」从 GitHub 更新失败：${friendlyError(e)}`, 'error')
    } finally {
      markBusy(setUpdateBusyIds, forId, false)
    }
  }

  const doRollback = async () => {
    if (!selectedId || updateBusy) return
    const forId = selectedId
    const forName = selected?.agent?.name ?? 'Agent'
    markBusy(setUpdateBusyIds, forId, true)
    try {
      const resp = await api.agentRollback(forId)
      onToast(`「${forName}」：${resp.message}`)
      setTimeout(() => void loadCards(), 3000)
      setTimeout(() => {
        void loadCards()
        void loadDetail(forId)
      }, 8000)
    } catch (e) {
      onToast(`「${forName}」回滚失败：${friendlyError(e)}`, 'error')
    } finally {
      markBusy(setUpdateBusyIds, forId, false)
    }
  }

  const sortedJobs = [...jobs].sort((a, b) => Number(b.running) - Number(a.running))
  const selectedOutdated =
    !!selected?.online && !!selected.version && compareVersion(selected.version, FRONTEND_VERSION) < 0
  const diskPct =
    system?.diskKnown && system.diskTotalBytes > 0
      ? Math.min(100, Math.max(0, (system.diskFreeBytes / system.diskTotalBytes) * 100))
      : null
  const memPct =
    system?.memKnown && system.memTotalBytes > 0
      ? Math.min(100, Math.max(0, (system.memUsedBytes / system.memTotalBytes) * 100))
      : null
  const totalRunning = cards.reduce((n, c) => n + (c.jobsKnown ? c.runningCount : 0), 0)

  return (
    <div className="agent-dash">
      <div className="agent-dash-head">
        <div>
          <h1>Agent 管理</h1>
          <div className="agent-dash-head-sub">
            桌面版本 {FRONTEND_VERSION}
            {cards.length > 0 && ` · ${cards.length} 台 Agent · ${totalRunning} 个任务运行中`}
          </div>
        </div>
        <span style={{ flex: 1 }} />
        <button className="btn-primary agent-dash-action-btn" onClick={onManageAgents}>
          + 添加 Agent
        </button>
      </div>

      {loading && cards.length === 0 && <p className="muted">正在探测 Agent…</p>}
      {!loading && cards.length === 0 && (
        <section className="settings-card">
          <p>还没有 Agent。先在设置里添加一个（地址 + 令牌），再回来这里管理它。</p>
          <button className="btn-primary" onClick={onManageAgents}>
            去添加 Agent
          </button>
        </section>
      )}

      {cards.length > 0 && (
      <div className="agent-dash-layout">
      {/* 左列：常驻 Agent 列表，状态/版本/延迟/运行任务一眼可见。 */}
      <aside className="agent-dash-list">
        {cards.map((card) => {
          const outdated = card.online && card.version && compareVersion(card.version, FRONTEND_VERSION) < 0
          const isSel = card.agent!.id === selectedId
          const dot = !card.online ? 'off' : card.error ? 'warn' : 'on'
          return (
            <section
              key={card.agent!.id}
              className={`agent-dash-item${isSel ? ' selected' : ''}`}
              onClick={() => setSelectedId(card.agent!.id)}
            >
              <div className="agent-dash-item-top">
                <span className={`agent-dash-dot ${dot}`} />
                <span className="agent-dash-item-name">{card.agent!.name}</span>
                {card.agent!.default && <span className="agent-dash-tag">默认</span>}
                <span style={{ flex: 1 }} />
                {outdated && <span className="agent-dash-tag warn">可更新</span>}
              </div>
              <div className="agent-dash-item-addr">{card.agent!.address}</div>
              {card.online ? (
                <div className="agent-dash-item-meta">
                  v{card.version || '未知'} · {card.latencyMs} ms
                  {card.jobsKnown && ` · 运行中 ${card.runningCount}`}
                </div>
              ) : (
                <div className="agent-dash-item-meta bad">离线</div>
              )}
              {card.error && <div className={`agent-dash-item-error ${card.online ? 'warn' : 'bad'}`}>{card.error}</div>}
            </section>
          )
        })}
        <button className="btn agent-dash-manage-btn" onClick={onManageAgents}>
          管理连接与令牌
        </button>
      </aside>

      <div className="agent-dash-main">
      {selected && (
        <>
          {/* 健康总览：名称+在线徽标、地址/系统/运行时长，右侧只放真支持的次级操作。 */}
          <section className="agent-dash-hero">
            <div className="agent-dash-hero-id">
              <IconAgentServer size={40} />
              <div className="agent-dash-hero-names">
                <div className="agent-dash-hero-name">
                  {selected.agent!.name}
                  {selected.agent!.default && <span className="agent-dash-tag">默认</span>}
                  <span
                    className={`agent-dash-status ${!selected.online ? 'off' : selected.error ? 'warn' : 'on'}`}
                  >
                    <span className={`agent-dash-dot ${!selected.online ? 'off' : selected.error ? 'warn' : 'on'}`} />
                    {!selected.online ? '离线' : selected.error ? '在线 · 有异常' : '在线'}
                  </span>
                  {selectedOutdated && <span className="agent-dash-tag warn">可更新</span>}
                </div>
                <div className="agent-dash-hero-addr">
                  {selected.agent!.address}
                  {system && ` · ${system.os}/${system.arch} · 已运行 ${formatUptime(system.uptimeSecs)}`}
                  {selected.online && ` · v${selected.version || system?.agentVersion || '未知'} · ${selected.latencyMs} ms`}
                </div>
              </div>
              <span style={{ flex: 1 }} />
              <button
                className="btn agent-dash-action-btn"
                onClick={() => {
                  void loadCards()
                  if (selectedId) void loadDetail(selectedId)
                }}
              >
                重新测连接
              </button>
            </div>
            {selected.error && (
              <div className={`agent-dash-banner ${selected.online ? 'warn' : 'bad'}`}>{selected.error}</div>
            )}
            {selected.online && systemError && <div className="agent-dash-banner bad">{systemError}</div>}
            {selected.online && !system && !systemError && <p className="muted agent-dash-loading">正在读取系统信息…</p>}
          </section>

          {/* 四指标：运行中任务 / 磁盘剩余 / CPU / 内存。CPU 接口只报核数，不编使用率。 */}
          <div className="agent-dash-metrics">
            <div className="agent-dash-metric">
              <div className="agent-dash-metric-label">运行中任务</div>
              <div className="agent-dash-metric-value">
                {system ? system.runningCount : selected.jobsKnown ? selected.runningCount : '—'}
                {system && <span className="agent-dash-metric-unit">/ 共 {system.jobCount}</span>}
              </div>
            </div>
            <div className="agent-dash-metric">
              <div className="agent-dash-metric-label">磁盘剩余</div>
              <div className="agent-dash-metric-value">
                {system?.diskKnown ? formatSize(system.diskFreeBytes) : '—'}
              </div>
              {diskPct !== null && (
                <div className="agent-dash-diskbar" title={`共 ${formatSize(system!.diskTotalBytes)}`}>
                  <span style={{ width: `${diskPct}%` }} className={diskPct < 10 ? 'low' : undefined} />
                </div>
              )}
            </div>
            <div className="agent-dash-metric">
              <div className="agent-dash-metric-label">CPU</div>
              <div className="agent-dash-metric-value">
                {system ? (
                  <>
                    {system.cpuCores}
                    <span className="agent-dash-metric-unit">核</span>
                  </>
                ) : (
                  '—'
                )}
              </div>
            </div>
            <div className="agent-dash-metric">
              <div className="agent-dash-metric-label">内存</div>
              <div className="agent-dash-metric-value version">
                {system?.memKnown
                  ? `${formatSize(system.memUsedBytes)} / ${formatSize(system.memTotalBytes)}`
                  : '—'}
              </div>
              {memPct !== null && (
                <div className="agent-dash-diskbar">
                  <span style={{ width: `${memPct}%` }} className={memPct > 90 ? 'low' : undefined} />
                </div>
              )}
            </div>
          </div>

          {/* 页签收纳全部功能：任务 / 测速 / 更新 / 系统。 */}
          <section className="agent-dash-panel">
            <div className="agent-dash-tabs" role="tablist">
              {(
                [
                  ['jobs', '任务'],
                  ['speed', '测速'],
                  ['update', '更新'],
                  ['system', '系统'],
                ] as const
              ).map(([key, label]) => (
                <button
                  key={key}
                  role="tab"
                  aria-selected={tab === key}
                  className={`agent-dash-tab${tab === key ? ' active' : ''}`}
                  onClick={() => setTab(key)}
                >
                  {label}
                  {key === 'jobs' && jobs.length > 0 && <span className="agent-dash-tag">{jobs.length}</span>}
                  {key === 'update' && selectedOutdated && <span className="agent-dash-tag warn">有新版</span>}
                  {key === 'speed' && speedResult?.internet && (
                    <span className="agent-dash-tag">{speedResult.internet.mbps.toFixed(1)} Mbps</span>
                  )}
                </button>
              ))}
            </div>
            {tab === 'jobs' && (
              <>
                {jobsError && <div className="agent-dash-banner bad">{jobsError}</div>}
                {!jobsError && !jobsLoaded && <p className="muted">正在读取这台 Agent 的任务…</p>}
                {!jobsError && jobsLoaded && jobs.length === 0 && (
                  <p className="muted">这台 Agent 上还没有任务，去同步任务页推送一个。</p>
                )}
            {sortedJobs.map((jr) => (
              <div key={jr.job.id} className={`agent-dash-job${jr.running ? ' running' : ''}`}>
                <div className="agent-dash-job-main">
                  <div className="agent-dash-job-name">
                    {jr.job.name || '未命名同步任务'}
                    <span
                      className={`agent-dash-badge ${
                        jr.running ? 'running' : jr.lastRunAt ? (jr.lastRunOk ? 'ok' : 'bad') : 'never'
                      }`}
                    >
                      {jr.running ? (
                        <>
                          <span className="agent-dash-pulse" />
                          运行中
                        </>
                      ) : jr.lastRunAt ? (
                        jr.lastRunOk ? (
                          '上次成功'
                        ) : (
                          '上次失败'
                        )
                      ) : (
                        '还没跑过'
                      )}
                    </span>
                  </div>
                  <div className="agent-dash-job-meta">
                    上次运行 {formatTime(jr.lastRunAt)} · 下次 {jr.nextRunAt ? formatTime(jr.nextRunAt) : '手动'}
                    {jr.job.noSpool ? ' · 不落盘' : ''}
                  </div>
                </div>
                <div className="agent-dash-job-actions">
                  {jr.running ? (
                    <button className="btn btn-sm" onClick={() => void jobAction(jr.job.id, 'stop', jr.job.name)}>
                      停止
                    </button>
                  ) : (
                    <button className="btn btn-sm" onClick={() => void jobAction(jr.job.id, 'run', jr.job.name)}>
                      立即运行
                    </button>
                  )}
                  {confirmDeleteJob === jr.job.id ? (
                    <>
                      <span className="agent-dash-confirm">确认删除？</span>
                      <button className="btn btn-sm btn-danger" onClick={() => void jobAction(jr.job.id, 'delete', jr.job.name)}>
                        确认
                      </button>
                      <button className="btn btn-sm" onClick={() => setConfirmDeleteJob(null)}>
                        取消
                      </button>
                    </>
                  ) : (
                    <button className="btn btn-sm agent-dash-delete" onClick={() => setConfirmDeleteJob(jr.job.id)}>
                      删除
                    </button>
                  )}
                </div>
              </div>
            ))}
              </>
            )}
            {tab === 'speed' && (
              <>
                  <p className="agent-dash-desc">
                    桌面 ↔ Agent 上下行各 50MB，加上 Agent 自己的公网下行（决定同步速度的是后者）。
                  </p>
                  <button
                    className="btn-primary agent-dash-action-btn"
                    disabled={!selected.online || speedBusy}
                    onClick={() => void runSpeedTest()}
                  >
                    {speedBusy ? '测速中…' : '开始测速'}
                  </button>
                  {speedResult && (
                    <div className="agent-dash-speed-grid">
                      <div className="agent-dash-speed">
                        <div className="agent-dash-metric-label">延迟</div>
                        <div className="agent-dash-speed-value">
                          {speedResult.latencyMs}
                          <span className="agent-dash-metric-unit">ms</span>
                        </div>
                      </div>
                      <div className="agent-dash-speed">
                        <div className="agent-dash-metric-label">下行 Agent → 桌面</div>
                        <div className="agent-dash-speed-value">
                          {speedResult.download ? (
                            <>
                              {speedResult.download.mbps.toFixed(1)}
                              <span className="agent-dash-metric-unit">Mbps</span>
                            </>
                          ) : (
                            <span className="agent-dash-speed-fail">失败：{speedResult.downloadError}</span>
                          )}
                        </div>
                      </div>
                      <div className="agent-dash-speed">
                        <div className="agent-dash-metric-label">上行 桌面 → Agent</div>
                        <div className="agent-dash-speed-value">
                          {speedResult.upload ? (
                            <>
                              {speedResult.upload.mbps.toFixed(1)}
                              <span className="agent-dash-metric-unit">Mbps</span>
                            </>
                          ) : (
                            <span className="agent-dash-speed-fail">失败：{speedResult.uploadError}</span>
                          )}
                        </div>
                      </div>
                      <div className="agent-dash-speed hero">
                        <div className="agent-dash-metric-label">Agent 公网下行</div>
                        <div className="agent-dash-speed-value">
                          {speedResult.internet ? (
                            <>
                              {speedResult.internet.mbps.toFixed(1)}
                              <span className="agent-dash-metric-unit">Mbps</span>
                            </>
                          ) : (
                            <span className="agent-dash-speed-fail">失败：{speedResult.internetError}</span>
                          )}
                        </div>
                        {speedResult.internet?.source && <div className="muted">源 {speedResult.internet.source}</div>}
                      </div>
                    </div>
                  )}
              </>
            )}
            {tab === 'update' && (
              <>
                <div className="agent-dash-kv">
                  <span>当前版本</span>
                  <div>
                    {selected.version || system?.agentVersion || '未知'}
                    {selectedOutdated && <span className="agent-dash-tag warn">可更新</span>}
                  </div>
                  <span>桌面版本</span>
                  <div>{FRONTEND_VERSION}</div>
                  <span>可回滚到</span>
                  <div>{system?.rollbackVersion || '无'}</div>
                </div>
                  <p className="agent-dash-desc">
                    从 GitHub Release 下载对应架构的 Agent（SHA256 校验后切换），或手动上传二进制。Agent 校验架构与版本号后自动切换（有任务运行时会拒绝）。旧版保留，可回滚。
                  </p>
                  <div className="agent-dash-update-row">
                    <button className="btn agent-dash-action-btn" disabled={!selected.online || ghBusy} onClick={() => void checkGitHub()}>
                      {ghBusy ? '检查中…' : '检查 GitHub 最新版'}
                    </button>
                    {ghResult && (
                      <span className="muted">
                        GitHub 最新版 {ghResult.latestVersion}
                        {ghResult.hasUpdate ? '，可更新' : '，已是最新'}
                      </span>
                    )}
                    {ghResult?.hasUpdate && (
                      <button className="btn-primary agent-dash-action-btn" disabled={!selected.online || updateBusy} onClick={() => void updateFromGitHub()}>
                        {updateBusy ? '下载更新中…' : `从 GitHub 更新到 ${ghResult.latestVersion}`}
                      </button>
                    )}
                  </div>
                  <div className="agent-dash-update-row">
                    <input
                      className="input"
                      style={{ flex: '2 1 240px' }}
                      placeholder="新版 zy-drive-agent 二进制路径"
                      value={updatePath}
                      onChange={(e) => setUpdatePath(e.target.value)}
                    />
                    <button className="btn agent-dash-action-btn" onClick={() => void pickBinary()}>
                      选择文件
                    </button>
                    <input
                      className="input"
                      style={{ flex: '0 1 130px' }}
                      placeholder="版本号 x.y.z"
                      value={updateVersion}
                      onChange={(e) => setUpdateVersion(e.target.value)}
                    />
                    <button
                      className="btn-primary agent-dash-action-btn"
                      disabled={!selected.online || updateBusy}
                      onClick={() => void doUpdate()}
                    >
                      {updateBusy ? '更新中…' : '上传并更新'}
                    </button>
                    {system?.rollbackVersion && (
                      <button className="btn agent-dash-action-btn" disabled={!selected.online || updateBusy} onClick={() => void doRollback()}>
                        回滚到 {system.rollbackVersion}
                      </button>
                    )}
                  </div>
              </>
            )}
            {tab === 'system' && (
              <>
                {selected.online && system ? (
                  <div className="agent-dash-kv">
                    <span>主机名</span>
                    <div>{system.hostname || '未知'}</div>
                    <span>系统</span>
                    <div>
                      {system.os}/{system.arch}
                    </div>
                    <span>地址</span>
                    <div>{selected.agent!.address}</div>
                    <span>版本</span>
                    <div>
                      {selected.version || system.agentVersion || '未知'}
                      {selectedOutdated && <span className="agent-dash-tag warn">可更新</span>}
                    </div>
                    <span>延迟</span>
                    <div>{selected.latencyMs} ms</div>
                    <span>已运行</span>
                    <div>{formatUptime(system.uptimeSecs)}</div>
                    <span>CPU</span>
                    <div>{system.cpuCores} 核</div>
                    <span>内存</span>
                    <div>
                      {system.memKnown
                        ? `${formatSize(system.memUsedBytes)} / ${formatSize(system.memTotalBytes)}`
                        : '未知'}
                    </div>
                    <span>磁盘剩余</span>
                    <div>
                      {system.diskKnown
                        ? `${formatSize(system.diskFreeBytes)} / 共 ${formatSize(system.diskTotalBytes)}`
                        : '未知'}
                    </div>
                    <span>落盘缓存 spool</span>
                    <div>{formatSize(system.spoolBytes)}</div>
                    <span>任务</span>
                    <div>
                      运行中 {system.runningCount} / 共 {system.jobCount}
                    </div>
                    {system.rollbackVersion && (
                      <>
                        <span>可回滚到</span>
                        <div>{system.rollbackVersion}</div>
                      </>
                    )}
                    <span>连接验证</span>
                    <div>{selected.error ? selected.error : '已通过'}</div>
                  </div>
                ) : (
                  <p className="muted">
                    {selected.online ? systemError || '正在读取系统信息…' : selected.error || 'Agent 离线，系统信息不可用。'}
                  </p>
                )}
              </>
            )}
          </section>
        </>
      )}
      </div>
      </div>
      )}
    </div>
  )
}
