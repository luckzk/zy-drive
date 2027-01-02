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
import type { Agent, FPDomainStatus, Mount, MountQuota, PlayerMpvStatus, ProxyEntry, Settings, SystemProxyInfo, VersionInfo } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatSize, newId } from '../lib/format'
import { t, type Lang } from '../lib/i18n'
import { useClosing } from '../components/motion'
import { HelpTip } from '../components/AddMountDialog'
import type { QuickAddCandidate, SettingsSection } from './settings/shared'
import { GeneralSection } from './settings/general'
import { SearchSection } from './settings/search'
import { NetworkSection } from './settings/network'
import { ProxySection, ProxyDialog, ProxyTestDialog, DeleteProxyDialog } from './settings/proxy'
import { DrivesSection, RootDialog } from './settings/drives'
import { SyncSection } from './settings/sync'
import { PlayerSection } from './settings/player'
import { GpgSection } from './settings/gpg'
import { CacheSection } from './settings/cache'
import { MountSection } from './settings/mount'
import { AgentSection, AgentDialog, ExportDialog } from './settings/agent'
import { AboutSection } from './settings/about'
import { ProSection } from './settings/pro'
import { fpPollDelayMs, fpShouldAutoPoll, mergeFPRows, mergeSettingsMounts } from '../lib/mountList'
import { validateAgentAddress } from '../lib/flowBatch'

export type { SettingsSection } from './settings/shared'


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
  reauthActiveMountId = null,
  onAddMount,
  onMountsChanged,
  onAgentsChanged,
  // v0.54.0: 侧栏 Agent 卡片“管理 Agent”按钮跳进来时带的 Tab
  // （'agent'）；消费后调 onInitialTabConsumed 清掉，这样在设置
  // 页里切走后、再点一次按钮还能重新切过来。
  initialTab,
  onInitialTabConsumed,
  onToast,
  seedMounts,
  seedComplete = false,
  seedPendingIds = [],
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
  // App 重授权弹窗当前开着的盘（批1）：弹窗取消/完成关掉后
  // 为 null，行内「正在更新凭证」假状态随之清除。
  reauthActiveMountId?: string | null
  onAddMount: () => void
  onMountsChanged: () => void
  // v0.37.0 Bug 1：设置页里增删/设默认/测试 Agent 后，App 的
  // agents/agentStatus 不会自己变（只在启动时拉一次），侧栏
  // Agent 卡片与同步任务下拉都读 App 的 state——所以每次
  // Agent 变更后都要调 onAgentsChanged 通知 App 重拉。
  onAgentsChanged: () => void
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  // App 的网盘列表（首屏缓存种子 + 后台刷新纠正）：设置页
  // 网盘/代理/搜索/挂载四节第一帧就用它列全，不再自拉一份
  // 先骨架；本页仍拉一次 listMounts 拿 proxyRef 等不进缓存
  // 的字段，到了原地替换，失败保留种子标注。
  seedMounts?: Mount[]
  // App 启动加载是否已结束：结束后 seedMounts 是完整集，挂
  // 载节可据此剔除已删盘的行；加载中种子/部分集不剔除。
  seedComplete?: boolean
  // 种子里还没被 App 刷新确认的盘（行上标「更新中」）。
  seedPendingIds?: string[]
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
  // 本页 listMounts 结果与它是否完整集：冷启动只回一部分时
  // 不许整表替换种子、不许标 fresh（慢盘会消失、代理防误改
  // 被绕过）；显示列表由 mergeSettingsMounts 合并种子+新鲜
  // 行，慢盘保留种子行标「更新中」，App 补全后跟随种子并
  // 重拉本页完整集，回来才 fresh 放行代理。
  const [freshMounts, setFreshMounts] = useState<Mount[] | null>(null)
  const [freshComplete, setFreshComplete] = useState(false)
  const [mountsLoading, setMountsLoading] = useState(() => (seedMounts ?? []).length === 0)
  const seedCompleteRef = useRef(seedComplete)
  seedCompleteRef.current = seedComplete
  const mergedMounts = mergeSettingsMounts({
    seed: seedMounts ?? [],
    fresh: freshMounts,
    freshComplete,
    seedComplete,
    seedPendingIds,
  })
  const mounts = mergedMounts.mounts
  const pendingMountIds = mergedMounts.pendingIds
  const mountsFresh = mergedMounts.fresh
  const mountsFreshRef = useRef(false)
  mountsFreshRef.current = mountsFresh
  // 启动加载未结束也算更新中：三节不闪假空态、代理提示说
  // 更新中而不是「还没确认」。
  const mountsUpdating = mountsLoading || !seedComplete
  const [mountsError, setMountsError] = useState<string | null>(null)
  const [deletingMountId, setDeletingMountId] = useState<string | null>(null)
  const [reauthTarget, setReauthTarget] = useState<Mount | null>(null)
  // 重授权弹窗关了（取消或完成）就清行内状态：本地 target
  // 只在弹窗真开着时成立，不留「正在更新凭证」假状态。
  useEffect(() => {
    if (reauthTarget && reauthActiveMountId !== reauthTarget.id) setReauthTarget(null)
  }, [reauthActiveMountId, reauthTarget])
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

  // ---- open at login (real shell state; null = unavailable here) ----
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
  const [cacheInfo, setCacheInfo] = useState<import('../rpc').PreviewCacheInfo | null>(null)
  const [cacheLoading, setCacheLoading] = useState(false)
  const [cacheError, setCacheError] = useState<string | null>(null)
  const [clearingCache, setClearingCache] = useState(false)
  // 画廊缩略图缓存（本机生成/Box 原生字节的落盘缓存）。
  const [galleryThumbInfo, setGalleryThumbInfo] = useState<import('../rpc').GalleryThumbCacheInfo | null>(null)
  const [galleryThumbLoading, setGalleryThumbLoading] = useState(true)
  const [clearingGalleryThumb, setClearingGalleryThumb] = useState(false)
  // 挂载内容缓存（小文件预取 + 物化副本 LRU）。
  const [contentCacheInfo, setContentCacheInfo] = useState<import('../rpc').ContentCacheInfo | null>(null)
  const [contentCacheLoading, setContentCacheLoading] = useState(true)
  const [clearingContentCache, setClearingContentCache] = useState(false)
  // 加载中与加载失败分开：null + loading 是「正在读取」，
  // 不能假报「暂不可用（后端没返回）」。
  const loadContentCacheInfo = useCallback(async () => {
    setContentCacheLoading(true)
    try {
      setContentCacheInfo(await api.contentCacheInfo())
    } catch {
      setContentCacheInfo(null)
    } finally {
      setContentCacheLoading(false)
    }
  }, [])
  const clearContentCache = async () => {
    setClearingContentCache(true)
    setCacheError(null)
    try {
      await api.clearContentCache()
      onToast?.('已清理挂载内容缓存，云端原件不动，下次打开文件会重新下载。')
      await loadContentCacheInfo()
    } catch (e) {
      setCacheError(friendlyError(e))
    } finally {
      setClearingContentCache(false)
    }
  }
  const loadGalleryThumbInfo = useCallback(async () => {
    setGalleryThumbLoading(true)
    try {
      setGalleryThumbInfo(await api.galleryThumbCacheInfo())
    } catch {
      setGalleryThumbInfo(null)
    } finally {
      setGalleryThumbLoading(false)
    }
  }, [])
  const clearGalleryThumb = async () => {
    setClearingGalleryThumb(true)
    setCacheError(null)
    try {
      await api.clearGalleryThumbCache()
      onToast?.('已清理画廊缩略图缓存，打开画廊时会按需重新生成。')
      await loadGalleryThumbInfo()
    } catch (e) {
      setCacheError(friendlyError(e))
    } finally {
      setClearingGalleryThumb(false)
    }
  }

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

  // v0.73.0 Finder 挂载（File Provider）：每盘状态 + 开关。
  // 状态进页拉一次、操作后重拉；失败原因行内红字，成功走 Toast。Pro 未购时点开启后端返回
  // 升级文案，行内展示即升级引导。
  const [fpStatus, setFpStatus] = useState<FPDomainStatus[] | null>(null)
  const [fpLoadError, setFpLoadError] = useState<string | null>(null)
  // 连续读取失败次数：驱动退避与自动重试上限（mountList 的
  // fpPollDelayMs / fpShouldAutoPoll），成功或手动重试清零。
  const [fpFailStreak, setFpFailStreak] = useState(0)
  const [fpToggling, setFpToggling] = useState<Record<string, boolean>>({})
  const [fpError, setFpError] = useState<Record<string, string>>({})
  const [fpHelper, setFpHelper] = useState<import('../rpc').FPHelperStatus | null>(null)
  const [fpHelperToggling, setFpHelperToggling] = useState(false)
  const loadFPStatus = useCallback(async (): Promise<boolean> => {
    let ok = false
    try {
      setFpStatus(await api.getFPStatus())
      setFpLoadError(null)
      setFpFailStreak(0)
      ok = true
    } catch (e) {
      // 失败保留上次状态（没有就用种子行），标注错误可重试，
      // 不清成 null 闪假空态「还没有网盘」。
      setFpLoadError(friendlyError(e))
      setFpFailStreak((n) => n + 1)
    }
    try {
      setFpHelper(await api.getFPHelperStatus())
    } catch {
      // helper 状态读不到就保留上次，不假显示已关闭。
    }
    return ok
  }, [])
  // 手动重试：失败计数清零，自动退避重新起算。
  const retryFPStatus = useCallback(() => {
    setFpFailStreak(0)
    void loadFPStatus()
  }, [loadFPStatus])
  const toggleFPHelper = async (next: boolean) => {
    if (fpHelperToggling) return
    setFpHelperToggling(true)
    try {
      await api.setFPHelperEnabled(next)
      await loadFPStatus()
      onToast?.(next
        ? '常驻后台已开启：退出 ZyDrive 后 Finder 挂载照常可用。'
        : '常驻后台已关闭：挂载后台回到 ZyDrive 本体，退出应用后 Finder 里文件暂时打不开。')
    } catch (e) {
      onToast?.(`常驻后台${next ? '开启' : '关闭'}失败：${friendlyError(e)}`, 'error')
      await loadFPStatus()
    } finally {
      setFpHelperToggling(false)
    }
  }
  useEffect(() => { void loadFPStatus() }, [loadFPStatus])
  // 启动时网盘逐个加载：挂载页行集以 DB 为准列全，未加载完的
  // 行是「加载中」，这里每 2 秒重拉直到没有加载中的行
  // （2026-12-26 用户反馈首次打开只展示 2 个盘）。
  useEffect(() => {
    // 目录获取轮次进行中也持续重拉，进度/暂停原因原地推进，
    // 不用关页重开才看得到（2026-12-29）。读取失败走退避：
    // 间隔逐次拉长、连续失败到上限停自动重试（手动「重试」
    // 还在），不许核心没起来时每 2 秒无限撞。
    if (fpLoadError) {
      if (!fpShouldAutoPoll(fpFailStreak)) return
      const t = setTimeout(() => { void loadFPStatus() }, fpPollDelayMs(fpFailStreak))
      return () => clearTimeout(t)
    }
    if (
      fpStatus &&
      !fpStatus.some((e) => e.state === 'loading' || e.cacheRoundActive)
    )
      return
    const t = setInterval(() => { void loadFPStatus() }, 2000)
    return () => clearInterval(t)
  }, [fpStatus, fpLoadError, fpFailStreak, loadFPStatus])
  const toggleFP = async (entry: FPDomainStatus, next: boolean) => {
    if (fpToggling[entry.mountId]) return
    setFpToggling((prev) => ({ ...prev, [entry.mountId]: true }))
    setFpError((prev) => {
      const n = { ...prev }
      delete n[entry.mountId]
      return n
    })
    try {
      await api.setFPEnabled(entry.mountId, next)
      await loadFPStatus()
      onToast?.(next
        ? `${entry.displayName} 已开启 Finder 挂载，在 Finder 边栏「位置」里能看到。`
        : `${entry.displayName} 已关闭 Finder 挂载，已下载到本机的文件会保留。`)
    } catch (e) {
      setFpError((prev) => ({ ...prev, [entry.mountId]: friendlyError(e) }))
      await loadFPStatus()
    } finally {
      setFpToggling((prev) => {
        const n = { ...prev }
        delete n[entry.mountId]
        return n
      })
    }
  }
  const fpAction = async (mountId: string, action: 'reveal' | 'deleteCopies' | 'reset' | 'clearCache' | 'openLogs') => {
    // 错误 Toast 带盘名+动作：切走设置页也能分辨是哪块盘。
    const entryName = fpStatus?.find((x) => x.mountId === mountId)?.displayName
    const actionLabel = { reveal: '在 Finder 中显示', deleteCopies: '删除本地副本', reset: '重置 Finder 挂载数据', clearCache: '清除目录缓存', openLogs: '打开日志文件夹' }[action]
    try {
      if (action === 'openLogs') await api.openLogFolder()
      if (action === 'reveal') await api.revealFPDomainInFinder(mountId)
      if (action === 'deleteCopies') {
        await api.deleteFPLocalCopies(mountId)
        onToast?.('本地副本已删除，云端文件不受影响。')
      }
      if (action === 'clearCache') {
        await api.clearFPCache(mountId)
        onToast?.('目录缓存已清除，打开文件夹时会重新获取，已下载文件不受影响。')
      }
      if (action === 'reset') {
        await api.resetFPData()
        onToast?.('Finder 挂载数据已重置，重新开启后会重新枚举，文件可能重新下载。')
      }
      await loadFPStatus()
    } catch (e) {
      onToast?.(`${entryName ? `「${entryName}」` : ''}${actionLabel}失败：${friendlyError(e)}`, 'error')
      // Re-verify against disk so a stale button (e.g.
      // 删本地副本 after the copy is already gone) hides
      // instead of erroring again on the next click.
      await loadFPStatus()
    }
  }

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
        // Menu-bar batch: the 图床 target lives in Settings now.
        // saveFields spreads this loaded snapshot, so carrying
        // the fields here (with empty defaults for a backend
        // that omits them) is what keeps a Settings save from
        // clearing the remembered target.
        imageHostMountId: s.imageHostMountId ?? '',
        imageHostFolders: s.imageHostFolders ?? {},
      }
      savedRef.current = loaded
      setSaved(loaded)
      // v0.21.0: 总开关是 Settings 的类型字段
      // searchCrossMountLive（后端 settings.go 已注册
      // search.cross_mount_live，rpc.ts 已生成）；缺字段
      // 的旧后端即默认开（契约默认值）。
      setSearchLive(s.searchCrossMountLive ?? true)
    } catch (e) {
      setSettingsError(friendlyError(e))
    } finally {
      setSettingsLoading(false)
    }
  }, [])

  const loadMountsGenRef = useRef(0)
  const loadMounts = useCallback(async () => {
    const gen = ++loadMountsGenRef.current
    // 拉取开始时 App 是否已补全决定这份结果算不算完整集：
    // 启动中途拉的只是一部分，绝不标 fresh；中途补全了也
    // 不冒充完整（seedComplete 翻转 effect 会再拉一次，
    // 代次守卫保证旧的部分结果不盖新的完整结果）。
    const completeAtStart = seedCompleteRef.current
    setMountsLoading(true)
    try {
      const rows = await api.listMounts()
      if (loadMountsGenRef.current !== gen) return
      setFreshMounts(rows)
      setFreshComplete(completeAtStart)
      setMountsError(null)
    } catch (e) {
      if (loadMountsGenRef.current !== gen) return
      // 失败保留已有列表（种子或上次结果），错误作标注展示，
      // 不整页换成错误框（mountListView 口径）。
      setMountsError(friendlyError(e))
    } finally {
      if (loadMountsGenRef.current === gen) setMountsLoading(false)
    }
  }, [])

  // App 补全（启动加载结束）后设置页跟随：重拉本页完整集，
  // 回来才标 fresh；翻转前慢盘靠种子行+更新中标注保留。
  const prevSeedCompleteRef = useRef(seedComplete)
  useEffect(() => {
    const was = prevSeedCompleteRef.current
    prevSeedCompleteRef.current = seedComplete
    if (!was && seedComplete) void loadMounts()
  }, [seedComplete, loadMounts])

  useEffect(() => {
    void loadSettings()
    void loadMounts()
    void loadSystemProxy()
    void loadCacheInfo()
    void loadGalleryThumbInfo()
    void loadContentCacheInfo()
    void loadProxies()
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
        // Non-packaged run: the shell can't manage the login
        // item there. Say so; don't fake a value.
        setOpenAtLogin(null)
        setLoginNote(friendlyError(e))
      })
  }, [loadSettings, loadMounts, loadSystemProxy, loadCacheInfo, loadGalleryThumbInfo, loadContentCacheInfo, loadProxies])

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
        onToast?.(`设置保存失败，刚才的修改没有存上：${friendlyError(e)}`, 'error')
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
    // 防误改兜底：新鲜 listMounts 没回来前行是种子，proxyRef
    // 恒为空，任何改选都会写掉真值（下拉本已禁用，这里再拦
    // 一层）。新鲜后选回跟随全局（next=''）照常可操作。
    if (!mountsFreshRef.current) return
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
      // 挂载节立刻剔除已删行并重拉状态：只刷网盘列表的话
      // fpStatus 里还留着已删盘，开关还能点。
      setFpStatus((prev) => (prev ? prev.filter((e) => e.mountId !== m.id) : prev))
      await loadMounts()
      onMountsChanged()
      void loadFPStatus()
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
  // 批4：新建 Agent 的草稿 id 在打开弹窗时定死，保存中途失败
  // （如令牌保存失败）重试复用同一 id，不建重复 Agent。
  const agentDraftIdRef = useRef('')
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
    agentDraftIdRef.current = newId('agent')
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
    if (!editing || agentBusy) return
    const name = formName.trim()
    const address = formAddress.trim()
    if (!name) {
      setAgentFormError('名字要填：起个好认的名字，例如「家里的服务器」。')
      return
    }
    const addressError = validateAgentAddress(address)
    if (addressError) {
      setAgentFormError(addressError)
      return
    }
    // 新建必须填令牌（编辑时留空 = 不改已保存的）；没令牌的
    // Agent 推不了任务，建出来也是个假配置。
    if (!editing.id && !formToken.trim()) {
      setAgentFormError('令牌要填：填 Agent 启动时配的令牌值。没有令牌桌面推不了任务到这个 Agent。')
      return
    }
    setAgentBusy(true)
    setAgentFormError(null)
    try {
      const saved = await api.saveAgent({
        ...editing,
        id: editing.id || agentDraftIdRef.current || newId('agent'),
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
  // 十三节按原顺序排进顶栏 pill 组；同一时间只显示一节。切 tab 时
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
    { id: 'pro', label: 'Pro' },
    { id: 'about', label: t(lang, 'about') },
  ]
  const TAB_DOT: Record<SettingsSection, string> = {
    general: '#3b82f6', search: '#06b6d4', network: '#14b8a6', proxy: '#8b5cf6',
    drives: '#22c55e', sync: '#f97316', player: '#ec4899', gpg: '#eab308',
    cache: '#84cc16', mount: '#6366f1', agent: '#0ea5e9', pro: '#f43f5e', about: '#94a3b8',
  }
  const TAB_ORDER: SettingsSection[] = TABS.map((tb) => tb.id)
  const [activeTab, setActiveTab] = useState<SettingsSection>('general')
  // v0.72.10：顶栏 tabs 单行横滑（CSS overflow-x），选中项
  // 自动滚入可见区——只动容器 scrollLeft，不用 scrollIntoView
  // 以免连带滚页面。外部跳 Tab（initialTab）同样覆盖。
  const tabsRef = useRef<HTMLElement | null>(null)
  const contentRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
    const box = tabsRef.current
    const btn = box?.querySelector<HTMLElement>(`#settings-tab-${activeTab}`)
    if (!box || !btn) return
    const pad = 8
    const top = btn.offsetTop - pad
    const bottom = btn.offsetTop + btn.offsetHeight + pad
    if (top < box.scrollTop) box.scrollTo({ top, behavior: 'smooth' })
    else if (bottom > box.scrollTop + box.clientHeight) {
      box.scrollTo({ top: bottom - box.clientHeight, behavior: 'smooth' })
    }
  }, [activeTab])
  // v0.54.0: 外部跳 Tab 的请求（侧栏 Agent 卡片“管理 Agent”带
  // initialTab='agent' 进来）；消费后父级清掉请求，已在设置页
  // 里时再点按钮也能重新切过去。
  useEffect(() => {
    if (initialTab) {
      contentRef.current?.scrollTo({ top: 0 })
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
    // 批4 切分类回顶：新节从头看，不停在上一节的滚动位置。
    contentRef.current?.scrollTo({ top: 0 })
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
      <div className="settings-layout">
      <nav className="settings-nav" role="tablist" aria-label="设置分类" ref={tabsRef}>
        <div className="settings-nav-title">
          <span className="settings-nav-title-text">分类</span>
          <HelpTip text="本页没有保存按钮：所有设置改了就自动保存，各节互不影响。点选类（开关、分段选择）点下即存；输入框在离开输入框时保存；保存失败时控件会弹回原来的值，原因在右上角提示。" portal />
        </div>
        {TABS.map((tb) => (
          <button
            key={tb.id}
            type="button"
            role="tab"
            id={`settings-tab-${tb.id}`}
            aria-selected={activeTab === tb.id}
            aria-controls={`settings-panel-${tb.id}`}
            className={`settings-tab${activeTab === tb.id ? ' settings-tab-active' : ''}`}
            aria-label={tb.label}
            title={tb.label}
            onClick={() => switchTab(tb.id)}
          >
            <span className="tab-dot" style={{ background: TAB_DOT[tb.id] }} aria-hidden />
            <span className="settings-tab-label">{tb.label}</span>
          </button>
        ))}
      </nav>
      <div className="settings-content" ref={contentRef}>
      {settingsError && <div className="error-box">{settingsError}</div>}
      <div className="settings-viewport">
      {/* ---- 通用 ---- */}
      <div
        className={panelClass('general')}
        role="tabpanel"
        id="settings-panel-general"
        aria-labelledby="settings-tab-general"
        aria-hidden={activeTab !== 'general'}
      >
        <GeneralSection
          lang={lang}
          changeTheme={changeTheme}
          changeLanguage={changeLanguage}
          checkDir={checkDir}
          commitDownloadDir={commitDownloadDir}
          dirMsg={dirMsg}
          downloadDirRef={downloadDirRef}
          loginNote={loginNote}
          openAtLogin={openAtLogin}
          saved={saved}
          setDirMsg={setDirMsg}
          settingsLoading={settingsLoading}
          theme={theme}
          toggleLogin={toggleLogin}
        />
      </div>

      {/* ---- 搜索（v0.28.0：跨盘实时搜索从通用单开一节） ---- */}
      <div
        className={panelClass('search')}
        role="tabpanel"
        id="settings-panel-search"
        aria-labelledby="settings-tab-search"
        aria-hidden={activeTab !== 'search'}
      >
        <SearchSection
          changeMountSearchLive={changeMountSearchLive}
          changeSearchLive={changeSearchLive}
          mountSearchLiveValue={mountSearchLiveValue}
          mountSearchMsg={mountSearchMsg}
          mounts={mounts}
          mountsError={mountsError}
          mountsLoading={mountsUpdating}
          pendingMountIds={pendingMountIds}
          onAddMount={onAddMount}
          saved={saved}
          searchLive={searchLive}
          settingsLoading={settingsLoading}
        />
      </div>

      {/* ---- 网络 ---- */}
      <div
        className={panelClass('network')}
        role="tabpanel"
        id="settings-panel-network"
        aria-labelledby="settings-tab-network"
        aria-hidden={activeTab !== 'network'}
      >
        <NetworkSection
          changeProxyMode={changeProxyMode}
          commitProxyAddresses={commitProxyAddresses}
          openProxyTestDialog={openProxyTestDialog}
          proxyHttpRef={proxyHttpRef}
          proxySocks5Ref={proxySocks5Ref}
          proxyTestResult={proxyTestResult}
          saved={saved}
          saving={saving}
          settingsLoading={settingsLoading}
          systemProxy={systemProxy}
        />
      </div>

      {/* ---- 代理（v0.29.0：每盘代理从网盘列表单开一节） ---- */}
      <div
        className={panelClass('proxy')}
        role="tabpanel"
        id="settings-panel-proxy"
        aria-labelledby="settings-tab-proxy"
        aria-hidden={activeTab !== 'proxy'}
      >
        <ProxySection
          changeMountProxy={changeMountProxy}
          effectiveProxyLabel={effectiveProxyLabel}
          lang={lang}
          loadMounts={loadMounts}
          loadProxies={loadProxies}
          mountProxyBusy={mountProxyBusy}
          mountProxyDraft={mountProxyDraft}
          mountProxyMsg={mountProxyMsg}
          mounts={mounts}
          mountsError={mountsError}
          mountsLoading={mountsUpdating}
          mountsFresh={mountsFresh}
          pendingMountIds={pendingMountIds}
          onAddMount={onAddMount}
          openProxyTestDialog={openProxyTestDialog}
          proxies={proxies}
          proxiesError={proxiesError}
          proxiesLoading={proxiesLoading}
          proxyRowResults={proxyRowResults}
          proxySelectValue={proxySelectValue}
          quickAddBusy={quickAddBusy}
          quickAddError={quickAddError}
          quickAddProxy={quickAddProxy}
          quickAddVisible={quickAddVisible}
          resetDeleteProxyDialog={resetDeleteProxyDialog}
          setDeleteProxyError={setDeleteProxyError}
          setDeletingProxy={setDeletingProxy}
          startAddProxy={startAddProxy}
          startEditProxy={startEditProxy}
        />
      </div>

      {/* ---- 网盘 ---- */}
      <div
        className={panelClass('drives')}
        role="tabpanel"
        id="settings-panel-drives"
        aria-labelledby="settings-tab-drives"
        aria-hidden={activeTab !== 'drives'}
      >
        <DrivesSection
          deletingMountId={deletingMountId}
          lang={lang}
          loadMounts={loadMounts}
          mounts={mounts}
          mountsError={mountsError}
          mountsLoading={mountsUpdating}
          pendingMountIds={pendingMountIds}
          onAddMount={onAddMount}
          onReauth={onReauth}
          quotas={quotas}
          reauthTarget={reauthTarget}
          removeMount={removeMount}
          resetRootDialog={resetRootDialog}
          retestMount={retestMount}
          setDeletingMountId={setDeletingMountId}
          setEditingRoot={setEditingRoot}
          setReauthTarget={setReauthTarget}
          setRootBucket={setRootBucket}
          setRootError={setRootError}
          setRootPrefix={setRootPrefix}
          testMountMsg={testMountMsg}
          testingMountId={testingMountId}
        />
      </div>

      {/* ---- 同步默认 ---- */}
      <div
        className={panelClass('sync')}
        role="tabpanel"
        id="settings-panel-sync"
        aria-labelledby="settings-tab-sync"
        aria-hidden={activeTab !== 'sync'}
      >
        <SyncSection
          commitNumber={commitNumber}
          lang={lang}
          saveFields={saveFields}
          saved={saved}
          settingsLoading={settingsLoading}
        />
      </div>

      {/* ---- 播放器（v0.60.0：内置播放器，mpv 子进程） ---- */}
      <div
        className={panelClass('player')}
        role="tabpanel"
        id="settings-panel-player"
        aria-labelledby="settings-tab-player"
        aria-hidden={activeTab !== 'player'}
      >
        <PlayerSection
          changePlayerBuiltinOsc={changePlayerBuiltinOsc}
          commitMpvPath={commitMpvPath}
          copyMpvInstallCommand={copyMpvInstallCommand}
          loadMpvStatus={loadMpvStatus}
          mpvChecking={mpvChecking}
          mpvCopied={mpvCopied}
          mpvPathRef={mpvPathRef}
          mpvStatus={mpvStatus}
          mpvStatusError={mpvStatusError}
          saveFields={saveFields}
          saved={saved}
          settingsLoading={settingsLoading}
        />
      </div>

      {/* ---- GPG 私钥（v0.69.0） ---- */}
      <div
        className={panelClass('gpg')}
        role="tabpanel"
        id="settings-panel-gpg"
        aria-labelledby="settings-tab-gpg"
        aria-hidden={activeTab !== 'gpg'}
      >
        <GpgSection
          onToast={onToast}
          saved={saved}
        />
      </div>

      {/* ---- 缓存（v0.9.1 预览缓存） ---- */}
      <div
        className={panelClass('cache')}
        role="tabpanel"
        id="settings-panel-cache"
        aria-labelledby="settings-tab-cache"
        aria-hidden={activeTab !== 'cache'}
      >
        <CacheSection
          cacheError={cacheError}
          cacheInfo={cacheInfo}
          cacheLoading={cacheLoading}
          clearCache={clearCache}
          clearingCache={clearingCache}
          loadCacheInfo={loadCacheInfo}
          saveFields={saveFields}
          saved={saved}
          settingsLoading={settingsLoading}
          galleryThumbInfo={galleryThumbInfo}
          galleryThumbLoading={galleryThumbLoading}
          clearGalleryThumb={clearGalleryThumb}
          clearingGalleryThumb={clearingGalleryThumb}
          loadGalleryThumbInfo={loadGalleryThumbInfo}
          contentCacheInfo={contentCacheInfo}
          contentCacheLoading={contentCacheLoading}
          clearContentCache={clearContentCache}
          clearingContentCache={clearingContentCache}
          loadContentCacheInfo={loadContentCacheInfo}
        />
      </div>

      {/* ---- 挂载（Finder / File Provider） ---- */}
      <div
        className={panelClass('mount')}
        role="tabpanel"
        id="settings-panel-mount"
        aria-labelledby="settings-tab-mount"
        aria-hidden={activeTab !== 'mount'}
      >
        <MountSection
          saved={saved}
          settingsLoading={settingsLoading}
          fpStatus={mergeFPRows(
            seedComplete && seedMounts ? seedMounts : mounts,
            fpStatus,
            seedComplete && !!seedMounts,
          )}
          fpKnown={fpStatus !== null}
          fpLoadError={fpLoadError}
          fpAutoRetryStopped={!!fpLoadError && !fpShouldAutoPoll(fpFailStreak)}
          onRetryFP={retryFPStatus}
          fpToggling={fpToggling}
          fpError={fpError}
          toggleFP={toggleFP}
          fpAction={fpAction}
          fpHelper={fpHelper}
          fpHelperToggling={fpHelperToggling}
          toggleFPHelper={toggleFPHelper}
          mounts={mounts}
          onReauth={onReauth}
        />
      </div>

      {/* ---- Agent（V0.1 原样保留） ---- */}
      <div
        className={panelClass('agent')}
        role="tabpanel"
        id="settings-panel-agent"
        aria-labelledby="settings-tab-agent"
        aria-hidden={activeTab !== 'agent'}
      >
        <AgentSection
          agents={agents}
          agentsError={agentsError}
          agentsLoading={agentsLoading}
          deletingId={deletingId}
          lang={lang}
          removeAgent={removeAgent}
          setDefaultAgent={setDefaultAgent}
          setDeletingId={setDeletingId}
          startAdd={startAdd}
          startEdit={startEdit}
          startExportBundle={startExportBundle}
          testAgent={testAgent}
          testMsg={testMsg}
          testingId={testingId}
        />
      </div>

      {/* ---- Pro（v0.73.5：许可证状态与激活） ---- */}
      <div
        className={panelClass('pro')}
        role="tabpanel"
        id="settings-panel-pro"
        aria-labelledby="settings-tab-pro"
        aria-hidden={activeTab !== 'pro'}
      >
        <ProSection active={activeTab === 'pro'} onToast={onToast} />
      </div>

      {/* ---- 关于 ---- */}
      <div
        className={panelClass('about')}
        role="tabpanel"
        id="settings-panel-about"
        aria-labelledby="settings-tab-about"
        aria-hidden={activeTab !== 'about'}
      >
        <AboutSection
          lang={lang}
          versions={versions}
          onToast={onToast}
        />
      </div>
      </div>
      </div>
      </div>

      <RootDialog
        editingRoot={editingRoot}
        lang={lang}
        requestRootDialogClose={requestRootDialogClose}
        rootBucket={rootBucket}
        rootBusy={rootBusy}
        rootDialogClosing={rootDialogClosing}
        rootError={rootError}
        rootPrefix={rootPrefix}
        saveRoot={saveRoot}
        setRootBucket={setRootBucket}
        setRootPrefix={setRootPrefix}
      />

      <ProxyDialog
        lang={lang}
        proxyDialog={proxyDialog}
        proxyDialogAddr={proxyDialogAddr}
        proxyDialogBusy={proxyDialogBusy}
        proxyDialogClosing={proxyDialogClosing}
        proxyDialogError={proxyDialogError}
        proxyDialogName={proxyDialogName}
        proxyDialogTestBusy={proxyDialogTestBusy}
        proxyDialogTestResult={proxyDialogTestResult}
        proxyDialogTestUrl={proxyDialogTestUrl}
        proxyDialogType={proxyDialogType}
        requestProxyDialogClose={requestProxyDialogClose}
        runProxyDialogTest={runProxyDialogTest}
        saveProxyDialog={saveProxyDialog}
        setProxyDialogAddr={setProxyDialogAddr}
        setProxyDialogName={setProxyDialogName}
        setProxyDialogTestResult={setProxyDialogTestResult}
        setProxyDialogTestUrl={setProxyDialogTestUrl}
        setProxyDialogType={setProxyDialogType}
      />

      <ProxyTestDialog
        lang={lang}
        proxyTestDialog={proxyTestDialog}
        proxyTestDialogBusy={proxyTestDialogBusy}
        proxyTestDialogClosing={proxyTestDialogClosing}
        proxyTestDialogError={proxyTestDialogError}
        proxyTestDialogResult={proxyTestDialogResult}
        proxyTestDialogUrl={proxyTestDialogUrl}
        requestProxyTestDialogClose={requestProxyTestDialogClose}
        runProxyTestInDialog={runProxyTestInDialog}
        setProxyTestDialogError={setProxyTestDialogError}
        setProxyTestDialogUrl={setProxyTestDialogUrl}
      />

      <DeleteProxyDialog
        confirmDeleteProxy={confirmDeleteProxy}
        deleteProxyBusy={deleteProxyBusy}
        deleteProxyDialogClosing={deleteProxyDialogClosing}
        deleteProxyError={deleteProxyError}
        deletingProxy={deletingProxy}
        lang={lang}
        requestDeleteProxyDialogClose={requestDeleteProxyDialogClose}
      />

      <AgentDialog
        agentBusy={agentBusy}
        agentDialogClosing={agentDialogClosing}
        agentFormError={agentFormError}
        editing={editing}
        formAddress={formAddress}
        formName={formName}
        formToken={formToken}
        lang={lang}
        requestAgentDialogClose={requestAgentDialogClose}
        saveAgentForm={saveAgentForm}
        setFormAddress={setFormAddress}
        setFormName={setFormName}
        setFormToken={setFormToken}
      />

      <ExportDialog
        agents={agents}
        doExportBundle={doExportBundle}
        exportBusy={exportBusy}
        exportDialog={exportDialog}
        exportDialogClosing={exportDialogClosing}
        exportError={exportError}
        exportPass={exportPass}
        lang={lang}
        requestExportDialogClose={requestExportDialogClose}
        setExportDialog={setExportDialog}
        setExportError={setExportError}
        setExportPass={setExportPass}
      />
    </div>
  )
}
