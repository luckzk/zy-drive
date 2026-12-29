// SPDX-License-Identifier: MIT
// Settings search 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Mount, Settings } from '../../mygo'
import { Skeleton, staggerStyle } from '../../components/motion'
import { BrandLogo } from '../../components/icons'
import { SectionHead, Switch, Row } from './shared'
import { mountListView } from '../../lib/mountList'

export function SearchSection({
  changeMountSearchLive,
  changeSearchLive,
  mountSearchLiveValue,
  mountSearchMsg,
  mounts,
  mountsError,
  mountsLoading,
  pendingMountIds = [],
  onAddMount,
  saved,
  searchLive,
  settingsLoading,
}: {
  changeMountSearchLive: (m: Mount, next: boolean) => Promise<void>
  changeSearchLive: (next: boolean) => Promise<void>
  mountSearchLiveValue: (m: Mount) => boolean
  mountSearchMsg: Record<string, string>
  mounts: Mount[]
  mountsError: string | null
  mountsLoading: boolean
  pendingMountIds?: string[]
  onAddMount: () => void
  saved: Settings | null
  searchLive: boolean
  settingsLoading: boolean
}) {
  const view = mountListView(mounts.length, mountsLoading, mountsError)
  return (
    <section className="settings-card">
    <SectionHead section="search" title="跨盘实时搜索" desc="打开时，命令面板一次搜全部网盘：先问各家实时搜索，问不到的用本地文件名索引补。只搜文件名，不搜文件内容。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载搜索设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        {/* v0.21.0 跨盘实时搜索（roadmap §21），v0.28.0 从通用搬到搜索单开一节：总开关 + 每盘
            开关清单。总开关关了清单收起，只留一句说明，不留
            死开关；S3 / 本地 / MEGA 没有服务端搜索，只写
            “仅本地索引”，不给开关。 */}
        <Row
          title="总开关"
          desc="切换后立即保存。关了只搜本地索引。"
          control={<Switch checked={searchLive} onChange={() => void changeSearchLive(!searchLive)} label="跨盘实时搜索" />}
        >
          {!searchLive ? (
            <p className="muted" style={{ margin: '0 0 4px' }}>
              已关：现在只搜本地索引。打开总开关后，可以再按网盘单独开关。
            </p>
          ) : view.kind === 'skeleton' ? (
            <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载网盘列表">
              <Skeleton height={36} width="80%" />
              <Skeleton height={36} width="60%" />
            </div>
          ) : view.kind === 'error' ? (
            <div className="error-box">{mountsError}</div>
          ) : view.kind === 'empty' ? (
            <>
              <p className="muted" style={{ margin: '0 0 12px' }}>还没有网盘：先添加网盘，这里才会列出能实时搜索的云盘。</p>
              <button className="btn-primary" onClick={onAddMount}>
                添加网盘
              </button>
            </>
          ) : (
            <>
              <p className="muted" style={{ margin: '0 0 8px' }}>支持实时搜索的云盘：{view.staleError ? `（列表刷新失败，先显示上次的）` : view.updating ? '（更新中…）' : ''}</p>
              {mounts.map((m) => {
                const indexOnly = m.provider === 's3' || m.provider === 'local' || m.provider === 'mega'
                return (
                  <div key={m.id} className="agent-row">
                    <div className="agent-main">
                      <div className="agent-name" style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                        <BrandLogo provider={m.provider} endpointHost={m.endpointHost} size={18} />
                        {m.displayName}
                        {pendingMountIds.includes(m.id) && (
                          <span className="badge" style={{ marginLeft: 8 }}>
                            更新中…
                          </span>
                        )}
                      </div>
                      {indexOnly ? (
                        <div className="agent-meta">仅本地索引（没有服务端搜索）</div>
                      ) : (
                        <div className="agent-meta">实时搜索{ mountSearchLiveValue(m) ? '开' : '关：只走本地索引'}</div>
                      )}
                      {mountSearchMsg[m.id] && <div className="error-box" style={{ marginTop: 8, marginBottom: 0 }}>{mountSearchMsg[m.id]}</div>}
                    </div>
                    {!indexOnly && (
                      <Switch
                        checked={mountSearchLiveValue(m)}
                        disabled={pendingMountIds.includes(m.id)}
                        onChange={() => void changeMountSearchLive(m, !mountSearchLiveValue(m))}
                        label={`${m.displayName}实时搜索`}
                      />
                    )}
                  </div>
                )
              })}
            </>
          )}
        </Row>
      </>
    )}
    </section>
  )
}
