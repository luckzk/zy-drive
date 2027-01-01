// SPDX-License-Identifier: MIT
// Settings 页共用小组件与类型（2026-12-17 从 Settings.tsx 拆出，
// 纯机械搬移）：节标题行、开关、设置行。
import { SectionIcon } from '../../components/icons'
import { HelpTip } from '../../components/AddMountDialog'
import { settingsDescGoesToHelp } from '../../lib/flowBatch'

export type SettingsSection = 'general' | 'search' | 'drives' | 'sync' | 'agent' | 'about' | 'network' | 'cache' | 'mount' | 'proxy' | 'player' | 'gpg' | 'pro'

// 一键加入代理列表的候选（原定义在 SettingsPage 内，代理节 props 用）。
export type QuickAddCandidate = { key: string; name: string; type: string; addr: string }

// SectionHead — one Settings section's title row: flat-color-icons
// glyph + 18px title + description, with a divider under it.
// 批4：长描述（>44 字）收进标题旁 ? HelpTip，不再整段占行；
// 短描述仍行内。失败/门控文案不走 desc，调用方行内渲染。
export function SectionHead({
  section,
  title,
  desc,
  action,
}: {
  section: SettingsSection
  title: string
  desc: string
  action?: React.ReactNode
}) {
  return (
    <div className="settings-card-head">
      <div className="settings-card-title">
        <SectionIcon section={section} />
        <h2>{title}</h2>
        {settingsDescGoesToHelp(desc) && <HelpTip text={desc} portal />}
        {action && <span style={{ flex: 1 }} />}
        {action}
      </div>
      {!settingsDescGoesToHelp(desc) && <p className="settings-card-desc">{desc}</p>}
    </div>
  )
}


// Switch — Drime 式开关（灰底关 / 品牌绿底开，白圆钮，44×24）。
// disabled 只在开关自己的后端调用在途时用（点下去没回之前不
// 让连点）；busy 时旋钮里转小圈、开关不褪色（.switch-busy，
// 不要旋转药丸描边，会倾斜重影）。
export function Switch({
  checked,
  onChange,
  label,
  disabled,
  busy,
}: {
  checked: boolean
  onChange: (next: boolean) => void
  label: string
  disabled?: boolean
  busy?: boolean
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-busy={busy || undefined}
      aria-label={label}
      className={`switch${checked ? ' switch-on' : ''}${busy ? ' switch-busy' : ''}`}
      disabled={disabled}
      onClick={() => onChange(!checked)}
    >
      <span className="switch-knob" />
    </button>
  )
}

// Row — 一行设置：标题 + 灰色说明在左，控件在右；需要整宽内容
// （输入框等）时放 children，显示在标题行下面。
export function Row({
  title,
  desc,
  descInline,
  control,
  children,
}: {
  // title 可带「?」悬停（HelpTip）等节点，长说明收进悬停不占行高。
  title: React.ReactNode
  desc?: string
  // 批4：长 desc 默认收进标题旁 ? HelpTip；失败/门控/格式
  // 校验类说明传 descInline 保留行内（用户填的时候要看见）。
  descInline?: boolean
  control?: React.ReactNode
  children?: React.ReactNode
}) {
  const descToHelp = !descInline && settingsDescGoesToHelp(desc)
  return (
    <div className="settings-row">
      <div className="settings-row-head">
        <div className="settings-row-main">
          <div className="settings-row-title">
            {title}
            {descToHelp && desc && (
              <>
                {' '}
                <HelpTip text={desc} portal />
              </>
            )}
          </div>
          {desc && !descToHelp && <div className="settings-row-desc">{desc}</div>}
        </div>
        {control && <div className="settings-row-control">{control}</div>}
      </div>
      {children && <div className="settings-row-body">{children}</div>}
    </div>
  )
}
