// SPDX-License-Identifier: MIT
// Settings agent 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Agent } from '../../rpc'
import { formatTime } from '../../lib/format'
import { t, type Lang } from '../../lib/i18n'
import { Skeleton, staggerStyle } from '../../components/motion'
import SearchableSelect from '../../components/SearchableSelect'
import { IconCheck, IconPencil, IconRefresh, IconTrash } from '../../components/icons'
import { SectionHead } from './shared'
import Dialog from '../../components/Dialog'

export function AgentSection({
  agents,
  agentsError,
  agentsLoading,
  deletingId,
  lang,
  removeAgent,
  setDefaultAgent,
  setDeletingId,
  startAdd,
  startEdit,
  startExportBundle,
  testAgent,
  testMsg,
  testingId,
}: {
  agents: Agent[]
  agentsError: string | null
  agentsLoading: boolean
  deletingId: string | null
  lang: Lang
  removeAgent: (a: Agent) => Promise<void>
  setDefaultAgent: (id: string) => Promise<void>
  setDeletingId: React.Dispatch<React.SetStateAction<string | null>>
  startAdd: () => void
  startEdit: (a: Agent) => void
  startExportBundle: () => void
  testAgent: (a: Agent) => Promise<void>
  testMsg: Record<string, { ok: boolean; text: string }>
  testingId: string | null
}) {
  return (
    <section className="settings-card">
    <SectionHead
      section="agent"
      title={t(lang, 'agent')}
      desc="Agent 是跑在服务器上的执行端：桌面配好同步任务后，Agent 在服务器上跑，文件不经过这台电脑。本地文件夹的任务只能在本机跑。点“立即同步”时，任务配置和用到的网盘凭证会自动推过去，不用导文件、不用口令。"
      action={
        <button className="btn-primary btn-sm" onClick={startAdd}>
          添加 Agent
        </button>
      }
    />
    {agentsError && <div className="error-box">{agentsError}</div>}

    {agentsLoading ? (
      <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载 Agent">
        {[0, 1].map((i) => (
          <div key={i} className="agent-row">
            <div className="agent-main">
              <Skeleton height={14} width={160} />
              <div style={{ marginTop: 6 }}>
                <Skeleton height={12} width={260} />
              </div>
            </div>
            <Skeleton height={28} width={72} />
          </div>
        ))}
      </div>
    ) : agents.length === 0 ? (
      <div className="empty">
        <h2>还没有配置 Agent</h2>
        <p>没有 Agent 也能用：同步任务在本机跑。想让任务在服务器上跑，先在服务器上起一个 zy-drive-agent，再点“添加 Agent”。</p>
      </div>
    ) : (
      agents.map((a, i) => (
        <div key={a.id} className="agent-row stagger-item" style={staggerStyle(i)}>
          <div className="agent-main">
            <div className="agent-name">
              <span className={a.online ? 'dot dot-green' : 'dot dot-grey'} />
              {a.name}
              {a.default && (
                <span className="badge badge-green" style={{ marginLeft: 8 }}>
                  默认
                </span>
              )}
              {!a.online && (
                <span className="badge" style={{ marginLeft: 8 }}>
                  离线
                </span>
              )}
            </div>
            <div className="agent-meta">
              {a.address}
              {a.version ? ` · 版本 ${a.version}` : ''}
              {a.protocolVersion ? ` · 协议 ${a.protocolVersion}` : ''}
              {` · 运行中 ${a.jobsRunning} 个任务`}
              {a.lastHeartbeat ? ` · 上次心跳 ${formatTime(a.lastHeartbeat)}` : ' · 还没有心跳'}
            </div>
            {testMsg[a.id] && (
              <div className={`test-result${testMsg[a.id].ok ? '' : ' test-result-error'}`}>
                {testMsg[a.id].ok ? '✓ ' : '✕ '}
                {testMsg[a.id].text}
              </div>
            )}
          </div>
          <button className="icon-btn" title="测试连接" aria-label="测试连接" disabled={testingId === a.id} onClick={() => void testAgent(a)}>
            <span className={testingId === a.id ? 'spin' : undefined} style={{ display: 'inline-flex' }}>
              <IconRefresh size={18} />
            </span>
          </button>
          {!a.default && (
            <button className="icon-btn" title="设为默认" aria-label="设为默认" onClick={() => void setDefaultAgent(a.id)}>
              <IconCheck size={18} />
            </button>
          )}
          <button className="icon-btn" title={t(lang, 'edit')} aria-label={t(lang, 'edit')} onClick={() => startEdit(a)}>
            <IconPencil size={18} />
          </button>
          {deletingId === a.id ? (
            <>
              <button className="btn-danger btn-sm" onClick={() => void removeAgent(a)}>
                {t(lang, 'confirmDelete')}
              </button>
              <button className="btn btn-sm" onClick={() => setDeletingId(null)}>
                {t(lang, 'cancel')}
              </button>
            </>
          ) : (
            <button className="icon-btn" title={t(lang, 'delete')} aria-label={t(lang, 'delete')} style={{ color: 'var(--danger)' }} onClick={() => setDeletingId(a.id)}>
              <IconTrash size={18} />
            </button>
          )}
        </div>
      ))
    )}
    {agents.length > 0 && (
      <p style={{ margin: '12px 0 0', fontSize: 13 }}>
        <button
          type="button"
          onClick={startExportBundle}
          style={{ padding: 0, background: 'none', border: 'none', cursor: 'pointer', fontSize: 13, color: 'var(--accent)', textDecoration: 'underline', textUnderlineOffset: 2 }}
        >
          备份导出配置包（底层格式）
        </button>
      </p>
    )}
    </section>
  )
}

export function AgentDialog({
  agentBusy,
  agentDialogClosing,
  agentFormError,
  editing,
  formAddress,
  formName,
  formToken,
  lang,
  requestAgentDialogClose,
  saveAgentForm,
  setFormAddress,
  setFormName,
  setFormToken,
}: {
  agentBusy: boolean
  agentDialogClosing: boolean
  agentFormError: string | null
  editing: Agent | null
  formAddress: string
  formName: string
  formToken: string
  lang: Lang
  requestAgentDialogClose: () => void
  saveAgentForm: () => Promise<void>
  setFormAddress: React.Dispatch<React.SetStateAction<string>>
  setFormName: React.Dispatch<React.SetStateAction<string>>
  setFormToken: React.Dispatch<React.SetStateAction<string>>
}) {
  return (
    <>
    {editing && (
      <Dialog
        closing={agentDialogClosing}
        busy={agentBusy}
        dirty={
          formName !== editing.name ||
          formAddress !== editing.address ||
          formToken.trim() !== ''
        }
        dirtyMessage="Agent 的修改还没保存，关掉就会丢掉。"
        onClose={requestAgentDialogClose}
      >
        {(guardedClose) => (
        <div className={`dialog${agentDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>{editing.id ? '编辑 Agent' : '添加 Agent'}</h1>
          <div className="field">
            <label>名字</label>
            <input className="input" value={formName} onChange={(e) => setFormName(e.target.value)} placeholder="例如：家里的服务器" />
          </div>
          <div className="field">
            <label>地址</label>
            <input
              className="input"
              value={formAddress}
              onChange={(e) => setFormAddress(e.target.value)}
              placeholder="例如：192.168.1.10:8080 或 agent.example.com"
            />
            <div className="hint">填 Agent 的 HTTP 地址，不用加 http:// 也行。测试连接调的是这个地址的 /api/health，不需要 Token。</div>
            <div className="hint">已部署好域名的 Agent 直接填自己的域名，例如 https://agent.example.com；没域名才用 SSH 转发，填本机转发的地址，如 http://127.0.0.1:18080。</div>
          </div>
          <div className="field">
            <label>API Token（Agent 启动时配的 ZY_DRIVE_AGENT_TOKEN）{editing.id ? '' : ' · 必填'}</label>
            <input
              className="input"
              type="password"
              autoComplete="off"
              value={formToken}
              onChange={(e) => setFormToken(e.target.value)}
              placeholder={editing.id ? '留空 = 不改已保存的令牌' : '必填：Agent 启动时配的令牌'}
            />
            <div className="hint">只填令牌值，不要带 ZY_DRIVE_AGENT_TOKEN=。推送任务、立即同步、拉运行记录都要用它。令牌存在本机、加密保存；服务器上改了令牌后，这里也要改成一样的。任务配置和凭证会自动推过去，不用导文件。</div>
          </div>
          {agentFormError && <div className="error-box">{agentFormError}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={agentBusy} onClick={guardedClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn-primary" disabled={agentBusy} onClick={() => void saveAgentForm()}>
              {t(lang, 'save')}
            </button>
          </div>
        </div>
        )}
      </Dialog>
    )}
    </>
  )
}

export function ExportDialog({
  agents,
  doExportBundle,
  exportBusy,
  exportDialog,
  exportDialogClosing,
  exportError,
  exportPass,
  lang,
  requestExportDialogClose,
  setExportDialog,
  setExportError,
  setExportPass,
}: {
  agents: Agent[]
  doExportBundle: () => Promise<void>
  exportBusy: boolean
  exportDialog: { agentId: string } | null
  exportDialogClosing: boolean
  exportError: string | null
  exportPass: string
  lang: Lang
  requestExportDialogClose: () => void
  setExportDialog: React.Dispatch<React.SetStateAction<{ agentId: string } | null>>
  setExportError: React.Dispatch<React.SetStateAction<string | null>>
  setExportPass: React.Dispatch<React.SetStateAction<string>>
}) {
  return (
    <>
    {exportDialog && (
      <Dialog
        closing={exportDialogClosing}
        busy={exportBusy}
        dirty={exportPass !== ''}
        dirtyMessage="配置包还没导出，已输入的口令关掉就会清掉，要重新输入。"
        onClose={requestExportDialogClose}
      >
        {(guardedClose) => (
        <div className={`dialog${exportDialogClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
          <h1>备份导出配置包</h1>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            底层格式的备份：该 Agent 的任务 + 用到的网盘凭证，加密打包后自己拷到服务器上导入。平时不用导——配对后桌面直推，任务配置和凭证会自动过去。
          </p>
          <div className="field">
            <label>Agent</label>
            <SearchableSelect
              value={exportDialog.agentId}
              onChange={(v) => setExportDialog({ agentId: v })}
              ariaLabel="Agent"
              showLabel
              options={agents.map((a) => ({ value: a.id, label: a.name }))}
            />
          </div>
          <div className="field">
            <label>配置包口令（至少 8 位）</label>
            <input
              className="input"
              type="password"
              autoComplete="off"
              placeholder="配置包口令（至少 8 位）"
              value={exportPass}
              onChange={(e) => {
                setExportPass(e.target.value)
                setExportError(null)
              }}
            />
            <div className="hint">导入时要输这个口令。把导出的文件拷到服务器，跑 <code>zy-drive-agent import --file &lt;文件&gt;</code>（口令交互输入或经 ZY_DRIVE_BUNDLE_PASSPHRASE），再启动 Agent。</div>
          </div>
          {exportError && <div className="error-box">{exportError}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={exportBusy} onClick={guardedClose}>
              {t(lang, 'cancel')}
            </button>
            <button className="btn-primary" disabled={exportBusy} onClick={() => void doExportBundle()}>
              {exportBusy ? '导出中…' : '导出'}
            </button>
          </div>
        </div>
        )}
      </Dialog>
    )}
    </>
  )
}
