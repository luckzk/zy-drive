// SPDX-License-Identifier: MIT
// Settings mount 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
// 2026-12-24 紧凑化（用户反馈）：长说明与目录缓存数字进「?」悬停
// （复用站内 HelpTip），行内只留短状态；失败原因、未启用引导、
// 门控提示这类必须看见的仍留行内。常驻后台收成一行开关。
import { useState } from 'react'
import type { FPDomainStatus, FPHelperStatus, Mount, ProviderKind, Settings } from '../../rpc'
import { BrandLogo } from '../../components/icons'
import { HelpTip } from '../../components/AddMountDialog'
import { Skeleton } from '../../components/motion'
import { SectionHead, Switch, Row } from './shared'
import { formatSize } from '../../lib/format'
import { fpCacheKnown } from '../../lib/mountList'

// 行内短状态：正常态一词带过，细节在「?」里；需要用户动作的
// 状态（失败/未启用/授权过期/后台离线）由 alertLine 给全文。
function shortState(e: FPDomainStatus): string {
  switch (e.state) {
    case 'loading':
      return '加载中…'
    case 'on':
      return '已开启'
    case 'on_readonly':
      return '已开启 · 只读'
    case 'enabling':
      return '正在开启…'
    case 'system_disabled':
      return '已注册 · 未启用'
    case 'auth_expired':
      return '授权已过期'
    case 'unknown':
      return '状态未知'
    case 'disconnected':
      return '已断开'
    case 'daemon_offline':
      return '后台未运行'
    case 'error':
      return '开启失败'
    default:
      return '未开启'
  }
}

function alertLine(e: FPDomainStatus, fpError: Record<string, string>): string | null {
  // state=error 时 stateText 已带失败原因；门控类错误（Pro/授权
  // 过期）不进 error 状态，靠 fpError 展示（2026-12-23 实测去重）。
  if (e.state === 'error' || e.state === 'system_disabled' || e.state === 'auth_expired' || e.state === 'daemon_offline' || e.state === 'unknown' || e.state === 'disconnected') {
    return e.stateText
  }
  if (e.state === 'on_readonly') {
    // 免费版门控必须明说，不藏「?」。
    return '免费版前 3 个挂载可读写，这个盘只读；升级 Pro 不限挂载。'
  }
  return fpError[e.mountId] ?? null
}

function cacheModeText(e: FPDomainStatus): string {
  switch (e.cacheMode) {
    case 'push':
      return '推送维护（有变化才更新）'
    case 'incremental':
      return '增量维护（按变更游标更新）'
    case 'scan':
      return '定时扫描维护'
    default:
      return ''
  }
}

function cachePauseText(e: FPDomainStatus): string | null {
  const until = e.cachePauseUntil
    ? `，${new Date(e.cachePauseUntil).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })} 后继续`
    : ''
  switch (e.cachePauseReason) {
    case 'battery':
      return '目录获取已暂停：电池供电，插上电源后继续'
    case 'rate_limit':
      return `目录获取已暂停：云端限流退避${until}`
    case 'backoff':
      return `目录获取已暂停：出错退避${until}`
    default:
      return null
  }
}

// 行内进度：本轮已获取/已知总数、未缓存与待刷新分开报，
// 暂停原因必须一眼看到，不藏「?」。
function cacheProgressLine(e: FPDomainStatus): string | null {
  if (!e.enabled || e.state === 'loading') return null
  const pause = cachePauseText(e)
  if (pause) return pause
  const mode = cacheModeText(e)
  if (e.cacheCalibrating) {
    return `变更通道校准中：第 ${e.cacheRound} 轮已获取 ${e.cacheRoundDone}/${e.cacheRoundTotal} 个文件夹`
  }
  if (e.cacheRoundActive && (e.cacheUncachedDirs > 0 || e.cacheRefreshDirs > 0)) {
    return (
      `后台获取目录：第 ${e.cacheRound} 轮已获取 ${e.cacheRoundDone}/${e.cacheRoundTotal} 个文件夹` +
      `（未缓存 ${e.cacheUncachedDirs} · 待刷新 ${e.cacheRefreshDirs}）`
    )
  }
  if (e.cacheComplete) {
    const last = e.cacheLastDoneAt
      ? ` · 上次获取完成 ${new Date(e.cacheLastDoneAt).toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' })}`
      : ''
    const cursor = e.cacheMode === 'scan' ? '' : e.feedCursorOk ? ' · 变更通道正常' : ' · 变更通道建立中'
    return `全部目录已缓存${mode ? ` · ${mode}` : ''}${cursor}${last}`
  }
  return null
}

function cacheTip(e: FPDomainStatus): string {
  // 种子/loading 行的缓存数字是占位 0，还没读到——说未知，
  // 不编「已缓存 0 个文件夹」。
  if (!fpCacheKnown(e)) {
    return '目录缓存：正在读取挂载状态，读到后这里会显示已缓存的文件夹数。只存目录信息，文件按需下载，不会预先全量下载。'
  }
  return (
    `目录缓存：已缓存 ${e.cacheDirs} 个文件夹 · ${e.cacheItems} 项 · 约 ${formatSize(e.cacheBytes)}` +
    (e.cacheComplete
      ? ' · 全部目录已缓存'
      : ` · 还在后台获取目录（未缓存 ${e.cacheUncachedDirs} 个 · 已缓存待刷新 ${e.cacheRefreshDirs} 个，大盘需要些时间）`) +
    '。只存目录信息，文件按需下载，不会预先全量下载。'
  )
}

export function MountSection({
  fpStatus,
  fpKnown = true,
  fpLoadError = null,
  fpAutoRetryStopped = false,
  onRetryFP,
  fpToggling,
  fpError,
  toggleFP,
  fpAction,
  fpHelper,
  fpHelperToggling,
  toggleFPHelper,
  mounts,
  onReauth,
}: {
  saved: Settings | null
  settingsLoading: boolean
  fpStatus: FPDomainStatus[] | null
  // fpStatus 是否已成功读到过：没读到时行是种子行（状态
  // loading、开关禁用），空列表也不能说「还没有网盘」。
  fpKnown?: boolean
  fpLoadError?: string | null
  // 自动重试已退避到上限停下：文案如实说，只剩手动重试。
  fpAutoRetryStopped?: boolean
  onRetryFP?: () => void
  fpToggling: Record<string, boolean>
  fpError: Record<string, string>
  toggleFP: (entry: FPDomainStatus, next: boolean) => Promise<void>
  fpAction: (mountId: string, action: 'reveal' | 'deleteCopies' | 'reset' | 'clearCache' | 'openLogs') => Promise<void>
  fpHelper: FPHelperStatus | null
  fpHelperToggling: boolean
  toggleFPHelper: (next: boolean) => Promise<void>
  // 授权过期就地重新授权：红字旁的按钮直达重授权弹窗。
  mounts: Mount[]
  onReauth: (m: Mount) => void
}) {
  const helperShort = !fpHelper
    ? '状态读取中…'
    : fpHelper.running
      ? '运行中'
      : fpHelper.enabled
        ? '未运行'
        : '已关闭'
  const helperAlert =
    fpHelper && fpHelper.enabled && !fpHelper.running && fpHelper.mode === 'embedded'
      ? fpHelper.stateText
      : fpHelper?.mode === 'helper_outdated'
        ? fpHelper.stateText
        : null
  // 删本地副本 two-step confirm: the preserved folder can
  // hold edits that never reached the cloud (that is what
  // preserveDirtyUserData keeps), so one click must not
  // delete it under a "云端原件不受影响" title
  // (2026-12-25 audit).
  const [confirmDeleteCopies, setConfirmDeleteCopies] = useState<string | null>(null)
  // 重置挂载数据是全盘破坏性操作（注册信息+全部本地副本）：
  // 两步确认 + 执行中防连点，文案说清后果再让点确认。
  const [confirmReset, setConfirmReset] = useState(false)
  const [resetBusy, setResetBusy] = useState(false)
  return (
    <section className="settings-card">
    <SectionHead section="mount" title="挂载" desc="把网盘挂到 Finder 边栏「位置」里，每个网盘一个位置，文件按需下载。" />
    {/* 挂载列表不被设置加载挡住：行来自网盘列表种子，第一帧
        列全，状态读到后原地纠正（settingsLoading/saved 只
        影响其他节）。 */}
    {(
      <>
        <Row
          title={
            <>
              Finder 挂载
              <HelpTip
                portal
                text="免费版可挂载 3 个网盘（可读写），Pro 不限挂载；Pro 状态与激活在设置 → Pro。OneDrive、Google Drive 和 Dropbox 开启后出现在 Finder 边栏「位置」里，名字就是网盘名，文件按需下载、改完自动传回，不用装驱动。首次开启后在 Finder 边栏点这个网盘，按提示点「启用」即可。目录信息缓存在本机并在后台更新，文件内容按需下载，不会预先全量下载。Google 共享盘暂不支持挂载；Dropbox 删除的文件进 Dropbox 回收站（30 天内可恢复），挂载里不显示回收站。"
              />
            </>
          }
        >
          {fpLoadError && (
            <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', marginBottom: 8 }}>
              <span style={{ fontSize: 12, color: 'var(--danger)' }}>
                挂载状态读取失败，先显示上次的列表{fpAutoRetryStopped ? '，自动重试已停下' : ''}：{fpLoadError}
              </span>
              {onRetryFP && (
                <button className="btn btn-sm" style={{ width: 'fit-content' }} onClick={onRetryFP}>
                  重试
                </button>
              )}
            </div>
          )}
          {fpStatus && fpStatus.filter((e) => e.supported).length > 0 ? (
            <div style={{ display: 'grid', gap: 6 }}>
              {fpStatus.filter((e) => e.supported).map((e) => {
                const alert = alertLine(e, fpError)
                return (
                <div key={e.mountId} className="agent-row" style={{ padding: '8px 12px' }}>
                  <div className="agent-main" style={{ minWidth: 0 }}>
                    <div className="agent-name" style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                      <span className={e.state === 'on' || e.state === 'on_readonly' ? 'dot dot-green' : e.state === 'error' || e.state === 'auth_expired' || e.state === 'system_disabled' || e.state === 'disconnected' ? 'dot dot-red' : e.state === 'unknown' ? 'dot dot-amber' : 'dot dot-grey'} />
                      <BrandLogo provider={e.provider as ProviderKind} endpointHost={e.endpointHost} size={18} />
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{e.displayName}</span>
                      <span className="muted" style={{ fontSize: 12 }}>{shortState(e)}</span>
                      {e.enabled && <HelpTip portal text={cacheTip(e)} />}
                    </div>
                    {alert && (
                      <div style={{ fontSize: 12, marginTop: 2, color: e.state === 'on_readonly' ? 'var(--ink-secondary)' : 'var(--danger)', display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                        <span>{alert}</span>
                        {e.state === 'auth_expired' &&
                          (() => {
                            const m = mounts.find((x) => x.id === e.mountId)
                            return m ? (
                              <button className="btn-primary btn-sm" style={{ width: 'fit-content' }} onClick={() => onReauth(m)}>
                                重新授权
                              </button>
                            ) : null
                          })()}
                      </div>
                    )}
                    {(() => {
                      const line = cacheProgressLine(e)
                      return line ? (
                        <div
                          style={{
                            fontSize: 12,
                            marginTop: 2,
                            color: e.cachePauseReason ? 'var(--danger)' : 'var(--ink-secondary)',
                          }}
                        >
                          {line}
                        </div>
                      ) : null
                    })()}
                    {e.cacheWarning && (
                      <div style={{ fontSize: 12, marginTop: 2, color: 'var(--danger)' }}>{e.cacheWarning}</div>
                    )}
                  </div>
                  {e.enabled && (
                    <div style={{ display: 'flex', gap: 6, flexShrink: 0 }}>
                      <button
                        className="btn btn-sm"
                        disabled={e.state === 'loading'}
                        title={e.state === 'loading' ? '正在读取挂载状态，读到后可用' : '在 Finder 中显示这个网盘'}
                        onClick={() => void fpAction(e.mountId, 'reveal')}
                      >
                        Finder 显示
                      </button>
                      <button
                        className="btn btn-sm"
                        disabled={e.state === 'loading'}
                        title={e.state === 'loading' ? '正在读取挂载状态，读到后可用' : '清除本机缓存的目录信息，下次打开重新获取；云端文件不受影响'}
                        onClick={() => void fpAction(e.mountId, 'clearCache')}
                      >
                        清缓存
                      </button>
                    </div>
                  )}
                  {!e.enabled && e.state === 'off' && e.domainId && e.localCopiesExist && (
                    confirmDeleteCopies === e.mountId ? (
                      <span style={{ display: 'flex', gap: 6, flexShrink: 0, alignItems: 'center' }}>
                        <span style={{ fontSize: 12, color: 'var(--danger)' }}>
                          里面可能有没传到云端的修改，删了找不回
                        </span>
                        <button
                          className="btn btn-sm btn-danger"
                          onClick={() => {
                            setConfirmDeleteCopies(null)
                            void fpAction(e.mountId, 'deleteCopies')
                          }}
                        >
                          确认删除
                        </button>
                        <button className="btn btn-sm" onClick={() => setConfirmDeleteCopies(null)}>
                          取消
                        </button>
                      </span>
                    ) : (
                      <button
                        className="btn btn-sm btn-danger"
                        style={{ flexShrink: 0 }}
                        title="删除这个网盘已下载到本机的文件副本；云端文件不受影响，但没传到云端的本地修改会一起删掉"
                        onClick={() => setConfirmDeleteCopies(e.mountId)}
                      >
                        删本地副本
                      </button>
                    )
                  )}
                  <Switch
                    checked={e.enabled}
                    disabled={fpToggling[e.mountId] || e.state === 'loading' || resetBusy}
                    busy={fpToggling[e.mountId]}
                    onChange={(next) => void toggleFP(e, next)}
                    label={`${e.displayName} Finder 挂载开关`}
                  />
                </div>
                )
              })}
              <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                {confirmReset ? (
                  <>
                    <span style={{ fontSize: 12, color: 'var(--danger)' }}>
                      确认重置？所有网盘的 Finder 挂载注册和已下载到本机的副本都会删掉，没传到云端的本地修改会丢；网盘配置和云端文件不受影响，重新开启后文件按需重新下载。
                    </span>
                    <button
                      className="btn btn-sm btn-danger"
                      style={{ width: 'fit-content' }}
                      disabled={resetBusy}
                      onClick={() => {
                        if (resetBusy) return
                        setResetBusy(true)
                        void fpAction('', 'reset').finally(() => {
                          setResetBusy(false)
                          setConfirmReset(false)
                        })
                      }}
                    >
                      {resetBusy ? '重置中…' : '确认重置'}
                    </button>
                    <button
                      className="btn btn-sm"
                      style={{ width: 'fit-content' }}
                      disabled={resetBusy}
                      onClick={() => setConfirmReset(false)}
                    >
                      取消
                    </button>
                  </>
                ) : (
                  <button
                    className="btn btn-sm"
                    style={{ width: 'fit-content' }}
                    title="重置全部 Finder 挂载数据（注册信息与本地副本），网盘配置和云端文件不受影响"
                    onClick={() => setConfirmReset(true)}
                  >
                    重置挂载数据
                  </button>
                )}
                <HelpTip
                  portal
                  text="macOS 首次打开 ZyDrive 时可能提示「无法验证开发者」：右键点应用选「打开」，或在「系统设置 → 隐私与安全性」里点「仍要打开」。"
                />
              </div>
            </div>
          ) : (
            fpKnown ? (
              <p className="muted" style={{ margin: 0 }}>
                还没有 OneDrive、Google Drive 或 Dropbox 网盘，添加后这里会出现 Finder 挂载开关。
              </p>
            ) : (
              <div style={{ display: 'grid', gap: 8 }} aria-label="正在读取挂载状态">
                <Skeleton height={36} width="70%" />
                <Skeleton height={36} width="50%" />
              </div>
            )
          )}
        </Row>
        <Row
          title={
            <>
              <span className={fpHelper?.running ? 'dot dot-green' : 'dot dot-grey'} style={{ marginRight: 6 }} />
              挂载常驻后台
              <span className="muted" style={{ fontSize: 12, marginLeft: 8 }}>{helperShort}</span>
              <HelpTip
                portal
                text={
                  '开启后挂载后台独立常驻：退出 ZyDrive，Finder 里的网盘照常能打开、保存和刷新，开机自动启动。关闭后挂载后台回到 ZyDrive 本体，退出应用后 Finder 里文件暂时打不开。只在有网盘开启 Finder 挂载时运行。' +
                  (fpHelper ? `当前状态：${fpHelper.stateText}` : '')
                }
              />
            </>
          }
          control={
            <Switch
              checked={fpHelper?.enabled ?? true}
              disabled={fpHelperToggling || !fpHelper}
              busy={fpHelperToggling}
              onChange={(next) => void toggleFPHelper(next)}
              label="挂载常驻后台开关"
            />
          }
        >
          {helperAlert && (
            <div style={{ fontSize: 12, color: 'var(--danger)' }}>{helperAlert}</div>
          )}
          <div style={{ marginTop: 8 }}>
            <button
              className="btn btn-sm"
              style={{ width: 'fit-content' }}
              title="打开日志文件夹，挂载获取进度、暂停原因都在日志里"
              onClick={() => void fpAction('', 'openLogs')}
            >
              打开日志文件夹
            </button>
          </div>
        </Row>
      </>
    )}
    </section>
  )
}
