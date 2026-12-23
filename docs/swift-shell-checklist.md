# Swift 壳阶段 1：205 方法逐页点验清单

> 生成日期 2026-12-23，脚本化提取（只读分析，未改代码）。计划见 `docs/swift-shell-plan.md` 阶段 1：205 方法全量回归（反射分发单测枚举＋前端逐页点验），验收「前端每页功能与 mygo 版一致，清单逐项过」。

## 提取方法与口径

- Go 侧：`internal/app/bind.go` 中 `func (s *DesktopService) X(...)` 全部导出方法（参数个数不含 `ctx context.Context`）。
- 生成客户端：`frontend/src/mygo.ts` 中 `bind<...>("DesktopService.X", ...)` 条目。
- api 封装：`frontend/src/api/client.ts` 的 `api` 对象逐键解析其调用的 `DesktopService.*`（`api.xxx -> DesktopService.Yyy`）。
- 前端实际调用：`frontend/src/**`（除 `mygo.ts`、`api/client.ts`）中 `api.xxx(` 调用点，含跨行 `api\n .xxx()` 写法；注释已剔除。前端无绕过 api 层直调 `DesktopService.*` 的代码（仅注释提及）。
- 同一方法在多页出现时每页各列一行（逐页点验）；附录 A 给 205 方法全量索引去重。
- 分类：只读＝不改本地/远端/会话状态（联网读、铸短期链、读文件内容仍记只读，但在验证方式里降级）；写＝改状态；特殊通道＝原生对话框/系统打开/退出握手。
- 验证方式：形状单测＝反射分发枚举签名形状（全部 205 方法基线）；安全只读探针＝无副作用且无参或参数可由前置只读结果构造，可自动跑；需用户点验＝只读但联网较重/铸链/读内容/含 secret/原生通道；写操作（阶段 3 补强）＝隔离环境契约测试真跑成功路径或错误形状，真实成功路径仍需用户点验的在「阶段 3」节逐条给步骤。

## 覆盖汇总

- DesktopService 方法（Go）：**205**；mygo.ts 客户端条目：**205**；差集：Go 有 mygo 无 **0**，mygo 有 Go 无 **0**（同名同形，参数个数逐一一致）。
- api 封装键：**204** 个，其中 `api.health` 走 HTTP `/api/health`、不对应 DesktopService；其余 203 键各映射恰好 1 个 DesktopService 方法，覆盖 **203** 个方法。
- 无 api 封装的 DesktopService 方法：**2** 个——`CancelMount`、`CleanupIncompleteUploads`（前端无从调用，Swift 壳只需形状单测覆盖）。
- 前端实际调用：api 键 **198** 个、调用点 **290** 处，对应 DesktopService 方法 **198 / 205**。
- 前端未用方法：**7** 个（见下「未被前端调用」节逐行列）。其中有 api 封装但从未调用 5 个 api 键（`api.deletePolicyForJob`、`api.exportAgentTaskBundle`、`api.pushTaskBundleToAgent`、`api.retryMount`、`api.runSync`），加无封装 2 个。
- 分类分布：只读 71、写 127、特殊通道 7。安全只读探针 53 个（见下节清单）。
- 写操作自动化（阶段 3，2026-12-23）：写 127 中 **79 成功路径隔离真跑**（临时目录本地盘/假凭证/mock Agent·S3·OAuth，`internal/coreserver/write_contract_test.go`）、**46 仅错误形状真跑**（本地拒绝发生在联网/真实副作用之前）、**2 完全用户点验**（`BeginCloud189QRCode` 直连天翼登录服务、`ResetFPData` 启 FP runtime/helper）。自动化覆盖口径＝RPC 契约形状 125/127；46＋2＝**48 个方法的真实成功路径仍需用户点验**，步骤见「阶段 3」节。79 个成功真跑不证明真实云端/真实凭证/真实 Agent 行为，那部分仍以逐页清单为准。

## 安全只读探针清单（可自动跑）

无副作用；参数无参或可由前置只读结果构造。联网项已标注，注意频率、勿对云盘高频轮询；探针只判形状/非空，不打印返回值内容（尤其 `BuiltinOAuthClientID` 只判非空）。

2026-12-23 编译机实测（Swift 壳完整包 + 真实配置副本，19 盘/2 Agent/8 任务）：
53 个全跑，50 OK；3 个业务报错形状通——`CheckDownloadDir`（设置里的下载目录在编译机不存在）、
`ListShares`（该盘不支持列分享）、`ListTrash`（该 OneDrive 账号不支持回收站列表）。

| ☐ | 方法 | api | 参数构造 |
|---|---|---|---|
| ☑ | `AgentCheckGitHubUpdate` | `api.agentCheckGitHubUpdate` | id←ListAgents（联网查 Release） |
| ☑ | `AgentDashboardCards` | `api.agentDashboardCards` | 无参（联网探针各 Agent health） |
| ☑ | `AgentJobs` | `api.agentJobs` | id←ListAgents（联网只读） |
| ☑ | `AgentStatus` | `api.agentStatus` | 无参 |
| ☑ | `AgentSystem` | `api.agentSystem` | id←ListAgents（联网只读） |
| ☑ | `BrowseCached` | `api.browseCached` | mountID←ListMounts，ref←该盘 rootRef（只读缓存，不触发刷新） |
| ☑ | `BuiltinOAuthClientID` | `api.builtinOAuthClientID` | provider←枚举任一值（只判非空，不打印值） |
| ☑ | `CheckDesktopUpdate` | `api.checkDesktopUpdate` | 无参（联网查 version.json） |
| ☑ | `CheckDownloadDir` | `api.checkDownloadDir` | path←GetSettings 的 downloadDir 或已知存在目录 |
| ☑ | `DeletePolicyForJob` | `api.deletePolicyForJob` | job←ListSyncJobs 任一项（纯计算） |
| ☑ | `GetBrowseState` | `api.getBrowseState` | mountID←ListMounts（会向 provider 校验，联网只读） |
| ☑ | `GetFPHelperStatus` | `api.getFPHelperStatus` | 无参 |
| ☑ | `GetFPStatus` | `api.getFPStatus` | 无参 |
| ☑ | `GetJobRunDetail` | `api.getJobRunDetail` | jobID+runID←ListJobRuns 首项（无 run 跳过） |
| ☑ | `GetLastActiveMount` | `api.getLastActiveMount` | 无参 |
| ☑ | `GetMountCacheInfo` | `api.getMountCacheInfo` | 无参 |
| ☑ | `GetMountExitState` | `api.getMountExitState` | 无参 |
| ☑ | `GetMountStatus` | `api.getMountStatus` | 无参 |
| ☑ | `GetOpenAtLogin` | `api.getOpenAtLogin` | 无参（特殊通道，只读） |
| ☑ | `GetSettings` | `api.getSettings` | 无参 |
| ☑ | `GetSystemProxy` | `api.getSystemProxy` | 无参 |
| ☑ | `GetVersions` | `api.getVersions` | 无参 |
| ☑ | `IsFavorite` | `api.isFavorite` | mountID+ref←BrowseCached 首项 |
| ☑ | `LicenseStatus` | `api.licenseStatus` | 无参 |
| ☑ | `ListAgents` | `api.listAgents` | 无参 |
| ☑ | `ListCloud189Families` | `api.listCloud189Families` | sourceMountID←天翼盘 mountID（无天翼盘跳过，联网只读） |
| ☑ | `ListFavorites` | `api.listFavorites` | 无参 |
| ☑ | `ListGPGKeys` | `api.listGPGKeys` | 无参 |
| ☑ | `ListImageHostRecords` | `api.listImageHostRecords` | 无参 |
| ☑ | `ListJobProgress` | `api.listJobProgress` | 无参 |
| ☑ | `ListJobRuns` | `api.listJobRuns` | jobID←ListSyncJobs 任一项 |
| ☑ | `ListMounts` | `api.listMounts` | 无参 |
| ☑ | `ListProxies` | `api.listProxies` | 无参 |
| ☑ | `ListRecents` | `api.listRecents` | 无参 |
| ☑ | `ListShares` | `api.listShares` | mountID←ListMounts（联网只读） |
| ☑ | `ListSyncJobs` | `api.listSyncJobs` | 无参 |
| ☑ | `ListTrash` | `api.listTrash` | mountID←ListMounts（联网只读） |
| ☑ | `ListVaults` | `api.listVaults` | 无参 |
| ☑ | `ListVersions` | `api.listVersions` | mountID+ref←BrowseCached 任一文件（不支持版本盘返回空/错亦算形状通） |
| ☑ | `MountQuotas` | `api.mountQuotas` | 无参（联网查各盘用量） |
| ☑ | `MountSummaries` | `api.mountSummaries` | 无参 |
| ☑ | `MountsLoading` | `api.mountsLoading` | 无参 |
| ☑ | `PlayerMpvStatus` | `api.playerMpvStatus` | 无参 |
| ☑ | `PlayerResumeInfo` | `api.playerResumeInfo` | mountID+ref←BrowseCached 任一文件 |
| ☑ | `PlayerState` | `api.playerState` | 无参 |
| ☑ | `PlayerVisualizerState` | `api.playerVisualizerState` | 无参 |
| ☑ | `PlayerWatchList` | `api.playerWatchList` | 无参 |
| ☑ | `PreviewCacheInfo` | `api.previewCacheInfo` | 无参 |
| ☑ | `SearchAll` | `api.searchAll` | query=""（空查询返回分组，不扫盘） |
| ☑ | `TestAgent` | `api.testAgent` | id←ListAgents（无鉴权 health 探针） |
| ☑ | `TransferStats` | `api.transferStats` | 无参 |
| ☑ | `Transfers` | `api.transfers` | 无参 |
| ☑ | `ValidateJob` | `api.validateJob` | job←ListSyncJobs 任一项（纯校验） |

明确排除在探针外（只读但不自动跑）：`Browse`（触发后台刷新＋写目录缓存）、`PreviewSync`（双边全树扫描）、`Search`（实时搜索负载）、`AgentSpeedTest`（耗带宽）、`PreviewURL`/`PresignedURL`（铸短期链）、`PreviewText`/`AudioCover`/`PlayerLyrics`/`InspectGPG`（读文件内容）、`GetCustomOAuthApp`（返回值含 secret 字段）、`TestMountConfig`/`ListS3Buckets`/`ListDrimeWorkspaces`（需填凭证）、`PollOAuthCallback`/`PollCloud189QRCode`（需进行中的登录会话）、`TestProxy`/`TestProxyAddress`（向任意 URL 发请求）。

## 阶段 3：写操作用户点验步骤（48 个真实成功路径）

> 口径：写 127 中 79 个成功路径已在隔离环境真跑（临时目录本地盘、假凭证、mock Agent/S3/OAuth，见 `internal/coreserver/write_contract_test.go` 的 `TestWriteSuccessChain`），46 个只真跑了错误形状（`TestWriteErrorShapes`：本地拒绝发生在联网/真实副作用之前），2 个完全没自动跑。下面 48 条＝46＋2 的**真实成功路径**点验步骤，按页分组；每条给前置条件、操作、预期结果。79 个隔离真跑证明的是 RPC 形状与本地逻辑，真实云盘/真实凭证/真实 Agent 的行为仍以逐页清单点验为准，不在此重复。
> 安全：涉及删除/清空/重置的一律用可丢弃的测试文件、测试任务；更新 Agent 前先确认无同步在跑。

### 2. 文件浏览（网盘页）

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `ShareLink` | 已登录的云盘里有一个可丢弃测试文件 | 右键文件→分享/复制分享链接 | 拿到可打开的分享链接（无痕窗口能访问）；界面给出链接或已复制提示 |
| ☐ `RevokeShare` | 上一条刚建的分享还在 | 右键同一文件→取消分享 | 分享链接随即失效（无痕窗口打不开）；文件本身不受影响 |
| ☐ `ImageHostLink` | 支持图床的盘里有一张测试图片 | 右键图片→图床链接（或等价入口） | 生成可直接外链的图片 URL，浏览器打开能看到图 |
| ☐ `RestoreVersion` | 支持版本历史的盘（Google Drive/OneDrive）里有改过至少两次的测试文件 | 打开版本历史→选旧版本→恢复 | 文件内容变回所选旧版本；当前版本按该盘规则保留或被覆盖并有提示 |
| ☐ `TransferCloud189FamilyToPersonal` | 天翼家庭云盘已挂载，家庭云里有可丢弃测试文件 | 家庭云里右键文件→转存到个人云 | 个人云出现该文件，家庭云原文件保留（或按界面说明），无报错 |

### 4. 添加网盘

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `BeginCloud189QRCode` | 天翼云盘账号手机 App 在手边；无进行中的扫码登录 | 添加网盘→天翼→扫码登录，手机扫码并确认 | 页面从等待扫码变为已确认，继续保存后挂载出现且能列目录；取消/超时有明确提示 |
| ☐ `BeginCloud189PasswordLogin` | 天翼账号密码（只在自己机器上填） | 添加网盘→天翼→账号密码登录并提交 | 进入短信验证码步骤或直接登录成功；密码错误时给出人话报错 |
| ☐ `SubmitCloud189SMSCode` | 上一条已触发短信验证码 | 填入短信验证码并提交 | 登录完成、可保存挂载；验证码错误/过期有明确提示且可重发 |
| ☐ `AddCloud189FamilyMount` | 天翼个人盘已挂载且账号有家庭云 | 在天翼盘上选家庭云→添加家庭云挂载 | 侧栏多出家庭云盘，能列出家庭云文件，与个人盘互不串扰 |

### 5. 同步任务

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `StartSync` | 一个两端都是测试目录/测试盘的单向复制任务，源端放一个新文件 | 点「开始同步」跑完整轮 | 新文件传到目标端，任务面板显示完成汇总（文件数/字节），无报错 |
| ☐ `StartSyncIncremental` | 上一条已完整跑过一轮；源端再改一个文件 | 点「增量同步」 | 只传变化的文件，汇总数字与改动相符，不整树重扫 |
| ☐ `RunSync` | 前端当前无入口（api 封装未被调用） | 无前台操作可走；如后续接入口，用测试任务点运行 | 与 `StartSync` 同口径：跑完有汇总；现阶段记「无入口，跳过」即可 |
| ☐ `ResolveSyncConfirm` | 一个会触发删除确认/冲突确认的测试任务（删除开关开、目标端有将被删的测试文件） | 运行任务→在确认弹窗选「只同步非删除部分」或「确认删除」 | 按所选执行：选非删除则目标独有文件保留且任务记删除暂挂；选确认则只删弹窗列出的文件 |

### 6. Agent 管理

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `AgentUpdateFromGitHub` | 一台真实 Agent 在线，且**先确认无同步任务在跑** | Agent 页→从 GitHub 更新→确认 | Agent 重启后版本变新、health 正常；有任务在跑时应先被拦下或明确警告 |

### 7.1 设置·通用 / 7.9 挂载与 Finder / 7.11 Pro

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `SetOpenAtLogin` | 打包版 App（非 dev 运行） | 设置→通用→打开「开机启动」，注销重登或查系统设置登录项；再关掉 | 登录项随开关增减；关闭后不再自启 |
| ☐ `SetFPEnabled` | 一个支持 Finder 挂载的云盘已添加 | 挂载设置里打开该盘的 Finder 挂载开关 | Finder 侧栏出现该盘，打开能列文件；关掉后盘从 Finder 消失 |
| ☐ `ClearFPCache` | 上一条盘已挂载且打开过几个文件夹 | 设置→挂载→清除该盘缓存 | 缓存被清（界面给出释放量或完成提示），盘仍可打开、文件重新拉取正常 |
| ☐ `DeleteFPLocalCopies` | 挂载盘里有已下载到本地的副本（打开过的文件） | 设置→挂载→删除本地副本 | 本地副本释放空间，云端文件不受影响，再打开会重新下载 |
| ☐ `ResetFPData` | 已知当前挂载盘与本地副本状态；重要本地副本先确认云端有原件 | 设置→挂载→重置 File Provider 数据并确认 | 挂载域注销、本地副本保留但与云端脱钩；重新开启挂载后能正常列文件（token 轮换不丢盘） |
| ☐ `ActivateLicense` | 官方 Pro 包 + 一个有效试用/购买激活票据 | 设置→Pro→粘贴票据激活 | 显示 Pro 已激活与到期/席位信息，Pro 功能（如第 4 个挂载）解锁 |
| ☐ `RefreshLicense` | 上一条已激活 | 设置→Pro→刷新许可证状态 | 状态与服务端一致（到期/席位不变或按服务端更新），无报错 |
| ☐ `DeactivateLicense` | 已激活且确认要释放本机席位 | 设置→Pro→解除激活 | 本机降回免费版（超额挂载只读、自动化暂停），Portal 里该设备席位释放 |

### 11. 回收站 / 12. 图床

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `RestoreTrash` | 支持回收站的盘（Google Drive/OneDrive）回收站里有可丢弃测试文件 | 回收站页选文件→恢复 | 文件回到原位置（或界面说明的位置），回收站里消失 |
| ☐ `DeleteTrashForever` | 同上，回收站里有可丢弃测试文件 | 选文件→彻底删除并确认 | 文件从回收站消失且不可恢复，其他回收站文件不受影响 |
| ☐ `EmptyTrash` | 回收站里只有可丢弃测试文件 | 点「清空回收站」并确认 | 回收站变空，界面计数归零 |
| ☐ `ImageHostUpload` | 支持图床的盘已挂载，手边有一张测试图片 | 图床页上传图片 | 上传成功并生成外链 URL，浏览器打开能看到图，记录出现在图床列表 |
| ☐ `RevokeImageHostRecord` | 上一条的图床记录还在 | 图床列表里撤销/删除该记录 | 外链失效（打开 404 或无权限），记录从列表消失 |

### 14. 播放器（先播一个真实文件再逐项）

> 前置统一：用真实云盘/本地盘里的音视频文件点播放，播放器窗口已打开且正在播放；逐项操作后看画面/声音/播放列表是否如预期。`PlayerPlay`/`PlayerPlayAt`/`PlayerPlayAudio` 是入口本身，先验这三条再验控制类。

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `PlayerPlay` | 盘里有一个可播视频 | 双击/右键播放 | 播放器打开并开始播放，有画面有声音 |
| ☐ `PlayerPlayAt` | 同上，且知道一个中间时间点 | 从「继续播放/定位到某秒」入口打开（或拖进度后重开） | 从指定时间点开始播，不是从头 |
| ☐ `PlayerPlayAudio` | 盘里有一个音频文件 | 双击/右键播放 | 音频开始播放，界面显示曲目信息 |
| ☐ `PlayerPause` / `PlayerResume` | 正在播放 | 点暂停，再点继续 | 画面/声音停住再恢复，进度不跳 |
| ☐ `PlayerSeek` | 正在播放 | 拖动进度条到另一处 | 跳到目标时间继续播，缓冲提示合理 |
| ☐ `PlayerNext` / `PlayerPrev` | 播放列表里至少 2 首/集 | 点下一首、上一首 | 切到相邻条目并播放，列表高亮跟随 |
| ☐ `PlayerPlayIndex` | 播放列表里至少 2 条 | 点列表里非当前的一条 | 直接播所点条目 |
| ☐ `PlayerMoveInPlaylist` | 播放列表里至少 2 条 | 拖动一条换位置 | 顺序改变，当前播放不受影响 |
| ☐ `PlayerRemoveFromPlaylist` | 播放列表里至少 2 条 | 移除一条非当前条目 | 条目消失，其余顺序不变 |
| ☐ `PlayerClearPlaylist` | 播放列表非空 | 清空播放列表 | 列表变空，播放停止或按界面说明处理 |
| ☐ `PlayerSetVolume` / `PlayerSetMuted` | 正在播放且有声音 | 拖音量、点静音再取消 | 音量随拖动变化；静音后无声、取消后恢复 |
| ☐ `PlayerSetLoop` | 播放列表至少 1 条 | 切换循环模式（单曲/列表/关）并等播完或拖到结尾 | 按所选模式单曲重播/列表循环/播完停 |
| ☐ `PlayerShuffle` | 播放列表至少 3 条 | 打开随机播放后点下一首几次 | 顺序随机且不重复当前条目；关掉恢复顺序 |
| ☐ `PlayerSetAudioDevice` | 系统有至少两个音频输出（或耳机+扬声器） | 播放器里切换音频设备 | 声音切到所选设备，播放不中断 |
| ☐ `PlayerVisualizerStart` | 正在播放音频 | 打开可视化/频谱 | 频谱随音乐动；关掉（`PlayerVisualizerStop` 已隔离真跑）后消失 |
| ☐ `PlayerStop` | 正在播放 | 点停止/关闭播放器 | 播放停止，窗口按预期关闭或回到列表 |

### 未被前端调用（无前台入口）

| 方法 | 前置条件 | 操作 | 预期结果 |
|---|---|---|---|
| ☐ `CleanupIncompleteUploads` | 前端无入口（无 api 封装） | 无前台操作可走 | 现阶段记「无入口，跳过」；将来接入口时用有未完成分片上传的测试盘验清理计数 |
| ☐ `RetryMount` | 前端无入口（api 封装未被调用）；FUSE 挂载已按产品决定不用 | 无前台操作可走 | 现阶段记「无入口，跳过」；Finder 挂载走 `SetFPEnabled` 那条 |

## 逐页点验

### 1 全局壳与侧栏

调用文件：`App.tsx`、`components/Sidebar.tsx`、`components/CommandPalette.tsx`（ExitDialog/Toasts/NowPlayingBar 等无 api 直调，经 App 回调）。本节方法 27 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AddCloud189FamilyMount` | `api.addCloud189FamilyMount` | `components/Sidebar.tsx`:1432 | 2（sourceMountID, familyID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `AgentStatus` | `api.agentStatus` | `App.tsx`:425 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ConfirmExit` | `api.confirmExit` | `App.tsx`:309 | 1（quit） | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `FlushMountDirty` | `api.flushMountDirty` | `App.tsx`:330 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetLastActiveMount` | `api.getLastActiveMount` | `App.tsx`:516 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountExitState` | `api.getMountExitState` | `App.tsx`:279,334 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountStatus` | `api.getMountStatus` | `App.tsx`:131 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSettings` | `api.getSettings` | `App.tsx`:500 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListAgents` | `api.listAgents` | `App.tsx`:424 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListCloud189Families` | `api.listCloud189Families` | `components/Sidebar.tsx`:1471 | 1（sourceMountID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListMounts` | `api.listMounts` | `App.tsx`:410 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListSyncJobs` | `api.listSyncJobs` | `App.tsx`:442 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListVaults` | `api.listVaults` | `App.tsx`:485 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountQuotas` | `api.mountQuotas` | `App.tsx`:450 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountSummaries` | `api.mountSummaries` | `App.tsx`:472 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountsLoading` | `api.mountsLoading` | `App.tsx`:612 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MoveMount` | `api.moveMount` | `components/Sidebar.tsx`:526 | 3（id, group, index） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PlayerBringToFront` | `api.playerBringToFront` | `App.tsx`:226 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PlayerState` | `api.playerState` | `App.tsx`:169 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerStop` | `api.playerStop` | `App.tsx`:234 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RemoveMount` | `api.removeMount` | `components/Sidebar.tsx`:1186 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Search` | `api.search` | `components/CommandPalette.tsx`:144 | 2（mountID, query） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `SearchAll` | `api.searchAll` | `components/CommandPalette.tsx`:160 | 1（query） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `SetLastActiveMount` | `api.setLastActiveMount` | `App.tsx`:369 | 1（mountID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Transfers` | `api.transfers` | `App.tsx`:434 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `UpdateMountGroup` | `api.updateMountGroup` | `components/Sidebar.tsx`:747,774 | 2（id, group） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountMeta` | `api.updateMountMeta` | `components/Sidebar.tsx`:1404 | 3（id, displayName, group） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 2 文件浏览

调用文件：`components/FileBrowser.tsx`、`components/file-browser/toolbar.tsx`、`components/InspectorInfo.tsx`、`components/UploadTargetDialog.tsx`（FileTable/FileGrid/ContextMenu/file-browser/dialogs.tsx 无 api 直调，经 props 回调）。本节方法 36 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AddCloud189FamilyMount` | `api.addCloud189FamilyMount` | `components/file-browser/toolbar.tsx`:110 | 2（sourceMountID, familyID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `BatchCopy` | `api.batchCopy` | `components/FileBrowser.tsx`:605 | 4（srcMount, refs, dstMount, dstRef） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `BatchDownload` | `api.batchDownload` | `components/FileBrowser.tsx`:579 | 3（mountID, refs, destDir） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Browse` | `api.browse` | `components/FileBrowser.tsx`:1005；`components/InspectorInfo.tsx`:67；`components/UploadTargetDialog.tsx`:83 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `BrowseCached` | `api.browseCached` | `components/FileBrowser.tsx`:1069 | 2（mountID, ref） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `DeleteNodes` | `api.deleteNodes` | `components/FileBrowser.tsx`:864,965 | 2（mountID, refs） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Favorite` | `api.favorite` | `components/FileBrowser.tsx`:392 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetBrowseState` | `api.getBrowseState` | `components/FileBrowser.tsx`:1018,1225 | 1（mountID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSettings` | `api.getSettings` | `components/FileBrowser.tsx`:571 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ImageHostLink` | `api.imageHostLink` | `components/FileBrowser.tsx`:496 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ListCloud189Families` | `api.listCloud189Families` | `components/file-browser/toolbar.tsx`:76 | 1（sourceMountID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListFavorites` | `api.listFavorites` | `components/FileBrowser.tsx`:208 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListVersions` | `api.listVersions` | `components/InspectorInfo.tsx`:199 | 2（mountID, ref） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `Mkdir` | `api.mkdir` | `components/FileBrowser.tsx`:845；`components/UploadTargetDialog.tsx`:129 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `MoveNodes` | `api.moveNodes` | `components/FileBrowser.tsx`:892 | 4（srcMount, refs, dstMount, dstRef） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `OpenWithSystemApp` | `api.openWithSystemApp` | `components/FileBrowser.tsx`:790 | 2（mountID, ref） | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PickFiles` | `api.pickFiles` | `components/FileBrowser.tsx`:1453 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PickFolders` | `api.pickFolders` | `components/FileBrowser.tsx`:1474 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PlayerPlay` | `api.playerPlay` | `components/FileBrowser.tsx`:281,348 | 4（mountID, ref, dirRef, resume） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayAt` | `api.playerPlayAt` | `components/FileBrowser.tsx`:332,366 | 4（mountID, ref, dirRef, positionSec） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayAudio` | `api.playerPlayAudio` | `components/FileBrowser.tsx`:279,346 | 4（mountID, ref, dirRef, resume） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerResumeInfo` | `api.playerResumeInfo` | `components/FileBrowser.tsx`:310 | 2（mountID, ref） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerWatchList` | `api.playerWatchList` | `components/FileBrowser.tsx`:230 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PresignedURL` | `api.presignedUrl` | `components/InspectorInfo.tsx`:328 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `RecordRecent` | `api.recordRecent` | `components/FileBrowser.tsx`:793 | 6（mountID, ref, name, kind, size, isDir） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RenameNode` | `api.renameNode` | `components/FileBrowser.tsx`:812 | 3（mountID, srcRef, newName） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RestoreVersion` | `api.restoreVersion` | `components/InspectorInfo.tsx`:225 | 3（mountID, ref, versionID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RevealInFinder` | `api.revealInFinder` | `components/FileBrowser.tsx`:778 | 2（mountID, ref） | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `RevokeShare` | `api.revokeShare` | `components/InspectorInfo.tsx`:280 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SetBrowseState` | `api.setBrowseState` | `components/FileBrowser.tsx`:1049 | 3（mountID, ref, path） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ShareLink` | `api.shareLink` | `components/InspectorInfo.tsx`:263 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `TestMount` | `api.testMount` | `components/FileBrowser.tsx`:1183 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TransferCloud189FamilyToPersonal` | `api.transferCloud189FamilyToPersonal` | `components/FileBrowser.tsx`:635 | 3（familyMountID, srcRef, dstRef） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `Transfers` | `api.transfers` | `components/FileBrowser.tsx`:939,1409 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `Unfavorite` | `api.unfavorite` | `components/FileBrowser.tsx`:391 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UploadFiles` | `api.uploadFiles` | `components/FileBrowser.tsx`:1390 | 3（mountID, ref, paths） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 3 双栏（同步选源/目标）

调用文件：`components/DualPane.tsx`。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `Browse` | `api.browse` | `components/DualPane.tsx`:162,193 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `BrowseCached` | `api.browseCached` | `components/DualPane.tsx`:226 | 2（mountID, ref） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `Mkdir` | `api.mkdir` | `components/DualPane.tsx`:438 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PickFolders` | `api.pickFolders` | `components/DualPane.tsx`:320 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |

### 4 添加网盘与 OAuth

调用文件：`components/AddMountDialog.tsx`（`components/add-mount/*` 无 api 直调，经 props 回调）。本节方法 20 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AddMount` | `api.addMount` | `components/AddMountDialog.tsx`:852 | 1（in） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `BeginCloud189PasswordLogin` | `api.beginCloud189PasswordLogin` | `components/AddMountDialog.tsx`:472 | 3（account, password, proxyRef） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `BeginCloud189QRCode` | `api.beginCloud189QRCode` | `components/AddMountDialog.tsx`:447 | 1（proxyRef） | 写 | 形状单测；用户点验（见阶段 3 节） |
| ☐ | `BeginOAuth` | `api.beginOAuth` | `components/AddMountDialog.tsx`:1086 | 3（provider, clientID, region） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `BuiltinOAuthClientID` | `api.builtinOAuthClientID` | `components/AddMountDialog.tsx`:588 | 1（provider） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `CancelCloud189QRCode` | `api.cancelCloud189QRCode` | `components/AddMountDialog.tsx`:387,518 | 1（loginID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CancelOAuth` | `api.cancelOAuth` | `components/AddMountDialog.tsx`:373,514,1051 | 1（state） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteCustomOAuthApp` | `api.deleteCustomOAuthApp` | `components/AddMountDialog.tsx`:1237 | 1（provider） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ExchangeOAuthCode` | `api.exchangeOAuthCode` | `components/AddMountDialog.tsx`:1151 | 7（provider, clientID, clientSecret, code, state, tokenURL, proxyRef） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetCustomOAuthApp` | `api.getCustomOAuthApp` | `components/AddMountDialog.tsx`:598,1028 | 1（provider） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `ListDrimeWorkspaces` | `api.listDrimeWorkspaces` | `components/AddMountDialog.tsx`:292 | 1（accessToken） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `ListProxies` | `api.listProxies` | `components/AddMountDialog.tsx`:126 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListS3Buckets` | `api.listS3Buckets` | `components/AddMountDialog.tsx`:326 | 1（in） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PickFolders` | `api.pickFolders` | `components/AddMountDialog.tsx`:749 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PollCloud189QRCode` | `api.pollCloud189QRCode` | `components/AddMountDialog.tsx`:404 | 1（loginID） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PollOAuthCallback` | `api.pollOAuthCallback` | `components/AddMountDialog.tsx`:989 | 1（state） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `SaveCustomOAuthApp` | `api.saveCustomOAuthApp` | `components/AddMountDialog.tsx`:1066,1220 | 3（provider, clientID, clientSecret） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SubmitCloud189SMSCode` | `api.submitCloud189SMSCode` | `components/AddMountDialog.tsx`:497 | 2（loginID, code） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `TestMountConfig` | `api.testMountConfig` | `components/AddMountDialog.tsx`:835,932 | 1（in） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `UpdateMountCredentials` | `api.updateMountCredentials` | `components/AddMountDialog.tsx`:851 | 2（id, in） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 5 同步任务

调用文件：`pages/SyncJobs.tsx`、`pages/sync-jobs/editor.tsx`、`pages/sync-jobs/utils.ts`（history/plan/run-panel/meta 无 api 直调）。本节方法 16 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ControlSyncJob` | `api.controlSyncJob` | `pages/SyncJobs.tsx`:273 | 2（jobID, action） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteSyncJob` | `api.deleteSyncJob` | `pages/SyncJobs.tsx`:555 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetJobRunDetail` | `api.getJobRunDetail` | `pages/SyncJobs.tsx`:334,358 | 2（jobID, runID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSettings` | `api.getSettings` | `pages/SyncJobs.tsx`:145 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListJobProgress` | `api.listJobProgress` | `pages/SyncJobs.tsx`:405 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListJobRuns` | `api.listJobRuns` | `pages/SyncJobs.tsx`:324 | 1（jobID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListSyncJobs` | `api.listSyncJobs` | `pages/SyncJobs.tsx`:135,384 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PreviewSync` | `api.previewSync` | `pages/sync-jobs/utils.ts`:258 | 1（job） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PushJobToAgent` | `api.pushJobToAgent` | `pages/SyncJobs.tsx`:503,539 | 1（jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ResolveSyncConfirm` | `api.resolveSyncConfirm` | `pages/SyncJobs.tsx`:290 | 2（jobID, choice） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SaveSyncJob` | `api.saveSyncJob` | `pages/SyncJobs.tsx`:498,533；`pages/sync-jobs/editor.tsx`:373,532 | 1（job） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `StartSync` | `api.startSync` | `pages/SyncJobs.tsx`:228；`pages/sync-jobs/editor.tsx`:422 | 3（job, plan, requireDeleteConfirm） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `StartSyncIncremental` | `api.startSyncIncremental` | `pages/SyncJobs.tsx`:254 | 1（job） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `TriggerAgentJob` | `api.triggerAgentJob` | `pages/SyncJobs.tsx`:217；`pages/sync-jobs/editor.tsx`:412 | 1（jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TriggerAgentJobIncremental` | `api.triggerAgentJobIncremental` | `pages/SyncJobs.tsx`:250 | 1（jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ValidateJob` | `api.validateJob` | `pages/sync-jobs/utils.ts`:257 | 1（job） | 只读 | 形状单测＋安全只读探针 |

### 6 Agent

调用文件：`pages/AgentDashboard.tsx`（设置里的 Agent 管理见 7.10）。本节方法 12 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AgentCheckGitHubUpdate` | `api.agentCheckGitHubUpdate` | `pages/AgentDashboard.tsx`:175 | 1（id） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentDashboardCards` | `api.agentDashboardCards` | `pages/AgentDashboard.tsx`:63 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentJobDelete` | `api.agentJobDelete` | `pages/AgentDashboard.tsx`:115 | 2（id, jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobRun` | `api.agentJobRun` | `pages/AgentDashboard.tsx`:113 | 2（id, jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobStop` | `api.agentJobStop` | `pages/AgentDashboard.tsx`:114 | 2（id, jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobs` | `api.agentJobs` | `pages/AgentDashboard.tsx`:85 | 1（id） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentRollback` | `api.agentRollback` | `pages/AgentDashboard.tsx`:209 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentSpeedTest` | `api.agentSpeedTest` | `pages/AgentDashboard.tsx`:131 | 1（id） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `AgentSystem` | `api.agentSystem` | `pages/AgentDashboard.tsx`:78 | 1（id） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentUpdate` | `api.agentUpdate` | `pages/AgentDashboard.tsx`:156 | 3（id, binaryPath, version） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentUpdateFromGitHub` | `api.agentUpdateFromGitHub` | `pages/AgentDashboard.tsx`:190 | 1（id） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PickFiles` | `api.pickFiles` | `pages/AgentDashboard.tsx`:141 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |

### 7.1 设置·通用

调用文件：`pages/Settings.tsx`（`pages/settings/general.tsx` 无 api 直调，状态与处理器在 Settings.tsx）。本节方法 5 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CheckDownloadDir` | `api.checkDownloadDir` | `pages/Settings.tsx`:1109 | 1（path） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetOpenAtLogin` | `api.getOpenAtLogin` | `pages/Settings.tsx`:682 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSettings` | `api.getSettings` | `pages/Settings.tsx`:625 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `SaveSettings` | `api.saveSettings` | `pages/Settings.tsx`:750 | 1（settings） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetOpenAtLogin` | `api.setOpenAtLogin` | `pages/Settings.tsx`:1121 | 1（on） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

### 7.2 设置·搜索

调用文件：`pages/Settings.tsx`（`pages/settings/search.tsx` 无 api 直调）。本节方法 1 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `SetMountSearchLive` | `api.setMountSearchLive` | `pages/Settings.tsx`:806 | 2（mountID, enabled） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 7.3 设置·网络

调用文件：`pages/Settings.tsx`（`pages/settings/network.tsx` 无 api 直调）。本节方法 1 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `GetSystemProxy` | `api.getSystemProxy` | `pages/Settings.tsx`:615 | 0 | 只读 | 形状单测＋安全只读探针 |

### 7.4 设置·代理

调用文件：`pages/Settings.tsx`（`pages/settings/proxy.tsx` 无 api 直调）。本节方法 6 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `DeleteProxy` | `api.deleteProxy` | `pages/Settings.tsx`:1011 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ListProxies` | `api.listProxies` | `pages/Settings.tsx`:383 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `SaveProxy` | `api.saveProxy` | `pages/Settings.tsx`:938,996 | 1（in） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TestProxy` | `api.testProxy` | `pages/Settings.tsx`:851 | 2（url, proxyRef） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `TestProxyAddress` | `api.testProxyAddress` | `pages/Settings.tsx`:912 | 3（url, proxyType, addr） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `UpdateMountProxy` | `api.updateMountProxy` | `pages/Settings.tsx`:1066 | 2（id, proxyRef） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 7.5 设置·网盘

调用文件：`pages/Settings.tsx`（`pages/settings/drives.tsx` 无 api 直调；添加/重授权走 AddMountDialog，见第 4 节）。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ListMounts` | `api.listMounts` | `pages/Settings.tsx`:662 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RemoveMount` | `api.removeMount` | `pages/Settings.tsx`:1130 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TestMount` | `api.testMount` | `pages/Settings.tsx`:162 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountRoot` | `api.updateMountRoot` | `pages/Settings.tsx`:193 | 3（id, bucket, prefix） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 7.6 设置·同步默认

调用文件：`pages/settings/sync.tsx` 无 api 直调；同步默认随 SaveSettings 整包保存（见 7.1），本节无独立方法行。本节方法 0 个。

### 7.7 设置·播放器

调用文件：`pages/Settings.tsx`（`pages/settings/player.tsx` 无 api 直调）。本节方法 1 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `PlayerMpvStatus` | `api.playerMpvStatus` | `pages/Settings.tsx`:237 | 0 | 只读 | 形状单测＋安全只读探针 |

### 7.8 设置·缓存

调用文件：`pages/Settings.tsx`（`pages/settings/cache.tsx` 无 api 直调）。本节方法 2 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ClearPreviewCache` | `api.clearPreviewCache` | `pages/Settings.tsx`:417 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PreviewCacheInfo` | `api.previewCacheInfo` | `pages/Settings.tsx`:405 | 0 | 只读 | 形状单测＋安全只读探针 |

### 7.9 设置·挂载

调用文件：`pages/Settings.tsx`（`pages/settings/mount.tsx` 无 api 直调）。本节方法 12 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ClearFPCache` | `api.clearFPCache` | `pages/Settings.tsx`:560 | 1（mountID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ClearMountCache` | `api.clearMountCache` | `pages/Settings.tsx`:588 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteFPLocalCopies` | `api.deleteFPLocalCopies` | `pages/Settings.tsx`:556 | 1（mountID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `GetFPHelperStatus` | `api.getFPHelperStatus` | `pages/Settings.tsx`:505 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetFPStatus` | `api.getFPStatus` | `pages/Settings.tsx`:500 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountCacheInfo` | `api.getMountCacheInfo` | `pages/Settings.tsx`:576 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountStatus` | `api.getMountStatus` | `pages/Settings.tsx`:448 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ResetFPData` | `api.resetFPData` | `pages/Settings.tsx`:564 | 0 | 写 | 形状单测；用户点验（见阶段 3 节） |
| ☐ | `RevealFPDomainInFinder` | `api.revealFPDomainInFinder` | `pages/Settings.tsx`:554 | 1（mountID） | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `SetFPEnabled` | `api.setFPEnabled` | `pages/Settings.tsx`:536 | 2（mountID, enabled） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SetFPHelperEnabled` | `api.setFPHelperEnabled` | `pages/Settings.tsx`:514 | 1（enabled） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetMountEnabled` | `api.setMountEnabled` | `pages/Settings.tsx`:475 | 2（mountID, enabled） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 7.10 设置·Agent

调用文件：`pages/Settings.tsx`（`pages/settings/agent.tsx` 无 api 直调）。本节方法 7 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ExportAgentBundle` | `api.exportAgentBundle` | `pages/Settings.tsx`:1270 | 2（agentID, passphrase） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ListAgents` | `api.listAgents` | `pages/Settings.tsx`:1173 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RemoveAgent` | `api.removeAgent` | `pages/Settings.tsx`:1285 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveAgent` | `api.saveAgent` | `pages/Settings.tsx`:1223 | 1（ag） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveAgentToken` | `api.saveAgentToken` | `pages/Settings.tsx`:1234 | 2（agentID, token） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetDefaultAgent` | `api.setDefaultAgent` | `pages/Settings.tsx`:1296 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TestAgent` | `api.testAgent` | `pages/Settings.tsx`:1307 | 1（id） | 只读 | 形状单测＋安全只读探针 |

### 7.11 设置·Pro

调用文件：`pages/settings/pro.tsx`（直调 api）。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ActivateLicense` | `api.activateLicense` | `pages/settings/pro.tsx`:109 | 1（ticket） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `DeactivateLicense` | `api.deactivateLicense` | `pages/settings/pro.tsx`:116 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `LicenseStatus` | `api.licenseStatus` | `pages/settings/pro.tsx`:71 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RefreshLicense` | `api.refreshLicense` | `pages/settings/pro.tsx`:120 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

### 7.12 设置·关于

调用文件：`pages/settings/about.tsx`（直调 api）＋ `pages/Settings.tsx` 的 GetVersions。本节方法 2 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CheckDesktopUpdate` | `api.checkDesktopUpdate` | `pages/settings/about.tsx`:27 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetVersions` | `api.getVersions` | `pages/Settings.tsx`:678 | 0 | 只读 | 形状单测＋安全只读探针 |

### 8 分享

调用文件：`pages/Shares.tsx`（文件行内分享/撤销在 FileBrowser/InspectorInfo，见第 2 节）。本节方法 2 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ListShares` | `api.listShares` | `pages/Shares.tsx`:91 | 1（mountID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RevokeShare` | `api.revokeShare` | `pages/Shares.tsx`:124 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

### 9 收藏

调用文件：`pages/Favorites.tsx`（星标切换在 FileBrowser，见第 2 节）。本节方法 3 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CleanupInvalidFavorites` | `api.cleanupInvalidFavorites` | `pages/Favorites.tsx`:81 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ListFavorites` | `api.listFavorites` | `pages/Favorites.tsx`:40 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `Unfavorite` | `api.unfavorite` | `pages/Favorites.tsx`:66 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 10 最近

调用文件：`pages/Recents.tsx`（RecordRecent 在 FileBrowser/App，见第 1、2 节）。本节方法 3 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CleanupInvalidRecents` | `api.cleanupInvalidRecents` | `pages/Recents.tsx`:82 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ListRecents` | `api.listRecents` | `pages/Recents.tsx`:56 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RemoveRecent` | `api.removeRecent` | `pages/Recents.tsx`:41 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 11 回收站

调用文件：`pages/Trash.tsx`。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `DeleteTrashForever` | `api.deleteTrashForever` | `pages/Trash.tsx`:133 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `EmptyTrash` | `api.emptyTrash` | `pages/Trash.tsx`:162 | 1（mountID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ListTrash` | `api.listTrash` | `pages/Trash.tsx`:90 | 1（mountID） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RestoreTrash` | `api.restoreTrash` | `pages/Trash.tsx`:115 | 2（mountID, ref） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

### 12 图床

调用文件：`pages/ImageHost.tsx`（行内图床链接在 InspectorInfo，见第 2 节）。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `DeleteImageHostRecord` | `api.deleteImageHostRecord` | `pages/ImageHost.tsx`:276 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ImageHostUpload` | `api.imageHostUpload` | `pages/ImageHost.tsx`:235 | 5（mountID, folderRef, name, dataBase64, expireDays） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ListImageHostRecords` | `api.listImageHostRecords` | `pages/ImageHost.tsx`:199 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RevokeImageHostRecord` | `api.revokeImageHostRecord` | `pages/ImageHost.tsx`:273 | 1（id） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

### 13 预览

调用文件：`components/PreviewOverlay.tsx`、`components/PreviewPane.tsx`、`components/previewShared.ts`（PreviewViewers.tsx 无 api 直调）。本节方法 9 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `BatchDownload` | `api.batchDownload` | `components/PreviewOverlay.tsx`:228 | 3（mountID, refs, destDir） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetSettings` | `api.getSettings` | `components/PreviewOverlay.tsx`:222 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `OpenWithSystemApp` | `api.openWithSystemApp` | `components/PreviewOverlay.tsx`:242；`components/PreviewPane.tsx`:85 | 2（mountID, ref） | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PlayerPlay` | `api.playerPlay` | `components/PreviewOverlay.tsx`:262 | 4（mountID, ref, dirRef, resume） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayAudio` | `api.playerPlayAudio` | `components/PreviewOverlay.tsx`:288；`components/PreviewPane.tsx`:117 | 4（mountID, ref, dirRef, resume） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PreviewText` | `api.previewText` | `components/previewShared.ts`:154 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PreviewURL` | `api.previewURL` | `components/previewShared.ts`:165 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `RecordRecent` | `api.recordRecent` | `components/PreviewOverlay.tsx`:128,245 | 6（mountID, ref, name, kind, size, isDir） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RevealInFinder` | `api.revealInFinder` | `components/PreviewOverlay.tsx`:209；`components/PreviewPane.tsx`:99 | 2（mountID, ref） | 特殊通道 | 形状单测＋需用户点验（原生通道） |

### 14 播放器与音乐

调用文件：`components/MusicBar.tsx`、`components/NowPlayingPage.tsx`、`components/musicShared.tsx`、`components/PlayerStarting.tsx`。本节方法 23 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AudioCover` | `api.audioCover` | `components/musicShared.tsx`:193 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `Favorite` | `api.favorite` | `components/NowPlayingPage.tsx`:287 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `IsFavorite` | `api.isFavorite` | `components/NowPlayingPage.tsx`:216 | 2（mountID, ref） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerClearPlaylist` | `api.playerClearPlaylist` | `components/NowPlayingPage.tsx`:572 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerLyrics` | `api.playerLyrics` | `components/NowPlayingPage.tsx`:239 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PlayerMoveInPlaylist` | `api.playerMoveInPlaylist` | `components/NowPlayingPage.tsx`:619 | 2（from, to） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerNext` | `api.playerNext` | `components/MusicBar.tsx`:106；`components/NowPlayingPage.tsx`:406,510 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPause` | `api.playerPause` | `components/MusicBar.tsx`:62；`components/NowPlayingPage.tsx`:263 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayIndex` | `api.playerPlayIndex` | `components/NowPlayingPage.tsx`:593 | 1（n） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPrev` | `api.playerPrev` | `components/MusicBar.tsx`:94；`components/NowPlayingPage.tsx`:405,498 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerRemoveFromPlaylist` | `api.playerRemoveFromPlaylist` | `components/NowPlayingPage.tsx`:644 | 1（n） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerResume` | `api.playerResume` | `components/MusicBar.tsx`:62；`components/NowPlayingPage.tsx`:263 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSeek` | `api.playerSeek` | `components/MusicBar.tsx`:66；`components/NowPlayingPage.tsx`:281 | 1（seconds） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetAudioDevice` | `api.playerSetAudioDevice` | `components/NowPlayingPage.tsx`:300 | 1（id） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetLoop` | `api.playerSetLoop` | `components/NowPlayingPage.tsx`:267 | 1（mode） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetMuted` | `api.playerSetMuted` | `components/MusicBar.tsx`:72,132；`components/NowPlayingPage.tsx`:276 | 1（b） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetVolume` | `api.playerSetVolume` | `components/MusicBar.tsx`:69；`components/NowPlayingPage.tsx`:273 | 1（v） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerShuffle` | `api.playerShuffle` | `components/NowPlayingPage.tsx`:270 | 1（on） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerState` | `api.playerState` | `components/PlayerStarting.tsx`:40 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerVisualizerStart` | `api.playerVisualizerStart` | `components/NowPlayingPage.tsx`:132 | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerVisualizerState` | `api.playerVisualizerState` | `components/NowPlayingPage.tsx`:142 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerVisualizerStop` | `api.playerVisualizerStop` | `components/NowPlayingPage.tsx`:138,158 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Unfavorite` | `api.unfavorite` | `components/NowPlayingPage.tsx`:287 | 2（mountID, ref） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 15 保险库与 GPG

调用文件：`components/VaultSection.tsx`、`components/VaultDialogs.tsx`、`components/GPGSettingsSection.tsx`、`components/GPGDecryptDialog.tsx`（设置·GPG 私钥即 GPGSettingsSection）。本节方法 21 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `AddExistingVault` | `api.addExistingVault` | `components/VaultDialogs.tsx`:547 | 1（in） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ChangeVaultPassphrase` | `api.changeVaultPassphrase` | `components/VaultDialogs.tsx`:663 | 3（id, oldPass, newPass） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CreateVault` | `api.createVault` | `components/VaultDialogs.tsx`:205 | 1（in） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DecryptDownload` | `api.decryptDownload` | `components/GPGDecryptDialog.tsx`:256 | 3（mountID, items, destDir） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DecryptLocalFile` | `api.decryptLocalFile` | `components/GPGDecryptDialog.tsx`:280 | 5（path, destDir, keyID, passphrase, rememberMinutes） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteGPGKey` | `api.deleteGPGKey` | `components/GPGSettingsSection.tsx`:157 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetSettings` | `api.getSettings` | `components/GPGDecryptDialog.tsx`:138 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ImportGPGKeyFile` | `api.importGPGKeyFile` | `components/GPGDecryptDialog.tsx`:192；`components/GPGSettingsSection.tsx`:101 | 1（path） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ImportGPGKeyText` | `api.importGPGKeyText` | `components/GPGDecryptDialog.tsx`:202；`components/GPGSettingsSection.tsx`:112 | 1（text） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `InspectGPG` | `api.inspectGPG` | `components/GPGDecryptDialog.tsx`:107 | 2（mountID, ref） | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `ListGPGKeys` | `api.listGPGKeys` | `components/GPGDecryptDialog.tsx`:99；`components/GPGSettingsSection.tsx`:56 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `LockGPGKey` | `api.lockGPGKey` | `components/GPGSettingsSection.tsx`:302 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `LockVault` | `api.lockVault` | `components/VaultSection.tsx`:99 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PickFiles` | `api.pickFiles` | `components/GPGDecryptDialog.tsx`:184；`components/GPGSettingsSection.tsx`:92,193 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PickFolders` | `api.pickFolders` | `components/GPGDecryptDialog.tsx`:151 | 0 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `RegenerateVaultRecoveryCode` | `api.regenerateVaultRecoveryCode` | `components/VaultDialogs.tsx`:776 | 2（id, passphrase） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RemoveVault` | `api.removeVault` | `components/VaultDialogs.tsx`:873 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RenameGPGKey` | `api.renameGPGKey` | `components/GPGSettingsSection.tsx`:142 | 2（id, label） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetDefaultGPGKey` | `api.setDefaultGPGKey` | `components/GPGSettingsSection.tsx`:329 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UnlockGPGKey` | `api.unlockGPGKey` | `components/GPGSettingsSection.tsx`:177 | 3（id, passphrase, rememberMinutes） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UnlockVault` | `api.unlockVault` | `components/VaultDialogs.tsx`:419 | 3（id, secret, useRecovery） | 写 | 形状单测＋写契约成功（隔离环境真跑） |

### 16 传输队列

调用文件：`components/TransferDock.tsx`（Transfers 轮询在 App，见第 1 节）。本节方法 4 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CancelTransfer` | `api.cancelTransfer` | `components/TransferDock.tsx`:81 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RetryFailedTransfers` | `api.retryFailedTransfers` | `components/TransferDock.tsx`:95 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RetryTransfer` | `api.retryTransfer` | `components/TransferDock.tsx`:64 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TransferStats` | `api.transferStats` | `components/TransferDock.tsx`:123 | 0 | 只读 | 形状单测＋安全只读探针 |

### 17 移动端 MobileHome

调用文件：`mobile/MobileHome.tsx`。本节方法 9 个。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `ClearPreviewCache` | `api.clearPreviewCache` | `mobile/MobileHome.tsx`:541 | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetSettings` | `api.getSettings` | `mobile/MobileHome.tsx`:512 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListMounts` | `api.listMounts` | `mobile/MobileHome.tsx`:688 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListSyncJobs` | `api.listSyncJobs` | `mobile/MobileHome.tsx`:354 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountQuotas` | `api.mountQuotas` | `mobile/MobileHome.tsx`:696 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PreviewCacheInfo` | `api.previewCacheInfo` | `mobile/MobileHome.tsx`:512,544 | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `RetryTransfer` | `api.retryTransfer` | `mobile/MobileHome.tsx`:431 | 1（id） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveSettings` | `api.saveSettings` | `mobile/MobileHome.tsx`:530 | 1（settings） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Transfers` | `api.transfers` | `mobile/MobileHome.tsx`:417 | 0 | 只读 | 形状单测＋安全只读探针 |

### 未被前端调用（只做形状单测）

共 7 个：前端无调用点，Swift 壳阶段 1 只需反射形状单测枚举到，逐页点验无入口。

| ☐ | DesktopService 方法 | api 封装 | 调用文件:行 | 参数个数（名） | 分类 | 验证方式 |
|---|---|---|---|---|---|---|
| ☐ | `CancelMount` | —（无 api 封装） | — | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CleanupIncompleteUploads` | —（无 api 封装） | — | 2（mountID, olderThanDays） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `DeletePolicyForJob` | `api.deletePolicyForJob` | — | 1（job） | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ExportAgentTaskBundle` | `api.exportAgentTaskBundle` | — | 3（agentID, jobID, passphrase） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PushTaskBundleToAgent` | `api.pushTaskBundleToAgent` | — | 1（jobID） | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RetryMount` | `api.retryMount` | — | 1（mountID） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RunSync` | `api.runSync` | — | 2（job, plan） | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |

## 特殊通道单列

这些不只是 RPC 形状问题，Swift 壳（WKWebView＋Go 核心）与 mygo 的差异最容易在这里暴露，逐项人工点验：

### 原生文件/文件夹选择器

- ☐ `PickFiles`（`api.pickFiles`，0 参，特殊通道）：调用点 `components/FileBrowser.tsx`:1453；`components/GPGDecryptDialog.tsx`:184；`components/GPGSettingsSection.tsx`:92,193；`pages/AgentDashboard.tsx`:141。点验：原生面板能弹、取消返回空数组不报错、多选路径为绝对路径、选完走 UploadTargetDialog 上传流；GPG 导入/解密与 Agent 更新选文件、双栏与添加本地盘选文件夹各走一遍。核心侧 hook 是否已接（无 hook 时的错误文案）也要确认。
- ☐ `PickFolders`（`api.pickFolders`，0 参，特殊通道）：调用点 `components/AddMountDialog.tsx`:749；`components/DualPane.tsx`:320；`components/FileBrowser.tsx`:1474；`components/GPGDecryptDialog.tsx`:151。点验：原生面板能弹、取消返回空数组不报错、多选路径为绝对路径、选完走 UploadTargetDialog 上传流；GPG 导入/解密与 Agent 更新选文件、双栏与添加本地盘选文件夹各走一遍。核心侧 hook 是否已接（无 hook 时的错误文案）也要确认。

### 开机启动

- ☐ `GetOpenAtLogin`（`api.getOpenAtLogin`，0 参，只读）：调用点 `pages/Settings.tsx`:682。mygo 版靠 mygo 运行时实现，Swift 壳需 SMAppService/LaunchAgent 等价实现；点验：设置·通用开关读值、拨动后系统登录项真实增减、非打包运行时的错误文案不误报。Get 可作安全只读探针，Set 不自动跑。
- ☐ `SetOpenAtLogin`（`api.setOpenAtLogin`，1 参，写）：调用点 `pages/Settings.tsx`:1121。mygo 版靠 mygo 运行时实现，Swift 壳需 SMAppService/LaunchAgent 等价实现；点验：设置·通用开关读值、拨动后系统登录项真实增减、非打包运行时的错误文案不误报。Get 可作安全只读探针，Set 不自动跑。

### 退出握手与挂载脏数据

- ☐ `GetMountExitState`（`api.getMountExitState`，0 参，只读）：调用点 `App.tsx`:279,334。只读，可安全探针；点验退出对话框计数与真实脏文件一致。
- ☐ `FlushMountDirty`（`api.flushMountDirty`，0 参，写）：调用点 `App.tsx`:330。写（30 秒限时上传脏文件），不自动跑；点验「不退出继续等待」路径。
- ☐ `ConfirmExit`（`api.confirmExit`，1 参，特殊通道）：调用点 `App.tsx`:309。特殊通道；点验 quit=true/false 两条路、关窗隐藏不退与托盘退出不绕过握手。
- ☐ 退出请求事件本身（mygo 事件 `zydrive:exit-request`，App.tsx 监听）：Swift 壳关窗/托盘退出须经 SSE 桥发出同名事件，前端 ExitDialog 才能弹出。

### 上传与下载

- ☐ `UploadFiles`（`api.uploadFiles`，3 参，写）：调用点 `components/FileBrowser.tsx`:1390。
- ☐ `BatchDownload`（`api.batchDownload`，3 参，写）：调用点 `components/FileBrowser.tsx`:579；`components/PreviewOverlay.tsx`:228。
- ☐ `BatchCopy`（`api.batchCopy`，4 参，写）：调用点 `components/FileBrowser.tsx`:605。
- ☐ `MoveNodes`（`api.moveNodes`，4 参，写）：调用点 `components/FileBrowser.tsx`:892。
- ☐ `DecryptDownload`（`api.decryptDownload`，3 参，写）：调用点 `components/GPGDecryptDialog.tsx`:256。
- ☐ `ImageHostUpload`（`api.imageHostUpload`，5 参，写）：调用点 `pages/ImageHost.tsx`:235。
- ☐ `AgentUpdate`（`api.agentUpdate`，3 参，写）：调用点 `pages/AgentDashboard.tsx`:156。
- ☐ `CancelTransfer`（`api.cancelTransfer`，1 参，写）：调用点 `components/TransferDock.tsx`:81。
- ☐ `RetryTransfer`（`api.retryTransfer`，1 参，写）：调用点 `components/TransferDock.tsx`:64；`mobile/MobileHome.tsx`:431。
- ☐ `RetryFailedTransfers`（`api.retryFailedTransfers`，0 参，写）：调用点 `components/TransferDock.tsx`:95。
- ☐ `Transfers`（`api.transfers`，0 参，只读）：调用点 `App.tsx`:434；`components/FileBrowser.tsx`:939,1409；`mobile/MobileHome.tsx`:417。
- ☐ 拖拽上传：WKWebView 原生拖放给的是文件路径（壳 `draggingPasteboard`），与 PickFiles 选中路径走同一 UploadTargetDialog 流；点验拖文件/文件夹到文件浏览、坐标与落点目录正确。
- ☐ 大文件/多文件时 RPC 只传路径不传字节（`ImageHostUpload` 例外：base64 字节经 RPC，注意大图 JSON 体积与超时）。

### 预览

- ☐ `PreviewURL`（`api.previewURL`，2 参，只读）：调用点 `components/previewShared.ts`:165。
- ☐ `PreviewText`（`api.previewText`，2 参，只读）：调用点 `components/previewShared.ts`:154。
- ☐ `AudioCover`（`api.audioCover`，2 参，只读）：调用点 `components/musicShared.tsx`:193。
- ☐ `OpenWithSystemApp`（`api.openWithSystemApp`，2 参，特殊通道）：调用点 `components/FileBrowser.tsx`:790；`components/PreviewOverlay.tsx`:242；`components/PreviewPane.tsx`:85。
- ☐ `RevealInFinder`（`api.revealInFinder`，2 参，特殊通道）：调用点 `components/FileBrowser.tsx`:778；`components/PreviewOverlay.tsx`:209；`components/PreviewPane.tsx`:99。
- ☐ `PresignedURL`（`api.presignedUrl`，2 参，只读）：调用点 `components/InspectorInfo.tsx`:328。
- ☐ `zydrive-preview://` scheme：壳须把该 scheme 转发核心预览代理（token URL 10 分钟有效），图片/视频/音频/PDF 在 WKWebView 内能播能拖进度（Range 请求）；direct URL 跨域与过期重取。
- ☐ Quick Look/系统打开与 Finder 定位在壳进程权限下可用，缓存副本路径返回正确。

### 剪贴板

- 无 DesktopService 剪贴板方法：前端全部走 Web API `navigator.clipboard.writeText` 与粘贴事件，Swift 壳要保证 WKWebView 里可用（安全上下文/权限），逐处点验：
  - ☐ 复制：`components/InspectorInfo.tsx`:253、`components/InspectorInfo.tsx`:318、`components/InspectorInfo.tsx`:331、`components/PreviewOverlay.tsx`:307、`components/VaultDialogs.tsx`:71、`components/file-browser/dialogs.tsx`:291、`pages/ImageHost.tsx`:258、`pages/ImageHost.tsx`:291、`pages/Settings.tsx`:250、`pages/Shares.tsx`:113（分享链、图床链、预签名链、恢复码、brew 命令等复制后能粘到外部应用）。
  - ☐ 粘贴：图床页 Ctrl+V 粘贴剪贴板图片上传（`pages/ImageHost.tsx` paste 事件读 `clipboardData.files`）；文本输入框粘贴不被拦截。

## 附录 A：205 方法全量索引

| ☐ | DesktopService 方法 | api 封装 | 前端调用点数 | 分类 | 验证方式 |
|---|---|---|---|---|---|
| ☐ | `ActivateLicense` | `api.activateLicense` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `AddCloud189FamilyMount` | `api.addCloud189FamilyMount` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `AddExistingVault` | `api.addExistingVault` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AddMount` | `api.addMount` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentCheckGitHubUpdate` | `api.agentCheckGitHubUpdate` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentDashboardCards` | `api.agentDashboardCards` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentJobDelete` | `api.agentJobDelete` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobRun` | `api.agentJobRun` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobStop` | `api.agentJobStop` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentJobs` | `api.agentJobs` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentRollback` | `api.agentRollback` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentSpeedTest` | `api.agentSpeedTest` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `AgentStatus` | `api.agentStatus` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentSystem` | `api.agentSystem` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `AgentUpdate` | `api.agentUpdate` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `AgentUpdateFromGitHub` | `api.agentUpdateFromGitHub` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `AudioCover` | `api.audioCover` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `BatchCopy` | `api.batchCopy` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `BatchDownload` | `api.batchDownload` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `BeginCloud189PasswordLogin` | `api.beginCloud189PasswordLogin` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `BeginCloud189QRCode` | `api.beginCloud189QRCode` | 1 | 写 | 形状单测；用户点验（见阶段 3 节） |
| ☐ | `BeginOAuth` | `api.beginOAuth` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Browse` | `api.browse` | 5 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `BrowseCached` | `api.browseCached` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `BuiltinOAuthClientID` | `api.builtinOAuthClientID` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `CancelCloud189QRCode` | `api.cancelCloud189QRCode` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CancelMount` | — | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CancelOAuth` | `api.cancelOAuth` | 3 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CancelTransfer` | `api.cancelTransfer` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ChangeVaultPassphrase` | `api.changeVaultPassphrase` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CheckDesktopUpdate` | `api.checkDesktopUpdate` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `CheckDownloadDir` | `api.checkDownloadDir` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `CleanupIncompleteUploads` | — | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `CleanupInvalidFavorites` | `api.cleanupInvalidFavorites` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CleanupInvalidRecents` | `api.cleanupInvalidRecents` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ClearFPCache` | `api.clearFPCache` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ClearMountCache` | `api.clearMountCache` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ClearPreviewCache` | `api.clearPreviewCache` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ConfirmExit` | `api.confirmExit` | 1 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `ControlSyncJob` | `api.controlSyncJob` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `CreateVault` | `api.createVault` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeactivateLicense` | `api.deactivateLicense` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `DecryptDownload` | `api.decryptDownload` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DecryptLocalFile` | `api.decryptLocalFile` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteCustomOAuthApp` | `api.deleteCustomOAuthApp` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteFPLocalCopies` | `api.deleteFPLocalCopies` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `DeleteGPGKey` | `api.deleteGPGKey` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteImageHostRecord` | `api.deleteImageHostRecord` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteNodes` | `api.deleteNodes` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeletePolicyForJob` | `api.deletePolicyForJob` | 0 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `DeleteProxy` | `api.deleteProxy` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteSyncJob` | `api.deleteSyncJob` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `DeleteTrashForever` | `api.deleteTrashForever` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `EmptyTrash` | `api.emptyTrash` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ExchangeOAuthCode` | `api.exchangeOAuthCode` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ExportAgentBundle` | `api.exportAgentBundle` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ExportAgentTaskBundle` | `api.exportAgentTaskBundle` | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Favorite` | `api.favorite` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `FlushMountDirty` | `api.flushMountDirty` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `GetBrowseState` | `api.getBrowseState` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetCustomOAuthApp` | `api.getCustomOAuthApp` | 2 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `GetFPHelperStatus` | `api.getFPHelperStatus` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetFPStatus` | `api.getFPStatus` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetJobRunDetail` | `api.getJobRunDetail` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetLastActiveMount` | `api.getLastActiveMount` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountCacheInfo` | `api.getMountCacheInfo` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountExitState` | `api.getMountExitState` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetMountStatus` | `api.getMountStatus` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetOpenAtLogin` | `api.getOpenAtLogin` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSettings` | `api.getSettings` | 7 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetSystemProxy` | `api.getSystemProxy` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `GetVersions` | `api.getVersions` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ImageHostLink` | `api.imageHostLink` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ImageHostUpload` | `api.imageHostUpload` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ImportGPGKeyFile` | `api.importGPGKeyFile` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ImportGPGKeyText` | `api.importGPGKeyText` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `InspectGPG` | `api.inspectGPG` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `IsFavorite` | `api.isFavorite` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `LicenseStatus` | `api.licenseStatus` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListAgents` | `api.listAgents` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListCloud189Families` | `api.listCloud189Families` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListDrimeWorkspaces` | `api.listDrimeWorkspaces` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `ListFavorites` | `api.listFavorites` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListGPGKeys` | `api.listGPGKeys` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListImageHostRecords` | `api.listImageHostRecords` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListJobProgress` | `api.listJobProgress` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListJobRuns` | `api.listJobRuns` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListMounts` | `api.listMounts` | 3 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListProxies` | `api.listProxies` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListRecents` | `api.listRecents` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListS3Buckets` | `api.listS3Buckets` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `ListShares` | `api.listShares` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListSyncJobs` | `api.listSyncJobs` | 4 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListTrash` | `api.listTrash` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListVaults` | `api.listVaults` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `ListVersions` | `api.listVersions` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `LockGPGKey` | `api.lockGPGKey` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `LockVault` | `api.lockVault` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Mkdir` | `api.mkdir` | 3 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `MountQuotas` | `api.mountQuotas` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountSummaries` | `api.mountSummaries` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MountsLoading` | `api.mountsLoading` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `MoveMount` | `api.moveMount` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `MoveNodes` | `api.moveNodes` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `OpenWithSystemApp` | `api.openWithSystemApp` | 3 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PickFiles` | `api.pickFiles` | 5 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PickFolders` | `api.pickFolders` | 4 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PlayerBringToFront` | `api.playerBringToFront` | 1 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `PlayerClearPlaylist` | `api.playerClearPlaylist` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerLyrics` | `api.playerLyrics` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PlayerMoveInPlaylist` | `api.playerMoveInPlaylist` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerMpvStatus` | `api.playerMpvStatus` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerNext` | `api.playerNext` | 3 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPause` | `api.playerPause` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlay` | `api.playerPlay` | 3 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayAt` | `api.playerPlayAt` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayAudio` | `api.playerPlayAudio` | 4 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPlayIndex` | `api.playerPlayIndex` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerPrev` | `api.playerPrev` | 3 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerRemoveFromPlaylist` | `api.playerRemoveFromPlaylist` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerResume` | `api.playerResume` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerResumeInfo` | `api.playerResumeInfo` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerSeek` | `api.playerSeek` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetAudioDevice` | `api.playerSetAudioDevice` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetLoop` | `api.playerSetLoop` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetMuted` | `api.playerSetMuted` | 3 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerSetVolume` | `api.playerSetVolume` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerShuffle` | `api.playerShuffle` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerState` | `api.playerState` | 2 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerStop` | `api.playerStop` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerVisualizerStart` | `api.playerVisualizerStart` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `PlayerVisualizerState` | `api.playerVisualizerState` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PlayerVisualizerStop` | `api.playerVisualizerStop` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PlayerWatchList` | `api.playerWatchList` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PollCloud189QRCode` | `api.pollCloud189QRCode` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PollOAuthCallback` | `api.pollOAuthCallback` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PresignedURL` | `api.presignedUrl` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PreviewCacheInfo` | `api.previewCacheInfo` | 3 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `PreviewSync` | `api.previewSync` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PreviewText` | `api.previewText` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PreviewURL` | `api.previewURL` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `PushJobToAgent` | `api.pushJobToAgent` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `PushTaskBundleToAgent` | `api.pushTaskBundleToAgent` | 0 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RecordRecent` | `api.recordRecent` | 3 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RefreshLicense` | `api.refreshLicense` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RegenerateVaultRecoveryCode` | `api.regenerateVaultRecoveryCode` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RemoveAgent` | `api.removeAgent` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RemoveMount` | `api.removeMount` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RemoveRecent` | `api.removeRecent` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RemoveVault` | `api.removeVault` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RenameGPGKey` | `api.renameGPGKey` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RenameNode` | `api.renameNode` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ResetFPData` | `api.resetFPData` | 1 | 写 | 形状单测；用户点验（见阶段 3 节） |
| ☐ | `ResolveSyncConfirm` | `api.resolveSyncConfirm` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RestoreTrash` | `api.restoreTrash` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RestoreVersion` | `api.restoreVersion` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RetryFailedTransfers` | `api.retryFailedTransfers` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RetryMount` | `api.retryMount` | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RetryTransfer` | `api.retryTransfer` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `RevealFPDomainInFinder` | `api.revealFPDomainInFinder` | 1 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `RevealInFinder` | `api.revealInFinder` | 3 | 特殊通道 | 形状单测＋需用户点验（原生通道） |
| ☐ | `RevokeImageHostRecord` | `api.revokeImageHostRecord` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RevokeShare` | `api.revokeShare` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `RunSync` | `api.runSync` | 0 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SaveAgent` | `api.saveAgent` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveAgentToken` | `api.saveAgentToken` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveCustomOAuthApp` | `api.saveCustomOAuthApp` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveProxy` | `api.saveProxy` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveSettings` | `api.saveSettings` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SaveSyncJob` | `api.saveSyncJob` | 4 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Search` | `api.search` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `SearchAll` | `api.searchAll` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `SetBrowseState` | `api.setBrowseState` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetDefaultAgent` | `api.setDefaultAgent` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetDefaultGPGKey` | `api.setDefaultGPGKey` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetFPEnabled` | `api.setFPEnabled` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SetFPHelperEnabled` | `api.setFPHelperEnabled` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetLastActiveMount` | `api.setLastActiveMount` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetMountEnabled` | `api.setMountEnabled` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetMountSearchLive` | `api.setMountSearchLive` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `SetOpenAtLogin` | `api.setOpenAtLogin` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `ShareLink` | `api.shareLink` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `StartSync` | `api.startSync` | 2 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `StartSyncIncremental` | `api.startSyncIncremental` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `SubmitCloud189SMSCode` | `api.submitCloud189SMSCode` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `TestAgent` | `api.testAgent` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `TestMount` | `api.testMount` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TestMountConfig` | `api.testMountConfig` | 2 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `TestProxy` | `api.testProxy` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `TestProxyAddress` | `api.testProxyAddress` | 1 | 只读 | 形状单测＋需用户点验（只读但联网/铸链/读内容/含 secret，不自动探针） |
| ☐ | `TransferCloud189FamilyToPersonal` | `api.transferCloud189FamilyToPersonal` | 1 | 写 | 形状单测＋写契约错误形状；成功路径用户点验（见阶段 3 节） |
| ☐ | `TransferStats` | `api.transferStats` | 1 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `Transfers` | `api.transfers` | 4 | 只读 | 形状单测＋安全只读探针 |
| ☐ | `TriggerAgentJob` | `api.triggerAgentJob` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `TriggerAgentJobIncremental` | `api.triggerAgentJobIncremental` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `Unfavorite` | `api.unfavorite` | 3 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UnlockGPGKey` | `api.unlockGPGKey` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UnlockVault` | `api.unlockVault` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountCredentials` | `api.updateMountCredentials` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountGroup` | `api.updateMountGroup` | 2 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountMeta` | `api.updateMountMeta` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountProxy` | `api.updateMountProxy` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UpdateMountRoot` | `api.updateMountRoot` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `UploadFiles` | `api.uploadFiles` | 1 | 写 | 形状单测＋写契约成功（隔离环境真跑） |
| ☐ | `ValidateJob` | `api.validateJob` | 1 | 只读 | 形状单测＋安全只读探针 |

## 附录 B：api 封装映射（api.xxx -> DesktopService.Yyy）

`api.health` 例外：HTTP `GET /api/health`，不经 DesktopService。其余每键恰好映射一个方法：

- `api.activateLicense` -> `DesktopService.ActivateLicense`（client.ts:572）
- `api.addCloud189FamilyMount` -> `DesktopService.AddCloud189FamilyMount`（client.ts:386）
- `api.addExistingVault` -> `DesktopService.AddExistingVault`（client.ts:613）
- `api.addMount` -> `DesktopService.AddMount`（client.ts:365）
- `api.agentCheckGitHubUpdate` -> `DesktopService.AgentCheckGitHubUpdate`（client.ts:355）
- `api.agentDashboardCards` -> `DesktopService.AgentDashboardCards`（client.ts:345）
- `api.agentJobDelete` -> `DesktopService.AgentJobDelete`（client.ts:350）
- `api.agentJobRun` -> `DesktopService.AgentJobRun`（client.ts:348）
- `api.agentJobStop` -> `DesktopService.AgentJobStop`（client.ts:349）
- `api.agentJobs` -> `DesktopService.AgentJobs`（client.ts:347）
- `api.agentRollback` -> `DesktopService.AgentRollback`（client.ts:354）
- `api.agentSpeedTest` -> `DesktopService.AgentSpeedTest`（client.ts:351）
- `api.agentStatus` -> `DesktopService.AgentStatus`（client.ts:335）
- `api.agentSystem` -> `DesktopService.AgentSystem`（client.ts:346）
- `api.agentUpdate` -> `DesktopService.AgentUpdate`（client.ts:352）
- `api.agentUpdateFromGitHub` -> `DesktopService.AgentUpdateFromGitHub`（client.ts:357）
- `api.audioCover` -> `DesktopService.AudioCover`（client.ts:534）
- `api.batchCopy` -> `DesktopService.BatchCopy`（client.ts:412）
- `api.batchDownload` -> `DesktopService.BatchDownload`（client.ts:411）
- `api.beginCloud189PasswordLogin` -> `DesktopService.BeginCloud189PasswordLogin`（client.ts:379）
- `api.beginCloud189QRCode` -> `DesktopService.BeginCloud189QRCode`（client.ts:376）
- `api.beginOAuth` -> `DesktopService.BeginOAuth`（client.ts:369）
- `api.browse` -> `DesktopService.Browse`（client.ts:246）
- `api.browseCached` -> `DesktopService.BrowseCached`（client.ts:260）
- `api.builtinOAuthClientID` -> `DesktopService.BuiltinOAuthClientID`（client.ts:390）
- `api.cancelCloud189QRCode` -> `DesktopService.CancelCloud189QRCode`（client.ts:378）
- `api.cancelOAuth` -> `DesktopService.CancelOAuth`（client.ts:371）
- `api.cancelTransfer` -> `DesktopService.CancelTransfer`（client.ts:453）
- `api.changeVaultPassphrase` -> `DesktopService.ChangeVaultPassphrase`（client.ts:622）
- `api.checkDesktopUpdate` -> `DesktopService.CheckDesktopUpdate`（client.ts:359）
- `api.checkDownloadDir` -> `DesktopService.CheckDownloadDir`（client.ts:499）
- `api.cleanupInvalidFavorites` -> `DesktopService.CleanupInvalidFavorites`（client.ts:322）
- `api.cleanupInvalidRecents` -> `DesktopService.CleanupInvalidRecents`（client.ts:330）
- `api.clearFPCache` -> `DesktopService.ClearFPCache`（client.ts:564）
- `api.clearMountCache` -> `DesktopService.ClearMountCache`（client.ts:576）
- `api.clearPreviewCache` -> `DesktopService.ClearPreviewCache`（client.ts:483）
- `api.confirmExit` -> `DesktopService.ConfirmExit`（client.ts:579）
- `api.controlSyncJob` -> `DesktopService.ControlSyncJob`（client.ts:283）
- `api.createVault` -> `DesktopService.CreateVault`（client.ts:609）
- `api.deactivateLicense` -> `DesktopService.DeactivateLicense`（client.ts:573）
- `api.decryptDownload` -> `DesktopService.DecryptDownload`（client.ts:601）
- `api.decryptLocalFile` -> `DesktopService.DecryptLocalFile`（client.ts:603）
- `api.deleteCustomOAuthApp` -> `DesktopService.DeleteCustomOAuthApp`（client.ts:398）
- `api.deleteFPLocalCopies` -> `DesktopService.DeleteFPLocalCopies`（client.ts:567）
- `api.deleteGPGKey` -> `DesktopService.DeleteGPGKey`（client.ts:592）
- `api.deleteImageHostRecord` -> `DesktopService.DeleteImageHostRecord`（client.ts:443）
- `api.deleteNodes` -> `DesktopService.DeleteNodes`（client.ts:418）
- `api.deletePolicyForJob` -> `DesktopService.DeletePolicyForJob`（client.ts:287）
- `api.deleteProxy` -> `DesktopService.DeleteProxy`（client.ts:497）
- `api.deleteSyncJob` -> `DesktopService.DeleteSyncJob`（client.ts:339）
- `api.deleteTrashForever` -> `DesktopService.DeleteTrashForever`（client.ts:312）
- `api.emptyTrash` -> `DesktopService.EmptyTrash`（client.ts:315）
- `api.exchangeOAuthCode` -> `DesktopService.ExchangeOAuthCode`（client.ts:402）
- `api.exportAgentBundle` -> `DesktopService.ExportAgentBundle`（client.ts:470）
- `api.exportAgentTaskBundle` -> `DesktopService.ExportAgentTaskBundle`（client.ts:471）
- `api.favorite` -> `DesktopService.Favorite`（client.ts:318）
- `api.flushMountDirty` -> `DesktopService.FlushMountDirty`（client.ts:578）
- `api.getBrowseState` -> `DesktopService.GetBrowseState`（client.ts:252）
- `api.getCustomOAuthApp` -> `DesktopService.GetCustomOAuthApp`（client.ts:395）
- `api.getFPHelperStatus` -> `DesktopService.GetFPHelperStatus`（client.ts:562）
- `api.getFPStatus` -> `DesktopService.GetFPStatus`（client.ts:560）
- `api.getJobRunDetail` -> `DesktopService.GetJobRunDetail`（client.ts:465）
- `api.getLastActiveMount` -> `DesktopService.GetLastActiveMount`（client.ts:254）
- `api.getMountCacheInfo` -> `DesktopService.GetMountCacheInfo`（client.ts:575）
- `api.getMountExitState` -> `DesktopService.GetMountExitState`（client.ts:577）
- `api.getMountStatus` -> `DesktopService.GetMountStatus`（client.ts:557）
- `api.getOpenAtLogin` -> `DesktopService.GetOpenAtLogin`（client.ts:500）
- `api.getSettings` -> `DesktopService.GetSettings`（client.ts:404）
- `api.getSystemProxy` -> `DesktopService.GetSystemProxy`（client.ts:488）
- `api.getVersions` -> `DesktopService.GetVersions`（client.ts:502）
- `api.imageHostLink` -> `DesktopService.ImageHostLink`（client.ts:435）
- `api.imageHostUpload` -> `DesktopService.ImageHostUpload`（client.ts:438）
- `api.importGPGKeyFile` -> `DesktopService.ImportGPGKeyFile`（client.ts:584）
- `api.importGPGKeyText` -> `DesktopService.ImportGPGKeyText`（client.ts:588）
- `api.inspectGPG` -> `DesktopService.InspectGPG`（client.ts:599）
- `api.isFavorite` -> `DesktopService.IsFavorite`（client.ts:320）
- `api.licenseStatus` -> `DesktopService.LicenseStatus`（client.ts:571）
- `api.listAgents` -> `DesktopService.ListAgents`（client.ts:334）
- `api.listCloud189Families` -> `DesktopService.ListCloud189Families`（client.ts:385）
- `api.listDrimeWorkspaces` -> `DesktopService.ListDrimeWorkspaces`（client.ts:409）
- `api.listFavorites` -> `DesktopService.ListFavorites`（client.ts:321）
- `api.listGPGKeys` -> `DesktopService.ListGPGKeys`（client.ts:583）
- `api.listImageHostRecords` -> `DesktopService.ListImageHostRecords`（client.ts:442）
- `api.listJobProgress` -> `DesktopService.ListJobProgress`（client.ts:469）
- `api.listJobRuns` -> `DesktopService.ListJobRuns`（client.ts:464）
- `api.listMounts` -> `DesktopService.ListMounts`（client.ts:241）
- `api.listProxies` -> `DesktopService.ListProxies`（client.ts:495）
- `api.listRecents` -> `DesktopService.ListRecents`（client.ts:329）
- `api.listS3Buckets` -> `DesktopService.ListS3Buckets`（client.ts:410）
- `api.listShares` -> `DesktopService.ListShares`（client.ts:450）
- `api.listSyncJobs` -> `DesktopService.ListSyncJobs`（client.ts:337）
- `api.listTrash` -> `DesktopService.ListTrash`（client.ts:310）
- `api.listVaults` -> `DesktopService.ListVaults`（client.ts:607）
- `api.listVersions` -> `DesktopService.ListVersions`（client.ts:425）
- `api.lockGPGKey` -> `DesktopService.LockGPGKey`（client.ts:598）
- `api.lockVault` -> `DesktopService.LockVault`（client.ts:619）
- `api.mkdir` -> `DesktopService.Mkdir`（client.ts:364）
- `api.mountQuotas` -> `DesktopService.MountQuotas`（client.ts:242）
- `api.mountSummaries` -> `DesktopService.MountSummaries`（client.ts:245）
- `api.mountsLoading` -> `DesktopService.MountsLoading`（client.ts:494）
- `api.moveMount` -> `DesktopService.MoveMount`（client.ts:362）
- `api.moveNodes` -> `DesktopService.MoveNodes`（client.ts:420）
- `api.openWithSystemApp` -> `DesktopService.OpenWithSystemApp`（client.ts:480）
- `api.pickFiles` -> `DesktopService.PickFiles`（client.ts:300）
- `api.pickFolders` -> `DesktopService.PickFolders`（client.ts:305）
- `api.playerBringToFront` -> `DesktopService.PlayerBringToFront`（client.ts:524）
- `api.playerClearPlaylist` -> `DesktopService.PlayerClearPlaylist`（client.ts:542）
- `api.playerLyrics` -> `DesktopService.PlayerLyrics`（client.ts:535）
- `api.playerMoveInPlaylist` -> `DesktopService.PlayerMoveInPlaylist`（client.ts:536）
- `api.playerMpvStatus` -> `DesktopService.PlayerMpvStatus`（client.ts:525）
- `api.playerNext` -> `DesktopService.PlayerNext`（client.ts:537）
- `api.playerPause` -> `DesktopService.PlayerPause`（client.ts:514）
- `api.playerPlay` -> `DesktopService.PlayerPlay`（client.ts:510）
- `api.playerPlayAt` -> `DesktopService.PlayerPlayAt`（client.ts:512）
- `api.playerPlayAudio` -> `DesktopService.PlayerPlayAudio`（client.ts:531）
- `api.playerPlayIndex` -> `DesktopService.PlayerPlayIndex`（client.ts:539）
- `api.playerPrev` -> `DesktopService.PlayerPrev`（client.ts:538）
- `api.playerRemoveFromPlaylist` -> `DesktopService.PlayerRemoveFromPlaylist`（client.ts:541）
- `api.playerResume` -> `DesktopService.PlayerResume`（client.ts:515）
- `api.playerResumeInfo` -> `DesktopService.PlayerResumeInfo`（client.ts:522）
- `api.playerSeek` -> `DesktopService.PlayerSeek`（client.ts:517）
- `api.playerSetAudioDevice` -> `DesktopService.PlayerSetAudioDevice`（client.ts:546）
- `api.playerSetLoop` -> `DesktopService.PlayerSetLoop`（client.ts:543）
- `api.playerSetMuted` -> `DesktopService.PlayerSetMuted`（client.ts:545）
- `api.playerSetVolume` -> `DesktopService.PlayerSetVolume`（client.ts:544）
- `api.playerShuffle` -> `DesktopService.PlayerShuffle`（client.ts:540）
- `api.playerState` -> `DesktopService.PlayerState`（client.ts:518）
- `api.playerStop` -> `DesktopService.PlayerStop`（client.ts:516）
- `api.playerVisualizerStart` -> `DesktopService.PlayerVisualizerStart`（client.ts:550）
- `api.playerVisualizerState` -> `DesktopService.PlayerVisualizerState`（client.ts:552）
- `api.playerVisualizerStop` -> `DesktopService.PlayerVisualizerStop`（client.ts:551）
- `api.playerWatchList` -> `DesktopService.PlayerWatchList`（client.ts:523）
- `api.pollCloud189QRCode` -> `DesktopService.PollCloud189QRCode`（client.ts:377）
- `api.pollOAuthCallback` -> `DesktopService.PollOAuthCallback`（client.ts:370）
- `api.presignedUrl` -> `DesktopService.PresignedURL`（client.ts:446）
- `api.previewCacheInfo` -> `DesktopService.PreviewCacheInfo`（client.ts:482）
- `api.previewSync` -> `DesktopService.PreviewSync`（client.ts:275）
- `api.previewText` -> `DesktopService.PreviewText`（client.ts:479）
- `api.previewURL` -> `DesktopService.PreviewURL`（client.ts:478）
- `api.pushJobToAgent` -> `DesktopService.PushJobToAgent`（client.ts:455）
- `api.pushTaskBundleToAgent` -> `DesktopService.PushTaskBundleToAgent`（client.ts:460）
- `api.recordRecent` -> `DesktopService.RecordRecent`（client.ts:327）
- `api.refreshLicense` -> `DesktopService.RefreshLicense`（client.ts:574）
- `api.regenerateVaultRecoveryCode` -> `DesktopService.RegenerateVaultRecoveryCode`（client.ts:624）
- `api.removeAgent` -> `DesktopService.RemoveAgent`（client.ts:341）
- `api.removeMount` -> `DesktopService.RemoveMount`（client.ts:366）
- `api.removeRecent` -> `DesktopService.RemoveRecent`（client.ts:333）
- `api.removeVault` -> `DesktopService.RemoveVault`（client.ts:621）
- `api.renameGPGKey` -> `DesktopService.RenameGPGKey`（client.ts:593）
- `api.renameNode` -> `DesktopService.RenameNode`（client.ts:419）
- `api.resetFPData` -> `DesktopService.ResetFPData`（client.ts:565）
- `api.resolveSyncConfirm` -> `DesktopService.ResolveSyncConfirm`（client.ts:281）
- `api.restoreTrash` -> `DesktopService.RestoreTrash`（client.ts:311）
- `api.restoreVersion` -> `DesktopService.RestoreVersion`（client.ts:426）
- `api.retryFailedTransfers` -> `DesktopService.RetryFailedTransfers`（client.ts:454）
- `api.retryMount` -> `DesktopService.RetryMount`（client.ts:568）
- `api.retryTransfer` -> `DesktopService.RetryTransfer`（client.ts:451）
- `api.revealFPDomainInFinder` -> `DesktopService.RevealFPDomainInFinder`（client.ts:566）
- `api.revealInFinder` -> `DesktopService.RevealInFinder`（client.ts:481）
- `api.revokeImageHostRecord` -> `DesktopService.RevokeImageHostRecord`（client.ts:444）
- `api.revokeShare` -> `DesktopService.RevokeShare`（client.ts:445）
- `api.runSync` -> `DesktopService.RunSync`（client.ts:276）
- `api.saveAgent` -> `DesktopService.SaveAgent`（client.ts:340）
- `api.saveAgentToken` -> `DesktopService.SaveAgentToken`（client.ts:472）
- `api.saveCustomOAuthApp` -> `DesktopService.SaveCustomOAuthApp`（client.ts:396）
- `api.saveProxy` -> `DesktopService.SaveProxy`（client.ts:496）
- `api.saveSettings` -> `DesktopService.SaveSettings`（client.ts:405）
- `api.saveSyncJob` -> `DesktopService.SaveSyncJob`（client.ts:338）
- `api.search` -> `DesktopService.Search`（client.ts:261）
- `api.searchAll` -> `DesktopService.SearchAll`（client.ts:272）
- `api.setBrowseState` -> `DesktopService.SetBrowseState`（client.ts:253）
- `api.setDefaultAgent` -> `DesktopService.SetDefaultAgent`（client.ts:342）
- `api.setDefaultGPGKey` -> `DesktopService.SetDefaultGPGKey`（client.ts:594）
- `api.setFPEnabled` -> `DesktopService.SetFPEnabled`（client.ts:561）
- `api.setFPHelperEnabled` -> `DesktopService.SetFPHelperEnabled`（client.ts:563）
- `api.setLastActiveMount` -> `DesktopService.SetLastActiveMount`（client.ts:255）
- `api.setMountEnabled` -> `DesktopService.SetMountEnabled`（client.ts:558）
- `api.setMountSearchLive` -> `DesktopService.SetMountSearchLive`（client.ts:274）
- `api.setOpenAtLogin` -> `DesktopService.SetOpenAtLogin`（client.ts:501）
- `api.shareLink` -> `DesktopService.ShareLink`（client.ts:433）
- `api.startSync` -> `DesktopService.StartSync`（client.ts:279）
- `api.startSyncIncremental` -> `DesktopService.StartSyncIncremental`（client.ts:463）
- `api.submitCloud189SMSCode` -> `DesktopService.SubmitCloud189SMSCode`（client.ts:381）
- `api.testAgent` -> `DesktopService.TestAgent`（client.ts:343）
- `api.testMount` -> `DesktopService.TestMount`（client.ts:368）
- `api.testMountConfig` -> `DesktopService.TestMountConfig`（client.ts:367）
- `api.testProxy` -> `DesktopService.TestProxy`（client.ts:489）
- `api.testProxyAddress` -> `DesktopService.TestProxyAddress`（client.ts:492）
- `api.transferCloud189FamilyToPersonal` -> `DesktopService.TransferCloud189FamilyToPersonal`（client.ts:388）
- `api.transferStats` -> `DesktopService.TransferStats`（client.ts:291）
- `api.transfers` -> `DesktopService.Transfers`（client.ts:288）
- `api.triggerAgentJob` -> `DesktopService.TriggerAgentJob`（client.ts:461）
- `api.triggerAgentJobIncremental` -> `DesktopService.TriggerAgentJobIncremental`（client.ts:462）
- `api.unfavorite` -> `DesktopService.Unfavorite`（client.ts:319）
- `api.unlockGPGKey` -> `DesktopService.UnlockGPGKey`（client.ts:596）
- `api.unlockVault` -> `DesktopService.UnlockVault`（client.ts:617）
- `api.updateMountCredentials` -> `DesktopService.UpdateMountCredentials`（client.ts:408）
- `api.updateMountGroup` -> `DesktopService.UpdateMountGroup`（client.ts:360）
- `api.updateMountMeta` -> `DesktopService.UpdateMountMeta`（client.ts:361）
- `api.updateMountProxy` -> `DesktopService.UpdateMountProxy`（client.ts:498）
- `api.updateMountRoot` -> `DesktopService.UpdateMountRoot`（client.ts:363）
- `api.uploadFiles` -> `DesktopService.UploadFiles`（client.ts:292）
- `api.validateJob` -> `DesktopService.ValidateJob`（client.ts:336）

