// SPDX-License-Identifier: MIT
// Settings Pro 节（v0.73.5，Pro 激活 A 期）：许可证状态、粘贴
// 票据激活、解除本机、立即刷新、去 Portal 购买/试用/管理订阅。
// 状态全部来自后端 LicenseStatus（公开构建 state=unavailable，
// 是真实空状态，不是假数据）；动作结果走右上角 Toast，行内只
// 留状态本身。自带状态（同 GPG 节），切进本节时重新拉一次状态，
// 激活/续费后回来看到的是新状态。
import { useCallback, useEffect, useState } from 'react'
import type { ProStatus } from '../../rpc'
import { api, friendlyError } from '../../api/client'
import { Skeleton } from '../../components/motion'
import { SectionHead, Row } from './shared'

// zy-license Portal：注册账号、购买、领试用、生成激活票据、
// 管理订阅都在这里（2026-12-20 域名定版）。
// 带 product_id=zy-drive：Portal 登录/注册/门户页眉按 ZyDrive
// 品牌显示，试用预选 ZyDrive、商店 ZyDrive 分组置顶（品牌参数
// 合同见 zy-license web/src/shared.tsx portalProductID）。
const PRO_PORTAL_URL = 'https://license.xypass.com/portal/?product_id=zy-drive'

function openPortal() {
  window.open(PRO_PORTAL_URL, '_blank', 'noopener')
}

// Unix 秒 → 本地日期（到期日只显示到天）。
function fmtDay(unixSec?: number): string | null {
  if (!unixSec) return null
  return new Date(unixSec * 1000).toLocaleDateString('zh-CN', {
    year: 'numeric',
    month: 'long',
    day: 'numeric',
  })
}

// tier 是 zy-license 的 SKU 名，原样显示会露内部命名；已知
// 两档翻成人话，未知 tier 原样显示（不编造）。
function tierLabel(tier?: string): string | null {
  if (!tier) return null
  if (tier === 'pro_annual' || tier === 'pro-annual') return 'Pro 年付'
  if (tier === 'pro_lifetime' || tier === 'pro-lifetime') return 'Pro 终身'
  if (tier === 'pro_trial' || tier === 'trial') return 'Pro 试用'
  return tier
}

// 价格与免费/Pro 口径（2026-12-20 拍板）：Pro $21/年、$48
// 终身，国内 ¥138/年、¥318 终身；免费版可挂载 3 个网盘可
// 读写，Pro 不限挂载；Agent 本体与手动执行免费不占席位，
// 定时/持续自动化是 Pro。席位 2026-12-21 拍板：5 席共池
// （桌面与开自动化的 Agent 共用），文案可承诺。
const PRICE_DESC = 'Pro $21/年、$48 终身（国内 ¥138/年、¥318 终身）。'

const FREE_DESC =
  '免费版：每云 1 个账号、单向复制、2 路并发、可挂载 3 个网盘（可读写），Agent 本体部署与手动执行免费。Pro 解锁同云多账号、镜像/双向/定时同步、Agent 定时/持续自动化、不限挂载和更高并发，一份 Pro 可激活 5 台设备（桌面与开自动化的 Agent 共用席位）。批量传输、断点续传、冲突可视化、文件预览免费版都有。'

export function ProSection({
  active,
  onToast,
}: {
  // 面板常驻不卸载：切进本节（active 变 true）时重拉状态。
  active: boolean
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [status, setStatus] = useState<ProStatus | null>(null)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [ticket, setTicket] = useState('')
  const [busy, setBusy] = useState<'activate' | 'deactivate' | 'refresh' | null>(null)
  const [confirmingDeactivate, setConfirmingDeactivate] = useState(false)

  const load = useCallback(async () => {
    try {
      setStatus(await api.licenseStatus())
      setLoadError(null)
    } catch (e) {
      setLoadError(friendlyError(e))
    }
  }, [])

  useEffect(() => {
    if (active) void load()
  }, [active, load])

  const run = async (
    kind: 'activate' | 'deactivate' | 'refresh',
    call: () => Promise<ProStatus>,
    okMessage: (st: ProStatus) => string,
  ) => {
    setBusy(kind)
    try {
      const st = await call()
      setStatus(st)
      setLoadError(null)
      onToast?.(okMessage(st))
      return true
    } catch (e) {
      onToast?.(`Pro ${kind === 'activate' ? '激活' : kind === 'deactivate' ? '解除激活' : '许可证刷新'}失败：${friendlyError(e)}`, 'error')
      // 失败也重拉一次：状态可能已变（如票据已用、已撤销）。
      void load()
      return false
    } finally {
      setBusy(null)
    }
  }

  const activate = async () => {
    if (!ticket.trim()) {
      onToast?.('请先粘贴激活票据。', 'error')
      return
    }
    if (await run('activate', () => api.activateLicense(ticket.trim()), () => 'Pro 已激活，这台电脑的 Pro 功能已解锁。')) {
      setTicket('')
    }
  }

  const deactivate = async () => {
    setConfirmingDeactivate(false)
    await run('deactivate', () => api.deactivateLicense(), () => '已解除本机激活，可在另一台电脑上重新激活。')
  }

  const refresh = async () => {
    await run('refresh', () => api.refreshLicense(), (st) =>
      st.entitled ? '许可证已刷新，Pro 状态正常。' : '许可证已刷新，当前状态见下方。',
    )
  }

  const portalButtons = (labels: string[]) => (
    <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
      {labels.map((label) => (
        <button key={label} className="btn" onClick={openPortal}>
          {label}
        </button>
      ))}
    </div>
  )

  const ticketBox = (
    <div style={{ display: 'grid', gap: 8 }}>
      <textarea
        className="textarea"
        value={ticket}
        onChange={(e) => setTicket(e.target.value)}
        placeholder="粘贴 Portal 里生成的一次性激活票据"
        aria-label="激活票据"
        rows={3}
      />
      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
        <button className="btn-primary" disabled={busy !== null} onClick={() => void activate()}>
          {busy === 'activate' ? '激活中…' : '激活 Pro'}
        </button>
        <button className="btn" onClick={openPortal}>
          去 Portal 购买 / 领试用
        </button>
      </div>
    </div>
  )

  const body = () => {
    if (loadError && !status) {
      return (
        <Row title="许可证状态" desc="没能读取许可证状态。">
          <div className="error-box" style={{ marginBottom: 8 }}>{loadError}</div>
          <div style={{ display: 'flex', gap: 8 }}>
            <button className="btn" onClick={() => void load()}>重试</button>
          </div>
        </Row>
      )
    }
    if (!status) {
      return (
        <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载许可证状态">
          <Skeleton height={36} width="60%" />
          <Skeleton height={36} width="40%" />
        </div>
      )
    }
    const tier = tierLabel(status.tier)
    const expires = fmtDay(status.licenseExpiresAt)
    switch (status.state) {
      case 'unavailable':
        return (
          <Row
            title="此构建不含 Pro 激活"
            desc={`这是公开构建，只有免费功能。${FREE_DESC}${PRICE_DESC}官方版含 Pro 激活：在 Portal 购买或领试用后，把生成的一次性票据粘贴进官方版的设置 → Pro 即可激活。`}
          >
            {portalButtons(['去 Portal 了解 Pro'])}
          </Row>
        )
      case 'not_activated':
        return (
          <>
            <Row title="免费版" desc={FREE_DESC} />
            <Row
              title="激活 Pro"
              desc={`${PRICE_DESC}先在 Portal 注册账号、购买或领 14 天试用，生成一次性激活票据，再粘贴到这里。票据只能用一次，激活后占用一个席位（共 5 个）。`}
            >
              {ticketBox}
            </Row>
          </>
        )
      case 'trial':
      case 'active':
        return (
          <>
            <Row
              title={status.state === 'trial' ? 'Pro 试用中' : 'Pro 已激活'}
              desc={[
                tier,
                expires ? `${status.state === 'trial' ? '试用' : '许可证'}到期：${expires}` : '许可证长期有效',
              ]
                .filter(Boolean)
                .join(' · ')}
            />
            <Row title="管理" desc="续费、换机在 Portal 里办；本机解除后，可在另一台电脑上重新激活。">
              <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                <button className="btn" onClick={openPortal}>去 Portal 管理订阅</button>
                <button className="btn" disabled={busy !== null} onClick={() => void refresh()}>
                  {busy === 'refresh' ? '刷新中…' : '立即刷新'}
                </button>
                {!confirmingDeactivate ? (
                  <button className="btn" disabled={busy !== null} onClick={() => setConfirmingDeactivate(true)}>
                    解除本机
                  </button>
                ) : (
                  <>
                    <button className="btn-danger" disabled={busy !== null} onClick={() => void deactivate()}>
                      {busy === 'deactivate' ? '解除中…' : '确认解除？'}
                    </button>
                    <button className="btn" disabled={busy !== null} onClick={() => setConfirmingDeactivate(false)}>
                      不解除
                    </button>
                  </>
                )}
              </div>
            </Row>
          </>
        )
      case 'grace': {
        const graceUntil = fmtDay(status.graceUntil)
        const daysLeft = status.graceUntil
          ? Math.ceil((status.graceUntil * 1000 - Date.now()) / 86400000)
          : null
        const urgent = daysLeft !== null && daysLeft <= 3
        return (
          <>
            <Row
              title="Pro 宽限期中"
              desc={[
                tier,
                graceUntil ? `离线宽限到 ${graceUntil}${daysLeft !== null ? `（还剩 ${Math.max(daysLeft, 0)} 天）` : ''}` : null,
                'Pro 功能照常可用，但许可证租约已过期，需要联网刷新一次。',
              ]
                .filter(Boolean)
                .join(' · ')}
            >
              <div
                className={urgent ? 'error-box' : 'notice-box'}
                style={{ marginBottom: 8 }}
              >
                {urgent
                  ? '宽限快到期了：请尽快联网并点「立即刷新」，过期后 Pro 功能会暂停（数据和配置不受影响）。'
                  : '请联网后点「立即刷新」续上许可证租约。'}
              </div>
              <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                <button className="btn-primary" disabled={busy !== null} onClick={() => void refresh()}>
                  {busy === 'refresh' ? '刷新中…' : '立即刷新'}
                </button>
                <button className="btn" onClick={openPortal}>去 Portal 管理订阅</button>
                {!confirmingDeactivate ? (
                  <button className="btn" disabled={busy !== null} onClick={() => setConfirmingDeactivate(true)}>
                    解除本机
                  </button>
                ) : (
                  <>
                    <button className="btn-danger" disabled={busy !== null} onClick={() => void deactivate()}>
                      {busy === 'deactivate' ? '解除中…' : '确认解除？'}
                    </button>
                    <button className="btn" disabled={busy !== null} onClick={() => setConfirmingDeactivate(false)}>
                      不解除
                    </button>
                  </>
                )}
              </div>
            </Row>
          </>
        )
      }
      case 'expired':
      case 'revoked':
        return (
          <>
            <Row
              title={status.state === 'expired' ? 'Pro 已过期' : 'Pro 已撤销'}
              desc={
                status.state === 'expired'
                  ? `当前按免费版运行。已有账号、任务和挂载配置都保留，续费后自动恢复。${FREE_DESC}`
                  : '许可证已被撤销（退款或运营处理），当前按免费版运行。已有数据和配置不受影响；如有疑问请在 Portal 查看订单或联系支持。'
              }
            />
            <Row title="续费 / 重新激活" desc="在 Portal 续费后点「立即刷新」即可恢复；也可以生成新票据重新激活这台电脑。">
              <div style={{ display: 'grid', gap: 8 }}>
                <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                  <button className="btn" onClick={openPortal}>去 Portal 续费</button>
                  <button className="btn" disabled={busy !== null} onClick={() => void refresh()}>
                    {busy === 'refresh' ? '刷新中…' : '立即刷新'}
                  </button>
                </div>
                {ticketBox}
              </div>
            </Row>
          </>
        )
      default:
        return <Row title="许可证状态" desc={`未知状态：${status.state}`} />
    }
  }

  return (
    <section className="settings-card">
      <SectionHead
        section="pro"
        title="Pro"
        desc="许可证状态与激活。购买、试用和订阅管理在 Portal 办，激活票据粘贴到这里。"
      />
      {body()}
    </section>
  )
}
