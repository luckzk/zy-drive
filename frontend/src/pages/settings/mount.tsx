// SPDX-License-Identifier: MIT
// Settings mount 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { FPDomainStatus, FPHelperStatus, Mount, MountEntryStatus, Settings, VolumeStatus } from '../../mygo'
import { Skeleton, staggerStyle } from '../../components/motion'
import { SectionHead, Switch, Row } from './shared'
import { formatSize } from '../../lib/format'

export function MountSection({
  driverLabel,
  mountStateLabel,
  mountToggleError,
  mountToggling,
  mounts,
  saved,
  settingsLoading,
  toggleMount,
  fpStatus,
  fpToggling,
  fpError,
  toggleFP,
  fpAction,
  fpHelper,
  fpHelperToggling,
  toggleFPHelper,
  volumeLoading,
  volumeStatus,
}: {
  driverLabel: (kind: string) => string
  mountStateLabel: (state: string) => string
  mountToggleError: Record<string, string>
  mountToggling: Record<string, boolean>
  mounts: Mount[]
  saved: Settings | null
  settingsLoading: boolean
  toggleMount: (entry: MountEntryStatus, next: boolean) => Promise<void>
  fpStatus: FPDomainStatus[] | null
  fpToggling: Record<string, boolean>
  fpError: Record<string, string>
  toggleFP: (entry: FPDomainStatus, next: boolean) => Promise<void>
  fpAction: (mountId: string, action: 'reveal' | 'deleteCopies' | 'reset' | 'clearCache') => Promise<void>
  fpHelper: FPHelperStatus | null
  fpHelperToggling: boolean
  toggleFPHelper: (next: boolean) => Promise<void>
  volumeLoading: boolean
  volumeStatus: VolumeStatus | null
}) {
  return (
    <section className="settings-card">
    <SectionHead section="mount" title="挂载" desc="把网盘挂到 Finder 里：~/ZyDrive 下每个网盘一个文件夹。挂载缓存搬到“缓存”节里了。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载挂载设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        <Row
          title="Finder 挂载"
          desc="免费版可挂载 3 个网盘（可读写），Pro 不限挂载；Pro 状态与激活在设置 → Pro。目录信息会缓存在本机并在后台更新，打开文件夹不用等网络；文件内容仍按需下载，不会预先全量下载。OneDrive、Google Drive 和 Dropbox 可以直接出现在 Finder 边栏「位置」里，文件按需下载、改完自动传回，不用装驱动。Google 共享盘暂不支持挂载，个人盘文件正常显示。Dropbox 删除的文件进 Dropbox 回收站（已删除文件，30 天内可恢复），挂载里不显示回收站。首次开启还要在系统里启用 ZyDrive：macOS 15 及以上到「系统设置 → 通用 → 登录项与扩展 → File Provider」打开开关；macOS 14 到「系统设置 → 隐私与安全性 → 扩展 → File Provider」打开，或在 Finder 设置「边栏 → 位置」勾选 ZyDrive。"
        >
          {fpStatus && fpStatus.filter((e) => e.supported).length > 0 ? (
            <div style={{ display: 'grid', gap: 6 }}>
              {fpStatus.filter((e) => e.supported).map((e) => (
                <div key={e.mountId} className="agent-row">
                  <div className="agent-main">
                    <div className="agent-name">
                      <span className={e.state === 'on' ? 'dot dot-green' : e.state === 'error' || e.state === 'auth_expired' || e.state === 'system_disabled' ? 'dot dot-red' : 'dot dot-grey'} />{' '}
                      {e.displayName}
                      {e.state === 'on_readonly' && <span className="muted"> · 只读</span>}
                    </div>
                    <div className="agent-meta">{e.stateText}</div>
                    {fpError[e.mountId] && (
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
                    {!e.enabled && e.domainId && (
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
        <Row
          title="FUSE 挂载点"
          desc="在 Finder 边栏能看到 ZyDrive，点开就是已挂载的网盘；没开开关的网盘不在里面。"
          control={<span>~/ZyDrive</span>}
        />
        <Row
          title="卷状态"
          desc={
            volumeLoading
              ? '正在读取挂载状态…'
              : volumeStatus
                ? volumeStatus.state === 'failed'
                  ? `挂载失败：${volumeStatus.error ?? '原因未知'}`
                  : `卷${mountStateLabel(volumeStatus.state)}。`
                : '挂载状态暂不可用（后端没返回）。'
          }
        >
          {volumeStatus && volumeStatus.mounts.length > 0 && (
            <div style={{ display: 'grid', gap: 6 }}>
              {volumeStatus.mounts.map((e) => (
                // v0.26.0：每盘状态行旁就是开关（复用本页逐盘
                // 行 .agent-row：名 + 状态在左，开关在右）。
                // 五个状态与之前一致（mountStateLabel）；开关
                // 只在自己的后端调用在途时禁用，挂载中点它就
                // 是取消；失败态开关保持开位，重试就是关→开。
                <div key={e.mountId} className="agent-row">
                  <div className="agent-main">
                    <div className="agent-name">
                      <span className={e.state === 'mounted' ? 'dot dot-green' : e.state === 'failed' ? 'dot dot-red' : 'dot dot-grey'} />{' '}
                      {e.displayName}
                    </div>
                    <div className="agent-meta">
                      {mountStateLabel(e.state)}
                      {e.state === 'mounted' && e.folderName ? ` · ~/ZyDrive/${e.folderName}` : ''}
                      {e.notice ? ` · ${e.notice}` : ''}
                    </div>
                    {e.state === 'failed' && e.error && (
                      <div style={{ fontSize: 12, marginTop: 2, color: 'var(--danger)' }}>挂载失败：{e.error}</div>
                    )}
                    {mountToggleError[e.mountId] && (
                      <div style={{ fontSize: 12, marginTop: 2, color: 'var(--danger)' }}>{mountToggleError[e.mountId]}</div>
                    )}
                  </div>
                  <Switch
                    checked={e.enabled}
                    disabled={mountToggling[e.mountId]}
                    busy={mountToggling[e.mountId]}
                    onChange={(next) => void toggleMount(e, next)}
                    label={`${e.displayName}挂载开关`}
                  />
                </div>
              ))}
            </div>
          )}
          {volumeStatus && volumeStatus.mounts.length === 0 && (
            <p className="muted" style={{ margin: 0 }}>
              还没有可挂载的网盘：目前只有 Drive、Dropbox、OneDrive 能挂载。
            </p>
          )}
        </Row>
        <Row
          title="FUSE 驱动"
          desc={
            volumeStatus
              ? volumeStatus.driver.installed
                ? '驱动已装好，挂载能正常用。'
                : volumeStatus.driver.kind === 'fuse-t'
                  ? '已装 FUSE-T，但当前版本挂载不了它，请改装 macFUSE。'
                  : '驱动还没装：挂载打不开，先装 macFUSE（当前版本只支持 macFUSE）；FUSE-T 暂不支持。'
              : '驱动状态暂不可用（后端没返回）。'
          }
          control={
            <span>
              {volumeStatus
                ? `${driverLabel(volumeStatus.driver.kind)}${volumeStatus.driver.installed ? '（已安装）' : volumeStatus.driver.kind === 'missing' ? '（未安装）' : '（挂载暂不可用）'}`
                : '—'}
            </span>
          }
        >
          {volumeStatus && !volumeStatus.driver.installed && volumeStatus.driver.kind === 'fuse-t' && volumeStatus.driver.detail && (
            <div style={{ fontSize: 13 }}>{volumeStatus.driver.detail}</div>
          )}
          {volumeStatus && !volumeStatus.driver.installed && volumeStatus.driver.kind !== 'fuse-t' && (
            <div style={{ fontSize: 13 }}>
              <div>
                装 macFUSE：去 macFUSE 官网下载安装包；macFUSE 5 是系统扩展，在“系统设置 → 隐私与安全”里放行开发者 Benjamin Fleischer 即可，不用进恢复模式，装完重启 ZyDrive。{volumeStatus.driver.detail ? ` ${volumeStatus.driver.detail}` : ''}
              </div>
            </div>
          )}
        </Row>
      </>
    )}
    </section>
  )
}
