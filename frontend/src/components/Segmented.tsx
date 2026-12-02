// SPDX-License-Identifier: MIT
// Segmented — Drime 式分段选择（2–4 个互斥选项）：容器是 pill 组，
// 激活段是白色 pill（边框 + 轻阴影），与顶栏 tabs 同一视觉语言。
// 原是 Settings.tsx 的本地组件（v0.52.0 抽出）：同步任务编辑器的
// “执行位置”（本机 / 指定 Agent）也用它，不再各写一份。
export default function Segmented<T extends string>({
  options,
  value,
  onChange,
  ariaLabel,
}: {
  options: { value: T; label: string; disabled?: boolean }[]
  value: T
  onChange: (v: T) => void
  ariaLabel: string
}) {
  return (
    <div className="segmented" role="group" aria-label={ariaLabel}>
      {options.map((o) => (
        <button
          key={o.value}
          type="button"
          className={`segmented-btn${value === o.value ? ' segmented-btn-active' : ''}`}
          aria-pressed={value === o.value}
          disabled={o.disabled}
          onClick={() => onChange(o.value)}
        >
          {o.label}
        </button>
      ))}
    </div>
  )
}
