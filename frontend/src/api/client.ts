// SPDX-License-Identifier: MIT
// api client — the only layer allowed to talk to the Go backend.
// Desktop (mygo window): calls go through mygo.Bind via the generated
// client in ../mygo.ts (DesktopService, from internal/app/bind.go).
// Dev shell: plain HTTP to the cmd/desktop dev server on
// 127.0.0.1:18080 — only /api/health exists there, so the Bind methods
// throw outside a mygo window. Callers must catch that and show a
// human error, never fake data. The UI never calls a cloud API
// directly.
import { DesktopService } from '../mygo'
import type { AddExistingVaultInput, CreateVaultInput, CreateVaultResult, VaultInfo } from '../lib/vault'

export type { AddExistingVaultInput, CreateVaultInput, CreateVaultResult, VaultInfo }
import type { AddMountInput, Agent, AgentCard, AgentGitHubCheck, AgentSpeedTestResult, AgentStatus, AgentTestResult, JobResponse, SystemInfo, UpdateResponse, AudioMetadata, BatchResult, BrowseState, CacheCleared, CacheInfo, ConflictChoice, DesktopUpdateCheck, ConflictDetail, DeletePolicyInfo, DrimeWorkspace, DriverStatus, ExitState, ExportResult, FavoriteItem, FileOpResult, FlushResult, GPGDecryptItem, GPGImportResult, GPGInspectResult, GPGKeyInfo, LyricLine, Mount, MountEntryStatus, MountQuota, MountSummary, Node, OAuthStart, OAuthTokens, Plan, PlayerMpvStatus, PlayerResumeInfo, PlayerState, PlayerTrack, PlayerWatchItem, ProState, ProStatus, ProviderKind, ProxyEntry, RecentItem, RestoreResult, Run, RunResponse, SearchAllResult, SearchGroup, SearchResult, Settings, SharedFile, SyncJob, Transfer, TransferStats, TrashItem, UploadResult, UploadSkipped, VersionInfo, VisualizerState, VolumeStatus } from '../mygo'

export type { AddMountInput, Agent, AgentCard, AgentGitHubCheck, AgentSpeedTestResult, AgentStatus, AgentTestResult, JobResponse, SystemInfo, UpdateResponse, AudioMetadata, BatchResult, BrowseState, CacheCleared, CacheInfo, ConflictChoice, DesktopUpdateCheck, ConflictDetail, DeletePolicyInfo, DrimeWorkspace, DriverStatus, ExitState, ExportResult, FavoriteItem, FileOpResult, FlushResult, GPGDecryptItem, GPGImportResult, GPGInspectResult, GPGKeyInfo, LyricLine, Mount, MountEntryStatus, MountQuota, MountSummary, Node, OAuthStart, OAuthTokens, Plan, PlayerMpvStatus, PlayerResumeInfo, PlayerState, PlayerTrack, PlayerWatchItem, ProState, ProStatus, ProviderKind, ProxyEntry, RecentItem, RestoreResult, Run, RunResponse, SearchAllResult, SearchGroup, SearchResult, Settings, SharedFile, SyncJob, Transfer, TransferStats, TrashItem, UploadResult, UploadSkipped, VersionInfo, VisualizerState, VolumeStatus }

async function get<T>(path: string): Promise<T> {
  const res = await fetch(path)
  if (!res.ok) throw new Error(`api ${path}: ${res.status}`)
  return res.json() as Promise<T>
}

function nonNull<T>(xs: (T | null)[] | null | undefined): T[] {
  return (xs ?? []).filter((x): x is T => x !== null)
}

// nonNullOne is nonNull for single-object binds: a null return
// means the backend produced nothing, which is a bug, not an
// empty value — throw instead of letting the caller dereference
// null.
function nonNullOne<T>(x: T | null | undefined): T {
  if (x === null || x === undefined) throw new Error('后端没有返回数据。')
  return x
}

/** friendlyError turns a backend/Bind error into plain language.
    When no human wording applies it falls back to the raw message
    (existing call sites rely on that); callers that must never
    paste a raw engine error on screen use friendlyErrorOrNull
    instead and show a generic line + a details toggle. */
export function friendlyError(e: unknown): string {
  const translated = friendlyErrorOrNull(e)
  if (translated !== null) return translated
  const raw = e instanceof Error ? e.message : String(e)
  const stripped = raw.replace(/^(app|cache|sync|transfer|storage):\s*/g, '')
  return stripped || '操作失败，请重试。'
}

// friendlyErrorOrNull is friendlyError without the raw fallback:
// null means "no human translation applies" — the caller shows a
// generic line ("同步失败。" / "传输失败。") and keeps the raw
// error behind a "查看原始错误" toggle or in the console log,
// never pasted verbatim on screen (v0.52.0: run.error /
// transfer error). The prefix strip runs first so a wrapped
// human sentence ("sync: 授权已过期…") still matches.
export function friendlyErrorOrNull(e: unknown): string | null {
  const msg = e instanceof Error ? e.message : String(e)
  const m = msg.replace(/^(app|cache|sync|transfer|storage):\s*/g, '')
  // One-click push (and the other agentapi calls) wrap the Agent's
  // own reply inside the error string, e.g.
  // `agentapi: POST /api/bundles: status 400: {"error":"..."}` —
  // the inner {"error": ...} is already plain language from the
  // Agent, so show it, never the JSON shell or the status code.
  // The Agent's auth middleware answers 401 with exactly
  // "unauthorized": that is a wrong Agent API token, not an
  // expired cloud OAuth session, so it gets its own wording
  // (the generic 401 branch below would mislabel it).
  const inner = extractAgentError(m)
  if (inner !== null) {
    if (inner === 'unauthorized') return 'Agent 令牌不对：检查设置 → Agent 里的 API Token 是否与服务器上 ZY_DRIVE_AGENT_TOKEN 一致。'
    return inner
  }
  if (/mygo\s*:\s*runtime|runtime not found|not in a mygo|mygo runtime|bind|WebView|ipc/i.test(msg) || /Failed to fetch|NetworkError|Load failed/i.test(msg)) {
    return '未能连接到桌面后端。请在 ZyDrive 桌面窗口中打开，不要用浏览器直接访问。'
  }
  // Backend already-humanized Agent token errors (v0.72.71):
  // "Agent「x」拒绝了请求：令牌不对，去设置里核对" is a complete
  // sentence — never let the generic 401 branch below relabel
  // it as an expired cloud-drive OAuth session.
  if (/令牌不对/.test(m)) return m
  if (/auth_expired|unauthorized|401|token expired|session expired|reauthor/i.test(m)) return '授权已过期，请重新授权后再试。'
  // 189 天翼云盘（Phase 5，G7）：驱动直接出中文人话错误（源头
  // 翻译），这里只认它的中文形态——额度错与会话过期都只有 189
  // 一家用这句中文（grep "会话已过期" 只有 cloud189 驱动），
  // 扫码过期同理；匹配到就返回后端自己的那句话，不硬凑通用文案。
  if (/每日.*额度|流量已用完|上传额度已用完/.test(m)) return '今日上传额度已用完，明天再试或换账号/会员。'
  // 会话过期先判：它的后端文案里也有“重新扫码”四个字，
  // 放扫码过期后面会被误判成二维码过期。
  if (/会话已过期/.test(m)) return '会话已过期，请重新扫码登录。'
  if (/扫码.*过期|二维码.*过期|重新扫码/.test(m)) return '扫码已过期，请重新获取二维码。'
  // GPG 解密（v0.69.0）：密码错 / 没钥匙是用户能自己解决的，
  // 给人话，别把 OpenPGP 的英文原样糊到对话框里。
  if (/bad passphrase|incorrect passphrase|passphrase.*(wrong|incorrect|invalid)|密码(错误|不对)/i.test(m)) return '私钥密码不对，请重新输入。'
  if (/no secret key|secret key not found|no private key/i.test(m)) return '没有找到对应的私钥：先在设置 → GPG 私钥里导入，再回来解密。'
  // 重启中断（v0.72.38）：后端启动清理写的就是人话，原样显示，
  // 别落到“同步失败。+原始错误”那条路。
  if (/重启中断/.test(m)) return m
  if (/unknown mount/i.test(m)) return '找不到这个网盘，它可能已被移除。'
  if (/unknown agent/i.test(m)) return '找不到这个 Agent，它可能已被删除。'
  if (/connection refused/i.test(m)) return '连接被拒绝：对方服务没在运行，或地址/端口不对。'
  if (/i\/o timeout|timeout|deadline exceeded/i.test(m)) return '连接超时：网络不通或对方没有响应。'
  if (/no such host/i.test(m)) return '找不到这个主机：检查地址是否写对。'
  // 同步失败具体化（v0.72.38）：运行记录只写“同步失败”太笼统，
  // 常见引擎/网盘错误在这里翻成人话具体原因。后端已是中文人话
  // 的（删除开关/安全闸/冲突选择）原样透传。
  if (/删除未开启|删除安全闸|不能选“保留较新的”/.test(m)) return m
  if (/context canceled|cancelled by user/i.test(m)) return '已取消（已传完的文件保留，下次同步接着来）。'
  if (/429|rate.?limit|too many requests|throttl/i.test(m)) return '被网盘限流了（429）：请求太频繁，等一会儿再同步，或把设置里的扫描并行数调小。'
  if (/quota|storage full|insufficient.*(space|storage)|no space left|disk full/i.test(m)) return '空间不够：目标盘配额已满或本地磁盘没空间了，清理后再同步。'
  if (/too large|file size.*exceed|exceeds.*(limit|size)|413/i.test(m)) return '文件超过这个网盘的单文件大小上限，传不上去。'
  if (/invalid.*name|illegal.*name|name.*not allowed|invalid character/i.test(m)) return '文件名不被目标盘接受（有它不允许的字符或太长），改名后再同步。'
  if (/403|forbidden|permission denied|access denied/i.test(m)) return '没权限（403）：账号对这个文件夹没有写入/删除权限，或分享链接是只读的。'
  if (/already exists|name conflict/i.test(m)) return '目标端已有同名文件/文件夹，冲突了。'
  if (/connection reset|broken pipe|unexpected eof/i.test(m)) return '连接中途断了：网络不稳或对方提前关了连接，重试一次通常能接着传。'
  if (/404|not found|no such file/i.test(m)) return '找不到文件或文件夹（404）：它可能已被删除或移走，刷新后重新同步。'
  return null
}

// extractAgentError pulls the inner {"error": "..."} out of an
// agentapi error string (`... status 400: {"error":"..."}`) and
// returns the human sentence, or null when there is no such
// payload. Takes the LAST match: the innermost reply is the one
// that describes the failure. The captured value is a JSON
// string literal, so JSON.parse unescapes it (a server sentence
// may itself contain quotes).
function extractAgentError(m: string): string | null {
  const re = /\{"error"\s*:\s*"((?:[^"\\]|\\.)*)"\}/g
  let last: RegExpExecArray | null = null
  let cur: RegExpExecArray | null
  while ((cur = re.exec(m)) !== null) last = cur
  if (!last) return null
  try {
    const s = JSON.parse(`"${last[1]}"`) as unknown
    return typeof s === 'string' && s.length > 0 ? s : null
  } catch {
    return null
  }
}

// isMpvMissingError recognises a PlayerPlay failure that means
// "mpv is not installed / not found" (v0.60.0): the caller then
// shows the one-line install guidance instead of the raw engine
// error. Matches on the raw message (before friendlyError
// translation), in either language the backend may use.
export function isMpvMissingError(e: unknown): boolean {
  const msg = e instanceof Error ? e.message : String(e)
  return /mpv/i.test(msg) && /not found|找不到|未找到|没有找到|未安装|no such|lookpath/i.test(msg)
}

// isPlayerCrashExit recognises a PlayerState.exitReason that
// means mpv died on its own (v0.61.0, Phase 3): the backend
// words a normal window close as "播放器窗口已关闭" and a crash
// as "mpv 意外退出（退出码 N）…" — only the latter is shown as
// an error Toast.
export function isPlayerCrashExit(exitReason: string): boolean {
  return /意外退出/.test(exitReason)
}

// inactivePlayerState is the PlayerState the frontend uses when
// nothing is playing (and what api.playerState returns when the
// backend answers null): active=false, everything else at its
// idle value. The Now Playing strip never renders from it —
// App only renders the strip while state.active is true.
function inactivePlayerState(): PlayerState {
  return {
    active: false,
    playing: false,
    mountId: '',
    ref: '',
    name: '',
    position: 0,
    duration: 0,
    buffered: 0,
    speed: 1,
    volume: 80,
    muted: false,
    fullscreen: false,
    onTop: false,
    loop: 'off',
    subtitles: [],
    audios: [],
    audioDevices: [],
    subtitleId: '',
    secondarySubtitleId: '',
    audioId: '',
    audioDeviceId: '',
    pitchCorrection: true,
    kind: '',
    accent: '',
    subtitleDelay: 0,
    audioDelay: 0,
    subtitleSize: 100,
    subtitlePos: 100,
    chapters: [],
    playlist: [],
    playlistPos: 0,
    shuffle: false,
    timer: '',
    timerLeft: 0,
    mpvInstalled: false,
  }
}

// v0.21.0 跨盘搜索的返回形状是 mygo.ts 生成的
// SearchGroup / SearchAllResult（internal/app/bind.go），
// 与后端同一份定义，不在这里另声明——以前直调
// mygo-runtime bind 是因为当时 mygo.ts 还没重生成；
// 生成代码里的 searchAll / setMountSearchLive 就是同一
// 个 mygo-runtime bind 机制（同名方法、同一调用），
// 所以现在改回 DesktopService 直接调用，行为完全一致，
// 且 visual-check 桩按方法名拦截，两边都走得通。

/** SideSel is one side of a sync job as the UI holds it. */
export interface SideSel {
  /** mount id, or 'local' for a local folder */
  mountId: string
  /** driver ref; for local sides a 'local://<abs path>' ref */
  ref: string
  /** human label, e.g. 'DisplayName / path' or '本地 /abs/path' */
  label: string
  /** Multi-selected entries on this side (batch creation): each is
      a driver ref (or 'local://<abs path>' for local sides). A
      folder entry is recursive — it contains all its contents.
      Empty or absent = no multi-select; the single sync root
      (ref) rules. One entry per job at creation time (SyncJob is
      single-source / single-target), so a batch is N jobs. */
  multi?: { ref: string; label: string; isDir?: boolean }[]
  /** True when the user has explicitly chosen something on this
      side: a clicked row, a folder entered by double-click, a
      local path typed in, or multi-selected entries. False (or
      absent) = untouched at the mount root — the ref is only the
      default root, not a choice. DualPane owns this signal; the
      editor gates its auto-preview on it, so a fresh editor does
      not scan two whole drive roots on mount. */
  picked?: boolean
}

export const api = {
  health: () => get<{ ok: boolean; version: string }>('/api/health'),
  listMounts: async () => nonNull(await DesktopService.listMounts()),
  mountQuotas: async () => nonNull(await DesktopService.mountQuotas()),
  // v0.40.0: saved-mount summaries for the sidebar loading
  // skeletons — one cheap SQLite read at startup, no providers.
  mountSummaries: async () => nonNull(await DesktopService.mountSummaries()),
  browse: async (mountID: string, ref: string) => nonNull(await DesktopService.browse(mountID, ref)),
  // v0.43.0: per-mount remembered browse directory (app.db).
  // getBrowseState returns null for the root (no row, or the
  // remembered directory is provably gone); setBrowseState is
  // fire-and-forget — a failed write must never disturb
  // browsing, so callers void it with a catch.
  getBrowseState: (mountID: string) => DesktopService.getBrowseState(mountID),
  setBrowseState: (mountID: string, ref: string, path: string) => DesktopService.setBrowseState(mountID, ref, path),
  getLastActiveMount: () => DesktopService.getLastActiveMount(),
  setLastActiveMount: (mountID: string) => DesktopService.setLastActiveMount(mountID),
  // v0.22.0: cache-only read for browse.refreshed events — the
  // cache is already fresh when the event fires, and calling
  // browse() here would spawn another background refresh whose
  // event would reload again (unbounded refresh loop).
  browseCached: async (mountID: string, ref: string) => nonNull(await DesktopService.browseCached(mountID, ref)),
  search: (mountID: string, query: string, signal?: AbortSignal) =>
    signal ? DesktopService.search.with({ signal })(mountID, query) : DesktopService.search(mountID, query),
  // v0.21.0 跨盘搜索（roadmap §21）：一次搜全部挂载的盘，
  // 结果按盘分组。走 mygo.ts 生成的 DesktopService.searchAll
  // / .setMountSearchLive（与上面其它 bind 同一机制）。
  // 字段含义：source 是这组结果的实际来源（live = 各家实时
  // 搜索，local = 本地文件名索引，可能不全）；rateLimited
  // 是该盘触发了限流（429），实时搜索已停，只剩本地结果。
  // signal（#15，v0.25.0）：mygo 的 bind 支持 .with({signal})，
  // abort 会取消 Go 方法的 context——改查询词、切目录、关
  // 对话框时在途搜索是真的被取消，而不只是不显示结果。
  searchAll: async (query: string, signal?: AbortSignal) =>
    nonNullOne(await (signal ? DesktopService.searchAll.with({ signal })(query) : DesktopService.searchAll(query))),
  setMountSearchLive: (mountId: string, enabled: boolean) => DesktopService.setMountSearchLive(mountId, enabled),
  previewSync: (job: SyncJob) => DesktopService.previewSync(job),
  runSync: (job: SyncJob, plan: Plan) => DesktopService.runSync(job, plan),
  // v0.72.33: 开始即建任务（扫描/比对/传输都在任务内），
  // plan 为刚预览的新鲜计划时复用、null 时任务内自己扫。
  startSync: (job: SyncJob, plan: Plan | null, requireDeleteConfirm: boolean) =>
    DesktopService.startSync(job, plan, requireDeleteConfirm),
  resolveSyncConfirm: (jobId: string, choice: string) => DesktopService.resolveSyncConfirm(jobId, choice),
  // v0.72.37: 面板内暂停/恢复/取消正在跑的同步任务。
  controlSyncJob: (jobId: string, action: string) => DesktopService.controlSyncJob(jobId, action),
  // v0.20.0: the effective delete policy for a job (per-job
  // override + global default + gate thresholds), read live for
  // the safety-gate dialog — the frontend never recomputes it.
  deletePolicyForJob: (job: SyncJob) => DesktopService.deletePolicyForJob(job),
  transfers: async () => nonNull(await DesktopService.transfers()),
  // 本日 / 本周已完成传输总量（transfer dock 统计行；口径见
  // docs/transfer-stats.md）。后端读不到数时返回全 0，不抛错。
  transferStats: async (): Promise<TransferStats> => (await DesktopService.transferStats()) ?? { dayStart: '', weekStart: '', todayUpload: 0, todayDownload: 0, todayCopy: 0, weekUpload: 0, weekDownload: 0, weekCopy: 0 },
  uploadFiles: async (mountID: string, ref: string, paths: string[]): Promise<{ transfers: Transfer[]; skipped: UploadSkipped[]; excluded: number }> => {
    const r = await DesktopService.uploadFiles(mountID, ref, paths)
    if (!r) return { transfers: [], skipped: [], excluded: 0 }
    return { transfers: nonNull(r.transfers), skipped: nonNull(r.skipped), excluded: r.excluded ?? 0 }
  },
  // V0.15.0: native file picker (mygo.Dialog.Open via the Go hook).
  // Returns the chosen absolute paths, or [] when the user cancels.
  // Null from the binding means the backend produced nothing.
  pickFiles: async () => (await DesktopService.pickFiles()) ?? [],
  // v0.32.0: native folder picker (Directory: true, Multiple:
  // true) — the "上传文件夹" header button. Same []-on-cancel
  // contract as pickFiles; the chosen folders go through the
  // same UploadTargetDialog + UploadFiles flow as files.
  pickFolders: async () => (await DesktopService.pickFolders()) ?? [],
  // v0.32.0: recycle bin (only Drive + OneDrive implement
  // TrashLister, Caps.supportsTrashList). Refs are the display
  // refs the listing returned — the backend maps them to the
  // stable key itself, so the UI passes them back verbatim.
  listTrash: async (mountID: string) => (await DesktopService.listTrash(mountID)) ?? [],
  restoreTrash: (mountID: string, ref: string) => DesktopService.restoreTrash(mountID, ref),
  deleteTrashForever: (mountID: string, ref: string) => DesktopService.deleteTrashForever(mountID, ref),
  // v0.53.0: empty the whole recycle bin at once; returns how
  // many items were deleted.
  emptyTrash: (mountID: string) => DesktopService.emptyTrash(mountID),
  // v0.32.0: local favorites (this machine only, never synced).
  // Same display-ref contract as trash: pass node.ref verbatim.
  favorite: (mountID: string, ref: string) => DesktopService.favorite(mountID, ref),
  unfavorite: (mountID: string, ref: string) => DesktopService.unfavorite(mountID, ref),
  isFavorite: (mountID: string, ref: string) => DesktopService.isFavorite(mountID, ref),
  listFavorites: async () => (await DesktopService.listFavorites()) ?? [],
  cleanupInvalidFavorites: () => DesktopService.cleanupInvalidFavorites(),
  // v0.32.0: local recents — only touches the user made by hand
  // (open / preview from the UI; upload / download / rename are
  // recorded by the backend). Best-effort from the UI: a failed
  // record never surfaces an error, it just means no row.
  recordRecent: (mountID: string, ref: string, name: string, kind: string, size: number, isDir: boolean) =>
    DesktopService.recordRecent(mountID, ref, name, kind, size, isDir),
  listRecents: async () => (await DesktopService.listRecents()) ?? [],
  cleanupInvalidRecents: () => DesktopService.cleanupInvalidRecents(),
  // v0.53.0: remove one recent row (ref is the stored ref
  // ListRecents returned).
  removeRecent: (mountID: string, ref: string) => DesktopService.removeRecent(mountID, ref),
  listAgents: async () => nonNull(await DesktopService.listAgents()),
  agentStatus: () => DesktopService.agentStatus(),
  validateJob: (job: SyncJob) => DesktopService.validateJob(job),
  listSyncJobs: async () => nonNull(await DesktopService.listSyncJobs()),
  saveSyncJob: (job: SyncJob) => DesktopService.saveSyncJob(job),
  deleteSyncJob: (id: string) => DesktopService.deleteSyncJob(id),
  saveAgent: (ag: Agent) => DesktopService.saveAgent(ag),
  removeAgent: (id: string) => DesktopService.removeAgent(id),
  setDefaultAgent: (id: string) => DesktopService.setDefaultAgent(id),
  testAgent: (id: string) => DesktopService.testAgent(id),
  // v0.72.70 Agent Dashboard
  agentDashboardCards: async () => nonNull(await DesktopService.agentDashboardCards()),
  agentSystem: async (id: string) => nonNullOne(await DesktopService.agentSystem(id)),
  agentJobs: async (id: string) => nonNull(await DesktopService.agentJobs(id)),
  agentJobRun: (id: string, jobID: string) => DesktopService.agentJobRun(id, jobID),
  agentJobStop: (id: string, jobID: string) => DesktopService.agentJobStop(id, jobID),
  agentJobDelete: (id: string, jobID: string) => DesktopService.agentJobDelete(id, jobID),
  agentSpeedTest: async (id: string) => nonNullOne(await DesktopService.agentSpeedTest(id)),
  agentUpdate: async (id: string, binaryPath: string, version: string) =>
    nonNullOne(await DesktopService.agentUpdate(id, binaryPath, version)),
  agentRollback: async (id: string) => nonNullOne(await DesktopService.agentRollback(id)),
  agentCheckGitHubUpdate: async (id: string) =>
    nonNullOne(await DesktopService.agentCheckGitHubUpdate(id)),
  agentUpdateFromGitHub: async (id: string) =>
    nonNullOne(await DesktopService.agentUpdateFromGitHub(id)),
  checkDesktopUpdate: async () => nonNullOne(await DesktopService.checkDesktopUpdate()),
  updateMountGroup: (id: string, group: string) => DesktopService.updateMountGroup(id, group),
  updateMountMeta: (id: string, displayName: string, group: string) => DesktopService.updateMountMeta(id, displayName, group),
  moveMount: (id: string, group: string, index: number) => DesktopService.moveMount(id, group, index),
  updateMountRoot: (id: string, bucket: string, prefix: string) => DesktopService.updateMountRoot(id, bucket, prefix),
  mkdir: (mountID: string, ref: string) => DesktopService.mkdir(mountID, ref),
  addMount: (input: AddMountInput) => DesktopService.addMount(input),
  removeMount: (id: string) => DesktopService.removeMount(id),
  testMountConfig: (input: AddMountInput) => DesktopService.testMountConfig(input),
  testMount: (id: string) => DesktopService.testMount(id),
  beginOAuth: (provider: ProviderKind, clientID: string, region = '') => DesktopService.beginOAuth(provider, clientID, region),
  pollOAuthCallback: (state: string) => DesktopService.pollOAuthCallback(state),
  cancelOAuth: (state: string) => DesktopService.cancelOAuth(state),
  // 189 天翼云盘扫码 / 密码登录（Phase 5 向导）：后端返回的
  // loginID 是单次交接 id（G5），token 永不经过前端；扫码的
  // uuid 由前端画成二维码（`qrcode` 包），密码的 -133 短信
  // 分支走 SubmitCloud189SMSCode。null 返回按 bug 处理。
  beginCloud189QRCode: async (proxyRef = '') => nonNullOne(await DesktopService.beginCloud189QRCode(proxyRef)),
  pollCloud189QRCode: (loginID: string) => DesktopService.pollCloud189QRCode(loginID),
  cancelCloud189QRCode: (loginID: string) => DesktopService.cancelCloud189QRCode(loginID),
  beginCloud189PasswordLogin: async (account: string, password: string, proxyRef = '') =>
    nonNullOne(await DesktopService.beginCloud189PasswordLogin(account, password, proxyRef)),
  submitCloud189SMSCode: (loginID: string, code: string) => DesktopService.submitCloud189SMSCode(loginID, code),
  // 189 家庭云（Phase 7，免费功能）：从已有个人云挂载创建
  // 家庭云挂载（不重新登录），以及家庭云→个人云服务端转存
  // （同名文件保留双方、不覆盖）。null 返回按 bug 处理。
  listCloud189Families: async (sourceMountID: string) => (await DesktopService.listCloud189Families(sourceMountID)) ?? [],
  addCloud189FamilyMount: async (sourceMountID: string, familyID: string) =>
    nonNullOne(await DesktopService.addCloud189FamilyMount(sourceMountID, familyID)),
  transferCloud189FamilyToPersonal: (familyMountID: string, srcRef: string, dstRef: string) =>
    DesktopService.transferCloud189FamilyToPersonal(familyMountID, srcRef, dstRef),
  builtinOAuthClientID: (provider: ProviderKind) => DesktopService.builtinOAuthClientID(provider),
  // The user's OWN OAuth app for a provider (separate store,
  // custom-oauth-clients.json) — never the builtin. The secret,
  // when saved, comes back in memory only, for the wizard to
  // pass to the exchange; the frontend never persists it.
  getCustomOAuthApp: (provider: ProviderKind) => DesktopService.getCustomOAuthApp(provider),
  saveCustomOAuthApp: (provider: ProviderKind, clientID: string, clientSecret: string) =>
    DesktopService.saveCustomOAuthApp(provider, clientID, clientSecret),
  deleteCustomOAuthApp: (provider: ProviderKind) => DesktopService.deleteCustomOAuthApp(provider),
  // v0.18.0: the exchange travels through the wizard's chosen
  // per-mount proxy (7th arg): "" follows the global setting,
  // "direct" goes direct, an id uses that proxy-list entry.
  exchangeOAuthCode: (provider: ProviderKind, clientID: string, clientSecret: string, code: string, state: string, tokenURL: string, proxyRef = '') =>
    DesktopService.exchangeOAuthCode(provider, clientID, clientSecret, code, state, tokenURL, proxyRef),
  getSettings: () => DesktopService.getSettings(),
  saveSettings: (s: Settings) => DesktopService.saveSettings(s),
  // V0.9.0: in-place re-authorization (same mount, new credentials),
  // Drime workspace picker, batch transfer, Agent run control.
  updateMountCredentials: (id: string, input: AddMountInput) => DesktopService.updateMountCredentials(id, input),
  listDrimeWorkspaces: async (accessToken: string) => nonNull(await DesktopService.listDrimeWorkspaces(accessToken)),
  listS3Buckets: async (input: AddMountInput) => nonNull(await DesktopService.listS3Buckets(input)),
  batchDownload: (mountID: string, refs: string[], destDir: string) => DesktopService.batchDownload(mountID, refs, destDir),
  batchCopy: (srcMount: string, refs: string[], dstMount: string, dstRef: string) =>
    DesktopService.batchCopy(srcMount, refs, dstMount, dstRef),
  // V0.10.0 file operations (right-click menu): delete, rename,
  // move. All return per-item results; callers null-check like
  // batchDownload/batchCopy (a null return means the backend
  // produced nothing, which is a bug, not an empty result).
  deleteNodes: (mountID: string, refs: string[]) => DesktopService.deleteNodes(mountID, refs),
  renameNode: (mountID: string, srcRef: string, newName: string) => DesktopService.renameNode(mountID, srcRef, newName),
  moveNodes: (srcMount: string, refs: string[], dstMount: string, dstRef: string) =>
    DesktopService.moveNodes(srcMount, refs, dstMount, dstRef),
  // V0.12.0 file history: list versions (oldest first; each node
  // carries its version id in extra.versionId) and restore one as
  // the new head. Only mounts with caps.supportsVersions offer this.
  listVersions: async (mountID: string, ref: string) => nonNull(await DesktopService.listVersions(mountID, ref)),
  restoreVersion: (mountID: string, ref: string, versionID: string) =>
    DesktopService.restoreVersion(mountID, ref, versionID),
  // v0.22.0 分享与预签名直链：走 mygo.ts 生成的
  // DesktopService.shareLink / .revokeShare / .presignedURL
  // （internal/app/share.go + bind.go）。返回形状与后端
  // 同一份定义：ShareLink {url, expiresAt, canRevoke}、
  // PresignedLink {url, expiresAt}；expiresAt 为空 = 无有效期。
  shareLink: async (mountID: string, ref: string) => nonNullOne(await DesktopService.shareLink(mountID, ref)),
  // v0.72.19 图床试点（OneDrive）：直链 URL，可嵌 <img>/Markdown。
  imageHostLink: async (mountID: string, ref: string) => nonNullOne(await DesktopService.imageHostLink(mountID, ref)),
  // v0.72.20 图床页面（v0.72.21 目标文件夹可指定）：图片字节
  // base64 上传到挂载的 folderRef（空 = 根目录）并生成直链。
  imageHostUpload: async (mountID: string, folderRef: string, name: string, dataBase64: string, expireDays = 0) =>
    nonNullOne(await DesktopService.imageHostUpload(mountID, folderRef, name, dataBase64, expireDays)),
  // v0.72.24 图床链接记录：全部历史（新到旧）、删记录（不撤销
  // 分享）、撤销某条记录的分享（记录保留并标记已失效）。
  listImageHostRecords: async () => nonNull(await DesktopService.listImageHostRecords()),
  deleteImageHostRecord: (id: string) => DesktopService.deleteImageHostRecord(id),
  revokeImageHostRecord: (id: string) => DesktopService.revokeImageHostRecord(id),
  revokeShare: (mountID: string, ref: string) => DesktopService.revokeShare(mountID, ref),
  presignedUrl: async (mountID: string, ref: string) => nonNullOne(await DesktopService.presignedURL(mountID, ref)),
  // v0.26.0 分享页：列出一个网盘上的全部分享链接。只在
  // caps.supportsShareList 的盘上调（Dropbox / pCloud）；其
  // 他盘调了后端也会拒绝，前端不给这个机会。
  listShares: async (mountID: string) => (await DesktopService.listShares(mountID)) ?? [],
  retryTransfer: (id: string) => DesktopService.retryTransfer(id),
  // v0.53.0: cancel one queued or running transfer.
  cancelTransfer: (id: string) => DesktopService.cancelTransfer(id),
  retryFailedTransfers: () => DesktopService.retryFailedTransfers(),
  pushJobToAgent: (jobID: string) => DesktopService.pushJobToAgent(jobID),
  // v0.34.0 一键推送：把一个任务的分包（任务配置 + 用到的
  // 网盘凭证，明文 JSON）经 SSH 隧道直接推到 Agent，不用文件、
  // 不用口令。Agent 未启动 / 令牌不对时后端返回人话错误，
  // 由 friendlyError 把内层 {"error": ...} 剥出来显示。
  pushTaskBundleToAgent: (jobID: string) => DesktopService.pushTaskBundleToAgent(jobID),
  triggerAgentJob: (jobID: string) => DesktopService.triggerAgentJob(jobID),
  triggerAgentJobIncremental: (jobID: string) => DesktopService.triggerAgentJobIncremental(jobID),
  startSyncIncremental: (job: SyncJob) => DesktopService.startSyncIncremental(job),
  listJobRuns: async (jobID: string) => nonNull(await DesktopService.listJobRuns(jobID)),
  getJobRunDetail: (jobID: string, runID: string) => DesktopService.getJobRunDetail(jobID, runID),
  // v0.44.0: live progress of every sync job, one call — the
  // sync page polls it every 10s for the "立即同步" running
  // state and the live progress line under a running record.
  listJobProgress: async () => nonNull(await DesktopService.listJobProgress()),
  exportAgentBundle: (agentID: string, passphrase: string) => DesktopService.exportAgentBundle(agentID, passphrase),
  exportAgentTaskBundle: (agentID: string, jobID: string, passphrase: string) => DesktopService.exportAgentTaskBundle(agentID, jobID, passphrase),
  saveAgentToken: (agentID: string, token: string) => DesktopService.saveAgentToken(agentID, token),
  // V0.9.1 file preview: in-app URL / text head for the renderable
  // tier, system-app open + reveal for the rest, cache info/clear
  // for Settings → 缓存. previewURL/previewText return null only
  // when the backend returns nothing (a bug) — errors surface as
  // thrown errors, like every other call here.
  previewURL: async (mountID: string, ref: string) => nonNullOne(await DesktopService.previewURL(mountID, ref)),
  previewText: async (mountID: string, ref: string) => nonNullOne(await DesktopService.previewText(mountID, ref)),
  openWithSystemApp: (mountID: string, ref: string) => DesktopService.openWithSystemApp(mountID, ref),
  revealInFinder: (mountID: string, ref: string) => DesktopService.revealInFinder(mountID, ref),
  previewCacheInfo: async () => nonNullOne(await DesktopService.previewCacheInfo()),
  clearPreviewCache: async () => nonNullOne(await DesktopService.clearPreviewCache()),
  // Settings → 网络: what the OS has configured (for display),
  // and a one-shot connectivity test through the current setup.
  // v0.18.0: testProxy takes the target URL + which proxy to
  // test ("": global setting, "direct": direct, id: that entry).
  getSystemProxy: () => DesktopService.getSystemProxy(),
  testProxy: (url: string, proxyRef: string) => DesktopService.testProxy(url, proxyRef),
  // v0.29.0: test an unsaved proxy from the add/edit dialog —
  // same one-shot test, but the address is typed, not a saved id.
  testProxyAddress: (url: string, proxyType: string, addr: string) => DesktopService.testProxyAddress(url, proxyType, addr),
  // v0.18.0: per-mount proxy list + async startup mount load.
  mountsLoading: () => DesktopService.mountsLoading(),
  listProxies: async () => (await DesktopService.listProxies()) ?? [],
  saveProxy: (p: ProxyEntry) => DesktopService.saveProxy(p),
  deleteProxy: (id: string) => DesktopService.deleteProxy(id),
  updateMountProxy: (id: string, proxyRef: string) => DesktopService.updateMountProxy(id, proxyRef),
  checkDownloadDir: (path: string) => DesktopService.checkDownloadDir(path),
  getOpenAtLogin: () => DesktopService.getOpenAtLogin(),
  setOpenAtLogin: (on: boolean) => DesktopService.setOpenAtLogin(on),
  getVersions: () => DesktopService.getVersions(),
  // v0.60.0: builtin player (mpv sub-process, see
  // docs/mpv-player-design.md §12). The ZyDrive window only
  // starts/stops playback and polls state — all in-player
  // controls live in the mpv window's zy-osc script. playerState
  // returns an inactive default when the backend answers null
  // (nothing playing yet / backend predates the player): the
  // caller never has to null-check the snapshot.
  playerPlay: (mountID: string, ref: string, dirRef: string, resume: boolean) =>
    DesktopService.playerPlay(mountID, ref, dirRef, resume),
  playerPlayAt: (mountID: string, ref: string, dirRef: string, positionSec: number) =>
    DesktopService.playerPlayAt(mountID, ref, dirRef, positionSec),
  playerPause: () => DesktopService.playerPause(),
  playerResume: () => DesktopService.playerResume(),
  playerStop: () => DesktopService.playerStop(),
  playerSeek: (seconds: number) => DesktopService.playerSeek(seconds),
  playerState: async (): Promise<PlayerState> => {
    const s = await DesktopService.playerState()
    return s ?? inactivePlayerState()
  },
  playerResumeInfo: (mountID: string, ref: string) => DesktopService.playerResumeInfo(mountID, ref),
  playerWatchList: async (): Promise<PlayerWatchItem[]> => (await DesktopService.playerWatchList()) ?? [],
  playerBringToFront: () => DesktopService.playerBringToFront(),
  playerMpvStatus: async (): Promise<PlayerMpvStatus | null> => await DesktopService.playerMpvStatus(),
  // v0.62.0 (M1 music player): the audio session + queue
  // controls. The binds are hand-added in mygo.ts until the
  // backend M1 lands and `mygo generate` rewrites them — the
  // call shapes are identical either way, so these wrappers do
  // not change on regeneration.
  playerPlayAudio: (mountID: string, ref: string, dirRef: string, resume: boolean) =>
    DesktopService.playerPlayAudio(mountID, ref, dirRef, resume),
  // v0.72.9: embedded album art (data URL, '' when none).
  audioCover: async (mountID: string, ref: string): Promise<string> => (await DesktopService.audioCover(mountID, ref))?.dataUrl ?? '',
  playerLyrics: async (mountID: string, ref: string): Promise<LyricLine[]> => (await DesktopService.playerLyrics(mountID, ref)) ?? [],
  playerMoveInPlaylist: (from: number, to: number) => DesktopService.playerMoveInPlaylist(from, to),
  playerNext: () => DesktopService.playerNext(),
  playerPrev: () => DesktopService.playerPrev(),
  playerPlayIndex: (n: number) => DesktopService.playerPlayIndex(n),
  playerShuffle: (on: boolean) => DesktopService.playerShuffle(on),
  playerRemoveFromPlaylist: (n: number) => DesktopService.playerRemoveFromPlaylist(n),
  playerClearPlaylist: () => DesktopService.playerClearPlaylist(),
  playerSetLoop: (mode: string) => DesktopService.playerSetLoop(mode),
  playerSetVolume: (v: number) => DesktopService.playerSetVolume(v),
  playerSetMuted: (muted: boolean) => DesktopService.playerSetMuted(muted),
  playerSetAudioDevice: (id: string) => DesktopService.playerSetAudioDevice(id),
  // v0.62.0 (M2 music visualizer): the ffmpeg sidecars — start
  // (only while the visualizer or the VU style is open),
  // stop, and the 100ms poll for levels + spectrum.
  playerVisualizerStart: () => DesktopService.playerVisualizerStart(),
  playerVisualizerStop: () => DesktopService.playerVisualizerStop(),
  playerVisualizerState: async (): Promise<VisualizerState> => await DesktopService.playerVisualizerState(),
  // v0.19.0: FUSE 挂载 ~/ZyDrive — 开关、卷状态、缓存、退出。
  // GetMountStatus / GetMountExitState 返回非指针（后端直接给
  // 值，null 只表示没接上后端）；其余返回指针 + error，null
  // 是后端没返回数据，按 bug 处理。
  getMountStatus: () => DesktopService.getMountStatus(),
  setMountEnabled: (mountID: string, enabled: boolean) => DesktopService.setMountEnabled(mountID, enabled),
  // Finder 挂载（File Provider，v0.73.0）
  getFPStatus: () => DesktopService.getFPStatus(),
  setFPEnabled: (mountID: string, enabled: boolean) => DesktopService.setFPEnabled(mountID, enabled),
  getFPHelperStatus: () => DesktopService.getFPHelperStatus(),
  setFPHelperEnabled: (enabled: boolean) => DesktopService.setFPHelperEnabled(enabled),
  clearFPCache: (mountID: string) => DesktopService.clearFPCache(mountID),
  resetFPData: () => DesktopService.resetFPData(),
  revealFPDomainInFinder: (mountID: string) => DesktopService.revealFPDomainInFinder(mountID),
  deleteFPLocalCopies: (mountID: string) => DesktopService.deleteFPLocalCopies(mountID),
  retryMount: (mountID: string) => DesktopService.retryMount(mountID),
  // Pro 激活（v0.73.5）：公开构建 licenseStatus 返回
  // state=unavailable，三个动作返回「此构建不含 Pro 激活」。
  licenseStatus: async (): Promise<ProStatus> => nonNullOne(await DesktopService.licenseStatus()),
  activateLicense: async (ticket: string): Promise<ProStatus> => nonNullOne(await DesktopService.activateLicense(ticket)),
  deactivateLicense: async (): Promise<ProStatus> => nonNullOne(await DesktopService.deactivateLicense()),
  refreshLicense: async (): Promise<ProStatus> => nonNullOne(await DesktopService.refreshLicense()),
  getMountCacheInfo: async () => nonNullOne(await DesktopService.getMountCacheInfo()),
  clearMountCache: async () => nonNullOne(await DesktopService.clearMountCache()),
  getMountExitState: () => DesktopService.getMountExitState(),
  flushMountDirty: async () => nonNullOne(await DesktopService.flushMountDirty()),
  confirmExit: (quit: boolean) => DesktopService.confirmExit(quit),
  // v0.69.0: GPG 内置私钥解密。私钥加密存在本机（master.key
  // 体系），解锁状态与记住时长由后端管；前端只负责选钥与
  // 输密码。inspectGPG 只读文件头识别收件人，不下载整文件。
  listGPGKeys: async () => nonNull(await DesktopService.listGPGKeys()),
  importGPGKeyFile: async (path: string): Promise<GPGImportResult> => {
    const r = nonNullOne(await DesktopService.importGPGKeyFile(path))
    return { imported: nonNull(r.imported), skipped: r.skipped ?? [] }
  },
  importGPGKeyText: async (text: string): Promise<GPGImportResult> => {
    const r = nonNullOne(await DesktopService.importGPGKeyText(text))
    return { imported: nonNull(r.imported), skipped: r.skipped ?? [] }
  },
  deleteGPGKey: (id: string) => DesktopService.deleteGPGKey(id),
  renameGPGKey: (id: string, label: string) => DesktopService.renameGPGKey(id, label),
  setDefaultGPGKey: (id: string) => DesktopService.setDefaultGPGKey(id),
  // rememberMinutes: 0=不记住（本次）15/60=分钟 -1=直到退出。
  unlockGPGKey: (id: string, passphrase: string, rememberMinutes: number) =>
    DesktopService.unlockGPGKey(id, passphrase, rememberMinutes),
  lockGPGKey: (id: string) => DesktopService.lockGPGKey(id),
  inspectGPG: async (mountID: string, ref: string): Promise<GPGInspectResult> =>
    nonNullOne(await DesktopService.inspectGPG(mountID, ref)),
  decryptDownload: (mountID: string, items: GPGDecryptItem[], destDir: string) =>
    DesktopService.decryptDownload(mountID, items, destDir),
  decryptLocalFile: (path: string, destDir: string, keyId: string, passphrase: string, rememberMinutes: number) =>
    DesktopService.decryptLocalFile(path, destDir, keyId, passphrase, rememberMinutes),
  // v0.70.0: 端到端加密保险库（docs/e2e-vault-design.md）。
  // 口令 / 恢复码只经这里传给后端，不落盘、不进日志。
  listVaults: async (): Promise<VaultInfo[]> =>
    nonNull(await DesktopService.listVaults()),
  createVault: async (input: CreateVaultInput): Promise<CreateVaultResult> => {
    const r = nonNullOne(await DesktopService.createVault(input))
    return { vault: nonNullOne(r.vault), recoveryCode: r.recoveryCode }
  },
  addExistingVault: async (input: AddExistingVaultInput): Promise<VaultInfo> =>
    nonNullOne(await DesktopService.addExistingVault(input)),
  // useRecovery=true 时 secret 是恢复码，否则是口令；错了后
  // 端抛人话错误，解锁对话框原地显示、留在原地重试。
  unlockVault: (id: string, secret: string, useRecovery: boolean): Promise<void> =>
    DesktopService.unlockVault(id, secret, useRecovery),
  lockVault: (id: string): Promise<void> => DesktopService.lockVault(id),
  // 只删本地登记，网盘上的保险库文件夹不动。
  removeVault: (id: string): Promise<void> => DesktopService.removeVault(id),
  changeVaultPassphrase: (id: string, oldPass: string, newPass: string): Promise<void> =>
    DesktopService.changeVaultPassphrase(id, oldPass, newPass),
  regenerateVaultRecoveryCode: async (id: string, passphrase: string): Promise<string> =>
    nonNullOne(await DesktopService.regenerateVaultRecoveryCode(id, passphrase)),
}
