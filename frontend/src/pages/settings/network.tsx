// SPDX-License-Identifier: MIT
// Settings network 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Settings, SystemProxyInfo } from '../../rpc'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Row } from './shared'

export function NetworkSection({
  changeProxyMode,
  commitProxyAddresses,
  openProxyTestDialog,
  proxyHttpRef,
  proxySocks5Ref,
  proxyTestResult,
  saved,
  saving,
  settingsLoading,
  systemProxy,
}: {
  changeProxyMode: (mode: string) => void
  commitProxyAddresses: () => void
  openProxyTestDialog: (proxyRef: string, title: string) => void
  proxyHttpRef: React.RefObject<HTMLInputElement | null>
  proxySocks5Ref: React.RefObject<HTMLInputElement | null>
  proxyTestResult: { ok: boolean; detail: string } | null
  saved: Settings | null
  saving: boolean
  settingsLoading: boolean
  systemProxy: SystemProxyInfo | null
}) {
  return (
    <section className="settings-card">
    <SectionHead section="network" title="网络" desc="网盘连接走不走代理。改了就自动保存，立即生效，不用重启。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="80%" />
      </div>
    ) : (
      <>
        <Row
          title="代理"
          desc="切换后立即保存。跟随系统代理：用 macOS 系统设置里的代理（包括 PAC 解析出的第一个代理）；没检测到系统代理时，改读 HTTP_PROXY / HTTPS_PROXY 环境变量。只影响新发起的请求，已在传的文件不受影响。"
          control={
            <Segmented
              ariaLabel="代理"
              value={saved.proxyMode === 'manual' ? 'manual' : saved.proxyMode === 'direct' ? 'direct' : 'system'}
              onChange={(v) => changeProxyMode(v)}
              options={[
                { value: 'system', label: '跟随系统代理' },
                { value: 'manual', label: '手动设置' },
                { value: 'direct', label: '直连' },
              ]}
            />
          }
        />
        {systemProxy && (
          <p className="muted" style={{ margin: '0 0 12px' }}>
            {systemProxy.via}
            {systemProxy.pacNote ? ` ${systemProxy.pacNote}` : ''}
          </p>
        )}
        {saved.proxyMode === 'manual' && (
          <>
            <Row title="HTTP 代理（可选）" descInline desc="离开输入框后自动保存。格式：http://主机:端口 或 https://主机:端口。留空表示 HTTP(S) 请求不走 HTTP 代理。">
              <input
                className="input"
                ref={proxyHttpRef}
                key={`proxy-http-${saved.proxyHttp}`}
                defaultValue={saved.proxyHttp}
                placeholder="例如：http://127.0.0.1:7890"
                autoComplete="off"
                onBlur={() => commitProxyAddresses()}
              />
            </Row>
            <Row title="SOCKS5 代理（可选）" descInline desc="离开输入框后自动保存。格式：socks5://主机:端口。只有没填 HTTP 代理时才用 SOCKS5（与 macOS 的处理一致）。">
              <input
                className="input"
                ref={proxySocks5Ref}
                key={`proxy-socks5-${saved.proxySocks5}`}
                defaultValue={saved.proxySocks5}
                placeholder="例如：socks5://127.0.0.1:1080"
                autoComplete="off"
                onBlur={() => commitProxyAddresses()}
              />
            </Row>
          </>
        )}
        <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
          <button className="btn" disabled={saving} onClick={() => openProxyTestDialog('', '测试代理')}>
            测试代理
          </button>
        </div>
        {proxyTestResult && (
          <div className={`test-result${proxyTestResult.ok ? '' : ' test-result-error'}`}>
            {proxyTestResult.ok ? '✓ ' : '✕ '}
            {proxyTestResult.detail}
          </div>
        )}
      </>
    )}
    </section>
  )
}
