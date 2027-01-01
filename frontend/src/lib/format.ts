// SPDX-License-Identifier: MIT
// Formatting helpers — one place, so sizes and times look the same
// on every page. No mock values live here: -1 means "unknown" (dirs).

export function formatSize(size: number): string {
  if (size < 0) return '—'
  if (size === 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = size
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v >= 100 ? Math.round(v) : v.toFixed(1)} ${units[i]}`
}

export function formatSpeed(bps: number): string {
  if (bps <= 0) return ''
  return `${formatSize(bps)}/s`
}

// formatDurationSecs renders a duration in seconds the way the
// sync page shows it (v0.48.0): "45 秒", "3 分 20 秒",
// "1 小时 5 分". Sub-second rounds to 0 秒; the caller decides
// whether to show "不到 1 秒" instead. Days collapse into hours
// ("25 小时 10 分") — a sync running longer than a day shows its
// hours, not a day count nobody reads.
export function formatDurationSecs(secs: number): string {
  const s = Math.max(0, Math.floor(secs))
  if (s < 60) return `${s} 秒`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m} 分 ${s % 60} 秒`
  const h = Math.floor(m / 60)
  return `${h} 小时 ${m % 60} 分`
}

// formatClockSecs renders a playback position the way the player
// shows it (v0.60.0, mpv-player-design §8/§10): "12:34" under
// an hour, "2:35:10" above it — the clock form, not the "12 分
// 34 秒" form formatDurationSecs uses for sync runs.
export function formatClockSecs(secs: number): string {
  const s = Math.max(0, Math.floor(secs))
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  const ss = s % 60
  const mm = m < 10 ? `0${m}` : `${m}`
  const s2 = ss < 10 ? `0${ss}` : `${ss}`
  return h > 0 ? `${h}:${mm}:${s2}` : `${m}:${s2}`
}

// formatQuotaSize renders a quota number in GB/TB with exactly one
// decimal ("291.0 GB", "1.0 TB"). Smaller values fall back to
// formatSize; negative means unknown.
export function formatQuotaSize(bytes: number): string {
  if (bytes < 0) return '—'
  const GB = 1024 ** 3
  const TB = 1024 ** 4
  if (bytes >= TB) return `${(bytes / TB).toFixed(1)} TB`
  if (bytes >= GB) return `${(bytes / GB).toFixed(1)} GB`
  return formatSize(bytes)
}

// formatQuotaAbbrev — 侧栏第二行容量缩写（批3）：「8.1G」
// 「291G」「1.2T」，单位只留一位字母；数值不四舍五入到假
// （一位小数，整数去 .0，≥100 取整——与 formatQuotaSize 的
// 一位小数同口径，悬停 title 仍是全文数字）。小于 1GB 走
// formatSize 去空格（「512MB」→「512M」）。
function quotaAbbrevNum(v: number): string {
  if (v >= 100) return String(Math.round(v))
  const t = v.toFixed(1)
  return t.endsWith('.0') ? t.slice(0, -2) : t
}
export function formatQuotaAbbrev(bytes: number): string {
  if (bytes < 0) return '—'
  const GB = 1024 ** 3
  const TB = 1024 ** 4
  if (bytes >= TB) return `${quotaAbbrevNum(bytes / TB)}T`
  if (bytes >= GB) return `${quotaAbbrevNum(bytes / GB)}G`
  return formatSize(bytes).replace(/\s*([KMGT])B$/, '$1')
}

// formatQuotaPair — 已用/总量一对缩写：同单位合并尾字母
// （「8.1/10G」「291/512G」），跨单位各带（「820G/2T」，
// 不把 820G 写成 0.8T 丢精度）。
export function formatQuotaPair(used: number, total: number): string {
  const GB = 1024 ** 3
  const TB = 1024 ** 4
  const unitOf = (b: number) => (b >= TB ? 'T' : b >= GB ? 'G' : '')
  const uu = unitOf(used)
  const tu = unitOf(total)
  if (uu && uu === tu) {
    const div = tu === 'T' ? TB : GB
    return `${quotaAbbrevNum(used / div)}/${quotaAbbrevNum(total / div)}${tu}`
  }
  return `${formatQuotaAbbrev(used)}/${formatQuotaAbbrev(total)}`
}

// parseValidTime — the one gate every time display goes through.
// Drivers that cannot report a time leave ModTime at the Go zero
// value, which serialises as "0001-01-01T00:00:00Z" and would
// otherwise render as the nonsense "1-01-01 08:05" (the LMT offset
// of the local zone in year 1). Zero / unparsable / empty all mean
// "unknown" and display as '—', never an invented date.
export function hasValidTime(iso?: string | null): boolean {
  return parseValidTime(iso) !== null
}

function parseValidTime(iso?: string | null): Date | null {
  if (!iso) return null
  const d = new Date(iso)
  if (Number.isNaN(d.getTime()) || d.getFullYear() <= 1) return null
  return d
}

export function formatTime(iso?: string | null): string {
  const d = parseValidTime(iso)
  if (!d) return '—'
  const pad = (n: number) => String(n).padStart(2, '0')
  const hhmm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  // 今天 / 昨天用相对文案（Finder 习惯），更早的还是绝对日期。
  // 全站统一用这一个函数，表格、网格、详情、传输记录一起受益。
  const startOf = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime()
  const diffDays = Math.round((startOf(new Date()) - startOf(d)) / 86400000)
  if (diffDays === 0) return `今天 ${hhmm}`
  if (diffDays === 1) return `昨天 ${hhmm}`
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hhmm}`
}

export function formatDate(iso?: string | null): string {
  const d = parseValidTime(iso)
  if (!d) return '—'
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
}

// formatRelativeTime renders a "last opened" instant the way the
// recents page shows it (v0.32.0): minutes ago while it is fresh
// ("3 分钟前"), today / yesterday with the clock after that
// ("昨天 14:20"), older dates as "11月29日 21:12" (this year) or
// a full date. Future / unparsable values fall back to formatTime.
export function formatRelativeTime(iso?: string | null): string {
  const d = parseValidTime(iso)
  if (!d) return '—'
  const now = new Date()
  const diffMs = now.getTime() - d.getTime()
  if (diffMs >= 0 && diffMs < 60_000) return '刚刚'
  if (diffMs >= 0 && diffMs < 3_600_000) return `${Math.floor(diffMs / 60_000)} 分钟前`
  const pad = (n: number) => String(n).padStart(2, '0')
  const hhmm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  const startOf = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime()
  const diffDays = Math.round((startOf(now) - startOf(d)) / 86400000)
  if (diffDays === 0) return `今天 ${hhmm}`
  if (diffDays === 1) return `昨天 ${hhmm}`
  if (d.getFullYear() === now.getFullYear()) return `${d.getMonth() + 1}月${d.getDate()}日 ${hhmm}`
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hhmm}`
}

export function directionLabel(d: string): string {
  switch (d) {
    case 'copy':
      return '单向复制'
    case 'mirror':
      return '单向镜像'
    case 'bidirectional':
      return '双向同步'
    default:
      return d
  }
}

export function runOnLabel(job: { runOn: string; agentId?: string }, agents: { id: string; name: string }[]): string {
  if (job.runOn === 'local') return '本机'
  if (job.runOn === 'agent' && job.agentId) {
    return agents.find((a) => a.id === job.agentId)?.name ?? '指定 Agent'
  }
  return '默认 Agent'
}

export function transferStatusLabel(s: string): string {
  switch (s) {
    case 'queued':
      return '排队中'
    case 'running':
      return '进行中'
    case 'paused':
      return '已暂停'
    case 'completed':
      return '已完成'
    case 'failed':
      return '失败'
    case 'cancelled':
      return '已取消'
    case 'interrupted':
      return '已中断'
    default:
      return s
  }
}

export function mountStatusLabel(s: string, provider?: string): string {
  switch (s) {
    case 'ok':
      return ''
    case 'auth_expired':
      // v0.52.0: 密钥类盘没有 OAuth 授权流程，"需要重新授权"
      // 会把人带偏——它们要的是重新填凭证。
      // 天翼云盘走扫码登录：会话过期要的是重新扫码，不是
      // 重新填凭证也不是 OAuth 授权（2026-12-04 会话失效）。
      if (provider === 'cloud189') return '需要重新扫码'
      return provider !== undefined && !isOAuthProvider(provider) ? '凭证失效' : '需要重新授权'
    case 'offline':
      return '离线'
    case 'error':
      return '出错'
    default:
      return s
  }
}

// compareLabel — the one human name for a sync compare mode,
// shared by the editor dropdown and anywhere else that shows it
// ("大小 + 修改时间", never the raw "size+time" enum).
// v0.52.0: the job card no longer prints the raw enum; the
// editor options are the remaining display site.
export function compareLabel(c: string): string {
  switch (c) {
    case 'size+time':
      return '大小 + 修改时间'
    case 'size':
      return '仅大小'
    case 'checksum':
      return '校验值'
    default:
      return c
  }
}

// mimeLabel — MIME → 人话（详情“类型”行）。Google 原生文档类
// 单独映射（它们的 MIME 是 application/vnd.google-apps.*，
// 不按扩展名走）；未知类型回落到扩展名大写（.psd → PSD）；
// 既无 MIME 又无扩展名时诚实地写“文件”。
export function mimeLabel(mime: string | undefined, name: string): string {
  switch (mime) {
    case 'application/vnd.google-apps.document':
      return 'Google 文档'
    case 'application/vnd.google-apps.spreadsheet':
      return 'Google 表格'
    case 'application/vnd.google-apps.presentation':
      return 'Google 幻灯片'
    case 'application/vnd.google-apps.drawing':
      return 'Google 绘图'
    case 'application/vnd.google-apps.form':
      return 'Google 表单'
    case 'application/vnd.google-apps.script':
      return 'Google Apps Script'
    case 'application/vnd.google-apps.folder':
      return '文件夹'
    case 'application/pdf':
      return 'PDF 文档'
    case 'application/msword':
    case 'application/vnd.openxmlformats-officedocument.wordprocessingml.document':
      return 'Word 文档'
    case 'application/vnd.ms-excel':
    case 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet':
      return 'Excel 表格'
    case 'application/vnd.ms-powerpoint':
    case 'application/vnd.openxmlformats-officedocument.presentationml.presentation':
      return 'PowerPoint 演示文稿'
    case 'application/zip':
    case 'application/x-rar-compressed':
    case 'application/x-7z-compressed':
    case 'application/gzip':
    case 'application/x-tar':
      return '压缩包'
    case 'application/json':
      return 'JSON 文件'
    case 'text/plain':
      return '纯文本文档'
    case 'text/html':
      return 'HTML 文档'
    case 'text/markdown':
      return 'Markdown 文档'
    case 'text/csv':
      return 'CSV 表格'
    default:
      break
  }
  if (mime?.startsWith('image/')) return '图片'
  if (mime?.startsWith('video/')) return '视频'
  if (mime?.startsWith('audio/')) return '音频'
  if (mime?.startsWith('text/')) return '文本文档'
  const dot = name.lastIndexOf('.')
  if (dot > 0 && dot < name.length - 1) {
    const ext = name.slice(dot + 1)
    if (/^[a-z0-9]+$/i.test(ext)) return ext.toUpperCase()
  }
  return '文件'
}

// providerLabel — the one human name for a provider kind, shared
// by every place that shows it ("Google Drive", not "drive").
// The backend has the same table (internal/domain/mount.go,
// ProviderKind.Label) — keep the two in sync. Unknown kinds
// fall back to the raw kind string instead of inventing a name.
// v0.29.0: only Settings → 网盘列表 uses it so far; Sidebar
// cards, the sync editor and other pages keep their own display.
export function providerLabel(provider: string): string {
  switch (provider) {
    case 's3':
      return 'S3/R2'
    case 'dropbox':
      return 'Dropbox'
    case 'drive':
      return 'Google Drive'
    case 'onedrive':
      return 'OneDrive'
    case 'sharepoint':
      return 'SharePoint'
    case 'drime':
      return 'Drime'
    case 'box':
      return 'Box'
    case 'pcloud':
      return 'pCloud'
    case 'mega':
      return 'MEGA'
    case 'cloud189':
      return '天翼云盘'
    case 'local':
      return '本地文件夹'
    case 'facebook':
      return 'Facebook'
    case 'instagram':
      return 'Instagram'
    default:
      return provider
  }
}

// isOAuthProvider — the providers whose credential is an OAuth
// authorization (re-authorize = run the OAuth flow again). The
// rest take typed credentials (S3 keys, Drime PAT, MEGA password,
// local path) and their button says "重新填写凭证" instead.
// AddMountDialog.tsx has its own local copy of the same table —
// keep the two in sync.
export function isOAuthProvider(provider: string): boolean {
  switch (provider) {
    case 'drive':
    case 'dropbox':
    case 'onedrive':
    case 'sharepoint':
    case 'box':
    case 'pcloud':
      return true
    default:
      return false
  }
}

export function newId(prefix: string): string {
  return `${prefix}-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`
}
