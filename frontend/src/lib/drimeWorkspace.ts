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
  // Which Drime account the mount's token belongs to ("" for
  // mounts saved before the identity was recorded).
  accountId?: string
}

// normalizeWorkspaceId: "" (untouched / cleared selection) is the
// personal space, id 0 — the same normalization the backend
// applies at save. Every comparison goes through this so a
// cleared selection can never silently mean something else.
export function normalizeWorkspaceId(id: string | undefined | null): string {
  const v = (id ?? '').trim()
  return v === '' ? '0' : v
}

// workspaceLabelForId names a workspace id for messages when the
// fetched list may not be on hand: personal space, the known
// name when given, else 工作区 <id>.
export function workspaceLabelForId(id: string, knownName?: string): string {
  const norm = normalizeWorkspaceId(id)
  if (norm === '0') return '个人空间'
  const name = (knownName ?? '').trim()
  return name && name !== '个人空间' ? name : `工作区 ${norm}`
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
//
// The marking is per account: every Drime account has a personal
// space id 0, so workspace id alone would grey out a second
// account's personal space as already added. Only mounts of the
// SAME account as the pasted token (currentAccountId, learned
// from the workspace-list fetch) count. When the current account
// is unknown, nothing is greyed — guessing would mis-mark another
// account's space; the backend guard still catches a true
// duplicate at save. Legacy mounts with no recorded account are
// likewise not greyed against a known account (mirrors the
// backend migration口径; re-authorizing them backfills it).
export function addedWorkspaceMounts(
  mounts: ExistingDrimeMount[],
  reauthMountId?: string,
  currentAccountId?: string,
): Map<string, ExistingDrimeMount> {
  const out = new Map<string, ExistingDrimeMount>()
  const current = (currentAccountId ?? '').trim()
  if (!current) return out
  for (const m of mounts) {
    if (reauthMountId && m.id === reauthMountId) continue
    if ((m.accountId ?? '').trim() !== current) continue
    const ws = (m.workspaceId ?? '').trim()
    // Unknown binding (stale cache shape): don't guess personal
    // space — the backend duplicate guard still catches it.
    if (!ws) continue
    if (!out.has(ws)) out.set(ws, m)
  }
  return out
}

// WorkspaceMove is a re-authorization that would rebind the
// mount to a different workspace than the one it is on now.
export interface WorkspaceMove {
  fromId: string
  fromName: string
  toId: string
  toName: string
}

// reauthWorkspaceMove decides whether saving a re-authorization
// needs an explicit move confirmation: the selected workspace
// (empty/cleared = personal space) differs from the mount's
// current workspace. Returns null when they match — the common
// paste-a-fresh-token save must not prompt. This is the guard
// against the old silent slide: token edit cleared the selection
// and an untouched save quietly moved a team-workspace mount
// onto the personal space.
export function reauthWorkspaceMove(
  current: { workspaceId?: string; workspaceLabel?: string },
  selectedId: string,
  selectedName?: string,
): WorkspaceMove | null {
  const fromId = normalizeWorkspaceId(current.workspaceId)
  const toId = normalizeWorkspaceId(selectedId)
  if (fromId === toId) return null
  return {
    fromId,
    fromName: workspaceLabelForId(fromId, current.workspaceLabel),
    toId,
    toName: workspaceLabelForId(toId, selectedName),
  }
}

// createWorkspaceFetchGuard is the generation guard for workspace
// list fetches: each fetch takes a sequence number, editing the
// token (or starting a newer fetch) invalidates older ones, and
// only the latest fetch may apply its result — a slow response
// for the previous token must never overwrite the new list (or
// resurrect a list the token edit just cleared).
export function createWorkspaceFetchGuard() {
  let seq = 0
  return {
    begin: (): number => ++seq,
    invalidate: (): void => {
      seq++
    },
    isCurrent: (mine: number): boolean => mine === seq,
  }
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

// mergeExistingDrimeMounts：已添加标记的种子与本页新鲜结果
// 合并。冷启动 listMounts 只回一部分时整表替换会把慢盘的
// 「已添加」标记抹掉，用户能重复选同一工作区（保存时才被
// 后端拦）。未完整时取并集（新鲜行覆盖同 id 种子行，种子
// 独有行保留）；完整时以新鲜结果为准（已删盘标记消失）。
export function mergeExistingDrimeMounts(
  seed: ExistingDrimeMount[],
  fresh: ExistingDrimeMount[],
  complete: boolean,
): ExistingDrimeMount[] {
  if (complete) return fresh
  const freshById = new Map(fresh.map((m) => [m.id, m]))
  const out = seed.map((m) => freshById.get(m.id) ?? m)
  for (const f of fresh) {
    if (!seed.some((m) => m.id === f.id)) out.push(f)
  }
  return out
}
