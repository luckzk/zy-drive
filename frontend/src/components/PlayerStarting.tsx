// SPDX-License-Identifier: MIT
// PlayerStarting — 「正在启动播放器…」即时反馈（v0.72.2）。
// 点「使用内置播放器」后 mpv 冷启动要一会儿，之前界面毫无
// 反应，用户以为没点上。usePlayerStarting 包住启动调用：
// 点击立刻 showing、防重复点、约 15 秒还没起来就报超时
// （人话），晚到的成功/失败不再二次提示。启动成功与否仍以
// 后端调用结果和 PlayerState 为准，这里不假装成功。
//
// v0.72.3：启动判定改看 PlayerState 轮询，不只等调用返回。
// 音乐播放的启动调用要等整目录队列逐首铸链接 + 追加后才
// 返回，常超过 15 秒，但播放早已开始——只等返回会误报超时。
// 会话 active（视频/音乐都算）即视为已启动，提示消失、
// 不再报超时；真失败时会话不会 active，超时/错误照常提示。
import { useCallback, useRef, useState } from 'react'
import { api } from '../api/client'
import { isPlayerStarted } from '../lib/playerStarting'

export const PLAYER_START_TIMEOUT_MS = 15000
const PLAYER_STATE_POLL_MS = 800

export function usePlayerStarting(onTimeout: () => void) {
  const [starting, setStarting] = useState(false)
  const inFlight = useRef(false)
  const run = useCallback(
    async (fn: () => Promise<void>): Promise<boolean> => {
      if (inFlight.current) return false
      inFlight.current = true
      setStarting(true)
      let timedOut = false
      let started = false
      const timer = setTimeout(() => {
        if (started) return
        timedOut = true
        setStarting(false)
        onTimeout()
      }, PLAYER_START_TIMEOUT_MS)
      // 轮询 PlayerState：会话一 active 就认定已启动（音乐
      // 模式无窗口，同样有 active 会话），清掉提示与超时。
      const poll = setInterval(() => {
        void api
          .playerState()
          .then((st) => {
            if (!started && isPlayerStarted(st)) {
              started = true
              clearTimeout(timer)
              clearInterval(poll)
              setStarting(false)
            }
          })
          .catch(() => {
            // 状态取不到不影响启动本身，继续等调用结果/超时。
          })
      }, PLAYER_STATE_POLL_MS)
      try {
        await fn()
        return !timedOut
      } catch (e) {
        if (timedOut) return false
        throw e
      } finally {
        clearTimeout(timer)
        clearInterval(poll)
        inFlight.current = false
        if (!timedOut) setStarting(false)
      }
    },
    [onTimeout],
  )
  return { starting, run }
}

export function PlayerStartingPill() {
  return (
    <div className="player-starting" role="status" aria-live="polite">
      <span className="player-starting-spinner" aria-hidden="true" />
      <span>正在启动播放器…</span>
    </div>
  )
}
