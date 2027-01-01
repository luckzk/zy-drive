// SPDX-License-Identifier: MIT
// SharePoint 向导的后三步：选站点（第 3 步）→ 选文档库
// （第 4 步）→ 命名并保存（第 5 步）。形态照 Drime 工作区
// 卡片：整行可选卡片、已添加置灰、重新获取真刷新、失败行
// 内人话 + 重试（同时右上角 Toast，见 AddMountDialog）。
// 状态都在 AddMountDialog，这里只管呈现与回调。
import type { Dispatch, SetStateAction } from 'react'
import { BrandLogo, IconCheck } from '../icons'
import {
  SHAREPOINT_PRIVATE_HINT,
  driveDisplayName,
  groupSharePointSites,
  driveTypeLabel,
  drivesEmptyText,
  sharePointBindingLabel,
  sharePointBoundMissing,
  sharePointDriveSelectable,
  siteDisplayName,
  sitesEmptyText,
  sitesTruncatedText,
  visibleSharePointSites,
  type SharePointBinding,
  type SharePointDrive,
  type SharePointRebind,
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

// SiteStep — 第 3 步选站点。默认全租户搜索列站点：根站点
// 置顶、「我关注的」是可选快捷分组（拉不到静默不显示），
// 其余站点在「全部站点」。搜索框输入先本地过滤已加载
// 列表，「搜索全部站点」才走服务端按名字搜（大租户列表
// 截断时靠它找全）。粘贴站点 URL 可直达（含文档库链接）。
export function SharePointSiteStep({
  setStep,
  sites,
  sitesLoading,
  sitesError,
  sitesNotice,
  sitesTruncated,
  siteSearch,
  setSiteSearch,
  sitesQuery,
  selectedSite,
  selectSite,
  fetchSites,
  siteUrl,
  setSiteUrl,
  siteUrlLoading,
  siteUrlError,
  resolveSiteUrl,
  requestClose,
  binding,
  bindingKnown,
}: {
  setStep: Dispatch<SetStateAction<WizardStep>>
  sites: SharePointSite[] | null
  sitesLoading: boolean
  sitesError: string | null
  // 列表不完整的人话说明（后端 notice，如只列了根站点）。
  sitesNotice: string | null
  // 站点太多只列了前一部分：明说，不静默截断。
  sitesTruncated: boolean
  siteSearch: string
  setSiteSearch: Dispatch<SetStateAction<string>>
  // 上次实际走服务端搜索用的词（空 = 默认全租户列表）：
  // 本地过滤与「正在看哪份列表」按它判定。
  sitesQuery: string
  selectedSite: SharePointSite | null
  selectSite: (site: SharePointSite) => void
  fetchSites: (search: string) => Promise<void>
  // 粘贴站点 URL 直达（状态在 AddMountDialog）。
  siteUrl: string
  setSiteUrl: Dispatch<SetStateAction<string>>
  siteUrlLoading: boolean
  siteUrlError: string | null
  resolveSiteUrl: () => Promise<void>
  requestClose: () => void
  // 重新授权时这个盘当前绑定的站点 / 文档库：原站点卡片标
  // 「当前绑定」，免得选错站点后在下一步找不到原库。首次
  // 添加为 null。
  binding: SharePointBinding | null
  bindingKnown: boolean
}) {
  const visible = sites ? visibleSharePointSites(sites, siteSearch, sitesQuery) : null
  const groups = visible ? groupSharePointSites(visible) : null
  const localFilterActive =
    !!sites && !!siteSearch.trim() && siteSearch.trim().toLowerCase() !== sitesQuery.trim().toLowerCase()

  const siteCard = (site: SharePointSite) => {
    const selected = selectedSite?.id === site.id
    const bound = bindingKnown && !!binding?.siteId && site.id === binding.siteId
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
          <span className="provider-name">
            {siteDisplayName(site)}
            {site.isRoot && (
              <span className="badge" style={{ marginLeft: 6 }}>
                根站点
              </span>
            )}
            {bound && (
              <span className="badge" style={{ marginLeft: 6 }}>
                当前绑定
              </span>
            )}
          </span>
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
  }

  const section = (title: string, list: SharePointSite[]) =>
    list.length > 0 ? (
      <div key={title} style={{ display: 'grid', gap: 8 }}>
        <div className="hint" style={{ fontWeight: 600 }}>
          {title}
        </div>
        {list.map(siteCard)}
      </div>
    ) : null

  return (
    <>
      <div className="dialog-body">
        <div className="field">
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <label style={{ margin: 0 }}>选站点</label>
            <HelpTip text="默认列这个组织里你有权访问的站点，根站点在最上面，你关注的站点单独一组（拉不到就不显示，不影响选站点）。搜索框输入先过滤下面已列出的站点；站点太多没列全时，点“搜索全部站点”到服务器按名字搜。列表里找不到的站点（比如私有站点你刚被加为成员），粘贴站点链接也能直达，文档库链接也可以。SharePoint 需要工作 / 学校账号。" />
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
            {SHAREPOINT_PRIVATE_HINT}
            {sitesQuery ? `正在看搜索「${sitesQuery}」的结果。` : ''}
            {bindingKnown && binding?.siteId && (
              <>这个网盘现在绑定{sharePointBindingLabel(binding)}，原站点标了「当前绑定」。</>
            )}
          </div>
          <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <input
              className="input"
              style={{ flex: 1, minWidth: 0 }}
              placeholder="按站点名字过滤，例如：项目组"
              autoComplete="off"
              value={siteSearch}
              onChange={(e) => setSiteSearch(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && siteSearch.trim()) void fetchSites(siteSearch.trim())
              }}
            />
            <button
              className="btn"
              type="button"
              disabled={sitesLoading || !siteSearch.trim()}
              onClick={() => void fetchSites(siteSearch.trim())}
            >
              搜索全部站点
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
                看全部站点
              </button>
            )}
          </div>
          <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <input
              className="input"
              style={{ flex: 1, minWidth: 0 }}
              placeholder="或粘贴站点链接直达，例如 https://你的组织.sharepoint.com/sites/项目组"
              autoComplete="off"
              value={siteUrl}
              onChange={(e) => setSiteUrl(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && siteUrl.trim() && !siteUrlLoading) void resolveSiteUrl()
              }}
            />
            <button
              className="btn"
              type="button"
              disabled={siteUrlLoading || !siteUrl.trim()}
              onClick={() => void resolveSiteUrl()}
            >
              {siteUrlLoading ? '打开中…' : '打开链接'}
            </button>
          </div>
          {siteUrlError && (
            <div className="error-box" role="alert" style={{ marginTop: 8 }}>
              {siteUrlError}
            </div>
          )}
        </div>
        {sitesTruncated && sites && <div className="notice-box">{sitesTruncatedText(sites.length)}</div>}
        {sitesNotice && <div className="notice-box">{sitesNotice}</div>}
        {sitesLoading && !sites && <Skeletons />}
        {sitesError && <ListError error={sitesError} loading={sitesLoading} onRetry={() => void fetchSites(sitesQuery)} />}
        {sites && sites.length === 0 && !sitesLoading && (
          <div className="notice-box">{sitesEmptyText(sitesQuery)}</div>
        )}
        {sites && sites.length > 0 && visible && visible.length === 0 && !sitesLoading && (
          <div className="notice-box">
            已列出的站点里没有叫「{siteSearch.trim()}」的。可以点“搜索全部站点”到服务器按名字搜，或粘贴站点 URL 直达。
          </div>
        )}
        {groups && visible && visible.length > 0 && (
          <div style={{ opacity: sitesLoading ? 0.6 : 1, display: 'grid', gap: 12 }}>
            {section('根站点', groups.root)}
            {section('我关注的', groups.followed)}
            {section(sitesQuery ? '搜索结果' : '全部站点', groups.rest)}
          </div>
        )}
        {!selectedSite && sites && sites.length > 0 && (
          <p className="muted">还差一步：点一个站点选上它（或粘贴链接打开），再点下一步选文档库。</p>
        )}
        {selectedSite && localFilterActive && visible && !visible.some((x) => x.id === selectedSite.id) && (
          <p className="muted">已选站点「{siteDisplayName(selectedSite)}」被上面的过滤词挡住了，清空过滤词能看到它；直接点下一步也可以。</p>
        )}
      </div>
      <StepActions
        onBack={() => setStep(2)}
        requestClose={requestClose}
        nextDisabled={!selectedSite || sitesLoading || siteUrlLoading}
        onNext={() => setStep(4)}
      />
    </>
  )
}

// DriveStep — 第 4 步选文档库。alreadyAdded 的库置灰标
// 「已添加」不可选。重新授权时当前绑定的库标「当前绑定」
// 并预选（AddMountDialog 按已存 drive_id 选，不默认选第
// 一个——一路下一步静默换绑正是要防的）；别的已添加库是
// 另一个网盘的，绑定已知时同样不可选。原库不在列表 /
// 绑定没读到时行内明说且不默认选，要求用户明确点选，
// 保存前再走换绑确认。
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
  binding,
  bindingState,
  retryBinding,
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
  binding: SharePointBinding | null
  // 重新授权当前绑定的读取状态；首次添加恒 'idle'。
  bindingState: 'idle' | 'loading' | 'ready' | 'failed'
  retryBinding: () => void
}) {
  const siteName = siteDisplayName(site)
  const bindingKnown = bindingState === 'ready'
  const boundMissing = reauth && sharePointBoundMissing(drives, binding, bindingKnown)
  const bindingUnknown = reauth && (bindingState === 'failed' || (bindingKnown && !binding?.driveId))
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
            {reauth &&
              bindingKnown &&
              binding?.driveId &&
              !boundMissing &&
              (selectedDrive?.id === binding.driveId
                ? `这个网盘现在绑定${sharePointBindingLabel(binding)}，已替你选好；不换库就直接下一步。`
                : `这个网盘现在绑定${sharePointBindingLabel(binding)}，原库标了「当前绑定」；没有替你默认选库，请点一个文档库明确选上它。`)}
            {reauth && bindingState === 'loading' && '正在读取这个网盘现在绑定的文档库，读到前不会替你默认选库。'}
          </div>
        </div>
        {boundMissing && (
          <div className="notice-box" role="alert">
            当前绑定的{sharePointBindingLabel(binding)}不在这个站点的列表里：它可能被删了、你的账号没权限了，或选的不是原来的站点。不会替你默认选别的库——请明确点选一个文档库；选的和原来不同，保存前会再跟你确认换绑。
          </div>
        )}
        {bindingUnknown && (
          <div className="notice-box" role="alert" style={{ display: 'flex', gap: 8, alignItems: 'center' }}>
            <span style={{ flex: 1 }}>
              没读到这个网盘现在绑定的文档库，没法替你预选原库，也不会默认选第一个。请明确点选一个文档库；保存前会再跟你确认绑定到选的这个库。
            </span>
            <button className="btn btn-sm" type="button" onClick={retryBinding}>
              重新读取
            </button>
          </div>
        )}
        {drivesLoading && !drives && <Skeletons />}
        {!drives && !drivesLoading && !drivesError && (
          <div className="notice-box">正在获取这个站点的文档库…</div>
        )}
        {drivesError && <ListError error={drivesError} loading={drivesLoading} onRetry={() => void fetchDrives()} />}
        {drives && drives.length === 0 && !drivesLoading && (
          <div className="notice-box">{drivesEmptyText(siteName)}</div>
        )}
        {drives && drives.length > 0 && (
          <div style={{ opacity: drivesLoading ? 0.6 : 1, display: 'grid', gap: 8 }}>
            {drives.map((drive) => {
              const selected = selectedDrive?.id === drive.id
              const added = !!drive.alreadyAdded
              const bound = bindingKnown && !!binding?.driveId && drive.id === binding.driveId
              const disabled = !sharePointDriveSelectable(drive, { reauth, binding, bindingKnown })
              const sub = bound
                ? '当前绑定：这个网盘现在就挂在这个文档库'
                : added
                  ? reauth
                    ? bindingKnown
                      ? '已添加为另一个网盘，不能换绑到它'
                      : '已添加为网盘（绑定没读到，选它保存前会再确认）'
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
                      {bound ? (
                        <span className="badge" style={{ marginLeft: 6 }}>
                          当前绑定
                        </span>
                      ) : (
                        added && (
                          <span className="badge" style={{ marginLeft: 6 }}>
                            已添加
                          </span>
                        )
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
          <p className="muted">
            {reauth
              ? '还差一步：没有替你默认选库，请点一个文档库明确选上它，再点下一步。'
              : '还差一步：点一个文档库选上它，再点下一步。'}
          </p>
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
  rebind,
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
  // 重新授权选的不是原库（或绑定未知）：保存前弹窗确认，
  // 这一步先行内预告，免得点保存才被弹窗吓一跳。选回原库
  // / 首次添加为 null。
  rebind: SharePointRebind | null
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
        {rebind && (
          <div className="notice-box" role="alert">
            {rebind.unknownBinding
              ? `没读到这个网盘现在绑定的文档库，没法确认选的是不是原来那个。点“保存”会先跟你确认绑定到${rebind.toLabel}，确认后才保存。`
              : `注意：选的不是原来的文档库。保存会把这个网盘从${rebind.fromLabel}换绑到${rebind.toLabel}，点“保存”会先跟你确认，确认后才保存。`}
          </div>
        )}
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
