// SPDX-License-Identifier: MIT
// Pure helpers for the Drime workspace picker (add-mount wizard):
// role translation, default selection, already-added marking and
// the auto display-name. Kept out of the component so the rules
// are unit-testable (frontend/tests/drimeWorkspace.test.mjs).

export interface DrimeWorkspaceLike {
  id: number
  name: string
  role?: string
}

export interface ExistingDrimeMount {
  id: string
  displayName: string
  // Normalized workspace id ("0" = personal space); mounts saved
  // before workspaceId was exposed may carry "" — treated as "0"
  // only when the backend says so, so callers normalize first.
  workspaceId: string
}

// workspaceDisplayName: id 0 is always 个人空间 whatever the API
// calls it; team workspaces use their real name.
export function workspaceDisplayName(w: DrimeWorkspaceLike): string {
  if (w.id === 0) return '个人空间'
  return w.name?.trim() || `工作区 ${w.id}`
}

// workspaceRoleLabel translates Drime's English role for the card
// sub-line. Unknown roles pass through (small print, still true);
// empty stays empty.
export function workspaceRoleLabel(role?: string): string {
  const r = (role ?? '').trim()
  if (!r) return ''
  const lower = r.toLowerCase()
  if (lower.includes('owner')) return '所有者'
  if (lower.includes('admin')) return '管理员'
  if (lower.includes('member')) return '成员'
  return r
}

// addedWorkspaceMounts maps workspace id -> the existing mount
// bound to it (excluding the mount being re-authorized, whose own
// workspace stays selectable and is marked 当前工作区 instead).
export function addedWorkspaceMounts(
  mounts: ExistingDrimeMount[],
  reauthMountId?: string,
): Map<string, ExistingDrimeMount> {
  const out = new Map<string, ExistingDrimeMount>()
  for (const m of mounts) {
    if (reauthMountId && m.id === reauthMountId) continue
    const ws = (m.workspaceId ?? '').trim()
    // Unknown binding (stale cache shape): don't guess personal
    // space — the backend duplicate guard still catches it.
    if (!ws) continue
    if (!out.has(ws)) out.set(ws, m)
  }
  return out
}

// pickDefaultWorkspace decides the selection after a list fetch:
// keep the current id when it is still in the list and selectable;
// otherwise the personal space; otherwise the first selectable
// workspace. Already-added workspaces are never auto-picked
// (except the re-auth mount's own, which the caller passes as
// currentId). Returns "" when nothing is selectable — the cards
// then all show 已添加 and saving is blocked by the backend too.
// This replaces the old silent fallthrough where an untouched
// form saved onto the personal space with nothing highlighted.
export function pickDefaultWorkspace(
  list: DrimeWorkspaceLike[],
  currentId: string,
  added: Map<string, ExistingDrimeMount>,
): string {
  const selectable = (w: DrimeWorkspaceLike) => !added.has(String(w.id))
  const current = list.find((w) => String(w.id) === currentId.trim())
  if (current && selectable(current)) return String(current.id)
  const personal = list.find((w) => w.id === 0)
  if (personal && selectable(personal)) return '0'
  const first = list.find(selectable)
  return first ? String(first.id) : ''
}

// autoMountName is the display name suggested when a workspace is
// picked; the dialog only applies it while the name field is
// empty or still holds the previous suggestion.
export function autoMountName(w: DrimeWorkspaceLike): string {
  return `Drime · ${workspaceDisplayName(w)}`
}
