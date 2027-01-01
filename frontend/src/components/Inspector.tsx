// SPDX-License-Identifier: MIT
// Inspector — the right-hand details panel. It only renders when the
// user selected a file or folder (on-demand); otherwise the parent
// does not mount it at all, so the table takes the full width.
// Top: generic info every cloud has. Below: the glance preview,
// then "全屏查看" (opens the fullscreen overlay, v0.14.0), then
// the details (v0.22.0: everything formerly hidden behind a
// fold, now shown directly — no fold, no expand step). Professional items
// are listed only when the mount's Caps says the provider
// supports them — present when supported, hidden otherwise,
// never greyed-out and dead.
// The info content itself lives in InspectorInfo so the overlay's
// info panel reuses the exact same markup.
//
// v0.13.0: the info is a definition list (.insp-kv in tokens.css,
// Demo v8 .kv — label left, value right, grouped sections with
// dividers), not loose stacked rows. Capacity is deliberately NOT
// shown here — it lives on the sidebar mount card.
import type { Mount, Node } from '../rpc'
import { FileTypeIcon, IconClose } from './icons'
import StarButton from './StarButton'
import TypePill from './TypePill'
import { InspectorBasicInfo, InspectorDetails } from './InspectorInfo'
import PreviewPane from './PreviewPane'
import type { ToastFn } from './Toasts'

export default function Inspector({
  node,
  mount,
  dirRef,
  closing,
  onClose,
  autoLoadVersions,
  onVersionsAutoLoaded,
  onChanged,
  onToast,
  onFullscreen,
  // 操作按钮（v0.15.0，Demo v8 .insp-actions）：全部复用右键
  // 菜单的 handler。onCopyTo 为空时不渲染复制按钮（没有别的
  // 网盘可复制时，不出现点不动的按钮）。
  onOpen,
  onDownload,
  onCopyTo,
  // v0.32.0: 收藏切换（与列表星星同义）。两个都传才渲染星星。
  isFavorite,
  onToggleFavorite,
}: {
  node: Node
  mount: Mount | null
  // v0.62.0 (M1): the current directory ref, so the PreviewPane
  // can start the music session for an audio file (PlayAudio
  // needs dirRef to build the queue).
  dirRef?: string
  closing?: boolean
  onClose: () => void
  // v0.22.0: “历史版本…”右键菜单项的一次性请求，直通
  // InspectorDetails——为 true 时直接拉取版本列表。
  autoLoadVersions?: boolean
  onVersionsAutoLoaded?: () => void
  onChanged?: () => void
  onToast?: ToastFn
  // v0.14.0: open the fullscreen overlay for this file. Files
  // only — folders have no preview.
  onFullscreen?: () => void
  onOpen?: () => void
  onDownload?: () => void
  onCopyTo?: () => void
  isFavorite?: boolean
  onToggleFavorite?: () => void
}) {
  return (
    <aside
      // v0.53.0：宽度由父级 .browser-layout 的 grid 列控制
      // （280px，500ms 过渡），这里不再写死 width: 280；窄
      // 窗时同一列改浮层（tokens.css 的断点）。
      className={`inspector${closing ? ' inspector-exit' : ' inspector-enter'}`}
      style={{ minWidth: 0, borderLeft: '1px solid var(--border-subtle)', background: 'var(--sidebar-bg)', padding: 16, overflowY: 'auto' }}
    >
      <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
        <h2 style={{ margin: 0 }}>详情</h2>
        <button className="icon-btn" onClick={onClose} aria-label="关闭详情">
          <IconClose />
        </button>
      </div>
      {/* 详情头（Demo v8 .insp-head）：文件类型大图标 + 文件名 +
          副标题“网盘 · 路径”，不是只有“详情”两个字。 */}
      <div style={{ display: 'flex', gap: 10, alignItems: 'flex-start', marginTop: 12 }}>
        <span style={{ flex: 'none', marginTop: 2 }} aria-hidden>
          <FileTypeIcon name={node.name} isDir={node.isDir} size={32} />
        </span>
        <div style={{ minWidth: 0 }}>
          <p style={{ margin: 0, fontSize: 14, fontWeight: 500, wordBreak: 'break-all' }}>{node.name}</p>
          <p className="muted" style={{ margin: '3px 0 0', fontSize: 12, wordBreak: 'break-all' }}>
            {mount ? `${mount.displayName} · ${node.path}` : node.path}
          </p>
          <div style={{ display: 'flex', gap: 5, flexWrap: 'wrap', marginTop: 7 }}>
            <TypePill name={node.name} isDir={node.isDir} />
            {mount && <span className="type-pill meta-pill-indigo">{mount.displayName}</span>}
            {node.shared && <span className="type-pill meta-pill-cyan">{node.sharedReadOnly ? '已分享 · 只读' : '已分享'}</span>}
          </div>
        </div>
      </div>

      {/* 操作按钮（v0.15.0）：文件名下方一排。打开：文件夹进
          目录、文件开全屏预览；下载走批量下载；复制到…走已有的
          目标选择框。 */}
      <div className="insp-actions">
        {onToggleFavorite && (
          <StarButton faved={isFavorite ?? false} onToggle={onToggleFavorite} />
        )}
        {onOpen && (
          <button className="btn btn-sm" onClick={onOpen}>
            打开
          </button>
        )}
        {onDownload && (
          <button className="btn btn-sm" onClick={onDownload}>
            下载
          </button>
        )}
        {onCopyTo && (
          <button className="btn btn-sm" onClick={onCopyTo}>
            复制到…
          </button>
        )}
      </div>

      <InspectorBasicInfo node={node} mount={mount} />

      {/* File preview (v0.9.1): files only, never folders. The
          pane fetches its own URL/text for the selected file and
          re-fetches when the selection changes. */}
      {mount && !node.isDir && <PreviewPane mountID={mount.id} node={node} dirRef={dirRef} onToast={onToast} />}

      {/* v0.14.0: the glance's fullscreen entry — the overlay is
          the serious viewer, this pane stays a 240px glance. */}
      {mount && !node.isDir && onFullscreen && (
        <div style={{ marginTop: 8 }}>
          <button className="btn btn-sm" onClick={onFullscreen}>
            全屏查看
          </button>
        </div>
      )}

      <InspectorDetails
        node={node}
        mount={mount}
        autoLoadVersions={autoLoadVersions}
        onVersionsAutoLoaded={onVersionsAutoLoaded}
        onChanged={onChanged}
        onToast={onToast}
      />
    </aside>
  )
}
