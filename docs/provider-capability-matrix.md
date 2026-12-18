# 各网盘能力对比矩阵（2026-12-04）

> **当前基线：v0.67.0。** 本文档是 `docs/provider-capabilities.md`
> （2026-11-26，五家）的继任者：旧文档的 5 列结构装不下 9 家云盘 +
> 本地文件夹的完整对比，且它记录的七处不一致到 2026-11-30 已基本
> 解决（见 §6），故另起本文档为准，旧文档只留指向与历史对照。
>
> **核对方法：** 每一格以代码为准，不以 Caps 标志为准——
> `internal/storage/provider.go`（核心 8 方法 + 15 个可选接口，见 §0；
> 另有 `IDStatter` / `SeekableSource` 两个内部接口——收藏重锚定 /
> 可 seek 源，不进能力表）、
> `internal/domain/caps.go`（Caps 结构）、10 家驱动的 `Caps()` 与方法表
> （`internal/storage/providers/*/*.go`）、契约测试
> `internal/storage/contracttest/contract.go`（`AssertCapsMatchInterfaces`，
> 断言 Versioner / Copier / Sharer / ShareRevoker / ShareLister /
> TrashLister / Presigner / ResumableUploader 八项“有方法 ⇔ 标志 true”）、
> `internal/app/share.go` / `internal/app/versions.go` /
> `internal/app/fileops.go` / `internal/app/transfers.go` /
> `internal/sync/*.go`、前端 `InspectorInfo.tsx` / `FileBrowser.tsx` /
> `Shares.tsx` 的 Caps 读点。代码核实不了的项标“待真账号验证”，不猜。
>
> **本文档的用途：新盘接入的判定清单。** 接入新盘时，逐项过一遍 §1
> 的 A–G 各表，每个功能点都要有结论：**做**（有接口/Caps，照 §4 接入）、
> **不做及原因**（API 没有、已验证不可行、或排期未到）、**不适用**
> （该盘无此概念，如本地文件夹无分享）。§4 就是按这个口径写的逐项
> 核对清单：§4.1 是必须做的登记项，§4.2 是按需接的接口，§4.3 是不要
> 做的坑。判定结论写进该盘的接入记录，不留“没看”或“不知道”的项。
>
> **活文档规则（用户 2026-11-30 定）：** 后续出现新功能点，先补进
> 矩阵的对应表格（并同步补进 §4 接入清单），再做功能；不要只改代码
> 不改矩阵。矩阵落后于代码时，以矩阵为准补记，不以“代码里有”当作
> 已登记。
>
> 图例：✓ 支持 · ✗ 不支持 · △ 部分支持（看备注）· — 不适用。
> 天翼云盘列新增于 2026-12-02（Phase 5）：格里写“mock 已验”的都只有 mock 测试，
> 没有一项在真账号上跑过；“真账号待 Phase 6”的格子在 Phase 6 打勾后才改。
> “支持”指代码里有对应方法且契约测试能对上 Caps；“不支持”指无方法
> 且 Caps 为 false。

## 0. 接口总览：从真实接口派生的功能点

核心接口（10 家 + 本地全实现）：`List / Stat / OpenRead / Upload /
Mkdir / Rename / Delete / Caps`（`internal/storage/provider.go:79`）。

可选接口（类型断言探测，无方法即无能力）：

| 可选接口 | 方法 | Caps 键 |
|---|---|---|
| `Searcher` | `Search` | `SupportsSearch`（仅服务端搜索算 true） |
| `DeltaSource` | `Delta` | `SupportsDelta` |
| `Sharer` | `Share` | `SupportsShare` |
| `ShareRevoker` | `RevokeShare` | `SupportsRevokeShare` |
| `ShareLister` | `ListShares` | `SupportsShareList` |
| `TrashLister` | `ListTrash` / `RestoreTrash` / `DeleteTrashForever` | `SupportsTrashList` |
| `Presigner` | `PresignedURL` | `SupportsPresignedURL` |
| `Copier` | `Copy` | `SupportsServerSideCopy` |
| `Versioner` | `Versions` / `Restore` | `SupportsVersions` |
| `Thumber` | `Thumbnail` | `SupportsThumbnail` |
| `QuotaSource` | `Quota` | （无对应 Caps 键；UI 直接断言） |
| `ResumableUploader` | `ResumeState` / `UploadResumable` | `SupportsResumableUpload` |
| `RangedReader` | `OpenReadRange` | （无对应 Caps 键；预览代理与播放器直接断言） |
| `DirectURLer` | `DirectURL` | （无对应 Caps 键；仅供应用内预览） |
| `SessionExporter` | `ExportSession` | （MEGA 专用；无 Caps 键） |

注意：`QuotaSource`、`DirectURLer` 与 `RangedReader` 没有 Caps 键——UI 与应用层直接
类型断言。新盘接入时不要给它们发明 Caps 键（见 §4）。`RangedReader`（Phase 3，
v0.61.0）10 家全接：预览代理的 Range 请求与 mpv 播放器拖进度直接走它，
不走 `OpenRead` + 丢弃前缀的慢 seek；`domain/caps.go:17–58` 无对应键是
有意的，不是漏登记。

## 1. 完整对比表

### 表 A：认证与接入

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 认证方式 | OAuth | OAuth | OAuth | AK + SK | PAT | OAuth | OAuth | 邮箱 + 密码 | 扫码登录（主）/ 账号密码（备用；-133 走短信验证码） | 无 |
| 一键授权（内置应用） | ✓ Azure 应用 ZyDrive-app | ✓ Google 应用 ZyDrive-app | ✓ ZyDrive-app | — | — | ✗ 无内置，须自建应用 | ✗ 无内置，须自建应用 | — | —（无 OAuth，无内置应用概念） | — |
| 内置 Client ID 存放 | `internal/app/builtin-oauth-clients.json`（公开标识、非密钥） | 同左 | 同左 | — | — | （无；自建应用存本机 `custom-oauth-clients.json`） | 同左 | — | — | — |
| 凭证形态 | refresh token | refresh token | refresh token | AccessKey + SecretKey | Bearer PAT（永不过期） | refresh token | refresh token | 会话（`ExportSession` 导出 session + master key；**不存密码**） | 会话（sessionKey/sessionSecret/DEVICEID + refreshToken；**不存密码**；扫码/密码登录后由后端持有，10 分钟单次交接） | — |
| 凭证过期注意 | refresh token 约 90 天不用失效 | 测试模式 refresh token 7 天过期（发布后才长效） | — | — | PAT 不过期 | — | — | 会话可被服务器拒（曾锁号报 -16；重置密码后旧会话继续有效） | refreshToken 每次刷新换新并写回（方案 B）；accessToken 有效期服务端未明示，按需刷新兜底 | — |
| 接入前置 | — | — | 容量接口需 `account_info.read` scope（2026-11-26 已勾选并重授权） | endpoint + region + 桶名 | 需选工作区（容量按工作区） | 自建应用注册指南见 `docs/oauth-apps/` | 自建应用；欧洲区自动探测（`eapi.pcloud.com`） | — | —（无 scope、无工作区、无区域探测；Phase 0 可达性 spike：三域名均可达，Agent 可直接跑 189 任务，见计划 §4.5） | 本机路径 |

### 表 B：核心操作

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 浏览 List | ✓ Graph children | ✓ files.list（`in parents`） | ✓ list_folder | ✓ ListObjectsV2 | ✓ file-entries | ✓ list folders/items | ✓ listfolder | ✓ 内存树遍历 | ✓ listFiles（pageSize=1000；文件夹在前、文件在后） | ✓ os.ReadDir |
| 单个元数据 Stat | ✓ | ✓ | ✓ | ✓ HeadObject | ✓ | ✓ | ✓ | ✓ | ✓（resolve 逐步走 idMap；根 ""→-11） | ✓ os.Stat |
| 下载 OpenRead | ✓ | ✓（流式；原生文档走 `files.export`，见 quirks） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓（直链现取，302 Location；不带会话头） | ✓ os.Open |
| 范围下载 OpenReadRange（`RangedReader`，Phase 3，v0.61.0） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待验） | ✓（mock 已验，真账号待 Phase 6） | ✓（真实临时目录） |
| 上传 Upload | ✓ 单段 / 会话分片 | ✓ 单段 / 可续传上传 | ✓ 单段 / 会话 | ✓ 单段 / multipart | ✓ 单段 / multipart | ✓ 单段 / 会话分片 | ✓ 单段 | ✓ 分片（go-mega 内部分片） | ✓ CAS 秒传 + 分片（10/20/50+ MiB 按文件大小；并发 3，每片 3 次重试） | ✓ 直写 |
| 上传保留源修改时间（v0.72.56，`SupportsPreserveModTime`） | ✓ `fileSystemInfo.lastModifiedDateTime` | ✓ metadata `modifiedTime` | ✓ `client_modified` | ✗ Last-Modified 是系统字段不可改 | ✓ `lastModified`（毫秒，上传或 metadata 接口） | ✓ `content_modified_at` | ✓ `mtime` 参数（unix 秒） | ✗ go-mega 无 mtime 入口 | ✗ PC 协议无指定时间字段 | ✓ Chtimes |
| 分片大小（MinPartSize） | 5 MiB | 32 MiB | 4 MiB | 5 MiB | 5 MiB | 会话定（实测 8 MiB） | 0（无分片） | 0（go-mega 内部分片） | 10 MiB（CAS 切片下限；同步引擎只把大于一片的文件走续传） | 0 |
| 新建文件夹 Mkdir | ✓ | ✓ | ✓ | ✓ 零字节占位对象 + `/` | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| 重命名 / 同盘移动 Rename | ✓ PATCH | ✓ PATCH | ✓ move_v2 | △ CopyObject + DeleteObject（**非原子**） | ✓ POST 改名 | ✓ | ✓ | ✓ | ✓ 批量任务 MOVE（mock 已验：改名取响应 id 更新 idMap，移动保留原 id；真账号待 Phase 6） | ✓ 本地 rename |
| 删除 Delete | ✓ 进回收站 | ✓ 移入回收站（`trashed=true`） | ✓ delete_v2，进回收站 | ✗ 永久删除（无回收站；文件夹按前缀批量删，v0.68.0 已修，mock 已验） | ✓ 进回收站 | ✓ 进回收站 | ✓ 进回收站 | ✓ 进回收站 | ✓ 进回收站（批量任务 DELETE；文件夹服务端递归 mock 已验；真账号待 Phase 6） | ✗ 永久删除（`os.RemoveAll` 递归） |
| 跨盘移动 MoveNodes | ✓ 复制 + 成功后删源（失败绝不删源） | ✓ 同左 | ✓ 同左 | ✓ 同左 | ✓ 同左 | ✓ 同左 | ✓ 同左 | ✓ 同左 | 同左 | ✓ 同左 |
| 服务端复制（同盘 Copier） | ✗ | ✗（`files.copy` 语义不同，Caps false 是对的） | ✓ copy_v2 | ✓ CopyObject | ✗ | ✗ | ✗ | ✗ | ✓ 批量任务 COPY（mock 已验：新 id 取自 successedFileIdList[0]；真账号待 Phase 6） | ✗ |
| 跨盘复制 | 全部走 OpenRead → Upload 流式（Copier 只在同盘同 Mount 生效，`internal/app/transfers.go:750`） | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 |

### 表 C：分享

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 建分享链接 Share | ✓ Graph 创建 | ✓ | ✓ create_shared_link_with_settings | ✗ 无文件级分享（可分享的是预签名直链，见表 D） | ✓ | ✓（v0.22.0 修：分享端点是 `PUT /files/{id}`，`POST …/shared_links` 不存在） | ✓ getfilepublink | ✓ go-mega Link | ✗ v1 不做（无分享接口，D5；Phase 7 研究网页版） | ✗ |
| 列出全部已分享 ListShares | ✗（API 无列出全部的调用） | ✗（只有 `shared` 标志 + 全树扫描，无 list 接口） | ✓ sharing/list_shared_links | ✗ | ✗ | ✗ | ✓ /listpublinks | ✗ | ✗ v1 不做（同上） | ✗ |
| 撤销分享 RevokeShare | ✓ | ✓ | ✓ | ✗ | ✓ | ✓ | ✓ | ✗（go-mega 无 disable-export；UI 显示“请到官网删除”，不给死按钮） | ✗ v1 不做（同上） | ✗ |
| 文件夹可分享 | ✓ | ✓ | ✓ | — | ✓ | ✗ 仅文件（`box: cannot share a folder`） | ✗ 仅文件（`pcloud: cannot share a folder`） | ✗ 仅文件（`mega: cannot share a folder`） | —（v1 无分享） | — |
| 过期时间报告 | ✗ 不填（UI 显示“有效期未知”） | ✗ 同左 | ✗ 同左 | — | ✓ 唯一报告真实 `expires_at` 的一家 | ✗ 同左 | ✗ 同左 | ✗ 同左 | —（v1 无分享） | — |
| 过期 / 密码设置 | 无入口：`Sharer` 接口无此参数；ZyDrive 从不主动设过期；想设去各家官网 | 同左 | 同左 | — | 同左 | 同左 | 同左 | 同左 | 不适用：v1 无分享 | — |
| 分享页（v0.26.0） | 不在侧栏（无 ListShares） | 不在侧栏 | ✓ 在侧栏 | 不在侧栏 | 不在侧栏 | 不在侧栏 | ✓ 在侧栏 | 不在侧栏 | 不在侧栏（无 ListShares） | 不在侧栏 |

### 表 D：版本 / 断点续传 / 变更通知 / 搜索 / 容量 / 直链 / 缩略图 / 回收站列表

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|
| 回收站列表 TrashLister（`ListTrash` / 还原 / 彻底删除，v0.32.0） | ✓（mock 已验；真账号 400 已发现 2026-11-30，drive-scoped 修复待 Mac 验） | ✓（mock 已验，TestDriveTrash） | ✗（API 无列出全部回收站的调用） | —（无回收站） | ✗（API 无回收站列表接口） | ✓（mock 已验，TestBoxTrash） | ✓（mock 已验，TestPcloudTrash） | ✓（mock 已验，TestMegaTrash；删除时间/原路径不报告） | ✗（v1 不做；2026-12-04 已探：PC 协议无列表/还原端点，停做） | —（无回收站） |
| 历史版本 Versions / 恢复 | ✓ | ✓（revisions.list；恢复是下载旧版后重传为新 head——Google Drive v3 无服务端恢复端点） | ✓ list_revisions + restore | ✓ ListObjectVersions + GetObject(versionId)（未开版本控制时返回空列表、不报错；**R2 不支持版本控制**，只能验到空列表） | ✗ API 无版本 | ✗ | ✗ | ✗ | ✗（未发现版本接口） | ✗ |
| 断点续传（跨重启，ResumableUploader） | ✓（v0.23.0：会话持久化 `upload_sessions`） | ✓（v0.23.0，同左） | ✓（v0.23.0，同左） | ✓（v0.23.0：手写 multipart + 持久化会话） | ✓（v0.9.1 起：uploadId + 已完成片持久化 SQLite） | ✓（v0.23.0：会话 id + part_size + 过期 + 已提交片持久化） | ✗（P3 未做；中断从头传） | ✗（**已验证不可行**：go-mega 上传持每调用随机 key + 内存 MAC 链、无重建路径，且 MEGA 无 part-list 查询） | ✓（mock 已验：getUploadFileStatus 查已传字节 + SQLite 会话表；真账号待 Phase 6） | — 不需要（本地复制） |
| 变更通知 Delta | ✓ `/me/drive/root/delta` | ✓ `changes.list` | ✓ list_folder cursor + longpoll | ✗ 全量扫描 + ETag 比对 | ✗ 全量扫描 | ✗ 全量扫描（Box Events API 能否接成 DeltaSource **待核实**） | ✗ 全量扫描 | ✗ 全量扫描（全树遍历慢） | ✗ 全量扫描（v1 不做，Phase 7） | — |
| Delta 的实际消费方 | 仅 FUSE watcher（`internal/mount/watcher.go:93`，delta 的盘 60 秒、无 delta 的盘 5 分钟轮询已访问目录）；**同步引擎不用 Delta**，同步是全量递归扫描（`internal/sync/scan.go` 的 `scanInto`）+ 基线比对 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 |
| 服务端递归列举 RecursiveLister（v0.72.62，同步全量扫描优先用、失败回退逐层） | ✗ 逐层列目录（delta 是变更游标、非全树列举） | ✓ `files.list` 全局分页（pageSize=1000）+ 父链建路径；全局分页扫小文件夹可能慢于逐层；直子交叉校验防漏（mock 已验，真账号待验） | ✓ `list_folder` recursive=true（limit=2000 + cursor 分页，mock 已验，真账号待验） | ✗ 逐层（ListObjectsV2 前缀分页本可全树，未接） | ✗ 逐层 | ✗ 逐层 | ✗ 逐层 | ✗ 逐层 | ✗ 逐层 | ✗ 逐层（本地 walk） |
| 服务端搜索 Search | ✓ Graph search（`$top=100`） | ✓ files.list `q=name contains …`（pageSize=100；结果无父路径，深文件导航回退到根） | ✓ search_v2（最多翻 10 页） | ✗ 走本地文件名索引 | ✓ file-entries?query=（perPage=50；结果靠 `rebuildPath` 爬 parent_id 重建路径；429 中途会整个搜索报限流） | ✓ /search（`type=file`，limit=100；只搜文件不搜文件夹） | ✓（返回带 path 的结果） | △ 仅客户端全树遍历（`Caps.SupportsSearch=false`，大库慢；仍进本地索引） | ✗ 走本地文件名索引（v1 不做，D5；Phase 7 网页版范围搜索） | ✗ 走本地文件名索引 |
| 容量 Quota | ✓ | ✓ | ✓ | ✗ 无桶级配额 API（UI 显示“不限量”） | ✓ 按工作区（`/user/space-usage?workspaceId=`，used + available） | ✓ | ✓ | ✓（50 GB，实测账号） | ✓ getUserSizeInfo（total/used；免费账号 2 GB/天上传上限见表 G） | ✓ 磁盘总量（`statfs`，是整个文件系统的量、非文件夹配额） |
| 家庭云 Family Cloud（v0.67.0，**免费功能**） | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✓ 第二 Mount（`cloud189_cloud_type=family`）：家庭会话密钥与个人云同批下发、不重新登录；容量取 `familyCapacityInfo`；家庭云→个人云服务端转存（COPY 批量任务 + `copyType:"2"`，同名保留双方、不覆盖）；个人云→家庭云无服务端端点，走同步引擎下载再上传。mock 已验（驱动 15 测 + App 2 测），真账号待验（见 §5.2 与 `docs/189-family-cloud.md`） | — |
| 预签名直链 PresignedURL（带真实过期，可复制出应用） | ✗（`@microsoft.graph.downloadUrl` 是预览内部链接，Graph 不报过期，诚实地不实现） | ✗ | ✗（Dropbox 用临时链接，无 Presigner） | ✓（唯一一家） | ✗（API v1 无签名 URL 端点；条目的 `url` 是 API 路径、不是免 Bearer 链接） | ✗（Box 用临时下载链接） | ✗（`getfilelink` 是 DirectURL，不是 Presigner） | ✗ | ✗（直链走 DirectURLer，不冒充 Presigner） | ✗ |
| 预览直链 DirectURL（应用内预览用，无过期） | ✓ | ✗ 走回环预览代理（流式 OpenRead） | ✓ 临时链接 | ✓ 预签名 | ✗ 走回环预览代理 | ✗ 走回环预览代理 | ✓ getfilelink | ✗ 走回环预览代理 | ✓ 每次预览现取，不缓存（dt=3/flag=1，302 Location） | ✗ 走回环预览代理 |
| 缩略图 Thumbnail | ✓ Graph 缩略图 | ✓ thumbnailLink（List 时直接带） | ✓ Thumbnail 接口 | ✗ | ✓ thumbnail_url（List 时直接带） | ✗（API 有无缩略图接口待查） | ✗（待查） | ✗ | ✓ icon 四档 URL（max600→largeUrl→smallUrl 逐级降级；mock 已验，真账号待 Phase 6） | ✗ |
| 加密 SupportsEncryption | ✗ | ✗ | ✗ | ✓ SSE / SSE-KMS / SSE-C（上传参数里） | ✗ | ✗ | ✗ | ✓ 全程客户端加密（设计使然，9 家唯一） | ✗ | ✗ |
| 存储类型 StorageClass | ✗ | ✗ | ✗ | ✓（Node.StorageClass 只读展示；ZyDrive 不改 tier） | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ |

### 表 E：挂载 / 同步角色 / Ref 语义 / 校验值

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| FUSE 挂载 P0（SupportsMount） | ✓ | ✓ | ✓ | ✗ 开关隐藏（不是置灰） | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏（FUSE P0 仅 Google Drive/Dropbox/OneDrive 三家） | ✗ 不挂载 |
| Finder 挂载 File Provider（SupportsFileProvider，v0.73.0） | ✓（delta 30s 轮询+kick；eTag If-Match 条件写 ≤4MiB，大文件 Stat+sha1 兜底） | ✓（changes 30s 轮询+kick；无真实条件写，Stat+md5 兜底；原生文档只读；共享盘不做） | ✓ P1（list_folder cursor + longpoll 唤醒，秒级；rev 条件写 WriteMode.update+strict_conflict 全尺寸；content_hash 哈希跳过；路径大小写不敏感、同名拒绝；删除进已删除文件 30 天、无回收站列表） | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 开关隐藏 | ✗ 不挂载 |
| 同步角色（源 / 目标 / 双向） | 三个方向全开（copy / mirror / bidirectional；代码无按提供商的方向限制） | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 三个方向全开（copy/mirror/bidirectional；无按提供商的方向限制；删除进回收站，与引擎通用规则一致） | 三个方向全开，但**仅本机执行**（Agent 端选本地文件夹提示/置灰） |
| 同步冲突规则 | 云 vs 云可由用户显式选“保留较新”；任一边是本地文件夹时一律保留双方、绝不按 mtime 自动判（`internal/sync/conflict.go`） | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左 | 同左（本地参与时无“保留较新”选项） |
| 同步删除 | 默认关（全局 `sync.delete_default` + 每任务可单独开）；安全闸 >20 个或 >10% 触发三选一（恰好等于不触发）；Agent 定时任务只跑非删除部分并记“删除已暂挂” | 同左 | 同左 | 同左（另见表 B 删除行：S3 删除本身是永久的） | 同左 | 同左 | 同左 | 同左 | 同左（删除本身进回收站） | 同左（本地删除本身是永久的） |
| Ref 语义 | 路径形（显示路径；ID 在 Extra[onedriveId] + StableID） | **ID 形**（Ref = 文件 ID；显示路径靠 parents 查询重建） | 路径形（path_display；ID 在 StableID） | 路径形（key，去桶前缀；路径即身份，无 StableID） | 路径形（内部 `resolve` 成数字 ID；StableID 为数字 ID） | 路径形（内部 `idMap` 维护 path→ID；StableID 为 Box ID） | **ID 形**（`f123` / `d456`） | 路径形（go-mega 树内路径；StableID 为节点 handle） | 逻辑路径形（Ref/Path 是逻辑路径；StableID 为 189 文件 id；内部 idMap 维护 path→ID） | 路径形（相对路径；无 StableID） |
| Caps.IDBased | true（但 Ref 是路径形——该标记意为“有服务端 ID”，不是“Ref 是 ID”） | true | false | false | true（同 OneDrive 的说明） | true（同上） | true | true（同上） | true（同 OneDrive 的说明：有服务端 ID，但 Ref 是路径形） | false |
| 内容校验值 Hash / HashKind | sha1（有时有；quickXorHash 忽略，**不可跨云比**） | md5 | content_hash（4 MiB 分块 SHA-256 串联，Dropbox 内部专用，**不可跨云比**） | ETag（`etag`；单段 = MD5，多段不可跨云比） | file_hash（SHA-256 64 位 / MD5 32 位才认；`hash` 字段是 URL 安全 ID，**不是**内容哈希） | sha1 | （无；Node.Hash 不填） | （无；Node.Hash 不填，Extra[megaHash] 存 go-mega 节点哈希） | md5（列表 `md5` 字段；空 md5 时 Hash 留空，引擎回退大小+时间；**不可跨云比**；空 md5 比例待 Phase 6 实测 G11） | （无；Node.Hash 不填） |

> **IDBased 说明（2026-11-30 核实）：** 真正用 ID 当 Ref 的只有
> Google Drive 与 pCloud。OneDrive / Drime / Box / MEGA 的 Caps 都写
> `IDBased=true`，但 List 产出的 Ref 全是路径形，驱动内部另维护
> path→ID 映射（OneDrive 的 Extra[onedriveId]、Drime 的 resolve、
> Box 的 idMap、MEGA 的树）。`IDBased` 全仓库无代码消费（grep 只有
> Caps 定义与各家赋值），属信息性标记；新盘接入时按 Ref 的真实形态填，
> 不要只看有没有服务端 ID。

### 表 F：Node 字段映射（List / Stat 能拿到什么）

统一模型 `domain.Node`：Ref / StableID / Path / Name / IsDir /
Size（文件夹 -1）/ ModTime / Hash + HashKind / Mime / StorageClass /
CreatedAt / Shared / ThumbURL / Extra（各家自定键，通用代码不许读）。

| 字段 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 名称 | ✓ | ✓ | ✓ | ✓（key 末段） | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| 大小 | ✓ | ✓ | ✓ | ✓ | ✓ file_size | ✓ | ✓ | ✓ | ✓ | ✓ |
| 修改时间 | ✓ lastModifiedDateTime（解析失败才用 createdDateTime） | ✓ modifiedTime | ✓ server_modified | ✓ LastModified | ✓ updated_at | ✓ modified_at | ✓ | ✓ 节点时间戳（go-mega 不暴露文件自身 mtime） | ✓ lastOpTime（三格式时间解析） | ✓ os mtime |
| 创建时间 CreatedAt | ✓ createdDateTime | ✓ createdTime | ✗ **故意不填**：client_modified 是客户端 mtime、不是创建时间，填了就是误标 | ✗ 对象只有 LastModified | ✓ created_at | ✓ created_at | ✓ created | ✓ 节点 ts 即创建时间 | ✓ createDate | ✗ 无可移植 birth time |
| 类型 MIME | ✓ file.mimeType | ✓ mimeType | ✗ API 不返回，按扩展名猜 | List 按扩展名猜，Stat 用 ContentType | ✓ mime（空时按扩展名猜） | ✓ | ✓ | ✓ | ✗ API 不返回，Node.Mime 留空（不发明） | 按扩展名猜 |
| 共享状态 Shared | ✓ `shared` facet | ✓ `shared` | ✓ sharing_info | — | ✗ 列表无 share 标志（要填需逐文件查，不填） | ✓ shared_link 存在即 true | ✓ isshared | ✗ go-mega 无“是否已导出”查询（不填） | ✗ 列表无 share 标志（不填） | — |
| 官方链接 | webUrl 已请求，未接入 Node | webViewLink 已请求，未接入 Node | — | —（预签名走 PresignedURL） | url 是 API 路径，未接入 Node | — | — | — | —（列表不返回） | — |
| 拥有者 / 创建者 | API 有，未接入 | owners 已请求，未接入 Node | — | — | — | — | — | — | —（文件级无此字段） | — |
| 缩略图 ThumbURL | ✓（Thumbnail 接口取） | ✓ thumbnailLink | ✓（Thumbnail 接口取） | ✗ | ✓ thumbnail_url | ✗ | ✗ | ✗ | ✓ icon smallUrl（List 时直接带；大档在 Extra） | ✗ |
| 存储类型 StorageClass | — | — | — | ✓ | — | — | — | — | — | — |
| Extra 键（通用代码不许读） | onedriveId / removed / versionId（版本恢复用） | versionId（版本恢复用） | （空） | versionId（版本恢复用） | （空） | boxId | （空） | megaHash | icon_large / icon_max600（缩略图高档 URL；驱动专用） | （空） |
| StableID | OneDrive item ID | Google Drive file ID | Dropbox id | （空，路径即身份） | 数字 ID | Box file ID | 文件/文件夹数字 ID | 节点 handle | 189 文件 id | （空，路径即身份） |

### 表 G：上限与限制（Caps Limits）

| 限制 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 单文件上限 MaxFileSize | 250 GB | 5 TB | 2 TiB（上传会话；Dropbox 2025-12-22 员工公告从 350 GiB 提到 2 TiB，API 文档仍写 350 GB，以新公告为准） | 5 TiB（S3 单对象上限） | 0（无文档上限） | 50 GiB（上传会话上限） | 0（无文档上限） | 0（无文档上限） | 2 GiB（Caps 写死免费档上限；会员更高上限待 Phase 6 实测后分档） | 0（文件系统上限） |
| 路径长度上限 MaxPathLen | 400 字符 | 0（无文档硬上限） | 0（无文档硬上限） | 0 | 255（文件名 255 字节 UTF-8） | 255（文件名 255 字符） | 255 | 255 | 0（未确认，留 0；Phase 6 实测后填） | 0 |
| 文件名非法字符 IllegalChars | `"/\:*?<>|` + 保留名 CON/PRN/AUX/NUL/COM1-9/LPT1-9（9 家唯一填了的） | —（Caps 未填） | — | — | — | — | — | — | —（Caps 未填） | — |
| 文件夹删除 | 服务端递归 | 服务端递归 | 服务端递归 | 驱动内按前缀批量删（v0.68.0 已修，mock 已验；真账号待验） | 服务端递归 | 服务端递归（folders 端点） | 服务端递归 | 服务端递归 | 服务端递归（mock 已验；真账号待 Phase 6） | `os.RemoveAll` 递归 |

## 2. 每家 quirks（表里放不下的一句话）

- **OneDrive：** 135 MB `.dmg` 曾报 chunk PUT 409 但文件实际已传上去；
  修法是 409 先 Stat 核实、一致记成功、否则重建会话按
  `nextExpectedRanges` 续传（v0.12.0/v0.13.0）。上传会话分片 5 MiB。
  搜索结果 `$top=100`。删除进回收站。
- **Google Drive：** 原生文档（Docs/Sheets/Slides）无可下载字节，
  `OpenRead` 走 `files.export` 导出成 docx/xlsx/pptx；
  版本恢复对原生文档会报错（无可下载的 revision 字节）。
  搜索结果无父路径，深文件导航回退到根（已知缺口）。
  `Delta` 空 cursor = 从现在开始、不重放历史。
- **Dropbox：** 二次分享曾报 409 `shared_link_already_exists`，
  修法是 fallback 到已有链接（v0.22.0）。
  搜索最多翻 10 页。`content_hash` 只在 Dropbox 内部有意义。
- **S3/R2：** 无真实文件夹（零字节占位对象 + `/`）；重命名 =
  CopyObject + DeleteObject（非原子）；R2 不支持对象版本控制；
  无桶级配额 API；删除文件夹按前缀批量删（v0.68.0 已修）；
  未完成 multipart 分片同步 run 时清扫 + 手动清理入口（v0.68.0 已修，`CleanupIncompleteUploads`，默认 7 天）。
- **Drime：** 429 惩罚约 15 小时：共享重试客户端 429 等 60 秒只重试
  一次，再 429 即报人话错停下（`internal/storage/providers/drime/drime.go:49-53,105-116`）；
  上传分片走 R2 预签名直链；`hash` 字段是 URL 安全 ID、不是内容哈希；
  移动字段是 `destinationId`（`targetFolderId` 会被静默忽略）；
  搜索分页 50 条/页，路径靠爬 parent_id 重建。
- **Box：** 无官方应用，一键授权显示“还没配置”，须自建应用；
  上传会话分片大小由服务端定（实测 8 MiB）；分享端点是
  `PUT /files/{id}`；文件夹不能分享；无缩略图、无版本、无 delta。
- **pCloud：** 无官方应用，须自建应用；欧洲区换 Token 端点
  （`eapi.pcloud.com`）自动探测、首次使用探活；
  小文件上传曾有 `err` 被分支内同名遮住、失败也返回成功的真 bug
  （已修 + 回归测试）；文件夹不能分享；断点续传未实现。
- **MEGA：** 客户端全树遍历搜索（大库慢）；会话登录（存会话不存密码），
  账号被锁时服务器拒会话报 -16（不是密码错，2026-11-26 实测）；
  文件夹不能分享且不能撤销（无 disable-export）；断点续传已验证不可行
  （见表 D）；客户端加密是设计使然，不是可开关的功能。
- **本地：** 删除是永久删除（`os.RemoveAll`）；容量是整个文件系统的量；
  无搜索/分享/版本/断点续传；同步任务里本地侧绝不按 mtime 自动判新旧；
  仅本机执行，Agent 端置灰。

## 3. UI 读 Caps 的地方（新盘接入时这些触点自动跟随）

UI 只读 Caps 决定显隐，执行前再类型断言接口；断言失败报
“这个网盘不支持”，绝不出现灰掉的死按钮（`internal/domain/caps.go`
的注释即规则）。已核实的读点：

| UI 触点 | 读的 Caps / 接口 | 文件 |
|---|---|---|
| Inspector 能力清单 | `supportsVersions / supportsShare / supportsEncryption / supportsStorageClass / supportsPresignedUrl / supportsSearch / supportsDelta / supportsThumbnail / supportsResumableUpload`（仅列断言通过的项；MEGA 不再显示“服务端搜索”） | `frontend/src/components/InspectorInfo.tsx:29-37` |
| Inspector 历史版本入口 | `supportsVersions` 且选中文件 | `InspectorInfo.tsx:131,308` |
| Inspector 分享入口 | `supportsShare` 且非（文件夹 + Box/pCloud/MEGA） | `InspectorInfo.tsx:185,342`（`shareForbiddenForDir`） |
| Inspector 预签名直链入口 | `supportsPresignedUrl` 且选中文件 | `InspectorInfo.tsx:242,386` |
| Inspector 删除语义文案 | `deleteToTrash`（“移入回收站”/“永久删除”） | `InspectorInfo.tsx:417` |
| 文件浏览右键菜单 | `canRename / canDelete` | `frontend/src/components/FileBrowser.tsx:465,476,1288,1507` |
| 分享页侧栏 | `supportsShareList`（仅 Dropbox、pCloud 出现） | `frontend/src/pages/Shares.tsx`、`App.tsx` 的 mountFilter |
| 挂载开关（设置 → 挂载专页） | `supportsMount`（仅 Google Drive、Dropbox、OneDrive 显示开关，其余隐藏） | `frontend/src/components/Sidebar.tsx`、`Settings.tsx` 的 `'mount'` 专页 |
| 跨盘实时搜索开关 | `supportsSearch`（false 的盘只走本地索引；MEGA、S3、本地列为“仅本地索引”） | 设置页“搜索”菜单（v0.28.0 单开） |
| 传输坞续传显示 | `supportsResumableUpload` + `ResumableUploader`（仅本地文件作源时走续传路径；跨云管道复制不走） | `frontend/src/components/TransferDock.tsx`、`internal/app/transfers.go` |
| 同步任务编辑器 | 方向、删除开关、安全闸（与 Caps 无关，是同步引擎规则）；目标未选文件夹时警告 + 禁保存 | 同步任务页（v0.27.0） |

## 4. 新盘接入清单（照着就能补）

### 4.1 必须做的

- [ ] **核心 8 方法**：`List / Stat / OpenRead / Upload / Mkdir / Rename / Delete / Caps`
  （`storage.Provider`，`internal/storage/provider.go:79`）。
  驱动放 `internal/storage/providers/<name>/`，在入口注册（见
  `cmd/*` 的注册处）；`ProviderError` 包操作名，不含密钥。
- [ ] **Caps 只写已实现的项**：每个 `Supports*` 必须有对应方法，
  契约测试 `AssertCapsMatchInterfaces` 会断言 Versioner / Copier /
  Sharer / ShareRevoker / ShareLister / TrashLister / Presigner /
  ResumableUploader
  八项（`internal/storage/contracttest/contract.go:126`）；
  断言不过测试即失败——不要手写 aspirational 的 true。
- [ ] **Node 映射表**：在表 F 里加一列——每个字段填 API 字段名 /
  未接入原因；`CreatedAt` 没有就空着，绝不拿 mtime 冒充创建时间
  （Dropbox 的先例）；`Shared` 不能确定的留 false，UI 按“未知”处理；
  `StableID` 有服务端 ID 就填，没有就空（路径即身份）。
- [ ] **上传保留源修改时间核查（v0.72.56，用户定：新盘必查）**：
  查官方 API 上传/更新时能否指定源文件修改时间（字段名、单位
  秒/毫秒、单段与分片/续传两条路径是否都带、读回时 List/Stat
  的 ModTime 是否就是该字段）。支持：Upload/UploadResumable 读
  `storage.UploadModTime(ctx)` 写进官方字段，Caps
  `SupportsPreserveModTime=true`，mock 测试断言请求带时间且读回
  一致。不支持：Caps 保持 false，Caps() 附近注释写明原因与证据，
  跨盘比对自动仅大小。结论写进表 B「上传保留源修改时间」行，
  同步官网功能表与 docs/sync-modes.md。
- [ ] **服务端递归列举核查（v0.72.62）**：查官方 API 能否一次
  列全子树（递归参数 / 全局分页 + 父链 / 前缀分页）。能：
  实现 `storage.RecursiveLister`，Caps
  `SupportsRecursiveList=true`，同步全量扫描自动优先用、失败
  回退逐层；结果必须完整（漏项要报错回退，绝不把残缺树当
  全树——镜像会误删）。不能：Caps 保持 false，逐层扫描。
  结论写进表 D「服务端递归列举」行。
- [ ] **校验值方言登记**：算法名 + 是否内容哈希 + 能否跨云比较
  （写进 `HashKind`；`Node.Hash` 跨云比较的前提是算法相同，
  `internal/domain/node.go` 的注释即规则）。
- [ ] **删除语义登记**：回收站 / 永久；文件夹是否服务端递归；
  S3 式占位对象要不要特殊处理（见 §5 的未修缺口）。
- [ ] **Ref 语义登记**：路径形还是 ID 形；`IDBased` 按 Ref 的真实形态填
  （见表 E 的说明）；ID 形的驱动要处理“同名文件”与“显示路径重建”。
- [ ] **Limits 填实测值**：`MaxFileSize / MinPartSize / MaxPathLen /
  IllegalChars / ReservedNames`（`domain.Caps`）；无文档上限填 0，
  不要编数字。
- [ ] **认证方式登记**：OAuth（一键内置 / 自建应用）/ AK+SK / PAT /
  密码；内置应用的 Client ID 进 `builtin-oauth-clients.json`
  （公开标识、非密钥），自建应用走 `custom-oauth-clients.json`，
  两者永远分开；refresh token 的过期规则写进表 A。
- [ ] **真账号跑通**：List / Stat / Upload / Rename / Delete 全流程 +
  容量接口（若有）+ 该盘声称的每个可选接口。
- [ ] **凭证形态与持久化登记**：refresh token / AK+SK / PAT / 会话
  分别存什么、不存什么（MEGA 存会话不存密码；PAT 是否永不过期）；
  过期规则写进表 A；refresh token 轮换与否、轮换后写不写回，见 FP
  架构文档 §7 的 Q9 逐家结论（OneDrive/Box/Drime 轮换且不写回，
  重启后行为待真账号验证）。
- [ ] **接入前置登记**：特殊 scope（如 Dropbox 容量接口需
  `account_info.read`）、工作区选择（如 Drime）、区域/端点自动探测
  （如 pCloud 欧洲区）、自建应用注册指南链接（Box/pCloud）；写进表 A。
- [ ] **重命名/移动语义登记**：是否原子、是否服务端递归、同盘移动
  是否 Copy+Delete（如 S3 非原子，大文件改名慢）；写进表 B。
- [ ] **文件夹可分享登记**：仅文件还是文件夹也可分享（Box/pCloud/MEGA
  仅文件）；写进表 C。
- [ ] **分享过期时间报告登记**：Share 是否返回真实 `expires_at`；
  不返回时 UI 显示“有效期未知”（Drime 是唯一报告真实过期的一家）；
  写进表 C。
- [ ] **分享过期/密码设置确认**：该盘有无过期/密码设置入口；
  ZyDrive 的 `Share` 接口无此参数，不主动设，想设去官网（见 §4.3）；
  写进表 C。
- [ ] **加密与存储类型登记**：服务端加密参数（如 S3 的 SSE/SSE-KMS/SSE-C）
  → `SupportsEncryption`；存储类型/分层 → `StorageClass`（只读展示，
  ZyDrive 不改 tier）；MEGA 的客户端加密是设计使然，不是可开关的功能；
  写进表 D。
- [ ] **同步角色确认**：copy / mirror / bidirectional 三个方向是否全开、
  有无按提供商的限制（目前代码无限制；本地仅本机执行是唯一的例外）；
  写进表 E。
- [ ] **同步规则确认（不需驱动实现）**：冲突规则与删除规则是引擎通用
  规则；只需确认该盘的 Hash/mtime/删除语义能支撑比对与删除（见校验值
  与删除语义登记）；写进表 E。
- [ ] **Extra 键登记**：各家自定键名（通用代码不许读）；版本恢复依赖的
  versionId 等要单独注明；写进表 F。
- [ ] **跨盘移动/复制确认**：应用层通用逻辑（OpenRead → Upload 流式；
  复制成功后删源，失败绝不删源），不需驱动方法；只需确认该盘的
  Upload/Delete 语义能支撑；写进表 B。

### 4.2 按需做的（实现哪个就接哪个接口，UI 自动显隐）

| 想加的能力 | Go 接口 | Caps 键 | UI 触点（自动跟随） |
|---|---|---|---|
| 服务端搜索 | `Searcher.Search` | `SupportsSearch`（仅服务端搜索算 true；客户端遍历填 false） | 跨盘搜索实时分支 + 设置页“搜索”菜单 |
| 增量变更 | `DeltaSource.Delta`（空 cursor = 从现在开始）；有长轮询再接 `DeltaWaiter.WaitChanges`（Dropbox） | `SupportsDelta` | 持续同步监听（v0.72.57，源端三大盘）+ FUSE watcher；新盘接入须核查变更游标能否支撑持续同步 |
| 分享链接 | `Sharer.Share` | `SupportsShare` | Inspector 分享入口 + 右键菜单 |
| 撤销分享 | `ShareRevoker.RevokeShare`（幂等：无链接也报成功） | `SupportsRevokeShare` | 同上（无此接口时 UI 显示“请到官网删除”） |
| 列出全部已分享 | `ShareLister.ListShares` | `SupportsShareList` | 分享页侧栏 |
| 回收站列表 / 还原 / 彻底删除 | `TrashLister.ListTrash` / `RestoreTrash` / `DeleteTrashForever` | `SupportsTrashList` | 回收站页侧栏 |
| 范围下载（拖进度） | `RangedReader.OpenReadRange`（`[offset, offset+length)`，上游忽略 Range 回 200 全文时必须报错、不得错位串流） | （无 Caps 键，直接断言） | 预览代理 Range 请求 + mpv 播放器拖进度 |
| 预签名直链 | `Presigner.PresignedURL`（必须报真实过期） | `SupportsPresignedURL` | Inspector 预签名入口；预览内部链接（无过期）走 `DirectURLer`，不要冒充 Presigner |
| 服务端复制（同盘） | `Copier.Copy`（不删源；移动自己删） | `SupportsServerSideCopy` | 传输 worker 同盘复制分支（`transfers.go:750`）；跨盘仍走流式 |
| 历史版本 | `Versioner.Versions` / `Restore` | `SupportsVersions` | Inspector 历史版本入口 |
| 缩略图 | `Thumber.Thumbnail` | `SupportsThumbnail` | Inspector + 文件浏览缩略图 |
| 上传保留源修改时间 | 无新接口：`storage.UploadModTime(ctx)` 读源时间写官方字段 | `SupportsPreserveModTime` | 同步比较方式：目标支持才可用大小+时间，不支持跨盘自动仅大小 |
| 断点续传 | `ResumableUploader.ResumeState` / `UploadResumable`（会话持久化进 `upload_sessions` 表；`Config.ResumeStore` 为 nil 时退化为普通上传） | `SupportsResumableUpload` | 传输坞续传显示；仅本地文件作源时走此路径 |
| 容量 | `QuotaSource.Quota`（total ≤ 0 表示无总量，别编） | （无 Caps 键，直接断言） | 侧栏容量展示；无此接口时 UI 显示“不限量” |
| 预览直链 | `DirectURLer.DirectURL`（免额外 header、短命、每次现取） | （无 Caps 键，直接断言） | 预览（图片/视频/PDF）；无此接口时走回环预览代理 |
| 会话导出（密码登录的盘） | `SessionExporter.ExportSession` | （无 Caps 键） | 凭证持久化（存会话不存密码） |
| 挂载 | `SupportsMount=true` + 进挂载名单（目前仅 Google Drive、Dropbox、OneDrive；新盘进挂载名单是产品决定，不是只改 Caps；挂载形态见 FP 架构文档——FUSE 退役后只留 FP） | `SupportsMount` | 设置 → 挂载专页开关 |

### 4.3 不要做的（已确认的坑）

- 不要给 `QuotaSource` / `DirectURLer` / `RangedReader` /
  `SessionExporter` 发明 Caps 键。
- 不要把客户端遍历标成 `SupportsSearch=true`（MEGA 的先例已修正）。
- 不要把预览内部链接（无过期）冒充 `Presigner`（OneDrive/Dropbox 的先例）。
- 不要在 `Share` 里加过期/密码参数（接口无此参数；想设去官网）。
- 不要在同步引擎里接 `DeltaSource`（同步是全量扫描 + 基线；Delta 只服务 FUSE watcher）。
- 不要把 `hash` 字段当内容哈希（Drime 的先例：`hash` 是 URL 安全 ID）。

## 5. 每家已知的缺口与待真账号验证项

### 5.1 已确认未修的缺口（代码级）

| 缺口 | 涉及 | 状态 |
|---|---|---|
| S3 文件夹删除只删占位对象、内容残留 | S3 | **已修（v0.68.0）。**S3 `Delete` 改为先 `ListObjectsV2` 列出 `key/` 下全部对象，再 `DeleteObjects` 每批 1000 个删（`internal/storage/providers/s3/s3.go`）；测试 `TestS3DeleteFolderRemovesContents` 等 mock 已验，真账号待验。 |
| 同步上传不在断点续传体系内 | 全部 | **已修（v0.49.0）。**`copyFile`（`internal/sync/run.go:322`）经 `useResumable`（`run.go:337`）按 Caps 路由：目标 `SupportsResumableUpload` 且文件大于 `MinPartSize` 且 spool 目录已配时，走 `copyFileResumable`（源端先落盘再 `UploadResumable`，会话存 SQLite 跨重启续传）；否则仍走 io.Pipe。189 符合该门（`SupportsResumableUpload=true`、`MinPartSize=10 MiB`，`cloud189.go:326,341`；`ResumeState`/`UploadResumable` 见 `resume.go:235,283`），故 **>10 MiB 的文件同步到 189 也走断点续传**；≤10 MiB 的单片文件无续传意义，仍走 pipe。 |
| 挂载写回不在断点续传体系内 | 全部 | 未修。挂载写回（`mount/uploader.go:316`）直接调 `Upload`，不走 `ResumableUploader`；S3 未完成 multipart 分片 v0.68.0 已修（同步 run 时清扫 + 手动入口 `App.CleanupIncompleteUploads`，默认 7 天，失败记日志进 Failed）；MEGA/pCloud 大文件中断从头传（未修）。 |
| Google Drive 深文件搜索导航回退到根 | Google Drive | 未修。`Search` 返回的 Node 无父路径（`drive.go:805`），导航只能回退到根。 |
| 双向同步“保留右”是 no-op | 全部 | **已修（v0.68.0）。**`executeConflict` 的 keep-right 改为反向复制（目标端 → 源端），两边收敛后不再重复报冲突；keep-newer 右端较新时同理；回归测试 `TestExecuteConflictKeepRightNoRepeat`。已知边界：CompareSizeTime 下 mtime 不同仍可能再报（无驱动在 Upload 时保留 mtime），需基线感知另修。 |
| `IDBased` 标记与 Ref 形态不一致 | OneDrive / Drime / Box / MEGA / 天翼云盘 | 未收敛。见表 E 说明；该标记无代码消费，属信息性，不拦功能。 |
| Box Events / pCloud diff 能否接成 `DeltaSource` | Box / pCloud | 待核实（未查 API 文档，不写结论）。 |

### 5.2 待真账号验证（代码核实不了的，不猜）

| 项 | 涉及 | 说明 |
|---|---|---|
| 全流程端到端（List/Stat/Upload/Rename/Delete + 容量 + 各自的可选接口） | Google Drive、Dropbox、OneDrive、Box、pCloud | 至今只有 mock 测试。R2（S3）与 MEGA、Drime 跑通过真账号（见下）。 |
| transfermanager 迁移后的 R2 上传 | S3/R2 | 真机 Mac 实测待补（lint 批后的已知缺口）。 |
| 版本恢复 | Google Drive、Dropbox、S3 | 需真账号验；S3 须在真 AWS S3 / B2 / MinIO **版本化桶**上验，R2 上只能验到空列表。 |
| OneDrive 409 Stat-then-resume | OneDrive | 真账号复测待补。 |
| pCloud 欧洲区换 Token 端点 | pCloud | 未在真实欧洲账号上验过。 |
| Box 自建应用授权全流程 | Box | 须先完成自建应用注册。 |
| MEGA 大文件上传 + 会话过期分类 | MEGA | 2026-11-26 实测全过（登录、容量、建文件夹、上传/下载往返、重命名/删除、会话导出+恢复、搜索），但大文件上传与 `ErrSessionExpired` 只在服务器拒会话时触发这两项待复测。 |
| Drime 容量按工作区 | Drime | aigo Python 流水线在真实账号上跑通过，只证明 Drime 账号与 API 本身可用，**不算 ZyDrive 驱动验过**（见 §5.3 与验证矩阵 §3 第 1 条）；驱动的容量只有 mock（`TestDrimeQuotaIsWorkspaceScoped`），真账号待验。 |
| 本地文件夹 Agent 端置灰 | 本地 | 设计已定，待真机验。 |
| 189 家庭云全流程（建家庭云挂载、浏览/容量、转存、同步） | 天翼云盘 | v0.67.0 mock 已验（驱动 + App 测试），真账号待验：先确认账号有家庭云空间（见 `docs/189-family-cloud.md` 第 0 步），再按该文档的 Mac 验证步骤逐项验。 |

### 5.3 真账号已跑通的（写下来，免得重复验）

- **S3/R2**：唯一全流程端到端跑过的云（R2 测试桶 hk-ecs；令牌已删除，2026-11-26 用户确认）。
- **MEGA**：2026-11-26 真账号实测全过（见 5.2 表）；账号曾被锁（-16），重置密码后恢复，旧会话继续有效。
- **Drime**：aigo Python 流水线在真实账号上跑通过（上传/下载），但那是
  另一套客户端，**不算 ZyDrive Go 驱动验过**——驱动第一次碰真 API
  （2026-12-01 同步读）当场失败（302 到 R2 预签名链接、鉴权层重定向后
  又贴 Bearer 头、R2 报 400）。驱动本身真账号只跑通过 List
  （2026-12-01 同步扫描出 39 项），其余全是 mock；“真账号跑通过”
  只认 ZyDrive 驱动本身跑的，见验证矩阵 §3 第 1 条。

## 6. 旧文档七处不一致的现状（2026-11-26 → 2026-11-30）

`provider-capabilities.md` §三列的七处，逐项对照：

| # | 2026-11-26 的问题 | 2026-11-30 现状 |
|---|---|---|
| 1 | Caps 与实现对不上（Google Drive/S3/Dropbox 的 `SupportsVersions=true` 无实现；S3 的 `SupportsShare=true` 无 `Share()`） | **已解决。** v0.12.0 把 Versions 与 Copier 真做了出来（Google Drive/S3/Dropbox）；S3 的 `SupportsShare` 已改回 false（预签名走 `Presigner`）；契约测试 `AssertCapsMatchInterfaces` 八项断言已落地（`contracttest/contract.go:126`；v0.32.0 加 TrashLister 后由七项变八项）。 |
| 2 | 分享两个名字（`Share()` 与 `ShareLink()` 并存；Box/MEGA/pCloud 进不了统一入口） | **已解决。** Box/MEGA/pCloud 的 `ShareLink` 已统一改名 `Share`，实现 `Sharer` 接口；应用层 `ShareLink`（`internal/app/share.go:74`）统一断言 `Sharer`。 |
| 3 | Ref 两套语义（路径型 vs ID 型，重建方式各写各的） | **仍在，但已登记。** 见表 E：真正用 ID 当 Ref 的只有 Google Drive 与 pCloud；其余路径形驱动内部各有 path→ID 映射（OneDrive Extra、Drime resolve、Box idMap、MEGA 树）；`IDBased` 的真实含义已写进表 E，不再含糊。 |
| 4 | 校验值五种方言（只在注释里写“不可跨云比”，无统一规则落代码） | **部分解决。** 各家 `HashKind` 已登记（见表 E）；“算法不同不比较”的规则仍在 `domain.Node` 注释层，未落成代码断言。 |
| 5 | 删除语义分散（S3 文件夹删除只删占位对象、内容残留） | **已修（v0.68.0）。** 见 §5.1 第一行。 |
| 6 | Extra 是收容区（键名各家自定） | **仍在。** 各家 Extra 键已登记在表 F；通用代码不许读的规则未变。版本恢复仍依赖 Extra 里的 versionId（Google Drive/S3/OneDrive）。 |
| 7 | 检查器“高级”是能力名清单，不是功能入口（分享、版本后端已实现但界面没接线；能力名里有实现不存在的项） | **已解决。** v0.12.0 版本已接线、v0.22.0 分享与预签名直链已接线（Inspector 入口 + 右键菜单）、v0.26.0 分享页已落地；Inspector 能力清单只列断言通过的项（`InspectorInfo.tsx:29-37`）。 |

> 验证状态（真账号 / 仅 mock / 未测）见 [docs/verification-matrix.md](./verification-matrix.md)。
