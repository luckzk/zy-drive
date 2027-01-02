// SPDX-License-Identifier: MIT
// AddMountDialog — the "add a drive" wizard.
//   1. pick a provider (prototype Demo v8 .pickgrid: two-column
//      grid of big-logo cards, whole card clickable).
//   2. credentials — three shapes now:
//      - OAuth (Dropbox / Drive / OneDrive): authorize. (A) the
//        backend starts a one-shot loopback listener and the
//        browser jumps back with the code automatically — the
//        frontend polls PollOAuthCallback and exchanges without
//        the user copying anything; manual code paste stays as
//        the fallback. (B) the authorization source is an
//        explicit two-choice card row — "官方应用（一键授权）"
//        vs "自己的应用" — never a <details> triangle fold:
//        the builtin ZyDrive official Client ID is the primary
//        path, the user's own app (stored separately in
//        custom-oauth-clients.json, never overwriting the
//        builtin) is the second card; switching back to official
//        always finds the builtin intact. Without a builtin ID
//        the official card is disabled and "自己的应用" is the
//        default — never an error, never a blank page. Exception:
//        Google Drive defaults to "自己的应用" (recommended,
//        first card) because the builtin flow sends no Secret
//        and Google's exchange rejects it (2026-12-01实测);
//        the official card stays as the secondary path, marked
//        as a shared client that may be throttled or
//        unavailable. The per-provider app-console guide is an
//        always-visible info box, also never a <details> fold.
//      - Key-based (S3 / Drime / local folder): (C) one page —
//        fields + "测试连接" + "保存" on the same page, no step 3.
//        Saving is never blocked by the probe any more: a passed
//        test saves verified; saving without a passed test stores
//        the mount Verified=false ("未验证", marked in the sidebar
//        and Settings, re-testable from Settings → 网盘).
//      - QR (cloud189 天翼云盘, Phase 5): scan a QR code in the
//        189 app (primary) or log in with account + password
//        (fallback tab, -133 SMS branch). The loginID is a
//        single-use handoff (G5): the backend holds the confirmed
//        session in memory for 10 minutes and the wizard never
//        sees a token. There is NO separate in-component test:
//        TestMountConfig would consume the single-use session,
//        so the probe runs inside the save call itself (step 3,
//        skipProbe NOT set).
//   3. OAuth only: test & save — the backend probes the root
//      listing first and only persists when the probe succeeds,
//      so a failed test never saves a broken mount.
//
// Dialog layout: .dialog-flex — the title and the footer stay
// fixed; only the .dialog-body scrolls. Step 1's provider grid
// is never covered by the footer, and long step-2 forms scroll
// to the bottom with the buttons always visible.
//
// Dropbox / Drive / OneDrive auth, in order of preference:
//   a. One-click (builtin ZyDrive official app, public client +
//      PKCE, no secret) — when configured.
//   b. Self-built app: paste the app's Client ID / Secret,
//      generate the authorize link, authorize in your own
//      browser, the code jumps back automatically (A); manual
//      paste stays as fallback. OneDrive desktop apps are
//      usually public clients: PKCE instead of a secret (a
//      confidential web registration still works if a secret is
//      filled in; if the exchange ever complains the secret is
//      missing, fill one in).
//   c. Paste a token directly (fallback): a Dropbox generated
//      access token, a Google refresh token, or a OneDrive
//      refresh token.
// Drime is PAT-only in this wizard: paste a personal access token
// (Settings → Developers → Create token, All permission; never
// expires) plus an optional workspace id. The backend still keeps
// its Drime OAuth code, but the wizard no longer shows it — the
// OAuth fields only confused the form.
// Credentials are typed on the user's own Mac, encrypted at rest
// (AES-256-GCM, master key in the config dir), and never uploaded.
import { useEffect, useRef, useState } from 'react'
import QRCode from 'qrcode'
import { isDesktopShell } from '../rpc'
import type { AddMountInput, CustomOAuthApp, Mount, ProxyEntry } from '../rpc'
import {
  createSharePointLoadingTracker,
  pickSharePointDrive,
  sharePointAutoMountName,
  sharePointDriveSelectable,
  sharePointDrivesResponseCurrent,
  sharePointDrivesShouldAutoFetch,
  sharePointExtraOf,
  sharePointSelectionConsistent,
  sharePointFetchErrorText,
  sharePointRebindDecision,
  resolveSharePointDriveAfterFetch,
  sharePointTokenPlan,
  siteDisplayName,
  type AddMountInputWithExtra,
  type ProviderKind,
  type SharePointBinding,
  type SharePointDrive,
  type SharePointRebind,
  type SharePointSite,
} from '../lib/sharepoint'
import { api, friendlyError } from '../api/client'
import { useClosing } from './motion'
import { Cloud189Form, type Cloud189QRStatus } from './add-mount/cloud189-form'
import { KeyProviderForm } from './add-mount/key-form'
import { ConfirmStep, OAuthStep } from './add-mount/oauth-step'
import { ProviderGrid } from './add-mount/provider-grid'
import { isKeyProvider, isOAuthProvider, isQRProvider, PROVIDERS, type WizardStep } from './add-mount/providers'
import { SharePointDriveStep, SharePointNameStep, SharePointSiteStep } from './add-mount/sharepoint-step'
import { findReauthMount, oauthExchangeDecision, reauthConfigFromMount, reauthMountMissingVerdict, reauthSaveBlock, type ReauthConfigState } from '../lib/reauthConfig'
import { addedWorkspaceMounts, autoMountName, createWorkspaceFetchGuard, mergeExistingDrimeMounts, pickDefaultWorkspace, reauthWorkspaceMove, workspaceDisplayName, type ExistingDrimeMount, type WorkspaceMove } from '../lib/drimeWorkspace'
import Dialog from './Dialog'

export { HelpTip } from './add-mount/oauth'

export default function AddMountDialog({
  onClose,
  onAdded,
  initialProvider,
  initialStep,
  initialName,
  initialGroup,
  reauthMount,
  onToast,
  seedMounts,
  seedComplete = true,
  seedPendingIds = [],
}: {
  onClose: () => void
  onAdded: (m: Mount) => void
  // v0.31.0：“我的应用”保存/删除成功走右上角 Toast。
  onToast?: (message: string, tone?: 'ok' | 'error' | 'loading') => void
  // Re-auth entry (from Settings → 网盘 → 重新授权): open straight at
  // the credentials step for that provider, with the old name/group
  // prefilled. V0.9.0: saving updates the SAME mount in place
  // (UpdateMountCredentials) — jobs, groups and cache stay; no new
  // mount is created and the old one is never deleted.
  initialProvider?: ProviderKind
  initialStep?: 1 | 2
  initialName?: string
  initialGroup?: string
  reauthMount?: Mount
  // App 网盘列表种子：Drime 已添加标记第一帧就有，后台拉取纠正。
  seedMounts?: Mount[]
  // App 启动加载是否已结束：未结束时 listMounts 只回一部分，
  // 缺席不等于已移除/未添加（Drime 标记取并集、重授权保持
  // 读取中，补全后自动重读）。
  seedComplete?: boolean
  seedPendingIds?: string[]
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [step, setStep] = useState<WizardStep>(initialStep ?? 1)
  const [provider, setProvider] = useState<ProviderKind | null>(initialProvider ?? null)
  const [displayName, setDisplayName] = useState(initialName ?? '')
  const [group, setGroup] = useState(initialGroup ?? '')
  // v0.18.0: this mount's proxy — "" follows the global setting,
  // "direct" goes direct, an id uses that proxy-list entry. The
  // OAuth code exchange (below) travels through it too; the
  // Drime workspace list fetch still uses the global proxy
  // (there is no mount yet at that point). Re-auth prefills the
  // mount's saved choice.
  const [proxyRef, setProxyRef] = useState(reauthMount?.proxyRef ?? '')
  // 最新值镜像：OAuth 回调轮询的闭包是生成链接那一帧的，
  // 换 Token 时必须读最新代理/配置状态，不能读陈旧闭包。
  const proxyRefRef = useRef(proxyRef)
  proxyRefRef.current = proxyRef
  const seedCompleteRef = useRef(seedComplete)
  seedCompleteRef.current = seedComplete
  const seedPendingRef = useRef(seedPendingIds)
  seedPendingRef.current = seedPendingIds
  const [proxies, setProxies] = useState<ProxyEntry[]>([])
  useEffect(() => {
    void api
      .listProxies()
      .then(setProxies)
      .catch(() => setProxies([]))
  }, [])
  // S3
  const [endpoint, setEndpoint] = useState('')
  const [region, setRegion] = useState('us-east-1')
  const [bucket, setBucket] = useState('')
  const [prefix, setPrefix] = useState('')
  const [pathStyle, setPathStyle] = useState(false)
  const [accessKey, setAccessKey] = useState('')
  const [secretKey, setSecretKey] = useState('')
  // R2 free-tier monitoring (v0.72.25): optional Cloudflare
  // Account ID + API Token. Re-auth prefills the account id;
  // the token is never sent back to the frontend, so blank =
  // keep the saved one (hasCloudflareToken says one exists).
  const [cfAccountId, setCfAccountId] = useState(reauthMount?.cloudflareAccountId ?? '')
  const [cfApiToken, setCfApiToken] = useState('')
  // S3/R2 图床公开访问域名 (v0.72.26): custom domain or
  // pub-xxx.r2.dev; re-auth prefills, clearing turns off.
  const [publicDomain, setPublicDomain] = useState(reauthMount?.publicDomain ?? '')
  // 重授权现有配置防清（lib/reauthConfig）：种子行打开时上面
  // 三项是空的假值，打开即拉新鲜盘数据初始化；拉到前禁用保
  // 存与这三项的编辑，拉不到拦下保存给重试，绝不无提示清
  // 掉代理/公开域名/Cloudflare 账号。非重授权恒 ready。
  const [reauthConfigState, setReauthConfigState] = useState<ReauthConfigState>(
    reauthMount ? 'loading' : 'not-reauth',
  )
  const [reauthConfigError, setReauthConfigError] = useState<string | null>(null)
  const [freshReauthMount, setFreshReauthMount] = useState<Mount | null>(null)
  const reauthConfigGenRef = useRef(0)
  const loadReauthConfig = () => {
    if (!reauthMount) return
    const gen = ++reauthConfigGenRef.current
    setReauthConfigState('loading')
    setReauthConfigError(null)
    void api
      .listMounts()
      .then((mounts) => {
        if (reauthConfigGenRef.current !== gen) return
        const fresh = findReauthMount(mounts, reauthMount.id)
        if (!fresh) {
          // 冷启动部分列表里缺席 ≠ 已移除：盘还没建完时保持
          // 读取中，App 补全后下面的 effect 自动重读；加载
          // 已结束还找不到才是真移除。
          const verdict = reauthMountMissingVerdict({
            found: false,
            mountsLoading: !seedCompleteRef.current,
            mountPending: seedPendingRef.current.includes(reauthMount.id),
          })
          if (verdict === 'waiting') {
            setReauthConfigState('loading')
            setReauthConfigError(null)
            return
          }
          setReauthConfigState('failed')
          setReauthConfigError(`没找到「${reauthMount.displayName}」现在的设置，它可能已被移除。`)
          return
        }
        const cfg = reauthConfigFromMount(fresh)
        setProxyRef(cfg.proxyRef)
        setPublicDomain(cfg.publicDomain)
        setCfAccountId(cfg.cloudflareAccountId)
        setFreshReauthMount(fresh)
        // 工作区也以新鲜为准（旧缓存种子可能没带），但用户已
        // 经选了别的就不覆盖——加载中工作区选择还没开始，
        // 这里只在与种子一致时同步。
        if ((fresh.workspaceId ?? '') !== (reauthMount.workspaceId ?? '')) {
          setWorkspaceId(fresh.workspaceId ?? '')
          setSelectedWsName(fresh.workspaceLabel ?? '')
        }
        setReauthConfigState('ready')
      })
      .catch((e) => {
        if (reauthConfigGenRef.current !== gen) return
        setReauthConfigState('failed')
        setReauthConfigError(friendlyError(e))
      })
  }
  useEffect(() => {
    if (reauthMount) loadReauthConfig()
    return () => {
      reauthConfigGenRef.current += 1
    }
    // 只在对话框打开时拉一次；重试走横幅按钮。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  const reauthBlock = reauthSaveBlock(reauthConfigState)
  const configPending = reauthBlock !== null
  const reauthConfigStateRef = useRef(reauthConfigState)
  reauthConfigStateRef.current = reauthConfigState
  // App 补全后自动重读重授权设置：冷启动时盘没建完读不到，
  // 不用用户点「重新读取」。
  const prevSeedCompleteRef = useRef(seedComplete)
  useEffect(() => {
    const was = prevSeedCompleteRef.current
    prevSeedCompleteRef.current = seedComplete
    if (!was && seedComplete && reauthMount && reauthConfigStateRef.current !== 'ready') {
      loadReauthConfig()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [seedComplete])
  // 授权回调先于现有设置读到时排队的换 Token：设置读到后
  // 自动续换，code 不丢、也不拿假代理去换。
  const pendingExchangeRef = useRef<{ code: string; state?: string } | null>(null)
  const exchangeCodeRef = useRef<((autoCode?: string, stateOverride?: string) => Promise<void>) | null>(null)
  const runAuthTestRef = useRef<((overrideTokens?: { accessToken: string; refreshToken: string }) => Promise<void>) | null>(null)
  useEffect(() => {
    if (reauthConfigState !== 'ready') return
    const pending = pendingExchangeRef.current
    if (!pending) return
    pendingExchangeRef.current = null
    void exchangeCodeRef.current?.(pending.code, pending.state)
  }, [reauthConfigState])
  // OAuth
  const [clientId, setClientId] = useState('')
  const [clientSecret, setClientSecret] = useState('')
  const [accessToken, setAccessToken] = useState('')
  const [refreshToken, setRefreshToken] = useState('')
  const [authUrl, setAuthUrl] = useState('')
  const [code, setCode] = useState('')
  const [oauthBusy, setOauthBusy] = useState(false)
  const [oauthMsg, setOauthMsg] = useState<{ text: string; tone: 'info' | 'error' } | null>(null)
  // In-component connection test (2026-11-25 redesign): after the
  // token lands, the auth component itself probes the root listing
  // and shows the result here. Next is only enabled when the test
  // passed for the CURRENT credentials AND the name is filled.
  const [authTest, setAuthTest] = useState<'idle' | 'testing' | 'passed' | 'failed'>('idle')
  const [authTestMsg, setAuthTestMsg] = useState<string | null>(null)
  const [testedCredKey, setTestedCredKey] = useState<string | null>(null)
  // Network-kind exchange failure: the code is still good, so the
  // main flow offers one "重新换取（不用重新授权）" retry.
  const [exchangeRetryable, setExchangeRetryable] = useState(false)
  // Manual fallback entry (collapsed by default): the code box,
  // exchange button and token paste live here, never in the main
  // flow — the normal path is one click + auto return.
  const [showManual, setShowManual] = useState(false)
  // The auto-opened browser tab was blocked: show the link + a
  // manual "在浏览器里打开" button instead of failing silently.
  const [popupBlocked, setPopupBlocked] = useState(false)
  // Own-app secret: whether a self-built app needs a Secret
  // depends on the provider — Google requires one even for a
  // desktop-type client (2026-12-01: the exchange fails with
  // "client_secret is missing" without it), Dropbox / OneDrive
  // usually do not. The field only appears when the toggle says
  // so, and the toggle also decides whether the secret is sent
  // at exchange time.
  const [needSecret, setNeedSecret] = useState(false)
  // "保存为我的应用" checkbox: save the own app when the link is generated.
  const [saveCustomAppChecked, setSaveCustomAppChecked] = useState(true)
  // When the current authorize link was minted (ms epoch): the
  // code is only good for 10 minutes, and a code is single-use,
  // so the UI shows the time and never lets a dead code be
  // exchanged twice (Dropbox one-click fix, 2026-11-25).
  const [linkAt, setLinkAt] = useState<number | null>(null)
  // (B) builtin one-click client id: null = not loaded yet,
  // '' = official app not registered (self-built flow only).
  const [builtinClientId, setBuiltinClientId] = useState<string | null>(null)
  // (B) which app to authorize with — an explicit two-choice
  // card row, never a fold: 'builtin' = the ZyDrive official
  // app (one-click), 'custom' = the user's own app, stored
  // separately and never overwriting the builtin. Default is
  // builtin; when no builtin is configured it flips to custom.
  const [appSource, setAppSource] = useState<'builtin' | 'custom'>('builtin')
  // The user's own saved app for this provider (null = none
  // saved yet). The secret comes back in memory only, to prefill
  // the form for the exchange; it is never persisted by the
  // frontend anywhere.
  const [customApp, setCustomApp] = useState<CustomOAuthApp | null>(null)
  // v0.31.0：“我的应用”保存/删除成功走右上角 Toast；校验与失败
  // 留行内 error-box。旧的 customSavedMsg 行内通知框已删。
  const [customError, setCustomError] = useState<string | null>(null)
  const [confirmDeleteCustom, setConfirmDeleteCustom] = useState(false)
  // The Client ID / Secret the current authorize link was built
  // with: the exchange must use these, not whatever the form
  // holds now (the one-click flow never fills the form fields).
  const [linkClientId, setLinkClientId] = useState('')
  const [linkClientSecret, setLinkClientSecret] = useState('')
  // (A) auto-wait: the frontend polls PollOAuthCallback while the
  // user authorizes in the browser.
  const [waiting, setWaiting] = useState(false)
  const pollTimer = useRef<number | null>(null)
  const pollCount = useRef(0)
  const oauthStateRef = useRef('')
  // Link credentials ref (2026-11-26): same stale-closure class
  // as oauthState (fixed 2026-11-25) — the poll interval is
  // created inside genAuthLink, in the render BEFORE
  // setLinkClientId takes effect, so the exchangeCode the poll
  // calls still sees linkClientId === '' and the provider
  // rejects the auto-exchange with an empty Client ID; the
  // manual button reads the fresh state, which is why it works.
  const linkClientIdRef = useRef('')
  const linkClientSecretRef = useRef('')
  // The step the dialog was on before this render: the step-2
  // reset effect below must NOT run when the user comes back
  // from step 3 (confirm) — they only went back to fix the
  // name/group, and wiping the authorization + passed test there
  // would force a full re-authorize for a typo (2026-11-25).
  const prevStepRef = useRef(step)
  // Local
  const [localPath, setLocalPath] = useState('')
  // Drime
  const [workspaceId, setWorkspaceId] = useState(reauthMount?.workspaceId ?? '')
  // MEGA (C, one-page form): email + password login, optional 2FA.
  // The password is only ever sent to TestMountConfig /
  // AddMountWithCredentials in memory — it is never stored; the
  // backend keeps the exported session instead (see accounts.go).
  const [megaEmail, setMegaEmail] = useState('')
  const [megaPassword, setMegaPassword] = useState('')
  const [megaTwoFactor, setMegaTwoFactor] = useState('')
  // 189 天翼云盘 (Phase 5, QR 第三流): 扫码为主、密码为备用页签。
  // loginID 是单次交接 id (G5): 后端在内存里持有已确认的会
  // 话, 10 分钟过期; 前端永远拿不到 token。扫码的 uuid 由前
  // 端画成二维码 (qrcode 包) —— uuid 只进内存画图, 绝不写
  // 日志。密码走专用调用, -133 时留短信码输入框。
  const [qrTab, setQrTab] = useState<'qr' | 'password'>('qr')
  const [qrLoginId, setQrLoginId] = useState('')
  const [qrUuid, setQrUuid] = useState('')
  const [qrDataUrl, setQrDataUrl] = useState('')
  const [qrStatus, setQrStatus] = useState<Cloud189QRStatus>('idle')
  const [qrMsg, setQrMsg] = useState<{ text: string; tone: 'info' | 'success' | 'error' } | null>(null)
  const [qrBusy, setQrBusy] = useState(false)
  // 轮询控制: stop 信号 + 代次 (新一轮开始时旧循环直接退出,
  // 不再碰 state, 避免迟到的"已确认"覆盖新码的状态)。
  const qrStopRef = useRef(false)
  const qrGenRef = useRef(0)
  const qrLoginIdRef = useRef('')
  const qrRoundsRef = useRef(0)
  const qrFailStreakRef = useRef(0)
  // 密码备用页签: -133 时后端返回的 loginID 先留着, 等短信
  // 码提交成功后才算"已登录" (pwNeedSms 未清之前不能保存)。
  const [pwAccount, setPwAccount] = useState('')
  const [pwPassword, setPwPassword] = useState('')
  const [pwSmsCode, setPwSmsCode] = useState('')
  const [pwLoginId, setPwLoginId] = useState('')
  const [pwNeedSms, setPwNeedSms] = useState(false)
  const [pwBusy, setPwBusy] = useState(false)
  const [pwMsg, setPwMsg] = useState<{ text: string; tone: 'info' | 'success' | 'error' } | null>(null)
  // pCloud region for the OAuth flow: 'auto' probes US first,
  // 'us' / 'eu' pin the data centre. It only affects BeginOAuth
  // (which authorize/token host to use).
  const [pcloudRegion, setPcloudRegion] = useState('auto')
  // SharePoint（独立盘）：授权后选站点 → 选文档库 → 命名。
  // 列表与选择都绑当时用的 access token（spTokenRef）：换了
  // 账号重新授权 / 手动粘贴别的 Token，旧列表与选择作废，
  // 进第 3 步时按新 Token 重拉，绝不拿上一个账号的站点去
  // 建盘。代次守卫与 Drime 工作区同款，慢响应不覆盖新列表。
  const [spSites, setSpSites] = useState<SharePointSite[] | null>(null)
  const [spSitesLoading, setSpSitesLoading] = useState(false)
  const [spSitesError, setSpSitesError] = useState<string | null>(null)
  const [spSitesNotice, setSpSitesNotice] = useState<string | null>(null)
  const [spSitesTruncated, setSpSitesTruncated] = useState(false)
  const [spSiteSearch, setSpSiteSearch] = useState('')
  const [spSitesQuery, setSpSitesQuery] = useState('')
  // 粘贴站点 URL 直达；链接指向文档库时 spPreferredDriveRef
  // 记下要预选的库，选库步拉到列表后套用（不可选/没列出
  // 时不默认选别的库，明说让用户手动选）。
  const [spSiteUrl, setSpSiteUrl] = useState('')
  const [spSiteUrlLoading, setSpSiteUrlLoading] = useState(false)
  const [spSiteUrlError, setSpSiteUrlError] = useState<string | null>(null)
  const spPreferredDriveRef = useRef<{ id: string; name: string } | null>(null)
  const [spSite, setSpSite] = useState<SharePointSite | null>(null)
  const [spDrives, setSpDrives] = useState<SharePointDrive[] | null>(null)
  const [spDrivesLoading, setSpDrivesLoading] = useState(false)
  const [spDrivesError, setSpDrivesError] = useState<string | null>(null)
  const [spDrive, setSpDriveState] = useState<SharePointDrive | null>(null)
  // 当前选库的同步镜像：选库列表慢响应回来时按它读用户
  // 最新选择（重新获取期间亲手改选的库），不能读发请求
  // 那一帧闭包里的旧 spDrive，否则慢响应会把亲手选的库
  // 换回旧选择。所有写选择都走统一 setter 同步 ref。
  const spDriveRef = useRef<SharePointDrive | null>(null)
  const setSpDrive = (drive: SharePointDrive | null) => {
    spDriveRef.current = drive
    setSpDriveState(drive)
  }
  const [spSaving, setSpSaving] = useState(false)
  const spTokenRef = useRef('')
  const spGuardRef = useRef(createWorkspaceFetchGuard())
  // loading 归属按链分开记（数据守卫仍三链共用）：被交叉操作
  // 取代的链结束时清自己的 loading，不永久卡死（见
  // createSharePointLoadingTracker）。
  const spLoadingRef = useRef(createSharePointLoadingTracker())
  // 选库链自己的代次守卫（不与站点/链接链共用）：换站点 /
  // 粘贴链接解析 / 换 Token 时失效它，旧站点的慢响应回来
  // 直接丢弃，绝不装到新站点名下（2026-12-31 审计竞态）。
  const spDrivesGenRef = useRef(0)
  // 当前选中站点的同步镜像：响应回来时按它校验站点没换。
  const spSiteRef = useRef<SharePointSite | null>(null)
  const spDrivesForRef = useRef('')
  // 作废在途的选库请求并清 loading：被作废的响应回来既不
  // 装列表也不自动选库，选库步靠自动拉取补上新站点的列表。
  const invalidateSpDrives = () => {
    spDrivesGenRef.current += 1
    setSpDrivesLoading(false)
  }
  // 选库套用的名字建议（与 Drime autoNameRef 同规矩：只在
  // 名字框为空或还留着上次建议时覆盖，用户改过的不动）。
  const spAutoNameRef = useRef('')
  // SharePoint 重新授权当前绑定（已存 drive_id / site_id）：
  // 打开向导就读，选库步按它预选原库并标「当前绑定」，绝不
  // 默认选列表第一个——多库站点一路下一步会静默换绑，名字
  // 不变、同步/挂载/缓存全指向新库。读不到 = unknown：不
  // 默认选、要求明确点选、保存前走换绑确认。首次添加 idle。
  const isSharePointReauth = !!reauthMount && initialProvider === 'sharepoint'
  const [spBinding, setSpBinding] = useState<SharePointBinding | null>(null)
  const [spBindingState, setSpBindingState] = useState<'idle' | 'loading' | 'ready' | 'failed'>(
    isSharePointReauth ? 'loading' : 'idle',
  )
  // 绑定的最新值镜像：选库响应回来时按它判可选性，绑定
  // 在拉列表期间迟到读到也不能用发请求时的旧闭包判。
  const spBindingRef = useRef<SharePointBinding | null>(null)
  spBindingRef.current = spBinding
  const spBindingStateRef = useRef(spBindingState)
  spBindingStateRef.current = spBindingState
  const spBindingGenRef = useRef(0)
  const loadSpBinding = () => {
    if (!reauthMount) return
    const gen = ++spBindingGenRef.current
    setSpBindingState('loading')
    void api
      .getSharePointBinding(reauthMount.id)
      .then((binding) => {
        if (spBindingGenRef.current !== gen) return
        setSpBinding(binding)
        setSpBindingState('ready')
      })
      .catch(() => {
        if (spBindingGenRef.current !== gen) return
        setSpBinding(null)
        setSpBindingState('failed')
      })
  }
  useEffect(() => {
    if (isSharePointReauth) loadSpBinding()
    return () => {
      spBindingGenRef.current += 1
    }
    // 只在对话框打开时读一次；重试走选库步的「重新读取」。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  // 待确认的换绑（选的不是原库 / 绑定未知）：保存前弹窗，
  // 确认才真保存，取消回选库步。与 Drime wsMoveConfirm 同款。
  const [spRebindConfirm, setSpRebindConfirm] = useState<SharePointRebind | null>(null)
  // 当前选库是不是用户亲手点的：绑定迟到（库列表先拉完）时
  // 只补预选原库，绝不覆盖用户已经明确选的库。
  const spDriveExplicitRef = useRef(false)
  // 亲手选的库刚被清掉（重新获取后不在列表/不可选）：
  // 抑制绑定 effect 静默选回原库，等用户亲手选；亲手选、
  // 换站点、粘贴链接、换 Token 时解除。
  const spSuppressAutoPickRef = useRef(false)
  // Drime workspace picker (V0.9.0): workspaces for the pasted
  // token, fetched from GET /me/workspaces — pick from the list,
  // never type a number. Single workspace auto-selects.
  const [workspaces, setWorkspaces] = useState<import('../rpc').DrimeWorkspace[] | null>(null)
  const [wsLoading, setWsLoading] = useState(false)
  const [wsError, setWsError] = useState<string | null>(null)
  const [wsManual, setWsManual] = useState(false)
  // Which Drime account the pasted token belongs to, learned from
  // the workspace-list fetch ("" = unknown). Already-added marking
  // is per account, and the identity rides into the save input.
  // Editing the token clears it: it described the old token.
  const [drimeAccountId, setDrimeAccountId] = useState('')
  // Display name of the current workspace selection, kept when
  // the fetched list is cleared (token edit) so the form can still
  // say 当前选择：X（ID N） instead of silently dropping to
  // personal space. Seeded from the re-auth mount's own label.
  const [selectedWsName, setSelectedWsName] = useState(reauthMount?.workspaceLabel ?? '')
  // Generation guard: a slow workspace-list response for a
  // previous token/fetch must never overwrite the current list.
  const wsGuardRef = useRef(createWorkspaceFetchGuard())
  // Pending re-auth workspace-move confirmation (see saveKeyMount).
  const [wsMoveConfirm, setWsMoveConfirm] = useState<WorkspaceMove | null>(null)
  // Token edit: the fetched list and account identity belong to
  // the old token, so they go — but the workspace SELECTION stays.
  // Clearing it here was the silent-move bug: re-authorizing a
  // team-workspace mount, pasting a fresh token and saving
  // without re-fetching quietly rebound the mount to personal
  // space. The kept selection is shown in the form, and saving
  // onto a different workspace asks first (wsMoveConfirm).
  const onDrimeTokenChange = (value: string) => {
    setAccessToken(value)
    wsGuardRef.current.invalidate()
    setWorkspaces(null)
    setWsError(null)
    setWsLoading(false)
    setDrimeAccountId('')
  }
  // Existing Drime mounts, for marking workspaces already added.
  const [existingDrime, setExistingDrime] = useState<ExistingDrimeMount[]>(() =>
    (seedMounts ?? [])
      .filter((m) => m.provider === 'drime')
      .map((m) => ({ id: m.id, displayName: m.displayName, workspaceId: m.workspaceId ?? '', accountId: m.drimeAccountId ?? '' })),
  )
  // 种子标记留底：部分列表合并时种子独有行保留（慢盘的
  // 「已添加」不被抹掉），完整列表才以新鲜结果为准。
  const seedExistingDrimeRef = useRef(existingDrime)
  useEffect(() => {
    if (provider !== 'drime') return
    let cancelled = false
    const completeAtStart = seedCompleteRef.current
    void api
      .listMounts()
      .then((mounts) => {
        if (cancelled) return
        const fresh = (mounts ?? [])
          .filter((m) => m && m.provider === 'drime')
          .map((m) => ({ id: m.id, displayName: m.displayName, workspaceId: m.workspaceId ?? '', accountId: m.drimeAccountId ?? '' }))
        setExistingDrime(mergeExistingDrimeMounts(seedExistingDrimeRef.current, fresh, completeAtStart))
      })
      .catch(() => undefined)
    return () => {
      cancelled = true
    }
    // seedComplete 翻转后重拉完整集，标记按完整集纠正。
  }, [provider, seedComplete])
  // The last auto-suggested display name: picking a workspace
  // fills "Drime · <name>" only while the field is empty or still
  // holds that suggestion — a name the user typed is never clobbered.
  const autoNameRef = useRef('')
  const selectWorkspace = (id: string, list: import('../rpc').DrimeWorkspace[] | null = workspaces) => {
    setWorkspaceId(id)
    const w = list?.find((x) => String(x.id) === id.trim())
    setSelectedWsName(w ? workspaceDisplayName(w) : '')
    if (!w) return
    const suggestion = autoMountName(w)
    if (!displayName.trim() || displayName === autoNameRef.current) {
      autoNameRef.current = suggestion
      setDisplayName(suggestion)
    }
  }
  const fetchWorkspaces = async () => {
    if (reauthBlock) {
      setWsError(reauthBlock)
      return
    }
    const token = accessToken.trim()
    if (!token) {
      setWsError('请先粘贴个人访问令牌，再获取工作区列表。')
      return
    }
    const mine = wsGuardRef.current.begin()
    setWsLoading(true)
    setWsError(null)
    try {
      const [result, mounts] = await Promise.all([
        api.listDrimeWorkspaces(token),
        // 拉不到已添加列表就保留种子标记（null），不许用空
        // 数组把种子抹掉后假装一个都没添加。
        api.listMounts().catch(() => null),
      ])
      // A newer fetch (or a token edit) superseded this one while
      // it was in flight: its list/account/selection must not
      // overwrite the current state.
      if (!wsGuardRef.current.isCurrent(mine)) return
      const list = result?.workspaces ?? []
      const accountId = result?.accountId ?? ''
      const existing = mounts
        ? mounts
            .filter((m) => m && m.provider === 'drime')
            .map((m) => ({ id: m.id, displayName: m.displayName, workspaceId: m.workspaceId ?? '', accountId: m.drimeAccountId ?? '' }))
        : existingDrime
      if (mounts) setExistingDrime(existing)
      setWorkspaces(list)
      setDrimeAccountId(accountId)
      // Always land on a highlighted, selectable card: keep the
      // current pick when still valid (re-auth keeps its current
      // workspace), else personal space, else the first
      // not-yet-added workspace. Never the old silent "nothing
      // highlighted but saves onto personal space" — and when the
      // pick does change on a re-auth, saving asks first.
      const added = addedWorkspaceMounts(existing, reauthMount?.id, accountId)
      const picked = pickDefaultWorkspace(list, workspaceId, added)
      if (picked !== '') selectWorkspace(picked, list)
      else {
        setWorkspaceId('')
        setSelectedWsName('')
      }
    } catch (e) {
      if (wsGuardRef.current.isCurrent(mine)) setWsError(friendlyError(e))
    } finally {
      if (wsGuardRef.current.isCurrent(mine)) setWsLoading(false)
    }
  }

  // S3 bucket picker (v0.41.0)：用填好的 key 去列这个 key 能访问
  // 的 bucket，列出来供选择。做法与 Drime 工作区列表同款（按钮
  // + 加载态 + 行内人话错误）。手输一直保留：有的 key 只被授
  // 权了单个 bucket、ListBuckets 会拒绝或返回空，那种情况还
  // 能自己填。key / 地址 / 区域改了，旧列表就作废。
  const [buckets, setBuckets] = useState<string[] | null>(null)
  const [bucketLoading, setBucketLoading] = useState(false)
  const [bucketError, setBucketError] = useState<string | null>(null)
  const resetBuckets = () => {
    setBuckets(null)
    setBucketError(null)
  }
  const fetchBuckets = async () => {
    if (reauthBlock) {
      setBucketError(reauthBlock)
      return
    }
    if (!accessKey.trim() || !secretKey.trim()) {
      setBucketError('请先填 AccessKey 与 SecretKey，再获取 bucket 列表。')
      return
    }
    setBucketLoading(true)
    setBucketError(null)
    try {
      const list = await api.listS3Buckets(buildInput())
      setBuckets(list)
      if (list.length === 1 && !bucket.trim()) {
        setBucket(list[0])
      } else if (list.length === 0) {
        setBucketError('这个 key 下没有 bucket，或没有列出 bucket 的权限，可以直接手输桶名。')
      }
    } catch (e) {
      setBucketError(friendlyError(e))
    } finally {
      setBucketLoading(false)
    }
  }
  // (C) one-page form test state. testedKey is the exact input the
  // last passed test ran against: editing any field after a pass
  // makes the test stale, and saving then stores unverified.
  const [testState, setTestState] = useState<'idle' | 'testing' | 'passed' | 'failed'>('idle')
  const [testMsg, setTestMsg] = useState<string | null>(null)
  const [testedKey, setTestedKey] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  // 保存 in-flight 守卫（ref，同步生效）：state 的 disabled
  // 要等重渲染，双击的第二下可能在那之前就进来；后端串行
  // 锁只排队不去重，无重复守卫的盘会建出两个。各保存入口
  // 共用这一把，任一保存进行中其余入口直接返回。
  const saveInFlightRef = useRef(false)
  // Step 3 (OAuth only)
  const [testing, setTesting] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [formError, setFormError] = useState<string | null>(null)

  const chosen = PROVIDERS.find((p) => p.kind === provider) ?? null
  // 189 向导只有 2 步：第 2 步登录成功后直接保存（用户 2026-12-02：
  // 第 3 步确认页重复，第 2 步就可以保存）。OAuth 仍是 3 步。
  const isSharePoint = provider === 'sharepoint'
  const totalSteps = isKeyProvider(provider) || isQRProvider(provider) ? 2 : isSharePoint ? 5 : 3
  const stepLabel =
    step === 1
      ? '选厂商'
      : step === 2
        ? isKeyProvider(provider)
          ? '填表单（一页）'
          : isQRProvider(provider)
            ? '扫码登录'
            : '授权'
        : isSharePoint
          ? step === 3
            ? '选站点'
            : step === 4
              ? '选文档库'
              : '命名并保存'
          : '测试并保存'

  // 189 登录是否已完成:扫码须是"已确认",密码须登录成功且
  // 短信(如有)已提交。loginID 取扫码的(已确认)或密码的
  // (短信已清),供 buildInput 传给后端单次取用。
  const cloud189Ready =
    isQRProvider(provider) && (qrStatus === 'confirmed' || (pwLoginId !== '' && !pwNeedSms))
  const cloud189LoginId = qrStatus === 'confirmed' ? qrLoginId : pwLoginId !== '' && !pwNeedSms ? pwLoginId : ''

  const stopWaiting = (cancelRemote: boolean) => {
    if (pollTimer.current !== null) {
      window.clearInterval(pollTimer.current)
      pollTimer.current = null
    }
    setWaiting(false)
    if (cancelRemote && oauthStateRef.current) {
      const st = oauthStateRef.current
      oauthStateRef.current = ''
      void api.cancelOAuth(st).catch(() => undefined)
    }
  }

  // 189 扫码轮询 (Phase 5): 后端每轮只 poll 20 秒, 前端按
  // 状态循环调下一轮, 直到成功 / 过期 / 用户取消。网络闪断
  // 给一次重试 (§6), 连续失败才报错; 30 轮 (10 分钟) 封顶,
  // 避免死循环。gen 校验保证迟到的旧轮次不再碰 state。
  const stopCloud189QR = (cancelRemote: boolean) => {
    qrStopRef.current = true
    qrGenRef.current += 1
    if (cancelRemote && qrLoginIdRef.current) {
      const id = qrLoginIdRef.current
      qrLoginIdRef.current = ''
      void api.cancelCloud189QRCode(id).catch(() => undefined)
    }
  }

  const pollCloud189QR = async (loginID: string, gen: number) => {
    qrStopRef.current = false
    qrRoundsRef.current = 0
    qrFailStreakRef.current = 0
    while (!qrStopRef.current && qrGenRef.current === gen) {
      if (qrRoundsRef.current >= 30) {
        setQrStatus('expired')
        setQrMsg({ text: '扫码超时（10 分钟）：请点“重新获取二维码”。', tone: 'error' })
        return
      }
      qrRoundsRef.current += 1
      let res
      try {
        res = await api.pollCloud189QRCode(loginID)
      } catch (e) {
        // §6: 轮询失败 (网络闪断) 不直接判失败, 给一次重试。
        qrFailStreakRef.current += 1
        if (qrFailStreakRef.current <= 1) continue
        setQrMsg({ text: friendlyError(e), tone: 'error' })
        return
      }
      if (!res) {
        qrFailStreakRef.current += 1
        if (qrFailStreakRef.current <= 1) continue
        setQrMsg({ text: '扫码状态没取到，请点“重新获取二维码”。', tone: 'error' })
        return
      }
      qrFailStreakRef.current = 0
      if (qrGenRef.current !== gen) return
      if (res.status === 'confirmed') {
        setQrStatus('confirmed')
        setQrMsg({ text: '扫码成功：已登录，可以直接保存了。', tone: 'success' })
        return
      }
      if (res.status === 'expired') {
        setQrStatus('expired')
        setQrMsg({ text: '二维码已过期，请重新获取。', tone: 'error' })
        return
      }
      // waiting / scanned: 继续下一轮。"scanned" 是"已扫码,
      // 等手机上确认", 不是"未扫码"——文案上区分开。
      setQrStatus(res.status === 'scanned' ? 'scanned' : 'waiting')
    }
  }

  const beginCloud189QR = async () => {
    if (!isQRProvider(provider)) return
    // 扫码登录走这个盘的代理：现有设置没读到前不开始，读到
    // 后下面的 effect 会自动补上二维码。
    if (reauthBlock) {
      setQrMsg({ text: reauthBlock, tone: 'info' })
      return
    }
    // 先停上一轮 (只停本地循环; 上一轮 loginID 的后端会话
    // 10 分钟自过期, 见 CancelCloud189QRCode 注释)。
    qrStopRef.current = true
    qrGenRef.current += 1
    setQrBusy(true)
    setQrMsg(null)
    setQrUuid('')
    setQrDataUrl('')
    try {
      const r = await api.beginCloud189QRCode(proxyRef)
      const gen = qrGenRef.current
      setQrLoginId(r.loginId)
      qrLoginIdRef.current = r.loginId
      setQrUuid(r.uuid)
      setQrStatus('waiting')
      setError(null)
      void pollCloud189QR(r.loginId, gen)
    } catch (e) {
      setQrMsg({ text: friendlyError(e), tone: 'error' })
    } finally {
      setQrBusy(false)
    }
  }

  // 189 密码登录 (备用页签): 成功直接持有会话; -133 时后端
  // 返回 needSms, 短信码提交成功后才算"已登录"。
  const beginCloud189Password = async () => {
    if (reauthBlock) {
      setPwMsg({ text: reauthBlock, tone: 'info' })
      return
    }
    if (!pwAccount.trim() || !pwPassword) {
      setPwMsg({ text: '请填账号和密码。', tone: 'error' })
      return
    }
    setPwBusy(true)
    setPwMsg(null)
    try {
      const r = await api.beginCloud189PasswordLogin(pwAccount.trim(), pwPassword, proxyRef)
      setPwLoginId(r.loginId)
      if (r.needSms) {
        setPwNeedSms(true)
        setPwMsg({ text: '这次登录要短信验证：验证码已发到手机，填好点“提交验证码”。', tone: 'info' })
      } else {
        setPwNeedSms(false)
        setError(null)
        setPwMsg({ text: '登录成功，可以直接保存了。', tone: 'success' })
      }
    } catch (e) {
      setPwMsg({ text: friendlyError(e), tone: 'error' })
    } finally {
      setPwBusy(false)
    }
  }

  // 重授权 189：打开时二维码因现有设置未读到被推迟，读到后
  // 自动补上，不用用户再点一次。
  const qrAutoBeganRef = useRef(false)
  useEffect(() => {
    if (
      reauthMount &&
      reauthConfigState === 'ready' &&
      isQRProvider(provider) &&
      step === 2 &&
      qrStatus === 'idle' &&
      !qrUuid &&
      !qrAutoBeganRef.current
    ) {
      qrAutoBeganRef.current = true
      void beginCloud189QR()
    }
    // beginCloud189QR 每渲染重建，靠 qrAutoBeganRef 防重复。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [reauthConfigState, provider, step, qrStatus, qrUuid])

  const submitCloud189SMS = async () => {
    if (!pwSmsCode.trim()) {
      setPwMsg({ text: '请填短信验证码。', tone: 'error' })
      return
    }
    setPwBusy(true)
    setPwMsg(null)
    try {
      await api.submitCloud189SMSCode(pwLoginId, pwSmsCode.trim())
      setPwNeedSms(false)
      setError(null)
      setPwMsg({ text: '验证成功，可以直接保存了。', tone: 'success' })
    } catch (e) {
      // 验证码错了不销毁待决登录: 后端留着同一套参数可重试。
      setPwMsg({ text: friendlyError(e), tone: 'error' })
    } finally {
      setPwBusy(false)
    }
  }

  // Dialog closed (or unmounted) mid-authorization: stop polling
  // and free the loopback port instead of waiting out the expiry.
  useEffect(
    () => () => {
      if (pollTimer.current !== null) window.clearInterval(pollTimer.current)
      if (oauthStateRef.current) void api.cancelOAuth(oauthStateRef.current).catch(() => undefined)
      // 189 扫码同理: 对话框关了就停轮询、调后端取消, 不得留
      // 后台轮询空转 (§6)。
      qrStopRef.current = true
      if (qrLoginIdRef.current) void api.cancelCloud189QRCode(qrLoginIdRef.current).catch(() => undefined)
    },
    []
  )

  // Entering the OAuth step: ask the backend whether a builtin
  // ZyDrive official Client ID is configured and whether the user
  // has saved their own app for this provider, and reset any
  // leftover authorize state from a previous provider. Default
  // source is the official app — except Google Drive, which
  // defaults to "自己的应用": the builtin flow sends no Secret
  // and Google's exchange rejects it (2026-12-01实测), so the
  // own app is the recommended main path there. When no builtin
  // is configured it flips to "自己的应用" so the step is never
  // a dead end.
  useEffect(() => {
    const fromStep = prevStepRef.current
    prevStepRef.current = step
    if (step !== 2) return
    if (isQRProvider(provider)) {
      // Coming back from step 3 keeps the confirmed login: the
      // user only went back to fix the name/group. Fresh entry
      // resets the QR/password state and fetches a code right
      // away, so the code is already on screen.
      if (fromStep === 3) return
      stopCloud189QR(false)
      setQrTab('qr')
      setQrLoginId('')
      qrLoginIdRef.current = ''
      setQrUuid('')
      setQrDataUrl('')
      setQrStatus('idle')
      setQrMsg(null)
      setPwAccount('')
      setPwPassword('')
      setPwSmsCode('')
      setPwLoginId('')
      setPwNeedSms(false)
      setPwMsg(null)
      setFormError(null)
      setError(null)
      void beginCloud189QR()
      return
    }
    if (!isOAuthProvider(provider)) return
    // Coming back from step 3 (confirm) keeps the authorization
    // and the passed test: the user only went back to fix the
    // name/group. The reset below runs only when entering step 2
    // fresh (from step 1, or after picking another provider).
    if (fromStep === 3) return
    stopWaiting(false)
    setAuthUrl('')
    setCode('')
    setOauthMsg(null)
    setAuthTest('idle')
    setAuthTestMsg(null)
    setTestedCredKey(null)
    setExchangeRetryable(false)
    setShowManual(false)
    setPopupBlocked(false)
    // Google Drive defaults the Secret toggle on: Google's
    // exchange requires a Secret even for a desktop-type client
    // (2026-12-01实测); Dropbox / OneDrive stay off by default.
    setNeedSecret(provider === 'drive')
    setLinkAt(null)
    setBuiltinClientId(null)
    setCustomApp(null)
    setCustomError(null)
    setConfirmDeleteCustom(false)
    setAppSource(provider === 'drive' ? 'custom' : 'builtin')
    void api
      .builtinOAuthClientID(provider)
      .then((id) => {
        setBuiltinClientId(id ?? '')
        if (!id) setAppSource('custom')
      })
      .catch(() => {
        setBuiltinClientId('')
        setAppSource('custom')
      })
    void api
      .getCustomOAuthApp(provider)
      .then((c) => {
        setCustomApp(c ?? null)
        // A saved app that carries a secret is a Web-type app:
        // show its Secret field so the exchange still sends it.
        if (c?.hasSecret) setNeedSecret(true)
      })
      .catch(() => setCustomApp(null))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [step, provider])

  // 189 二维码由前端画: 后端只给 uuid (Phase 1 偏差 2), 二维
  // 码内容就是 uuid 本身 (OpenList 同款, 纠错 M)。uuid 只进
  // 内存画图, 绝不写日志。白底容器保证深色模式下也能扫。
  useEffect(() => {
    if (!qrUuid) {
      setQrDataUrl('')
      return
    }
    let cancelled = false
    QRCode.toDataURL(qrUuid, { width: 256, margin: 2, errorCorrectionLevel: 'M' })
      .then((url) => {
        if (!cancelled) setQrDataUrl(url)
      })
      .catch(() => {
        if (!cancelled) setQrMsg({ text: '二维码生成失败，请点“重新获取二维码”。', tone: 'error' })
      })
    return () => {
      cancelled = true
    }
  }, [qrUuid])

  const buildInput = (): AddMountInputWithExtra => ({
    displayName: displayName.trim(),
    provider: provider as AddMountInput['provider'],
    group: group.trim() || undefined,
    endpoint: endpoint.trim() || undefined,
    region: region.trim() || undefined,
    bucket: bucket.trim() || undefined,
    prefix: prefix.trim() || undefined,
    pathStyle: pathStyle || undefined,
    accessKey: accessKey || undefined,
    secretKey: secretKey || undefined,
    cloudflareAccountId: cfAccountId.trim() || undefined,
    cloudflareApiToken: cfApiToken.trim() || undefined,
    publicDomain: publicDomain.trim() || undefined,
    accessToken: accessToken || undefined,
    refreshToken: refreshToken || undefined,
    // One-click builtin flow: the auth link and the code exchange
    // used the builtin Client ID (linkClientId), but the saved
    // mount used to store only the typed clientId state — empty
    // in the builtin flow — so the first token refresh after the
    // access token expired failed with invalid_client. Store the
    // builtin ID here (the backend also heals existing rows on
    // load); the custom flow still stores the typed ID.
    // Empty fields with a saved own app (re-auth): the link was
    // built from the saved app, so store that ID / Secret on the
    // mount too — storing "" would break the first token refresh.
    clientId:
      (appSource === 'builtin' && builtinClientId
        ? builtinClientId
        : clientId.trim() || linkClientId || customApp?.clientId || '') || undefined,
    clientSecret:
      clientSecret ||
      (linkClientId && (clientId.trim() || linkClientId) === linkClientId ? linkClientSecret : '') ||
      (customApp && (clientId.trim() || linkClientId || customApp.clientId) === customApp.clientId
        ? (customApp.clientSecret ?? '')
        : '') ||
      undefined,
    workspaceId: workspaceId.trim() || undefined,
    workspaceName:
      provider === 'drime'
        ? (() => {
            const w = workspaces?.find((x) => String(x.id) === workspaceId.trim())
            if (w) return workspaceDisplayName(w)
            // List cleared by a token edit but selection kept:
            // the remembered name still describes it.
            return workspaceId.trim() && selectedWsName ? selectedWsName : undefined
          })()
        : undefined,
    // Identity of the pasted token's account, learned with the
    // workspace list; the backend re-resolves it at a probed save
    // and persists it for the per-account duplicate guard.
    drimeAccountId: provider === 'drime' && drimeAccountId ? drimeAccountId : undefined,
    localPath: localPath.trim() || undefined,
    megaEmail: megaEmail.trim() || undefined,
    megaPassword: megaPassword || undefined,
    megaTwoFactor: megaTwoFactor.trim() || undefined,
    pcloudRegion: pcloudRegion || undefined,
    // 189 单次交接 (G5): 扫码的 loginID 或密码的 loginID
    // (短信已清), 后端在 mountConfig 里一次取走; 账号名
    // 供挂载列表显示 (nonSecretConfig 只存这一个)。
    cloud189LoginId: cloud189LoginId || undefined,
    cloud189Account: (qrStatus === 'confirmed' ? undefined : pwAccount.trim()) || undefined,
    // SharePoint: extra 带选中的站点 / 文档库（契约字段名
    // drive_id / site_id / site_name / drive_name）。没选完
    // 时 undefined，半成品 extra 不进保存。
    extra: isSharePoint ? sharePointExtraOf(spSite, spDrive) : undefined,
    // "" is explicit here (follow the global setting), not
    // "unset": the wizard always records the choice, including
    // re-auth (which would otherwise silently keep the old one).
    proxyRef,
  })

  const validateStep2 = (): string | null => {
    // SharePoint 第 2 步只授权，名字在第 5 步选完文档库才填。
    if (!isSharePoint && !displayName.trim()) return '请给网盘起个名字。'
    switch (provider) {
      case 's3': {
        // Re-auth with both keys blank keeps the stored
        // credentials (backend keep-creds path) — that is how
        // a Cloudflare monitoring token gets added to an
        // existing R2 mount without re-typing the S3 keys.
        const keepCreds = !!reauthMount && !accessKey.trim() && !secretKey.trim()
        if (
          (cfAccountId.trim() === '') !== (cfApiToken.trim() === '') &&
          !((freshReauthMount ?? reauthMount)?.hasCloudflareToken && cfAccountId.trim() !== '' && cfApiToken.trim() === '')
        ) {
          return 'R2 免费额度监控需要 Cloudflare Account ID 和 API Token 都填；不想监控就都留空。'
        }
        if (keepCreds) return null
        if (!bucket.trim()) return '请填桶名（Bucket）。'
        if (bucket.trim().includes('/')) return '桶名里不能有 /：桶名就是一个名字，桶里面的子文件夹请填到“桶内前缀”里。'
        {
          const p = prefix.trim().replace(/^\/+|\/+$/g, '')
          const b = bucket.trim()
          if (p === b) return '桶内前缀不能就是桶名本身。'
          if (p.startsWith(`${b}/`)) return '前缀里不要再填桶名。'
        }
        if (!accessKey.trim() || !secretKey.trim()) return '请填 AccessKey 和 SecretKey。'
        return null
      }
      case 'dropbox':
      case 'drive':
      case 'onedrive':
      case 'sharepoint':
      case 'box':
      case 'pcloud':
        if (!accessToken.trim() && !refreshToken.trim()) return '请先用授权码换取 Token，或直接粘贴 Access Token / Refresh Token。'
        return null
      case 'mega':
        if (!megaEmail.trim() || !megaPassword) return '请填 MEGA 账号邮箱和密码。'
        return null
      case 'cloud189':
        if (!cloud189Ready) return '请先完成扫码登录（或账号密码登录）。'
        return null
      case 'drime':
        // PAT-only: the wizard no longer shows any OAuth fields for
        // Drime, so only the personal access token is required.
        if (!accessToken.trim()) return '请粘贴个人访问令牌（Access Token）。'
        if (workspaceId.trim() !== '' && !/^\d+$/.test(workspaceId.trim())) return '工作区 ID 只能是数字，例如 8762；留空就是个人空间。'
        return null
      case 'local':
        if (!localPath.trim()) return '请填本地文件夹的绝对路径，例如 /Users/zy/照片。'
        if (!localPath.trim().startsWith('/')) return '本地路径必须是绝对路径，以 / 开头。'
        return null
      default:
        return '请先选一个网盘。'
    }
  }

  // 本地文件夹（v0.56.0）：原生文件夹选择器（DesktopService.
  // PickFolders，可多选，取第一个），不用手敲路径。取消选择
  // 返回空数组，什么都不做；失败走 formError。
  const handlePickLocalFolder = async () => {
    if (!isDesktopShell()) {
      setFormError('选择文件夹仅在 ZyDrive 桌面窗口中可用。')
      return
    }
    try {
      const paths = await api.pickFolders()
      if (paths.length > 0) {
        setLocalPath(paths[0])
        setFormError(null)
      }
    } catch (e) {
      setFormError(friendlyError(e))
    }
  }

  const goStep3 = () => {
    if (reauthBlock) {
      setFormError(reauthBlock)
      return
    }
    const err = validateStep2()
    if (err) {
      setFormError(err)
      return
    }
    if (!canGoStep3) {
      setFormError(nextHint ?? '请先完成授权并通过连接测试。')
      return
    }
    setFormError(null)
    setError(null)
    setStep(3)
  }

  // The credential identity the last passed in-component test ran
  // against: the TOKENS only (provider + access/refresh token).
  // The probe (TestMountConfig) connects with the tokens — the
  // Client ID/Secret only matter for the exchange, not for the
  // connection — so switching the app source (builtin ↔ own app)
  // after a pass must NOT void it: the tokens are unchanged and
  // the probe result is still valid. Editing a token does void
  // it: the test result belongs to the old tokens.
  const currentCredKey = JSON.stringify({
    provider,
    accessToken: accessToken.trim(),
    refreshToken: refreshToken.trim(),
  })
  const testFresh = authTest === 'passed' && testedCredKey !== null && testedCredKey === currentCredKey
  // Next is only enabled when the in-component test passed for the
  // current credentials AND the name is filled (group optional).
  // When it is not, the hint names exactly what is missing.
  const nextHint: string | null = reauthBlock
    ? reauthBlock
    : !isSharePoint && !displayName.trim()
    ? '还差一步：请填写名字。'
    : isQRProvider(provider)
      ? !cloud189Ready
        ? qrStatus === 'expired'
          ? '还差一步：二维码已过期，点“重新获取二维码”。'
          : pwNeedSms
            ? '还差一步：短信验证码已发到手机，填好点“提交验证码”。'
            : '还差一步：请先完成扫码登录，或切到“账号密码”页签登录。'
        : null
      : !testFresh
        ? authTest === 'failed'
          ? '还差一步：连接测试未通过，请看上面的原因，修好后点“重新测试”。'
          : authTest === 'testing'
            ? '正在测试连接，请稍候…'
            : authTest === 'idle'
              ? accessToken.trim() || refreshToken.trim()
                ? '还差一步：已有 Token，展开下面的“手动粘贴”点“测试连接”，通过后就能下一步。'
                : '还差一步：请先完成授权，拿到 Token 后会自动测试连接。'
              : '还差一步：凭证改了，请点“重新测试”。'
        : null
  // 189 不走 in-component 测试 (单次会话会被 TestMountConfig
  // 耗掉): "已登录"就算通过, 探针在保存那一步里跑。
  const canGoStep3 = !configPending && (isQRProvider(provider)
    ? cloud189Ready && displayName.trim() !== ''
    : testFresh && (isSharePoint || displayName.trim() !== ''))

  // In-component connection test: probe the root listing with the
  // current credentials and show the result inside the auth
  // component. overrideTokens is for the exchange path, where the
  // tokens were just set and the state has not re-rendered yet.
  const runAuthTest = async (overrideTokens?: { accessToken: string; refreshToken: string }) => {
    if (!provider || !isOAuthProvider(provider)) return
    if (reauthBlock) {
      setAuthTestMsg(reauthBlock)
      return
    }
    let at = (overrideTokens?.accessToken ?? accessToken).trim()
    let rt = (overrideTokens?.refreshToken ?? refreshToken).trim()
    if (!at && !rt) {
      setAuthTest('failed')
      setTestedCredKey(null)
      setAuthTestMsg(
        provider === 'sharepoint'
          ? '还没有 Token：请先完成授权，或在下面“手动粘贴”里粘贴 Access Token / Refresh Token 后点“测试连接”。'
          : '还没有 Token：请先完成授权，或在下面“手动粘贴”里粘贴 Access Token 后点“测试连接”。',
      )
      return
    }
    setAuthTest('testing')
    setAuthTestMsg(null)
    try {
      if (provider === 'sharepoint') {
        // 还没选站点 / 文档库，没有根目录可探：拉一次全租户
        // 站点列表（根站点兜底）就是连接测试——Token 有效、
        // Sites 权限拿到才拉得动。绝不拿 followedSites 当
        // 入口：它走 OneDrive for Business，未开通的账号裸
        // 403 会把授权步卡死（2026-12-30 真账号）。结果直接
        // 留给第 3 步用，不重复拉。
        if (sharePointTokenPlan(at, rt) === 'refresh') {
          // 只粘贴了 Refresh Token：先用当前选的应用（官方
          // 一键 / 自己的，buildInput 的 clientId 解析与保存
          // 时一致）和选的代理换 Access Token，再拉站点。
          // 以前这里直接报错，表单文案却说可粘贴，是条死路。
          // 换出的新 Token 回填表单，轮换的 Refresh Token
          // 一并更新，保存存的就是这一对。
          const input = buildInput()
          const tokens = await api.refreshSharePointToken(input.clientId ?? '', input.clientSecret ?? '', rt, proxyRef)
          at = tokens.accessToken
          if (tokens.refreshToken) rt = tokens.refreshToken
          setAccessToken(at)
          setRefreshToken(rt)
        }
        const result = await api.listSharePointSites(at, '')
        spTokenRef.current = at
        setSpSites(result.sites ?? [])
        setSpSitesNotice(result.notice ?? null)
        setSpSitesTruncated(!!result.truncated)
        setSpSitesQuery('')
        setSpSiteSearch('')
        setSpSitesError(null)
        setAuthTest('passed')
        setTestedCredKey(JSON.stringify({ provider, accessToken: at, refreshToken: rt }))
        setAuthTestMsg(
          (result.sites ?? []).length > 0
            ? '授权成功：能看到 SharePoint 站点，下一步选站点。'
            : '授权成功：站点列表是空的，下一步可以按名字搜索站点，或粘贴站点链接直达。',
        )
        return
      }
      await api.testMountConfig({ ...buildInput(), accessToken: at || undefined, refreshToken: rt || undefined })
      setAuthTest('passed')
      // Tokens only (see currentCredKey): the app source may
      // change after a pass without voiding it.
      setTestedCredKey(JSON.stringify({ provider, accessToken: at, refreshToken: rt }))
      setAuthTestMsg('连接测试通过：根目录能列出来，可以继续了。')
    } catch (e) {
      setAuthTest('failed')
      setTestedCredKey(null)
      if (provider === 'sharepoint') {
        // Refresh Token 兑换失败的文案本身已完整（后端人话），
        // 不再套「站点列表没拉到」的前缀误导定位。
        const friendly = friendlyError(e)
        const text = /Refresh Token|Client ID|Client Secret|哪个应用换 Token/.test(friendly)
          ? friendly
          : sharePointFetchErrorText('sites', friendly)
        setAuthTestMsg(text)
        onToast?.(text, 'error')
      } else {
        setAuthTestMsg(friendlyError(e))
      }
    }
  }

  // Save: new mount, or — in re-auth mode — new credentials on the
  // SAME mount (jobs, groups and cache stay).
  const saveMount = async (input: AddMountInputWithExtra): Promise<Mount | null> => {
    if (reauthMount) return api.updateMountCredentials(reauthMount.id, input)
    return api.addMount(input)
  }

  // 189 保存 (Phase 5): 扫码/密码登录的会话是单次取用的 ——
  // TestMountConfig 也会经 mountConfig 把它取走, 所以向导绝
  // 不能先单独"测试连接"再保存; 保存这一步本身带探针
  // (skipProbe 不传, 即 false): 探针在同一个后端调用里完成,
  // 探通才落盘。保存失败意味着会话已耗掉, 留在第 2 步重新
  // 登录（第 2 步就是保存页）, 不要让用户对着一个死 loginID 点"重试"。
  const saveCloud189Mount = async () => {
    if (saveInFlightRef.current) return
    if (reauthBlock) {
      setFormError(reauthBlock)
      return
    }
    const err = validateStep2()
    if (err) {
      setFormError(err)
      return
    }
    if (!cloud189LoginId) {
      setFormError('请先完成扫码登录（或账号密码登录）。')
      return
    }
    setFormError(null)
    setError(null)
    saveInFlightRef.current = true
    setTesting(true)
    try {
      const m = await saveMount(buildInput())
      if (!m) throw new Error('添加失败：后端没有返回网盘信息。')
      onAdded(m)
    } catch (e) {
      const msg = friendlyError(e)
      setQrStatus('idle')
      setQrLoginId('')
      qrLoginIdRef.current = ''
      setQrUuid('')
      setQrDataUrl('')
      setPwLoginId('')
      setPwNeedSms(false)
      setStep(2)
      setFormError(
        /过期|不存在|重新扫码|重新登录/.test(msg)
          ? msg
          : `${msg}（登录会话已失效，请重新扫码登录后再保存。）`
      )
    } finally {
      saveInFlightRef.current = false
      setTesting(false)
    }
  }

  const testAndSave = async () => {
    if (saveInFlightRef.current) return
    if (reauthBlock) {
      setError(reauthBlock)
      return
    }
    saveInFlightRef.current = true
    setTesting(true)
    setError(null)
    try {
      // No second probe here: the connection was already tested
      // in-component (step 2) and the backend remembers the pass
      // for this exact config — skipProbe saves it Verified.
      const m = await saveMount({ ...buildInput(), skipProbe: true })
      if (!m) throw new Error('添加失败：后端没有返回网盘信息。')
      onAdded(m)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      saveInFlightRef.current = false
      setTesting(false)
    }
  }

  // SharePoint 第 3 步：拉站点。search 空 = 全租户列表
  // （根站点置顶、关注可选分组），非空 = 服务端按名字搜。
  // 搜索框输入的本地过滤在选站点步里做，不走这里。真刷新：
  // 每次调用都重新请求，不吃缓存。失败行内人话 + 重试，
  // 同时右上角 Toast。
  const fetchSpSites = async (search: string) => {
    const token = accessToken.trim()
    if (!token) {
      setSpSitesError('授权已过期：回上一步重新授权后再来选站点。')
      return
    }
    const mine = spGuardRef.current.begin()
    spLoadingRef.current.claim('sites', mine)
    setSpSitesLoading(true)
    setSpSitesError(null)
    try {
      const result = await api.listSharePointSites(token, search)
      if (!spGuardRef.current.isCurrent(mine)) return
      spTokenRef.current = token
      setSpSites(result.sites ?? [])
      setSpSitesNotice(result.notice ?? null)
      setSpSitesTruncated(!!result.truncated)
      setSpSitesQuery(search)
      // 刷新后选中的站点不在新列表里：选择作废，不留幽灵
      // 选择让下一步把人带去一个看不见的站点。
      setSpSite((cur) => {
        const next = cur && (result.sites ?? []).some((x) => x.id === cur.id) ? cur : null
        if (next?.id !== cur?.id) {
          // 选中站点不在新列表里：连同它的文档库选择一起
          // 作废，在途选库响应也不许再装回来。
          spSiteRef.current = next
          invalidateSpDrives()
          setSpDrives(null)
          setSpDrive(null)
          spDrivesForRef.current = ''
        }
        return next
      })
    } catch (e) {
      if (!spGuardRef.current.isCurrent(mine)) return
      const text = sharePointFetchErrorText('sites', friendlyError(e))
      setSpSitesError(text)
      onToast?.(text, 'error')
    } finally {
      if (spLoadingRef.current.shouldClear('sites', mine)) setSpSitesLoading(false)
    }
  }

  const selectSpSite = (site: SharePointSite) => {
    if (spSiteRef.current?.id !== site.id) {
      // 换站点：上一个站点的文档库列表与选择作废，链接预选
      // 的库也作废（手动选站点时不再套用旧链接的库）；在途
      // 的旧站点选库请求失效并清 loading——它慢响应回来不
      // 许装到新站点名下，选库步会自动拉新站点的列表。
      invalidateSpDrives()
      setSpDrives(null)
      setSpDrivesError(null)
      setSpDrive(null)
      spDriveExplicitRef.current = false
      spSuppressAutoPickRef.current = false
      spDrivesForRef.current = ''
      spPreferredDriveRef.current = null
    }
    spSiteRef.current = site
    setSpSite(site)
  }

  // SharePoint 第 3 步：粘贴站点 URL 直达。解析成功直接进
  // 选文档库步；链接指向文档库时记下预选库。失败行内人话
  // 分因（格式/不是 SharePoint/不存在/无权限）+ Toast，
  // 留在本步改链接或从列表选。
  const resolveSpSiteUrl = async () => {
    const token = accessToken.trim()
    const url = spSiteUrl.trim()
    if (!url) return
    if (!token) {
      setSpSiteUrlError('授权已过期：回上一步重新授权后再粘贴站点链接。')
      return
    }
    const mine = spGuardRef.current.begin()
    spLoadingRef.current.claim('resolve', mine)
    setSpSiteUrlLoading(true)
    setSpSiteUrlError(null)
    try {
      const resolved = await api.resolveSharePointSite(token, url)
      if (!spGuardRef.current.isCurrent(mine)) return
      const site = resolved.site
      spTokenRef.current = token
      // 解析出的站点并进列表（回上一步能看到已选的它）；
      // 已在列表里就不重复。
      setSpSites((cur) => (cur && !cur.some((x) => x.id === site.id) ? [...cur, site] : cur))
      selectSpSite(site)
      spPreferredDriveRef.current = resolved.driveId
        ? { id: resolved.driveId, name: resolved.driveName ?? '' }
        : null
      const text = resolved.driveId
        ? `已打开站点「${siteDisplayName(site)}」，链接指向的文档库「${resolved.driveName ?? ''}」会在下一步替你选好。`
        : `已打开站点「${siteDisplayName(site)}」，下一步选它的文档库。`
      onToast?.(text, 'ok')
      // 强制选库步重拉：哪怕解析回的是刚选过的同一个站点，
      // 链接预选的库也要走一遍套用逻辑，不能吃旧列表；在途
      // 的旧选库请求一并失效，免得它回来覆盖预选逻辑。
      invalidateSpDrives()
      setSpDrives(null)
      setSpDrivesError(null)
      setSpDrive(null)
      spDriveExplicitRef.current = false
      spSuppressAutoPickRef.current = false
      spDrivesForRef.current = ''
      setStep(4)
    } catch (e) {
      if (!spGuardRef.current.isCurrent(mine)) return
      const text = sharePointFetchErrorText('sites', friendlyError(e))
      setSpSiteUrlError(text)
      onToast?.(text, 'error')
    } finally {
      if (spLoadingRef.current.shouldClear('resolve', mine)) setSpSiteUrlLoading(false)
    }
  }

  // SharePoint 第 4 步：拉选中站点的文档库。alreadyAdded
  // 的库卡片置灰。首次添加默认选第一个可选的；重新授权
  // 按已存 drive_id 预选原库，原库不在列表 / 绑定未知时
  // 不默认选（pickSharePointDrive），等用户明确点选。
  const fetchSpDrives = async () => {
    const token = accessToken.trim()
    if (!spSite) return
    if (!token) {
      setSpDrivesError('授权已过期：回上一步重新授权后再来选文档库。')
      return
    }
    const mine = ++spDrivesGenRef.current
    spLoadingRef.current.claim('drives', mine)
    const site = spSite
    // 响应只许装回它拉的那个站点：代次被换站点/解析链接/
    // 换 Token 失效、或选中站点已换，整份丢弃（不装列表、
    // 不自动选库），选库步自动拉当前站点的列表补上。
    const stillCurrent = () =>
      sharePointDrivesResponseCurrent({
        fetchGen: mine,
        currentGen: spDrivesGenRef.current,
        fetchSiteId: site.id,
        currentSiteId: spSiteRef.current?.id ?? '',
      })
    setSpDrivesLoading(true)
    setSpDrivesError(null)
    try {
      const result = await api.listSharePointDrives(token, site.id)
      if (!stillCurrent()) return
      const list = result.drives ?? []
      spDrivesForRef.current = site.id
      setSpDrives(list)
      // 选择按响应回来这一刻的最新状态定，不读发请求时的
      // 旧闭包：重新获取期间用户亲手改选的库优先保留（还
      // 在新列表里可选时），链接预选与自动选都不许覆盖
      // 它；亲手选的已不在新列表/不可选时明确清掉并明
      // 说，绝不静默换成别的库（resolveSharePointDriveAfterFetch）。
      const preferred = spPreferredDriveRef.current
      spPreferredDriveRef.current = null
      const selection = resolveSharePointDriveAfterFetch(list, {
        reauth: !!reauthMount,
        binding: spBindingRef.current,
        bindingKnown: spBindingStateRef.current === 'ready',
        explicitDrive: spDriveExplicitRef.current ? spDriveRef.current : null,
        preferred,
        currentId: spDriveRef.current?.id ?? '',
        // 清选择后的抑制同样管重新获取/自动拉取：不把原
        // 库静默选回（此前抑制只挡绑定 effect，fetch 路径
        // 直接 auto-pick，与「已清掉，请重新选」打架）。
        suppressAutoPick: spSuppressAutoPickRef.current,
      })
      switch (selection.action) {
        case 'keep-explicit':
          // 保留亲手选择，换成新列表里的对象（已添加标记
          // 等以最新列表为准）。
          selectSpDrive(selection.drive, site, true)
          return
        case 'explicit-unavailable':
          setSpDrive(null)
          spDriveExplicitRef.current = false
          spSuppressAutoPickRef.current = true
          onToast?.(
            `你刚选的文档库「${selection.explicitName}」不在最新列表里，或已经不能选了，已清掉这个选择；请重新选一个文档库。`,
            'error',
          )
          return
        case 'apply-preferred':
          // 粘贴的链接指向了某个文档库：能选就替用户选好
          // 它（用户亲手粘的链接，算明确选择）。
          selectSpDrive(selection.drive, site, true)
          return
        case 'preferred-unavailable': {
          // 已添加/没列出时不默认选别的库蒙混过去，明说让
          // 用户手动选。
          setSpDrive(null)
          spDriveExplicitRef.current = false
          spSuppressAutoPickRef.current = true
          const target = preferred ? (list.find((d) => d.id === preferred.id) ?? null) : null
          onToast?.(
            target
              ? `链接指向的文档库「${preferred?.name || target.name}」已经添加为网盘，不能重复添加；请手动选另一个文档库。`
              : `链接指向的文档库「${preferred?.name ?? ''}」没在这个站点的列表里（可能没权限）；请手动选一个文档库。`,
            'error',
          )
          return
        }
        case 'auto-pick':
          selectSpDrive(selection.drive, site)
          return
        case 'none':
          setSpDrive(null)
          spDriveExplicitRef.current = false
          return
      }
    } catch (e) {
      if (!stillCurrent()) return
      const text = sharePointFetchErrorText('drives', friendlyError(e), siteDisplayName(site))
      setSpDrivesError(text)
      onToast?.(text, 'error')
    } finally {
      if (spLoadingRef.current.shouldClear('drives', mine)) setSpDrivesLoading(false)
    }
  }

  const selectSpDrive = (drive: SharePointDrive, site: SharePointSite | null = spSite, explicit = false) => {
    if (explicit) {
      spDriveExplicitRef.current = true
      spSuppressAutoPickRef.current = false
    }
    setSpDrive(drive)
    if (!site) return
    const suggestion = sharePointAutoMountName(site, drive)
    if (!displayName.trim() || displayName === spAutoNameRef.current) {
      spAutoNameRef.current = suggestion
      setDisplayName(suggestion)
    }
  }

  // 绑定迟到（库列表先拉完、绑定后读到）：用户还没亲手选
  // 库时补预选原库；已经明确选了别的绝不覆盖。原库不在
  // 列表时清掉非亲手的选择（不留一个看似默认的错库）。
  useEffect(() => {
    if (!isSharePointReauth || spBindingState !== 'ready' || !spDrives || !spSite) return
    if (spDriveExplicitRef.current) {
      // 绑定读到后发现亲手选的是另一个网盘的库（卡片已变
      // 不可选）：清掉选择要求重选，不留一个保存必被拦的
      // 已选状态。
      if (
        spDrive &&
        !sharePointDriveSelectable(spDrive, { reauth: true, binding: spBinding, bindingKnown: true })
      ) {
        setSpDrive(null)
        spDriveExplicitRef.current = false
        spSuppressAutoPickRef.current = true
      }
      return
    }
    // 亲手选的刚被清掉：不静默选回原库，等用户亲手选，
    // 界面与「已清掉，请重新选」的 Toast 保持一致。
    if (spSuppressAutoPickRef.current) return
    const pickedId = pickSharePointDrive(spDrives, {
      reauth: true,
      currentId: '',
      binding: spBinding,
      bindingKnown: true,
      suppressAutoPick: spSuppressAutoPickRef.current,
    })
    const picked = spDrives.find((d) => d.id === pickedId) ?? null
    if (picked) {
      if (spDrive?.id !== picked.id) selectSpDrive(picked, spSite)
    } else if (spDrive) {
      setSpDrive(null)
    }
    // selectSpDrive 每渲染重建，靠上面的条件防重复套用。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isSharePointReauth, spBindingState, spBinding, spDrives, spSite])

  // 当前选法保存是否需要换绑确认（命名步行内预告 + 保存
  // 前弹窗共用同一判定）。
  const spRebind = sharePointRebindDecision({
    reauth: !!reauthMount,
    binding: spBinding,
    bindingKnown: spBindingState === 'ready',
    site: spSite,
    drive: spDrive,
  })

  // SharePoint 第 5 步保存：不带 skipProbe——第 2 步只测了
  // 站点列表，文档库根目录还没探过；后端探通才落盘，测
  // 不通留在本步报错重试，不留坏盘。重新授权选的不是原
  // 库（或绑定未知）先弹窗确认换绑，确认才真保存。
  const saveSharePointMount = async (confirmedRebind = false) => {
    if (spSaving || saveInFlightRef.current) return
    if (reauthBlock) {
      setError(reauthBlock)
      return
    }
    if (!spSite || !spDrive) {
      setError('还差一步：回上一步选好站点和文档库再保存。')
      return
    }
    if (
      !sharePointSelectionConsistent({
        siteId: spSite.id,
        driveId: spDrive.id,
        drivesForSiteId: spDrivesForRef.current,
        drives: spDrives,
      })
    ) {
      // 选的库不是当前站点的列表里选的（竞态残留）：绝不
      // 保存错配绑定，回选库步重拉当前站点的列表再选。
      invalidateSpDrives()
      setSpDrives(null)
      setSpDrivesError(null)
      setSpDrive(null)
      spDriveExplicitRef.current = false
      spSuppressAutoPickRef.current = true
      spDrivesForRef.current = ''
      setError('选的文档库和站点对不上，已回选文档库步重新拉列表，请重新选一个再保存。')
      setStep(4)
      return
    }
    if (!displayName.trim()) {
      setError('请给网盘起个名字。')
      return
    }
    if (spRebind && !confirmedRebind) {
      setSpRebindConfirm(spRebind)
      return
    }
    setError(null)
    saveInFlightRef.current = true
    setSpSaving(true)
    try {
      const m = await saveMount(buildInput())
      if (!m) throw new Error('添加失败：后端没有返回网盘信息。')
      onAdded(m)
    } catch (e) {
      const text = `「${displayName.trim()}」没保存上：${friendlyError(e)}`
      setError(text)
      onToast?.(text, 'error')
    } finally {
      saveInFlightRef.current = false
      setSpSaving(false)
    }
  }

  // 进第 3 步时站点列表不是当前 Token 拉的（换账号重新授
  // 权 / 手动粘贴了别的 Token）：旧选择作废，按新 Token
  // 重拉全租户列表。进第 4 步时文档库不是当前站点的：拉。
  useEffect(() => {
    if (!isSharePoint) return
    if (step === 3 && spTokenRef.current !== accessToken.trim()) {
      spSiteRef.current = null
      setSpSite(null)
      setSpDrive(null)
      spDriveExplicitRef.current = false
      spSuppressAutoPickRef.current = false
      spPreferredDriveRef.current = null
      setSpSiteUrlError(null)
      invalidateSpDrives()
      setSpDrives(null)
      setSpDrivesError(null)
      spDrivesForRef.current = ''
      void fetchSpSites('')
    }
    // 选库步没有当前站点的列表就自动拉（进本步、换站点后
    // 进来、被取代的链清了 loading 后都靠它补拉，不静默
    // 空白）；错误态不自动重试，行内报错+重试按钮处理。
    if (
      spSite &&
      sharePointDrivesShouldAutoFetch({
        step,
        siteId: spSite.id,
        drivesForSiteId: spDrivesForRef.current,
        loading: spDrivesLoading,
        hasError: !!spDrivesError,
      })
    ) {
      void fetchSpDrives()
    }
    // fetchSpSites/fetchSpDrives 每渲染重建，靠上面的条件防
    // 重复拉取（拉到后 token/站点标记即对上）。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [step, isSharePoint, accessToken, spSite, spDrivesLoading, spDrivesError])

  // (C) one-page form: test the config without saving anything.
  // A pass records the exact input it ran against; editing any
  // field afterwards makes it stale.
  const testConnection = async () => {
    if (reauthBlock) {
      setFormError(reauthBlock)
      return
    }
    if (reauthMount && provider === 's3' && !accessKey.trim() && !secretKey.trim()) {
      setFormError('AccessKey / SecretKey 留空表示保持原凭证，直接保存即可，不用测试连接。')
      return
    }
    const err = validateStep2()
    if (err) {
      setFormError(err)
      return
    }
    setFormError(null)
    setTestState('testing')
    setTestMsg(null)
    try {
      await api.testMountConfig(buildInput())
      setTestState('passed')
      setTestedKey(JSON.stringify(buildInput()))
      setTestMsg('连接测试通过，可以保存了。')
    } catch (e) {
      setTestState('failed')
      setTestedKey(null)
      setTestMsg(friendlyError(e))
    }
  }

  // (C) one-page form: save. A fresh passed test saves verified;
  // anything else saves unverified ("未验证"，侧栏会标出来，之后
  // 在设置页 → 网盘 → 重新测试）— saving is the user's choice,
  // the test is only information.
  const saveKeyMount = async (confirmedMove = false) => {
    if (saveInFlightRef.current) return
    if (reauthBlock) {
      setFormError(reauthBlock)
      return
    }
    const err = validateStep2()
    if (err) {
      setFormError(err)
      return
    }
    // Re-authorizing onto a DIFFERENT workspace than the mount is
    // on now (including a cleared selection, which means personal
    // space) is a move, not a credential refresh: say so and ask,
    // never slide silently.
    if (provider === 'drime' && reauthMount && !confirmedMove) {
      const w = workspaces?.find((x) => String(x.id) === workspaceId.trim())
      const move = reauthWorkspaceMove(
        freshReauthMount ?? reauthMount,
        workspaceId,
        w ? workspaceDisplayName(w) : selectedWsName,
      )
      if (move) {
        setWsMoveConfirm(move)
        return
      }
    }
    setFormError(null)
    saveInFlightRef.current = true
    setSaving(true)
    try {
      const fresh = testedKey !== null && testedKey === JSON.stringify(buildInput())
      // Re-auth keeping stored credentials: let the backend
      // probe with them, so the mount stays verified.
      const keepCreds = !!reauthMount && provider === 's3' && !accessKey.trim() && !secretKey.trim()
      const m = await saveMount({ ...buildInput(), skipProbe: keepCreds ? false : !fresh })
      if (!m) throw new Error('添加失败：后端没有返回网盘信息。')
      onAdded(m)
    } catch (e) {
      setFormError(friendlyError(e))
    } finally {
      saveInFlightRef.current = false
      setSaving(false)
    }
  }

  const startWaiting = (state: string) => {
    stopWaiting(false)
    setWaiting(true)
    pollCount.current = 0
    pollTimer.current = window.setInterval(() => {
      pollCount.current += 1
      if (pollCount.current > 200) {
        // ~5 minutes: stop asking and say so in plain language.
        // The backend keeps the state until its own 10-minute
        // expiry, so a late jump-back can still be pasted by hand.
        // NOTE: stopWaiting(false) on purpose — cancelling the
        // remote state here would delete the verifier the pasted
        // code still needs, and the paste would die with a
        // misleading "链接已失效" (Dropbox one-click fix,
        // 2026-11-25). Full cancel only happens on dialog close.
        stopWaiting(false)
        setOauthMsg({ text: '等了 5 分钟，浏览器还没有跳回（可能本机回调端口被挡住了）：请点下面的“手动粘贴”，复制地址栏里的 code 粘贴回来，点“换取 Token”。', tone: 'info' })
        return
      }
      void api
        .pollOAuthCallback(state)
        .then((res) => {
          if (!res) return
          if (res.status === 'done' && res.code) {
            stopWaiting(false)
            setCode(res.code)
            // Pass the state explicitly: the poll callback was
            // created in the render before setOauthState took
            // effect, so the `oauthState` state variable here is
            // STALE ('' on the first flow) and the auto-exchange
            // would die with "链接已失效" (2026-11-25).
            void (exchangeCodeRef.current ?? exchangeCode)(res.code, state)
          } else if (res.status === 'error' || res.status === 'expired') {
            stopWaiting(false)
            setOauthMsg({ text: res.message || '浏览器没有跳回，请复制地址栏里的 code 粘贴到下面，点“换取 Token”。', tone: 'info' })
          }
          // "waiting": keep polling.
        })
        .catch(() => {
          // Transient Bind failure: keep polling, the next tick
          // retries. The 5-minute cap above is the only exit.
        })
    }, 1500)
  }

  const genAuthLink = async (id: string, secret: string) => {
    if (!provider || !isOAuthProvider(provider)) return
    if (oauthBusy) return
    // 前段 await（读已保存应用/保存我的应用）也纳入 busy：
    // 这期间关掉向导，后面仍会 beginOAuth 并弹出浏览器授
    // 权页，人已不在向导里（74 审计）。
    setOauthBusy(true)
    // Empty fields mean "use the saved own app" (re-auth: the
    // user should not have to retype the Client ID / Secret they
    // already saved as “我的应用”). Typed values always win.
    // customApp is loaded when entering step 2, but fetch fresh
    // if the click beat that load.
    let effectiveId = id.trim()
    let effectiveSecret = secret
    let savedApp = customApp
    if (!effectiveId) {
      if (!savedApp) {
        try {
          savedApp = (await api.getCustomOAuthApp(provider)) ?? null
          if (savedApp) setCustomApp(savedApp)
        } catch {
          savedApp = null
        }
      }
      if (savedApp) {
        effectiveId = savedApp.clientId
        effectiveSecret = savedApp.clientSecret ?? ''
        if (savedApp.hasSecret) setNeedSecret(true)
      }
    } else if (!effectiveSecret && savedApp && effectiveId === savedApp.clientId) {
      // Same app as the saved one, secret left blank: reuse the
      // saved secret instead of exchanging without it.
      effectiveSecret = savedApp.clientSecret ?? ''
    }
    if (!effectiveId) {
      setOauthBusy(false)
      setOauthMsg({ text: '请先填 Client ID（或先保存为“我的应用”，之后不填也能直接生成）。', tone: 'error' })
      return
    }
    // A previous link (other provider, or a retry) is dropped
    // before minting a new one, so its port is freed at once.
    if (oauthStateRef.current) {
      void api.cancelOAuth(oauthStateRef.current).catch(() => undefined)
      oauthStateRef.current = ''
    }
    // Own app: remember it when asked, before authorizing — the
    // next add of this provider then fills the Client ID itself.
    // A save failure never blocks the authorization. Box/pCloud
    // ALWAYS need the secret at exchange (no public-client
    // option), so their secret is saved regardless of the
    // needSecret checkbox, which their branches do not show.
    if (appSource === 'custom' && saveCustomAppChecked && clientId.trim()) {
      // effectiveSecret carries the saved secret when the typed ID
      // is the saved app and the secret field was left blank —
      // never overwrite the saved secret with "".
      const secretToSave = provider === 'box' || provider === 'pcloud' ? effectiveSecret : (needSecret ? effectiveSecret : '')
      try {
        await api.saveCustomOAuthApp(provider, clientId.trim(), secretToSave)
        setCustomApp({ clientId: clientId.trim(), clientSecret: secretToSave, hasSecret: secretToSave.trim() !== '' })
        onToast?.('已保存为“我的应用”，下次添加这个网盘时直接用，不用重填。')
      } catch {
        // Best-effort only: the authorization still proceeds.
      }
    }
    setOauthBusy(true)
    setOauthMsg(null)
    setAuthTest('idle')
    setAuthTestMsg(null)
    setTestedCredKey(null)
    setExchangeRetryable(false)
    setShowManual(false)
    setPopupBlocked(false)
    try {
      // pCloud only: the region picks the authorize/token host
      // (US my/api.pcloud.com vs EU e/eapi.pcloud.com). Every
      // other provider ignores the third argument.
      const region = provider === 'pcloud' ? pcloudRegion : ''
      const start = await api.beginOAuth(provider, effectiveId, region)
      if (!start) throw new Error('生成授权链接失败。')
      // A fresh link voids everything from the previous one: the
      // old code (if any) was issued for the old link's verifier
      // + redirect URI, and exchanging it against the new flow
      // can only fail with invalid_grant. Clear it so the user
      // cannot paste a dead code into the new flow (Dropbox
      // one-click fix, 2026-11-25).
      setCode('')
      setAccessToken('')
      setRefreshToken('')
      setAuthUrl(start.authUrl)
      oauthStateRef.current = start.state
      setLinkClientId(effectiveId)
      setLinkClientSecret(effectiveSecret)
      linkClientIdRef.current = effectiveId
      linkClientSecretRef.current = effectiveSecret
      setLinkAt(Date.now())
      setOauthMsg({ text: '已在浏览器里打开授权页：点允许后会自动跳回、自动换 Token、自动测试连接。', tone: 'info' })
      startWaiting(start.state)
      // One click is the whole flow: open the browser now. If the
      // popup is blocked, show the link + a manual open button
      // instead of leaving the user staring at a dead page.
      const win = window.open(start.authUrl, '_blank', 'noopener')
      if (!win) {
        setPopupBlocked(true)
        setOauthMsg({ text: '浏览器拦截了弹出窗口：请点下面的“在浏览器里打开”，授权后会自动跳回。', tone: 'info' })
      }
    } catch (e) {
      setOauthMsg({ text: friendlyError(e), tone: 'error' })
    } finally {
      setOauthBusy(false)
    }
  }

  const exchangeCode = async (autoCode?: string, stateOverride?: string) => {
    if (!provider || !isOAuthProvider(provider)) return
    const useCode = (autoCode ?? code).trim()
    // 换 Token 走这个盘的代理：没读到现有设置前不拿假代理
    // 去换；但授权回调的 code 是单次的，不能拦下就丢——
    // 排队等设置读到后自动续换（上面的 effect）。状态读
    // ref 最新值，回调轮询闭包可能是生成链接那一帧的。
    if (oauthExchangeDecision(reauthConfigStateRef.current) === 'queue-until-ready') {
      if (useCode) {
        pendingExchangeRef.current = { code: useCode, state: stateOverride ?? oauthStateRef.current }
        setOauthMsg({
          text: '授权已回来，正在读取这个网盘现在的设置（代理等），读到后会自动换 Token，不用重新授权。',
          tone: 'info',
        })
      } else {
        setOauthMsg({ text: reauthSaveBlock(reauthConfigStateRef.current) ?? '正在读取设置…', tone: 'info' })
      }
      return
    }
    if (!useCode) {
      setOauthMsg({ text: '请先粘贴授权码（code）。', tone: 'error' })
      return
    }
    setOauthBusy(true)
    setOauthMsg(null)
    setExchangeRetryable(false)
    try {
      // The exchange uses the Client ID / Secret the link was
      // built with — the one-click flow never fills the form
      // fields, so reading them here would exchange with "".
      // The link credentials come from the ref first: the poll
      // callback that triggers the auto-exchange was created in
      // the render before setLinkClientId took effect, so the
      // state there is still '' (see the ref comment above).
      const linkId = linkClientIdRef.current || linkClientId
      const useClientId = linkId || clientId.trim()
      const useSecret = linkId ? (linkClientSecretRef.current || linkClientSecret) : clientSecret
      // The state comes from the caller (the poll passes the
      // flow's own state) or the ref — NEVER from the
      // `oauthState` state variable: the poll callback was created
      // in the render before setOauthState took effect, so that
      // variable is stale ('' on the first flow, the previous
      // flow's cancelled state on a retry) and the backend
      // answers "链接已失效" for a perfectly good code
      // (2026-11-25, user report on 0.8.4).
      const useState = stateOverride ?? oauthStateRef.current
      const tokens = await api.exchangeOAuthCode(provider, useClientId, useSecret, useCode, useState, '', proxyRefRef.current)
      if (!tokens) throw new Error('换取 Token 失败。')
      setAccessToken(tokens.accessToken)
      if (tokens.refreshToken) setRefreshToken(tokens.refreshToken)
      setOauthMsg({ text: tokens.refreshToken ? 'Token 已换取成功（拿到 Refresh Token，长期有效）。' : 'Token 已换取成功（只拿到 Access Token，过期后需重新授权）。', tone: 'info' })
      // Auto-test inside the auth component: the exchange just
      // filled the tokens — probe the root listing now, with the
      // fresh tokens, so the result shows here (step 2) and step
      // 3 never tests again.
      await (runAuthTestRef.current ?? runAuthTest)({ accessToken: tokens.accessToken, refreshToken: tokens.refreshToken ?? '' })
    } catch (e) {
      const msg = friendlyError(e)
      setOauthMsg({ text: msg, tone: 'error' })
      // A network-kind failure leaves the code usable: offer one
      // retry in the main flow ("重新换取，不用重新授权"). A dead
      // code (used / expired / mismatched) or a bad client gets
      // no retry — the only fix is a new link.
      setExchangeRetryable(!/已用过|已过期|不匹配|重新生成链接|重新点“生成授权链接”/.test(msg))
      // A dead code must not linger in the box: if the provider
      // says the code is used / expired / mismatched, the same
      // code can never succeed — clear it so the next attempt
      // cannot be a doomed retry of the same code.
      if (/已用过|已过期|不匹配/.test(msg)) setCode('')
    } finally {
      setOauthBusy(false)
    }
  }

  exchangeCodeRef.current = exchangeCode
  runAuthTestRef.current = runAuthTest

  // Switching the authorization source: drop any half-built
  // authorize link (its Client ID belongs to the other source),
  // but NEVER clear the typed Client ID / Secret — switching back
  // to "官方应用" must keep what the user typed for their own
  // app, so they can switch back and continue (2026-11-25
  // redesign). The builtin official app is untouched by this
  // switch either way. The in-component test is NOT reset here
  // either: it belongs to the tokens, and the tokens survive the
  // switch — voiding the pass on every switch would force a
  // re-authorize for just looking at the other card.
  const pickAppSource = (src: 'builtin' | 'custom') => {
    stopWaiting(false)
    setAuthUrl('')
    setCode('')
    setOauthMsg(null)
    setExchangeRetryable(false)
    setLinkAt(null)
    setCustomError(null)
    setConfirmDeleteCustom(false)
    setAppSource(src)
    if (src === 'custom') {
      // Prefill from the saved own app only when the fields are
      // empty — a typed value the user entered beats the saved one.
      if (!clientId.trim() && customApp) {
        setClientId(customApp.clientId)
        setClientSecret(customApp.clientSecret ?? '')
        if (customApp.hasSecret) setNeedSecret(true)
      }
    }
  }

  // Save the form's Client ID / Secret as "我的应用" for this
  // provider (separate store, encrypted Secret). The builtin
  // official app is untouched.
  const saveCustomApp = async () => {
    if (!provider || !isOAuthProvider(provider)) return
    if (!clientId.trim()) {
      setCustomError('请先填 Client ID，才能保存为“我的应用”。')
      return
    }
    try {
      await api.saveCustomOAuthApp(provider, clientId.trim(), clientSecret)
      setCustomApp({ clientId: clientId.trim(), clientSecret, hasSecret: clientSecret.trim() !== '' })
      onToast?.('已保存为“我的应用”：下次添加这个网盘时，选“自己的应用”就能直接用，不用再填。')
    } catch (e) {
      setCustomError(friendlyError(e))
    }
  }

  // Delete the saved own app (two clicks). The builtin official
  // app is untouched — one-click authorization keeps working.
  const deleteCustomApp = async () => {
    if (!provider || !isOAuthProvider(provider)) return
    if (!confirmDeleteCustom) {
      setConfirmDeleteCustom(true)
      return
    }
    try {
      await api.deleteCustomOAuthApp(provider)
      setCustomApp(null)
      setClientId('')
      setClientSecret('')
      setConfirmDeleteCustom(false)
      onToast?.('已删除“我的应用”，一键授权（官方应用）不受影响。')
    } catch (e) {
      setCustomError(friendlyError(e))
      setConfirmDeleteCustom(false)
    }
  }

  // 草稿护（与同步编辑器/Agent 弹窗同口径）：已填密钥、已走
  // OAuth、已选站点/文档库/工作区等有未保存内容时，Esc/背景/
  // 取消先确认，不全丢；刚打开没填任何东西直接关。判定只认
  // 用户亲手填/选的与流程已取得的成果，自动预填不算：重授权
  // 预填的名字/分组/代理/公开域名/Cloudflare 账号/工作区与
  // 打开时（新鲜盘数据读到后以新鲜为准）一致不算，已保存的
  // 「我的应用」自动带出的 Client ID/Secret 不算，天翼打开
  // 自动出的二维码（还没扫）不算，第 1 步只点了厂商卡不算。
  const initialProxyRef = freshReauthMount?.proxyRef ?? reauthMount?.proxyRef ?? ''
  const initialPublicDomain = freshReauthMount?.publicDomain ?? reauthMount?.publicDomain ?? ''
  const initialCfAccountId = freshReauthMount?.cloudflareAccountId ?? reauthMount?.cloudflareAccountId ?? ''
  const initialWorkspaceId = freshReauthMount?.workspaceId ?? reauthMount?.workspaceId ?? ''
  const customAppPrefill =
    !!customApp && clientId === customApp.clientId && clientSecret === (customApp.clientSecret ?? '')
  const wizardDirty =
    // 已进确认/选站点/选库/命名步：授权已拿到或选择已做。
    step >= 3 ||
    displayName !== (initialName ?? '') ||
    group !== (initialGroup ?? '') ||
    proxyRef !== initialProxyRef ||
    // 密钥类表单
    endpoint.trim() !== '' ||
    region !== 'us-east-1' ||
    bucket.trim() !== '' ||
    prefix.trim() !== '' ||
    pathStyle ||
    accessKey !== '' ||
    secretKey !== '' ||
    cfAccountId !== initialCfAccountId ||
    cfApiToken !== '' ||
    publicDomain !== initialPublicDomain ||
    localPath.trim() !== '' ||
    workspaceId !== initialWorkspaceId ||
    megaEmail.trim() !== '' ||
    megaPassword !== '' ||
    megaTwoFactor.trim() !== '' ||
    // OAuth：已填应用信息（自动带出的已保存应用除外）、已
    // 生成授权链接/正在浏览器里等授权、已粘贴授权码或 Token。
    (!customAppPrefill && (clientId.trim() !== '' || clientSecret !== '')) ||
    authUrl !== '' ||
    waiting ||
    code.trim() !== '' ||
    accessToken !== '' ||
    refreshToken !== '' ||
    pcloudRegion !== 'auto' ||
    // 天翼：已扫码待确认/已登录、密码页签已填或短信已发。
    qrStatus === 'scanned' ||
    qrStatus === 'confirmed' ||
    pwAccount.trim() !== '' ||
    pwPassword !== '' ||
    pwSmsCode.trim() !== '' ||
    pwNeedSms ||
    (pwLoginId !== '' && !pwNeedSms) ||
    // SharePoint 选择（第 3 步起 step 已覆盖，这里防回退后）。
    spSite !== null ||
    spDrive !== null ||
    spSiteUrl.trim() !== ''
  // busy 不关：保存中（原壳规则）+ 换 Token/保存探针进行中
  // ——这时关掉，单次授权码已被用掉、Token 又没落盘，只能
  // 重新授权。等浏览器授权（waiting）不在此列：那是外部
  // 流程，允许放弃，但先确认并说清后果（见 dirtyMessage）。
  // qrBusy（天翼取码/扫码确认中）与 authTest testing（尤其
  // SharePoint 只粘 RT 的测试连接：兑换会轮换 RT，放弃关窗
  // 就丢新 RT）同样不可关（74 审计补齐）。
  const wizardBusy = saving || spSaving || testing || oauthBusy || pwBusy || qrBusy || authTest === 'testing'
  const wizardDirtyMessage = waiting
    ? '浏览器里的授权还没完成。现在关掉，这次授权就会取消，浏览器里就算点完同意也不会回来；下次要重新点授权。'
    : reauthMount
      ? `「${reauthMount.displayName}」的新凭证还没保存，关掉就会丢掉，要重新填/重新授权。已经保存的旧凭证不受影响。`
      : '这个网盘还没添加完成，已填的内容/已完成的授权关掉就会丢掉，要重新来。'
  return (
    <Dialog
      closing={closing}
      busy={wizardBusy}
      dirty={wizardDirty}
      dirtyMessage={wizardDirtyMessage}
      dirtyContinueLabel={waiting ? '继续等待授权' : undefined}
      dirtyDiscardLabel={waiting ? '放弃这次授权' : undefined}
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>

      <div className={`dialog dialog-wide dialog-flex${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>{reauthMount ? `${isOAuthProvider(reauthMount.provider) ? '重新授权' : isQRProvider(reauthMount.provider) ? '重新扫码' : '重新填写凭证'}：${reauthMount.displayName}` : '添加网盘'}</h1>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          {reauthMount
            ? `原地更新凭证：保存后还是这个网盘，同步任务、分组和缓存都在，不会新建一个盘。厂商是固定的（${chosen?.name ?? provider}）。`
            : `第 ${step} 步 / 共 ${totalSteps} 步：${stepLabel}`}
        </p>

        {reauthMount && reauthConfigState === 'loading' && (
          <p className="muted" style={{ margin: '0 0 12px' }}>
            正在读取「{reauthMount.displayName}」现在的设置（代理、公开域名等），读到后再保存…
          </p>
        )}
        {reauthMount && reauthConfigState === 'failed' && (
          <div className="error-box" style={{ marginBottom: 12 }}>
            没读到「{reauthMount.displayName}」现在的设置（代理、公开域名等）
            {reauthConfigError ? `：${reauthConfigError}` : ''}。没读到就保存会把原来的设置清掉，所以保存先拦下；凭证可以先填，读到后再保存。
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" style={{ width: 'fit-content' }} onClick={loadReauthConfig}>
                重新读取
              </button>
            </div>
          </div>
        )}

        {step === 1 && (
        <ProviderGrid provider={provider} setProvider={setProvider} step={step} setStep={setStep} requestClose={guardedClose} />
        )}
        {step === 2 && chosen && isKeyProvider(provider) && (
        <KeyProviderForm provider={provider} step={step} setStep={setStep} displayName={displayName} setDisplayName={setDisplayName} group={group} setGroup={setGroup} endpoint={endpoint} setEndpoint={setEndpoint} region={region} setRegion={setRegion} bucket={bucket} setBucket={setBucket} prefix={prefix} setPrefix={setPrefix} pathStyle={pathStyle} setPathStyle={setPathStyle} accessKey={accessKey} setAccessKey={setAccessKey} secretKey={secretKey} setSecretKey={setSecretKey} cfAccountId={cfAccountId} setCfAccountId={setCfAccountId} cfApiToken={cfApiToken} setCfApiToken={setCfApiToken} publicDomain={publicDomain} setPublicDomain={setPublicDomain} accessToken={accessToken} localPath={localPath} workspaceId={workspaceId} megaEmail={megaEmail} setMegaEmail={setMegaEmail} megaPassword={megaPassword} setMegaPassword={setMegaPassword} megaTwoFactor={megaTwoFactor} setMegaTwoFactor={setMegaTwoFactor} workspaces={workspaces} wsLoading={wsLoading} wsError={wsError} wsManual={wsManual} setWsManual={setWsManual} buckets={buckets} bucketLoading={bucketLoading} bucketError={bucketError} testState={testState} testMsg={testMsg} saving={saving} error={error} formError={formError} chosen={chosen} reauthMount={freshReauthMount ?? reauthMount} requestClose={guardedClose} fetchWorkspaces={fetchWorkspaces} selectWorkspace={selectWorkspace} existingDrime={existingDrime} resetBuckets={resetBuckets} fetchBuckets={fetchBuckets} handlePickLocalFolder={handlePickLocalFolder} testConnection={testConnection} saveKeyMount={saveKeyMount} onDrimeTokenChange={onDrimeTokenChange} drimeAccountId={drimeAccountId} selectedWsName={selectedWsName} setLocalPath={setLocalPath} testedKey={testedKey} buildInput={buildInput} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} configPending={configPending} />
        )}
        {step === 2 && chosen && isQRProvider(provider) && (
        <Cloud189Form provider={provider} step={step} setStep={setStep} displayName={displayName} setDisplayName={setDisplayName} group={group} setGroup={setGroup} qrTab={qrTab} setQrTab={setQrTab} qrDataUrl={qrDataUrl} qrStatus={qrStatus} qrMsg={qrMsg} qrBusy={qrBusy} pwAccount={pwAccount} setPwAccount={setPwAccount} pwPassword={pwPassword} setPwPassword={setPwPassword} pwSmsCode={pwSmsCode} setPwSmsCode={setPwSmsCode} pwNeedSms={pwNeedSms} pwBusy={pwBusy} pwMsg={pwMsg} testing={testing} error={error} formError={formError} chosen={chosen} canGoStep3={canGoStep3} nextHint={nextHint} requestClose={guardedClose} saveCloud189Mount={saveCloud189Mount} beginCloud189QR={beginCloud189QR} beginCloud189Password={beginCloud189Password} submitCloud189SMS={submitCloud189SMS} setQrLoginId={setQrLoginId} setQrUuid={setQrUuid} setQrDataUrl={setQrDataUrl} setQrStatus={setQrStatus} setQrMsg={setQrMsg} stopCloud189QR={stopCloud189QR} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} configPending={configPending} />
        )}
        {step === 2 && chosen && isOAuthProvider(provider) && (
        <OAuthStep provider={provider} step={step} setStep={setStep} displayName={displayName} setDisplayName={setDisplayName} group={group} setGroup={setGroup} clientId={clientId} authUrl={authUrl} code={code} oauthBusy={oauthBusy} oauthMsg={oauthMsg} authTest={authTest} authTestMsg={authTestMsg} exchangeRetryable={exchangeRetryable} popupBlocked={popupBlocked} saveCustomAppChecked={saveCustomAppChecked} setSaveCustomAppChecked={setSaveCustomAppChecked} linkAt={linkAt} builtinClientId={builtinClientId} appSource={appSource} customApp={customApp} customError={customError} confirmDeleteCustom={confirmDeleteCustom} waiting={waiting} error={error} formError={formError} chosen={chosen} canGoStep3={canGoStep3} nextHint={nextHint} requestClose={guardedClose} goStep3={goStep3} genAuthLink={genAuthLink} exchangeCode={exchangeCode} runAuthTest={runAuthTest} pickAppSource={pickAppSource} saveCustomApp={saveCustomApp} deleteCustomApp={deleteCustomApp} stopWaiting={stopWaiting} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} configPending={configPending} accessToken={accessToken} refreshToken={refreshToken} setCode={setCode} showManual={showManual} setShowManual={setShowManual} setAccessToken={setAccessToken} setRefreshToken={setRefreshToken} setClientId={setClientId} clientSecret={clientSecret} setClientSecret={setClientSecret} needSecret={needSecret} setNeedSecret={setNeedSecret} pcloudRegion={pcloudRegion} setPcloudRegion={setPcloudRegion} />
        )}
        {step === 3 && chosen && isOAuthProvider(provider) && !isSharePoint && (
        <ConfirmStep provider={provider} step={step} setStep={setStep} displayName={displayName} group={group} testing={testing} error={error} chosen={chosen} requestClose={guardedClose} testAndSave={testAndSave} configPending={configPending} />
        )}
        {step === 3 && isSharePoint && (
        <SharePointSiteStep setStep={setStep} sites={spSites} sitesLoading={spSitesLoading} sitesError={spSitesError} sitesNotice={spSitesNotice} sitesTruncated={spSitesTruncated} siteSearch={spSiteSearch} setSiteSearch={setSpSiteSearch} sitesQuery={spSitesQuery} selectedSite={spSite} selectSite={selectSpSite} fetchSites={fetchSpSites} siteUrl={spSiteUrl} setSiteUrl={setSpSiteUrl} siteUrlLoading={spSiteUrlLoading} siteUrlError={spSiteUrlError} resolveSiteUrl={resolveSpSiteUrl} requestClose={guardedClose} binding={spBinding} bindingKnown={spBindingState === 'ready'} />
        )}
        {step === 4 && isSharePoint && spSite && (
        <SharePointDriveStep setStep={setStep} site={spSite} drives={spDrives} drivesLoading={spDrivesLoading} drivesError={spDrivesError} selectedDrive={spDrive} selectDrive={(d) => selectSpDrive(d, spSite, true)} fetchDrives={fetchSpDrives} reauth={!!reauthMount} requestClose={guardedClose} binding={spBinding} bindingState={spBindingState} retryBinding={loadSpBinding} />
        )}
        {step === 5 && isSharePoint && spSite && spDrive && (
        <SharePointNameStep setStep={setStep} site={spSite} drive={spDrive} displayName={displayName} setDisplayName={setDisplayName} group={group} setGroup={setGroup} saving={spSaving} error={error} save={() => saveSharePointMount()} requestClose={guardedClose} rebind={spRebind} />
        )}
        {/* 兜底出口：绑定迟到读到后清掉选择（选的库是另一
            个网盘的 / 原库不在列表）可能发生在命名步，站点
            也可能被刷新作废——任何状态都不能只剩空白死
            局，明说选择已失效并给返回重选 + 取消。按钮按
            场景自适应宽度，不拉满整行。 */}
        {step === 4 && isSharePoint && !spSite && (
          <>
            <div className="dialog-body">
              <div className="notice-box" role="alert">
                刚才选的站点已失效（列表刷新后不在了，或绑定信息更新了）。回上一步重新选一个站点，再选它的文档库。
              </div>
            </div>
            <div className="dialog-actions">
              <button className="btn" style={{ width: 'fit-content' }} onClick={() => setStep(3)}>
                返回选站点
              </button>
              <button className="btn" style={{ width: 'fit-content' }} onClick={guardedClose}>
                取消
              </button>
            </div>
          </>
        )}
        {step === 5 && isSharePoint && (!spSite || !spDrive) && (
          <>
            <div className="dialog-body">
              <div className="notice-box" role="alert">
                刚才选的{spSite ? '文档库' : '站点和文档库'}已失效：绑定信息刚更新完，选的库不能再用了，或列表刷新后它不在了。没有替你换成别的库——回上一步重新选一个文档库再保存。
              </div>
            </div>
            <div className="dialog-actions">
              <button
                className="btn-primary"
                style={{ width: 'fit-content' }}
                onClick={() => setStep(spSite ? 4 : 3)}
              >
                {spSite ? '返回选文档库' : '返回选站点'}
              </button>
              <button className="btn" style={{ width: 'fit-content' }} onClick={guardedClose}>
                取消
              </button>
            </div>
          </>
        )}

      </div>
      {wsMoveConfirm && (
        <Dialog busy={saving} onClose={() => setWsMoveConfirm(null)}>
          <div className="dialog" role="alertdialog" aria-label="确认挪移工作区" onClick={(e) => e.stopPropagation()}>
            <h1>挪到另一个工作区？</h1>
            <p style={{ margin: '0 0 12px' }}>
              这个网盘现在挂在「{wsMoveConfirm.fromName}」（ID {wsMoveConfirm.fromId}），按现在的选法保存会挪到「{wsMoveConfirm.toName}」（ID {wsMoveConfirm.toId}）。挪过去之后，这个网盘看到的就是新工作区的文件，同步任务也会跟着指过去。
            </p>
            <div className="dialog-actions">
              <button className="btn" disabled={saving} onClick={() => setWsMoveConfirm(null)}>
                取消
              </button>
              <button
                className="btn-primary"
                disabled={saving}
                onClick={() => {
                  setWsMoveConfirm(null)
                  void saveKeyMount(true)
                }}
              >
                确认挪移并保存
              </button>
            </div>
          </div>
        </Dialog>
      )}
      {spRebindConfirm && (
        <Dialog busy={spSaving} onClose={() => { setSpRebindConfirm(null); setStep(4) }}>
          <div className="dialog" role="alertdialog" aria-label="确认换绑文档库" onClick={(e) => e.stopPropagation()}>
            <h1>{spRebindConfirm.unknownBinding ? '确认绑定这个文档库？' : '换绑到另一个文档库？'}</h1>
            <p style={{ margin: '0 0 12px' }}>
              {spRebindConfirm.unknownBinding
                ? `没读到这个网盘现在绑定的文档库，没法确认你选的是不是原来那个。按现在的选法保存，这个网盘会绑定到${spRebindConfirm.toLabel}。`
                : `这个网盘现在绑定${spRebindConfirm.fromLabel}，按现在的选法保存会换绑到${spRebindConfirm.toLabel}。`}
              网盘名字不变，但它看到的文件、同步任务、Finder 挂载和本地缓存都会指向新文档库；旧库里的文件不会被删，只是这个网盘不再指向它。
            </p>
            <div className="dialog-actions">
              <button
                className="btn"
                disabled={spSaving}
                onClick={() => {
                  setSpRebindConfirm(null)
                  setStep(4)
                }}
              >
                取消，回选文档库
              </button>
              <button
                className="btn-primary"
                disabled={spSaving}
                onClick={() => {
                  setSpRebindConfirm(null)
                  void saveSharePointMount(true)
                }}
              >
                {spRebindConfirm.unknownBinding ? '确认并保存' : '确认换绑并保存'}
              </button>
            </div>
          </div>
        </Dialog>
      )}
      </>
      )}
    </Dialog>
  )
}
