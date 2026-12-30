// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { ProxyEntry } from '../../mygo'
import type { ProviderKind } from '../../lib/sharepoint'
import type { WizardStep } from './providers'
import Segmented from '../Segmented'
import { ProxyField } from './oauth-forms'
import type { ProviderOption } from './providers'

export type Cloud189QRStatus = 'idle' | 'waiting' | 'scanned' | 'confirmed' | 'expired'

export function Cloud189Form({
  provider,
  step,
  setStep,
  displayName,
  setDisplayName,
  group,
  setGroup,
  qrTab,
  setQrTab,
  qrDataUrl,
  qrStatus,
  qrMsg,
  qrBusy,
  pwAccount,
  setPwAccount,
  pwPassword,
  setPwPassword,
  pwSmsCode,
  setPwSmsCode,
  pwNeedSms,
  pwBusy,
  pwMsg,
  testing,
  error,
  formError,
  chosen,
  canGoStep3,
  nextHint,
  requestClose,
  saveCloud189Mount,
  beginCloud189QR,
  beginCloud189Password,
  submitCloud189SMS,
  setQrLoginId,
  setQrUuid,
  setQrDataUrl,
  setQrStatus,
  setQrMsg,
  stopCloud189QR,
  proxyRef,
  setProxyRef,
  proxies,
  configPending = false,
}: {
  provider: ProviderKind | null
  step: WizardStep
  setStep: Dispatch<SetStateAction<WizardStep>>
  displayName: string
  setDisplayName: Dispatch<SetStateAction<string>>
  group: string
  setGroup: Dispatch<SetStateAction<string>>
  qrTab: 'qr' | 'password'
  setQrTab: Dispatch<SetStateAction<'qr' | 'password'>>
  qrDataUrl: string
  qrStatus: Cloud189QRStatus
  qrMsg: { text: string; tone: 'info' | 'success' | 'error' } | null
  qrBusy: boolean
  pwAccount: string
  setPwAccount: Dispatch<SetStateAction<string>>
  pwPassword: string
  setPwPassword: Dispatch<SetStateAction<string>>
  pwSmsCode: string
  setPwSmsCode: Dispatch<SetStateAction<string>>
  pwNeedSms: boolean
  pwBusy: boolean
  pwMsg: { text: string; tone: 'info' | 'success' | 'error' } | null
  testing: boolean
  error: string | null
  formError: string | null
  chosen: ProviderOption | null
  canGoStep3: boolean
  nextHint: string | null
  requestClose: () => void
  saveCloud189Mount: () => Promise<void>
  beginCloud189QR: () => Promise<void>
  beginCloud189Password: () => Promise<void>
  submitCloud189SMS: () => Promise<void>
  setQrLoginId: Dispatch<SetStateAction<string>>
  setQrUuid: Dispatch<SetStateAction<string>>
  setQrDataUrl: Dispatch<SetStateAction<string>>
  setQrStatus: Dispatch<SetStateAction<Cloud189QRStatus>>
  setQrMsg: Dispatch<SetStateAction<{ text: string; tone: 'info' | 'success' | 'error' } | null>>
  stopCloud189QR: (cancelRemote: boolean) => void
  proxyRef: string
  setProxyRef: Dispatch<SetStateAction<string>>
  proxies: ProxyEntry[]
  configPending?: boolean
}) {
  return (
          <>
            <div className="dialog-body">
              <div className="field">
                <label>名字</label>
                <input className="input" placeholder="例如：天翼云盘" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
              </div>
              <div className="field">
                <label>分组（可选）</label>
                <input className="input" placeholder="例如：工作、个人，留空为“未分组”" value={group} onChange={(e) => setGroup(e.target.value)} />
              </div>
              <ProxyField step={step} proxyRef={proxyRef} setProxyRef={setProxyRef} proxies={proxies} disabled={configPending} />
              {/* 扫码为主、密码为备用：与 OAuth 的两卡片选择同一思路，页签用仓库的 Segmented。 */}
              <div className="field">
                <Segmented
                  ariaLabel="天翼云盘登录方式"
                  value={qrTab}
                  onChange={setQrTab}
                  options={[
                    { value: 'qr', label: '扫码登录' },
                    { value: 'password', label: '账号密码登录' },
                  ]}
                />
              </div>

              {qrTab === 'qr' && (
                <>
                  <p className="muted" style={{ margin: '0 0 12px' }}>
                    用天翼云盘 App 扫码登录，不用填密码，也不会触发短信验证。二维码 10 分钟内有效，过期后点“重新获取二维码”。
                  </p>
                  <div style={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 12, marginBottom: 12 }}>
                    {qrDataUrl ? (
                      <div style={{ background: '#fff', padding: 12, borderRadius: 8, border: '1px solid var(--border, #e5e5e5)' }}>
                        <img src={qrDataUrl} alt="天翼云盘扫码登录二维码" width={220} height={220} style={{ display: 'block' }} />
                      </div>
                    ) : (
                      <div className="notice-box" style={{ width: '100%' }}>
                        {qrBusy ? '正在获取二维码…' : '二维码还没取到，点“重新获取二维码”。'}
                      </div>
                    )}
                    {/* 已确认时状态行留空：成功消息由下面的 success-box
                        承载（绿色），不与状态行重复。 */}
                    {qrStatus !== 'confirmed' && (
                      <div className="muted" style={{ textAlign: 'center' }}>
                        {qrStatus === 'waiting' && '待扫码：打开天翼云盘 App 扫一扫。'}
                        {qrStatus === 'scanned' && '已扫码：请在手机上确认登录。'}
                        {qrStatus === 'expired' && '二维码已过期，请重新获取。'}
                        {qrStatus === 'idle' && !qrBusy && '点“重新获取二维码”取一个新码。'}
                      </div>
                    )}
                  </div>
                  {qrMsg && (
                    <div
                      className={qrMsg.tone === 'error' ? 'error-box' : qrMsg.tone === 'success' ? 'success-box' : 'notice-box'}
                      style={{ marginBottom: 12 }}
                    >
                      {qrMsg.text}
                    </div>
                  )}
                  <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
                    <button className="btn" disabled={qrBusy || qrStatus === 'confirmed'} onClick={() => void beginCloud189QR()}>
                      {qrBusy ? '获取中…' : qrStatus === 'idle' ? '获取二维码' : '重新获取二维码'}
                    </button>
                    {(qrStatus === 'waiting' || qrStatus === 'scanned') && (
                      <button
                        className="btn"
                        onClick={() => {
                          stopCloud189QR(true)
                          setQrLoginId('')
                          setQrUuid('')
                          setQrDataUrl('')
                          setQrStatus('idle')
                          setQrMsg({ text: '已取消扫码。', tone: 'info' })
                        }}
                      >
                        取消扫码
                      </button>
                    )}
                  </div>
                </>
              )}

              {qrTab === 'password' && (
                <>
                  <div className="notice-box" style={{ marginBottom: 12 }}>
                    备用入口：扫码更省事。密码登录可能要收短信验证码；如果弹出图形验证码，请改用扫码登录。
                  </div>
                  <div className="field">
                    <label>天翼云盘账号（手机号 / 邮箱）</label>
                    <input className="input" autoComplete="off" value={pwAccount} onChange={(e) => setPwAccount(e.target.value)} />
                  </div>
                  <div className="field">
                    <label>密码</label>
                    <input className="input" type="password" autoComplete="off" value={pwPassword} onChange={(e) => setPwPassword(e.target.value)} />
                  </div>
                  {pwNeedSms && (
                    <div className="field">
                      <label>短信验证码（已发到手机）</label>
                      <input className="input" inputMode="numeric" autoComplete="off" value={pwSmsCode} onChange={(e) => setPwSmsCode(e.target.value)} />
                    </div>
                  )}
                  {pwMsg && (
                    <div
                      className={pwMsg.tone === 'error' ? 'error-box' : pwMsg.tone === 'success' ? 'success-box' : 'notice-box'}
                      style={{ marginBottom: 12 }}
                    >
                      {pwMsg.text}
                    </div>
                  )}
                  <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
                    {!pwNeedSms ? (
                      <button className="btn-primary" disabled={pwBusy || !pwAccount.trim() || !pwPassword} onClick={() => void beginCloud189Password()}>
                        {pwBusy ? '登录中…' : '登录'}
                      </button>
                    ) : (
                      <button className="btn-primary" disabled={pwBusy || !pwSmsCode.trim()} onClick={() => void submitCloud189SMS()}>
                        {pwBusy ? '验证中…' : '提交验证码'}
                      </button>
                    )}
                  </div>
                  <p className="muted">密码只在本次登录时传给后端换会话，保存后只留会话，密码不存本机。</p>
                </>
              )}

              {/* D8 免费额度 + §4.6 披露：写在向导页，不藏进设置。 */}
              <p className="muted">免费账号每天上传上限 2 GB、单文件上限 2 GB（以天翼云盘官方说明为准）。</p>
              <div className="notice-box">
                天翼云盘暂无官方开放接口，ZyDrive 使用天翼云盘 PC 客户端的登录方式接入；官方客户端更新可能导致登录暂时失效，届时会跟进修复。登录凭证只保存在本机。
              </div>
              {error && <div className="error-box">{error}</div>}
              {formError && <div className="error-box">{formError}</div>}
              {nextHint && <p className="muted">{nextHint}</p>}
            </div>
            <div className="dialog-actions">
              <button className="btn" disabled={testing} onClick={() => setStep(1)}>
                上一步
              </button>
              <button className="btn" disabled={testing} onClick={requestClose}>
                取消
              </button>
              {/* 189 第 2 步就是保存页：登录成功后直接保存（探针在
                  同一个后端调用里跑，见 saveCloud189Mount）。 */}
              <button className="btn-primary" disabled={!canGoStep3 || testing || configPending} onClick={() => void saveCloud189Mount()}>
                {testing ? '保存中…' : configPending ? '读取设置中…' : '保存'}
              </button>
            </div>
          </>
  )
}
