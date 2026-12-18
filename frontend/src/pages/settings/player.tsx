// SPDX-License-Identifier: MIT
// Settings player 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { PlayerMpvStatus, Settings } from '../../mygo'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Switch, Row } from './shared'

export function PlayerSection({
  changePlayerBuiltinOsc,
  commitMpvPath,
  copyMpvInstallCommand,
  loadMpvStatus,
  mpvChecking,
  mpvCopied,
  mpvPathRef,
  mpvStatus,
  mpvStatusError,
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
  return (
    <section className="settings-card">
    <SectionHead section="player" title="播放器" desc="内置播放器用 mpv 播视频：mkv 这类浏览器打不开的格式也能播。画面在 mpv 自己的窗口里，控制条画在画面上；ZyDrive 窗口只留一条正在播放条。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载播放器设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        {/* v0.61.0 (Phase 3): mpv 未安装指引卡 —— 检测中（首次
            还没结果）先不画，等结果来了再按装没装出卡；装好
            的是 success-box 一行确认，没装的是 notice-box
            指引卡：mpv 是什么、安装命令（一键复制）、装好后
            怎么认（路径留空自动找 + 点重新检测），以及自带
            控制条开关只是装好后的兜底。 */}
        {mpvChecking && !mpvStatus && !mpvStatusError ? null : mpvStatus?.installed ? (
          <div className="success-box" style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <span style={{ flex: 1, minWidth: 0 }}>
              已找到 mpv{mpvStatus.version ? ` ${mpvStatus.version}` : ''}{mpvStatus.path ? `（${mpvStatus.path}）` : ''}，内置播放器可用。
            </span>
            <button className="btn" type="button" disabled={mpvChecking} onClick={() => void loadMpvStatus()}>
              {mpvChecking ? '检测中…' : '重新检测'}
            </button>
          </div>
        ) : (
          <div className="notice-box">
            <div style={{ fontWeight: 600, color: 'var(--ink)', marginBottom: 6 }}>
              {mpvStatusError ? '没能检测到 mpv' : '还没有装 mpv'}
            </div>
            {mpvStatusError ? (
              <p style={{ margin: '0 0 8px' }}>{mpvStatusError}</p>
            ) : (
              <>
                <p style={{ margin: '0 0 8px' }}>
                  内置播放器用 mpv 播视频：mpv 是一个免费开源的播放器，ZyDrive 调它来播 mkv 这类浏览器打不开的格式。画面在 mpv 自己的窗口里，控制条画在画面上。
                </p>
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, margin: '0 0 8px', flexWrap: 'wrap' }}>
                  <span>macOS：</span>
                  <code style={{ fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace', background: 'rgba(0,0,0,0.06)', padding: '2px 6px', borderRadius: 4 }}>brew install mpv</code>
                  <button className="btn" type="button" onClick={() => void copyMpvInstallCommand()}>
                    {mpvCopied ? '已复制 ✓' : '复制'}
                  </button>
                </div>
                <p style={{ margin: '0 0 8px' }}>Linux：sudo apt install mpv（官网 mpv.io）。</p>
                <p style={{ margin: '0 0 8px' }}>
                  装好后：上面“mpv 路径”留空就能自动找到；装在非标准位置就把完整路径填进去，再点“重新检测”，看到“已找到 mpv”就能播了。暂时不想装也可以先用文件预览看能播的格式；下面“使用 mpv 自带控制条”这个开关只在装好 mpv 后才生效，是 ZyDrive 自研控制条出问题时的兜底。
                </p>
              </>
            )}
            <button className="btn" type="button" disabled={mpvChecking} onClick={() => void loadMpvStatus()}>
              {mpvChecking ? '检测中…' : '重新检测'}
            </button>
          </div>
        )}
        <Row title="mpv 路径" desc="留空自动查找：mpv、/opt/homebrew/bin/mpv、/usr/local/bin/mpv。没装 mpv 时播放会提示安装（brew install mpv）。离开输入框后自动保存。">
          <input
            className="input"
            ref={mpvPathRef}
            key={`mpv-path-${saved.mpvPath ?? ''}`}
            defaultValue={saved.mpvPath ?? ''}
            onBlur={() => commitMpvPath()}
            placeholder="留空自动查找"
            autoComplete="off"
            spellCheck={false}
          />
        </Row>
        <Row
          title="使用 mpv 自带控制条"
          desc="开则不用 ZyDrive 自研控制条，只有基础播放控制；脚本出问题时的兜底。"
          control={
            <Switch
              checked={saved.playerBuiltinOsc ?? false}
              onChange={(next) => changePlayerBuiltinOsc(next)}
              label="使用 mpv 自带控制条"
            />
          }
        />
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
