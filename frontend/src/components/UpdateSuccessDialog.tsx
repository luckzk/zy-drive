// SPDX-License-Identifier: MIT
// UpdateSuccessDialog — 更新成功后首开的模态弹窗
// （2026-12-30 用户反馈：关于页底部一行小字太不起眼）。
// 只报事实：已更新到哪个版本；没有现成本版要点数据，
// 不编更新说明。关闭即记已读（App 侧按版本号持久化），
// 同一版本不再弹；下次更新到新版本再弹。
import { useClosing } from './motion'
import { updateSuccessTitle, type DesktopUpdateResultLike } from '../lib/desktopUpdate'

export default function UpdateSuccessDialog({
  result,
  onClose,
}: {
  result: DesktopUpdateResultLike
  onClose: () => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const version = (result.version ?? '').trim()
  return (
    <div className={`dialog-backdrop${closing ? ' closing' : ''}`} onClick={requestClose}>
      <div
        className={`dialog${closing ? ' closing' : ''}`}
        role="alertdialog"
        aria-modal="true"
        aria-label={updateSuccessTitle(result)}
        onClick={(e) => e.stopPropagation()}
      >
        <h1>{updateSuccessTitle(result)}</h1>
        <p style={{ margin: '0 0 8px' }}>
          更新已完成{version ? `，现在运行的是 v${version.replace(/^v/, '')}` : ''}，可以继续使用。
        </p>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          版本信息可以在设置 → 关于里查看。
        </p>
        <div className="dialog-actions">
          <button className="btn-primary" autoFocus onClick={requestClose}>
            知道了
          </button>
        </div>
      </div>
    </div>
  )
}
