// SPDX-License-Identifier: MIT
// S3 storage class display (v0.72.10): the backend already
// carries Node.storageClass from List/Stat (display-only); this
// maps the raw S3 values to plain language for the inspector,
// and to a short badge for the file list. Unknown values (other
// S3-compatible stores invent their own) pass through verbatim —
// never guessed, never hidden.

const LABELS: Record<string, string> = {
  STANDARD: '标准',
  STANDARD_IA: '低频访问（IA）',
  ONEZONE_IA: '单区低频访问',
  INTELLIGENT_TIERING: '智能分层',
  GLACIER_IR: '冰川即时检索（GIR）',
  GLACIER: '冰川灵活检索',
  DEEP_ARCHIVE: '深度归档（GDA）',
  REDUCED_REDUNDANCY: '低冗余',
  OUTPOSTS: 'Outposts 本地',
  SNOW: 'Snow 设备',
  EXPRESS_ONEZONE: 'Express 单区',
  FSX_OPENZFS: 'FSx for OpenZFS',
  FSX_ONTAP: 'FSx for ONTAP',
}

// Short badge text for the file list; only non-standard classes
// get one, so a normal bucket stays noise-free.
const BADGES: Record<string, string> = {
  STANDARD_IA: 'IA',
  ONEZONE_IA: '单区 IA',
  INTELLIGENT_TIERING: '智能分层',
  GLACIER_IR: 'GIR',
  GLACIER: '冰川',
  DEEP_ARCHIVE: 'GDA',
  REDUCED_REDUNDANCY: '低冗余',
}

export function storageClassLabel(raw: string | undefined): string {
  if (!raw) return ''
  return LABELS[raw] ?? raw
}

// storageClassBadge returns '' when no badge should show
// (empty or STANDARD); unknown non-standard values badge as
// themselves so an archived file is never silently unmarked.
export function storageClassBadge(raw: string | undefined): string {
  if (!raw || raw === 'STANDARD') return ''
  return BADGES[raw] ?? raw
}
