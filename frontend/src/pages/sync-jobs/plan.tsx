// SPDX-License-Identifier: MIT
// SyncJobs 冲突列表与双栏差异预览（自 SyncJobs.tsx 机械拆分，行为不变）。
import type { ConflictChoice, ConflictDetail, Agent, Plan, PlanItem } from '../../mygo'
import { formatSize, formatTime } from '../../lib/format'
import { IconCheck, IconConflict, IconSync, IconTrash, IconUpload } from '../../components/icons'

// ---- §7 conflict choices: labels + honest per-choice notes.
// "keep right" (and a keep-newer that lands on the right) copies
// the target version back over the source copy, so both sides end
// up holding the same version and the conflict does not come back
// next sync. "keep both" is the one choice that leaves the two
// sides different on purpose — the target keeps both versions —
// so that conflict may be reported again on the next preview.
export const CONFLICT_CHOICE_LABELS: Record<ConflictChoice, string> = {
  'keep-both': '保留双方',
  'keep-left': '保留源（左）',
  'keep-right': '保留目标（右）',
  'keep-newer': '保留较新的',
}

export function conflictChoiceNote(choice: ConflictChoice): string {
  switch (choice) {
    case 'keep-left':
      return '源端版本覆盖目标端原名。'
    case 'keep-right':
      return '目标端版本覆盖源端：两边变成同一份，下次同步不再提示这个冲突。'
    case 'keep-newer':
      return '按修改时间，新的那份占原名。'
    case 'keep-both':
    default:
      return '两边都留着：目标端 keep 原名，源端版本另存为冲突副本。'
  }
}

export function ConflictList({
  conflicts,
  onChoice,
  onApplyNewerAll,
}: {
  conflicts: ConflictDetail[]
  onChoice: (path: string, choice: ConflictChoice) => void
  onApplyNewerAll: () => void
}) {
  const anyNewer = conflicts.some((c) => c.allowNewer && c.options.includes('keep-newer'))
  return (
    <div style={{ marginTop: 12 }}>
      <div style={{ display: 'flex', alignItems: 'baseline', gap: 8, flexWrap: 'wrap' }}>
        <h4 style={{ margin: 0 }}>冲突（{conflicts.length} 个）</h4>
        {anyNewer && (
          <button className="btn btn-sm" onClick={onApplyNewerAll}>
            全部保留较新的
          </button>
        )}
      </div>
      <p className="muted" style={{ fontSize: 12, margin: '4px 0 8px' }}>
        两边都改过的文件，默认保留双方。
      </p>
      {conflicts.map((c) => {
        const effective = c.choice || c.defaultChoice
        return (
          <div key={c.path} className="plan-row" style={{ display: 'block', marginBottom: 8 }}>
            <div className="path" style={{ wordBreak: 'break-all' }}>
              {c.path}
              {c.localInvolved && <span className="muted">（含本地文件夹）</span>}
            </div>
            <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
              源（左）：{formatSize(c.leftSize)}
              {c.leftModTime ? ` · ${formatTime(c.leftModTime)}` : ' · 修改时间未知'}
              {'　｜　'}目标（右）：{formatSize(c.rightSize)}
              {c.rightModTime ? ` · ${formatTime(c.rightModTime)}` : ' · 修改时间未知'}
            </div>
            <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap', marginTop: 6 }}>
              {c.options.map((opt) => (
                <label key={opt} className="radio-row" style={{ margin: 0 }}>
                  <input
                    type="radio"
                    name={`conflict-${c.path}`}
                    checked={effective === opt}
                    onChange={() => onChoice(c.path, opt)}
                  />
                  <span>{CONFLICT_CHOICE_LABELS[opt]}</span>
                </label>
              ))}
            </div>
            <div className="hint" style={{ marginTop: 4 }}>
              {conflictChoiceNote(effective)}
            </div>
          </div>
        )
      })}
    </div>
  )
}

// ---- Dual-pane diff preview (v0.35.0): one flat three-column grid
// (FreeFileSync style) — left file | middle action | right file,
// one row per file pair, with the reason each row has its state.
// Replaces the v0.27.0 two-column tree (PlanColumn + planTree):
// the old split read as "nothing happened on the right" for a
// one-way copy, where every action lives on the left. Conflict
// items stay in the grid too (their choices live in the
// ConflictList above); the old columns filtered them out because
// a conflict belongs to neither side — the unified grid has no
// such problem.

// baseNameOf: the last segment of a path ("a/b/c.txt" → "c.txt").
// Plan item paths are relative to the sync root; a file root
// seeds "/name" (leading slash), which this also handles.
export function baseNameOf(path: string): string {
  const trimmed = path.replace(/\/+$/, '')
  const i = trimmed.lastIndexOf('/')
  return i >= 0 ? trimmed.slice(i + 1) : trimmed
}

// relPath strips the file-root seed's leading slash ("/name" →
// "name") so display strings and label joins never double it.
export function relPath(p: string): string {
  return p.replace(/^\/+/, '')
}

// joinLabel joins a side's human label ("sp@sdyun / folder")
// with a plan item's relative path. File-to-file: the target
// label already ends with this file, so it is used as-is — the
// one display-only edge is a target folder coincidentally named
// exactly like the source file, which then reads one level short.
export function joinLabel(label: string, rel: string): string {
  const r = relPath(rel)
  if (r === '') return label
  if (label.endsWith(` / ${r}`) || label === r) return label
  return `${label} / ${r}`
}

// reasonFor maps the backend's compare reason to plain words.
// Notes arrive in three shapes: the bare compareReason
// ("only on source", "size differs", ...), the same with a
// "source: "/"target: " prefix (bidirectional items), and
// already-Chinese notes (conflict rows, delete rows) that pass
// through untouched. Raw English is never shown: an unknown
// string falls back to the action's generic reason.
export function reasonFor(item: PlanItem): string {
  const raw = (item.note ?? '').replace(/^(source|target):\s*/, '')
  const known: Record<string, string> = {
    'only on source': '目标端没有此文件',
    'size differs': '大小不同',
    'modification time differs': '大小相同，修改时间不同',
    'checksum differs': '校验值不同',
    'target only — will be deleted to match source': '目标端多余的文件',
    'deleted on source but modified on target — kept, not deleted': '源端已删除、目标端改过，保留目标端、不删除',
    'deleted on target but modified on source — kept, not deleted': '目标端已删除、源端改过，保留源端',
  }
  if (known[raw]) return known[raw]
  if (raw !== '' && /[^\x00-\x7F]/.test(raw)) return raw
  switch (item.action) {
    case 'upload':
      return '目标端没有此文件'
    case 'update':
      return '两边内容不同'
    case 'delete':
      return '目标端多余的文件'
    case 'conflict':
      return '两边都改了'
    default:
      return '相同，不处理'
  }
}

// ActionCell: the middle column — a coloured flat-color-icons
// glyph plus a text label, never icon-only. Update carries no
// text colour of its own: the orange synchronize glyph is the
// distinction (the palette has no blue to spend here).
export function ActionCell({ action }: { action: PlanItem['action'] }) {
  switch (action) {
    case 'upload':
      return (
        <span className="plan-action plan-action-upload">
          <IconUpload size={16} />
          <span>新增 → 目标</span>
        </span>
      )
    case 'update':
      return (
        <span className="plan-action">
          <IconSync size={16} />
          <span>更新 → 目标</span>
        </span>
      )
    case 'delete':
      return (
        <span className="plan-action plan-action-delete">
          <IconTrash size={16} />
          <span>删除目标文件</span>
        </span>
      )
    case 'conflict':
      return (
        <span className="plan-action plan-action-conflict">
          <IconConflict size={16} />
          <span>冲突</span>
        </span>
      )
    default:
      return (
        <span className="plan-action plan-action-same">
          <IconCheck size={16} />
          <span>相同，不处理</span>
        </span>
      )
  }
}

// PlanGrid: one row per file pair. Left cell is the source file
// (name + size); right cell is the target file (name + the
// target's size/time when the backend knows them, i.e. update
// rows). A delete row has no source file, so the left cell says
// so instead of showing the target's size as if it were the
// source's. Conflict rows point at the ConflictList above for
// the per-side numbers and the choice.
export function PlanGrid({ items, srcLabel, dstLabel }: { items: PlanItem[]; srcLabel: string; dstLabel: string }) {
  return (
    <div className="plan-grid" role="table" aria-label="差异预览">
      <div className="plan-grid-head" role="row">
        <span>{srcLabel}</span>
        <span>动作</span>
        <span>{dstLabel}</span>
      </div>
      {items.map((it) => {
        const rel = relPath(it.path)
        const srcFull = joinLabel(srcLabel, rel)
        const dstFull = joinLabel(dstLabel, rel)
        const name = baseNameOf(it.path)
        return (
          <div key={`${it.action}-${it.path}`} className="plan-grid-row" role="row">
            <div className="plan-cell" title={srcFull}>
              {it.action === 'delete' ? (
                <span className="muted">源端没有此文件</span>
              ) : (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">{formatSize(it.size)}</span>
                </>
              )}
            </div>
            <div className="plan-cell">
              <ActionCell action={it.action} />
              <span className="muted plan-reason">{reasonFor(it)}</span>
            </div>
            <div className="plan-cell" title={dstFull}>
              {it.action === 'upload' ? (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">目标端没有</span>
                </>
              ) : it.action === 'conflict' ? (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">见上方冲突详情</span>
                </>
              ) : (
                <>
                  <span className="path">{name}</span>
                  <span className="muted">
                    {it.action === 'delete' ? (
                      formatSize(it.size)
                    ) : it.action === 'update' && it.dstSize != null ? (
                      <>
                        {formatSize(it.dstSize)}
                        {it.dstModTime ? ` · ${formatTime(it.dstModTime)}` : ''}
                      </>
                    ) : (
                      '目标端已有'
                    )}
                  </span>
                </>
              )}
            </div>
          </div>
        )
      })}
    </div>
  )
}


// Resolve the editor's Agent pick to a concrete id (v0.38.0:
// the "默认 Agent" empty option is gone, so the select must
// never hold a value that matches no option): keep the saved
// id when it still names an Agent, else the default Agent,
// else the first Agent in the list, else '' (no Agents at all
// — the field then shows a "go add one" hint instead of a
// blank select).
