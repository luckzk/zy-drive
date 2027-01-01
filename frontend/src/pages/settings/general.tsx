// SPDX-License-Identifier: MIT
// Settings general 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Settings } from '../../rpc'
import { t, type Lang } from '../../lib/i18n'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Switch, Row } from './shared'

export function GeneralSection({
  lang,
  changeTheme,
  changeLanguage,
  checkDir,
  commitDownloadDir,
  dirMsg,
  downloadDirRef,
  loginNote,
  openAtLogin,
  saved,
  setDirMsg,
  settingsLoading,
  theme,
  toggleLogin,
}: {
  lang: Lang
  changeTheme: (next: string) => Promise<void>
  changeLanguage: (next: Lang) => Promise<void>
  checkDir: () => Promise<void>
  commitDownloadDir: () => void
  dirMsg: string | null
  downloadDirRef: React.RefObject<HTMLInputElement | null>
  loginNote: string | null
  openAtLogin: boolean | null
  saved: Settings | null
  setDirMsg: React.Dispatch<React.SetStateAction<string | null>>
  settingsLoading: boolean
  theme: string
  toggleLogin: () => Promise<void>
}) {
  return (
    <section className="settings-card">
    <SectionHead section="general" title={t(lang, 'general')} desc="外观、语言、下载文件夹与开机启动。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="80%" />
      </div>
    ) : (
      <>
        <Row
          title="主题"
          desc="切换后立即保存，整个界面立即跟随，不用重启。"
          control={
            <Segmented
              ariaLabel="主题"
              value={theme}
              onChange={(v) => void changeTheme(v)}
              options={[
                { value: 'light', label: '浅色' },
                { value: 'dark', label: '深色' },
              ]}
            />
          }
        />
        <Row
          title="语言 / Language"
          desc="切换后立即保存。English 只覆盖主界面，其余页面仍显示中文。"
          control={
            <Segmented
              ariaLabel="语言"
              value={lang}
              onChange={(v) => void changeLanguage(v as Lang)}
              options={[
                { value: 'zh', label: '中文' },
                { value: 'en', label: 'English' },
              ]}
            />
          }
        />
        <Row title="默认下载文件夹" descInline desc="离开输入框后自动保存。保存时会校验：路径必须存在且是一个文件夹，否则保存失败。">
          <div style={{ display: 'flex', gap: 8 }}>
            <input
              className="input"
              ref={downloadDirRef}
              key={`download-dir-${saved.downloadDir}`}
              defaultValue={saved.downloadDir}
              onChange={() => setDirMsg(null)}
              onBlur={() => commitDownloadDir()}
              placeholder="例如：/Users/zy/Downloads，留空为不设置"
            />
            <button className="btn" onClick={() => void checkDir()}>
              检查
            </button>
          </div>
          {dirMsg && <div className="hint">{dirMsg}</div>}
        </Row>
        {openAtLogin === null ? (
          <Row
            title="开机启动"
            descInline desc={`桌面版暂不支持：${loginNote ?? '当前运行方式下无法管理开机启动，需要打包后的桌面应用（macOS 上是系统设置 → 通用 → 登录项）。'}`}
          />
        ) : (
          <Row
            title="开机启动"
            desc="登录 Mac 时自动启动 ZyDrive。"
            control={<Switch checked={openAtLogin} onChange={() => void toggleLogin()} label="开机启动" />}
          />
        )}
        {loginNote && openAtLogin !== null && <div className="hint">{loginNote}</div>}
      </>
    )}
    </section>
  )
}
