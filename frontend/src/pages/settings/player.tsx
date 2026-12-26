// SPDX-License-Identifier: MIT
// Settings player 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import { useEffect, useState } from 'react'
import type { ExternalPlayer, PlayerMpvStatus, Settings } from '../../mygo'
import { api } from '../../api/client'
import ZySelect from '../../components/ZySelect'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Row } from './shared'

export function PlayerSection({
  saveFields,
  saved,
  settingsLoading,
}: {
  changePlayerBuiltinOsc: (next: boolean) => void
  commitMpvPath: () => void
  copyMpvInstallCommand: () => Promise<void>
  loadMpvStatus: () => Promise<void>
  mpvChecking: boolean
  mpvCopied: boolean
  mpvPathRef: React.RefObject<HTMLInputElement | null>
  mpvStatus: PlayerMpvStatus | null
  mpvStatusError: string | null
  saveFields: (patch: Partial<Settings>) => Promise<boolean>
  saved: Settings | null
  settingsLoading: boolean
}) {
  // Detected external players for the default-player picker.
  // Loaded here (not threaded from SettingsPage) and refreshable:
  // installing a player while Settings is open should not need
  // an app restart to appear.
  // null = detection still in flight: don't flash 未检测到 /
  // 没有检测到 before the answer arrives (v0.73.23 audit).
  const [externalPlayers, setExternalPlayers] = useState<ExternalPlayer[] | null>(null)
  const loadExternalPlayers = () => {
    void api.listExternalPlayers().then(setExternalPlayers).catch(() => setExternalPlayers([]))
  }
  useEffect(loadExternalPlayers, [])
  const savedDefault = saved?.defaultPlayer ?? ''
  const knownNames: Record<string, string> = {
    'movist-pro': 'Movist Pro', infuse: 'Infuse', iina: 'IINA', vlc: 'VLC', quicktime: 'QuickTime Player',
  }
  // v0.73.24: builtin mpv hidden — no builtin option; an unset
  // (legacy '') default displays as the first detected player,
  // matching what double-click actually does.
  const effectiveDefault =
    savedDefault && (externalPlayers ?? []).some((pl) => pl.id === savedDefault)
      ? savedDefault
      : (externalPlayers?.[0]?.id ?? savedDefault)
  const defaultOptions = [
    ...(externalPlayers ?? []).map((pl) => ({ value: pl.id, label: pl.name })),
    ...(externalPlayers !== null && externalPlayers.length === 0 && !savedDefault
      ? [{ value: '', label: '没有检测到外部播放器' }]
      : []),
    // A saved default that is not detected right now stays
    // visible (labelled), never a blank picker that silently
    // rewrites the setting.
    ...(savedDefault && externalPlayers !== null && !externalPlayers.some((pl) => pl.id === savedDefault)
      ? [{ value: savedDefault, label: `${knownNames[savedDefault] ?? savedDefault}（未检测到）` }]
      : []),
  ]
  return (
    <section className="settings-card">
    <SectionHead section="player" title="播放器" desc="视频用你装的外部播放器流式播放（Movist Pro / Infuse / IINA / VLC / QuickTime Player），不用整文件下载。保险库视频例外，仍在应用内播。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载播放器设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        <Row
          title="默认播放器"
          desc="视频双击或点「打开」时用哪个播放器，文件以流式链接交给它播（不用整文件下载）；右键「用其他播放器打开」随时可以临时换一个。没设过就自动用检测到的第一个；一个外部播放器都没装时才回退内置播放并提示。音乐播放不受影响。"
          control={
            <span style={{ display: 'inline-flex', gap: 8, alignItems: 'center' }}>
              <ZySelect
                fit
                ariaLabel="默认播放器"
                style={{ minWidth: 180, maxWidth: 260 }}
                value={effectiveDefault}
                onChange={(v) => void saveFields({ defaultPlayer: v })}
                options={defaultOptions}
              />
              <button className="btn" type="button" onClick={loadExternalPlayers}>
                重新检测
              </button>
            </span>
          }
        />
        {externalPlayers !== null && externalPlayers.length === 0 && (
          <p className="muted" style={{ fontSize: 13, margin: '0 0 8px' }}>
            没有检测到外部播放器（Movist Pro / Infuse / IINA / VLC / QuickTime Player）。装好后点「重新检测」就能选。
          </p>
        )}
        {/* v0.62.0 (M2): 音乐播放的音量归一（ReplayGain）——
            点下即存；改了下次播放音乐时生效（启动参数是按
            会话拼的，正在播的这首不受影响）。 */}
        <Row
          title="音乐音量归一（ReplayGain）"
          desc="把不同歌曲的音量拉到同一水平。改动下次播放时生效。"
          control={
            <Segmented
              ariaLabel="音乐音量归一"
              value={saved.playerReplayGain ?? 'track'}
              onChange={(v) => void saveFields({ playerReplayGain: v as Settings['playerReplayGain'] })}
              options={[
                { value: 'track', label: '单曲' },
                { value: 'album', label: '专辑' },
                { value: 'off', label: '关' },
              ]}
            />
          }
        />
      </>
    )}
    </section>
  )
}
