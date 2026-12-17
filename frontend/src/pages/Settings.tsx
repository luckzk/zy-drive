// SPDX-License-Identifier: MIT
// Settings — sections: 通用 / 网络 / 网盘 / 同步默认 / 播放器 / 缓存 / Agent / 关于.
// The Agent section: add / edit / delete / test connection /
// set-default, plus the API token field and the encrypted bundle
// export (V0.9.0); the other sections are new in V0.3.
//
// Persistence: one Settings struct in the `settings` table
// (GetSettings/SaveSettings Bind), reloaded on restart. Theme and
// language apply the moment they change (App applies them, this page
// saves); everything saves instantly, field by field (v0.54.0 —
// no draft, no per-section save buttons: each control persists
// only its own field, so one section can never drag another
// section's edits along). Nothing here is faked: the mounts list
// is real ListMounts data, versions come from the backend, and
// update check is honestly marked "not wired yet" (no update feed
// is configured in this repo).
//
// Layout (v0.17.0, Drime 式)：八节排进顶栏 pill 组，一次只显示一节，
// 切 tab 时内容按方向左右滑入/滑出（transform + opacity，350ms，40px，
// 基础曲线；220ms 太快看不到过渡，v0.17.1 放慢加长）。节内行为原样不动；所有 state 都在页面级，切 tab 不
// 卸载任何内容，未保存的编辑原样保留。滚动 Reveal 已去掉——节不再
// 以列表滚动呈现，Reveal 会和滑动打架；行 stagger 在面板内禁用
// （tokens.css），否则每次回切都会重播。加载态是 skeleton 块
// （no "加载中…" text, no spinner）。
import { useCallback, useEffect, useRef, useState } from 'react'
import type { Agent, CacheInfo, Mount, MountEntryStatus, MountQuota, PlayerMpvStatus, ProxyEntry, Settings, SystemProxyInfo, VersionInfo, VolumeStatus } from '../mygo'
import { api, friendlyError } from '../api/client'
import { formatSize, formatTime, isOAuthProvider, mountStatusLabel, newId, providerLabel } from '../lib/format'
import { t, type Lang } from '../lib/i18n'
import { FRONTEND_VERSION } from '../version'
import { Skeleton, staggerStyle, useClosing } from '../components/motion'
import Segmented from '../components/Segmented'
import QuotaBar from '../components/QuotaBar'
import GPGSettingsSection from '../components/GPGSettingsSection'
import SearchableSelect from '../components/SearchableSelect'
import { IconCheck, IconPencil, IconRefresh, IconRotate, IconTrash, SectionIcon } from '../components/icons'

export type SettingsSection = 'general' | 'search' | 'drives' | 'sync' | 'agent' | 'about' | 'network' | 'cache' | 'mount' | 'proxy' | 'player' | 'gpg'

// SectionHead — one Settings section's title row: flat-color-icons
// glyph + 18px title (weight stays 400) + one-line description,
// with a divider under it (tokens.css). The title row is the
// hierarchy: icon + size, never bold.
function SectionHead({
  section,
  title,
  desc,
  action,
}: {
  section: SettingsSection
  title: string
  desc: string
  action?: React.ReactNode
}) {
  return (
    <div className="settings-card-head">
      <div className="settings-card-title">
        <SectionIcon section={section} />
        <h2>{title}</h2>
        {action && <span style={{ flex: 1 }} />}
        {action}
      </div>
      <p className="settings-card-desc">{desc}</p>
    </div>
  )
}


// Switch — Drime 式开关（灰底关 / 品牌绿底开，白圆钮，44×24）。
// disabled 只在开关自己的后端调用在途时用（点下去没回之前不
// 让连点）；busy 在外面画一圈转动的绿环（.switch-busy）。
function Switch({
  checked,
  onChange,
  label,
  disabled,
  busy,
}: {
  checked: boolean
  onChange: (next: boolean) => void
  label: string
  disabled?: boolean
  busy?: boolean
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      className={`switch${checked ? ' switch-on' : ''}${busy ? ' switch-busy' : ''}`}
      disabled={disabled}
      onClick={() => onChange(!checked)}
    >
      <span className="switch-knob" />
    </button>
  )
}

// Row — 一行设置：标题 + 灰色说明在左，控件在右；需要整宽内容
// （输入框等）时放 children，显示在标题行下面。
function Row({
  title,
  desc,
  control,
  children,
}: {
  title: string
  desc?: string
  control?: React.ReactNode
  children?: React.ReactNode
}) {
  return (
    <div className="settings-row">
      <div className="settings-row-head">
        <div className="settings-row-main">
          <div className="settings-row-title">{title}</div>
          {desc && <div className="settings-row-desc">{desc}</div>}
        </div>
        {control && <div className="settings-row-control">{control}</div>}
      </div>
      {children && <div className="settings-row-body">{children}</div>}
    </div>
  )
}

// v0.18.1: the proxy-test dialog's default URL (the old hardcoded
// Dropbox token endpoint). A GET there always answers 404, which
// still proves the path works — and the result wording never shows
// the status code.
const DEFAULT_PROXY_TEST_URL = 'https://api.dropboxapi.com/oauth2/token'

export default function SettingsPage({
  lang,
  theme,
  quotas,
  onThemeChange,
  onLanguageChange,
  onReauth,
  onAddMount,
  onMountsChanged,
  onAgentsChanged,
  // v0.54.0: 侧栏 Agent 卡片“管理 Agent”按钮跳进来时带的 Tab
  // （'agent'）；消费后调 onInitialTabConsumed 清掉，这样在设置
  // 页里切走后、再点一次按钮还能重新切过来。
  initialTab,
  onInitialTabConsumed,
  // v0.26.0：挂载开关搬到这里后，卷状态读 App 的 2 秒轮询
  // （同一来源，本页不另起轮询）；点开关后调
  // onVolumeStatusRefresh 立即重读。没传这两个 prop 时
  // （独立渲染）回退到本页自己拉一次 GetMountStatus。
  // onToast 是开关失败时的人话提示。
  volumeStatus: volumeStatusProp,
  onVolumeStatusRefresh,
  onToast,
}: {
  lang: Lang
  theme: string
  // Capacity per mount (from App's 5-minute refresh): a failed
  // quota carries the plain-language reason, shown under the
  // mount row next to the re-authorize button — that is where
  // the fix (e.g. re-authorize after a missing scope) happens.
  quotas?: Record<string, MountQuota>
  onThemeChange: (theme: string) => void
  onLanguageChange: (lang: Lang) => void
  onReauth: (m: Mount) => void
  onAddMount: () => void
  onMountsChanged: () => void
  // v0.37.0 Bug 1：设置页里增删/设默认/测试 Agent 后，App 的
  // agents/agentStatus 不会自己变（只在启动时拉一次），侧栏
  // Agent 卡片与同步任务下拉都读 App 的 state——所以每次
  // Agent 变更后都要调 onAgentsChanged 通知 App 重拉。
  onAgentsChanged: () => void
  volumeStatus?: VolumeStatus | null
  onVolumeStatusRefresh?: () => Promise<void> | void
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  initialTab?: SettingsSection | null
  onInitialTabConsumed?: () => void
}) {
  // ---- persisted settings (v0.54.0: 全部即时保存，没有草稿) ----
  // v0.54.0 语义裁决（清单第 3 条）：全页统一为即时保存，不再有
  // “保存”按钮与草稿。理由：① 主题/语言/代理模式/搜索开关本来就
  // 是点下即存，显式保存反而是少数派，统一成即时改动最小；② 主题
  // 是视觉上立即生效的，改成显式保存会出现“看着换了、重启又变回
  // 去”的错位；③ 每控件只存自己的字段（saveFields 只合入该字段），
  // 比“每节保存按钮只存本节”隔离得更细——第 1 条的串节保存问题
  // （主题顺带存下载文件夹、缓存保存顺带存同步默认）就不存在了。
  // 点选类（开关、分段选择）点下即存；输入框在离开输入框时存
  // （onBlur 提交，不按每次按键存）；失败时控件弹回已保存值，
  // 原因走 error Toast（不自动消失）。切 Tab 不丢改动——没有草稿
  // 可丢，已保存值就是页面级 state。
  // saved 是最后一次保存成功的整份设置；savedRef 是它的镜像，
  // 供串行的 saveFields 链读最新值，避免两次快速保存互相覆盖。
  const [saved, setSaved] = useState<Settings | null>(null)
  const savedRef = useRef<Settings | null>(null)
  const [settingsLoading, setSettingsLoading] = useState(true)
  const [settingsError, setSettingsError] = useState<string | null>(null)
  // 串行保存链：两次快速点选（如连点主题）不会互相覆盖——后一
  // 次从前一次的结果上合入字段。saving 只用来禁用“测试代理”
  // （测试读的是后端已保存配置，保存中途测会测到旧值）。
  const saveChainRef = useRef<Promise<void>>(Promise.resolve())
  const savingCountRef = useRef(0)
  const [saving, setSaving] = useState(false)

  // ---- 跨盘实时搜索（v0.21.0，roadmap §21） ----
  // searchLive 是总开关（设置键 search.cross_mount_live，默认
  // 开；关了只搜本地索引）。mountSearchLive 是每盘开关的本地
  // 覆写：没覆写过就读 Mount 自带的 searchLive（后端字段，
  // domain.Mount.SearchLive，config map "search_live"，缺省
  // 默认开——重启后读到的就是持久化的值，不会“拨动一次才
  // 对”）。改每盘开关直接调 SetMountSearchLive，不走整份
  // 设置保存。
  const [searchLive, setSearchLive] = useState(true)
  const [mountSearchLive, setMountSearchLive] = useState<Record<string, boolean>>({})
  const [mountSearchBusy, setMountSearchBusy] = useState<Record<string, boolean>>({})
  const [mountSearchMsg, setMountSearchMsg] = useState<Record<string, string>>({})

  // ---- mounts ----
  const [mounts, setMounts] = useState<Mount[]>([])
  const [mountsLoading, setMountsLoading] = useState(true)
  const [mountsError, setMountsError] = useState<string | null>(null)
  const [deletingMountId, setDeletingMountId] = useState<string | null>(null)
  const [reauthTarget, setReauthTarget] = useState<Mount | null>(null)
  // ---- S3 改桶 / 前缀（只改非敏感配置，不碰凭证） ----
  const [editingRoot, setEditingRoot] = useState<Mount | null>(null)
  const [rootBucket, setRootBucket] = useState('')
  const [rootPrefix, setRootPrefix] = useState('')
  const [rootBusy, setRootBusy] = useState(false)
  const [rootError, setRootError] = useState<string | null>(null)
  const [rootDialogClosing, requestRootDialogClose, resetRootDialog] = useClosing(() => setEditingRoot(null))
  // ---- 未验证网盘重新测试（C：一页表单先保存、后测试） ----
  // v0.54.0: 测试结果是 {ok, text}，渲染走行内小字（.test-result，
  // 见第 9 条定下的规则），成功默认色带 ✓，失败红色带 ✕。
  const [testingMountId, setTestingMountId] = useState<string | null>(null)
  const [testMountMsg, setTestMountMsg] = useState<Record<string, { ok: boolean; text: string }>>({})

  const retestMount = async (m: Mount) => {
    setTestingMountId(m.id)
    try {
      const updated = await api.testMount(m.id)
      if (!updated) throw new Error('重新测试失败：后端没有返回网盘信息。')
      setTestMountMsg((prev) => ({ ...prev, [m.id]: { ok: true, text: '测试通过，已标记为已验证。' } }))
      await loadMounts()
      onMountsChanged()
    } catch (e) {
      setTestMountMsg((prev) => ({ ...prev, [m.id]: { ok: false, text: friendlyError(e) } }))
    } finally {
      setTestingMountId(null)
    }
  }

  const saveRoot = async () => {
    if (!editingRoot) return
    const bucket = rootBucket.trim()
    const prefix = rootPrefix.trim().replace(/^\/+|\/+$/g, '')
    if (!bucket) {
      setRootError('请填桶名（Bucket）。')
      return
    }
    if (bucket.includes('/')) {
      setRootError('桶名里不能有 /：桶名就是一个名字，桶里面的子文件夹请填到“桶内前缀”里。')
      return
    }
    if (prefix === bucket || prefix.startsWith(`${bucket}/`)) {
      setRootError('前缀里不要再填桶名。')
      return
    }
    setRootBusy(true)
    setRootError(null)
    try {
      const updated = await api.updateMountRoot(editingRoot.id, bucket, prefix)
      if (!updated) throw new Error('保存失败：后端没有返回网盘信息。')
      requestRootDialogClose()
      await loadMounts()
      onMountsChanged()
    } catch (e) {
      setRootError(friendlyError(e))
    } finally {
      setRootBusy(false)
    }
  }

  // ---- about ----
  const [versions, setVersions] = useState<VersionInfo | null>(null)

  // ---- open at login (real mygo state; null = unavailable here) ----
  const [openAtLogin, setOpenAtLogin] = useState<boolean | null>(null)
  const [loginNote, setLoginNote] = useState<string | null>(null)

  // ---- download folder check ----
  const [dirMsg, setDirMsg] = useState<string | null>(null)
  // v0.54.0: 文本/数字输入框是非受控的（defaultValue + key）：
  // 打字时不碰 saved，离开输入框（onBlur）才提交；key 挂在已保
  // 存值上，保存失败弹回旧值时输入框自动回到旧内容。refs 供
  // “检查”按钮与提交函数读当前输入值。
  const downloadDirRef = useRef<HTMLInputElement | null>(null)
  const proxyHttpRef = useRef<HTMLInputElement | null>(null)
  const proxySocks5Ref = useRef<HTMLInputElement | null>(null)
  // v0.60.0: mpv 路径输入框（播放器节），与下载文件夹同款
  // 非受控 + 离开时提交。
  const mpvPathRef = useRef<HTMLInputElement | null>(null)

  // v0.61.0 (Phase 3): mpv 安装状态（播放器节指引卡）——切进
  // 播放器一节就检测一次；“重新检测”调既有的
  // PlayerMpvStatus，后端每次都重新找 mpv，所以装好后再点
  // 就能认出来。mpvCopied 是安装命令的复制反馈，检测时清掉。
  const [mpvStatus, setMpvStatus] = useState<PlayerMpvStatus | null>(null)
  const [mpvStatusError, setMpvStatusError] = useState<string | null>(null)
  const [mpvChecking, setMpvChecking] = useState(false)
  const [mpvCopied, setMpvCopied] = useState(false)
  const loadMpvStatus = useCallback(async () => {
    setMpvChecking(true)
    setMpvCopied(false)
    try {
      const st = await api.playerMpvStatus()
      if (!st) throw new Error('后端没有返回 mpv 状态。')
      setMpvStatus(st)
      setMpvStatusError(null)
    } catch (e) {
      setMpvStatus(null)
      setMpvStatusError(friendlyError(e))
    } finally {
      setMpvChecking(false)
    }
  }, [])
  const copyMpvInstallCommand = async () => {
    try {
      await navigator.clipboard.writeText('brew install mpv')
      setMpvCopied(true)
    } catch {
      onToast?.('复制失败：浏览器不允许访问剪贴板。', 'error')
    }
  }

  // v0.54.0: 数字输入框的 blur 提交——只解析，不在这里另写
  // 一套范围校验：Number('') = 0、非法字符 = NaN，都会被
  // saveFields 里的 validateSettings 用同一句人话拦下（error
  // Toast），saved 没变；失败时把输入框写回已保存值。
  const commitNumber = (field: 'syncConcurrency' | 'syncScanConcurrency' | 'syncSpeedLimitKBps' | 'syncDeleteGateMaxCount' | 'syncDeleteGateMaxPercent', raw: string, el: HTMLInputElement) => {
    const cur = savedRef.current
    if (!cur) return
    const n = Number(raw)
    if (n === cur[field]) return
    void saveFields({ [field]: n }).then((ok) => {
      if (!ok) el.value = String(savedRef.current?.[field] ?? cur[field])
    })
  }

  // v0.54.0: 下载文件夹与手动代理地址的 blur 提交——没改过不
  // 存；失败时 saveFields 已把 saved 弹回，key 变化会让输入框
  // 自动回到旧内容（这里不用再写 DOM）。
  const commitDownloadDir = () => {
    const cur = savedRef.current
    if (!cur) return
    const v = downloadDirRef.current?.value ?? cur.downloadDir
    if (v === cur.downloadDir) return
    void saveFields({ downloadDir: v })
  }

  // v0.60.0: mpv 路径的 blur 提交（播放器节）——没改过不存；
  // 失败时 saveFields 已把 saved 弹回，key 变化让输入框自动
  // 回到旧内容（与 commitDownloadDir 同款）。保存成功后重新
  // 检测 mpv：填了正确的路径，指引卡立刻变成“已找到”。
  const commitMpvPath = () => {
    const cur = savedRef.current
    if (!cur) return
    const v = mpvPathRef.current?.value ?? cur.mpvPath ?? ''
    if (v === (cur.mpvPath ?? '')) return
    void saveFields({ mpvPath: v }).then((ok) => {
      if (ok) void loadMpvStatus()
    })
  }

  // v0.60.0: "使用 mpv 自带控制条"开关——点下即存；保存失败
  // 时 saveFields 把 saved 弹回旧值，开关读 saved 所以自动
  // 复位（与 changeSearchLive 同款，只是复位由 saved 驱动）。
  const changePlayerBuiltinOsc = (next: boolean) => {
    void saveFields({ playerBuiltinOsc: next })
  }

  const commitProxyAddresses = () => {
    const cur = savedRef.current
    if (!cur) return
    const http = proxyHttpRef.current?.value ?? cur.proxyHttp
    const socks5 = proxySocks5Ref.current?.value ?? cur.proxySocks5
    if (http === cur.proxyHttp && socks5 === cur.proxySocks5) return
    void saveFields({ proxyHttp: http, proxySocks5: socks5 })
  }

  // ---- 网络 / 代理 ----
  const [systemProxy, setSystemProxy] = useState<SystemProxyInfo | null>(null)
  // v0.18.0: the test result keeps ok + detail — ok decides the
  // colour (green/red), detail is the backend's own reason.
  const [proxyTestResult, setProxyTestResult] = useState<{ ok: boolean; detail: string } | null>(null)
  // v0.18.1: the test URL lives in a dialog, not a permanent input
  // (the Network card stays clean); the dialog's own busy/result
  // state lives with it, and a finished result is also synced to
  // the inline spot below the button so it survives closing.
  const [proxyTestDialog, setProxyTestDialog] = useState<{ proxyRef: string; title: string } | null>(null)
  const [proxyTestDialogClosing, requestProxyTestDialogClose, resetProxyTestDialog] = useClosing(() => setProxyTestDialog(null))
  const [proxyTestDialogUrl, setProxyTestDialogUrl] = useState(DEFAULT_PROXY_TEST_URL)
  const [proxyTestDialogError, setProxyTestDialogError] = useState<string | null>(null)
  const [proxyTestDialogResult, setProxyTestDialogResult] = useState<{ ok: boolean; detail: string } | null>(null)
  const [proxyTestDialogBusy, setProxyTestDialogBusy] = useState(false)
  // The proxy fields as last saved live in `saved` (v0.54.0: no
  // draft, no lastSavedProxy mirror — the manual address inputs
  // commit on blur, so `saved` is always the current value and
  // "测试代理" reads the same config the backend just saved).

  // ---- 代理列表（v0.18.0，每盘代理） ----
  // The saved proxy list: each entry can be picked per mount
  // (in 设置 → 代理） or in the add-mount wizard. Empty list is
  // real — the dropdowns then offer only 跟随全局 / 直连.
  const [proxies, setProxies] = useState<ProxyEntry[]>([])
  const [proxiesLoading, setProxiesLoading] = useState(true)
  const [proxiesError, setProxiesError] = useState<string | null>(null)
  // v0.29.0: add/edit lives in a declarative dialog (no inline
  // form, no static Modal — same .dialog pattern as the other
  // Settings dialogs). proxyDialog null = closed; id '' = new
  // entry. The test button inside tests the typed address
  // through TestProxyAddress (no save needed first); its result
  // shows inline in the dialog, in the same human words as the
  // list-row tests.
  const [proxyDialog, setProxyDialog] = useState<ProxyEntry | null>(null)
  const [proxyDialogClosing, requestProxyDialogClose, resetProxyDialog] = useClosing(() => setProxyDialog(null))
  const [proxyDialogName, setProxyDialogName] = useState('')
  const [proxyDialogType, setProxyDialogType] = useState('http')
  const [proxyDialogAddr, setProxyDialogAddr] = useState('')
  const [proxyDialogError, setProxyDialogError] = useState<string | null>(null)
  const [proxyDialogBusy, setProxyDialogBusy] = useState(false)
  const [proxyDialogTestUrl, setProxyDialogTestUrl] = useState(DEFAULT_PROXY_TEST_URL)
  const [proxyDialogTestResult, setProxyDialogTestResult] = useState<{ ok: boolean; detail: string } | null>(null)
  const [proxyDialogTestBusy, setProxyDialogTestBusy] = useState(false)
  // Per-row test results (same colour rule as the global test).
  const [proxyRowResults, setProxyRowResults] = useState<Record<string, { ok: boolean; detail: string }>>({})
  // v0.18.1: one-click "加入列表" for proxies the user already
  // has (the saved global manual one, the detected system one)
  // that are not in the list yet. Keyed by the candidate key.
  const [quickAddBusy, setQuickAddBusy] = useState<Record<string, boolean>>({})
  const [quickAddError, setQuickAddError] = useState<string | null>(null)
  // Declarative delete confirm (no static Modal — it does not
  // render under antd 5.29 + React 19; this codebase has no antd
  // at all, so the confirm uses the same .dialog pattern as the
  // other Settings dialogs).
  const [deletingProxy, setDeletingProxy] = useState<ProxyEntry | null>(null)
  const [deleteProxyBusy, setDeleteProxyBusy] = useState(false)
  const [deleteProxyError, setDeleteProxyError] = useState<string | null>(null)
  const [deleteProxyDialogClosing, requestDeleteProxyDialogClose, resetDeleteProxyDialog] = useClosing(() => setDeletingProxy(null))

  // ---- 每盘代理（v0.18.0；v0.29.0 下拉框搬到单开的“代理”节） ----
  // draft holds the just-picked value while the save is in
  // flight; on failure it is dropped, so the select snaps back
  // to the mount's saved proxyRef (the error shows inline).
  const [mountProxyDraft, setMountProxyDraft] = useState<Record<string, string>>({})
  const [mountProxyMsg, setMountProxyMsg] = useState<Record<string, string>>({})
  const [mountProxyBusy, setMountProxyBusy] = useState<Record<string, boolean>>({})

  const loadProxies = useCallback(async () => {
    setProxiesLoading(true)
    try {
      setProxies(await api.listProxies())
      setProxiesError(null)
    } catch (e) {
      setProxiesError(friendlyError(e))
    } finally {
      setProxiesLoading(false)
    }
  }, [])

  // ---- 缓存（v0.9.1 预览缓存） ----
  // cacheInfo is the live size/count/limit from the backend; it is
  // loaded on mount and refreshed after a clear or a limit save.
  // v0.31.0：清理成功走右上角 Toast，失败进 cacheError（行内
  // error-box）；旧的 cacheMsg 行内通知框已删。
  const [cacheInfo, setCacheInfo] = useState<import('../mygo').PreviewCacheInfo | null>(null)
  const [cacheLoading, setCacheLoading] = useState(false)
  const [cacheError, setCacheError] = useState<string | null>(null)
  const [clearingCache, setClearingCache] = useState(false)

  const loadCacheInfo = useCallback(async () => {
    setCacheLoading(true)
    try {
      setCacheInfo(await api.previewCacheInfo())
    } catch {
      setCacheInfo(null)
    } finally {
      setCacheLoading(false)
    }
  }, [])

  const clearCache = async () => {
    setClearingCache(true)
    setCacheError(null)
    try {
      const r = await api.clearPreviewCache()
      // v0.31.0：清理成功走右上角 Toast；失败留行内 error-box。
      onToast?.(`已清理预览缓存，释放了 ${formatSize(r.freedBytes)}（${r.fileCount} 个文件）。云端有原件，什么都没丢。`)
      await loadCacheInfo()
    } catch (e) {
      setCacheError(friendlyError(e))
    } finally {
      setClearingCache(false)
    }
  }

  // ---- 挂载（v0.19.0 FUSE 卷 ~/ZyDrive） ----
  // volumeStatus 是卷快照（驱动 + 每盘状态），mountCacheInfo
  // 是写回缓存的占用 / 未上传数。v0.26.0：开关搬到这里后卷
  // 状态优先读 App 传进来的 2 秒轮询快照（同一来源，本页不
  // 另起轮询）；没传 prop 时回退到进页读一次、操作后重读。
  const [fallbackVolumeStatus, setFallbackVolumeStatus] = useState<VolumeStatus | null>(null)
  const volumeStatus = volumeStatusProp ?? fallbackVolumeStatus
  const [volumeLoading, setVolumeLoading] = useState(false)
  const [mountCacheInfo, setMountCacheInfo] = useState<CacheInfo | null>(null)
  const [mountCacheLoading, setMountCacheLoading] = useState(false)
  const [mountError, setMountError] = useState<string | null>(null)
  const [clearingMountCache, setClearingMountCache] = useState(false)

  const loadVolumeStatus = useCallback(async () => {
    if (onVolumeStatusRefresh) {
      await onVolumeStatusRefresh()
      return
    }
    setVolumeLoading(true)
    try {
      setFallbackVolumeStatus(await api.getMountStatus())
    } catch {
      setFallbackVolumeStatus(null)
    } finally {
      setVolumeLoading(false)
    }
  }, [onVolumeStatusRefresh])

  // v0.26.0：每盘的挂载开关。mountToggling 是正在点开关的那
  // 一盘：后端没回之前开关禁用（转圈），绝不出现点了没反应
  // 的静默状态；挂载中 / 卸载中不禁用——关断就是取消进行中
  // 的挂载（后端状态机在修关断中断），点下去才有取消的入口。
  // 失败态开关保持开位（entry.enabled 是持久化的开关位），
  // 重试就是关→开。SetMountEnabled 拒绝时（盘还没加载好、
  // 授权过期）后端给人话原因：只留行内红字，不再另弹 Toast
  // （v0.52.0：同一句话出现两处，删 Toast 那一处）。
  const [mountToggling, setMountToggling] = useState<Record<string, boolean>>({})
  const [mountToggleError, setMountToggleError] = useState<Record<string, string>>({})
  const toggleMount = async (entry: MountEntryStatus, next: boolean) => {
    if (mountToggling[entry.mountId]) return
    setMountToggling((prev) => ({ ...prev, [entry.mountId]: true }))
    setMountToggleError((prev) => {
      const nextErrors = { ...prev }
      delete nextErrors[entry.mountId]
      return nextErrors
    })
    try {
      await api.setMountEnabled(entry.mountId, next)
      await loadVolumeStatus()
    } catch (e) {
      const msg = friendlyError(e)
      setMountToggleError((prev) => ({ ...prev, [entry.mountId]: msg }))
    } finally {
      setMountToggling((prev) => {
        const nextToggling = { ...prev }
        delete nextToggling[entry.mountId]
        return nextToggling
      })
    }
  }

  const loadMountCacheInfo = useCallback(async () => {
    setMountCacheLoading(true)
    try {
      setMountCacheInfo(await api.getMountCacheInfo())
    } catch {
      setMountCacheInfo(null)
    } finally {
      setMountCacheLoading(false)
    }
  }, [])

  const clearMountCache = async () => {
    setClearingMountCache(true)
    setMountError(null)
    try {
      const r = await api.clearMountCache()
      // v0.31.0：清理成功走右上角 Toast；失败留行内 error-box。
      onToast?.(`已清理挂载缓存，释放了 ${formatSize(r.freedBytes)}（${r.fileCount} 个文件）。还没上传的文件和正在打开的文件不受影响。`)
      await loadMountCacheInfo()
    } catch (e) {
      setMountError(friendlyError(e))
    } finally {
      setClearingMountCache(false)
    }
  }

  const mountStateLabel = (state: string): string =>
    state === 'mounted'
      ? '已挂载'
      : state === 'mounting'
        ? '挂载中…'
        : state === 'unmounting'
          ? '卸载中…'
          : state === 'failed'
            ? '挂载失败'
            : '未挂载'

  const driverLabel = (kind: string): string =>
    kind === 'fuse-t' ? 'FUSE-T' : kind === 'macfuse' ? 'macFUSE' : kind === 'fuse' ? 'FUSE' : '未安装'

  const loadSystemProxy = useCallback(async () => {
    try {
      setSystemProxy(await api.getSystemProxy())
    } catch {
      setSystemProxy(null)
    }
  }, [])

  const loadSettings = useCallback(async () => {
    setSettingsLoading(true)
    setSettingsError(null)
    try {
      const s = await api.getSettings()
      // v0.20.0 fields: a stale/partial source (e.g. the
      // visual-check stub) may omit them — fall back to the
      // backend defaults instead of rendering empty inputs.
      const loaded = {
        ...s,
        syncDeleteDefault: s.syncDeleteDefault ?? false,
        syncDeleteGateMaxCount: s.syncDeleteGateMaxCount ?? 20,
        syncDeleteGateMaxPercent: s.syncDeleteGateMaxPercent ?? 10,
        syncScanConcurrency: s.syncScanConcurrency ?? 1,
        // v0.60.0 player fields: same stale-backend fallback —
        // an old backend that omits them reads as "auto mpv +
        // ZyDrive OSC", which is the shipped default.
        mpvPath: s.mpvPath ?? '',
        playerBuiltinOsc: s.playerBuiltinOsc ?? false,
        // v0.62.0 (M2): ReplayGain — an old backend that omits
        // it reads as "track", the shipped default.
        playerReplayGain: s.playerReplayGain ?? 'track',
      }
      savedRef.current = loaded
      setSaved(loaded)
      // v0.21.0: 总开关是 Settings 的类型字段
      // searchCrossMountLive（后端 settings.go 已注册
      // search.cross_mount_live，mygo.ts 已生成）；缺字段
      // 的旧后端即默认开（契约默认值）。
      setSearchLive(s.searchCrossMountLive ?? true)
    } catch (e) {
      setSettingsError(friendlyError(e))
    } finally {
      setSettingsLoading(false)
    }
  }, [])

  const loadMounts = useCallback(async () => {
    setMountsLoading(true)
    setMountsError(null)
    try {
      setMounts(await api.listMounts())
    } catch (e) {
      setMountsError(friendlyError(e))
    } finally {
      setMountsLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadSettings()
    void loadMounts()
    void loadSystemProxy()
    void loadCacheInfo()
    void loadProxies()
    void loadVolumeStatus()
    void loadMountCacheInfo()
    void api
      .getVersions()
      .then(setVersions)
      .catch(() => undefined)
    void api
      .getOpenAtLogin()
      .then((on) => {
        setOpenAtLogin(on)
        setLoginNote(null)
      })
      .catch((e) => {
        // Dev shell / non-packaged run: mygo can't manage login
        // items there. Say so; don't fake a value.
        setOpenAtLogin(null)
        setLoginNote(friendlyError(e))
      })
  }, [loadSettings, loadMounts, loadSystemProxy, loadCacheInfo, loadProxies, loadVolumeStatus, loadMountCacheInfo])

  // v0.54.0: 字段校验（原 saveDraft 里的同一套规则，改成纯函数，
  // 供 saveFields 在保存前调用）。返回人话原因，null = 合法。
  const validateSettings = (next: Settings): string | null => {
    // v0.20.0: gate thresholds are validated here, before any
    // save — out of range refuses the save with a human reason
    // (the backend rejects them too; this reports it at once).
    if (!Number.isInteger(next.syncDeleteGateMaxCount) || next.syncDeleteGateMaxCount < 1 || next.syncDeleteGateMaxCount > 100000) {
      return '删除安全闸数量上限请填 1–100000 之间的整数。'
    }
    if (!Number.isInteger(next.syncDeleteGateMaxPercent) || next.syncDeleteGateMaxPercent < 1 || next.syncDeleteGateMaxPercent > 100) {
      return '删除安全闸比例上限请填 1–100 之间的整数。'
    }
    // v0.52.0: 并发数与限速进同一校验——清空输入框即 Number('') =
    // 0，并发 0 会被保存（行为未定义）；手输 -5 也能通过（min
    // 属性只影响微调按钮，不拦键盘输入）。拒绝保存并给人话原因。
    if (!Number.isInteger(next.syncConcurrency) || next.syncConcurrency < 1 || next.syncConcurrency > 16) {
      return '默认并发数请填 1–16 之间的整数。'
    }
    if (!Number.isInteger(next.syncScanConcurrency) || next.syncScanConcurrency < 1 || next.syncScanConcurrency > 8) {
      return '扫描并行数请填 1–8 之间的整数。'
    }
    if (!Number.isInteger(next.syncSpeedLimitKBps) || next.syncSpeedLimitKBps < 0) {
      return '限速请填大于等于 0 的整数（0 = 不限速）。'
    }
    // v0.62.0 (M2): ReplayGain — only the three implemented
    // modes; the backend rejects anything else too.
    if (next.playerReplayGain !== 'track' && next.playerReplayGain !== 'album' && next.playerReplayGain !== 'off') {
      return '音量归一只能是“单曲”、“专辑”或“关”。'
    }
    return null
  }

  // v0.54.0: 即时保存的唯一入口——只存 patch 里的字段，其余字
  // 段一律取上次保存成功的值，绝不把别的节的改动顺带存了。
  // 乐观更新 saved（控件立刻变），失败时弹回 patch 之前的值，
  // 原因走 error Toast（不自动消失）。返回是否存上了，供调用
  // 方决定要不要回滚视觉状态（如主题）。
  const saveFields = (patch: Partial<Settings>): Promise<boolean> => {
    const base = savedRef.current
    if (!base) return Promise.resolve(false)
    const next = { ...base, ...patch }
    const invalid = validateSettings(next)
    if (invalid) {
      onToast?.(invalid, 'error')
      return Promise.resolve(false)
    }
    // 乐观更新在同步段做：连续两次点选时，后一次的 base 已经
    // 是前一次的新值，不会互相覆盖。
    savedRef.current = next
    setSaved(next)
    const task = (async () => {
      savingCountRef.current += 1
      setSaving(true)
      try {
        await api.saveSettings(next)
        return true
      } catch (e) {
        // 只有没人更新过更新的值时才弹回——后一次保存已经在了，
        // 就不再用旧 base 盖掉它（那次保存会把整份含这字段的值
        // 一起存上，界面与后端一致）。
        if (savedRef.current === next) {
          savedRef.current = base
          setSaved(base)
        }
        // 保存失败走 error Toast（v0.54.0，不自动消失）；不再
        // 弹“已保存”，也不留页顶 error-box（用户可能在别的 Tab）。
        onToast?.(`保存失败：${friendlyError(e)}`, 'error')
        return false
      } finally {
        savingCountRef.current -= 1
        if (savingCountRef.current <= 0) setSaving(false)
      }
    })()
    // 串进保存链：调用方 await 到的是按调用顺序排好的结果。
    const chained = saveChainRef.current.then(() => task)
    saveChainRef.current = chained.then(
      () => undefined,
      () => undefined,
    )
    return chained
  }

  // v0.21.0: 跨盘实时搜索总开关（设置键
  // search.cross_mount_live，默认开；关了只搜本地索引）。
  // v0.54.0：点下即存（只存这一个字段），保存失败时开关弹回
  // 原值，不留一个没存上的开关。
  const changeSearchLive = async (next: boolean) => {
    const prev = searchLive
    setSearchLive(next)
    const ok = await saveFields({ searchCrossMountLive: next })
    if (!ok) setSearchLive(prev)
  }

  // v0.21.0: 每盘实时搜索开关（按 Mount 存）。S3 / 本地 /
  // MEGA 没有服务端搜索，清单里只写“仅本地索引”，不给开关
  // （roadmap §21 原文）。保存失败时开关弹回，原因写在行下。
  const mountSearchLiveValue = (m: Mount): boolean =>
    mountSearchLive[m.id] ?? m.searchLive ?? true

  const changeMountSearchLive = async (m: Mount, next: boolean) => {
    if (mountSearchBusy[m.id]) return
    const prev = mountSearchLiveValue(m)
    setMountSearchLive((p) => ({ ...p, [m.id]: next }))
    setMountSearchBusy((p) => ({ ...p, [m.id]: true }))
    setMountSearchMsg((p) => {
      const n = { ...p }
      delete n[m.id]
      return n
    })
    try {
      await api.setMountSearchLive(m.id, next)
    } catch (e) {
      setMountSearchLive((p) => ({ ...p, [m.id]: prev }))
      setMountSearchMsg((p) => ({ ...p, [m.id]: friendlyError(e) }))
    } finally {
      setMountSearchBusy((p) => ({ ...p, [m.id]: false }))
    }
  }

  // Proxy mode applies the moment it changes (like theme): only
  // the proxyMode field is saved (v0.54.0), and the backend
  // applies the saved config immediately, no restart.
  const changeProxyMode = (mode: string) => {
    void saveFields({ proxyMode: mode })
  }

  // "测试代理": opens the test dialog (v0.18.1 — the URL box
  // lives in the dialog, not in the card). The global test reads
  // the saved config, so the button stays disabled while a save
  // is in flight (v0.54.0: no more proxyDirty — addresses commit
  // on blur); a list entry does not depend on the saved global
  // settings, so its test button is not gated by saving.

  const openProxyTestDialog = (proxyRef: string, title: string) => {
    resetProxyTestDialog()
    setProxyTestDialogUrl(DEFAULT_PROXY_TEST_URL)
    setProxyTestDialogError(null)
    setProxyTestDialogResult(null)
    setProxyTestDialog({ proxyRef, title })
  }

  // Runs the test from inside the dialog. The result shows in
  // the dialog AND is synced to the inline spot (the global one
  // under the button, or the row's own), so closing the dialog
  // does not lose it.
  const runProxyTestInDialog = async () => {
    if (!proxyTestDialog) return
    const url = proxyTestDialogUrl.trim()
    if (!url) {
      setProxyTestDialogError('请填写测试网址')
      return
    }
    setProxyTestDialogError(null)
    setProxyTestDialogBusy(true)
    try {
      const res = await api.testProxy(url, proxyTestDialog.proxyRef)
      const result = { ok: res.ok, detail: res?.detail ?? '无返回' }
      setProxyTestDialogResult(result)
      if (proxyTestDialog.proxyRef === '') {
        setProxyTestResult(result)
      } else {
        const id = proxyTestDialog.proxyRef
        setProxyRowResults((prev) => ({ ...prev, [id]: result }))
      }
    } catch (e) {
      const result = { ok: false, detail: friendlyError(e) }
      setProxyTestDialogResult(result)
      if (proxyTestDialog.proxyRef === '') {
        setProxyTestResult(result)
      } else {
        const id = proxyTestDialog.proxyRef
        setProxyRowResults((prev) => ({ ...prev, [id]: result }))
      }
    } finally {
      setProxyTestDialogBusy(false)
    }
  }

  const startAddProxy = () => {
    resetProxyDialog()
    setProxyDialog({ id: '', name: '', type: 'http', addr: '' })
    setProxyDialogName('')
    setProxyDialogType('http')
    setProxyDialogAddr('')
    setProxyDialogError(null)
    setProxyDialogTestUrl(DEFAULT_PROXY_TEST_URL)
    setProxyDialogTestResult(null)
  }

  const startEditProxy = (p: ProxyEntry) => {
    resetProxyDialog()
    setProxyDialog(p)
    setProxyDialogName(p.name)
    setProxyDialogType(p.type)
    setProxyDialogAddr(p.addr)
    setProxyDialogError(null)
    setProxyDialogTestUrl(DEFAULT_PROXY_TEST_URL)
    setProxyDialogTestResult(null)
  }

  // Tests the address as typed (no save first): the backend
  // builds the proxy config straight from type + address and
  // runs the same one-shot test as the list-row tests, so the
  // result wording matches ("正常…" / "连不上代理 …" / "超时…").
  // Editing a field clears the stale result — it belonged to
  // the old address.
  const runProxyDialogTest = async () => {
    if (!proxyDialog) return
    const addr = proxyDialogAddr.trim()
    if (!addr) {
      setProxyDialogError('请先填代理地址再测试。')
      return
    }
    setProxyDialogError(null)
    setProxyDialogTestBusy(true)
    try {
      const res = await api.testProxyAddress(proxyDialogTestUrl.trim(), proxyDialogType, addr)
      setProxyDialogTestResult({ ok: res.ok, detail: res?.detail ?? '无返回' })
    } catch (e) {
      setProxyDialogTestResult({ ok: false, detail: friendlyError(e) })
    } finally {
      setProxyDialogTestBusy(false)
    }
  }

  const saveProxyDialog = async () => {
    if (!proxyDialog) return
    const name = proxyDialogName.trim()
    const addr = proxyDialogAddr.trim()
    if (!name) {
      setProxyDialogError('请给代理起个名字。')
      return
    }
    if (!addr) {
      setProxyDialogError('请填代理地址，例如 http://127.0.0.1:7890。')
      return
    }
    setProxyDialogBusy(true)
    setProxyDialogError(null)
    try {
      // Empty id = new entry (the backend mints the id);
      // an existing id updates in place.
      await api.saveProxy({ id: proxyDialog.id, name, type: proxyDialogType, addr })
      requestProxyDialogClose()
      await loadProxies()
    } catch (e) {
      setProxyDialogError(friendlyError(e))
    } finally {
      setProxyDialogBusy(false)
    }
  }

  // v0.18.1: one-click "加入列表" candidates — proxies the user
  // already has (the saved global manual one, the detected system
  // one) that are not in the list yet. The global 8001 / system
  // 1081 never appear in the mount dropdowns on their own: the
  // list is the only source. Dedupe is by type + normalized
  // address, so an entry already in the list never shows a
  // duplicate button.
  type QuickAddCandidate = { key: string; name: string; type: string; addr: string }
  const normalizeProxyAddrForCompare = (addr: string, type: string) => {
    let a = addr.trim().toLowerCase().replace(/\/+$/, '')
    if (a && !a.includes('://')) a = `${type}://` + a
    return `${type}|${a}`
  }
  const quickAddCandidates: QuickAddCandidate[] = []
  if (saved?.proxyMode === 'manual') {
    if (saved.proxyHttp.trim()) {
      quickAddCandidates.push({ key: 'manual-http', name: '全局 HTTP 代理', type: 'http', addr: saved.proxyHttp.trim() })
    }
    if (saved.proxySocks5.trim()) {
      quickAddCandidates.push({ key: 'manual-socks5', name: '全局 SOCKS5 代理', type: 'socks5', addr: saved.proxySocks5.trim() })
    }
  }
  if (systemProxy?.detected) {
    const sysHttp = systemProxy.http || systemProxy.https || ''
    if (sysHttp.trim()) {
      quickAddCandidates.push({ key: 'system-http', name: '系统代理', type: 'http', addr: sysHttp.trim() })
    }
    const sysSocks5 = systemProxy.socks5 || ''
    if (sysSocks5.trim()) {
      quickAddCandidates.push({ key: 'system-socks5', name: '系统代理', type: 'socks5', addr: sysSocks5.trim() })
    }
  }
  // Two sources can resolve to the same proxy (e.g. the manual
  // address and the detected system one): keep the first, and
  // never show a button for an entry already in the list.
  const seenQuickAdd = new Set<string>()
  const quickAddVisible = quickAddCandidates.filter((c) => {
    const key = normalizeProxyAddrForCompare(c.addr, c.type)
    if (seenQuickAdd.has(key)) return false
    seenQuickAdd.add(key)
    return !proxies.some((p) => p.type === c.type && normalizeProxyAddrForCompare(p.addr, p.type) === key)
  })

  const quickAddProxy = async (c: QuickAddCandidate) => {
    setQuickAddBusy((prev) => ({ ...prev, [c.key]: true }))
    setQuickAddError(null)
    try {
      // Empty id = new entry; SaveProxy validates + normalizes
      // the address the same way the form does.
      await api.saveProxy({ id: '', name: c.name, type: c.type, addr: c.addr })
      await loadProxies()
      onToast?.('已加入代理列表')
    } catch (e) {
      setQuickAddError(friendlyError(e))
    } finally {
      setQuickAddBusy((prev) => ({ ...prev, [c.key]: false }))
    }
  }

  const confirmDeleteProxy = async () => {
    if (!deletingProxy) return
    setDeleteProxyBusy(true)
    setDeleteProxyError(null)
    try {
      await api.deleteProxy(deletingProxy.id)
      requestDeleteProxyDialogClose()
      // Mounts that used it fall back to the global setting;
      // reload both lists so no row keeps pointing at it.
      await loadProxies()
      await loadMounts()
      onMountsChanged()
    } catch (e) {
      setDeleteProxyError(friendlyError(e))
    } finally {
      setDeleteProxyBusy(false)
    }
  }

  // The value the per-mount select shows: a ref to a proxy that
  // no longer exists (deleted) reads as 跟随全局, which is what
  // the backend actually does with it.
  const proxySelectValue = (m: Mount): string => {
    const ref = m.proxyRef ?? ''
    if (ref === '' || ref === 'direct') return ref
    return proxies.some((p) => p.id === ref) ? ref : ''
  }

  // v0.54.0: 每盘行下的一行小字——这盘实际走哪个代理（清单
  // 第 4 条：三处可改，却没有一处汇总显示实际生效值）。跟随
  // 全局时把全局的当前值也展开（系统代理的 via / 手动地址），
  // 免得用户还要去网络节对照。
  const effectiveProxyLabel = (m: Mount): string => {
    const ref = mountProxyDraft[m.id] ?? proxySelectValue(m)
    if (ref === 'direct') return '实际生效：直连'
    if (ref !== '') {
      const p = proxies.find((x) => x.id === ref)
      return p ? `实际生效：${p.name}（${p.addr}）` : '实际生效：跟随全局（之前选的代理已删除）'
    }
    const mode = saved?.proxyMode ?? 'system'
    if (mode === 'direct') return '实际生效：跟随全局（直连）'
    if (mode === 'manual') {
      const http = saved?.proxyHttp?.trim()
      const socks5 = saved?.proxySocks5?.trim()
      const addr = http || socks5 || ''
      return addr ? `实际生效：跟随全局（手动代理 ${addr}）` : '实际生效：跟随全局（手动代理，未填地址）'
    }
    return systemProxy?.detected ? `实际生效：跟随全局（${systemProxy.via}）` : '实际生效：跟随全局（未检测到系统代理，走直连）'
  }

  const changeMountProxy = async (m: Mount, next: string) => {
    if (next === (m.proxyRef ?? '')) return
    setMountProxyDraft((prev) => ({ ...prev, [m.id]: next }))
    setMountProxyBusy((prev) => ({ ...prev, [m.id]: true }))
    setMountProxyMsg((prev) => {
      const nextMsg = { ...prev }
      delete nextMsg[m.id]
      return nextMsg
    })
    try {
      const updated = await api.updateMountProxy(m.id, next)
      if (!updated) throw new Error('保存失败：后端没有返回网盘信息。')
      setMountProxyDraft((prev) => {
        const nextDraft = { ...prev }
        delete nextDraft[m.id]
        return nextDraft
      })
      await loadMounts()
      onMountsChanged()
    } catch (e) {
      // Drop the draft: the select snaps back to the saved
      // value, and the reason shows inline under the row.
      setMountProxyDraft((prev) => {
        const nextDraft = { ...prev }
        delete nextDraft[m.id]
        return nextDraft
      })
      setMountProxyMsg((prev) => ({ ...prev, [m.id]: friendlyError(e) }))
    } finally {
      setMountProxyBusy((prev) => ({ ...prev, [m.id]: false }))
    }
  }

  // Theme/language: apply now (whole app follows), then persist
  // only that one field (v0.54.0 — changeTheme used to save the
  // whole draft, dragging unsaved edits from other sections along
  // with it). If the save fails, the visual change rolls back to
  // the saved value so the screen never disagrees with storage.
  const changeTheme = async (next: string) => {
    onThemeChange(next)
    const ok = await saveFields({ theme: next })
    if (!ok) onThemeChange(theme)
  }

  const changeLanguage = async (next: Lang) => {
    onLanguageChange(next)
    const ok = await saveFields({ language: next })
    if (!ok) onLanguageChange(lang)
  }

  const checkDir = async () => {
    setDirMsg(null)
    try {
      await api.checkDownloadDir(downloadDirRef.current?.value ?? saved?.downloadDir ?? '')
      setDirMsg('这个文件夹存在，可以用作默认下载文件夹。')
    } catch (e) {
      setDirMsg(friendlyError(e))
    }
  }

  const toggleLogin = async () => {
    if (openAtLogin === null) return
    const next = !openAtLogin
    setOpenAtLogin(next)
    try {
      await api.setOpenAtLogin(next)
    } catch (e) {
      setOpenAtLogin(!next)
      setLoginNote(friendlyError(e))
    }
  }

  const removeMount = async (m: Mount) => {
    try {
      await api.removeMount(m.id)
      setDeletingMountId(null)
      setReauthTarget((prev) => (prev?.id === m.id ? null : prev))
      await loadMounts()
      onMountsChanged()
    } catch (e) {
      setMountsError(friendlyError(e))
    }
  }

  // ---- Agent (unchanged behaviour, V0.1) ----
  const [agents, setAgents] = useState<Agent[]>([])
  const [agentsLoading, setAgentsLoading] = useState(true)
  const [agentsError, setAgentsError] = useState<string | null>(null)
  // v0.52.0: 添加/编辑弹窗里的保存错误单独走 agentFormError，
  // 渲染进弹窗内——之前 agentsError 顶在页面顶部，弹窗开着时
  // 用户在弹窗里看不到。agentsError 只留节内错误（加载列表、
  // 删除、设默认失败），渲染在 Agent 节里。
  const [agentFormError, setAgentFormError] = useState<string | null>(null)
  const [editing, setEditing] = useState<Agent | null>(null)
  const [formName, setFormName] = useState('')
  const [formAddress, setFormAddress] = useState('')
  const [formToken, setFormToken] = useState('')
  const [deletingId, setDeletingId] = useState<string | null>(null)
  const [testingId, setTestingId] = useState<string | null>(null)
  // v0.54.0: 与 testMountMsg 同款 {ok, text}，行内小字呈现。
  const [testMsg, setTestMsg] = useState<Record<string, { ok: boolean; text: string }>>({})
  const [agentBusy, setAgentBusy] = useState(false)
  const [agentDialogClosing, requestAgentDialogClose, resetAgentDialog] = useClosing(() => setEditing(null))
  // 导出配置包 (V0.9.0，v0.52.0 降级为节脚小链接)：手动导出已
  // 废弃（配对后桌面直推），只留一个备份入口——点节脚链接弹
  // 小弹窗选 Agent + 口令，导完只 Toast 一句，不再每行挂一
  // 级按钮、不再行内展开口令框与路径。exportDialog null = 关。
  const [exportDialog, setExportDialog] = useState<{ agentId: string } | null>(null)
  const [exportDialogClosing, requestExportDialogClose, resetExportDialog] = useClosing(() => setExportDialog(null))
  const [exportPass, setExportPass] = useState('')
  const [exportBusy, setExportBusy] = useState(false)
  const [exportError, setExportError] = useState<string | null>(null)

  const loadAgents = useCallback(async () => {
    setAgentsLoading(true)
    setAgentsError(null)
    try {
      setAgents(await api.listAgents())
    } catch (e) {
      setAgentsError(friendlyError(e))
    } finally {
      setAgentsLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadAgents()
  }, [loadAgents])

  const startAdd = () => {
    resetAgentDialog()
    setEditing({
      id: '',
      name: '',
      address: '',
      online: false,
      jobsRunning: 0,
      default: false,
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    })
    setFormName('')
    setFormAddress('')
    setFormToken('')
    setAgentFormError(null)
  }

  const startEdit = (a: Agent) => {
    resetAgentDialog()
    setEditing(a)
    setFormName(a.name)
    setFormAddress(a.address)
    setFormToken('')
    setAgentFormError(null)
  }

  const saveAgentForm = async () => {
    if (!editing) return
    const name = formName.trim()
    const address = formAddress.trim()
    if (!name || !address) {
      setAgentFormError('名字和地址都要填。')
      return
    }
    setAgentBusy(true)
    setAgentFormError(null)
    try {
      const saved = await api.saveAgent({
        ...editing,
        id: editing.id || newId('agent'),
        name,
        address,
      })
      if (!saved) throw new Error('保存 Agent 失败')
      // Token is only written when the field is non-empty: it is
      // never read back (a secret), so an empty field means
      // "keep the saved one".
      if (formToken.trim()) {
        await api.saveAgentToken(saved.id, formToken.trim())
      }
      requestAgentDialogClose()
      await loadAgents()
      // App 的 agents/agentStatus 也要同步更新（侧栏 Agent
      // 卡片与同步任务下拉都读 App 的 state）。
      onAgentsChanged()
    } catch (e) {
      setAgentFormError(friendlyError(e))
    } finally {
      setAgentBusy(false)
    }
  }

  const startExportBundle = () => {
    resetExportDialog()
    const first = agents.find((a) => a.default) ?? agents[0]
    setExportDialog(first ? { agentId: first.id } : null)
    setExportPass('')
    setExportError(null)
  }

  const doExportBundle = async () => {
    if (!exportDialog) return
    const a = agents.find((x) => x.id === exportDialog.agentId)
    if (!a) {
      setExportError('找不到这个 Agent，它可能已被删除。')
      return
    }
    if (exportPass.trim().length < 8) {
      setExportError('口令至少 8 位：配置包里有网盘凭证，口令太短不安全。')
      return
    }
    setExportBusy(true)
    setExportError(null)
    try {
      const res = await api.exportAgentBundle(a.id, exportPass.trim())
      if (!res) throw new Error('导出失败：后端没有返回文件路径。')
      requestExportDialogClose()
      setExportPass('')
      const skippedNote = res.skipped && res.skipped.length > 0 ? `，跳过了 ${res.skipped.length} 个服务器跑不了的任务` : ''
      onToast?.(`配置包已导出到 ${res.path}${skippedNote}。`)
    } catch (e) {
      setExportError(friendlyError(e))
    } finally {
      setExportBusy(false)
    }
  }

  const removeAgent = async (a: Agent) => {
    try {
      await api.removeAgent(a.id)
      setDeletingId(null)
      await loadAgents()
      onAgentsChanged()
    } catch (e) {
      setAgentsError(friendlyError(e))
    }
  }

  const setDefaultAgent = async (id: string) => {
    try {
      await api.setDefaultAgent(id)
      await loadAgents()
      onAgentsChanged()
    } catch (e) {
      setAgentsError(friendlyError(e))
    }
  }

  const testAgent = async (a: Agent) => {
    setTestingId(a.id)
    try {
      const res = await api.testAgent(a.id)
      setTestMsg((prev) => ({ ...prev, [a.id]: { ok: true, text: res?.message ?? '无返回' } }))
      await loadAgents()
      // 测试会改 online/心跳/版本：App 的 agentStatus 也要
      // 跟着更新，侧栏 Agent 卡片才变。
      onAgentsChanged()
    } catch (e) {
      setTestMsg((prev) => ({ ...prev, [a.id]: { ok: false, text: friendlyError(e) } }))
    } finally {
      setTestingId(null)
    }
  }

  // ---- 顶栏 tabs（Drime 式，v0.17.0） ----
  // 十二节按原顺序排进顶栏 pill 组；同一时间只显示一节。切 tab 时
  // 新内容按移动方向滑入（向右切：从右侧进；向左切：从左侧进），
  // 旧内容向反方向滑出；transform + opacity，350ms，40px，基础曲线
  // （220ms 太快看不到过渡，v0.17.1 放慢加长）。
  // 所有 state 都在页面级（saved/mounts/agents/cacheInfo/…），
  // 面板只是 display:none 藏起来、并不卸载；v0.54.0 起又没有
  // 草稿可丢——改动在离开控件时就已存上，切 tab 不丢任何东西。
  const TABS: { id: SettingsSection; label: string }[] = [
    { id: 'general', label: t(lang, 'general') },
    { id: 'search', label: '搜索' },
    { id: 'network', label: '网络' },
    { id: 'proxy', label: '代理' },
    { id: 'drives', label: t(lang, 'drives') },
    { id: 'sync', label: t(lang, 'syncDefaults') },
    { id: 'player', label: '播放器' },
    { id: 'gpg', label: 'GPG 私钥' },
    { id: 'cache', label: '缓存' },
    { id: 'mount', label: '挂载' },
    { id: 'agent', label: t(lang, 'agent') },
    { id: 'about', label: t(lang, 'about') },
  ]
  const TAB_ORDER: SettingsSection[] = TABS.map((tb) => tb.id)
  const [activeTab, setActiveTab] = useState<SettingsSection>('general')
  // v0.72.10：顶栏 tabs 单行横滑（CSS overflow-x），选中项
  // 自动滚入可见区——只动容器 scrollLeft，不用 scrollIntoView
  // 以免连带滚页面。外部跳 Tab（initialTab）同样覆盖。
  const tabsRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
    const box = tabsRef.current
    const btn = box?.querySelector<HTMLElement>(`#settings-tab-${activeTab}`)
    if (!box || !btn) return
    const pad = 8
    const left = btn.offsetLeft - pad
    const right = btn.offsetLeft + btn.offsetWidth + pad
    if (left < box.scrollLeft) box.scrollTo({ left, behavior: 'smooth' })
    else if (right > box.scrollLeft + box.clientWidth) {
      box.scrollTo({ left: right - box.clientWidth, behavior: 'smooth' })
    }
  }, [activeTab])
  // v0.54.0: 外部跳 Tab 的请求（侧栏 Agent 卡片“管理 Agent”带
  // initialTab='agent' 进来）；消费后父级清掉请求，已在设置页
  // 里时再点按钮也能重新切过去。
  useEffect(() => {
    if (initialTab) {
      setActiveTab(initialTab)
      onInitialTabConsumed?.()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [initialTab])
  // v0.61.0 (Phase 3): 切进播放器一节就检测一次 mpv 是否装好，
  // 指引卡按检测结果出；切走不检测（检测只是给这张卡看的）。
  useEffect(() => {
    if (activeTab !== 'player') return
    void loadMpvStatus()
  }, [activeTab, loadMpvStatus])
  const [leavingTab, setLeavingTab] = useState<SettingsSection | null>(null)
  const [slideDir, setSlideDir] = useState<'left' | 'right'>('right')
  const leaveTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(
    () => () => {
      if (leaveTimer.current) clearTimeout(leaveTimer.current)
    },
    [],
  )
  const switchTab = (to: SettingsSection) => {
    if (to === activeTab) return
    const dir = TAB_ORDER.indexOf(to) > TAB_ORDER.indexOf(activeTab) ? 'right' : 'left'
    if (leaveTimer.current) clearTimeout(leaveTimer.current)
    setLeavingTab(activeTab)
    setSlideDir(dir)
    setActiveTab(to)
    // 390ms 后（动画 350ms + 余量）把滑出的面板藏起来。
    leaveTimer.current = setTimeout(() => setLeavingTab(null), 390)
  }
  const panelClass = (tab: SettingsSection) => {
    if (tab === activeTab) return `settings-panel settings-panel-enter-${slideDir}`
    if (tab === leavingTab) return `settings-panel settings-panel-exit-${slideDir}`
    return 'settings-panel settings-panel-hidden'
  }

  return (
    <div className="settings-page">
      <h1 style={{ marginTop: 0 }}>{t(lang, 'settings')}</h1>
      {/* v0.54.0：全页即时保存的规则写在页顶（十二节共用，改了就
          自动保存，各节互不影响；点选类点下即存，输入框离开时存）。 */}
      <p className="muted" style={{ margin: '0 0 12px' }}>
        本页没有保存按钮：所有设置改了就自动保存，各节互不影响。点选类（开关、分段选择）点下即存；输入框在离开输入框时保存；保存失败时控件会弹回原来的值，原因在右上角提示。
      </p>
      {settingsError && <div className="error-box">{settingsError}</div>}

      {/* 顶栏 tabs（Drime 式 pill 组）：十二节按原顺序排；切 tab 只换
          下面一节的内容，节内行为（保存/测试/清理/Agent 操作）原样不动。 */}
      <div className="settings-tabs" role="tablist" aria-label="设置分类" ref={tabsRef}>
        {TABS.map((tb) => (
          <button
            key={tb.id}
            type="button"
            role="tab"
            id={`settings-tab-${tb.id}`}
            aria-selected={activeTab === tb.id}
            aria-controls={`settings-panel-${tb.id}`}
            className={`settings-tab${activeTab === tb.id ? ' settings-tab-active' : ''}`}
            onClick={() => switchTab(tb.id)}
          >
            {tb.label}
          </button>
        ))}
      </div>

      <div className="settings-viewport">
      {/* ---- 通用 ---- */}
      <div
        className={panelClass('general')}
        role="tabpanel"
        id="settings-panel-general"
        aria-labelledby="settings-tab-general"
        aria-hidden={activeTab !== 'general'}
      >
        <section className="settings-card">
        <SectionHead section="general" title={t(lang, 'general')} desc="外观、语言、下载文件夹与开机启动。" />
        {settingsLoading || !saved ? (
          <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载设置">
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="80%" />
          </div>
        ) : (
          <>
            <Row
              title="主题"
              desc="切换后立即保存，整个界面立即跟随，不用重启。"
              control={
                <Segmented
                  ariaLabel="主题"
                  value={theme}
                  onChange={(v) => void changeTheme(v)}
                  options={[
                    { value: 'light', label: '浅色' },
                    { value: 'dark', label: '深色' },
                  ]}
                />
              }
            />
            <Row
              title="语言 / Language"
              desc="切换后立即保存。English 只覆盖主界面，其余页面仍显示中文。"
              control={
                <Segmented
                  ariaLabel="语言"
                  value={lang}
                  onChange={(v) => void changeLanguage(v as Lang)}
                  options={[
                    { value: 'zh', label: '中文' },
                    { value: 'en', label: 'English' },
                  ]}
                />
              }
            />
            <Row title="默认下载文件夹" desc="离开输入框后自动保存。保存时会校验：路径必须存在且是一个文件夹，否则保存失败。">
              <div style={{ display: 'flex', gap: 8 }}>
                <input
                  className="input"
                  ref={downloadDirRef}
                  key={`download-dir-${saved.downloadDir}`}
                  defaultValue={saved.downloadDir}
                  onChange={() => setDirMsg(null)}
                  onBlur={() => commitDownloadDir()}
                  placeholder="例如：/Users/zy/Downloads，留空为不设置"
                />
                <button className="btn" onClick={() => void checkDir()}>
                  检查
                </button>
              </div>
              {dirMsg && <div className="hint">{dirMsg}</div>}
            </Row>
            {openAtLogin === null ? (
              <Row
                title="开机启动"
                desc={`桌面版暂不支持：${loginNote ?? '当前运行方式下无法管理开机启动，需要打包后的桌面应用（macOS 上是系统设置 → 通用 → 登录项）。'}`}
              />
            ) : (
              <Row
                title="开机启动"
                desc="登录 Mac 时自动启动 ZyDrive。"
                control={<Switch checked={openAtLogin} onChange={() => void toggleLogin()} label="开机启动" />}
              />
            )}
            {loginNote && openAtLogin !== null && <div className="hint">{loginNote}</div>}
          </>
        )}
        </section>
      </div>

      {/* ---- 搜索（v0.28.0：跨盘实时搜索从通用单开一节） ---- */}
      <div
        className={panelClass('search')}
        role="tabpanel"
        id="settings-panel-search"
        aria-labelledby="settings-tab-search"
        aria-hidden={activeTab !== 'search'}
      >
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
              ) : mountsLoading ? (
                <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载网盘列表">
                  <Skeleton height={36} width="80%" />
                  <Skeleton height={36} width="60%" />
                </div>
              ) : mountsError ? (
                <div className="error-box">{mountsError}</div>
              ) : mounts.length === 0 ? (
                <>
                  <p className="muted" style={{ margin: '0 0 12px' }}>还没有网盘：先添加网盘，这里才会列出能实时搜索的云盘。</p>
                  <button className="btn-primary" onClick={onAddMount}>
                    添加网盘
                  </button>
                </>
              ) : (
                <>
                  <p className="muted" style={{ margin: '0 0 8px' }}>支持实时搜索的云盘：</p>
                  {mounts.map((m) => {
                    const indexOnly = m.provider === 's3' || m.provider === 'local' || m.provider === 'mega'
                    return (
                      <div key={m.id} className="agent-row">
                        <div className="agent-main">
                          <div className="agent-name">{m.displayName}</div>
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
      </div>

      {/* ---- 网络 ---- */}
      <div
        className={panelClass('network')}
        role="tabpanel"
        id="settings-panel-network"
        aria-labelledby="settings-tab-network"
        aria-hidden={activeTab !== 'network'}
      >
        <section className="settings-card">
        <SectionHead section="network" title="网络" desc="网盘连接走不走代理。改了就自动保存，立即生效，不用重启。" />
        {settingsLoading || !saved ? (
          <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载设置">
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="80%" />
          </div>
        ) : (
          <>
            <Row
              title="代理"
              desc="切换后立即保存。跟随系统代理：用 macOS 系统设置里的代理（包括 PAC 解析出的第一个代理）；没检测到系统代理时，改读 HTTP_PROXY / HTTPS_PROXY 环境变量。只影响新发起的请求，已在传的文件不受影响。"
              control={
                <Segmented
                  ariaLabel="代理"
                  value={saved.proxyMode === 'manual' ? 'manual' : saved.proxyMode === 'direct' ? 'direct' : 'system'}
                  onChange={(v) => changeProxyMode(v)}
                  options={[
                    { value: 'system', label: '跟随系统代理' },
                    { value: 'manual', label: '手动设置' },
                    { value: 'direct', label: '直连' },
                  ]}
                />
              }
            />
            {systemProxy && (
              <p className="muted" style={{ margin: '0 0 12px' }}>
                {systemProxy.via}
                {systemProxy.pacNote ? ` ${systemProxy.pacNote}` : ''}
              </p>
            )}
            {saved.proxyMode === 'manual' && (
              <>
                <Row title="HTTP 代理（可选）" desc="离开输入框后自动保存。格式：http://主机:端口 或 https://主机:端口。留空表示 HTTP(S) 请求不走 HTTP 代理。">
                  <input
                    className="input"
                    ref={proxyHttpRef}
                    key={`proxy-http-${saved.proxyHttp}`}
                    defaultValue={saved.proxyHttp}
                    placeholder="例如：http://127.0.0.1:7890"
                    autoComplete="off"
                    onBlur={() => commitProxyAddresses()}
                  />
                </Row>
                <Row title="SOCKS5 代理（可选）" desc="离开输入框后自动保存。格式：socks5://主机:端口。只有没填 HTTP 代理时才用 SOCKS5（与 macOS 的处理一致）。">
                  <input
                    className="input"
                    ref={proxySocks5Ref}
                    key={`proxy-socks5-${saved.proxySocks5}`}
                    defaultValue={saved.proxySocks5}
                    placeholder="例如：socks5://127.0.0.1:1080"
                    autoComplete="off"
                    onBlur={() => commitProxyAddresses()}
                  />
                </Row>
              </>
            )}
            <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
              <button className="btn" disabled={saving} onClick={() => openProxyTestDialog('', '测试代理')}>
                测试代理
              </button>
            </div>
            {proxyTestResult && (
              <div className={`test-result${proxyTestResult.ok ? '' : ' test-result-error'}`}>
                {proxyTestResult.ok ? '✓ ' : '✕ '}
                {proxyTestResult.detail}
              </div>
            )}
          </>
        )}
        </section>
      </div>

      {/* ---- 代理（v0.29.0：每盘代理从网盘列表单开一节） ---- */}
      <div
        className={panelClass('proxy')}
        role="tabpanel"
        id="settings-panel-proxy"
        aria-labelledby="settings-tab-proxy"
        aria-hidden={activeTab !== 'proxy'}
      >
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
                    <span className="badge" style={{ marginLeft: 8 }}>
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
                      <span className="badge" style={{ marginLeft: 8 }}>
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
        {mountsLoading ? (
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
        ) : mountsError ? (
          <div className="error-box">
            {mountsError}
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" onClick={() => void loadMounts()}>
                {t(lang, 'retry')}
              </button>
            </div>
          </div>
        ) : mounts.length === 0 ? (
          <>
            <p className="muted" style={{ margin: '0 0 12px' }}>还没有网盘：先添加网盘，这里才会列出每盘的代理选择。</p>
            <button className="btn-primary" onClick={onAddMount}>
              添加网盘
            </button>
          </>
        ) : (
          <>
            {mounts.map((m) => (
              <div key={m.id} className="agent-row">
                <div className="agent-main">
                  <div className="agent-name">
                    {m.displayName}
                    <span className="badge" style={{ marginLeft: 8 }}>
                      {providerLabel(m.provider)}
                    </span>
                  </div>
                  <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginTop: 8, flexWrap: 'wrap' }}>
                    <label htmlFor={`mount-proxy-${m.id}`} style={{ fontSize: 13 }}>
                      代理
                    </label>
                    <select
                      id={`mount-proxy-${m.id}`}
                      className="select"
                      style={{ width: 'auto', minWidth: 140, maxWidth: 220 }}
                      disabled={mountProxyBusy[m.id]}
                      value={mountProxyDraft[m.id] ?? proxySelectValue(m)}
                      onChange={(e) => void changeMountProxy(m, e.target.value)}
                    >
                      <option value="">跟随全局</option>
                      <option value="direct">直连</option>
                      {proxies.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.name}
                        </option>
                      ))}
                    </select>
                    {mountProxyBusy[m.id] && (
                      <span className="muted" style={{ fontSize: 13 }}>
                        保存中…
                      </span>
                    )}
                  </div>
                  {/* v0.54.0：每盘实际生效值（跟随全局时把全局当前
                      值展开，不用再去网络节对照）。 */}
                  <div className="agent-meta" style={{ marginTop: 4 }}>
                    {effectiveProxyLabel(m)}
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
      </div>

      {/* ---- 网盘 ---- */}
      <div
        className={panelClass('drives')}
        role="tabpanel"
        id="settings-panel-drives"
        aria-labelledby="settings-tab-drives"
        aria-hidden={activeTab !== 'drives'}
      >
        <section className="settings-card">
        <SectionHead section="drives" title={t(lang, 'drives')} desc="已添加的网盘：查看状态、更新凭证、重新测试未验证的，或移除。" />
        {mountsLoading ? (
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
        ) : mountsError ? (
          <div className="error-box">
            {mountsError}
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" onClick={() => void loadMounts()}>
                {t(lang, 'retry')}
              </button>
            </div>
          </div>
        ) : mounts.length === 0 ? (
          <div className="empty">
            <h2>还没有添加网盘</h2>
            <p>添加一个网盘后，就能在这里浏览、更新凭证或移除它。</p>
            <button className="btn-primary" onClick={onAddMount}>
              添加网盘
            </button>
          </div>
        ) : (
          mounts.map((m, i) => (
            <div key={m.id} className="agent-row stagger-item" style={staggerStyle(i)}>
              <div className="agent-main">
                <div className="agent-name">
                  <span className={m.status === 'ok' ? 'dot dot-green' : 'dot dot-red'} />
                  {m.displayName}
                  <span className="badge" style={{ marginLeft: 8 }}>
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
                <button className="icon-btn" title="重新测试" aria-label="重新测试" disabled={testingMountId === m.id} onClick={() => void retestMount(m)}>
                  <span className={testingMountId === m.id ? 'spin' : undefined} style={{ display: 'inline-flex' }}>
                    <IconRefresh size={18} />
                  </span>
                </button>
              )}
              <button
                className="icon-btn"
                title={isOAuthProvider(m.provider) ? '重新授权' : m.provider === 'cloud189' ? '重新扫码' : '重新填写凭证'}
                aria-label={isOAuthProvider(m.provider) ? '重新授权' : m.provider === 'cloud189' ? '重新扫码' : '重新填写凭证'}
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
                <button className="icon-btn" title={t(lang, 'delete')} aria-label={t(lang, 'delete')} style={{ color: 'var(--danger)' }} onClick={() => setDeletingMountId(m.id)}>
                  <IconTrash size={18} />
                </button>
              )}
            </div>
          ))
        )}
        {mounts.length > 0 && (
          <p className="muted" style={{ fontSize: 13, margin: '12px 0 0' }}>
            删除网盘只删本机的记录和保存的凭证，不会删除云端 / 本地文件夹里的文件。
          </p>
        )}
        </section>
      </div>

      {/* ---- 同步默认 ---- */}
      <div
        className={panelClass('sync')}
        role="tabpanel"
        id="settings-panel-sync"
        aria-labelledby="settings-tab-sync"
        aria-hidden={activeTab !== 'sync'}
      >
        <section className="settings-card">
        <SectionHead section="sync" title={t(lang, 'syncDefaults')} desc="新建同步任务时用这些默认值；已经建好的任务不受影响，各自保留原来的设置。改动自动保存，不用点保存。" />
        {settingsLoading || !saved ? (
          <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载同步默认设置">
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="40%" />
            <Skeleton height={36} width="40%" />
          </div>
        ) : (
          <>
            <Row
              title="默认比较方式"
              desc="目标网盘支持上传保留源修改时间时（OneDrive/Google Drive/Dropbox/Box/pCloud/Drime/本地），跨盘大小 + 修改时间对比成立；不支持的（S3/R2、MEGA、天翼云盘）新建跨盘任务自动用「仅大小」。任务里可手动改。"
              control={
                <Segmented
                  ariaLabel="默认比较方式"
                  value={saved.syncCompare}
                  onChange={(v) => void saveFields({ syncCompare: v as Settings['syncCompare'] })}
                  options={[
                    { value: 'size+time', label: '大小 + 修改时间' },
                    { value: 'size', label: '仅大小' },
                    { value: 'checksum', label: '校验值' },
                  ]}
                />
              }
            />
            <Row
              title="冲突处理默认策略"
              desc="V0.1 引擎的冲突规则是固定的（新版占原名、另一份保留为冲突副本），其他策略后续版本再提供。"
              control={
                <Segmented
                  ariaLabel="冲突处理默认策略"
                  value={saved.syncConflict}
                  onChange={(v) => void saveFields({ syncConflict: v })}
                  options={[
                    { value: 'keep-both', label: '保留双方' },
                    { value: 'ask', label: '每次询问', disabled: true },
                    { value: 'newer-wins', label: '直接覆盖', disabled: true },
                  ]}
                />
              }
            />
            <Row
              title="默认并发数（1–16）"
              desc="同步时同时传几个文件（默认 4）。Drime 遇到 429 可能罚 15 小时，并发别乱调高；已建任务的并发在下次运行时取最新设置。"
              control={
                <input
                  className="input"
                  type="number"
                  min={1}
                  max={16}
                  style={{ width: 120 }}
                  key={`sync-concurrency-${saved.syncConcurrency}`}
                  defaultValue={saved.syncConcurrency}
                  onBlur={(e) => commitNumber('syncConcurrency', e.target.value, e.target)}
                />
              }
            />
            <Row
              title="扫描并行数（1–8）"
              desc="同步前扫描文件夹时同时列几个目录（默认 1，最稳）。调大嵌套文件夹扫得快，但可能触发网盘限流（429）；源和目标两边合计不超过这个数，建文件夹也一样。"
              control={
                <input
                  className="input"
                  type="number"
                  min={1}
                  max={8}
                  style={{ width: 120 }}
                  key={`sync-scan-concurrency-${saved.syncScanConcurrency}`}
                  defaultValue={saved.syncScanConcurrency}
                  onBlur={(e) => commitNumber('syncScanConcurrency', e.target.value, e.target)}
                />
              }
            />
            <Row
              title="限速（KB/s，0 = 不限速）"
              desc="全局上限：所有传输加起来不超过这个速度（不是每个文件一路）。0 = 不限速。"
              control={
                <input
                  className="input"
                  type="number"
                  min={0}
                  style={{ width: 120 }}
                  key={`sync-speed-${saved.syncSpeedLimitKBps}`}
                  defaultValue={saved.syncSpeedLimitKBps}
                  onBlur={(e) => commitNumber('syncSpeedLimitKBps', e.target.value, e.target)}
                />
              }
            />
            <Row
              title="同步删除总开关"
              desc="默认关：同步永远不删文件。"
              control={<Switch checked={saved.syncDeleteDefault} onChange={(v) => void saveFields({ syncDeleteDefault: v })} label="同步删除总开关" />}
            />
            <Row
              title="删除安全闸：数量上限"
              desc="一次同步里删除超过这么多个文件，就先拦下来问你（默认 20 个）。正好等于上限时不拦。只在总开关开着时生效：开着时，镜像 / 双向同步才可以按计划删目标端文件；每个任务也可以单独覆盖（任务编辑器里“删除目标端文件”）。"
              control={
                <input
                  className="input"
                  type="number"
                  min={1}
                  max={100000}
                  style={{ width: 120 }}
                  key={`sync-gate-count-${saved.syncDeleteGateMaxCount}`}
                  defaultValue={saved.syncDeleteGateMaxCount}
                  onBlur={(e) => commitNumber('syncDeleteGateMaxCount', e.target.value, e.target)}
                />
              }
            />
            <Row
              title="删除安全闸：比例上限（%）"
              desc="一次同步里删除超过目标端文件这么大的比例，也拦下来问你（默认 10%）。目标端文件很少时，删 1 个也可能触发——例如目标只有 1 个文件，删 1 个就是 100%。"
              control={
                <input
                  className="input"
                  type="number"
                  min={1}
                  max={100}
                  style={{ width: 120 }}
                  key={`sync-gate-percent-${saved.syncDeleteGateMaxPercent}`}
                  defaultValue={saved.syncDeleteGateMaxPercent}
                  onBlur={(e) => commitNumber('syncDeleteGateMaxPercent', e.target.value, e.target)}
                />
              }
            />
          </>
        )}
        </section>
      </div>

      {/* ---- 播放器（v0.60.0：内置播放器，mpv 子进程） ---- */}
      <div
        className={panelClass('player')}
        role="tabpanel"
        id="settings-panel-player"
        aria-labelledby="settings-tab-player"
        aria-hidden={activeTab !== 'player'}
      >
        <section className="settings-card">
        <SectionHead section="player" title="播放器" desc="内置播放器用 mpv 播视频：mkv 这类浏览器打不开的格式也能播。画面在 mpv 自己的窗口里，控制条画在画面上；ZyDrive 窗口只留一条正在播放条。" />
        {settingsLoading || !saved ? (
          <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载播放器设置">
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="40%" />
          </div>
        ) : (
          <>
            {/* v0.61.0 (Phase 3): mpv 未安装指引卡 —— 检测中（首次
                还没结果）先不画，等结果来了再按装没装出卡；装好
                的是 success-box 一行确认，没装的是 notice-box
                指引卡：mpv 是什么、安装命令（一键复制）、装好后
                怎么认（路径留空自动找 + 点重新检测），以及自带
                控制条开关只是装好后的兜底。 */}
            {mpvChecking && !mpvStatus && !mpvStatusError ? null : mpvStatus?.installed ? (
              <div className="success-box" style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                <span style={{ flex: 1, minWidth: 0 }}>
                  已找到 mpv{mpvStatus.version ? ` ${mpvStatus.version}` : ''}{mpvStatus.path ? `（${mpvStatus.path}）` : ''}，内置播放器可用。
                </span>
                <button className="btn" type="button" disabled={mpvChecking} onClick={() => void loadMpvStatus()}>
                  {mpvChecking ? '检测中…' : '重新检测'}
                </button>
              </div>
            ) : (
              <div className="notice-box">
                <div style={{ fontWeight: 600, color: 'var(--ink)', marginBottom: 6 }}>
                  {mpvStatusError ? '没能检测到 mpv' : '还没有装 mpv'}
                </div>
                {mpvStatusError ? (
                  <p style={{ margin: '0 0 8px' }}>{mpvStatusError}</p>
                ) : (
                  <>
                    <p style={{ margin: '0 0 8px' }}>
                      内置播放器用 mpv 播视频：mpv 是一个免费开源的播放器，ZyDrive 调它来播 mkv 这类浏览器打不开的格式。画面在 mpv 自己的窗口里，控制条画在画面上。
                    </p>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, margin: '0 0 8px', flexWrap: 'wrap' }}>
                      <span>macOS：</span>
                      <code style={{ fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace', background: 'rgba(0,0,0,0.06)', padding: '2px 6px', borderRadius: 4 }}>brew install mpv</code>
                      <button className="btn" type="button" onClick={() => void copyMpvInstallCommand()}>
                        {mpvCopied ? '已复制 ✓' : '复制'}
                      </button>
                    </div>
                    <p style={{ margin: '0 0 8px' }}>Linux：sudo apt install mpv（官网 mpv.io）。</p>
                    <p style={{ margin: '0 0 8px' }}>
                      装好后：上面“mpv 路径”留空就能自动找到；装在非标准位置就把完整路径填进去，再点“重新检测”，看到“已找到 mpv”就能播了。暂时不想装也可以先用文件预览看能播的格式；下面“使用 mpv 自带控制条”这个开关只在装好 mpv 后才生效，是 ZyDrive 自研控制条出问题时的兜底。
                    </p>
                  </>
                )}
                <button className="btn" type="button" disabled={mpvChecking} onClick={() => void loadMpvStatus()}>
                  {mpvChecking ? '检测中…' : '重新检测'}
                </button>
              </div>
            )}
            <Row title="mpv 路径" desc="留空自动查找：mpv、/opt/homebrew/bin/mpv、/usr/local/bin/mpv。没装 mpv 时播放会提示安装（brew install mpv）。离开输入框后自动保存。">
              <input
                className="input"
                ref={mpvPathRef}
                key={`mpv-path-${saved.mpvPath ?? ''}`}
                defaultValue={saved.mpvPath ?? ''}
                onBlur={() => commitMpvPath()}
                placeholder="留空自动查找"
                autoComplete="off"
                spellCheck={false}
              />
            </Row>
            <Row
              title="使用 mpv 自带控制条"
              desc="开则不用 ZyDrive 自研控制条，只有基础播放控制；脚本出问题时的兜底。"
              control={
                <Switch
                  checked={saved.playerBuiltinOsc ?? false}
                  onChange={(next) => changePlayerBuiltinOsc(next)}
                  label="使用 mpv 自带控制条"
                />
              }
            />
            {/* v0.62.0 (M2): 音乐播放的音量归一（ReplayGain）——
                点下即存；改了下次播放音乐时生效（启动参数是按
                会话拼的，正在播的这首不受影响）。 */}
            <Row
              title="音乐音量归一（ReplayGain）"
              desc="把不同歌曲的音量拉到同一水平。改动下次播放时生效。"
              control={
                <Segmented
                  ariaLabel="音乐音量归一"
                  value={saved.playerReplayGain ?? 'track'}
                  onChange={(v) => void saveFields({ playerReplayGain: v as Settings['playerReplayGain'] })}
                  options={[
                    { value: 'track', label: '单曲' },
                    { value: 'album', label: '专辑' },
                    { value: 'off', label: '关' },
                  ]}
                />
              }
            />
          </>
        )}
        </section>
      </div>

      {/* ---- GPG 私钥（v0.69.0） ---- */}
      <div
        className={panelClass('gpg')}
        role="tabpanel"
        id="settings-panel-gpg"
        aria-labelledby="settings-tab-gpg"
        aria-hidden={activeTab !== 'gpg'}
      >
        <section className="settings-card">
        <SectionHead section="gpg" title="GPG 私钥" desc="导入私钥后，在网盘里右键 .gpg 文件选「解密下载」，会自动选对钥匙，下载下来就是解密好的文件。私钥加密存在这台电脑上，不会上传。" />
        <GPGSettingsSection downloadDir={saved?.downloadDir} onToast={onToast} />
        </section>
      </div>

      {/* ---- 缓存（v0.9.1 预览缓存） ---- */}
      <div
        className={panelClass('cache')}
        role="tabpanel"
        id="settings-panel-cache"
        aria-labelledby="settings-tab-cache"
        aria-hidden={activeTab !== 'cache'}
      >
        <section className="settings-card">
        <SectionHead section="cache" title="缓存" desc="预览缓存与挂载缓存是两个独立子系统，各自的上限与清理分开。清理只清已传完、没打开的文件，云端有原件，不会丢东西。" />
        {settingsLoading || !saved ? (
          <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载缓存设置">
            <Skeleton height={36} width="60%" />
            <Skeleton height={36} width="40%" />
          </div>
        ) : (
          <>
            <Row
              title="预览缓存占用"
              desc={
                cacheLoading
                  ? '正在读取缓存大小…'
                  : cacheInfo
                    ? `${formatSize(cacheInfo.sizeBytes)}（${cacheInfo.fileCount} 个文件），上限 ${cacheInfo.limitMB >= 1024 ? `${cacheInfo.limitMB / 1024} GB` : `${cacheInfo.limitMB} MB`}。`
                    : '缓存信息暂不可用（后端没返回）。'
              }
            />
            <Row
              title="预览缓存上限"
              desc="用系统应用打开文件时下载下来的副本；应用内直接预览不进缓存。超上限时按最后访问时间淘汰最久没用的文件；最近 5 分钟内打开过的文件不会被淘汰。改小上限保存后立即裁剪。"
              control={
                <Segmented
                  ariaLabel="预览缓存上限"
                  value={String(saved.previewCacheLimitMB)}
                  onChange={(v) => void saveFields({ previewCacheLimitMB: Number(v) }).then((ok) => { if (ok) void loadCacheInfo() })}
                  options={[
                    { value: '512', label: '512 MB' },
                    { value: '1024', label: '1 GB' },
                    { value: '2048', label: '2 GB' },
                    { value: '5120', label: '5 GB' },
                  ]}
                />
              }
            />
            <Row
              title="退出时清理预览缓存"
              control={
                <Switch
                  checked={saved.previewCacheClearOnExit}
                  onChange={(next) => void saveFields({ previewCacheClearOnExit: next })}
                  label="退出时清理预览缓存"
                />
              }
            />
            <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
              <button className="btn" disabled={clearingCache} onClick={() => void clearCache()}>
                {clearingCache ? '清理中…' : '清理预览缓存'}
              </button>
            </div>
            {cacheError && <div className="error-box">{cacheError}</div>}
            <p className="muted" style={{ marginBottom: 0 }}>
              “清理预览缓存”只清预览缓存，不碰挂载缓存、挂载开关、同步任务和本地索引。
            </p>
            <Row
              title="挂载缓存占用"
              desc={
                mountCacheLoading
                  ? '正在读取缓存大小…'
                  : mountCacheInfo
                    ? `${formatSize(mountCacheInfo.sizeBytes)}（${mountCacheInfo.fileCount} 个文件），上限 ${mountCacheInfo.limitGB} GB。${mountCacheInfo.dirtyCount > 0 ? `其中 ${mountCacheInfo.dirtyCount} 个文件还没上传（${formatSize(mountCacheInfo.dirtyBytes)}）。` : '没有未上传的文件。'}`
                    : '缓存信息暂不可用（后端没返回）。'
              }
            />
            <Row
              title="挂载缓存上限"
              desc="挂载到 Finder 的网盘的写回缓存。超上限时先清最久没用的文件；还没上传的文件和正在打开的文件不会被清掉。改小上限保存后立即裁剪。"
              control={
                <Segmented
                  ariaLabel="挂载缓存上限"
                  value={String(saved.mountCacheLimitGB ?? 5)}
                  onChange={(v) => void saveFields({ mountCacheLimitGB: Number(v) }).then((ok) => { if (ok) void loadMountCacheInfo() })}
                  options={[
                    { value: '2', label: '2 GB' },
                    { value: '5', label: '5 GB' },
                    { value: '10', label: '10 GB' },
                    { value: '20', label: '20 GB' },
                  ]}
                />
              }
            />
            <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
              <button className="btn" disabled={clearingMountCache} onClick={() => void clearMountCache()}>
                {clearingMountCache ? '清理中…' : '清理挂载缓存'}
              </button>
            </div>
            {mountError && <div className="error-box">{mountError}</div>}
            <p className="muted" style={{ marginBottom: 0 }}>
              “清理挂载缓存”只清挂载缓存里已传完、没打开的文件，不碰预览缓存、挂载开关和同步任务。
            </p>
          </>
        )}
        </section>
      </div>

      {/* ---- 挂载（v0.19.0 FUSE 卷 ~/ZyDrive） ---- */}
      <div
        className={panelClass('mount')}
        role="tabpanel"
        id="settings-panel-mount"
        aria-labelledby="settings-tab-mount"
        aria-hidden={activeTab !== 'mount'}
      >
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
              title="挂载点"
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
      </div>

      {/* ---- Agent（V0.1 原样保留） ---- */}
      <div
        className={panelClass('agent')}
        role="tabpanel"
        id="settings-panel-agent"
        aria-labelledby="settings-tab-agent"
        aria-hidden={activeTab !== 'agent'}
      >
        <section className="settings-card">
        <SectionHead
          section="agent"
          title={t(lang, 'agent')}
          desc="Agent 是跑在服务器上的执行端：桌面配好同步任务后，Agent 在服务器上跑，文件不经过这台电脑。本地文件夹的任务只能在本机跑。点“立即同步”时，任务配置和用到的网盘凭证会自动推过去，不用导文件、不用口令。"
          action={
            <button className="btn-primary" onClick={startAdd}>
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
      </div>

      {/* ---- 关于 ---- */}
      <div
        className={panelClass('about')}
        role="tabpanel"
        id="settings-panel-about"
        aria-labelledby="settings-tab-about"
        aria-hidden={activeTab !== 'about'}
      >
        <section className="settings-card">
        <SectionHead section="about" title={t(lang, 'about')} desc="版本信息。" />
        <Row title="后端版本" control={<span>{versions?.backend ?? '—'}</span>} />
        <Row title="前端版本" control={<span>{FRONTEND_VERSION}</span>} />
        <Row
          title="协议版本"
          desc={versions?.engine ? `同步引擎 ${versions.engine}` : undefined}
          control={<span>{versions?.protocol ?? '—'}</span>}
        />
        <div className="notice-box" style={{ marginBottom: 0 }}>暂不支持检查更新，当前版本见上方。</div>
        </section>
      </div>
      </div>

      {editingRoot && (
        <div className={`dialog-backdrop${rootDialogClosing ? ' closing' : ''}`} onClick={requestRootDialogClose}>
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
              <button className="btn" disabled={rootBusy} onClick={requestRootDialogClose}>
                {t(lang, 'cancel')}
              </button>
              <button className="btn-primary" disabled={rootBusy} onClick={() => void saveRoot()}>
                {rootBusy ? '测试中…' : '测试并保存'}
              </button>
            </div>
          </div>
        </div>
      )}

      {proxyDialog && (
        <div className={`dialog-backdrop${proxyDialogClosing ? ' closing' : ''}`} onClick={requestProxyDialogClose}>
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
              <select
                className="select"
                style={{ width: 'auto', maxWidth: 220 }}
                value={proxyDialogType}
                onChange={(e) => {
                  setProxyDialogType(e.target.value)
                  setProxyDialogTestResult(null)
                }}
              >
                <option value="http">http</option>
                <option value="socks5">socks5</option>
              </select>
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
              <button className="btn" disabled={proxyDialogBusy || proxyDialogTestBusy} onClick={requestProxyDialogClose}>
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
        </div>
      )}

      {proxyTestDialog && (
        <div className={`dialog-backdrop${proxyTestDialogClosing ? ' closing' : ''}`} onClick={requestProxyTestDialogClose}>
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
        </div>
      )}

      {deletingProxy && (
        <div className={`dialog-backdrop${deleteProxyDialogClosing ? ' closing' : ''}`} onClick={requestDeleteProxyDialogClose}>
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
        </div>
      )}

      {editing && (
        <div className={`dialog-backdrop${agentDialogClosing ? ' closing' : ''}`} onClick={requestAgentDialogClose}>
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
              <div className="hint">已部署好域名的 Agent 直接填 https://agent.myahs.org（或自己的域名）；没域名才用 SSH 转发，填本机转发的地址，如 http://127.0.0.1:18080。</div>
            </div>
            <div className="field">
              <label>API Token（Agent 启动时配的 ZY_DRIVE_AGENT_TOKEN）</label>
              <input
                className="input"
                type="password"
                autoComplete="off"
                value={formToken}
                onChange={(e) => setFormToken(e.target.value)}
                placeholder="留空 = 不改已保存的令牌"
              />
              <div className="hint">只填令牌值，不要带 ZY_DRIVE_AGENT_TOKEN=。推送任务、立即同步、拉运行记录都要用它。令牌存在本机、加密保存；服务器上改了令牌后，这里也要改成一样的。任务配置和凭证会自动推过去，不用导文件。</div>
            </div>
            {agentFormError && <div className="error-box">{agentFormError}</div>}
            <div className="dialog-actions">
              <button className="btn" onClick={requestAgentDialogClose}>
                {t(lang, 'cancel')}
              </button>
              <button className="btn-primary" disabled={agentBusy} onClick={() => void saveAgentForm()}>
                {t(lang, 'save')}
              </button>
            </div>
          </div>
        </div>
      )}

      {exportDialog && (
        <div className={`dialog-backdrop${exportDialogClosing ? ' closing' : ''}`} onClick={requestExportDialogClose}>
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
              <button className="btn" disabled={exportBusy} onClick={requestExportDialogClose}>
                {t(lang, 'cancel')}
              </button>
              <button className="btn-primary" disabled={exportBusy} onClick={() => void doExportBundle()}>
                {exportBusy ? '导出中…' : '导出'}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
