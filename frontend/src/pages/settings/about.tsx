// SPDX-License-Identifier: MIT
// Settings about 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import { useState } from 'react'
import type { VersionInfo } from '../../mygo'
import { api, friendlyError, type DesktopUpdateCheck } from '../../api/client'
import { t, type Lang } from '../../lib/i18n'
import { FRONTEND_VERSION } from '../../version'
import { SectionHead, Row } from './shared'

export function AboutSection({
  lang,
  versions,
  onToast,
}: {
  lang: Lang
  versions: VersionInfo | null
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [check, setCheck] = useState<DesktopUpdateCheck | null>(null)
  const [busy, setBusy] = useState(false)

  const doCheck = async () => {
    if (busy) return
    setBusy(true)
    try {
      const r = await api.checkDesktopUpdate()
      setCheck(r)
      if (!r.available) onToast?.(r.message || '暂无更新信息', 'error')
      else if (r.hasUpdate) onToast?.(`有新版 ${r.latestVersion}`)
      else onToast?.('已是最新版')
    } catch (e) {
      onToast?.(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <section className="settings-card">
    <SectionHead section="about" title={t(lang, 'about')} desc="版本信息。" />
    <Row title="后端版本" control={<span>{versions?.backend ?? '—'}</span>} />
    {(() => {
      // Swift 壳构建标识：桥注入 window.__zyShell（mygo 版无此值，不显示）。
      const shell = (window as unknown as { __zyShell?: { kind?: string; version?: string } }).__zyShell
      return shell?.kind ? (
        <Row
          title="桌面壳"
          desc="Swift 壳 + Go 核心构建（去 mygo 路线）。"
          control={<span>{shell.kind}{shell.version ? ` ${shell.version}` : ''}</span>}
        />
      ) : null
    })()}
    <Row title="前端版本" control={<span>{FRONTEND_VERSION}</span>} />
    <Row
      title="协议版本"
      desc={versions?.engine ? `同步引擎 ${versions.engine}` : undefined}
      control={<span>{versions?.protocol ?? '—'}</span>}
    />
    <Row
      title="检查更新"
      desc={
        check
          ? check.available
            ? check.hasUpdate
              ? `官网最新版 ${check.latestVersion}${check.notes ? `：${check.notes}` : ''}`
              : `官网最新版 ${check.latestVersion}，已是最新`
            : check.message || '暂无更新信息'
          : '查官网版本信息，有新版给下载链接，不自动替换。'
      }
      control={
        <span style={{ display: 'inline-flex', gap: 8 }}>
          {check?.hasUpdate && check.url && (
            <button className="btn-primary" onClick={() => window.open(check.url, '_blank', 'noopener')}>
              下载 {check.latestVersion}
            </button>
          )}
          <button className="btn" disabled={busy} onClick={() => void doCheck()}>
            {busy ? '检查中…' : '检查更新'}
          </button>
        </span>
      }
    />
    </section>
  )
}
