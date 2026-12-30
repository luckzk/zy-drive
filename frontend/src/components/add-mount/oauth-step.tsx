// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { CustomOAuthApp, ProxyEntry } from '../../rpc'
import { SHAREPOINT_PASTE_HINT, type ProviderKind } from '../../lib/sharepoint'
import type { WizardStep } from './providers'
import { IconCheck } from '../icons'
import { OAuthCodeFlow } from './oauth'
import { ManualFallback, ProxyField, SelfBuiltForm } from './oauth-forms'
import type { ProviderOption } from './providers'

export function OAuthStep({
  provider,
  step,
  setStep,
  displayName,
  setDisplayName,
  group,
  setGroup,
  clientId,
  authUrl,
  code,
  oauthBusy,
  oauthMsg,
  authTest,
  authTestMsg,
  exchangeRetryable,
  popupBlocked,
  saveCustomAppChecked,
  setSaveCustomAppChecked,
  linkAt,
  builtinClientId,
  appSource,
  customApp,
  customError,
  confirmDeleteCustom,
  waiting,
  error,
  formError,
  chosen,
  canGoStep3,
  nextHint,
  requestClose,
  goStep3,
  genAuthLink,
  exchangeCode,
  runAuthTest,
  pickAppSource,
  saveCustomApp,
  deleteCustomApp,
  stopWaiting,
  proxyRef,
  setProxyRef,
  proxies,
  configPending = false,
  accessToken,
  refreshToken,
  setCode,
  showManual,
  setShowManual,
  setAccessToken,
  setRefreshToken,
  setClientId,
  clientSecret,
  setClientSecret,
  needSecret,
  setNeedSecret,
  pcloudRegion,
  setPcloudRegion,
}: {
  provider: ProviderKind | null
  step: WizardStep
  setStep: Dispatch<SetStateAction<WizardStep>>
  displayName: string
  setDisplayName: Dispatch<SetStateAction<string>>
  group: string
  setGroup: Dispatch<SetStateAction<string>>
  clientId: string
  authUrl: string
  code: string
  oauthBusy: boolean
  oauthMsg: { text: string; tone: 'info' | 'error' } | null
  authTest: 'idle' | 'testing' | 'passed' | 'failed'
  authTestMsg: string | null
  exchangeRetryable: boolean
  popupBlocked: boolean
  saveCustomAppChecked: boolean
  setSaveCustomAppChecked: Dispatch<SetStateAction<boolean>>
  linkAt: number | null
  builtinClientId: string | null
  appSource: 'builtin' | 'custom'
  customApp: CustomOAuthApp | null
  customError: string | null
  confirmDeleteCustom: boolean
  waiting: boolean
  error: string | null
  formError: string | null
  chosen: ProviderOption | null
  canGoStep3: boolean
  nextHint: string | null
  requestClose: () => void
  goStep3: () => void
  genAuthLink: (id: string, secret: string) => Promise<void>
  exchangeCode: (autoCode?: string, stateOverride?: string) => Promise<void>
  runAuthTest: (overrideTokens?: { accessToken: string; refreshToken: string }) => Promise<void>
  pickAppSource: (src: 'builtin' | 'custom') => void
  saveCustomApp: () => Promise<void>
  deleteCustomApp: () => Promise<void>
  stopWaiting: (cancelRemote: boolean) => void
  proxyRef: string
  setProxyRef: Dispatch<SetStateAction<string>>
  proxies: ProxyEntry[]
  configPending?: boolean
  accessToken: string
  refreshToken: string
  setCode: Dispatch<SetStateAction<string>>
  showManual: boolean
  setShowManual: Dispatch<SetStateAction<boolean>>
  setAccessToken: Dispatch<SetStateAction<string>>
  setRefreshToken: Dispatch<SetStateAction<string>>
  setClientId: Dispatch<SetStateAction<string>>
  clientSecret: string
  setClientSecret: Dispatch<SetStateAction<string>>
  needSecret: boolean
  setNeedSecret: Dispatch<SetStateAction<boolean>>
  pcloudRegion: string
  setPcloudRegion: Dispatch<SetStateAction<string>>
}) {
  return (
          <>
            <div className="dialog-body">
            {/* SharePoint 先授权、选完站点和文档库才命名（默认
                「站点名 · 库名」），这一步不填名字 / 分组。 */}
            {provider !== 'sharepoint' && (
              <>
                <div className="field">
                  <label>名字</label>
                  <input className="input" placeholder="例如：工作 Drive、R2 备份" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
                </div>
                <div className="field">
                  <label>分组（可选）</label>
                  <input className="input" placeholder="例如：工作、个人，留空为“未分组”" value={group} onChange={(e) => setGroup(e.target.value)} />
                </div>
              </>
            )}
            {provider === 'sharepoint' && (
              <p className="muted" style={{ margin: '0 0 12px' }}>
                先用工作 / 学校账号授权，授权后选站点、再选文档库，最后给这个网盘起名。本次授权会请求
                Sites.Read.All、Sites.ReadWrite.All 等权限（列站点和文档库用）；重新授权时浏览器可能再次弹出同意页，请点允许，同意后下一步会直接列出站点。
              </p>
            )}
            <ProxyField step={step} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} disabled={configPending} />
            {/* (B) 授权方式二选一：两个并排的选项卡片，与第 1 步
                大图标网格的选中态一致（品牌绿边框 + 淡绿底 +
                勾选标记），没有三角折叠。默认官方应用；没有配
                置官方应用时官方卡片置灰、默认选“自己的应用”。
                切到自己的应用只用单独存的那份，内置官方应用
                不受影响，切回来就恢复。 */}
            <div className="provider-grid" style={{ marginBottom: 12 }}>
              <button
                type="button"
                className={`provider-card${appSource === 'builtin' ? ' selected' : ''}`}
                aria-pressed={appSource === 'builtin'}
                disabled={builtinClientId === ''}
                style={{ order: provider === 'drive' ? 2 : 1 }}
                onClick={() => pickAppSource('builtin')}
              >
                <span style={{ flex: 1, minWidth: 0 }}>
                  <span className="provider-name">官方应用（一键授权）</span>
                  <span className="provider-sub" style={{ display: 'block' }}>
                    {builtinClientId === ''
                      ? '这个网盘的官方应用还没注册好'
                      : provider === 'drive'
                        ? '共用客户端，可能被限流或不可用'
                        : '不用自己建应用，点授权就好'}
                  </span>
                </span>
                {appSource === 'builtin' && (
                  <span className="provider-check" aria-label="已选">
                    <IconCheck />
                  </span>
                )}
              </button>
              <button
                type="button"
                className={`provider-card${appSource === 'custom' ? ' selected' : ''}`}
                aria-pressed={appSource === 'custom'}
                style={{ order: provider === 'drive' ? 1 : 2 }}
                onClick={() => pickAppSource('custom')}
              >
                <span style={{ flex: 1, minWidth: 0 }}>
                  <span className="provider-name">
                    自己的应用
                    {provider === 'drive' && (
                      <span className="badge badge-green" style={{ marginLeft: 6 }}>
                        推荐
                      </span>
                    )}
                  </span>
                  <span className="provider-sub" style={{ display: 'block' }}>
                    {customApp ? `已保存 ${customApp.clientId}` : '用自己在控制台建的应用，存在本机'}
                  </span>
                </span>
                {appSource === 'custom' && (
                  <span className="provider-check" aria-label="已选">
                    <IconCheck />
                  </span>
                )}
              </button>
            </div>

            {appSource === 'builtin' && builtinClientId !== null && builtinClientId !== '' && (
              <div className="notice-box" style={{ borderColor: 'var(--brand)' }}>
                <div style={{ marginBottom: 4 }}>一键授权（ZyDrive 官方应用）</div>
                <p className="muted" style={{ margin: '0 0 8px' }}>
                  不用自己建应用：点授权，在浏览器里登录点允许，code 会自动跳回、自动换 Token、自动测试连接。
                </p>
                <OAuthCodeFlow
                  authUrl={authUrl}
                  popupBlocked={popupBlocked}
                  onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
                  oauthBusy={oauthBusy}
                  oauthMsg={oauthMsg}
                  waiting={waiting}
                  onCancelWait={() => stopWaiting(false)}
                  genAuthLink={() => void genAuthLink(builtinClientId, '')}
                  linkAt={linkAt}
                  authTest={authTest}
                  authTestMsg={authTestMsg}
                  onRetest={() => void runAuthTest()}
                  exchangeRetryable={exchangeRetryable}
                  onRetryExchange={() => void exchangeCode()}
                  generatePrimary
                />
                <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
                {provider === 'sharepoint' && (
                  <p className="muted" style={{ margin: '8px 0 0' }}>{SHAREPOINT_PASTE_HINT}</p>
                )}
                <p className="muted" style={{ margin: '8px 0 0' }}>
                  用的是 ZyDrive 官方共享应用（公开客户端，PKCE，不带 Secret）。共享应用有被限流或停用的风险（rclone
                  的共享客户端正在被逐步停用），想完全自己掌控就用“自己的应用”。
                </p>
              </div>
            )}
            {appSource === 'builtin' && builtinClientId === '' && (
              <div className="notice-box">
                一键授权还没配置：这个网盘的 ZyDrive 官方应用还没注册好，请选“自己的应用”走授权；注册好后这里会出现一键授权按钮。
              </div>
            )}

            {appSource === 'custom' && (
              <>
                {customApp && (
                  <div className="notice-box" style={{ marginBottom: 12 }}>
                    已保存“我的应用”（Client ID：{customApp.clientId}
                    {customApp.hasSecret ? '，密钥已保存' : ''}）。下面改了字段后点“保存为我的应用”更新；删掉它也不会影响一键授权。
                  </div>
                )}
                <SelfBuiltForm provider={provider} clientId={clientId} setClientId={setClientId} clientSecret={clientSecret} setClientSecret={setClientSecret} authUrl={authUrl} code={code} oauthBusy={oauthBusy} oauthMsg={oauthMsg} authTest={authTest} authTestMsg={authTestMsg} exchangeRetryable={exchangeRetryable} popupBlocked={popupBlocked} needSecret={needSecret} setNeedSecret={setNeedSecret} linkAt={linkAt} customApp={customApp} waiting={waiting} pcloudRegion={pcloudRegion} setPcloudRegion={setPcloudRegion} genAuthLink={genAuthLink} exchangeCode={exchangeCode} runAuthTest={runAuthTest} stopWaiting={stopWaiting} accessToken={accessToken} refreshToken={refreshToken} setCode={setCode} showManual={showManual} setShowManual={setShowManual} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
                <label style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 12 }}>
                  <input type="checkbox" checked={saveCustomAppChecked} onChange={(e) => setSaveCustomAppChecked(e.target.checked)} />
                  生成授权链接时自动保存为我的应用（下次添加这个网盘时直接用，不用重填）
                </label>
                <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
                  <button className="btn" onClick={() => void saveCustomApp()}>
                    保存为我的应用
                  </button>
                  {customApp && (
                    <button className="btn" onClick={() => void deleteCustomApp()}>
                      {confirmDeleteCustom ? '确认删除我的应用？' : '删除我的应用'}
                    </button>
                  )}
                </div>
                {customError && <div className="error-box">{customError}</div>}
              </>
            )}

            {formError && <div className="error-box">{formError}</div>}
            {nextHint && <p className="muted">{nextHint}</p>}
            <div className="notice-box">凭证只保存在你这台 Mac 上（加密存储），不会上传到任何地方。</div>
            </div>
            <div className="dialog-actions">
              <button className="btn" onClick={() => setStep(1)}>
                上一步
              </button>
              <button className="btn" onClick={requestClose}>
                取消
              </button>
              <button className="btn-primary" disabled={!canGoStep3} onClick={goStep3}>
                下一步
              </button>
            </div>
          </>
  )
}

export function ConfirmStep({
  provider,
  step,
  setStep,
  displayName,
  group,
  testing,
  error,
  chosen,
  requestClose,
  testAndSave,
  configPending = false,
}: {
  provider: ProviderKind | null
  step: WizardStep
  setStep: Dispatch<SetStateAction<WizardStep>>
  displayName: string
  group: string
  testing: boolean
  error: string | null
  chosen: ProviderOption
  requestClose: () => void
  testAndSave: () => Promise<void>
  configPending?: boolean
}) {
  return (
          <>
            <div className="dialog-body">
            <p>
              准备添加 <strong>{displayName.trim() || chosen.name}</strong>（{chosen.name}
              {group.trim() ? ` · 分组“${group.trim()}”` : ''}）。
            </p>
            {provider === 'onedrive' && (
              <p>
                将挂载：OneDrive（Microsoft 账号，个人 / 工作 / 学校账号均可）。
              </p>
            )}
            <p className="muted">连接已在上一步测通过，点“保存”直接保存，不再重复测。</p>
            {testing && (
              <div className="notice-box">
                正在保存网盘，请稍候…
              </div>
            )}
            {error && (
              <>
                <div className="error-box">{error}</div>
                <div style={{ display: 'flex', gap: 8, marginBottom: 12 }}>
                  <button className="btn-primary" disabled={testing || configPending} onClick={() => void testAndSave()}>
                    重试保存
                  </button>
                  <button className="btn" disabled={testing} onClick={() => setStep(2)}>
                    返回修改
                  </button>
                </div>
              </>
            )}
            </div>
            <div className="dialog-actions">
              <button className="btn" disabled={testing} onClick={() => setStep(2)}>
                上一步
              </button>
              <button className="btn" disabled={testing} onClick={requestClose}>
                取消
              </button>
              {!error && (
                <button className="btn-primary" disabled={testing || configPending} onClick={() => void testAndSave()}>
                  {testing ? '保存中…' : '保存'}
                </button>
              )}
            </div>
          </>
  )
}
