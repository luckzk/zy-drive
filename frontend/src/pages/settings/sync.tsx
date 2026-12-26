// SPDX-License-Identifier: MIT
// Settings sync 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { Settings } from '../../mygo'
import { t, type Lang } from '../../lib/i18n'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Switch, Row } from './shared'

export function SyncSection({
  commitNumber,
  lang,
  saveFields,
  saved,
  settingsLoading,
}: {
  commitNumber: (field: 'syncConcurrency' | 'syncScanConcurrency' | 'syncSpeedLimitKBps' | 'syncDeleteGateMaxCount' | 'syncDeleteGateMaxPercent', raw: string, el: HTMLInputElement) => void
  lang: Lang
  saveFields: (patch: Partial<Settings>) => Promise<boolean>
  saved: Settings | null
  settingsLoading: boolean
}) {
  return (
    <section className="settings-card">
    <SectionHead section="sync" title={t(lang, 'syncDefaults')} desc="新建同步任务时用这些默认值；已经建好的任务不受影响，各自保留原来的设置。改动自动保存，不用点保存。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载同步默认设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        <Row
          title="默认比较方式"
          desc="目标网盘支持上传保留源修改时间时（OneDrive/Google Drive/Dropbox/Box/pCloud/Drime/本地），跨盘大小 + 修改时间对比成立；不支持的（S3/R2、MEGA、天翼云盘）新建跨盘任务自动用「仅大小」。任务里可手动改。"
          control={
            <Segmented
              ariaLabel="默认比较方式"
              value={saved.syncCompare}
              onChange={(v) => void saveFields({ syncCompare: v as Settings['syncCompare'] })}
              options={[
                { value: 'size+time', label: '大小 + 修改时间' },
                { value: 'size', label: '仅大小' },
                { value: 'checksum', label: '校验值' },
              ]}
            />
          }
        />
        <Row
          title="冲突处理默认策略"
          desc="V0.1 引擎的冲突规则是固定的（新版占原名、另一份保留为冲突副本），其他策略后续版本再提供。"
          control={
            <Segmented
              ariaLabel="冲突处理默认策略"
              value={saved.syncConflict}
              onChange={(v) => void saveFields({ syncConflict: v })}
              options={[
                { value: 'keep-both', label: '保留双方' },
                { value: 'ask', label: '每次询问', disabled: true },
                { value: 'newer-wins', label: '直接覆盖', disabled: true },
              ]}
            />
          }
        />
        <Row
          title="默认并发数（1–16）"
          desc="同步时同时传几个文件（默认 4）。Drime 遇到 429 可能罚 15 小时，并发别乱调高；已建任务的并发在下次运行时取最新设置。"
          control={
            <input
              className="input"
              type="number"
              min={1}
              max={16}
              style={{ width: 120 }}
              key={`sync-concurrency-${saved.syncConcurrency}`}
              defaultValue={saved.syncConcurrency}
              onBlur={(e) => commitNumber('syncConcurrency', e.target.value, e.target)}
            />
          }
        />
        <Row
          title="扫描并行数（1–8）"
          desc="同步前扫描文件夹时同时列几个目录（默认 1，最稳）。调大嵌套文件夹扫得快，但可能触发网盘限流（429）；源和目标两边合计不超过这个数，建文件夹也一样。"
          control={
            <input
              className="input"
              type="number"
              min={1}
              max={8}
              style={{ width: 120 }}
              key={`sync-scan-concurrency-${saved.syncScanConcurrency}`}
              defaultValue={saved.syncScanConcurrency}
              onBlur={(e) => commitNumber('syncScanConcurrency', e.target.value, e.target)}
            />
          }
        />
        <Row
          title="限速（KB/s，0 = 不限速）"
          desc="同步与传输的全局上限：所有同步/下载加起来不超过这个速度（不是每个文件一路）。预览与播放不受此限速影响。0 = 不限速。"
          control={
            <input
              className="input"
              type="number"
              min={0}
              style={{ width: 120 }}
              key={`sync-speed-${saved.syncSpeedLimitKBps}`}
              defaultValue={saved.syncSpeedLimitKBps}
              onBlur={(e) => commitNumber('syncSpeedLimitKBps', e.target.value, e.target)}
            />
          }
        />
        <Row
          title="同步删除总开关"
          desc="默认关：同步永远不删文件。"
          control={<Switch checked={saved.syncDeleteDefault} onChange={(v) => void saveFields({ syncDeleteDefault: v })} label="同步删除总开关" />}
        />
        <Row
          title="删除安全闸：数量上限"
          desc="一次同步里删除超过这么多个文件，就先拦下来问你（默认 20 个）。正好等于上限时不拦。只在总开关开着时生效：开着时，镜像 / 双向同步才可以按计划删目标端文件；每个任务也可以单独覆盖（任务编辑器里“删除目标端文件”）。"
          control={
            <input
              className="input"
              type="number"
              min={1}
              max={100000}
              style={{ width: 120 }}
              key={`sync-gate-count-${saved.syncDeleteGateMaxCount}`}
              defaultValue={saved.syncDeleteGateMaxCount}
              onBlur={(e) => commitNumber('syncDeleteGateMaxCount', e.target.value, e.target)}
            />
          }
        />
        <Row
          title="删除安全闸：比例上限（%）"
          desc="一次同步里删除超过目标端文件这么大的比例，也拦下来问你（默认 10%）。目标端文件很少时，删 1 个也可能触发——例如目标只有 1 个文件，删 1 个就是 100%。"
          control={
            <input
              className="input"
              type="number"
              min={1}
              max={100}
              style={{ width: 120 }}
              key={`sync-gate-percent-${saved.syncDeleteGateMaxPercent}`}
              defaultValue={saved.syncDeleteGateMaxPercent}
              onBlur={(e) => commitNumber('syncDeleteGateMaxPercent', e.target.value, e.target)}
            />
          }
        />
      </>
    )}
    </section>
  )
}
