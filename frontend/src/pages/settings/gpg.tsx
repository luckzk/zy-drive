// SPDX-License-Identifier: MIT
// Settings gpg 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Settings } from '../../mygo'
import GPGSettingsSection from '../../components/GPGSettingsSection'
import { SectionHead } from './shared'

export function GpgSection({
  onToast,
  saved,
}: {
  onToast: ((message: string, tone?: 'ok' | 'error') => void) | undefined
  saved: Settings | null
}) {
  return (
    <section className="settings-card">
    <SectionHead section="gpg" title="GPG 私钥" desc="导入私钥后，在网盘里右键 .gpg 文件选「解密下载」，会自动选对钥匙，下载下来就是解密好的文件。私钥加密存在这台电脑上，不会上传。" />
    <GPGSettingsSection downloadDir={saved?.downloadDir} onToast={onToast} />
    </section>
  )
}
