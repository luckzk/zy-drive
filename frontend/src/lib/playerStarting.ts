// SPDX-License-Identifier: MIT
// playerStarting — 「播放器已启动」的判定（v0.72.3）。
// 启动调用（PlayerPlay/PlayerPlayAudio）要等整目录队列逐首
// Stat 铸播放链接 + 逐首追加到 mpv 后才返回，音乐目录曲目
// 多时超过 15 秒是常态——但播放早已开始。只看调用返回会把
// 音乐播放误报成启动超时，所以启动判定看 PlayerState：
// 会话 active（视频/音乐都算）即已启动，与调用是否返回无关。
export interface PlayerStartedState {
  active?: boolean | null
  kind?: string | null
}

export function isPlayerStarted(state: PlayerStartedState | null | undefined): boolean {
  return state?.active === true
}
