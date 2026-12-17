// SPDX-License-Identifier: MIT
// Agent Dashboard (v0.72.70): one page to manage every Agent —
// live status cards, host snapshot, the jobs stored on the
// Agent (run/stop/delete), speed tests (desktop↔Agent up/down
// + the Agent's own public download), and remote update /
// rollback. Everything shown comes from the Agent API; an
// unreachable Agent shows its offline reason, never stale
// data dressed as live. Notifications go through the
// top-right Toast (onToast), errors inside a card stay there.
import { useCallback, useEffect, useRef, useState } from 'react'
import type { AgentCard, AgentSpeedTestResult, JobResponse, SystemInfo } from '../api/client'
import { api, friendlyError } from '../api/client'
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
  const [system, setSystem] = useState<SystemInfo | null>(null)
  const [systemError, setSystemError] = useState('')
  const [jobs, setJobs] = useState<JobResponse[]>([])
  const [jobsError, setJobsError] = useState('')
  const [speed, setSpeed] = useState<AgentSpeedTestResult | null>(null)
  const [speedBusy, setSpeedBusy] = useState(false)
  const [updatePath, setUpdatePath] = useState('')
  const [updateVersion, setUpdateVersion] = useState('')
  const [updateBusy, setUpdateBusy] = useState(false)
  const [confirmDeleteJob, setConfirmDeleteJob] = useState<string | null>(null)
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
    try {
      setSystem(await api.agentSystem(id))
      setSystemError('')
    } catch (e) {
      setSystem(null)
      setSystemError(friendlyError(e))
    }
    try {
      setJobs(await api.agentJobs(id))
      setJobsError('')
    } catch (e) {
      setJobs([])
      setJobsError(friendlyError(e))
    }
  }, [])

  useEffect(() => {
    void loadCards()
    const t = setInterval(() => void loadCards(), 15000)
    return () => clearInterval(t)
  }, [loadCards])

  useEffect(() => {
    if (!selectedId) return
    setSpeed(null)
    setConfirmDeleteJob(null)
    void loadDetail(selectedId)
    const t = setInterval(() => void loadDetail(selectedId), 10000)
    return () => clearInterval(t)
  }, [selectedId, loadDetail])

  const selected = cards.find((c) => c.agent!.id === selectedId) ?? null

  const jobAction = async (jobID: string, action: 'run' | 'stop' | 'delete', name: string) => {
    if (!selectedId) return
    try {
      if (action === 'run') await api.agentJobRun(selectedId, jobID)
      if (action === 'stop') await api.agentJobStop(selectedId, jobID)
      if (action === 'delete') await api.agentJobDelete(selectedId, jobID)
      onToast(
        action === 'run' ? `任务「${name}」已在 Agent 上启动` : action === 'stop' ? `任务「${name}」已停止` : `任务「${name}」已从 Agent 删除`,
      )
      setConfirmDeleteJob(null)
      await loadDetail(selectedId)
      await loadCards()
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const runSpeedTest = async () => {
    if (!selectedId || speedBusy) return
    setSpeedBusy(true)
    try {
      setSpeed(await api.agentSpeedTest(selectedId))
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setSpeedBusy(false)
    }
  }

  const pickBinary = async () => {
    try {
      const paths = await api.pickFiles()
      if (paths.length > 0) setUpdatePath(paths[0])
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
    setUpdateBusy(true)
    try {
      const resp = await api.agentUpdate(selectedId, updatePath.trim(), updateVersion.trim())
      onToast(resp.message)
      // 切换是进程 exec，几秒后版本才变；延迟刷新两轮。
      setTimeout(() => void loadCards(), 3000)
      setTimeout(() => {
        void loadCards()
        if (selectedRef.current) void loadDetail(selectedRef.current)
      }, 8000)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setUpdateBusy(false)
    }
  }

  const doRollback = async () => {
    if (!selectedId || updateBusy) return
    setUpdateBusy(true)
    try {
      const resp = await api.agentRollback(selectedId)
      onToast(resp.message)
      setTimeout(() => void loadCards(), 3000)
      setTimeout(() => {
        void loadCards()
        if (selectedRef.current) void loadDetail(selectedRef.current)
      }, 8000)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setUpdateBusy(false)
    }
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 16 }}>
        <h1 style={{ margin: 0, fontSize: 20 }}>Agent 管理</h1>
        <span className="muted">桌面版本 {FRONTEND_VERSION}</span>
        <span style={{ flex: 1 }} />
        <button className="btn" onClick={() => void loadCards()}>
          刷新
        </button>
        <button className="btn" onClick={onManageAgents}>
          增删 Agent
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

      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(280px, 1fr))', gap: 12, marginBottom: 20 }}>
        {cards.map((card) => {
          const outdated = card.online && card.version && compareVersion(card.version, FRONTEND_VERSION) < 0
          const isSel = card.agent!.id === selectedId
          return (
            <section
              key={card.agent!.id}
              className="settings-card"
              style={{ marginBottom: 0, cursor: 'pointer', outline: isSel ? '2px solid var(--brand)' : undefined }}
              onClick={() => setSelectedId(card.agent!.id)}
            >
              <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                <span
                  style={{
                    width: 9,
                    height: 9,
                    borderRadius: '50%',
                    // 在线但带错误（如令牌不对，health 不需令牌
                    // 所以探活照样绿）用橙点，别装一切正常。
                    background: !card.online ? '#c0392b' : card.error ? '#e67e22' : '#2fbf71',
                    flexShrink: 0,
                  }}
                />
                <strong>{card.agent!.name}</strong>
                {card.agent!.default && <span className="muted">默认</span>}
                <span style={{ flex: 1 }} />
                {outdated && <span style={{ color: '#e67e22' }}>可更新</span>}
              </div>
              <p className="muted" style={{ margin: '6px 0 0', wordBreak: 'break-all' }}>
                {card.agent!.address}
              </p>
              {card.online ? (
                <>
                  <p style={{ margin: '6px 0 0' }}>
                    版本 {card.version || '未知'} · 延迟 {card.latencyMs} ms
                    {card.jobsKnown && ` · 运行中任务 ${card.runningCount}`}
                  </p>
                  {card.error && <p style={{ margin: '6px 0 0', color: '#c0392b' }}>{card.error}</p>}
                </>
              ) : (
                <p style={{ margin: '6px 0 0', color: '#c0392b' }}>{card.error || '离线'}</p>
              )}
            </section>
          )
        })}
      </div>

      {selected && (
        <>
          <section className="settings-card">
            <div className="settings-card-head">
              <div className="settings-card-title">{selected.agent!.name} · 系统</div>
            </div>
            {!selected.online && <p style={{ color: '#c0392b' }}>{selected.error || 'Agent 离线，连上后再看系统信息。'}</p>}
            {selected.online && systemError && <p style={{ color: '#c0392b' }}>{systemError}</p>}
            {selected.online && system && (
              <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(200px, 1fr))', gap: 8 }}>
                <div>主机名：{system.hostname || '未知'}</div>
                <div>
                  系统：{system.os}/{system.arch}
                </div>
                <div>Agent 版本：{system.agentVersion}</div>
                <div>已运行：{formatUptime(system.uptimeSecs)}</div>
                <div>CPU：{system.cpuCores} 核</div>
                <div>
                  内存：
                  {system.memKnown ? `${formatSize(system.memUsedBytes)} / ${formatSize(system.memTotalBytes)}` : '未知'}
                </div>
                <div>
                  磁盘剩余：
                  {system.diskKnown ? `${formatSize(system.diskFreeBytes)} / ${formatSize(system.diskTotalBytes)}` : '未知'}
                </div>
                <div>落盘缓存（spool）：{formatSize(system.spoolBytes)}</div>
                <div>
                  任务：共 {system.jobCount} 个，运行中 {system.runningCount} 个
                </div>
                {system.rollbackVersion && <div>可回滚到：{system.rollbackVersion}</div>}
              </div>
            )}
          </section>

          <section className="settings-card">
            <div className="settings-card-head">
              <div className="settings-card-title">Agent 上的任务</div>
            </div>
            {jobsError && <p style={{ color: '#c0392b' }}>{jobsError}</p>}
            {!jobsError && jobs.length === 0 && <p className="muted">这台 Agent 上还没有任务，去同步任务页推送一个。</p>}
            {jobs.map((jr) => (
              <div
                key={jr.job.id}
                style={{ display: 'flex', alignItems: 'center', gap: 10, padding: '8px 0', borderBottom: '1px solid var(--border)' }}
              >
                <div style={{ flex: 1, minWidth: 0 }}>
                  <div>
                    <strong>{jr.job.name || '未命名同步任务'}</strong>{' '}
                    <span className="muted">
                      {jr.running ? '运行中' : jr.lastRunAt ? (jr.lastRunOk ? '上次成功' : '上次失败') : '还没跑过'}
                    </span>
                  </div>
                  <div className="muted">
                    上次运行 {formatTime(jr.lastRunAt)} · 下次 {jr.nextRunAt ? formatTime(jr.nextRunAt) : '手动'}
                    {jr.job.noSpool ? ' · 不落盘' : ''}
                  </div>
                </div>
                {jr.running ? (
                  <button className="btn" onClick={() => void jobAction(jr.job.id, 'stop', jr.job.name)}>
                    停止
                  </button>
                ) : (
                  <button className="btn" onClick={() => void jobAction(jr.job.id, 'run', jr.job.name)}>
                    立即运行
                  </button>
                )}
                {confirmDeleteJob === jr.job.id ? (
                  <>
                    <span style={{ color: '#c0392b' }}>确认删除？</span>
                    <button className="btn" onClick={() => void jobAction(jr.job.id, 'delete', jr.job.name)}>
                      确认
                    </button>
                    <button className="btn" onClick={() => setConfirmDeleteJob(null)}>
                      取消
                    </button>
                  </>
                ) : (
                  <button className="btn" onClick={() => setConfirmDeleteJob(jr.job.id)}>
                    删除
                  </button>
                )}
              </div>
            ))}
          </section>

          <section className="settings-card">
            <div className="settings-card-head">
              <div className="settings-card-title">测速</div>
              <p className="settings-card-desc">
                桌面 ↔ Agent 上下行各 50MB，加上 Agent 自己的公网下行（决定同步速度的是后者）。
              </p>
            </div>
            <button className="btn-primary" disabled={!selected.online || speedBusy} onClick={() => void runSpeedTest()}>
              {speedBusy ? '测速中…' : '开始测速'}
            </button>
            {speed && (
              <div style={{ marginTop: 12, display: 'grid', gap: 6 }}>
                <div>延迟：{speed.latencyMs} ms</div>
                <div>
                  下行（Agent → 桌面）：
                  {speed.download ? `${speed.download.mbps.toFixed(1)} Mbps` : `失败：${speed.downloadError}`}
                </div>
                <div>
                  上行（桌面 → Agent）：
                  {speed.upload ? `${speed.upload.mbps.toFixed(1)} Mbps` : `失败：${speed.uploadError}`}
                </div>
                <div>
                  Agent 公网下行：
                  {speed.internet
                    ? `${speed.internet.mbps.toFixed(1)} Mbps（源 ${speed.internet.source || '测速源'}）`
                    : `失败：${speed.internetError}`}
                </div>
              </div>
            )}
          </section>

          <section className="settings-card">
            <div className="settings-card-head">
              <div className="settings-card-title">更新 Agent</div>
              <p className="settings-card-desc">
                上传新版 Agent 二进制，Agent 校验架构与版本号后自动切换（有任务运行时会拒绝）。旧版保留，可回滚。
              </p>
            </div>
            <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}>
              <input
                className="input"
                style={{ flex: '2 1 280px' }}
                placeholder="新版 zy-drive-agent 二进制路径"
                value={updatePath}
                onChange={(e) => setUpdatePath(e.target.value)}
              />
              <button className="btn" onClick={() => void pickBinary()}>
                选择文件
              </button>
              <input
                className="input"
                style={{ flex: '0 1 140px' }}
                placeholder="版本号 x.y.z"
                value={updateVersion}
                onChange={(e) => setUpdateVersion(e.target.value)}
              />
              <button className="btn-primary" disabled={!selected.online || updateBusy} onClick={() => void doUpdate()}>
                {updateBusy ? '更新中…' : '上传并更新'}
              </button>
              {system?.rollbackVersion && (
                <button className="btn" disabled={!selected.online || updateBusy} onClick={() => void doRollback()}>
                  回滚到 {system.rollbackVersion}
                </button>
              )}
            </div>
          </section>
        </>
      )}
    </div>
  )
}
