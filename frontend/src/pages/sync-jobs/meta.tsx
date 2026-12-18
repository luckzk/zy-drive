// SPDX-License-Identifier: MIT
// SyncJobs 胶囊/meta 展示组件（自 SyncJobs.tsx 机械拆分，行为不变）。
import type { JobProgress, Mount, SyncJob } from '../../mygo'
import { BrandLogo } from '../../components/icons'
import { lastRunLabel, lastRunTone, jobSideDisplay, isRootTarget, scheduleLabel } from './utils'
import type { MetaTone, JobSideDisplay } from './utils'

export type MetaItem = { text: string; tone?: MetaTone }

export function MetaPills({ items, className }: { items: MetaItem[]; className?: string }) {
  return (
    <div className={`meta-pills${className ? ` ${className}` : ''}`}>
      {items.map((it, i) => (
        <span key={`${i}-${it.text}`} className={`meta-pill${it.tone ? ` meta-pill-${it.tone}` : ''}`}>
          {it.text}
        </span>
      ))}
    </div>
  )
}

// jobMetaItems: 卡片与详情头共用的 meta 胶囊（已停用/已暂停、
// 定时/持续、不落盘、上次运行），两处同一口径不再分叉。
// 「已停用」是 enabled=false（不再定时/持续运行，不影响正在跑
// 的这一轮）；「已暂停」只指运行中的本轮被暂停（p.paused 且
// running，旧状态不冒充）——两者同名混淆正是本次改名的起因，
// 胶囊里也分开报、都用黄。
export function jobMetaItems(job: SyncJob, p?: JobProgress): MetaItem[] {
  return [
    ...(job.enabled === false ? [{ text: '已停用', tone: 'amber' as MetaTone }] : []),
    ...(p?.paused && p.running ? [{ text: '已暂停', tone: 'amber' as MetaTone }] : []),
    job.continuous
      ? { text: '持续同步', tone: 'cyan' as MetaTone }
      : { text: `定时：${scheduleLabel(job.schedule)}`, tone: 'blue' as MetaTone },
    ...(job.noSpool ? [{ text: '不落盘', tone: 'purple' as MetaTone }] : []),
    { text: lastRunLabel(job, p), tone: lastRunTone(job, p) },
  ]
}



// JobRoute 源→目标一行：图标 + 网盘名 + 文件夹路径，过长
// 省略号截断、悬停看完整。compact（左侧任务卡片）上下两行
// 小字，源一行、目标一行。
export function JobRoute({ mounts, job, compact = false }: { mounts: Mount[]; job: SyncJob; compact?: boolean }) {
  const src = jobSideDisplay(mounts, job.srcMount, job.srcRef)
  const dst = jobSideDisplay(mounts, job.dstMount, job.dstRef || job.dstCurrentRef || '')
  const side = (s: JobSideDisplay) => (
    <span className="job-route-side" title={s.full}>
      {s.mount ? (
        <BrandLogo provider={s.mount.provider} endpointHost={s.mount.endpointHost} size={compact ? 15 : 18} />
      ) : (
        <BrandLogo provider="local" size={compact ? 15 : 18} />
      )}
      <span className="job-route-text">
        <span className="job-route-name">{s.name}</span>
        {s.path && <span className="job-route-path"> {s.path}</span>}
      </span>
    </span>
  )
  if (compact) {
    return (
      <div className="job-route job-route-compact">
        {side(src)}
        <span className="job-route-arrow" aria-hidden>↓</span>
        {side(dst)}
      </div>
    )
  }
  return (
    <div className="job-route">
      {side(src)}
      <span className="job-route-arrow" aria-hidden>→</span>
      {side(dst)}
    </div>
  )
}

// isRootTarget: the target selection is the mount root — no folder
// picked. Cloud mounts address their root as "" (rootRef); local
// mounts as "local://<abs path>" against rootRef <abs path>; the
// pseudo-local root is "local:///". A single file is NOT a root:
// file-to-file sync is legitimate and must not trip this.
