// SPDX-License-Identifier: MIT
// QuotaBar — one mount's storage usage, the same rendering in the
// sidebar card, the browse header and the Inspector: never a
// different number in two places. All states are honest:
//   - quota undefined: still loading — render nothing, never a guess.
//   - quota.error: "容量暂不可用" for that mount only.
//   - quota.unlimited (S3/R2: no quota API exists): "不限量".
//   - total <= 0: the provider reports usage but no total — show
//     used only, no bar, no invented total.
//   - otherwise: "已用 X / 共 Y" + a thin bar; over 90% the fill
//     turns danger red. Local-folder mounts add "（本机磁盘）":
//     those numbers are disk space, not a cloud quota.
// compact (sidebar, ~150px text column): shorter text so the line
// never wraps mid-number — "已用 291.0 GB / 512.0 GB", "不限量"
// with the reason on the title tooltip instead of inline; the
// local-disk note gets its own line ("本机磁盘") instead of being
// squeezed onto the numbers line.
import type { MountQuota, R2Usage } from '../mygo'
import { formatQuotaSize } from '../lib/format'

// R2 free-tier usage (v0.72.25): account-level this-month
// numbers against the free tier (10 GB storage, 1M Class A,
// 10M Class B). Each line is "label used / free · pct%" with
// a thin bar; >=80% turns amber, >=100% red. Compact
// (sidebar) shows one summary line with the highest percentage
// so the card never grows three bars tall.
function pctOf(used: number, free: number): number {
  return free > 0 ? (used / free) * 100 : 0
}
function pctText(pct: number): string {
  return pct >= 100 ? `${Math.round(pct)}%` : `${pct.toFixed(pct < 10 ? 1 : 0)}%`
}
function fillClass(pct: number): string {
  return pct >= 100 ? ' hot' : pct >= 80 ? ' warn' : ''
}
function formatCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n >= 10_000_000 ? 0 : 2)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}
function R2UsageLines({ r2 }: { r2: R2Usage }) {
  const rows = [
    { label: '存储', used: formatQuotaSize(r2.storageBytes), free: formatQuotaSize(r2.storageFreeBytes), pct: pctOf(r2.storageBytes, r2.storageFreeBytes) },
    { label: 'Class A 操作', used: formatCount(r2.classA), free: formatCount(r2.classAFree), pct: pctOf(r2.classA, r2.classAFree) },
    { label: 'Class B 操作', used: formatCount(r2.classB), free: formatCount(r2.classBFree), pct: pctOf(r2.classB, r2.classBFree) },
  ]
  return (
    <div className="quota-bar">
      <div className="quota-text">R2 免费额度（账号本月）</div>
      {rows.map((r) => (
        <div key={r.label}>
          <div className="quota-text">
            {r.label} {r.used} / {r.free} · {pctText(r.pct)}
            {r.pct >= 100 ? '（已超免费额度）' : r.pct >= 80 ? '（接近免费额度）' : ''}
          </div>
          <div className="quota-track" role="progressbar" aria-valuenow={Math.min(100, Math.round(r.pct))} aria-valuemin={0} aria-valuemax={100} aria-label={`${r.label} 已用免费额度 ${pctText(r.pct)}`}>
            <div className={`quota-fill${fillClass(r.pct)}`} style={{ width: `${Math.min(100, r.pct)}%` }} />
          </div>
        </div>
      ))}
    </div>
  )
}
function r2CompactText(r2: R2Usage): string {
  const pcts = [pctOf(r2.storageBytes, r2.storageFreeBytes), pctOf(r2.classA, r2.classAFree), pctOf(r2.classB, r2.classBFree)]
  return `R2 免费额度最高 ${pctText(Math.max(...pcts))}`
}

export default function QuotaBar({ quota, compact = false, note }: { quota: MountQuota | undefined; compact?: boolean; note?: string }) {
  if (!quota) return null
  if (quota.error) {
    // The backend maps the failure to one plain-language reason
    // (see friendlyQuotaError): sidebar keeps the short line and
    // puts the reason on the tooltip; the browse header /
    // Inspector show it inline so the user sees WHY, not just
    // that capacity is unavailable.
    return (
      <div className="quota-bar">
        <div className="quota-text" title={compact ? quota.error : undefined}>
          容量暂不可用
        </div>
        {!compact && <div className="quota-text muted">{quota.error}</div>}
      </div>
    )
  }
  if (quota.r2) {
    // R2 monitoring on: the free-tier lines replace the
    // generic unlimited text (the mount itself is still
    // unlimited — the free tier is a billing allowance, not
    // a cap). Compact keeps one summary line.
    if (compact) {
      return (
        <div className="quota-text" title="R2 免费额度：存储 10 GB、Class A 100 万次、Class B 1000 万次（账号本月）">
          {r2CompactText(quota.r2)}
        </div>
      )
    }
    return <R2UsageLines r2={quota.r2} />
  }
  if (quota.unlimited) {
    if (quota.r2Error) {
      return (
        <div className="quota-bar">
          <div className="quota-text">容量：不限量</div>
          {!compact && <div className="quota-text muted">{quota.r2Error}</div>}
        </div>
      )
    }
    if (quota.r2Hint) {
      // R2 mount without a Cloudflare token yet: say how to
      // turn monitoring on instead of a bare "不限量".
      return (
        <div className="quota-bar">
          <div className="quota-text" title={compact ? '在编辑这个网盘时填 Cloudflare Account ID + API Token 可监控 R2 免费额度' : undefined}>
            {compact ? '不限量' : '容量：不限量'}
          </div>
          {!compact && (
            <div className="quota-text muted">填 Cloudflare Account ID + API Token（编辑这个网盘）可监控 R2 免费额度用量。</div>
          )}
        </div>
      )
    }
    return (
      <div className="quota-text" title={compact ? 'S3 / R2 没有配额接口' : undefined}>
        {compact ? '不限量' : '容量：不限量（S3 / R2 没有配额接口）'}
      </div>
    )
  }
  const usedText = `已用 ${formatQuotaSize(quota.used)}`
  const diskNote = quota.isLocalDisk ? '（本机磁盘）' : ''
  if (quota.total <= 0) {
    return (
      <div className="quota-bar">
        <div className="quota-text" title={note}>
          {usedText}
          {compact ? '' : diskNote}
        </div>
        {compact && quota.isLocalDisk && <div className="quota-text">本机磁盘</div>}
        {!compact && note && <div className="quota-text muted">{note}</div>}
      </div>
    )
  }
  const org = quota.orgUsed && quota.orgUsed > 0
  const pct = Math.min(100, Math.max(0, ((org ? quota.orgUsed! : quota.used) / quota.total) * 100))
  const hot = pct > 90
  return (
    <div className="quota-bar">
      <div className="quota-text" title={note}>
        {org
          ? `${usedText} · 组织 ${formatQuotaSize(quota.orgUsed!)} / ${formatQuotaSize(quota.total)}`
          : compact
            ? `${usedText} / ${formatQuotaSize(quota.total)}`
            : `${usedText} / 共 ${formatQuotaSize(quota.total)}`}
        {compact ? '' : diskNote}
      </div>
      {compact && quota.isLocalDisk && <div className="quota-text">本机磁盘</div>}
      {!compact && note && <div className="quota-text muted">{note}</div>}
      <div className="quota-track" role="progressbar" aria-valuenow={Math.round(pct)} aria-valuemin={0} aria-valuemax={100} aria-label={`已用 ${Math.round(pct)}%`}>
        <div className={`quota-fill${hot ? ' hot' : ''}`} style={{ width: `${pct}%` }} />
      </div>
    </div>
  )
}
