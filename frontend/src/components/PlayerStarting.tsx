// SPDX-License-Identifier: MIT
// PlayerStarting — 「正在启动播放器…」即时反馈（v0.72.2）。
// 点「使用内置播放器」后 mpv 冷启动要一会儿，之前界面毫无
// 反应，用户以为没点上。usePlayerStarting 包住启动调用：
// 点击立刻 showing、防重复点、约 15 秒还没起来就报超时
// （人话），晚到的成功/失败不再二次提示。启动成功与否仍以
// 后端调用结果和 PlayerState 为准，这里不假装成功。
import { useCallback, useRef, useState } from 'react'

export const PLAYER_START_TIMEOUT_MS = 15000

export function usePlayerStarting(onTimeout: () => void) {
  const [starting, setStarting] = useState(false)
  const inFlight = useRef(false)
  const run = useCallback(
    async (fn: () => Promise<void>): Promise<boolean> => {
      if (inFlight.current) return false
      inFlight.current = true
      setStarting(true)
      let timedOut = false
      const timer = setTimeout(() => {
        timedOut = true
        setStarting(false)
        onTimeout()
      }, PLAYER_START_TIMEOUT_MS)
      try {
        await fn()
        return !timedOut
      } catch (e) {
        if (timedOut) return false
        throw e
      } finally {
        clearTimeout(timer)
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
