# 验证状态矩阵（2026-12-04，基线 v0.67.0）

> **这张表回答的问题：每个网盘、每项功能，到底有没有在真实账号上跑通过。**
> 能力矩阵（`provider-capability-matrix.md`）管“能不能做”，这张表管“验没验过”——
> 两张表不要混用：代码里有实现 ≠ 真账号上跑通过。
>
> **用户的问题（2026-12-01）：“其他网盘是不是也要测试下才行？”——是。**
> Drime 这次的教训就是原因：`OpenRead` 的 mock 测试里下载直接 200 回正文，
> 真 API 却是 302 到 R2 预签名链接，而鉴权层在重定向后又贴了 Bearer 头，
> R2 当场 400。这个行为（302、签名头、限流、分页、错误形态）mock 永远覆盖不到，
> 只有真账号跑才会暴露。Drime 的读之前一次都没碰过真 API——不是“测过没发现”，
> 是“根本没测过”。其他 7 家云盘里，Google Drive、Dropbox、OneDrive、Box、pCloud
> 的绝大多数功能点今天也是同一个状态：只有 mock。
> 最急的是同步读写路径（源端读 + 目标端写），因为用户天天走、且一旦出问题就是
> 整轮同步失败；其次是断点续传的恢复分支（409、会话过期、offset 错位）和分享链接，
> 这些全是“真 API 才有的行为”。
>
> **图例：** ✅ 真账号验证过（格里写清证据） · ⚠️ 仅 mock 测试（格里写测试名或“mock”）
> · ❌ 未测试 / 未知（无测试、无真账号证据，或真账号跑过且失败） · — 不适用（该盘无此能力，
> 见能力矩阵）。
> **证据规则：** ✅ 必须有据可查（MEMORY 记录、Mac 清单已验项、Agent 运行记录、提交信息）；
> 查不到证据的一律标 ❌ 或 ⚠️；“代码里有实现”不算验过；“另一个客户端跑通过”不算
> （见 §3 第 1 条：aigo 流水线跑通 ≠ ZyDrive 驱动跑通）。

## 1. 主表

行 = 功能点（能力矩阵里的功能点，另加同步三方向、FUSE 挂载、播放、
本地索引搜索、冲突处理、删除安全闸、Agent 调度七类行，因为这些是
用户天天走或出问题就丢数据的主路径），列 = 10 个盘。

> 天翼云盘列新增于 2026-12-02（Phase 5）：目前仅认证、容量 2 格 ✅（2026-12-02 真账号扫码登录成功，容量 9.9 TB / 30.1 TB 同场显示）；
> 其余格等 Phase 6 真账号逐项打勾。家庭云行新增于 2026-12-04（v0.67.0）：仅 mock，真账号 0 项。
> 同步行自 v0.68.0 起按方向拆成 copy / mirror / bidirectional 三行：
> 2026-11-27 的两轮端到端（OneDrive 作目标、S3 作源）未留方向记录，暂归入
> copy 行，mirror / bidirectional 两行无任何方向记录、一律计 ❌。
> ⚠️ 的格子只有 mock 测试；❌ 的格子（189 浏览 List 子文件夹失败、
> 同步三方向、Dropbox/Box/pCloud 核心操作零调用）尚未在真账号上跑通过；
> 其余格等 Phase 6 真账号逐项打勾。

| 功能点 | OneDrive | Google Drive | Dropbox | S3/R2 | Drime | Box | pCloud | MEGA | 天翼云盘 | 本地 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 认证/授权 | ✅ 2026-11-27 Agent 同步跑通 | ✅ 自建应用 2026-12-01 换 token 成功（内置应用 ❌ 真账号失败：client_secret 缺失） | ✅ 2026-11-26 重授权 + 容量 scope 测试成功 | ✅ 2026-11-26 R2 真桶 e2e | ✅ PAT 有效，Agent 同步跑通 | ❌ 无真实账号；自建应用未完成 | ❌ 无真实账号；欧洲区端点未验 | ✅ 2026-11-26 真账号登录 | ✅ 2026-12-02 真账号扫码登录成功（挂载 159 已保存，根目录 21 项 / 41.3 GB，容量 9.9 TB / 30.1 TB） | — 无需认证 |
| 浏览 List | ✅ 2026-11-27 同步扫描目标侧 | ⚠️ mock | ⚠️ mock | ✅ 2026-11-26 R2 e2e | ✅ 2026-12-01 14:14 同步计划扫描出 39 项 | ⚠️ mock | ⚠️ mock | ✅ 2026-11-26 e2e | ❌ 真账号失败 2026-12-02：根目录 21 项能列，子文件夹（/我的备份）List 报 FileNotFound；根因 `Str` 经 float64 解码 18 位 id 精度丢失；v0.59.0 已修（原样保留数字字面量），待真账号重验 | ✅ 测试走真实临时目录 |
| Stat | ⚠️ mock（TestListPaginationAndStat） | ⚠️ mock（TestDriveStatByID） | ⚠️ mock（TestDropboxStatMkdirRenameDelete） | ✅ 2026-11-26 R2 e2e | ⚠️ mock | ⚠️ mock（TestBoxStatMkdirRenameDelete） | ⚠️ mock | ❌ 驱动层 0 调用；e2e 未单列 | ⚠️ mock（TestCloud189Stat） | ✅ 真实临时目录 |
| 下载 OpenRead | ⚠️ mock | ⚠️ mock | ⚠️ mock | ✅ 2026-11-26 R2 e2e；2026-12-01 67MB iso 读出 | ❌ 真账号失败已复现 2026-12-01；修复在 v0.45.0 待推 + 待重跑验证 | ⚠️ mock | ⚠️ mock | ✅ 2026-11-26 上传/下载往返 | ⚠️ mock（TestCloud189OpenRead、TestCloud189OpenReadRedirect；真账号待 Phase 6） | ✅ 真实临时目录 |
| Range 下载 OpenReadRange | ⚠️ mock（range 测试） | ⚠️ mock（range 测试） | ⚠️ mock（range 测试） | ⚠️ mock（range 测试） | ⚠️ mock（TestDrimeOpenReadRange） | ⚠️ mock（TestBoxOpenReadRange） | ⚠️ mock（TestPcloudOpenReadRange） | ⚠️ mock（TestMegaOpenReadRange） | ⚠️ mock（TestCloud189OpenReadRange；真账号待 Phase 6） | ✅ 真实临时目录（TestLocalOpenReadRange） |
| 播放（mpv 内置播放器） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（逐盘真账号待 Mac 验） | ⚠️ mock（无 189 真账号播放/拖进度测试） | ✅ VM 真 mpv 0.37 5/5（本地测试媒体） |
| 上传小文件 | ⚠️ mock（TestUploadSmallAndSession） | ⚠️ mock | ⚠️ mock | ✅ 2026-11-26 R2 e2e | ❌ ZyDrive 驱动无真账号证据（aigo 是另一套客户端，不算） | ⚠️ mock | ⚠️ mock（TestPcloudUploadSmall） | ✅ 2026-11-26 上传往返 | ⚠️ mock（TestCloud189UploadSmall、TestCloud189UploadRapidHit；真账号待 Phase 6） | ✅ 真实临时目录直写 |
| 大文件 / 断点续传 | ⚠️ mock（resume 测试 15 个；409 恢复待真账号复测） | ⚠️ mock（resume 测试） | ⚠️ mock（resume 测试 9 个） | ⚠️ mock（resume 测试；transfermanager 迁移后真机待补） | ⚠️ mock（resume 测试 9 个） | ⚠️ mock（resume 测试 8 个） | ⚠️ 大文件 mock；断点续传 — 未实现（P3） | — 已验证不可行 | ⚠️ mock（TestUploadResumableInterruptAndResume 等 10 个 resume 测试；真账号待 Phase 6） | — 不需要 |
| 新建文件夹 Mkdir | ✅ 2026-12-01 14:14 ensureParentDirs 建链成功 | ⚠️ mock | ⚠️ mock（TestDropboxStatMkdirRenameDelete） | ✅ 2026-11-26 R2 e2e | ⚠️ mock | ⚠️ mock（TestBoxStatMkdirRenameDelete） | ⚠️ mock（TestPcloudMkdirExisting） | ✅ 2026-11-26 建文件夹 | ⚠️ mock（TestCloud189Mkdir） | ✅ 真实临时目录 |
| 重命名 Rename | ⚠️ mock（TestMkdirRenameDelete） | ⚠️ mock | ⚠️ mock（TestDropboxStatMkdirRenameDelete） | ✅ 2026-11-26 R2 e2e | ⚠️ mock | ⚠️ mock（TestBoxStatMkdirRenameDelete） | ⚠️ mock（TestPcloudRenameDelete） | ✅ 2026-11-26 e2e | ⚠️ mock（TestCloud189RenameReturnsNewID、TestCloud189RenameCrossDir；真账号待 Phase 6） | ✅ 真实临时目录 |
| 删除 Delete | ⚠️ mock（TestMkdirRenameDelete） | ⚠️ mock | ⚠️ mock（TestDropboxStatMkdirRenameDelete） | ✅ 2026-11-26 R2 e2e（单对象；文件夹删残留 v0.68.0 已修，TestS3DeleteFolderRemovesContents mock 已验，真账号待验） | ⚠️ mock（TestDrimeDelete） | ⚠️ mock（TestBoxStatMkdirRenameDelete） | ⚠️ mock（TestPcloudRenameDelete） | ✅ 2026-11-26 e2e | ⚠️ mock（TestCloud189DeleteFolderRecursive；真账号待 Phase 6） | ✅ 真实临时目录（永久删除） |
| 服务端搜索 Search | ⚠️ mock | ⚠️ mock | ⚠️ mock | — 走本地索引 | ⚠️ mock | ⚠️ mock（TestBoxSearch） | ⚠️ mock（TestPcloudSearch） | ✅ 2026-11-26 e2e | — 走本地索引（v1 无服务端搜索；2026-12-04 已探：PC 协议无全局服务端搜索端点，定走本地索引，189 已接通用引擎，见 docs/189-search-trash-probe.md） | — 走本地索引 |
| 本地索引搜索 SearchAll | ⚠️ mock（SearchAll 通用引擎，search_test.go） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左；189 已接通用引擎） | ⚠️ mock（同左） |
| 分享 Share | ⚠️ mock | ⚠️ mock | ⚠️ mock（409 fallback 仅 mock 复测） | — 无文件级分享 | ⚠️ mock | ⚠️ mock（PUT 端点仅 mock） | ⚠️ mock | ⚠️ mock（e2e 未含分享） | — 无分享（v1 不做） | — |
| 撤销分享 RevokeShare | ⚠️ mock（TestSearchDeltaShareVersionsThumbnail 内调用） | ⚠️ mock（TestDriveSearchShareDelta 内调用） | ⚠️ mock | — 无文件级分享 | ⚠️ mock（TestShareAndSearch 内调用） | ⚠️ mock（TestBoxShare 内调用） | ⚠️ mock | —（go-mega 无 disable-export） | — 无分享（v1 不做） | — |
| 列出已分享 ListShares | —（API 无列出全部的调用） | —（只有 `shared` 标志 + 全树扫描，无 list 接口） | ⚠️ mock（TestDropboxListShares） | — | — | — | ⚠️ mock（TestPcloudListShares） | — | — 无分享（v1 不做） | — |
| 历史版本 Versions / 恢复 | ⚠️ mock | ⚠️ mock | ⚠️ mock | ⚠️ R2 只验到空列表；真版本恢复待版本化桶（AWS/B2/MinIO） | — 无 API | — | — | — | — 无版本接口 | — |
| 回收站 Trash | ⚠️ mock；真账号 400 已发现 2026-11-30，drive-scoped 修复待 Mac 验 | ⚠️ mock（TestDriveTrash） | — 无列回收站接口 | — 无回收站 | — 无接口 | ⚠️ mock（TestBoxTrash） | ⚠️ mock（TestPcloudTrash） | ⚠️ mock（TestMegaTrash；删除时间/原路径不报告） | — 未实现（v1 无 TrashLister；2026-12-04 已探：PC 协议无列表/还原端点，停做，仅 CLEAR_RECYCLE 彻底删除常量已留，见 docs/189-search-trash-probe.md） | — 无回收站 |
| 容量 Quota | ✅ 2026-11-30 工作/学校账号 25TB（日志所见） | ⚠️ mock（TestDriveQuota） | ✅ 2026-11-26 重授权测试成功 | — 无桶级配额 API | ⚠️ mock（TestDrimeQuotaIsWorkspaceScoped） | ⚠️ mock（TestBoxQuota） | ⚠️ mock（TestPcloudQuota） | ✅ 2026-11-26（50 GB） | ✅ 2026-12-02 真账号扫码登录时容量 9.9 TB / 30.1 TB（挂载 159 根目录页显示；v0.66.0 前原标 ⚠️，按证据规则升档） | ✅ 真实 statfs |
| 服务端复制 Copier | — | —（files.copy 语义不同） | ⚠️ mock（TestDropboxCopyServerSide） | ⚠️ mock（TestS3CopyRoundTrip；e2e 未明确覆盖） | — | — | — | — | ⚠️ mock（TestCloud189CopyFolder、TestCloud189CopySameName；真账号待 Phase 6） | — |
| 预签名直链 PresignedURL | —（Graph 链接不报过期） | — | —（临时链接走 DirectURL） | ⚠️ mock（Mac 清单“直链能打开、1 小时后失效”未验） | — 无签名 URL 端点 | —（临时下载链接） | —（getfilelink 是 DirectURL） | — | —（直链走 DirectURL，不冒充 Presigner） | — |
| 预览直链 DirectURL | ⚠️ mock | —（走回环预览代理） | ⚠️ mock | ⚠️ mock（即预签名直链；Mac 清单“直链能打开、1 小时后失效”未验） | —（走回环预览代理） | —（走回环预览代理） | ⚠️ mock | —（走回环预览代理） | ⚠️ mock（真账号待 Phase 6） | —（走回环预览代理） |
| 缩略图 Thumbnail | ⚠️ mock | ⚠️ mock | ⚠️ mock | — | ⚠️ mock | —（API 有无接口待查） | —（待查） | — | ⚠️ mock（TestCloud189Thumbnail；真账号待 Phase 6） | — |
| 同步 copy（源读 / 目标写） | 目标 ✅ 2026-11-27；源 ❌ 未跑过 | ❌ 未跑过 | ❌ 未跑过 | 源 ✅ 2026-11-27；目标 ❌ 未跑过 | ❌ 源读失败 2026-12-01；目标写未验 | ❌ 未跑过（连认证都没验过） | ❌ 未跑过（连认证都没验过） | ❌ 未跑过同步（核心读写 ✅ 但同步整轮未验） | ❌ 未跑过（真账号待 Phase 6） | ❌ 未留验证记录 |
| 同步 mirror（源读 / 目标写 + 删除） | ❌ 未跑过（mirror 方向无记录） | ❌ 未跑过（mirror 方向无记录） | ❌ 未跑过（mirror 方向无记录） | ❌ 未跑过（mirror 方向无记录） | ❌ 未跑过（mirror 方向无记录；目标写未验） | ❌ 未跑过（连认证都没验过） | ❌ 未跑过（连认证都没验过） | ❌ 未跑过同步（核心读写 ✅ 但同步整轮未验） | ❌ 未跑过（真账号待 Phase 6） | ❌ 未留验证记录 |
| 同步 bidirectional（双向） | ❌ 未跑过（双向无记录） | ❌ 未跑过（双向无记录） | ❌ 未跑过（双向无记录） | ❌ 未跑过（双向无记录） | ❌ 未跑过（双向无记录；目标写未验） | ❌ 未跑过（连认证都没验过） | ❌ 未跑过（连认证都没验过） | ❌ 未跑过同步（核心读写 ✅ 但同步整轮未验） | ❌ 未跑过（真账号待 Phase 6） | ❌ 未留验证记录 |
| 冲突处理（conflict.go 引擎通用规则） | ⚠️ mock（conflict_test.go 7 个测试；双向“保留右”是 no-op，已披露） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） |
| 删除安全闸（>20 个或 >10% 触发三选一） | ⚠️ mock（deletegate_test.go 7 个测试；引擎通用规则） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） |
| Agent 调度（定时任务） | ⚠️ mock（agentrun runner 测试；本机真二进制 e2e 用假 S3，未跑真账号任务） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左） | ⚠️ mock（同左；Agent 从未跑过一次 189 任务） | ⚠️ mock（同左） |
| FUSE 挂载 | ❌ Mac 清单未验 | ❌ Mac 清单未验 | ❌ Mac 清单未验 | — 开关隐藏 | — 开关隐藏 | — 开关隐藏 | — 开关隐藏 | — 开关隐藏 | — 开关隐藏（P0 仅三家） | — 不挂载 |
| 家庭云 Family Cloud | — | — | — | — | — | — | — | — | ⚠️ mock（驱动 15 测 + App 2 测，v0.67.0；真账号 0 项；Mac 验证步骤见 docs/189-family-cloud.md §5，第 0 步先确认账号有家庭云空间） | — |

## 2. 统计

共 310 格（10 盘 × 31 项），2026-12-04 按正表重数（v0.68.0：补 9 行 + 本批 12 格 ❌→⚠️、3 格 —→⚠️ +
同步 1 行拆 3 行后；计数规则：格首符号定档位，同步 copy 行 OneDrive、
S3/R2 两格混合态按“端到端未跑通”计入 ❌，Google Drive 认证格主 verdict
为 ✅、格内“内置应用 ❌”是限定语，仍计 ✅）：

| 档位 | 数量 | 占比 |
|---|---|---|
| ✅ 真账号验证过 | 38 | 12.3% |
| ⚠️ 仅 mock 测试 | 158 | 51.0% |
| ❌ 未测试 / 未知 | 39 | 12.6% |
| — 不适用 | 75 | 24.2% |

> 注：同步 copy 行 OneDrive、S3/R2 两格为混合态（单向 ✅、另一向 ❌），按“端到端未跑通”计入 ❌；
> 按盘 ✅ 数不计这两格。mirror / bidirectional 两行无方向记录，一律计 ❌。
> 旧版统计（✅ 34 / ⚠️ 76 / ❌ 28）是 2026-12-02 天翼云盘列刚加上时的数，
> 漏数了 189 认证格的 ✅；2026-12-04 重数（家庭云行新增后，200 格）为
> ✅ 36 / ⚠️ 72 / ❌ 31 / — 61；本次补行 + 拆行后又变，见上表。

按盘看（✅ 数）：本地 10、MEGA 9、S3/R2 8、OneDrive 4、Drime 2、Dropbox 2、天翼云盘 2、Google Drive 1、Box 0、pCloud 0。
也就是说：**四家云盘（Box、pCloud 全是 0，Google Drive 除认证外、天翼云盘除认证与容量外）几乎全是 mock；**
真正端到端跑通过的云只有 R2、MEGA 两家，OneDrive 只跑通过目标侧，Drime 只跑通过 List。

## 3. “以为验过其实没验过”的项

这些是最容易误判的，逐条写清楚，免得以后再有人当成已验证：

1. **Drime“真账号跑通过”（能力矩阵 §5.2/§5.3 的说法）——跑通的是 aigo Python 流水线，不是 ZyDrive 的 Go 驱动。**
   aigo 上传器是另一套客户端（自己调 Drime API + R2 预签名直链），它跑通只证明 Drime 账号与 API 本身可用，
   不证明 ZyDrive 驱动的 `OpenRead`/`Upload` 能跑。结果就是：驱动的读第一次碰真 API（2026-12-01 14:14 同步）
   当场失败。以后“真账号跑通过”只认 ZyDrive 驱动本身跑的，别的客户端不算。
2. **OneDrive 409 恢复（135 MB .dmg）——修法随 v0.12.0/v0.13.0 推上了，但恢复路径只在 mock 上跑过。**
   真账号复测仍在 Mac 清单里未打勾，不要当成已验证。
3. **S3 版本功能——R2 e2e 容易被当成版本已验，实际 R2 不支持版本控制，只验到空列表。**
   真版本恢复须在真 AWS S3 / B2 / MinIO 版本化桶上验，至今没验过。
4. **Dropbox 分享 409 fallback、Box 分享 PUT 端点——修完“复测通过”指的是 mock 复测，**
   不是真账号上点过分享。Mac 清单 v0.22.0/v0.25.0 里的分享项至今未打勾。
5. **MEGA“e2e 全过”——清单里没有分享。** 分享只有 mock（TestMegaShare），不要把“全过”理解成每一项都过了。
6. **pCloud 小文件上传 err 遮蔽 bug——修完只有 mock 回归测试，** 真账号上小文件上传本身也没验过。

## 4. 最高风险缺口（按风险排序，同步路径优先）

1. **Drime OpenRead（已爆雷，修在 v0.45.0 待推）**——同步源读，Drime2sp 每天会走。待办：推 45 → 服务器 Agent 换 0.45.0 → 重跑 Drime2sp，整轮跑完即关闭。
2. **Google Drive / Dropbox / OneDrive 作同步源（读）——全是 mock，❌ 未跑过。** 任何一家在读路径上有 Drime 同款 quirks（重定向、签名、限流、分页），都会在第一次同步时整轮失败。待办：每家各跑一轮小规模同步（源读 + 目标写），先 OneDrive（已有目标侧 ✅，补源侧），再 Google Drive、Dropbox。
3. **Dropbox / Box / pCloud 核心操作零 mock 测试**——Dropbox 的 Stat/Mkdir/Rename/Delete、Box 的 Stat/Mkdir/Rename/Delete、pCloud 的 Rename/Delete 在驱动层连一次调用都没有（`grep p.Method(` 计数为 0）。这比“只有 mock”还低一档：代码里的拼写错误都能直接上线。待办：先给这三家把核心 8 方法的 mock 测试补齐，再谈真账号。
4. **断点续传的恢复分支（S3 / OneDrive / Google Drive / Dropbox / Box）——全是 mock。** 正常上传和“中断后续传”是两回事；409、会话过期、offset 错位这些分支 mock 只能验逻辑，验不了真 API 的错误形态。Mac 清单 v0.23.0 的大文件续传项至今未打勾。待办：每家传一个 >100 MB 文件，中途杀应用/断网，重启后续传完成。
5. **Box / pCloud 连认证都没验过。** 没有真实账号，自建应用流程从未走通过；这两家参与的任何同步、分享、搜索都是空中楼阁。待办：先完成自建应用注册 + 一次连接测试，再排功能验证。
6. **分享链接（7 家）与版本恢复（Google Drive / Dropbox / S3）——全是 mock。** 分享是用户会直接点开给别人看的功能，出问题丢人；版本恢复是灾难时才用的功能，出问题丢数据。待办：Mac 清单 v0.22.0/v0.25.0 的分享与版本项逐项打勾；S3 版本恢复去版本化桶上验。
7. **FUSE 挂载（Google Drive / Dropbox / OneDrive）——Mac 清单 v0.19.0 全未打勾。** 真挂载只在 Mac 上能验（Finder 出卷、开关、txt 保存、跨电脑发现、退出提示），VM 里一次都没跑过。

## 5. 维护方法
- **每真账号验过一项**：把对应格改成 ✅，证据写进格里，格式：`✅ YYYY-MM-DD 场景`（场景 = 同步/手动操作/连接测试；
  能写测试名、提交号、运行记录位置的都写上）。证据查不到的不要写 ✅。
- **修了 bug 但还没在真账号上复验**：格子保持原档位，在格里补一句“修复在 vX 待验”（Drime OpenRead 现在就是这个状态）。
- **新增功能点**：先补能力矩阵（活文档规则），再给本表加一列；新盘接入时先给本表加一行，初始全 ❌，逐项打勾。
- **每版本复核一次**：对照 Mac 清单的打勾情况同步更新本表；❌ 格按 §4 的顺序排进下一轮 Mac 验证，不要按盘平均用力。
- **口径**：只有 ZyDrive 驱动本身在真账号上跑的才算 ✅；别的客户端（aigo、rclone、浏览器）跑通的不算；
  mock 测试通过的不升档；“用户天天在用但没记录”不算——要补一条 dated 记录才能升档。

## 6. 易误读的格子（加注，不改数字）

以下格子只看符号会读错，逐条澄清。数字本身不动，计数规则见 §2。

1. **❌ 常指“mock 零调用”，不是“无实现”。** ❌ 的定义是“无测试、无真账号证据，或真账号跑过且失败”，
   有方法、无测试的格子也标 ❌——例如 Dropbox 服务端复制（`Copier` 方法在，`❌ 方法在，无测试`）、
   Dropbox / Box / pCloud 的 Stat / Mkdir / Rename / Delete（驱动层 0 调用，见 §4 第 3 条）。
   读表时看格内文字区分“没实现”与“实现了没测过”，不要把 ❌ 一律读成“功能没有”。
2. **OneDrive 认证 ✅ 不等于同步源侧 ✅。** 认证格的 ✅ 只说明授权换 token 成功（2026-11-27 Agent
   同步跑通）；同步 copy 行里 OneDrive 是“目标 ✅、源 ❌ 未跑过”的混合态，源侧读路径至今没在
   真账号上跑过。不要拿认证 ✅ 当成“OneDrive 同步已验”。
3. **Google Drive 认证 ✅ 同格内嵌“内置应用 ❌”。** ✅ 的是自建应用换 token 成功（2026-12-01），
   内置应用（一键授权）在真账号上失败过（`client_secret` 缺失）；该格不是“Google 授权全通”，
   一键授权仍待修复后重验。
4. **189 容量 ✅ 仅一次挂载页显示，充值未确认。** 证据是 2026-12-02 真账号扫码登录同场在挂载 159
   根目录页看到 9.9 TB / 30.1 TB；用户 12-02 说“待会充值”，至今没明确确认充值，不要读成
   “已确认是付费容量”。大文件上传类探针仍待充值确认，不要擅自跑。
5. **S3/R2 ✅×8 的测试桶令牌已删、不可复现。** 2026-11-26 R2 测试桶（hk-ecs）端到端 8 个 ✅
   是历史证据，该桶令牌用户已确认删除；不要理解成“随时能在同一个桶上重跑复现”，重验须另建桶、
   另取令牌。
