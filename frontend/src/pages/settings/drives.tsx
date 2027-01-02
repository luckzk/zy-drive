// SPDX-License-Identifier: MIT
// Settings drives 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Mount, MountQuota } from '../../rpc'
import { formatSize, isOAuthProvider, mountStatusLabel, providerLabel } from '../../lib/format'
import { t, type Lang } from '../../lib/i18n'
import { Skeleton, staggerStyle } from '../../components/motion'
import QuotaBar from '../../components/QuotaBar'
import { BrandLogo, IconPencil, IconRefresh, IconRotate, IconTrash } from '../../components/icons'
import { SectionHead } from './shared'
import { mountListView } from '../../lib/mountList'
import Dialog from '../../components/Dialog'

export function DrivesSection({
  deletingMountId,
  lang,
  loadMounts,
  mounts,
  mountsError,
  mountsLoading,
  pendingMountIds = [],
  onAddMount,
  onReauth,
  quotas,
  reauthTarget,
  removeMount,
  resetRootDialog,
  retestMount,
  setDeletingMountId,
  setEditingRoot,
  setReauthTarget,
  setRootBucket,
  setRootError,
  setRootPrefix,
  testMountMsg,
  testingMountId,
}: {
  deletingMountId: string | null
  lang: Lang
  loadMounts: () => Promise<void>
  mounts: Mount[]
  mountsError: string | null
  mountsLoading: boolean
  // 还没确认的种子行：标「更新中」，不假装状态已确认。
  pendingMountIds?: string[]
  onAddMount: () => void
  onReauth: (m: Mount) => void
  quotas: Record<string, MountQuota> | undefined
  reauthTarget: Mount | null
  removeMount: (m: Mount) => Promise<void>
  resetRootDialog: () => void
  retestMount: (m: Mount) => Promise<void>
  setDeletingMountId: React.Dispatch<React.SetStateAction<string | null>>
  setEditingRoot: React.Dispatch<React.SetStateAction<Mount | null>>
  setReauthTarget: React.Dispatch<React.SetStateAction<Mount | null>>
  setRootBucket: React.Dispatch<React.SetStateAction<string>>
  setRootError: React.Dispatch<React.SetStateAction<string | null>>
  setRootPrefix: React.Dispatch<React.SetStateAction<string>>
  testMountMsg: Record<string, { ok: boolean; text: string }>
  testingMountId: string | null
}) {
  const view = mountListView(mounts.length, mountsLoading, mountsError)
  return (
    <section className="settings-card">
    <SectionHead section="drives" title={t(lang, 'drives')} desc="已添加的网盘：查看状态、更新凭证、重新测试未验证的，或移除。" />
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
      <div className="empty">
        <h2>还没有添加网盘</h2>
        <p>添加一个网盘后，就能在这里浏览、更新凭证或移除它。</p>
        <button className="btn-primary" onClick={onAddMount}>
          添加网盘
        </button>
      </div>
    ) : (
      <>
      {(view.updating || view.staleError) && (
        <p className="muted" style={{ fontSize: 13, margin: '0 0 8px' }}>
          {view.staleError ? `网盘列表刷新失败，先显示上次的：${mountsError}` : '网盘列表更新中…'}
        </p>
      )}
      {mounts.map((m, i) => (
        <div key={m.id} className="agent-row stagger-item" style={staggerStyle(i)}>
          <div className="agent-main">
            <div className="agent-name" style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
              <span className={m.status === 'ok' ? 'dot dot-green' : 'dot dot-red'} />
              <BrandLogo provider={m.provider} endpointHost={m.endpointHost} size={18} />
              {m.displayName}
              <span className="badge badge-indigo" style={{ marginLeft: 8 }}>
                {providerLabel(m.provider)}
              </span>
              {m.status === 'auth_expired' && (
                <span className="badge badge-amber" style={{ marginLeft: 8 }}>
                  授权过期
                </span>
              )}
              {m.status === 'error' && (
                <span className="badge badge-red" style={{ marginLeft: 8 }}>
                  异常
                </span>
              )}
              {!m.verified && (
                <span className="badge badge-amber" style={{ marginLeft: 8 }}>
                  未验证
                </span>
              )}
              {pendingMountIds.includes(m.id) && (
                <span className="badge" style={{ marginLeft: 8 }}>
                  更新中…
                </span>
              )}
            </div>
            <div className="agent-meta">
              {providerLabel(m.provider)}
              {m.group ? ` · 分组“${m.group}”` : ''}
              {mountStatusLabel(m.status, m.provider) ? ` · ${mountStatusLabel(m.status, m.provider)}` : ''}
              {m.rootLabel || m.rootRef ? ` · ${m.rootLabel || m.rootRef}` : ''}
              {m.workspaceLabel ? ` · ${m.workspaceLabel}` : ''}
              {/* v0.72.10: 单文件上限（Caps.maxFileSize，有值才显示；
                  上传超限后端入队前已拦截并给人话原因）。 */}
              {m.caps.maxFileSize > 0 ? ` · 单文件上限 ${formatSize(m.caps.maxFileSize)}` : ''}
            </div>
            {testMountMsg[m.id] && (
              <div className={`test-result${testMountMsg[m.id].ok ? '' : ' test-result-error'}`}>
                {testMountMsg[m.id].ok ? '✓ ' : '✕ '}
                {testMountMsg[m.id].text}
              </div>
            )}
            {quotas?.[m.id] && !quotas[m.id].error && <QuotaBar quota={quotas[m.id]} />}
            {quotas?.[m.id]?.error && (
              <div style={{ fontSize: 13, marginTop: 4 }}>
                容量暂不可用：{quotas[m.id].error}
              </div>
            )}
            {m.loadError && (
              <div style={{ fontSize: 13, marginTop: 4, color: 'var(--danger)' }}>
                启动加载失败：{m.loadError}
              </div>
            )}
            {reauthTarget?.id === m.id && (
              <div style={{ fontSize: 13, marginTop: 4 }}>
                正在更新凭证：走完后还是这个网盘，同步任务、分组和缓存都在，不会新建一个盘。
              </div>
            )}
          </div>
          {(!m.verified || m.loadError) && (
            <button className="icon-btn" title="重新测试" aria-label="重新测试" disabled={testingMountId === m.id || pendingMountIds.includes(m.id)} onClick={() => void retestMount(m)}>
              <span className={testingMountId === m.id ? 'spin' : undefined} style={{ display: 'inline-flex' }}>
                <IconRefresh size={18} />
              </span>
            </button>
          )}
          <button
            className="icon-btn"
            title={isOAuthProvider(m.provider) ? '重新授权' : m.provider === 'cloud189' ? '重新扫码' : '重新填写凭证'}
            aria-label={isOAuthProvider(m.provider) ? '重新授权' : m.provider === 'cloud189' ? '重新扫码' : '重新填写凭证'}
            disabled={pendingMountIds.includes(m.id)}
            onClick={() => {
              setReauthTarget(m)
              onReauth(m)
            }}
          >
            <IconRotate size={18} />
          </button>
          {m.provider === 's3' && (
            <button
              className="icon-btn"
              title="修改桶 / 前缀"
              aria-label="修改桶 / 前缀"
              disabled={pendingMountIds.includes(m.id)}
              onClick={() => {
                // 当前桶/前缀从显示用的 rootLabel 里拆出来
                // （"bucket" 或 "bucket/prefix"）；凭证不动。
                const label = m.rootLabel || m.rootRef || ''
                const slash = label.indexOf('/')
                resetRootDialog()
                setEditingRoot(m)
                setRootBucket(slash === -1 ? label : label.slice(0, slash))
                setRootPrefix(slash === -1 ? '' : label.slice(slash + 1))
                setRootError(null)
              }}
            >
              <IconPencil size={18} />
            </button>
          )}
          {deletingMountId === m.id ? (
            <>
              <button className="btn-danger btn-sm" onClick={() => void removeMount(m)}>
                确认删除？
              </button>
              <button className="btn btn-sm" onClick={() => setDeletingMountId(null)}>
                {t(lang, 'cancel')}
              </button>
            </>
          ) : (
            <button className="icon-btn" title={t(lang, 'delete')} aria-label={t(lang, 'delete')} style={{ color: 'var(--danger)' }} disabled={pendingMountIds.includes(m.id)} onClick={() => setDeletingMountId(m.id)}>
              <IconTrash size={18} />
            </button>
          )}
        </div>
      ))}
      </>
    )}
    {mounts.length > 0 && (
      <p className="muted" style={{ fontSize: 13, margin: '12px 0 0' }}>
        删除网盘只删本机的记录和保存的凭证，不会删除云端 / 本地文件夹里的文件。
      </p>
    )}
    </section>
  )
}

export function RootDialog({
  editingRoot,
  lang,
  requestRootDialogClose,
  rootBucket,
  rootBusy,
  rootDialogClosing,
  rootError,
  rootPrefix,
  saveRoot,
  setRootBucket,
  setRootPrefix,
}: {
  editingRoot: Mount | null
  lang: Lang
  requestRootDialogClose: () => void
  rootBucket: string
  rootBusy: boolean
  rootDialogClosing: boolean
  rootError: string | null
  rootPrefix: string
  saveRoot: () => Promise<void>
  setRootBucket: React.Dispatch<React.SetStateAction<string>>
  setRootPrefix: React.Dispatch<React.SetStateAction<string>>
}) {
  return (
    <>
    {editingRoot && (
      <Dialog
        closing={rootDialogClosing}
        busy={rootBusy}
        dirty={(() => {
          // 打开时桶/前缀从 rootLabel 拆出预填（见 DrivesSection
          // 的修改按钮），与预填一致不算草稿，改了才算。
          const label = editingRoot.rootLabel || editingRoot.rootRef || ''
          const slash = label.indexOf('/')
          const initialBucket = slash === -1 ? label : label.slice(0, slash)
          const initialPrefix = slash === -1 ? '' : label.slice(slash + 1)
          return rootBucket !== initialBucket || rootPrefix !== initialPrefix
        })()}
        dirtyMessage="桶/前缀的修改还没保存，关掉就会丢掉。原来的设置不受影响。"
        onClose={requestRootDialogClose}
      >
        {(guardedClose) => (
        <div className={`dialog${rootDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>修改桶 / 前缀</h1>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            改“{editingRoot.displayName}”挂载的桶和范围。只改桶和前缀，不碰 AccessKey / SecretKey；保存前会先连一次新桶根目录，通了才保存，不通不改。
          </p>
          <div className="field">
            <label>桶名（Bucket）</label>
            <input className="input" value={rootBucket} onChange={(e) => setRootBucket(e.target.value)} placeholder="例如：my-backup" />
          </div>
          <div className="field">
            <label>桶内前缀（可选）</label>
            <input className="input" value={rootPrefix} onChange={(e) => setRootPrefix(e.target.value)} placeholder="例如：photos/2024" />
            <div className="hint">留空 = 整个桶。只填桶里面的子文件夹，例如 photos/2024，不要把桶名再填一遍。</div>
          </div>
          {rootError && <div className="error-box">{rootError}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={rootBusy} onClick={guardedClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn-primary" disabled={rootBusy} onClick={() => void saveRoot()}>
              {rootBusy ? '测试中…' : '测试并保存'}
            </button>
          </div>
        </div>
        )}
      </Dialog>
    )}
    </>
  )
}
