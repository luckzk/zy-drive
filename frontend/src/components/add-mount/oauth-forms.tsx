// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { CustomOAuthApp, ProxyEntry } from '../../mygo'
import type { ProviderKind } from '../../lib/sharepoint'
import type { WizardStep } from './providers'
import { OAUTH_HELP, OAUTH_JUMPBACK_NOTE, OAuthCodeFlow, OwnAppSecretField } from './oauth'
import ZySelect from '../ZySelect'

export function TokenFields({
  accessToken,
  setAccessToken,
  refreshToken,
  setRefreshToken,
}: {
  accessToken: string
  setAccessToken: Dispatch<SetStateAction<string>>
  refreshToken: string
  setRefreshToken: Dispatch<SetStateAction<string>>
}) {
  return (
    <>
      <div className="field">
        <label>Access Token（已通过授权码换取会自动填上；也可直接粘贴）</label>
        <input className="input" type="password" autoComplete="off" value={accessToken} onChange={(e) => setAccessToken(e.target.value)} />
      </div>
      <div className="field">
        <label>Refresh Token（长期有效；有它过期后会自动刷新）</label>
        <input className="input" type="password" autoComplete="off" value={refreshToken} onChange={(e) => setRefreshToken(e.target.value)} />
      </div>
    </>
  )
}

// v0.18.0: per-mount proxy picker, shared by the key-form
// and OAuth step-2 branches (a ZySelect button, not an <input>,
// so the harness's `.dialog input` indices do not shift; native
// <select> retired v0.73.6). Empty list = only 跟随全局 / 直连,
// never invented entries.
export function ProxyField({
  step,
  proxyRef,
  setProxyRef,
  proxies,
  disabled = false,
}: {
  step: WizardStep
  proxyRef: string
  setProxyRef: Dispatch<SetStateAction<string>>
  proxies: ProxyEntry[]
  // 重授权现有设置还没读到时禁用：此时显示的「跟随全局」
  // 是种子假值，改选会被新鲜数据覆盖或写掉真值。
  disabled?: boolean
}) {
  return (
    <div className="field">
      <label>代理</label>
      <ZySelect
        ariaLabel="代理"
        disabled={disabled}
        value={proxyRef}
        onChange={setProxyRef}
        options={[
          { value: '', label: '跟随全局' },
          { value: 'direct', label: '直连' },
          ...proxies.map((p) => ({ value: p.id, label: p.name })),
        ]}
      />
      <div className="hint">这个网盘走哪个代理：跟随全局就是设置 → 网络里的代理；直连是不走任何代理。授权换 Token 也走这里选的代理。</div>
    </div>
  )
}

// Manual fallback (collapsed by default): the code box, the
// manual exchange button and the token paste. Only for when the
// browser did not jump back — the normal flow never needs it.
// A plain button toggles the div; no <details> triangles.
// While the poll is waiting for the browser to jump back, the
// code will exchange itself the moment it lands — a manual
// paste + click in that window would race it and exchange the
// same single-use code twice (Dropbox one-click fix,
// 2026-11-25). Manual exchange is only live once waiting stops
// (cancelled, timed out, or the jump-back never happened), and
// once a token was obtained the code is spent anyway.
export function ManualFallback({
  accessToken,
  refreshToken,
  code,
  setCode,
  oauthBusy,
  authTest,
  showManual,
  setShowManual,
  waiting,
  exchangeCode,
  runAuthTest,
  setAccessToken,
  setRefreshToken,
}: {
  accessToken: string
  refreshToken: string
  code: string
  setCode: Dispatch<SetStateAction<string>>
  oauthBusy: boolean
  authTest: 'idle' | 'testing' | 'passed' | 'failed'
  showManual: boolean
  setShowManual: Dispatch<SetStateAction<boolean>>
  waiting: boolean
  exchangeCode: (autoCode?: string, stateOverride?: string) => Promise<void>
  runAuthTest: (overrideTokens?: { accessToken: string; refreshToken: string }) => Promise<void>
  setAccessToken: Dispatch<SetStateAction<string>>
  setRefreshToken: Dispatch<SetStateAction<string>>
}) {
  const manualDisabled = oauthBusy || waiting || accessToken !== ''
  return (
    <div style={{ marginTop: 12 }}>
      <button className="btn" onClick={() => setShowManual((v) => !v)}>
        {showManual ? '收起手动粘贴' : '手动粘贴（自动跳回失败时用）'}
      </button>
      {showManual && (
        <div style={{ marginTop: 12 }}>
          <div className="field">
            <label>授权码（code，浏览器没自动跳回时才需要手动粘贴）</label>
            <input className="input" placeholder="粘贴 code= 后面的值" autoComplete="off" value={code} disabled={manualDisabled} onChange={(e) => setCode(e.target.value)} />
          </div>
          <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
            <button className="btn" disabled={manualDisabled} onClick={() => void exchangeCode()}>
              {oauthBusy ? '换取中…' : waiting ? '等浏览器跳回…' : accessToken !== '' ? '已换到 Token' : '换取 Token'}
            </button>
            <button
              className="btn"
              disabled={authTest === 'testing' || (!accessToken.trim() && !refreshToken.trim())}
              onClick={() => void runAuthTest()}
            >
              {authTest === 'testing' ? '测试中…' : '测试连接'}
            </button>
          </div>
          <TokenFields accessToken={accessToken} setAccessToken={setAccessToken} refreshToken={refreshToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：已有 Access Token / Refresh Token 的话，粘贴后点“测试连接”，通过后就能下一步。
          </p>
        </div>
      )}
    </div>
  )
}

// The self-built app form (B, "自己的应用"): per-provider fields,
// guide, scopes and paste hints — the same JSX whether it is
// shown directly (no builtin client configured) or inside the
// "高级：用自己的应用" fold (builtin one-click is primary).
export function SelfBuiltForm({
  provider,
  clientId,
  setClientId,
  clientSecret,
  setClientSecret,
  authUrl,
  code,
  oauthBusy,
  oauthMsg,
  authTest,
  authTestMsg,
  exchangeRetryable,
  popupBlocked,
  needSecret,
  setNeedSecret,
  linkAt,
  customApp,
  waiting,
  pcloudRegion,
  setPcloudRegion,
  genAuthLink,
  exchangeCode,
  runAuthTest,
  stopWaiting,
  accessToken,
  refreshToken,
  setCode,
  showManual,
  setShowManual,
  setAccessToken,
  setRefreshToken,
}: {
  provider: ProviderKind | null
  clientId: string
  setClientId: Dispatch<SetStateAction<string>>
  clientSecret: string
  setClientSecret: Dispatch<SetStateAction<string>>
  authUrl: string
  code: string
  oauthBusy: boolean
  oauthMsg: { text: string; tone: 'info' | 'error' } | null
  authTest: 'idle' | 'testing' | 'passed' | 'failed'
  authTestMsg: string | null
  exchangeRetryable: boolean
  popupBlocked: boolean
  needSecret: boolean
  setNeedSecret: Dispatch<SetStateAction<boolean>>
  linkAt: number | null
  customApp: CustomOAuthApp | null
  waiting: boolean
  pcloudRegion: string
  setPcloudRegion: Dispatch<SetStateAction<string>>
  genAuthLink: (id: string, secret: string) => Promise<void>
  exchangeCode: (autoCode?: string, stateOverride?: string) => Promise<void>
  runAuthTest: (overrideTokens?: { accessToken: string; refreshToken: string }) => Promise<void>
  stopWaiting: (cancelRemote: boolean) => void
  accessToken: string
  refreshToken: string
  setCode: Dispatch<SetStateAction<string>>
  showManual: boolean
  setShowManual: Dispatch<SetStateAction<boolean>>
  setAccessToken: Dispatch<SetStateAction<string>>
  setRefreshToken: Dispatch<SetStateAction<string>>
}) {
  return (
    <>
      {/* Dropbox — its own form: App key / App secret from the
          Dropbox App Console, Dropbox scopes, Dropbox paste hint.
          It shares only the link/code mechanics (OAuthCodeFlow)
          with Drive/OneDrive, never the fields or copy. */}
      {provider === 'dropbox' && (
        <>
          {/* The app-console guide is always visible (no triangle
              fold): a user building their own app needs the steps
              in front of them, not hidden behind a click. */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.dropbox.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.dropbox.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
            <button className="btn btn-sm" style={{ marginTop: 8 }} onClick={() => window.open('https://github.com/luckzk/zy-drive/blob/main/docs/oauth-apps/dropbox.md', '_blank', 'noopener')}>
              查看完整注册指南
            </button>
          </div>
          <div className="field">
            <label>App key（就是 Client ID，必填）</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <OwnAppSecretField
            needSecret={needSecret}
            onNeedSecretChange={setNeedSecret}
            clientSecret={clientSecret}
            onClientSecretChange={setClientSecret}
            secretLabel="App secret（Client Secret，加密存在本机）"
          />
          <p className="muted">桌面应用一般不需要填 Secret：建应用时打开“允许公共客户端”即可；如果换取 Token 时提示缺少 Secret，再勾上并填上 App secret。</p>
          <p className="muted">本次授权请求的权限：files.metadata.read、files.content.read、files.content.write、files.metadata.write、account_info.read（最后一项是容量显示要的，在应用的 Permissions 页勾选）。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, needSecret ? clientSecret : '')}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：Dropbox App Console → 应用 → Settings → 生成的访问令牌（短期，几小时过期）；要长期有效请走上面的授权码流程拿 Refresh Token。
          </p>
        </>
      )}

      {/* Google Drive — its own form: OAuth 客户端 ID / 客户端密钥
          from Google Cloud Console, Drive scope, Playground hint. */}
      {provider === 'drive' && (
        <>
          {/* The app-console guide is always visible (no triangle fold). */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.drive.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.drive.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
            <button className="btn btn-sm" style={{ marginTop: 8 }} onClick={() => window.open('https://github.com/luckzk/zy-drive/blob/main/docs/google-drive-own-app.md', '_blank', 'noopener')}>
              查看创建教程
            </button>
          </div>
          <div className="field">
            <label>OAuth 客户端 ID{customApp ? '（不填则用已保存的“我的应用”）' : '（必填）'}</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <OwnAppSecretField
            needSecret={needSecret}
            onNeedSecretChange={setNeedSecret}
            clientSecret={clientSecret}
            onClientSecretChange={setClientSecret}
            secretLabel="客户端密钥（Client Secret，加密存在本机）"
          />
          {customApp && (
            <p className="muted">已保存“我的应用”：上面不填，点“生成授权链接”就直接用之前保存的 Client ID{customApp.hasSecret ? ' 和密钥' : ''}；填了则用填的。</p>
          )}
          <p className="muted">谷歌换取 Token 时要求 Secret，即使应用类型选了“桌面应用”也要填（2026-12-01 实测：不填会报 client_secret is missing）；建 OAuth 客户端时选“桌面应用”类型即可。</p>
          <p className="muted">本次授权请求的权限：https://www.googleapis.com/auth/drive（完整访问 Drive；需先在“API 和服务”里启用 Google Drive API）。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, needSecret ? clientSecret : '')}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：Refresh Token 可在 Google OAuth Playground（需选 Drive 权限、勾选 offline）里拿到；只有 Access Token 的话过期后需重新授权。
          </p>
        </>
      )}

      {/* OneDrive — its own form: 应用程序（客户端）ID from the
          Azure portal; desktop apps are usually public clients
          (PKCE), so the secret is usually optional. Graph scopes,
          not Drive's. */}
      {provider === 'onedrive' && (
        <>
          {/* The app-console guide is always visible (no triangle fold). */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.onedrive.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.onedrive.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
            <button className="btn btn-sm" style={{ marginTop: 8 }} onClick={() => window.open('https://github.com/luckzk/zy-drive/blob/main/docs/oauth-apps/onedrive.md', '_blank', 'noopener')}>
              查看完整注册指南
            </button>
          </div>
          <div className="field">
            <label>应用程序（客户端）ID（必填）</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <OwnAppSecretField
            needSecret={needSecret}
            onNeedSecretChange={setNeedSecret}
            clientSecret={clientSecret}
            onClientSecretChange={setClientSecret}
            secretLabel="Client Secret（加密存在本机）"
          />
          <p className="muted">桌面应用一般不需要填 Secret：建应用时选“移动和桌面应用程序”平台即可；如果换取 Token 时提示缺少 Secret，再去“证书和密码”里新建一个客户端密码，勾上填回来。</p>
          <p className="muted">本次授权请求的权限：Files.ReadWrite.All、offline_access（没有 offline_access 拿不到 Refresh Token）。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, needSecret ? clientSecret : '')}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：Refresh Token 可在 Microsoft 的 OAuth 授权流程里拿到（权限须含 offline_access）；只有 Access Token 的话过期后需重新授权。
          </p>
        </>
      )}

      {/* SharePoint — its own form: 应用程序（客户端）ID from
          the Azure portal, like OneDrive, but the account type
          is organizations-only (work / school) and the scopes
          add Sites.ReadWrite.All — only this provider asks for
          Sites. After authorizing, the wizard picks a site and
          a document library (steps 3-4), then names the mount. */}
      {provider === 'sharepoint' && (
        <>
          {/* The app-console guide is always visible (no triangle fold). */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.sharepoint.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.sharepoint.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
          </div>
          <div className="field">
            <label>应用程序（客户端）ID（必填）</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <OwnAppSecretField
            needSecret={needSecret}
            onNeedSecretChange={setNeedSecret}
            clientSecret={clientSecret}
            onClientSecretChange={setClientSecret}
            secretLabel="Client Secret（加密存在本机）"
          />
          <p className="muted">SharePoint 需要工作 / 学校账号，个人 Microsoft 账号授权了也看不到站点。桌面应用一般不需要填 Secret：建应用时选“移动和桌面应用程序”平台即可；如果换取 Token 时提示缺少 Secret，再去“证书和密码”里新建一个客户端密码，勾上填回来。</p>
          <p className="muted">本次授权请求的权限：Sites.ReadWrite.All、Files.ReadWrite.All、offline_access（没有 offline_access 拿不到 Refresh Token）。授权后下一步选站点、再选文档库。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, needSecret ? clientSecret : '')}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：Refresh Token 可在 Microsoft 的 OAuth 授权流程里拿到（权限须含 Sites.ReadWrite.All 与 offline_access）；只有 Access Token 的话过期后需重新授权。
          </p>
        </>
      )}

      {/* Box — its own form: Client ID / Client Secret from the
          Box developer console. Box has NO public-client option:
          the token exchange always needs the secret, so the
          secret field is shown by default (no checkbox) and the
          link is always generated with it. Fixed redirect port
          57103, scope root_readwrite. */}
      {provider === 'box' && (
        <>
          {/* The app-console guide is always visible (no triangle fold). */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.box.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.box.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
            <button className="btn btn-sm" style={{ marginTop: 8 }} onClick={() => window.open('https://github.com/luckzk/zy-drive/blob/main/docs/oauth-apps/box.md', '_blank', 'noopener')}>
              查看完整注册指南
            </button>
          </div>
          <div className="field">
            <label>Client ID（必填）</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <div className="field">
            <label>Client Secret（必填，加密存在本机）</label>
            <input className="input" type="password" autoComplete="off" value={clientSecret} onChange={(e) => setClientSecret(e.target.value)} />
          </div>
          <p className="muted">Box 换 Token 必须带 Client Secret：建应用时选 User Authentication (OAuth 2.0)，Redirect URI 填 http://localhost:57103。</p>
          <p className="muted">本次授权请求的权限：root_readwrite（读写 Box 里的全部文件和文件夹）。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, clientSecret)}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：已有 Access Token / Refresh Token 的话，粘贴后点“测试连接”，通过后就能下一步。
          </p>
        </>
      )}

      {/* pCloud — its own form: Client ID / Client Secret from the
          pCloud console, plus the data-centre region selector.
          Like Box, the exchange always needs the secret, so the
          secret field is shown by default. Fixed redirect port
          57104. Region 'auto' authorizes against the US host
          first; an EU account fails at exchange and must switch
          to 欧洲 and generate a new link. */}
      {provider === 'pcloud' && (
        <>
          {/* The app-console guide is always visible (no triangle fold). */}
          <div className="notice-box" style={{ marginBottom: 12 }}>
            <div style={{ marginBottom: 4 }}>{OAUTH_HELP.pcloud.title}</div>
            <ol style={{ margin: '8px 0 0', paddingLeft: 20 }}>
              {OAUTH_HELP.pcloud.steps.map((s, i) => (
                <li key={i} className="muted" style={{ marginBottom: 4 }}>
                  {s}
                </li>
              ))}
            </ol>
            <p className="muted" style={{ margin: '8px 0 0' }}>{OAUTH_JUMPBACK_NOTE}</p>
            <button className="btn btn-sm" style={{ marginTop: 8 }} onClick={() => window.open('https://github.com/luckzk/zy-drive/blob/main/docs/oauth-apps/pcloud.md', '_blank', 'noopener')}>
              查看完整注册指南
            </button>
          </div>
          <div className="field">
            <label>Client ID（必填）</label>
            <input className="input" autoComplete="off" value={clientId} onChange={(e) => setClientId(e.target.value)} />
          </div>
          <div className="field">
            <label>Client Secret（必填，加密存在本机）</label>
            <input className="input" type="password" autoComplete="off" value={clientSecret} onChange={(e) => setClientSecret(e.target.value)} />
          </div>
          <div className="field">
            <label>账号所在区</label>
            <ZySelect
              ariaLabel="账号所在区"
              value={pcloudRegion}
              onChange={setPcloudRegion}
              options={[
                { value: 'auto', label: '自动（先试美区）' },
                { value: 'us', label: '美国（api.pcloud.com）' },
                { value: 'eu', label: '欧洲（eapi.pcloud.com）' },
              ]}
            />
          </div>
          <p className="muted">pCloud 账号分美区 / 欧区两个数据中心：自动会先按美区授权；如果你的账号在欧洲，换 Token 时会失败，改选“欧洲”再重新生成链接。换 Token 必须带 Client Secret，Redirect URI 填 http://localhost:57104。</p>
          <OAuthCodeFlow
            authUrl={authUrl}
            popupBlocked={popupBlocked}
            onOpenAuthUrl={() => window.open(authUrl, '_blank', 'noopener')}
            oauthBusy={oauthBusy}
            oauthMsg={oauthMsg}
            waiting={waiting}
            onCancelWait={() => stopWaiting(false)}
            genAuthLink={() => void genAuthLink(clientId, clientSecret)}
            linkAt={linkAt}
            authTest={authTest}
            authTestMsg={authTestMsg}
            onRetest={() => void runAuthTest()}
            exchangeRetryable={exchangeRetryable}
            onRetryExchange={() => void exchangeCode()}
          />
          <ManualFallback accessToken={accessToken} refreshToken={refreshToken} code={code} setCode={setCode} oauthBusy={oauthBusy} authTest={authTest} showManual={showManual} setShowManual={setShowManual} waiting={waiting} exchangeCode={exchangeCode} runAuthTest={runAuthTest} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} />
          <p className="muted">
            直接粘贴也可以：已有 Access Token 的话，粘贴后点“测试连接”，通过后就能下一步（pCloud 的 Token 长期有效，没有 Refresh Token）。
          </p>
        </>
      )}
    </>
  )
}
