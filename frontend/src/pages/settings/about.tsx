// SPDX-License-Identifier: MIT
// Settings about 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import { useCallback, useEffect, useRef, useState } from 'react'
import type { ExitSummary, VersionInfo } from '../../rpc'
import {
  api,
  friendlyError,
  type DesktopUpdateCheck,
  type DesktopUpdateStatus,
} from '../../api/client'
import { t, type Lang } from '../../lib/i18n'
import { formatSize } from '../../lib/format'
import {
  clampPercent,
  formatPublishedAt,
  hasRunningWork,
  installOverlayText,
  isUpdateActive,
  truncateNotes,
  updatePhaseLabel,
  updateProgressText,
  updateResultKey,
  updateResultText,
  type DesktopUpdateStatusLike,
} from '../../lib/desktopUpdate'
import { FRONTEND_VERSION } from '../../version'
import ExitDialog from '../../components/ExitDialog'
import { SectionHead, Row } from './shared'

function Spinner() {
  return (
    <span
      aria-hidden="true"
      style={{
        display: 'inline-block',
        width: 12,
        height: 12,
        marginRight: 6,
        verticalAlign: -1,
        borderRadius: '50%',
        border: '2px solid var(--border)',
        borderTopColor: 'currentColor',
        animation: 'spin 0.8s linear infinite',
      }}
    />
  )
}

export function AboutSection({
  lang,
  versions,
  onToast,
}: {
  lang: Lang
  versions: VersionInfo | null
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [check, setCheck] = useState<DesktopUpdateCheck | null>(null)
  const [checking, setChecking] = useState(false)
  const [status, setStatus] = useState<DesktopUpdateStatus | null>(null)
  const [starting, setStarting] = useState(false)
  const [cancelling, setCancelling] = useState(false)
  const [installing, setInstalling] = useState(false)
  // 确认重启更新后全屏状态：明确自动退出→换包→自动重开，
  // 不许只按钮转圈、窗口像刷新了一下（2026-12-29 用户反馈）。
  const [exitingForUpdate, setExitingForUpdate] = useState(false)
  // 同步守卫：setState 是异步的，连点两下在同一帧内都可能
  // 读到旧的 installing=false；ref 立刻生效，后端另有一
  // 次性守卫兜底。
  const installingRef = useRef(false)
  const [dismissedResultKey, setDismissedResultKey] = useState<string | null>(null)
  const [notesExpanded, setNotesExpanded] = useState(false)
  const [exitSummary, setExitSummary] = useState<ExitSummary | null>(null)
  const pollRef = useRef<number | null>(null)
  const statusFailRef = useRef(0)
  const prevPhaseRef = useRef<string | null>(null)
  // onToast 每次渲染可能是新引用，轮询回调里用 ref 取最新，
  // 免得 interval 闭包抓住旧的。
  const toastRef = useRef(onToast)
  toastRef.current = onToast

  const stopPolling = useCallback(() => {
    if (pollRef.current !== null) {
      window.clearInterval(pollRef.current)
      pollRef.current = null
    }
  }, [])

  const applyStatus = useCallback(
    (s: DesktopUpdateStatus) => {
      const prev = prevPhaseRef.current
      prevPhaseRef.current = s.phase
      setStatus(s)
      if (!isUpdateActive(s.phase)) stopPolling()
      if (s.phase === 'staged' && prev !== null && prev !== 'staged') {
        toastRef.current?.(`新版${s.version ? ` ${s.version}` : ''}已准备好，重启即可更新`)
      }
      if (s.phase === 'error' && prev !== null && prev !== 'error') {
        toastRef.current?.(s.error || s.message || '更新没成功，稍后再试', 'error')
      }
    },
    [stopPolling],
  )

  const refreshStatus = useCallback(async (): Promise<DesktopUpdateStatus | null> => {
    try {
      const s = await api.desktopUpdateStatus()
      statusFailRef.current = 0
      applyStatus(s)
      return s
    } catch {
      // 拉不到状态（旧后端/开发壳）就不显示进度，不打扰用户；
      // 真正点下载时错误会如实 Toast。轮询连续失败多次就停，
      // 不对着坏掉的后端每 500ms 敲一次。
      statusFailRef.current += 1
      if (statusFailRef.current >= 10) stopPolling()
      return null
    }
  }, [applyStatus, stopPolling])

  const startPolling = useCallback(() => {
    if (pollRef.current !== null) return
    pollRef.current = window.setInterval(() => void refreshStatus(), 500)
  }, [refreshStatus])

  // 挂载时恢复更新状态：下载中接着显示进度并继续轮询，
  // 已 staged 直接给「重启并更新」。卸载停轮询不泄漏。
  useEffect(() => {
    let alive = true
    void (async () => {
      const s = await refreshStatus()
      if (alive && s && isUpdateActive(s.phase)) startPolling()
    })()
    return () => {
      alive = false
      stopPolling()
    }
  }, [refreshStatus, startPolling, stopPolling])

  const doCheck = async () => {
    if (checking) return
    setChecking(true)
    try {
      const r = await api.checkDesktopUpdate()
      setCheck(r)
      setNotesExpanded(false)
      if (!r.available) {
        onToast?.(r.message || 'ZyDrive 检查更新失败：没能从 GitHub 查到更新信息，稍后再试', 'error')
      } else if (r.hasUpdate) {
        onToast?.(`有新版 ${r.latestVersion ?? ''}`.trim())
      } else {
        onToast?.('已是最新版')
      }
    } catch (e) {
      onToast?.(`ZyDrive 检查更新失败：${friendlyError(e)}`, 'error')
    } finally {
      setChecking(false)
    }
  }

  const doStart = async () => {
    if (starting || (status && isUpdateActive(status.phase))) return
    setStarting(true)
    try {
      const r = await api.startDesktopUpdate()
      if (r) applyStatus(r)
      const s = await refreshStatus()
      if (s && isUpdateActive(s.phase)) startPolling()
      else if (!s) startPolling()
    } catch (e) {
      onToast?.(`ZyDrive 更新下载没能开始：${friendlyError(e)}`, 'error')
    } finally {
      setStarting(false)
    }
  }

  const doCancel = async () => {
    if (cancelling) return
    setCancelling(true)
    stopPolling()
    try {
      const r = await api.cancelDesktopUpdate()
      if (r) applyStatus(r)
      else await refreshStatus()
      onToast?.('已取消下载')
    } catch (e) {
      onToast?.(`ZyDrive 更新下载取消失败：${friendlyError(e)}`, 'error')
      const s = await refreshStatus()
      if (s && isUpdateActive(s.phase)) startPolling()
    } finally {
      setCancelling(false)
    }
  }

  const setInstallingBoth = (v: boolean) => {
    installingRef.current = v
    setInstalling(v)
  }

  const doInstall = async () => {
    if (installingRef.current) return
    setInstallingBoth(true)
    setExitingForUpdate(true)
    // 本次安装前的结论身份：watchdog 只报与它不同的新结论，
    // 上次的结论还留在状态里时绝不冒充本次结果再报一遍
    // （后端启动脚本前也会清旧结论，这里是第二道）。
    const baselineResultKey = updateResultKey(
      (status as DesktopUpdateStatusLike | null)?.lastResult,
    )
    let scriptLaunched = false
    try {
      // 先让全屏状态真画出来再启动脚本/退出，免得用户只
      // 看到页面一闪像刷新。脚本等进程退出上限 120 秒，
      // 这点等待不影响换包。
      await new Promise((r) => window.setTimeout(r, 400))
      await api.installDesktopUpdate()
      scriptLaunched = true
      // 后端脚本等本进程退出后替换并拉起新版；这里立刻真退出，
      // 壳收到退出决策先藏窗口，核心干净退出后整 App 终止。
      // 15 秒后还活着判定没能自动退出：撤全屏状态并给手动
      // 退出出路（脚本等 120 秒，手动退出仍能接上换包）。
      window.setTimeout(() => {
        setExitingForUpdate(false)
        setInstallingBoth(false)
        onToast?.('没能自动退出，请完全退出 ZyDrive，更新会接着自动完成', 'error')
        // 脚本等退出上限 120 秒：用户没手动退出时它会放弃
        // 并写结论，轮询把失败原因带回界面，不静默。
        let tries = 0
        const iv = window.setInterval(() => {
          tries += 1
          void refreshStatus().then((st) => {
            const r = (st as DesktopUpdateStatusLike | null)?.lastResult
            if (r && updateResultKey(r) !== baselineResultKey) {
              window.clearInterval(iv)
              onToast?.(updateResultText(r), r.ok ? 'ok' : 'error')
            } else if (tries >= 30) window.clearInterval(iv)
          })
        }, 5000)
      }, 15000)
      await api.confirmExit(true)
    } catch (e) {
      if (scriptLaunched) {
        // confirmExit 连接随核心退出断开不等于没退出；
        // 全屏状态留给 watchdog 兜底，不误撤成像刷新。
        return
      }
      setExitingForUpdate(false)
      onToast?.(`ZyDrive 更新安装没能开始：${friendlyError(e)}`, 'error')
      setInstallingBoth(false)
    }
  }

  const doRestart = async () => {
    if (installingRef.current) return
    // 点击即禁用：退出汇总返回前按钮也不能再点，免得连点
    // 两次各启动一个安装脚本（后端一次性守卫是第二道）。
    setInstallingBoth(true)
    let summary: ExitSummary
    try {
      summary = await api.getExitSummary()
    } catch (e) {
      // 读不到在途状态就不盲目重启，免得打断正在跑的任务。
      onToast?.(`ZyDrive 重启更新前没能确认在途任务，已取消重启：${friendlyError(e)}`, 'error')
      setInstallingBoth(false)
      return
    }
    if (hasRunningWork(summary)) {
      // 弹窗确认期间恢复按钮可用状态由弹窗接管；选「继续」
      // 走 doInstall 重新上锁，选「先不更新」按钮恢复可点。
      setInstallingBoth(false)
      setExitSummary(summary)
      return
    }
    // doInstall 会因守卫已上锁直接返回——先解锁再交给它。
    setInstallingBoth(false)
    await doInstall()
  }

  const active = status !== null && isUpdateActive(status.phase)
  const staged = status?.phase === 'staged'
  const failed = status?.phase === 'error'
  // 上次安装结论（脚本结果文件，后端读后即删、状态里带回）：
  // 成功由首开模态弹窗明说（App 的 UpdateSuccessDialog），
  // 这里不再留一行小字（2026-12-30 用户反馈太小）；失败
  // 横幅保持原样，说清原因与已恢复旧版，关闭后本会话
  // 不再显示，下次启动也不会再出现。
  // 生成绑定的 phase 是 string，lib 的 Like 是联合类型，统一 cast。
  const statusLike = status as DesktopUpdateStatusLike | null
  const lastResult = statusLike?.lastResult ?? null
  const lastResultKey = lastResult ? updateResultKey(lastResult) : null
  const showLastResult =
    lastResult !== null && !lastResult.ok && lastResultKey !== dismissedResultKey && !active && !staged
  const published = check?.hasUpdate ? formatPublishedAt(check.publishedAt) : ''
  const notes = check?.hasUpdate ? truncateNotes(check.notes) : { text: '', truncated: false }

  const desc = (() => {
    if (status && (active || staged || failed)) {
      return statusLike ? updatePhaseLabel(statusLike) : ''
    }
    if (check?.hasUpdate) {
      const parts = [`GitHub 上有新版 ${check.latestVersion ?? ''}（当前 ${check.currentVersion}）`]
      if (published) parts.push(`${published} 发布`)
      if (check.assetSize && check.assetSize > 0) parts.push(`安装包 ${formatSize(check.assetSize)}`)
      return parts.join(' · ')
    }
    if (check?.available) {
      return `当前 ${check.currentVersion} 已是最新版${check.latestVersion ? `（GitHub 最新 ${check.latestVersion}）` : ''}。`
    }
    if (check) return check.message || '没能从 GitHub 查到更新信息，稍后再试。'
    return '从 GitHub 检查新版，下载校验后一键重启更新。'
  })()

  const checkButton = (
    <button className="btn" disabled={checking || active} onClick={() => void doCheck()}>
      {checking && <Spinner />}
      {checking ? '检查中…' : '检查更新'}
    </button>
  )

  return (
    <section className="settings-card">
    <SectionHead section="about" title={t(lang, 'about')} desc="版本信息。" />
    <Row title="后端版本" control={<span>{versions?.backend ?? '—'}</span>} />
    {(() => {
      // Swift 壳构建标识：桥注入 window.__zyShell（无此值不显示）。
      const shell = (window as unknown as { __zyShell?: { kind?: string; version?: string } }).__zyShell
      return shell?.kind ? (
        <Row
          title="桌面壳"
          desc="Swift 壳 + Go 核心构建。"
          control={<span>{shell.kind}{shell.version ? ` ${shell.version}` : ''}</span>}
        />
      ) : null
    })()}
    <Row title="前端版本" control={<span>{FRONTEND_VERSION}</span>} />
    <Row
      title="协议版本"
      desc={versions?.engine ? `同步引擎 ${versions.engine}` : undefined}
      control={<span>{versions?.protocol ?? '—'}</span>}
    />
    <Row
      title="检查更新"
      desc={desc}
      control={
        <span style={{ display: 'inline-flex', gap: 8, flexWrap: 'wrap' }}>
          {active ? (
            <button className="btn" disabled={cancelling} onClick={() => void doCancel()}>
              {cancelling ? '取消中…' : '取消下载'}
            </button>
          ) : staged ? (
            <>
              <button className="btn-primary" disabled={installing} onClick={() => void doRestart()}>
                {installing && <Spinner />}
                {installing ? '正在重启…' : '重启并更新'}
              </button>
              {checkButton}
            </>
          ) : failed ? (
            <>
              <button className="btn-primary" disabled={starting} onClick={() => void doStart()}>
                {starting && <Spinner />}
                {starting ? '正在开始…' : '重试下载'}
              </button>
              {checkButton}
            </>
          ) : check?.hasUpdate && check.canInstall ? (
            <>
              <button className="btn-primary" disabled={starting} onClick={() => void doStart()}>
                {starting && <Spinner />}
                {starting ? '正在开始…' : '下载并更新'}
              </button>
              {checkButton}
            </>
          ) : check?.hasUpdate && check.url ? (
            <>
              <button
                className="btn"
                onClick={() => window.open(check.url, '_blank', 'noopener')}
              >
                去 GitHub 下载
              </button>
              {checkButton}
            </>
          ) : (
            checkButton
          )}
        </span>
      }
    >
      {showLastResult && lastResult && (
        <p
          style={{
            margin: 0,
            fontSize: 13,
            color: lastResult.ok ? 'var(--muted, inherit)' : 'var(--danger, #c0392b)',
            display: 'flex',
            alignItems: 'center',
            gap: 8,
            flexWrap: 'wrap',
          }}
        >
          <span>{updateResultText(lastResult)}</span>
          <button
            className="btn"
            style={{ padding: '2px 10px', fontSize: 12 }}
            onClick={() => setDismissedResultKey(lastResultKey)}
          >
            知道了
          </button>
        </p>
      )}
      {active && status && (
        <div style={{ maxWidth: 420 }}>
          <div
            className="progress"
            role="progressbar"
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={statusLike ? clampPercent(statusLike) : 0}
            aria-label="更新下载进度"
          >
            <div style={{ width: `${statusLike ? clampPercent(statusLike) : 0}%` }} />
          </div>
          <p className="muted" style={{ margin: '6px 0 0', fontSize: 13 }}>
            {statusLike ? updatePhaseLabel(statusLike) : ''}
            {statusLike && updateProgressText(statusLike) ? ` ${updateProgressText(statusLike)}` : ''}
            {status.message ? ` · ${status.message}` : ''}
          </p>
        </div>
      )}
      {failed && status && (
        <p style={{ margin: 0, fontSize: 13, color: 'var(--danger, #c0392b)' }}>
          {status.error || status.message || '更新没成功，稍后再试。'}
        </p>
      )}
      {check?.hasUpdate && !check.canInstall && !active && !staged && (
        <p className="muted" style={{ margin: 0, fontSize: 13 }}>
          {check.installBlockReason ||
            '当前安装位置不能直接自动更新，可以去 GitHub 下载新版手动安装。'}
        </p>
      )}
      {check?.hasUpdate && notes.text && !active && (
        <div style={{ maxWidth: 640, marginTop: check.canInstall ? 0 : 8 }}>
          <p
            className="muted"
            style={{ margin: 0, fontSize: 13, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}
          >
            {notesExpanded ? (check.notes ?? '').trim() : notes.text}
          </p>
          {notes.truncated && (
            <button
              className="btn"
              style={{ marginTop: 6 }}
              onClick={() => setNotesExpanded((v) => !v)}
            >
              {notesExpanded ? '收起更新说明' : '展开更新说明'}
            </button>
          )}
        </div>
      )}
    </Row>
    {exitSummary && (
      <ExitDialog
        state={exitSummary}
        title="重启并更新？"
        quitLabel="继续重启更新"
        stayLabel="先不更新"
        note="重启更新会中断它们；同步和传输已传完的部分保留，下次打开可以续跑。更新包已经下载好，之后随时可以在这里重启更新。Agent 上的任务不受影响。"
        onQuitNow={() => {
          setExitSummary(null)
          void doInstall()
        }}
        onStay={() => setExitSummary(null)}
      />
    )}
    {exitingForUpdate && (
      <div
        role="alertdialog"
        aria-live="assertive"
        aria-label={installOverlayText(status?.version).title}
        style={{
          position: 'fixed', inset: 0, zIndex: 9999,
          display: 'flex', flexDirection: 'column', alignItems: 'center', justifyContent: 'center',
          gap: 14, textAlign: 'center', padding: 24,
          background: 'var(--bg, #fff)', color: 'var(--text, inherit)',
        }}
      >
        <span aria-hidden="true" style={{
          width: 36, height: 36, borderRadius: '50%',
          border: '3px solid var(--border)', borderTopColor: 'currentColor',
          animation: 'spin 0.8s linear infinite',
        }} />
        <div style={{ fontSize: 18, fontWeight: 600 }}>{installOverlayText(status?.version).title}</div>
        <div className="muted" style={{ fontSize: 14 }}>{installOverlayText(status?.version).detail}</div>
      </div>
    )}
    </section>
  )
}
