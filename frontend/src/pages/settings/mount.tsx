// SPDX-License-Identifier: MIT
// Settings mount 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { FPDomainStatus, FPHelperStatus, ProviderKind, Settings } from '../../mygo'
import { BrandLogo } from '../../components/icons'
import { Skeleton, staggerStyle } from '../../components/motion'
import { SectionHead, Switch, Row } from './shared'
import { formatSize } from '../../lib/format'

export function MountSection({
  saved,
  settingsLoading,
  fpStatus,
  fpToggling,
  fpError,
  toggleFP,
  fpAction,
  fpHelper,
  fpHelperToggling,
  toggleFPHelper,
}: {
  saved: Settings | null
  settingsLoading: boolean
  fpStatus: FPDomainStatus[] | null
  fpToggling: Record<string, boolean>
  fpError: Record<string, string>
  toggleFP: (entry: FPDomainStatus, next: boolean) => Promise<void>
  fpAction: (mountId: string, action: 'reveal' | 'deleteCopies' | 'reset' | 'clearCache') => Promise<void>
  fpHelper: FPHelperStatus | null
  fpHelperToggling: boolean
  toggleFPHelper: (next: boolean) => Promise<void>
}) {
  return (
    <section className="settings-card">
    <SectionHead section="mount" title="挂载" desc="把网盘挂到 Finder 边栏「位置」里，每个网盘一个位置，文件按需下载。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载挂载设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        <Row
          title="Finder 挂载"
          desc="免费版可挂载 3 个网盘（可读写），Pro 不限挂载；Pro 状态与激活在设置 → Pro。OneDrive、Google Drive 和 Dropbox 开启后出现在 Finder 边栏「位置」里，名字就是网盘名，文件按需下载、改完自动传回，不用装驱动。首次开启后在 Finder 边栏点这个网盘，按提示点「启用」即可。目录信息缓存在本机并在后台更新，文件内容按需下载，不会预先全量下载。Google 共享盘暂不支持挂载；Dropbox 删除的文件进 Dropbox 回收站（30 天内可恢复），挂载里不显示回收站。"
        >
          {fpStatus && fpStatus.filter((e) => e.supported).length > 0 ? (
            <div style={{ display: 'grid', gap: 6 }}>
              {fpStatus.filter((e) => e.supported).map((e) => (
                <div key={e.mountId} className="agent-row">
                  <div className="agent-main">
                    <div className="agent-name" style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                      <span className={e.state === 'on' ? 'dot dot-green' : e.state === 'error' || e.state === 'auth_expired' || e.state === 'system_disabled' ? 'dot dot-red' : 'dot dot-grey'} />
                      <BrandLogo provider={e.provider as ProviderKind} size={18} />
                      {e.displayName}
                      {e.state === 'on_readonly' && <span className="muted"> · 只读</span>}
                    </div>
                    <div className="agent-meta">{e.stateText}</div>
                    {/* state=error 时 stateText 已带失败原因，这里再显示就是重复两行（2026-12-23 实测）；
                        门控类错误（Pro/授权过期）不进 error 状态，仍靠这行展示。 */}
                    {fpError[e.mountId] && e.state !== 'error' && (
                      <div style={{ fontSize: 12, marginTop: 2, color: 'var(--danger)' }}>{fpError[e.mountId]}</div>
                    )}
                    {e.enabled && (
                      <div style={{ display: 'flex', gap: 8, marginTop: 6 }}>
                        <button className="btn" onClick={() => void fpAction(e.mountId, 'reveal')}>在 Finder 中显示</button>
                        <button className="btn" onClick={() => void fpAction(e.mountId, 'clearCache')}>清除目录缓存</button>
                      </div>
                    )}
                    {e.enabled && (
                      <div className="agent-meta">
                        目录缓存：已缓存 {e.cacheDirs} 个文件夹 · {e.cacheItems} 项 · 约 {formatSize(e.cacheBytes)}
                        {e.cacheComplete
                          ? ' · 全部目录已缓存'
                          : ` · 还在后台获取目录（已知待获取 ${e.cachePendingDirs} 个文件夹，大盘需要些时间）`}
                        （只存目录信息，文件按需下载）
                        {e.cacheWarning && (
                          <span style={{ display: 'block', color: 'var(--danger)' }}>{e.cacheWarning}</span>
                        )}
                      </div>
                    )}
                    {e.state === 'off' && e.domainId && (
                      <div style={{ display: 'flex', gap: 8, marginTop: 6 }}>
                        <button className="btn" onClick={() => void fpAction(e.mountId, 'deleteCopies')}>删除本地副本</button>
                      </div>
                    )}
                  </div>
                  <Switch
                    checked={e.enabled}
                    disabled={fpToggling[e.mountId]}
                    busy={fpToggling[e.mountId]}
                    onChange={(next) => void toggleFP(e, next)}
                    label={`${e.displayName} Finder 挂载开关`}
                  />
                </div>
              ))}
              <div style={{ display: 'flex', gap: 8 }}>
                <button className="btn" onClick={() => void fpAction('', 'reset')}>重置 Finder 挂载数据</button>
              </div>
              <p className="muted" style={{ margin: 0, fontSize: 12 }}>
                macOS 首次打开 ZyDrive 时可能提示「无法验证开发者」：右键点应用选「打开」，或在「系统设置 → 隐私与安全性」里点「仍要打开」。
              </p>
            </div>
          ) : (
            <p className="muted" style={{ margin: 0 }}>
              还没有 OneDrive、Google Drive 或 Dropbox 网盘，添加后这里会出现 Finder 挂载开关。
            </p>
          )}
        </Row>
        <Row
          title="挂载常驻后台"
          desc="开启后挂载后台独立常驻：退出 ZyDrive，Finder 里的网盘照常能打开、保存和刷新，开机自动启动。关闭后挂载后台回到 ZyDrive 本体，退出应用后 Finder 里文件暂时打不开。只在有网盘开启 Finder 挂载时运行。"
        >
          <div className="agent-row">
            <div className="agent-main">
              <div className="agent-name">
                <span className={fpHelper?.running ? 'dot dot-green' : 'dot dot-grey'} />{' '}
                {fpHelper ? fpHelper.stateText : '状态读取中…'}
              </div>
            </div>
            <Switch
              checked={fpHelper?.enabled ?? true}
              disabled={fpHelperToggling || !fpHelper}
              busy={fpHelperToggling}
              onChange={(next) => void toggleFPHelper(next)}
              label="挂载常驻后台开关"
            />
          </div>
        </Row>
      </>
    )}
    </section>
  )
}
