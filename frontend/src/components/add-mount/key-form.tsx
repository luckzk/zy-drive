// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { AddMountInput, DrimeWorkspace, Mount, ProxyEntry } from '../../mygo'
import type { ProviderKind } from '../../lib/sharepoint'
import type { WizardStep } from './providers'
import SearchableSelect from '../SearchableSelect'
import { HelpTip } from './oauth'
import { ProxyField } from './oauth-forms'
import { S3_REGIONS, type ProviderOption } from './providers'
import { BrandLogo, IconCheck } from '../icons'
import {
  addedWorkspaceMounts,
  workspaceDisplayName,
  workspaceLabelForId,
  workspaceRoleLabel,
  type ExistingDrimeMount,
} from '../../lib/drimeWorkspace'

export function KeyProviderForm({
  provider,
  step,
  setStep,
  displayName,
  setDisplayName,
  group,
  setGroup,
  endpoint,
  setEndpoint,
  region,
  setRegion,
  bucket,
  setBucket,
  prefix,
  setPrefix,
  pathStyle,
  setPathStyle,
  accessKey,
  setAccessKey,
  secretKey,
  setSecretKey,
  cfAccountId,
  setCfAccountId,
  cfApiToken,
  setCfApiToken,
  publicDomain,
  setPublicDomain,
  accessToken,
  localPath,
  workspaceId,
  megaEmail,
  setMegaEmail,
  megaPassword,
  setMegaPassword,
  megaTwoFactor,
  setMegaTwoFactor,
  workspaces,
  wsLoading,
  wsError,
  wsManual,
  setWsManual,
  buckets,
  bucketLoading,
  bucketError,
  testState,
  testMsg,
  saving,
  error,
  formError,
  chosen,
  reauthMount,
  requestClose,
  fetchWorkspaces,
  selectWorkspace,
  existingDrime,
  resetBuckets,
  fetchBuckets,
  handlePickLocalFolder,
  testConnection,
  saveKeyMount,
  onDrimeTokenChange,
  drimeAccountId,
  selectedWsName,
  setLocalPath,
  testedKey,
  buildInput,
  proxyRef,
  setProxyRef,
  proxies,
  configPending = false,
}: {
  provider: ProviderKind | null
  step: WizardStep
  setStep: Dispatch<SetStateAction<WizardStep>>
  displayName: string
  setDisplayName: Dispatch<SetStateAction<string>>
  group: string
  setGroup: Dispatch<SetStateAction<string>>
  endpoint: string
  setEndpoint: Dispatch<SetStateAction<string>>
  region: string
  setRegion: Dispatch<SetStateAction<string>>
  bucket: string
  setBucket: Dispatch<SetStateAction<string>>
  prefix: string
  setPrefix: Dispatch<SetStateAction<string>>
  pathStyle: boolean
  setPathStyle: Dispatch<SetStateAction<boolean>>
  accessKey: string
  setAccessKey: Dispatch<SetStateAction<string>>
  secretKey: string
  setSecretKey: Dispatch<SetStateAction<string>>
  cfAccountId: string
  setCfAccountId: Dispatch<SetStateAction<string>>
  cfApiToken: string
  setCfApiToken: Dispatch<SetStateAction<string>>
  publicDomain: string
  setPublicDomain: Dispatch<SetStateAction<string>>
  accessToken: string
  localPath: string
  workspaceId: string
  megaEmail: string
  setMegaEmail: Dispatch<SetStateAction<string>>
  megaPassword: string
  setMegaPassword: Dispatch<SetStateAction<string>>
  megaTwoFactor: string
  setMegaTwoFactor: Dispatch<SetStateAction<string>>
  workspaces: DrimeWorkspace[] | null
  wsLoading: boolean
  wsError: string | null
  wsManual: boolean
  setWsManual: Dispatch<SetStateAction<boolean>>
  buckets: string[] | null
  bucketLoading: boolean
  bucketError: string | null
  testState: 'idle' | 'testing' | 'passed' | 'failed'
  testMsg: string | null
  saving: boolean
  error: string | null
  formError: string | null
  chosen: ProviderOption | null
  reauthMount: Mount | undefined
  requestClose: () => void
  fetchWorkspaces: () => Promise<void>
  selectWorkspace: (id: string) => void
  existingDrime: ExistingDrimeMount[]
  resetBuckets: () => void
  fetchBuckets: () => Promise<void>
  handlePickLocalFolder: () => Promise<void>
  testConnection: () => Promise<void>
  saveKeyMount: () => Promise<void>
  // Token edit clears the fetched list/account but keeps the
  // workspace selection (see AddMountDialog.onDrimeTokenChange).
  onDrimeTokenChange: (value: string) => void
  // Account the pasted token belongs to ("" = unknown): the
  // already-added greying is per account.
  drimeAccountId: string
  // Name of the kept selection when no list is on hand.
  selectedWsName: string
  setLocalPath: Dispatch<SetStateAction<string>>
  testedKey: string | null
  buildInput: () => AddMountInput
  proxyRef: string
  setProxyRef: Dispatch<SetStateAction<string>>
  proxies: ProxyEntry[]
  // 重授权现有设置（代理/公开域名/Cloudflare 账号）还没读
  // 到：这三项与保存/测试禁用，免得空值清掉原配置。
  configPending?: boolean
}) {
  return (
          <>
            <div className="dialog-body">
            {/* (C) one-page form: fields + test + save on the same
                page. No step 3 for S3 / Drime / local. */}
            <div className="field">
              <label>名字</label>
              <input className="input" placeholder="例如：工作 Drive、R2 备份" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
            </div>
            <div className="field">
              <label>分组（可选）</label>
              <input className="input" placeholder="例如：工作、个人，留空为“未分组”" value={group} onChange={(e) => setGroup(e.target.value)} />
            </div>
            <ProxyField step={step} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} disabled={configPending} />
            {provider === 's3' && (
              <>
                <div className="field">
                  <label>Endpoint（S3 兼容地址；用 Amazon S3 请留空）</label>
                  <input
                    className="input"
                    placeholder="R2 例：https://&lt;账号 ID&gt;.r2.cloudflarestorage.com；MinIO 例：http://192.168.1.10:9000"
                    value={endpoint}
                    onChange={(e) => {
                      setEndpoint(e.target.value)
                      resetBuckets()
                    }}
                  />
                </div>
                <div className="field">
                  <label>区域（Region）</label>
                  <SearchableSelect
                    value={region}
                    onChange={(v) => {
                      setRegion(v)
                      resetBuckets()
                    }}
                    options={S3_REGIONS}
                    placeholder="选择或输入区域，例如 us-east-1，R2 填 auto"
                    allowCustom
                    ariaLabel="区域"
                  />
                </div>
                <div className="field">
                  <label>桶名（Bucket）</label>
                  <div style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
                    <div style={{ flex: 1, minWidth: 0 }}>
                      <SearchableSelect
                        value={bucket}
                        onChange={setBucket}
                        options={(buckets ?? []).map((b) => ({ value: b, label: b }))}
                        placeholder="例如：my-backup，输字可筛"
                        allowCustom
                        ariaLabel="桶名"
                      />
                    </div>
                    <button
                      className="btn"
                      type="button"
                      disabled={bucketLoading || !accessKey.trim() || !secretKey.trim()}
                      onClick={() => void fetchBuckets()}
                      style={{ flexShrink: 0 }}
                    >
                      {bucketLoading ? '获取中…' : '获取 bucket 列表'}
                    </button>
                  </div>
                  {(!accessKey.trim() || !secretKey.trim()) && (
                    <div className="hint">先填 AccessKey 与 SecretKey，再点这里拉列表。</div>
                  )}
                  {buckets !== null && buckets.length > 0 && (
                    <div className="hint">
                      已列出 {buckets.length} 个 bucket，选一个或直接手输。
                    </div>
                  )}
                  {bucketError && (
                    <div className="error-box" style={{ marginTop: 8 }}>
                      {bucketError}
                    </div>
                  )}
                </div>
                <div className="field">
                  <label>桶内前缀（可选）</label>
                  <input className="input" placeholder="例如：photos/2024" value={prefix} onChange={(e) => setPrefix(e.target.value)} />
                  <div className="hint">留空 = 整个桶。只填桶里面的子文件夹，例如 photos/2024，不要把桶名再填一遍。</div>
                </div>
                <label style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 12 }}>
                  <input type="checkbox" checked={pathStyle} onChange={(e) => setPathStyle(e.target.checked)} />
                  路径风格地址（MinIO / 自建网关一般要勾上，R2 不用）
                </label>
                <div className="field">
                  <label>AccessKey</label>
                  <input
                    className="input"
                    autoComplete="off"
                    value={accessKey}
                    onChange={(e) => {
                      setAccessKey(e.target.value)
                      resetBuckets()
                    }}
                  />
                </div>
                <div className="field">
                  <label>SecretKey</label>
                  <input
                    className="input"
                    type="password"
                    autoComplete="off"
                    value={secretKey}
                    onChange={(e) => {
                      setSecretKey(e.target.value)
                      resetBuckets()
                    }}
                  />
                </div>
                <p className="muted">AccessKey / SecretKey 去哪里拿：AWS 在 IAM → 用户 → 安全凭证；R2 在 Cloudflare 控制台 → R2 → 管理 R2 API 令牌；MinIO 在控制台 → Access Keys。</p>
                {reauthMount && (
                  <p className="muted">AccessKey / SecretKey 留空 = 保持原凭证，只改下面的监控设置也可以直接保存。</p>
                )}
                <div className="field">
                  <label>公开访问域名（可选，S3/R2 图床）</label>
                  <input
                    className="input"
                    autoComplete="off"
                    placeholder="例如 img.example.com 或 pub-xxxx.r2.dev"
                    value={publicDomain}
                    disabled={configPending}
                    onChange={(e) => setPublicDomain(e.target.value)}
                  />
                  <div className="hint">
                    填了这个盘就能当图床：直链 = 域名 + 文件路径。桶需开启公开访问并绑定这个域名（R2 在桶设置里开公开访问或绑自定义域名），建议单独建一个桶放图床，不要把私人文件桶公开。
                  </div>
                </div>
                <div className="field">
                  <label>Cloudflare Account ID（可选，R2 免费额度监控）</label>
                  <input
                    className="input"
                    autoComplete="off"
                    placeholder="只对 Cloudflare R2 有效；清空 = 关闭监控"
                    value={cfAccountId}
                    disabled={configPending}
                    onChange={(e) => setCfAccountId(e.target.value)}
                  />
                </div>
                <div className="field">
                  <label>Cloudflare API Token（可选）</label>
                  <input
                    className="input"
                    type="password"
                    autoComplete="off"
                    placeholder={reauthMount?.hasCloudflareToken ? '已保存，留空不改' : '需要 Account Analytics Read 权限'}
                    value={cfApiToken}
                    onChange={(e) => setCfApiToken(e.target.value)}
                  />
                  <div className="hint">
                    填了就能在设置页看到 R2 本月存储、Class A / B 操作数占免费额度（10 GB / 100 万次 / 1000 万次）的百分比。Token 在 Cloudflare 控制台 → 我的个人资料 → API 令牌 里创建，权限只给 Account → Account Analytics → Read；S3 密钥本身查不到用量。
                  </div>
                </div>
              </>
            )}

            {provider === 'drime' && (
              <>
                <div className="notice-box" style={{ marginBottom: 12 }}>
                  个人访问令牌去哪里拿：Drime 设置 → Developers → Create token，权限选 All，令牌只显示一次、永不过期，复制下来粘贴到下面那栏。不用建应用、不用在浏览器里授权，直接粘贴就能用。
                </div>
                <div className="field">
                  <label>个人访问令牌（Access Token）</label>
                  <input className="input" type="password" autoComplete="off" value={accessToken} onChange={(e) => onDrimeTokenChange(e.target.value)} />
                </div>
                <div className="field">
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                    <label style={{ margin: 0 }}>工作区</label>
                    <span style={{ marginLeft: 'auto', display: 'flex', gap: 8 }}>
                      {workspaces && (
                        <button className="btn btn-sm" type="button" disabled={wsLoading || !accessToken.trim()} onClick={() => void fetchWorkspaces()}>
                          {wsLoading ? '获取中…' : '重新获取'}
                        </button>
                      )}
                      <button className="btn btn-sm" type="button" onClick={() => setWsManual(!wsManual)}>
                        {wsManual ? '收起手动输入' : '手动输入 ID'}
                      </button>
                    </span>
                  </div>
                  <div className="hint">这个令牌能看到的空间，选一个挂为网盘；每个空间是独立的文件和容量。</div>
                  {!workspaces ? (
                    <>
                      {workspaceId.trim() !== '' && (
                        <div className="notice-box" style={{ marginTop: 8 }}>
                          当前选择：{workspaceLabelForId(workspaceId, selectedWsName)}（ID {workspaceId.trim()}），重新获取列表可改。
                        </div>
                      )}
                      <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 8 }}>
                        <button className="btn" type="button" disabled={wsLoading || !accessToken.trim()} onClick={() => void fetchWorkspaces()}>
                          {wsLoading ? '获取中…' : '获取工作区列表'}
                        </button>
                        {!accessToken.trim() && <span className="hint" style={{ margin: 0 }}>先粘贴令牌，再点这里拉列表。</span>}
                      </div>
                      {wsLoading && (
                        <div aria-hidden="true" style={{ marginTop: 8, display: 'grid', gap: 8 }}>
                          <div className="ws-skeleton" />
                          <div className="ws-skeleton" />
                        </div>
                      )}
                      {wsError && (
                        <div className="error-box" style={{ marginTop: 8, display: 'flex', gap: 8, alignItems: 'center' }}>
                          <span style={{ flex: 1 }}>{wsError}</span>
                          <button className="btn btn-sm" type="button" disabled={wsLoading || !accessToken.trim()} onClick={() => void fetchWorkspaces()}>
                            重试
                          </button>
                        </div>
                      )}
                    </>
                  ) : (
                    <div style={{ marginTop: 8, opacity: wsLoading ? 0.6 : 1, display: 'grid', gap: 8 }}>
                      {(() => {
                        const added = addedWorkspaceMounts(existingDrime, reauthMount?.id, drimeAccountId)
                        const personal = workspaces.filter((w) => w.id === 0)
                        const team = workspaces.filter((w) => w.id !== 0)
                        const grouped = team.length > 0
                        const card = (w: DrimeWorkspace) => {
                          const id = String(w.id)
                          const existing = added.get(id)
                          const isCurrent = !!reauthMount && (reauthMount.workspaceId ?? '') === id
                          const selected = workspaceId.trim() === id
                          const role = workspaceRoleLabel(w.role)
                          const sub = existing
                            ? `已添加为「${existing.displayName}」 · ID ${w.id}`
                            : [isCurrent ? '当前工作区' : '', w.id === 0 ? '自己的文件' : role, `ID ${w.id}`]
                                .filter(Boolean)
                                .join(' · ')
                          return (
                            <button
                              key={w.id}
                              type="button"
                              className={`provider-card${selected && !existing ? ' selected' : ''}`}
                              aria-pressed={selected}
                              disabled={!!existing}
                              title={existing ? `这个工作区已经添加为「${existing.displayName}」` : undefined}
                              onClick={() => selectWorkspace(id)}
                            >
                              <BrandLogo provider="drime" size={28} />
                              <span style={{ flex: 1, minWidth: 0 }}>
                                <span className="provider-name">{workspaceDisplayName(w)}</span>
                                <span className="provider-sub" style={{ display: 'block' }}>
                                  {sub}
                                </span>
                              </span>
                              {selected && !existing && (
                                <span className="provider-check" aria-label="已选">
                                  <IconCheck />
                                </span>
                              )}
                            </button>
                          )
                        }
                        return (
                          <>
                            {grouped && personal.length > 0 && <div className="hint" style={{ margin: 0 }}>个人空间</div>}
                            {personal.map(card)}
                            {grouped && <div className="hint" style={{ margin: 0 }}>团队工作区</div>}
                            {team.map(card)}
                            {workspaces.length === 1 && <div className="hint">只有一个工作区，已自动选上。</div>}
                            {wsError && (
                              <div className="error-box" style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
                                <span style={{ flex: 1 }}>{wsError}</span>
                                <button className="btn btn-sm" type="button" disabled={wsLoading} onClick={() => void fetchWorkspaces()}>
                                  重试
                                </button>
                              </div>
                            )}
                          </>
                        )
                      })()}
                    </div>
                  )}
                  {wsManual && (
                    <>
                      <input
                        className="input"
                        style={{ marginTop: 8 }}
                        placeholder="例如：8762"
                        autoComplete="off"
                        value={workspaceId}
                        onChange={(e) => selectWorkspace(e.target.value)}
                      />
                      <div className="hint">
                        {(() => {
                          const id = workspaceId.trim()
                          if (!id)
                            return reauthMount
                              ? '留空就是个人空间（ID 0）；和现在的工作区不一样时，保存前会先确认挪移。'
                              : '留空就是个人空间（ID 0）。'
                          const hit = workspaces?.find((w) => String(w.id) === id)
                          if (hit) return `已对应到「${workspaceDisplayName(hit)}」（ID ${hit.id}）。`
                          return `将挂载 ID ${id}（列表里没有，保存时验证）。`
                        })()}
                      </div>
                    </>
                  )}
                </div>
              </>
            )}

            {provider === 'mega' && (
              <>
                <div className="notice-box" style={{ marginBottom: 12 }}>
                  用 MEGA 账号的邮箱和密码登录。密码只在本次测试 / 保存时传给后端换会话，保存后只留会话（Session），密码不存本机；重启后用会话直接登录，不用再输密码。开了两步验证的话再填下面那栏。
                </div>
                <div className="field">
                  <label>MEGA 账号邮箱</label>
                  <input className="input" type="email" autoComplete="off" value={megaEmail} onChange={(e) => setMegaEmail(e.target.value)} />
                </div>
                <div className="field">
                  <label>密码</label>
                  <input className="input" type="password" autoComplete="off" value={megaPassword} onChange={(e) => setMegaPassword(e.target.value)} />
                </div>
                <div className="field">
                  <label>两步验证代码（可选，没开 2FA 就留空）</label>
                  <input className="input" inputMode="numeric" autoComplete="off" value={megaTwoFactor} onChange={(e) => setMegaTwoFactor(e.target.value)} />
                </div>
                <p className="muted">MEGA 的文件在上传时就由客户端加密，服务端看不到明文；ZyDrive 通过官方 Go 客户端库（go-mega）接入，不自己写加密协议。</p>
              </>
            )}

            {provider === 'local' && (
              <>
                <div className="field">
                  <label>本地文件夹绝对路径</label>
                  <div style={{ display: 'flex', gap: 8 }}>
                    <input className="input" style={{ flex: 1, minWidth: 0 }} placeholder="例如：/Users/zy/照片" value={localPath} onChange={(e) => setLocalPath(e.target.value)} />
                    <button className="btn" onClick={() => void handlePickLocalFolder()}>
                      选择文件夹
                    </button>
                  </div>
                </div>
                <p className="muted">点“选择文件夹”挑一个，也能直接填这台 Mac 上的完整路径。同步任务里选本地文件夹时，同样可以直接用这个网盘。</p>
              </>
            )}

            {formError && <div className="error-box">{formError}</div>}
            {testMsg && <div className={testState === 'passed' ? 'success-box' : 'error-box'}>{testMsg}</div>}
            <p className="muted">
              {testState === 'passed' && testedKey === JSON.stringify(buildInput()) ? (
                <>
                  已通过测试，点保存即存为已验证。
                  <HelpTip text="凭证只保存在你这台 Mac 上（加密存储），不会上传到任何地方。" />
                </>
              ) : (
                '测试通过 → 点保存即存为已验证；没测或测试失败也能保存，会标成“未验证”，之后在设置页 → 网盘 → 重新测试。'
              )}
            </p>
            </div>
            <div className="dialog-actions">
              {!reauthMount && (
                <button className="btn" disabled={saving || testState === 'testing'} onClick={() => setStep(1)}>
                  上一步
                </button>
              )}
              <button className="btn" disabled={saving || testState === 'testing'} onClick={requestClose}>
                取消
              </button>
              <button className="btn" disabled={saving || testState === 'testing' || configPending} onClick={() => void testConnection()}>
                {testState === 'testing' ? '测试中…' : '测试连接'}
              </button>
              <button className="btn-primary" disabled={saving || testState === 'testing' || configPending} onClick={() => void saveKeyMount()}>
                {saving ? '保存中…' : configPending ? '读取设置中…' : '保存'}
              </button>
            </div>
          </>
  )
}
