// SPDX-License-Identifier: MIT
// Settings cache 节（2026-12-17 从 Settings.tsx 拆出，纯机械搬移：
// 状态与 handler 仍在 SettingsPage，面板常驻不卸载，切 tab 不丢状态）。
import type { GalleryThumbCacheInfo, PreviewCacheInfo, Settings } from '../../mygo'
import { formatSize } from '../../lib/format'
import { Skeleton, staggerStyle } from '../../components/motion'
import Segmented from '../../components/Segmented'
import { SectionHead, Switch, Row } from './shared'

export function CacheSection({
  cacheError,
  cacheInfo,
  cacheLoading,
  clearCache,
  clearingCache,
  loadCacheInfo,
  saveFields,
  saved,
  settingsLoading,
  galleryThumbInfo,
  clearGalleryThumb,
  clearingGalleryThumb,
  loadGalleryThumbInfo,
}: {
  cacheError: string | null
  cacheInfo: PreviewCacheInfo | null
  cacheLoading: boolean
  clearCache: () => Promise<void>
  clearingCache: boolean
  loadCacheInfo: () => Promise<void>
  saveFields: (patch: Partial<Settings>) => Promise<boolean>
  saved: Settings | null
  settingsLoading: boolean
  galleryThumbInfo: GalleryThumbCacheInfo | null
  clearGalleryThumb: () => Promise<void>
  clearingGalleryThumb: boolean
  loadGalleryThumbInfo: () => Promise<void>
}) {
  return (
    <section className="settings-card">
    <SectionHead section="cache" title="缓存" desc="用其他应用打开文件时下载的副本缓存在本机。清理只清缓存副本，云端有原件，不会丢东西。" />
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
          desc="用其他应用打开文件时下载下来的副本；应用内直接预览不进缓存。超上限时按最后访问时间淘汰最久没用的文件；最近 5 分钟内打开过的文件不会被淘汰。改小上限保存后立即裁剪。"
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
        <Row
          title="画廊缩略图缓存占用"
          desc={
            galleryThumbInfo
              ? `${formatSize(galleryThumbInfo.sizeBytes)}（${galleryThumbInfo.fileCount} 张），上限 ${galleryThumbInfo.limitMB >= 1024 ? `${galleryThumbInfo.limitMB / 1024} GB` : `${galleryThumbInfo.limitMB} MB`}。各网盘的缩略图（原生接口拿到的和本机生成的）都缓存在系统缓存目录里，系统可能清理它，删了打开画廊会自动重新生成，不丢云端数据。`
              : '画廊缩略图缓存信息暂不可用（后端没返回）。'
          }
        />
        {galleryThumbInfo?.sources?.map((src) => (
          <Row
            key={src.sourceId}
            title={`画廊来源 · ${src.sourceName}`}
            desc={`${formatSize(src.sizeBytes)}（${src.fileCount} 张）`}
          />
        ))}
        <Row
          title="画廊缩略图缓存上限"
          desc="超上限时按最后访问时间淘汰最久没看的缩略图；改小上限保存后立即裁剪。清理只清缩略图，打开画廊时按需重新生成，网盘原图不动。"
          control={
            <Segmented
              ariaLabel="画廊缩略图缓存上限"
              value={String(saved.galleryThumbCacheLimitMB || 1024)}
              onChange={(v) => void saveFields({ galleryThumbCacheLimitMB: Number(v) }).then((ok) => { if (ok) void loadGalleryThumbInfo() })}
              options={[
                { value: '256', label: '256 MB' },
                { value: '512', label: '512 MB' },
                { value: '1024', label: '1 GB' },
                { value: '2048', label: '2 GB' },
              ]}
            />
          }
        />
        <div style={{ display: 'flex', gap: 8, marginBottom: 12, flexWrap: 'wrap' }}>
          <button className="btn" disabled={clearingGalleryThumb} onClick={() => void clearGalleryThumb()}>
            {clearingGalleryThumb ? '清理中…' : '清理画廊缩略图缓存'}
          </button>
        </div>
        {cacheError && <div className="error-box">{cacheError}</div>}
        <p className="muted" style={{ marginBottom: 0 }}>
          “清理预览缓存”只清预览缓存，不碰 Finder 挂载的本地副本、同步任务和本地索引。
        </p>
      </>
    )}
    </section>
  )
}
