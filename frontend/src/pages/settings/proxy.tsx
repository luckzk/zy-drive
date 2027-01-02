// SPDX-License-Identifier: MIT
// Settings proxy 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Mount, ProxyEntry } from '../../rpc'
import { providerLabel } from '../../lib/format'
import { t, type Lang } from '../../lib/i18n'
import { Skeleton, staggerStyle } from '../../components/motion'
import { BrandLogo, IconPencil, IconRefresh, IconTrash } from '../../components/icons'
import { SectionHead, Row, type QuickAddCandidate } from './shared'
import ZySelect from '../../components/ZySelect'
import { mountListView, mountProxyNotice } from '../../lib/mountList'
import Dialog from '../../components/Dialog'

export function ProxySection({
  changeMountProxy,
  effectiveProxyLabel,
  lang,
  loadMounts,
  loadProxies,
  mountProxyBusy,
  mountProxyDraft,
  mountProxyMsg,
  mounts,
  mountsError,
  mountsLoading,
  mountsFresh = true,
  pendingMountIds = [],
  onAddMount,
  openProxyTestDialog,
  proxies,
  proxiesError,
  proxiesLoading,
  proxyRowResults,
  proxySelectValue,
  quickAddBusy,
  quickAddError,
  quickAddProxy,
  quickAddVisible,
  resetDeleteProxyDialog,
  setDeleteProxyError,
  setDeletingProxy,
  startAddProxy,
  startEditProxy,
}: {
  changeMountProxy: (m: Mount, next: string) => Promise<void>
  effectiveProxyLabel: (m: Mount) => string
  lang: Lang
  loadMounts: () => Promise<void>
  loadProxies: () => Promise<void>
  mountProxyBusy: Record<string, boolean>
  mountProxyDraft: Record<string, string>
  mountProxyMsg: Record<string, string>
  mounts: Mount[]
  mountsError: string | null
  mountsLoading: boolean
  mountsFresh?: boolean
  pendingMountIds?: string[]
  onAddMount: () => void
  openProxyTestDialog: (proxyRef: string, title: string) => void
  proxies: ProxyEntry[]
  proxiesError: string | null
  proxiesLoading: boolean
  proxyRowResults: Record<string, { ok: boolean; detail: string }>
  proxySelectValue: (m: Mount) => string
  quickAddBusy: Record<string, boolean>
  quickAddError: string | null
  quickAddProxy: (c: QuickAddCandidate) => Promise<void>
  quickAddVisible: QuickAddCandidate[]
  resetDeleteProxyDialog: () => void
  setDeleteProxyError: React.Dispatch<React.SetStateAction<string | null>>
  setDeletingProxy: React.Dispatch<React.SetStateAction<ProxyEntry | null>>
  startAddProxy: () => void
  startEditProxy: (p: ProxyEntry) => void
}) {
  const view = mountListView(mounts.length, mountsLoading, mountsError)
  // 防误改：种子行 proxyRef 恒为空（不进缓存），新鲜数据到
  // 达前/刷新失败时下拉禁用，见 mountProxyNotice。
  const proxyNotice = mountProxyNotice(mountsFresh, mountsLoading, mountsError)
  return (
    <section className="settings-card">
    <SectionHead section="proxy" title="代理" desc="代理列表 + 每个网盘走哪个代理：跟随全局、直连，或单独指一个已保存的代理。改完立即生效，不用重启；全局代理模式与手动地址在网络里。" />
    <Row title="代理列表" desc="下面的每盘都能单独指一个这里的代理（新建网盘时也能选）。删掉一个代理后，用它的网盘会回到跟随全局。">
      {proxiesLoading ? (
        <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载代理列表">
          <Skeleton height={36} width="80%" />
        </div>
      ) : proxiesError ? (
        <div className="error-box">
          {proxiesError}
          <div style={{ marginTop: 8 }}>
            <button className="btn btn-sm" onClick={() => void loadProxies()}>
              {t(lang, 'retry')}
            </button>
          </div>
        </div>
      ) : proxies.length === 0 ? (
        <p className="muted" style={{ margin: '0 0 12px' }}>还没有保存的代理：点“新增代理”加一个，网盘就能单独走它。</p>
      ) : (
        proxies.map((p) => (
          <div key={p.id} className="agent-row">
            <div className="agent-main">
              <div className="agent-name">
                {p.name}
                <span className="badge badge-purple" style={{ marginLeft: 8 }}>
                  {p.type}
                </span>
              </div>
              <div className="agent-meta">{p.addr}</div>
              {proxyRowResults[p.id] && (
                <div className={`test-result${proxyRowResults[p.id].ok ? '' : ' test-result-error'}`} style={{ marginBottom: 0 }}>
                  {proxyRowResults[p.id].ok ? '✓ ' : '✕ '}
                  {proxyRowResults[p.id].detail}
                </div>
              )}
            </div>
            <button className="icon-btn" title="测试" aria-label="测试" onClick={() => openProxyTestDialog(p.id, `测试代理“${p.name}”`)}>
              <IconRefresh size={18} />
            </button>
            <button className="icon-btn" title={t(lang, 'edit')} aria-label={t(lang, 'edit')} onClick={() => startEditProxy(p)}>
              <IconPencil size={18} />
            </button>
            <button
              className="icon-btn"
              title={t(lang, 'delete')}
              aria-label={t(lang, 'delete')}
              style={{ color: 'var(--danger)' }}
              onClick={() => {
                resetDeleteProxyDialog()
                setDeleteProxyError(null)
                setDeletingProxy(p)
              }}
            >
              <IconTrash size={18} />
            </button>
          </div>
        ))
      )}
      {!proxiesLoading && !proxiesError && quickAddVisible.length > 0 && (
        <>
          <p className="muted" style={{ margin: '0 0 8px' }}>
            还没进列表的代理，一键加入：
          </p>
          {quickAddVisible.map((c) => (
            <div key={c.key} className="agent-row">
              <div className="agent-main">
                <div className="agent-name">
                  {c.name}
                  <span className="badge badge-purple" style={{ marginLeft: 8 }}>
                    {c.type}
                  </span>
                </div>
                <div className="agent-meta">{c.addr}</div>
              </div>
              <button className="btn btn-sm" disabled={quickAddBusy[c.key]} onClick={() => void quickAddProxy(c)}>
                {quickAddBusy[c.key] ? '加入中…' : '加入列表'}
              </button>
            </div>
          ))}
          {quickAddError && <div className="error-box">{quickAddError}</div>}
        </>
      )}
      <button className="btn" onClick={startAddProxy}>
        新增代理
      </button>
    </Row>
    {view.kind === 'skeleton' ? (
      <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载网盘">
        {[0, 1].map((i) => (
          <div key={i} className="agent-row">
            <div className="agent-main">
              <Skeleton height={14} width={140} />
              <div style={{ marginTop: 6 }}>
                <Skeleton height={12} width={220} />
              </div>
            </div>
          </div>
        ))}
      </div>
    ) : view.kind === 'error' ? (
      <div className="error-box">
        {mountsError}
        <div style={{ marginTop: 8 }}>
          <button className="btn btn-sm" onClick={() => void loadMounts()}>
            {t(lang, 'retry')}
          </button>
        </div>
      </div>
    ) : view.kind === 'empty' ? (
      <>
        <p className="muted" style={{ margin: '0 0 12px' }}>还没有网盘：先添加网盘，这里才会列出每盘的代理选择。</p>
        <button className="btn-primary" onClick={onAddMount}>
          添加网盘
        </button>
      </>
    ) : (
      <>
        {proxyNotice.text && (
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', margin: '0 0 8px' }}>
            <span className="muted" style={{ fontSize: 13 }}>
              {proxyNotice.text}
            </span>
            {proxyNotice.retry && (
              <button className="btn btn-sm" style={{ width: 'fit-content' }} onClick={() => void loadMounts()}>
                {t(lang, 'retry')}
              </button>
            )}
          </div>
        )}
        {mounts.map((m) => (
          <div key={m.id} className="agent-row">
            <div className="agent-main">
              <div className="agent-name" style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                <BrandLogo provider={m.provider} endpointHost={m.endpointHost} size={18} />
                {m.displayName}
                <span className="badge badge-indigo" style={{ marginLeft: 8 }}>
                  {providerLabel(m.provider)}
                </span>
                {pendingMountIds.includes(m.id) && (
                  <span className="badge" style={{ marginLeft: 8 }}>
                    更新中…
                  </span>
                )}
              </div>
              <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 8, flexWrap: 'wrap' }}>
                <label htmlFor={`mount-proxy-${m.id}`} style={{ fontSize: 13 }}>
                  代理
                </label>
                <ZySelect
                  fit
                  id={`mount-proxy-${m.id}`}
                  ariaLabel={`${m.displayName} 的代理`}
                  style={{ minWidth: 140, maxWidth: 220 }}
                  disabled={mountProxyBusy[m.id] || proxyNotice.disabled}
                  value={mountProxyDraft[m.id] ?? proxySelectValue(m)}
                  onChange={(v) => void changeMountProxy(m, v)}
                  options={[
                    { value: '', label: '跟随全局' },
                    { value: 'direct', label: '直连' },
                    ...proxies.map((p) => ({ value: p.id, label: p.name })),
                  ]}
                />
                {mountProxyBusy[m.id] && (
                  <span className="muted" style={{ fontSize: 13 }}>
                    保存中…
                  </span>
                )}
              </div>
              {/* v0.54.0：每盘实际生效值（跟随全局时把全局当前
                  值展开，不用再去网络节对照）。 */}
              <div className="agent-meta" style={{ marginTop: 4 }}>
                {/* 新鲜数据到达前种子 proxyRef 是假的「跟随全
                    局」，实际生效值只能说还没读到，不编。 */}
                {mountsFresh
                  ? effectiveProxyLabel(m)
                  : mountsError
                    ? '实际生效：还没读到这个网盘现在的代理，刷新成功后显示'
                    : '实际生效：正在读取这个网盘现在的代理…'}
              </div>
              {mountProxyMsg[m.id] && (
                <div style={{ fontSize: 13, marginTop: 4, color: 'var(--danger)' }}>
                  {mountProxyMsg[m.id]}
                </div>
              )}
            </div>
          </div>
        ))}
        {!proxiesLoading && proxies.length === 0 && (
          <p className="muted" style={{ fontSize: 13, margin: '4px 0 0' }}>
            还没有添加代理：在上方代理列表里点“新增代理”，添加后这里就能给每个网盘单独选了。
          </p>
        )}
      </>
    )}
    </section>
  )
}

export function ProxyDialog({
  lang,
  proxyDialog,
  proxyDialogAddr,
  proxyDialogBusy,
  proxyDialogClosing,
  proxyDialogError,
  proxyDialogName,
  proxyDialogTestBusy,
  proxyDialogTestResult,
  proxyDialogTestUrl,
  proxyDialogType,
  requestProxyDialogClose,
  runProxyDialogTest,
  saveProxyDialog,
  setProxyDialogAddr,
  setProxyDialogName,
  setProxyDialogTestResult,
  setProxyDialogTestUrl,
  setProxyDialogType,
}: {
  lang: Lang
  proxyDialog: ProxyEntry | null
  proxyDialogAddr: string
  proxyDialogBusy: boolean
  proxyDialogClosing: boolean
  proxyDialogError: string | null
  proxyDialogName: string
  proxyDialogTestBusy: boolean
  proxyDialogTestResult: { ok: boolean; detail: string } | null
  proxyDialogTestUrl: string
  proxyDialogType: string
  requestProxyDialogClose: () => void
  runProxyDialogTest: () => Promise<void>
  saveProxyDialog: () => Promise<void>
  setProxyDialogAddr: React.Dispatch<React.SetStateAction<string>>
  setProxyDialogName: React.Dispatch<React.SetStateAction<string>>
  setProxyDialogTestResult: React.Dispatch<React.SetStateAction<{ ok: boolean; detail: string } | null>>
  setProxyDialogTestUrl: React.Dispatch<React.SetStateAction<string>>
  setProxyDialogType: React.Dispatch<React.SetStateAction<string>>
}) {
  return (
    <>
    {proxyDialog && (
      <Dialog
        closing={proxyDialogClosing}
        busy={proxyDialogBusy || proxyDialogTestBusy}
        dirty={
          proxyDialogName !== proxyDialog.name ||
          proxyDialogType !== proxyDialog.type ||
          proxyDialogAddr !== proxyDialog.addr
        }
        dirtyMessage="代理的修改还没保存，关掉就会丢掉。"
        onClose={requestProxyDialogClose}
      >
        {(guardedClose) => (
        <div className={`dialog${proxyDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>{proxyDialog.id ? '编辑代理' : '新增代理'}</h1>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            填好先点“测试”确认代理能连上网，再点“保存”；取消不保存。保存后可以在设置 → 代理里把某个网盘单独指给它。
          </p>
          <div className="field">
            <label>名称</label>
            <input
              className="input"
              placeholder="例如：家里的代理"
              autoComplete="off"
              value={proxyDialogName}
              onChange={(e) => {
                setProxyDialogName(e.target.value)
                setProxyDialogTestResult(null)
              }}
            />
          </div>
          <div className="field">
            <label>类型</label>
            <ZySelect
              fit
              ariaLabel="代理类型"
              style={{ minWidth: 160, maxWidth: 220 }}
              value={proxyDialogType}
              onChange={(v) => {
                setProxyDialogType(v)
                setProxyDialogTestResult(null)
              }}
              options={[
                { value: 'http', label: 'http' },
                { value: 'socks5', label: 'socks5' },
              ]}
            />
          </div>
          <div className="field">
            <label>地址</label>
            <input
              className="input"
              placeholder="例如：http://127.0.0.1:7890"
              autoComplete="off"
              value={proxyDialogAddr}
              onChange={(e) => {
                setProxyDialogAddr(e.target.value)
                setProxyDialogTestResult(null)
              }}
            />
          </div>
          <div className="field">
            <label>测试网址</label>
            <input
              className="input"
              placeholder="https://api.dropboxapi.com/oauth2/token"
              autoComplete="off"
              value={proxyDialogTestUrl}
              onChange={(e) => {
                setProxyDialogTestUrl(e.target.value)
                setProxyDialogTestResult(null)
              }}
            />
          </div>
          {proxyDialogError && <div className="error-box">{proxyDialogError}</div>}
          {proxyDialogTestResult && (
            <div className={`test-result${proxyDialogTestResult.ok ? '' : ' test-result-error'}`}>
              {proxyDialogTestResult.ok ? '✓ ' : '✕ '}
              {proxyDialogTestResult.detail}
            </div>
          )}
          <div className="dialog-actions">
            <button className="btn" disabled={proxyDialogBusy || proxyDialogTestBusy} onClick={guardedClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn" disabled={proxyDialogBusy || proxyDialogTestBusy} onClick={() => void runProxyDialogTest()}>
              {proxyDialogTestBusy ? '测试中…' : '测试'}
            </button>
            <button className="btn-primary" disabled={proxyDialogBusy || proxyDialogTestBusy} onClick={() => void saveProxyDialog()}>
              {proxyDialogBusy ? '保存中…' : '保存'}
            </button>
          </div>
        </div>
        )}
      </Dialog>
    )}
    </>
  )
}

export function ProxyTestDialog({
  lang,
  proxyTestDialog,
  proxyTestDialogBusy,
  proxyTestDialogClosing,
  proxyTestDialogError,
  proxyTestDialogResult,
  proxyTestDialogUrl,
  requestProxyTestDialogClose,
  runProxyTestInDialog,
  setProxyTestDialogError,
  setProxyTestDialogUrl,
}: {
  lang: Lang
  proxyTestDialog: { proxyRef: string; title: string } | null
  proxyTestDialogBusy: boolean
  proxyTestDialogClosing: boolean
  proxyTestDialogError: string | null
  proxyTestDialogResult: { ok: boolean; detail: string } | null
  proxyTestDialogUrl: string
  requestProxyTestDialogClose: () => void
  runProxyTestInDialog: () => Promise<void>
  setProxyTestDialogError: React.Dispatch<React.SetStateAction<string | null>>
  setProxyTestDialogUrl: React.Dispatch<React.SetStateAction<string>>
}) {
  return (
    <>
    {proxyTestDialog && (
      <Dialog closing={proxyTestDialogClosing} busy={proxyTestDialogBusy} onClose={requestProxyTestDialogClose}>
        <div className={`dialog${proxyTestDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>{proxyTestDialog.title}</h1>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            向这个网址发一次请求：通了就说明代理能连上网盘服务；不通会写清是代理本身没起来、还是代理连不上对方。
          </p>
          <div className="field">
            <label>测试网址</label>
            <input
              className="input"
              placeholder="https://api.dropboxapi.com/oauth2/token"
              autoComplete="off"
              value={proxyTestDialogUrl}
              onChange={(e) => {
                setProxyTestDialogUrl(e.target.value)
                setProxyTestDialogError(null)
              }}
            />
          </div>
          {proxyTestDialogError && <div className="error-box">{proxyTestDialogError}</div>}
          {proxyTestDialogResult && (
            <div className={`test-result${proxyTestDialogResult.ok ? '' : ' test-result-error'}`}>
              {proxyTestDialogResult.ok ? '✓ ' : '✕ '}
              {proxyTestDialogResult.detail}
            </div>
          )}
          <div className="dialog-actions">
            <button className="btn" disabled={proxyTestDialogBusy} onClick={requestProxyTestDialogClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn-primary" disabled={proxyTestDialogBusy} onClick={() => void runProxyTestInDialog()}>
              {proxyTestDialogBusy ? '测试中…' : '测试'}
            </button>
          </div>
        </div>
      </Dialog>
    )}
    </>
  )
}

export function DeleteProxyDialog({
  confirmDeleteProxy,
  deleteProxyBusy,
  deleteProxyDialogClosing,
  deleteProxyError,
  deletingProxy,
  lang,
  requestDeleteProxyDialogClose,
}: {
  confirmDeleteProxy: () => Promise<void>
  deleteProxyBusy: boolean
  deleteProxyDialogClosing: boolean
  deleteProxyError: string | null
  deletingProxy: ProxyEntry | null
  lang: Lang
  requestDeleteProxyDialogClose: () => void
}) {
  return (
    <>
    {deletingProxy && (
      <Dialog closing={deleteProxyDialogClosing} busy={deleteProxyBusy} onClose={requestDeleteProxyDialogClose}>
        <div className={`dialog${deleteProxyDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>删除代理“{deletingProxy.name}”？</h1>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            删掉后，用这个代理的网盘会回到跟随全局，不会删网盘、也不会动云端文件。
          </p>
          {deleteProxyError && <div className="error-box">{deleteProxyError}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={deleteProxyBusy} onClick={requestDeleteProxyDialogClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn-danger" disabled={deleteProxyBusy} onClick={() => void confirmDeleteProxy()}>
              {deleteProxyBusy ? '删除中…' : '确认删除'}
            </button>
          </div>
        </div>
      </Dialog>
    )}
    </>
  )
}
