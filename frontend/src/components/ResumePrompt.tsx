// SPDX-License-Identifier: MIT
// ResumePrompt — the resume prompt row (v0.60.0,
// mpv-player-design §8, prototype v3 ②号窗口里的绿色提示行).
// It is a persistent inline row, not a Toast (a Toast would
// disappear on its own) and not a Modal: "上次看到 12:34，要继续
// 吗？" + [继续播放] (primary) + [从头开始] + [✕]. The parent
// (FileBrowser) owns the api calls behind the three actions.
import type { PlayerResumeInfo } from '../mygo'
import { formatClockSecs } from '../lib/format'

export default function ResumePrompt({
  info,
  kind,
  onResume,
  onRestart,
  onDismiss,
}: {
  info: PlayerResumeInfo
  // v0.62.0 (M1): audio says "上次听到", video keeps
  // "上次看到". Default video — the v0.60.0 call sites pass
  // nothing and stay unchanged.
  kind?: 'video' | 'audio'
  onResume: () => void
  onRestart: () => void
  onDismiss: () => void
}) {
  return (
    <div className="success-box resume-prompt" role="status">
      <span className="resume-prompt-text">
        上次{kind === 'audio' ? '听到' : '看到'} <b>{formatClockSecs(info.position)}</b>，要继续吗？
      </span>
      <button type="button" className="btn-primary" onClick={onResume}>
        继续播放
      </button>
      <button type="button" className="btn" onClick={onRestart}>
        从头开始
      </button>
      <button type="button" className="btn btn-ghost" aria-label="关闭" onClick={onDismiss}>
        ✕
      </button>
    </div>
  )
}
