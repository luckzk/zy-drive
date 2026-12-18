// SPDX-License-Identifier: MIT
// Settings cache 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { CacheInfo, PreviewCacheInfo, Settings } from '../../mygo'
import { formatSize } from '../../lib/format'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Switch, Row } from './shared'

export function CacheSection({
  cacheError,
  cacheInfo,
  cacheLoading,
  clearCache,
  clearMountCache,
  clearingCache,
  clearingMountCache,
  loadCacheInfo,
  loadMountCacheInfo,
  mountCacheInfo,
  mountCacheLoading,
  mountError,
  saveFields,
  saved,
  settingsLoading,
}: {
  cacheError: string | null
  cacheInfo: PreviewCacheInfo | null
  cacheLoading: boolean
  clearCache: () => Promise<void>
  clearMountCache: () => Promise<void>
  clearingCache: boolean
  clearingMountCache: boolean
  loadCacheInfo: () => Promise<void>
  loadMountCacheInfo: () => Promise<void>
  mountCacheInfo: CacheInfo | null
  mountCacheLoading: boolean
  mountError: string | null
  saveFields: (patch: Partial<Settings>) => Promise<boolean>
  saved: Settings | null
  settingsLoading: boolean
}) {
  return (
    <section className="settings-card">
    <SectionHead section="cache" title="缓存" desc="预览缓存与挂载缓存是两个独立子系统，各自的上限与清理分开。清理只清已传完、没打开的文件，云端有原件，不会丢东西。" />
    {settingsLoading || !saved ? (
      <div style={{ display: 'grid', gap: 12 }} aria-label="正在加载缓存设置">
        <Skeleton height={36} width="60%" />
        <Skeleton height={36} width="40%" />
      </div>
    ) : (
      <>
        <Row
          title="预览缓存占用"
          desc={
            cacheLoading
              ? '正在读取缓存大小…'
              : cacheInfo
                ? `${formatSize(cacheInfo.sizeBytes)}（${cacheInfo.fileCount} 个文件），上限 ${cacheInfo.limitMB >= 1024 ? `${cacheInfo.limitMB / 1024} GB` : `${cacheInfo.limitMB} MB`}。`
                : '缓存信息暂不可用（后端没返回）。'
          }
        />
        <Row
          title="预览缓存上限"
          desc="用系统应用打开文件时下载下来的副本；应用内直接预览不进缓存。超上限时按最后访问时间淘汰最久没用的文件；最近 5 分钟内打开过的文件不会被淘汰。改小上限保存后立即裁剪。"
          control={
            <Segmented
              ariaLabel="预览缓存上限"
              value={String(saved.previewCacheLimitMB)}
              onChange={(v) => void saveFields({ previewCacheLimitMB: Number(v) }).then((ok) => { if (ok) void loadCacheInfo() })}
              options={[
                { value: '512', label: '512 MB' },
                { value: '1024', label: '1 GB' },
                { value: '2048', label: '2 GB' },
                { value: '5120', label: '5 GB' },
              ]}
            />
          }
        />
        <Row
          title="退出时清理预览缓存"
          control={
            <Switch
              checked={saved.previewCacheClearOnExit}
              onChange={(next) => void saveFields({ previewCacheClearOnExit: next })}
              label="退出时清理预览缓存"
            />
          }
        />
        <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
          <button className="btn" disabled={clearingCache} onClick={() => void clearCache()}>
            {clearingCache ? '清理中…' : '清理预览缓存'}
          </button>
        </div>
        {cacheError && <div className="error-box">{cacheError}</div>}
        <p className="muted" style={{ marginBottom: 0 }}>
          “清理预览缓存”只清预览缓存，不碰挂载缓存、挂载开关、同步任务和本地索引。
        </p>
        <Row
          title="挂载缓存占用"
          desc={
            mountCacheLoading
              ? '正在读取缓存大小…'
              : mountCacheInfo
                ? `${formatSize(mountCacheInfo.sizeBytes)}（${mountCacheInfo.fileCount} 个文件），上限 ${mountCacheInfo.limitGB} GB。${mountCacheInfo.dirtyCount > 0 ? `其中 ${mountCacheInfo.dirtyCount} 个文件还没上传（${formatSize(mountCacheInfo.dirtyBytes)}）。` : '没有未上传的文件。'}`
                : '缓存信息暂不可用（后端没返回）。'
          }
        />
        <Row
          title="挂载缓存上限"
          desc="挂载到 Finder 的网盘的写回缓存。超上限时先清最久没用的文件；还没上传的文件和正在打开的文件不会被清掉。改小上限保存后立即裁剪。"
          control={
            <Segmented
              ariaLabel="挂载缓存上限"
              value={String(saved.mountCacheLimitGB ?? 5)}
              onChange={(v) => void saveFields({ mountCacheLimitGB: Number(v) }).then((ok) => { if (ok) void loadMountCacheInfo() })}
              options={[
                { value: '2', label: '2 GB' },
                { value: '5', label: '5 GB' },
                { value: '10', label: '10 GB' },
                { value: '20', label: '20 GB' },
              ]}
            />
          }
        />
        <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
          <button className="btn" disabled={clearingMountCache} onClick={() => void clearMountCache()}>
            {clearingMountCache ? '清理中…' : '清理挂载缓存'}
          </button>
        </div>
        {mountError && <div className="error-box">{mountError}</div>}
        <p className="muted" style={{ marginBottom: 0 }}>
          “清理挂载缓存”只清挂载缓存里已传完、没打开的文件，不碰预览缓存、挂载开关和同步任务。
        </p>
      </>
    )}
    </section>
  )
}
