// SPDX-License-Identifier: MIT
// SharePoint 向导的后三步：选站点（第 3 步）→ 选文档库
// （第 4 步）→ 命名并保存（第 5 步）。形态照 Drime 工作区
// 卡片：整行可选卡片、已添加置灰、重新获取真刷新、失败行
// 内人话 + 重试（同时右上角 Toast，见 AddMountDialog）。
// 状态都在 AddMountDialog，这里只管呈现与回调。
import type { Dispatch, SetStateAction } from 'react'
import { BrandLogo, IconCheck } from '../icons'
import {
  driveDisplayName,
  driveTypeLabel,
  drivesEmptyText,
  siteDisplayName,
  sitesEmptyText,
  type SharePointDrive,
  type SharePointSite,
} from '../../lib/sharepoint'
import { HelpTip } from './oauth'
import type { WizardStep } from './providers'

function StepActions({
  backLabel = '上一步',
  onBack,
  requestClose,
  nextLabel = '下一步',
  nextDisabled,
  onNext,
}: {
  backLabel?: string
  onBack: () => void
  requestClose: () => void
  nextLabel?: string
  nextDisabled?: boolean
  onNext: () => void
}) {
  return (
    <div className="dialog-actions">
      <button className="btn" onClick={onBack}>
        {backLabel}
      </button>
      <button className="btn" onClick={requestClose}>
        取消
      </button>
      <button className="btn-primary" disabled={nextDisabled} onClick={onNext}>
        {nextLabel}
      </button>
    </div>
  )
}

function ListError({ error, loading, onRetry }: { error: string; loading: boolean; onRetry: () => void }) {
  return (
    <div className="error-box" style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
      <span style={{ flex: 1 }}>{error}</span>
      <button className="btn btn-sm" type="button" disabled={loading} onClick={onRetry}>
        重试
      </button>
    </div>
  )
}

function Skeletons() {
  return (
    <div aria-hidden="true" style={{ display: 'grid', gap: 8 }}>
      <div className="ws-skeleton" />
      <div className="ws-skeleton" />
      <div className="ws-skeleton" />
    </div>
  )
}

// SiteStep — 第 3 步选站点。默认列「我关注的站点」，搜索框
// 按名字搜（ListSharePointSites 带 search）；清空搜索回到
// 关注列表。重新获取 = 按当前搜索词真刷新。
export function SharePointSiteStep({
  setStep,
  sites,
  sitesLoading,
  sitesError,
  siteSearch,
  setSiteSearch,
  sitesQuery,
  selectedSite,
  selectSite,
  fetchSites,
  requestClose,
}: {
  setStep: Dispatch<SetStateAction<WizardStep>>
  sites: SharePointSite[] | null
  sitesLoading: boolean
  sitesError: string | null
  siteSearch: string
  setSiteSearch: Dispatch<SetStateAction<string>>
  // 上次实际拉取用的搜索词（空 = 关注列表）：空状态文案与
  // 「正在看哪份列表」按它说，不按输入框里还没提交的字。
  sitesQuery: string
  selectedSite: SharePointSite | null
  selectSite: (site: SharePointSite) => void
  fetchSites: (search: string) => Promise<void>
  requestClose: () => void
}) {
  return (
    <>
      <div className="dialog-body">
        <div className="field">
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <label style={{ margin: 0 }}>选站点</label>
            <HelpTip text="默认列你关注的 SharePoint 站点；关注列表里没有的，在下面按名字搜索。SharePoint 需要工作 / 学校账号。" />
            <span style={{ marginLeft: 'auto', display: 'flex', gap: 8 }}>
              <button
                className="btn btn-sm"
                type="button"
                disabled={sitesLoading}
                onClick={() => void fetchSites(sitesQuery)}
              >
                {sitesLoading ? '获取中…' : '重新获取'}
              </button>
            </span>
          </div>
          <div className="hint">
            {sitesQuery ? `正在看搜索「${sitesQuery}」的结果。` : '正在看你关注的站点。'}选一个站点，下一步选它的文档库。
          </div>
          <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <input
              className="input"
              style={{ flex: 1, minWidth: 0 }}
              placeholder="按站点名字搜索，例如：项目组"
              autoComplete="off"
              value={siteSearch}
              onChange={(e) => setSiteSearch(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void fetchSites(siteSearch.trim())
              }}
            />
            <button className="btn" type="button" disabled={sitesLoading} onClick={() => void fetchSites(siteSearch.trim())}>
              搜索
            </button>
            {sitesQuery && (
              <button
                className="btn"
                type="button"
                disabled={sitesLoading}
                onClick={() => {
                  setSiteSearch('')
                  void fetchSites('')
                }}
              >
                看关注的站点
              </button>
            )}
          </div>
        </div>
        {sitesLoading && !sites && <Skeletons />}
        {sitesError && <ListError error={sitesError} loading={sitesLoading} onRetry={() => void fetchSites(sitesQuery)} />}
        {sites && sites.length === 0 && !sitesLoading && (
          <div className="notice-box">{sitesEmptyText(sitesQuery)}</div>
        )}
        {sites && sites.length > 0 && (
          <div style={{ opacity: sitesLoading ? 0.6 : 1, display: 'grid', gap: 8 }}>
            {sites.map((site) => {
              const selected = selectedSite?.id === site.id
              return (
                <button
                  key={site.id}
                  type="button"
                  className={`provider-card${selected ? ' selected' : ''}`}
                  aria-pressed={selected}
                  onClick={() => selectSite(site)}
                >
                  <BrandLogo provider="sharepoint" size={28} />
                  <span style={{ flex: 1, minWidth: 0 }}>
                    <span className="provider-name">{siteDisplayName(site)}</span>
                    {site.webUrl && (
                      <span className="provider-sub" style={{ display: 'block' }}>
                        {site.webUrl}
                      </span>
                    )}
                  </span>
                  {selected && (
                    <span className="provider-check" aria-label="已选">
                      <IconCheck />
                    </span>
                  )}
                </button>
              )
            })}
          </div>
        )}
        {!selectedSite && sites && sites.length > 0 && (
          <p className="muted">还差一步：点一个站点选上它，再点下一步。</p>
        )}
      </div>
      <StepActions
        onBack={() => setStep(2)}
        requestClose={requestClose}
        nextDisabled={!selectedSite || sitesLoading}
        onNext={() => setStep(4)}
      />
    </>
  )
}

// DriveStep — 第 4 步选文档库。alreadyAdded 的库置灰标
// 「已添加」不可选；重新授权时例外可选（这个盘自己就在
// 已添加集合里，选回原来的文档库才能完成重新授权，挪到
// 别的已添加库保存时后端会拦重复）。
export function SharePointDriveStep({
  setStep,
  site,
  drives,
  drivesLoading,
  drivesError,
  selectedDrive,
  selectDrive,
  fetchDrives,
  reauth,
  requestClose,
}: {
  setStep: Dispatch<SetStateAction<WizardStep>>
  site: SharePointSite
  drives: SharePointDrive[] | null
  drivesLoading: boolean
  drivesError: string | null
  selectedDrive: SharePointDrive | null
  selectDrive: (drive: SharePointDrive) => void
  fetchDrives: () => Promise<void>
  reauth: boolean
  requestClose: () => void
}) {
  const siteName = siteDisplayName(site)
  return (
    <>
      <div className="dialog-body">
        <div className="field">
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <label style={{ margin: 0 }}>选文档库</label>
            <span style={{ marginLeft: 'auto', display: 'flex', gap: 8 }}>
              <button className="btn btn-sm" type="button" disabled={drivesLoading} onClick={() => void fetchDrives()}>
                {drivesLoading ? '获取中…' : '重新获取'}
              </button>
            </span>
          </div>
          <div className="hint">
            「{siteName}」的文档库，选一个挂为网盘；每个文档库是独立的文件和容量。
            {reauth && '重新授权选回原来的文档库即可；标「已添加」的也能选。'}
          </div>
        </div>
        {drivesLoading && !drives && <Skeletons />}
        {drivesError && <ListError error={drivesError} loading={drivesLoading} onRetry={() => void fetchDrives()} />}
        {drives && drives.length === 0 && !drivesLoading && (
          <div className="notice-box">{drivesEmptyText(siteName)}</div>
        )}
        {drives && drives.length > 0 && (
          <div style={{ opacity: drivesLoading ? 0.6 : 1, display: 'grid', gap: 8 }}>
            {drives.map((drive) => {
              const selected = selectedDrive?.id === drive.id
              const added = !!drive.alreadyAdded
              const disabled = added && !reauth
              const sub = added
                ? reauth
                  ? '已添加（重新授权选回原来的文档库就选它）'
                  : '已添加为网盘，不能重复添加'
                : [driveTypeLabel(drive.driveType), drive.webUrl ?? ''].filter(Boolean).join(' · ')
              return (
                <button
                  key={drive.id}
                  type="button"
                  className={`provider-card${selected && !disabled ? ' selected' : ''}`}
                  aria-pressed={selected}
                  disabled={disabled}
                  title={disabled ? '这个文档库已经添加为网盘' : undefined}
                  onClick={() => selectDrive(drive)}
                >
                  <BrandLogo provider="sharepoint" size={28} />
                  <span style={{ flex: 1, minWidth: 0 }}>
                    <span className="provider-name">
                      {driveDisplayName(drive)}
                      {added && (
                        <span className="badge" style={{ marginLeft: 6 }}>
                          已添加
                        </span>
                      )}
                    </span>
                    <span className="provider-sub" style={{ display: 'block' }}>
                      {sub}
                    </span>
                  </span>
                  {selected && !disabled && (
                    <span className="provider-check" aria-label="已选">
                      <IconCheck />
                    </span>
                  )}
                </button>
              )
            })}
            {drives.every((d) => d.alreadyAdded) && !reauth && (
              <div className="hint">这个站点的文档库都已经添加过了。回上一步换一个站点，或直接关掉向导用已有的网盘。</div>
            )}
          </div>
        )}
        {!selectedDrive && drives && drives.length > 0 && (
          <p className="muted">还差一步：点一个文档库选上它，再点下一步。</p>
        )}
      </div>
      <StepActions
        onBack={() => setStep(3)}
        requestClose={requestClose}
        nextDisabled={!selectedDrive || drivesLoading}
        onNext={() => setStep(5)}
      />
    </>
  )
}

// NameStep — 第 5 步命名并保存。名字默认「站点名 · 库名」
// （AddMountDialog 在选库时套用建议，这里可改）；保存时
// 后端先探文档库根目录、测通才落盘，所以这一步没有单独
// 的测试按钮。
export function SharePointNameStep({
  setStep,
  site,
  drive,
  displayName,
  setDisplayName,
  group,
  setGroup,
  saving,
  error,
  save,
  requestClose,
}: {
  setStep: Dispatch<SetStateAction<WizardStep>>
  site: SharePointSite
  drive: SharePointDrive
  displayName: string
  setDisplayName: Dispatch<SetStateAction<string>>
  group: string
  setGroup: Dispatch<SetStateAction<string>>
  saving: boolean
  error: string | null
  save: () => Promise<void>
  requestClose: () => void
}) {
  return (
    <>
      <div className="dialog-body">
        <p>
          准备添加 <strong>{displayName.trim() || `${siteDisplayName(site)} · ${driveDisplayName(drive)}`}</strong>
          （SharePoint · 站点「{siteDisplayName(site)}」的文档库「{driveDisplayName(drive)}」
          {group.trim() ? ` · 分组“${group.trim()}”` : ''}）。
        </p>
        <div className="field">
          <label>名字</label>
          <input
            className="input"
            placeholder="例如：项目组 · 文档"
            value={displayName}
            onChange={(e) => setDisplayName(e.target.value)}
          />
          <div className="hint">默认是「站点名 · 库名」，可以改成你顺手的叫法。</div>
        </div>
        <div className="field">
          <label>分组（可选）</label>
          <input
            className="input"
            placeholder="例如：工作、个人，留空为“未分组”"
            value={group}
            onChange={(e) => setGroup(e.target.value)}
          />
        </div>
        <p className="muted">点“保存”会先测这个文档库能不能列出来，测通才保存；测不通不会留下一个坏盘。</p>
        {saving && <div className="notice-box">正在测试并保存网盘，请稍候…</div>}
        {error && (
          <>
            <div className="error-box">{error}</div>
            <div style={{ display: 'flex', gap: 8, marginBottom: 12 }}>
              <button className="btn-primary" disabled={saving || !displayName.trim()} onClick={() => void save()}>
                重试保存
              </button>
              <button className="btn" disabled={saving} onClick={() => setStep(4)}>
                返回选文档库
              </button>
            </div>
          </>
        )}
        {!displayName.trim() && <p className="muted">还差一步：请填写名字。</p>}
      </div>
      <div className="dialog-actions">
        <button className="btn" disabled={saving} onClick={() => setStep(4)}>
          上一步
        </button>
        <button className="btn" disabled={saving} onClick={requestClose}>
          取消
        </button>
        {!error && (
          <button className="btn-primary" disabled={saving || !displayName.trim()} onClick={() => void save()}>
            {saving ? '保存中…' : '保存'}
          </button>
        )}
      </div>
    </>
  )
}
