// SPDX-License-Identifier: MIT
import { useEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'

export const OAUTH_JUMPBACK_NOTE =
  '点“生成授权链接”，在浏览器里登录点允许；授权完浏览器会自动跳回 ZyDrive，code 自己换成 Token，不用复制。如果浏览器没跳回，再从地址栏复制 code= 后面的值，粘贴回来点“换取 Token”。'

export const OAUTH_HELP: Record<string, { title: string; steps: string[] }> = {
  dropbox: {
    title: '去哪里拿 Client ID / Secret（Dropbox App Console）',
    steps: [
      '打开 dropbox.com/developers/apps，点 Create app；选 Scoped access，权限选 Full Dropbox（或 App folder，只访问它自己的文件夹）。',
      'Permissions 页勾选 files.metadata.read、files.metadata.write、files.content.read、files.content.write、account_info.read（最后一项是容量显示要的，没有它文件照常用、容量会报 missing_scope）。',
      'Settings 页拿到 App key（就是 Client ID）和 App secret；Redirect URIs 里加一行 http://localhost（不带端口，运行时用随机端口）。',
    ],
  },
  drive: {
    title: '去哪里拿 Client ID / Secret（Google Cloud Console）',
    steps: [
      '打开 console.cloud.google.com，新建一个项目；“API 和服务”里启用 Google Drive API。',
      '“凭据” → 创建凭据 → OAuth 客户端 ID，应用类型选“桌面应用”；OAuth 同意屏幕先把你自己的 Google 账号加为测试用户。',
      '拿到 Client ID 和 Client Secret；Authorized redirect URIs 里加 http://localhost（不带端口，运行时用随机端口）。',
    ],
  },
  onedrive: {
    title: '去哪里拿 Client ID（Azure 门户 → 应用注册）',
    steps: [
      '打开 portal.azure.com → Microsoft Entra ID → 应用注册 → 新注册，起个名字（例如 ZyDrive）；“受支持的帐户类型”选“任何组织目录中的帐户和个人 Microsoft 帐户”，个人与工作 / 学校账号就都能用。',
      '注册好后，左侧“身份验证”→ 添加平台 → 选“移动和桌面应用程序”，重定向 URI 填 http://localhost（不带端口，运行时用随机端口），点配置。桌面应用一般是公开客户端，没有 Secret 也可以授权；如果换取 Token 时报错缺少 Secret，再去“证书和密码”里新建一个客户端密码填回来。',
      '左侧“API 权限”→ 添加权限 → Microsoft Graph → 委派的权限 → 勾选 Files.ReadWrite.All 和 offline_access（没有 offline_access 拿不到 Refresh Token），点“代表组织授予管理员同意”（个人账号可跳过）；左侧“概述”里拿到“应用程序（客户端）ID”，填回来。',
    ],
  },
  sharepoint: {
    title: '去哪里拿 Client ID（Azure 门户 → 应用注册）',
    steps: [
      '打开 portal.azure.com → Microsoft Entra ID → 应用注册 → 新注册，起个名字（例如 ZyDrive）；“受支持的帐户类型”选“任何组织目录中的帐户”（SharePoint 只有工作 / 学校账号，个人 Microsoft 账号用不了）。',
      '注册好后，左侧“身份验证”→ 添加平台 → 选“移动和桌面应用程序”，重定向 URI 填 http://localhost（不带端口，运行时用随机端口），点配置。桌面应用一般是公开客户端，没有 Secret 也可以授权；如果换取 Token 时报错缺少 Secret，再去“证书和密码”里新建一个客户端密码填回来。',
      '左侧“API 权限”→ 添加权限 → Microsoft Graph → 委派的权限 → 勾选 Sites.Read.All、Sites.ReadWrite.All、Files.ReadWrite.All 和 offline_access（没有 offline_access 拿不到 Refresh Token），点“代表组织授予管理员同意”；左侧“概述”里拿到“应用程序（客户端）ID”，填回来。',
    ],
  },
  box: {
    title: '去哪里拿 Client ID / Secret（Box 开发者控制台）',
    steps: [
      '打开 app.box.com/developers/console，点 Create New App，选 Custom App，名字例如 ZyDrive；应用类型选 User Authentication (OAuth 2.0)，不要选 Server Authentication（那是 JWT / 服务账号，走另一套）。',
      '左侧 Configuration → OAuth 2.0 Redirect URI 里加一行 http://localhost:57103（带端口，固定端口 57103）；同一页 Scopes 里勾选 Read and write all files and folders stored in Box（root_readwrite）。',
      'Configuration 页拿到 Client ID 和 Client Secret，填回来。注意：Box 换 Token 必须带 Client Secret，所以 Box 没有一键授权，只能用自己的应用。',
    ],
  },
  pcloud: {
    title: '去哪里拿 Client ID / Secret（pCloud 控制台）',
    steps: [
      '打开 docs.pcloud.com，点 Create App（要先登录 pCloud 账号），名字例如 ZyDrive；Redirect URIs 里加一行 http://localhost:57104（带端口，固定端口 57104）。',
      '建好后拿到 Client ID 和 Client Secret，填回来。注意：pCloud 换 Token 必须带 Client Secret，所以 pCloud 没有一键授权，只能用自己的应用。',
      '先选好账号所在区再生成链接：自动会先按美区授权；如果你的账号在欧洲，换 Token 时会失败，改选“欧洲”再重新生成链接。',
    ],
  },
}

// OAuthCodeFlow — the one mechanical piece the three OAuth
// providers genuinely share: generate the authorize link, open the
// browser, wait for the jump-back, exchange automatically, then
// test the connection right here in the component. The main flow
// shows exactly one button + status text; the code box, the manual
// exchange button and the token paste live in the parent's
// collapsed "手动粘贴" entry (fallback only). Everything around it
// (field labels, app-console guide, scopes, paste hints) is
// per-provider in the branches below, so the three step-2 forms no
// longer look — or read — like the same form.
//
// Status flow (2026-11-25 redesign): idle → waiting （等浏览器
// 返回…) → exchanging （换取中，inside oauthMsg) → testing （正在
// 测试连接…) → passed （测试通过，下一步可用） / failed （原因 +
// “重新测试”）. A network-kind exchange failure shows one error +
// one "重新换取（不用重新授权）" retry; a dead code gets no retry,
// only a new link.
export function OAuthCodeFlow({
  authUrl,
  popupBlocked,
  onOpenAuthUrl,
  oauthBusy,
  oauthMsg,
  waiting,
  onCancelWait,
  genAuthLink,
  generatePrimary,
  linkAt,
  authTest,
  authTestMsg,
  onRetest,
  exchangeRetryable,
  onRetryExchange,
}: {
  authUrl: string
  popupBlocked: boolean
  onOpenAuthUrl: () => void
  oauthBusy: boolean
  oauthMsg: { text: string; tone: 'info' | 'error' } | null
  waiting: boolean
  onCancelWait: () => void
  genAuthLink: () => void
  // generatePrimary: the one-click card's primary action gets the
  // green button. The label is always "生成授权链接" in every
  // flow — the error copy and the step guides all name that
  // button, so relabelling it here would strand the user looking
  // for a button that does not exist (2026-11-30 report).
  generatePrimary?: boolean
  // linkAt: when the current link was minted (ms epoch); the
  // code lives 10 minutes and is single-use.
  linkAt?: number | null
  authTest: 'idle' | 'testing' | 'passed' | 'failed'
  authTestMsg: string | null
  onRetest: () => void
  exchangeRetryable: boolean
  onRetryExchange: () => void
}) {
  return (
    <>
      <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
        <button className={generatePrimary ? 'btn-primary' : 'btn'} disabled={oauthBusy} onClick={genAuthLink}>
          {oauthBusy ? '生成中…' : '生成授权链接'}
        </button>
        {authUrl && (
          <button className="btn" onClick={onOpenAuthUrl}>
            在浏览器里打开
          </button>
        )}
        {waiting && (
          <button className="btn" onClick={onCancelWait}>
            取消等待
          </button>
        )}
      </div>
      {popupBlocked && authUrl && (
        <div className="notice-box" style={{ marginBottom: 12 }}>
          浏览器拦截了弹出窗口：请点“在浏览器里打开”，或复制下面的链接到浏览器里打开。
          <textarea className="textarea" readOnly rows={3} value={authUrl} onFocus={(e) => e.target.select()} style={{ marginTop: 8 }} />
        </div>
      )}
      {linkAt && (
        <p className="muted" style={{ margin: '0 0 12px' }}>
          链接生成于 {new Date(linkAt).toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' })}，10 分钟内有效；授权码只能用一次，换过就作废了。
        </p>
      )}
      {waiting && (
        <div className="notice-box">
          已打开授权页：等你在浏览器里点允许，拿到 code 会自动换 Token、自动测试连接。
        </div>
      )}
      {authTest !== 'idle' && (
        <div className={authTest === 'passed' ? 'success-box' : authTest === 'failed' ? 'error-box' : 'notice-box'}>
          {authTest === 'testing' ? '正在测试连接…' : authTestMsg}
          {authTest !== 'testing' && (
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" onClick={onRetest}>
                重新测试
              </button>
            </div>
          )}
        </div>
      )}
      {/* v0.33.0: the flow message sits last, right above the
          manual-paste entry (code box + 换取 Token) — an exchange
          error used to render up top in a neutral box, far from
          the button that failed. Errors are error-box (red). */}
      {oauthMsg && <div className={oauthMsg.tone === 'error' ? 'error-box' : 'notice-box'}>{oauthMsg.text}</div>}
      {exchangeRetryable && (
        <div style={{ display: 'flex', gap: 8, margin: '12px 0' }}>
          <button className="btn-primary" disabled={oauthBusy} onClick={onRetryExchange}>
            重新换取（不用重新授权）
          </button>
        </div>
      )}
    </>
  )
}

// “?”悬浮提示：鼠标悬停或键盘聚焦时在图标上方弹出说明气泡。
// 气泡朝上弹：弹窗底部是操作栏，朝下弹会被挡住。
// v0.53.0：Sidebar 的网盘区标题旁复用同一枚气泡。
// v0.55.0：气泡在滚动容器里会被裁掉——侧栏只有 248px 宽，
// 250px 的气泡上下左右都放不下（.sidebar-scroll 的 overflow-y
// 是 auto，CSS 规定另一轴也会被算成 auto，改 CSS 救不了）。
// 所以 Sidebar 那一处用 portal：气泡经 createPortal 挂到
// document.body，用 fixed 定位按图标的 bounding rect 算位置
// （图标下方、右对齐、夹进视口），彻底脱离滚动容器的裁剪；
// 任何滚动都直接关掉（fixed 气泡不会跟着触发器走）。
// 弹窗里的用法不变，仍走原来的 CSS 绝对定位气泡。
export function HelpTip({ text, portal }: { text: string; portal?: boolean }) {
  const triggerRef = useRef<HTMLSpanElement>(null)
  const [open, setOpen] = useState(false)
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null)

  const show = () => {
    if (portal && triggerRef.current) {
      const r = triggerRef.current.getBoundingClientRect()
      const width = 250
      const left = Math.max(8, Math.min(r.right - width, window.innerWidth - width - 8))
      setPos({ top: r.bottom + 8, left })
    }
    setOpen(true)
  }
  const hide = () => setOpen(false)

  useEffect(() => {
    if (!portal || !open) return
    const onScroll = () => setOpen(false)
    window.addEventListener('scroll', onScroll, true)
    return () => window.removeEventListener('scroll', onScroll, true)
  }, [portal, open])

  return (
    <span
      ref={triggerRef}
      className="help-tip"
      tabIndex={0}
      aria-label={text}
      onMouseEnter={show}
      onMouseLeave={hide}
      onFocus={show}
      onBlur={hide}
    >
      ?
      {portal
        ? open &&
          pos &&
          createPortal(
            <span
              className="help-tip-bubble"
              style={{ position: 'fixed', top: pos.top, left: pos.left, bottom: 'auto', transform: 'none', opacity: 1, visibility: 'visible' }}
            >
              {text}
            </span>,
            document.body,
          )
        : (
          <span className="help-tip-bubble">{text}</span>
        )}
    </span>
  )
}

// OwnAppSecretField — the "这个应用需要 Client Secret" checkbox +
// secret input, shared by the three OAuth branches that take a
// self-built app (Dropbox / Google Drive / OneDrive; v0.52.0: was
// three copies). Only the secret field's label differs per
// provider, so it comes in as a prop. The checkbox itself gets
// the global Drime checkbox style from tokens.css.
export function OwnAppSecretField({
  needSecret,
  onNeedSecretChange,
  clientSecret,
  onClientSecretChange,
  secretLabel,
}: {
  needSecret: boolean
  onNeedSecretChange: (v: boolean) => void
  clientSecret: string
  onClientSecretChange: (v: string) => void
  secretLabel: string
}) {
  return (
    <>
      <label style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 12 }}>
        <input type="checkbox" checked={needSecret} onChange={(e) => onNeedSecretChange(e.target.checked)} />
        这个应用需要 Client Secret
      </label>
      {needSecret && (
        <div className="field">
          <label>{secretLabel}</label>
          <input className="input" type="password" autoComplete="off" value={clientSecret} onChange={(e) => onClientSecretChange(e.target.value)} />
        </div>
      )}
    </>
  )
}

