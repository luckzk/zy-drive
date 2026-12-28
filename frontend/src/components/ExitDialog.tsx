// SPDX-License-Identifier: MIT
// ExitDialog — 退出时有同步任务/传输在跑的确认框。
//
// 触发：App 订阅 "zydrive:exit-request" 事件（壳的退出拦截
// 发出）。对话框本身不决定退出：用户的选择经 App 回传给
// 后端（ConfirmExit），由后端再真正退出。选“直接退出”时
// 前端不自己退出——前端没有退出窗口的 Bind。
import type { ExitSummary } from '../mygo'
import { useClosing } from './motion'

export default function ExitDialog({
  state,
  onQuitNow,
  onStay,
  title = '退出 ZyDrive？',
  quitLabel = '直接退出',
  stayLabel = '留在应用里',
  note = '直接退出会中断它们；同步和传输已传完的部分保留，下次打开可以续跑。Agent 上的任务不受影响，会继续在 Agent 上跑。',
}: {
  state: ExitSummary
  onQuitNow: () => void
  // 背景点掉 / 关掉 = 留在应用里，不退出。
  onStay: () => void
  // 可选文案：重启更新等复用场景换标题/按钮/说明，默认即退出语义，
  // 原有调用不传、行为不变。
  title?: string
  quitLabel?: string
  stayLabel?: string
  note?: string
}) {
  const [closing, requestClose] = useClosing(onStay)
  return (
    <div className={`dialog-backdrop${closing ? ' closing' : ''}`} onClick={requestClose}>
      <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>{title}</h1>
        <p style={{ margin: '0 0 8px' }}>
          {state.runningSyncJobs > 0 && `还有 ${state.runningSyncJobs} 个同步任务正在运行。`}
          {state.activeTransfers > 0 && `还有 ${state.activeTransfers} 个传输正在进行。`}
          {state.externalPlaybacks > 0 &&
            `还有 ${state.externalPlaybacks} 个视频正在外部播放器里播放，退出后播放会断。`}
          {state.systemOpenDownloads > 0 &&
            `还有 ${state.systemOpenDownloads} 个文件正在下载到本机（用其他应用打开），退出会中断下载。`}
          {state.imageHostUploads > 0 &&
            `还有 ${state.imageHostUploads} 张图片正在上传图床，退出会中断上传、拿不到链接。`}
        </p>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          {note}
        </p>
        <div className="dialog-actions">
          <button className="btn" onClick={onQuitNow}>
            {quitLabel}
          </button>
          <button className="btn-primary" onClick={onStay}>
            {stayLabel}
          </button>
        </div>
      </div>
    </div>
  )
}
