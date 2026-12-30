// SPDX-License-Identifier: MIT
// Menu-bar actions (menu-bar full batch): the Swift shell asks
// the core to broadcast "zydrive:menu-action" and App routes it.
// Payload contract with the shell/core side — do not rename:
//   { action, mountId?, jobId? }
// mountId rides along on "reauth", jobId on "sync-job"; the rest
// are bare page/overlay requests. Parsing lives here (pure) so
// App only switches on a checked shape: anything malformed is
// dropped, never half-routed.

export interface MenuActionPayload {
  action: string
  mountId?: string
  jobId?: string
}

// parseMenuAction accepts the shell event payload and the DOM
// CustomEvent detail alike. A JSON string is tolerated (some
// bridges stringify), everything else must already be an object
// with a non-empty string action. mountId/jobId survive only as
// non-empty strings — a numeric ID from a future shell must not
// reach the mount lookup as a silent mismatch.
export function parseMenuAction(raw: unknown): MenuActionPayload | null {
  let value: unknown = raw
  if (typeof value === 'string') {
    try {
      value = JSON.parse(value)
    } catch {
      return null
    }
  }
  if (typeof value !== 'object' || value === null) return null
  const obj = value as Record<string, unknown>
  if (typeof obj.action !== 'string' || obj.action === '') return null
  const payload: MenuActionPayload = { action: obj.action }
  if (typeof obj.mountId === 'string' && obj.mountId !== '') payload.mountId = obj.mountId
  if (typeof obj.jobId === 'string' && obj.jobId !== '') payload.jobId = obj.jobId
  return payload
}
