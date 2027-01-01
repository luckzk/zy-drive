// SPDX-License-Identifier: MIT
// InspectorInfo — the file details content, shared by the
// Inspector panel and the fullscreen overlay's info panel.
//
// Two pieces, split so the Inspector can keep its own order
// (basic info → glance preview → "全屏查看" → details) while
// the overlay info panel shows both without the glance:
//   - InspectorBasicInfo: 基本信息 + 校验值 (definition-list
//     kv rows, v0.13.0 style). Capacity is deliberately NOT here
//     — it lives on the sidebar mount card, never in details.
//   - InspectorDetails (v0.22.0): everything formerly hidden
//     behind a fold, now shown directly below the basic info —
//     no fold, no expand step: supported capabilities, version
//     history with two-step restore, share link, presigned URL,
//     delete method, max path. Each block only appears when its
//     Caps says the provider supports it — present when
//     supported, hidden otherwise, never greyed-out and dead.
//     Only rows with real data are shown: nothing is invented
//     and nothing gets a placeholder. The capabilities row only
//     lists capabilities that have a block on this page
//     (versions / share / presigned link, v0.53.0).
// The overlay panel reuses these with dark CSS variables
// (.preview-info in tokens.css), so the markup stays single-source.
import { useEffect, useState } from 'react'
import type { Caps, Mount, Node, ShareLink } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatSize, formatTime, hasValidTime, mimeLabel, providerLabel } from '../lib/format'
import { storageClassLabel } from '../lib/storageClass'

// "支持的能力"只列本页确实有对应区块/操作的能力
// （v0.53.0）：历史版本、分享链接、预签名直链——且可见条件
// 与各自区块完全一致（版本/直链只对文件，分享在 Box/pCloud/
// MEGA 的文件夹上不显示）。服务端加密、存储类型、服务端搜
// 索、增量同步、缩略图、断点续传这些没有对应区块的，不再列
// 在这里——列出来点不了，还自相矛盾。
function capsList(caps: Caps, node: Node, provider: string): string[] {
  const out: string[] = []
  if (caps.supportsVersions && !node.isDir) out.push('历史版本')
  if (caps.supportsShare && !(node.isDir && shareForbiddenForDir(provider))) out.push('分享链接')
  if (caps.supportsPresignedUrl && !node.isDir) out.push('临时直链')
  return out
}

// 有效期文案：expiresAt 为空 = 服务端没报有效期，写“有效期
// 未知”，绝不断言“长期有效”（除 Drime 透传服务端 expires_at
// 外，6 家 Share 的 ExpiresAt 恒为零值）。
function expiryText(expiresAt?: string): string {
  return expiresAt ? `有效期至 ${formatTime(expiresAt)}` : '有效期未知'
}

// 这三家明确拒文件夹分享（Box/pCloud/MEGA 的 Share 都在
// 后端拦文件夹），文件夹上不显示分享区；Drive/Dropbox/
// OneDrive/Drime 接受文件夹分享，不受影响。
function shareForbiddenForDir(provider: string): boolean {
  return provider === 'box' || provider === 'pcloud' || provider === 'mega'
}

export function InspectorBasicInfo({ node, mount }: { node: Node; mount: Mount | null }) {
  // 包含 N 项（v0.53.0）：选中文件夹时懒加载一次 browse 取
  // 子项数，只显示数字；取不到（网络/权限）就静默不显示
  // 这一行，不写假数字。
  const [childCount, setChildCount] = useState<number | null>(null)
  useEffect(() => {
    setChildCount(null)
    if (!node.isDir || !mount) return
    let cancelled = false
    api
      .browse(mount.id, node.ref)
      .then((rows) => {
        if (!cancelled) setChildCount(rows.length)
      })
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [node.ref, mount?.id])

  return (
    <>
      {/* 基本信息：定义列表（标签左、值右），不是松散堆叠的行。 */}
      <div className="insp-section">
        <p className="insp-section-title">基本信息</p>
        <div className="insp-kv">
          <span className="k">类型</span>
          <span className="v">{node.isDir ? '文件夹' : mimeLabel(node.mime, node.name)}</span>
        </div>
        {node.isDir && childCount !== null && (
          <div className="insp-kv">
            <span className="k">包含</span>
            <span className="v">{childCount} 项</span>
          </div>
        )}
        {!node.isDir && (
          <div className="insp-kv">
            <span className="k">大小</span>
            <span className="v">{formatSize(node.size)}</span>
          </div>
        )}
        {node.storageClass && (
          <div className="insp-kv">
            <span className="k">存储类型</span>
            <span className="v" title={node.storageClass}>{storageClassLabel(node.storageClass)}</span>
          </div>
        )}
        <div className="insp-kv">
          <span className="k">修改时间</span>
          <span className="v">{formatTime(node.modTime)}</span>
        </div>
        {hasValidTime(node.createdAt) && (
          <div className="insp-kv">
            <span className="k">创建时间</span>
            <span className="v">{formatTime(node.createdAt)}</span>
          </div>
        )}
        <div className="insp-kv">
          <span className="k">路径</span>
          <span className="v">{node.path}</span>
        </div>
        {mount && (
          <div className="insp-kv">
            <span className="k">来源</span>
            <span className="v">{mount.displayName}</span>
          </div>
        )}
        {/* v0.72.10: 只读共享 / 不可下载（Dropbox），有才显示。 */}
        {node.sharedReadOnly && (
          <div className="insp-kv">
            <span className="k">共享权限</span>
            <span className="v">只读（别人分享给你的）</span>
          </div>
        )}
        {node.notDownloadable && (
          <div className="insp-kv">
            <span className="k">下载</span>
            <span className="v">被设为不可下载</span>
          </div>
        )}
        {/* v0.72.10: 网盘网页打开（Google Drive / OneDrive webUrl）。 */}
        {mount && node.webUrl && (
          <div style={{ marginTop: 8 }}>
            <button className="btn btn-sm" onClick={() => window.open(node.webUrl, '_blank', 'noopener')}>
              在 {providerLabel(mount.provider)} 中打开
            </button>
          </div>
        )}
      </div>

      {node.hash && (
        <div className="insp-section">
          <p className="insp-section-title">校验值</p>
          <div className="insp-kv">
            <span className="k">{node.hashKind ?? 'hash'}</span>
            <span className="v">{node.hash}</span>
          </div>
        </div>
      )}
    </>
  )
}

export function InspectorDetails({
  node,
  mount,
  autoLoadVersions,
  onVersionsAutoLoaded,
  onChanged,
  // v0.52.0: 成功消息走右上角 Toast（通知类消息一律 Toast），
  // 不再留行内弱文本；Inspector 与全屏浮层都从这里透传。
  onToast,
}: {
  node: Node
  mount: Mount | null
  // “历史版本…”右键菜单项的一次性请求：为 true 时直接拉取
  // 版本列表（详情现在全部直接展示，不用先展开哪一步），
  // 拉完后调 onVersionsAutoLoaded 认领，FileBrowser 随即把
  // 它清掉。
  autoLoadVersions?: boolean
  onVersionsAutoLoaded?: () => void
  onChanged?: () => void
  onToast?: (message: string) => void
}) {
  const supported = mount ? capsList(mount.caps, node, mount.provider) : []

  // 历史版本（v0.12.0）：只在支持的网盘（Caps.supportsVersions）
  // 且选中文件时出现。版本节点把版本 id 放在 extra.versionId
  // 里，恢复时原样传回后端。恢复是两步确认：点一次“恢复”
  // 变成“确认恢复？”，再点才真的恢复——恢复会覆盖当前文件
  // （旧版本仍留在历史里，所以恢复本身也可以再恢复回去）。
  const [versions, setVersions] = useState<Node[] | null>(null)
  const [versionsLoading, setVersionsLoading] = useState(false)
  const [versionsError, setVersionsError] = useState<string | null>(null)
  const [confirmRestoreId, setConfirmRestoreId] = useState<string | null>(null)
  const [restoringId, setRestoringId] = useState<string | null>(null)
  const loadVersions = async () => {
    if (!mount || node.isDir) return
    setVersionsLoading(true)
    setVersionsError(null)
    try {
      setVersions(await api.listVersions(mount.id, node.ref))
    } catch (e) {
      setVersionsError(friendlyError(e))
    } finally {
      setVersionsLoading(false)
    }
  }
  // “历史版本…”右键菜单项的一次性请求：直接拉取版本列表，
  // 不用用户再点一次“查看历史版本”。
  useEffect(() => {
    if (!autoLoadVersions) return
    void loadVersions()
    onVersionsAutoLoaded?.()
    // 只响应请求翻转为 true 的那一次；loadVersions 读的是
    // 当前 node/mount。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [autoLoadVersions])
  const handleRestore = async (versionId: string) => {
    if (!mount || confirmRestoreId !== versionId) {
      setConfirmRestoreId(versionId)
      return
    }
    setConfirmRestoreId(null)
    setRestoringId(versionId)
    setVersionsError(null)
    try {
      await api.restoreVersion(mount.id, node.ref, versionId)
      onToast?.('已恢复到该版本。')
      await loadVersions()
      onChanged?.()
    } catch (e) {
      setVersionsError(friendlyError(e))
    } finally {
      setRestoringId(null)
    }
  }

  // 分享链接（v0.22.0）：只在支持的网盘（Caps.supportsShare）
  // 上出现，Box/pCloud/MEGA 的文件夹除外（这三家不分享文件
  // 夹）。链接拿到后按钮变成“复制链接”，不再重复生成；已经
  // 分享过的文件（node.shared）按钮是“复制分享链接”，后端
  // 会复用已有链接，不重复建权限。撤销按钮只在后端返回
  // canRevoke 为 true 时出现，不支持撤销的盘不要假装有；撤销
  // 同样是两步确认。MEGA 没有撤销：按钮藏对了，但要在界面上
  // 写明只能去官网删，而不是让用户自己发现。
  const [share, setShare] = useState<ShareLink | null>(null)
  const [shareLoading, setShareLoading] = useState(false)
  const [shareError, setShareError] = useState<string | null>(null)
  const [confirmRevoke, setConfirmRevoke] = useState(false)
  const [revoking, setRevoking] = useState(false)
  const handleShareLink = async () => {
    if (!mount) return
    if (share) {
      try {
        await navigator.clipboard.writeText(share.url)
        onToast?.('链接已复制到剪贴板。')
      } catch {
        setShareError('复制失败：浏览器不允许访问剪贴板。')
      }
      return
    }
    setShareLoading(true)
    setShareError(null)
    try {
      const link = await api.shareLink(mount.id, node.ref)
      setShare(link)
      // 批4 生成即自动复制（与临时直链一致），复制失败明说
      // 链接已显示可手动复制，不假装复制成功。
      try {
        await navigator.clipboard.writeText(link.url)
        onToast?.('分享链接已生成并复制到剪贴板。')
      } catch {
        setShareError('分享链接已生成，但复制失败：浏览器不允许访问剪贴板。链接已显示在上方，可以手动复制。')
      }
    } catch (e) {
      setShareError(friendlyError(e))
    } finally {
      setShareLoading(false)
    }
  }
  const handleRevoke = async () => {
    if (!mount || !share) return
    if (!confirmRevoke) {
      setConfirmRevoke(true)
      return
    }
    setConfirmRevoke(false)
    setRevoking(true)
    setShareError(null)
    try {
      await api.revokeShare(mount.id, node.ref)
      setShare(null)
      onToast?.('分享链接已撤销。')
    } catch (e) {
      setShareError(friendlyError(e))
    } finally {
      setRevoking(false)
    }
  }

  // 预签名直链（v0.22.0）：只在支持的网盘
  // （Caps.supportsPresignedUrl）且选中文件时出现。链接生成
  // 后存进 state 展示出来：剪贴板失败也不丢失，复制按钮可
  // 以再点一次，与分享区对称。有效期事前说明：直链自生成起
  // 1 小时内有效（Presigner 只有 S3/R2，后端这次返回的才是
  // 真实到期时间，取到之前不写任何到期数字）。
  const [presigned, setPresigned] = useState<{ url: string; expiresAt?: string } | null>(null)
  const [presignedError, setPresignedError] = useState<string | null>(null)
  const [presignedBusy, setPresignedBusy] = useState(false)
  // 换一个文件就清掉上一份详情状态，绝不把 A 文件的历史、
  // 分享链接当成 B 文件的。
  useEffect(() => {
    setVersions(null)
    setVersionsError(null)
    setConfirmRestoreId(null)
    setShare(null)
    setShareError(null)
    setConfirmRevoke(false)
    setPresigned(null)
    setPresignedError(null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [node.ref, mount?.id])
  const handlePresignedCopy = async () => {
    if (!mount) return
    // 链接已在手里：直接复制，不重新生成（重新生成会换一条
    // 链接、重置 1 小时有效期）。
    if (presigned) {
      try {
        await navigator.clipboard.writeText(presigned.url)
        onToast?.('直链已复制到剪贴板。')
      } catch {
        setPresignedError('复制失败：浏览器不允许访问剪贴板。链接已显示在下方，可以手动复制。')
      }
      return
    }
    setPresignedBusy(true)
    setPresignedError(null)
    try {
      const r = await api.presignedUrl(mount.id, node.ref)
      setPresigned({ url: r.url, expiresAt: r.expiresAt })
      try {
        await navigator.clipboard.writeText(r.url)
        onToast?.('直链已复制到剪贴板。')
      } catch {
        setPresignedError('直链已生成，但复制失败：浏览器不允许访问剪贴板。链接已显示在下方，可以手动复制。')
      }
    } catch (e) {
      setPresignedError(friendlyError(e))
    } finally {
      setPresignedBusy(false)
    }
  }

  return (
    <div style={{ marginTop: 16 }}>
      {supported.length > 0 && (
        <div className="insp-section">
          <p className="insp-section-title">支持的能力</p>
          <p style={{ margin: 0, fontSize: 13 }}>{supported.join('、')}</p>
        </div>
      )}

      {mount && mount.caps.supportsVersions && !node.isDir && (
        <div className="insp-section">
          <p className="insp-section-title">历史版本{versions ? `（${versions.length} 个）` : ''}</p>
          <div style={{ marginTop: 8 }}>
            <button className="btn btn-sm" onClick={() => void loadVersions()} disabled={versionsLoading}>
              {versionsLoading ? '读取中…' : versions ? '刷新历史版本' : '查看历史版本'}
            </button>
            {versionsError && <p style={{ color: 'var(--danger)' }}>{versionsError}</p>}
            {versions && versions.length === 0 && <p className="muted">暂无历史版本（S3/R2 需先开启桶的版本控制）。</p>}
            {versions && versions.length > 0 && (
              <ul style={{ margin: '8px 0 0', paddingLeft: 18 }}>
                {versions.map((v) => {
                  const vid = v.extra?.versionId ?? ''
                  return (
                    <li key={vid || v.modTime} style={{ marginBottom: 6 }}>
                      {formatTime(v.modTime)} · {formatSize(v.size)}{' '}
                      <button
                        className="btn btn-sm"
                        disabled={!vid || restoringId === vid}
                        onClick={() => void handleRestore(vid)}
                      >
                        {restoringId === vid ? '恢复中…' : confirmRestoreId === vid ? '确认恢复？' : '恢复'}
                      </button>
                    </li>
                  )
                })}
              </ul>
            )}
          </div>
        </div>
      )}

      {mount && mount.caps.supportsShare && !(node.isDir && shareForbiddenForDir(mount.provider)) && (
        <div className="insp-section">
          <p className="insp-section-title">分享</p>
          {node.shared !== undefined && (
            <div className="insp-kv">
              <span className="k">分享状态</span>
              <span className="v">{node.shared ? (node.sharedReadOnly ? '已分享（只读）' : '已分享') : '未分享'}</span>
            </div>
          )}
          {share && (
            <>
              <div className="insp-kv">
                <span className="k">分享链接</span>
                <span className="v">{share.url}</span>
              </div>
              <div className="insp-kv">
                <span className="k">有效期</span>
                <span className="v">{expiryText(share.expiresAt)}</span>
              </div>
            </>
          )}
          <div style={{ marginTop: 8, display: 'flex', gap: 8, flexWrap: 'wrap' }}>
            <button className="btn btn-sm" onClick={() => void handleShareLink()} disabled={shareLoading}>
              {shareLoading ? (node.shared ? '获取中…' : '生成中…') : share ? '复制链接' : node.shared ? '复制分享链接' : '生成分享链接'}
            </button>
            {share && share.canRevoke && (
              <button className="btn btn-sm" onClick={() => void handleRevoke()} disabled={revoking}>
                {revoking ? '撤销中…' : confirmRevoke ? (share.revokeScope === 'all' ? '确认撤销全部链接？' : '确认撤销？') : '撤销分享'}
              </button>
            )}
          </div>
          {share && share.canRevoke && confirmRevoke && share.revokeScope === 'all' && (
            <p style={{ color: 'var(--danger)' }}>
              撤销将删除该文件的全部共享链接，包括在别处创建的，不只是上面这一条。
            </p>
          )}
          {mount.provider === 'mega' && (
            <p className="muted">MEGA 的分享链接无法在这里撤销，只能去 MEGA 官网的分享管理里删除。</p>
          )}
          {shareError && <p style={{ color: 'var(--danger)' }}>{shareError}</p>}
        </div>
      )}

      {mount && mount.caps.supportsPresignedUrl && !node.isDir && (
        <div className="insp-section">
          <p className="insp-section-title">临时直链</p>
          <p className="muted" style={{ margin: '0 0 8px' }}>生成一条不用登录就能打开的临时链接，1 小时内有效，过期后需重新生成。拿到链接的人都能下载这个文件。</p>
          {presigned && (
            <>
              <div className="insp-kv">
                <span className="k">直链</span>
                <span className="v">{presigned.url}</span>
              </div>
              <div className="insp-kv">
                <span className="k">有效期</span>
                <span className="v">{expiryText(presigned.expiresAt)}</span>
              </div>
            </>
          )}
          <div style={{ marginTop: 8 }}>
            <button className="btn btn-sm" onClick={() => void handlePresignedCopy()} disabled={presignedBusy}>
              {presignedBusy ? '生成中…' : presigned ? '复制直链' : '生成直链'}
            </button>
            {presignedError && <p style={{ color: 'var(--danger)' }}>{presignedError}</p>}
          </div>
        </div>
      )}

      {mount && (
        <div className="insp-section">
          <p className="insp-section-title">删除与路径</p>
          <div className="insp-kv">
            <span className="k">删除方式</span>
            <span className="v">{mount.caps.deleteToTrash ? '移入回收站' : '永久删除'}</span>
          </div>
          {mount.caps.maxPathLen > 0 && (
            <div className="insp-kv">
              <span className="k">路径最长</span>
              <span className="v">{mount.caps.maxPathLen} 字符</span>
            </div>
          )}
        </div>
      )}
    </div>
  )
}
