// SPDX-License-Identifier: MIT
// Settings about 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { VersionInfo } from '../../mygo'
import { t, type Lang } from '../../lib/i18n'
import { FRONTEND_VERSION } from '../../version'
import { SectionHead, Row } from './shared'

export function AboutSection({
  lang,
  versions,
}: {
  lang: Lang
  versions: VersionInfo | null
}) {
  return (
    <section className="settings-card">
    <SectionHead section="about" title={t(lang, 'about')} desc="版本信息。" />
    <Row title="后端版本" control={<span>{versions?.backend ?? '—'}</span>} />
    <Row title="前端版本" control={<span>{FRONTEND_VERSION}</span>} />
    <Row
      title="协议版本"
      desc={versions?.engine ? `同步引擎 ${versions.engine}` : undefined}
      control={<span>{versions?.protocol ?? '—'}</span>}
    />
    <div className="notice-box" style={{ marginBottom: 0 }}>暂不支持检查更新，当前版本见上方。</div>
    </section>
  )
}
