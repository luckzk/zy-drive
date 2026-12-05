# ZyDrive 全网盘未做功能盘点

盘点日期：2026-12-04。只盘点、不写代码、不改仓库。

**核对口径（四档，全报告统一）：**
- ✅ 真账号验过（有真账号跑通证据＋日期/记录）
- ⚙️ 已实现仅 mock（代码在，只 mock 测试过，无真账号证据）
- ◐ 接口已留没接（Caps/类型/常量留了，代码没接线）
- ✕ 未做（无代码无接口；分“明确不做”和“待排期”两种，见备注）

**方法与依据：**通读 `docs/provider-capability-matrix.md`、`docs/verification-matrix.md`、`docs/roadmap-next.md`（774 行）、`docs/189-competitor-comparison.md`；代码 grep＋关键文件抽查（Caps 体、`internal/sync/run.go`、`internal/storage/contracttest/contract.go`、各驱动 `resume.go`、mount/uploader.go）。**先提醒两个口径问题：**① roadmap 文件本身滞后——基线 2026-11-25 v0.8.4、附录止于 v0.24.0（2026-11-29），当前已是 **v0.67.0**，缺了 v0.25–v0.67 约 43 个版本；② 本地 git log 只到 v0.6.0 且工作区为快照盘，以下“已推”均以文档自述＋代码存在为准。

---

## 一、总览数字

验证矩阵 10 盘 × 20 行 = **200 格**（家庭云行 v0.67.0 已加，“19 项”是旧数）：**✅ 36 / ⚠️ 72 / ❌ 31 / — 61**，v0.66.0 重数后经按盘重数复核一致。

按盘 ✅ 数：**MEGA 9、S3/R2 8、本地 8、OneDrive 4、Drime 2、Dropbox 2、cloud189 2、Google Drive 1、Box 0、pCloud 0**，合计 36。

**最大缺口是证据，不是功能数。**仓库里没有任何真账号测试，全部证据靠运行记录/MEMORY；多盘“方法齐全但 mock 零调用”，验证矩阵的 ❌ 常被误读为“功能缺失”，实际是“连 mock 都没跑过”。

---

## 二、按网盘分的未做清单

### 1. Google Drive
| 功能 | 状态 | 备注/为什么没做 |
|---|---|---|
| 内置应用一键授权 | ✕（真账号失败） | 2026-12-01 实测 `client_secret is missing`；主推自建应用（教程 `docs/google-drive-own-app.md`）；发布＋验证＋年度付费 CASA 未走，属 P1 |
| 分享链接 | ⚙️ | Sharer/ShareRevoker 代码在，无真账号验 |
| 版本/历史恢复 | ⚙️ | Versioner 代码在；恢复分支全 mock，待真账号验 |
| 回收站列表/还原 | ⚙️ | `drive.go:1020` ListTrash、`1135` RestoreTrash 代码在；但能力矩阵无“回收站列表”行，未登记；真账号未验 |
| 服务端搜索 | ⚙️ | Searcher 在；深层文件搜索导航回退到根目录是已知缺口 |
| 缩略图 | ⚙️ | Thumber 在，无真账号验 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在（`resume.go`）；恢复分支全 mock |
| 作同步源真跑 | ✕ 待做 | 从未真账号跑过（P0） |
| FUSE 挂载 | ⚙️代码在/✕真机未验 | `internal/mount/` v0.19.0 已实现，仅 Drive/Dropbox/OneDrive；Mac 真机未验；且方向已改为 File Provider 替代 FUSE，FUSE 的 ❌ 可能永不再打勾 |
| 原生文档恢复 | ✕ 明确做不了 | Google 原生文档类文件无字节，恢复不了（协议限制） |

### 2. Dropbox
| 功能 | 状态 | 备注 |
|---|---|---|
| 核心操作 Stat/Mkdir/Rename/Delete | ⚙️代码在／验证矩阵标 ❌ | **❌ 的含义是 mock 测试零调用，不是无实现**——方法真实存在（`dropbox.go` 全套）；验证矩阵 §4.3 自己也承认“比只有 mock 还低一档” |
| 服务端复制 | ⚙️ | `Copy` 方法在（能力矩阵表 B ✓），只缺测试 |
| 分享链接/列出分享 | ⚙️ | Sharer、ShareRevoker、`ListShares`（`dropbox.go:947`）都在，无真账号验 |
| 版本恢复 | ⚙️ | Versioner 在，全 mock |
| 回收站 | ✕ 明确做不了 | Dropbox 没有列回收站接口（协议无） |
| 服务端搜索 | ⚙️ | Searcher 在，无真账号验 |
| 缩略图 | ⚙️ | Thumber 在 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在，全 mock |
| 作同步源真跑 | ✕ 待做 | 从未真账号跑过（P0）；容量 scope 2026-11-26 重授权成功是该盘最实的证据 |
| 401 刷新重试 | ✅ 代码已修 | v0.65.0 修（刷新成功后重试仍发旧 token）；真账号重验待 Mac |

### 3. OneDrive
| 功能 | 状态 | 备注 |
|---|---|---|
| 分享链接 | ⚙️ | Sharer/ShareRevoker 在，无真账号验 |
| 版本恢复 | ⚙️ | Versioner 在，全 mock |
| 回收站列表/还原 | ⚙️ | `onedrive.go:1677` ListTrash、`1727` RestoreTrash 在；工作/学校账号须用 drive-scoped 端点 `/drives/{driveId}/recycleBin`（`/me/drive/recycleBin` 报 Graph 400），修复待 Mac 验 |
| 服务端搜索 | ⚙️ | Searcher 在 |
| 缩略图 | ⚙️ | Thumber 在 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在；135 MB .dmg 上传 409 Stat-then-resume 恢复分支仅 mock |
| 作同步源真跑 | ✕ 待做 | 认证 ✅ 是“2026-11-27 Agent 同步跑通”的目标侧证据，源侧读 ❌ 未跑（P0） |
| 容量 | ✅ 但证据薄 | 2026-11-30 工作/学校账号 25 TB 单次日志所见，单一账号类型 |
| FUSE 挂载 | 同 Drive | 代码在，Mac 未验，方向已转 FP |

### 4. S3/R2
| 功能 | 状态 | 备注 |
|---|---|---|
| 版本恢复 | ⚙️／✕（R2 上做不了） | Versioner 在；R2 不支持对象版本控制，版本功能须在真 AWS S3/B2/MinIO 版本化桶上验，R2 上只能验到空列表 |
| 服务端复制 | ⚙️ | Copier 在，缺端到端覆盖 |
| 分享/预签名直链 | ⚙️ | Presigner 仅 S3 有；无真账号端到端覆盖 |
| 容量估算 | ✕ 待排期 | 无桶级配额 API，roadmap #13 未做，无估算代码 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在，全 mock |
| 未完成分片残留 | ✕ 已知 bug 未修 | S3 未完成分片会残留并计费 |
| 文件夹删除残留 | ✕ 已知未修 | 能力矩阵 §5.1 已登记 |
| 同步源真跑 | ✅（R2） | 2026-11-26 R2 测试桶 e2e 全过 8 项；但令牌已删、测试桶不可复现 |
| 回收站/搜索/缩略图 | ✕ 明确做不了 | S3 无回收站、无搜索接口、无缩略图接口 |

### 5. Drime
| 功能 | 状态 | 备注 |
|---|---|---|
| 下载（ZyDrive Go 驱动） | ✕ 真账号失败已复现 | 2026-12-01 同驱动 OpenRead 当场失败；**能力矩阵 §5.3“真实账号跑通过（aigo 流水线实测）”是错的**——aigo 是另一套 Python 客户端，不算 ZyDrive 驱动证据，验证矩阵 §3.1 已专条澄清 |
| 上传 | ✕ 无真账号证据 | 同上 |
| 删除 | ⚙️代码在／矩阵标 ❌ | 方法存在，mock 零调用 |
| 分享链接 | ⚙️ | Sharer 在，无真账号验 |
| 版本/回收站/服务端搜索 | ✕ 协议无 | Drime 无版本、无回收站列表接口；搜索走服务端 Searcher 但无真账号验 |
| 缩略图 | ⚙️ | Thumber 在 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在，全 mock |
| Drime2sp 端到端重跑 | ✕ 待做（P0） | Drime xypass → OneDrive 常驻同步任务；需桌面最新版＋服务器 Agent 0.53.0＋重跑，理想情况含一次中途断网 |
| 容量 | ⚙️ | QuotaSource 在，容量旁须标工作区 |

### 6. MEGA
| 功能 | 状态 | 备注 |
|---|---|---|
| 分享链接 | ⚙️ | Share 有，ShareRevoker ✗（无 disable-export 接口）；“e2e 全过”不含分享，分享仅 mock |
| 版本/回收站 | ⚙️／◐ | TrashLister 未接线（P1 待做）；版本无 |
| 服务端搜索 | ✕ 有意不做服务端 | `mega.go:503` 有 Search 方法但 Caps=false，客户端全树遍历（注释自证），✅ 是遍历搜索的 ✅，勿误读为服务端搜索 |
| 缩略图 | ✕ 待查 | 无 Thumber |
| 断点续传 | ✕ 已验证不可行 | MEGA 已验证不可行，明确不做 |
| 作同步源真跑 | ⚙️ | 2026-11-26 真账号 e2e 全过（登录、容量 50 GB、建文件夹、上传/下载往返、重命名/删除、会话导出＋恢复、搜索），是全盘最实的证据；但账号曾被锁（错误 -16），用户重置密码后恢复 |
| 挂载消失问题 | 待用户跟进 | 用户 2026-11-30 报挂载重启后消失；代码已证无自动删除挂载的逻辑；待用户查设置页网盘列表与 `/tmp/zydrive.log` 的 `provider=mega` 行 |

### 7. Box
| 功能 | 状态 | 备注 |
|---|---|---|
| 认证/一键授权 | ✕ 无真账号 | OAuth＋自建应用流程代码在；Box 只能自建应用、无官方内置应用；认证从未真账号验过（P0） |
| 核心操作 Stat/Mkdir/Rename/Delete | ⚙️代码在／矩阵标 ❌ | 方法齐全，mock 零调用 |
| 分享链接 | ⚙️ | Sharer/ShareRevoker 在，无真账号验 |
| 回收站列表/还原 | ◐ 待接线 | TrashLister 未接（P1）；Box 有 Favorites collection（收藏接口有） |
| 版本 | ✕ | 无 Versioner |
| 服务端搜索 | ⚙️ | Searcher 在 |
| 缩略图 | ✕ 待查 | Box/pCloud 缩略图 API 仍是“待查”未闭环 |
| 断点续传恢复分支 | ⚙️ | ResumableUploader 在（会话 8 MiB，`box/resume.go:79`），恢复分支 mock |
| 作同步源真跑 | ✕ 待做 | 从未跑过（P0） |
| Delta | ⚙️ | DeltaSource 在，但同步引擎不用 Delta（消费方仅 `internal/mount/watcher.go:93`） |

### 8. pCloud
| 功能 | 状态 | 备注 |
|---|---|---|
| 认证/一键授权 | ✕ 无真账号 | 同 Box：只能自建应用，认证从未真账号验过（P0）；欧洲区换 Token 端点没在真实欧洲账号上验过 |
| 核心操作 Rename/Delete | ⚙️代码在／矩阵标 ❌ | 方法存在，mock 零调用；其余核心方法同款齐全 |
| 分享链接/列出分享 | ⚙️ | Sharer、ShareRevoker、`ListShares`（`pcloud.go:1132`）在，无真账号验 |
| 回收站列表/还原 | ◐ 待接线 | TrashLister 未接（P1） |
| 版本 | ✕ | 无 Versioner |
| 服务端搜索 | ⚙️ | Searcher 在 |
| 缩略图 | ✕ 待查 | 同 Box，未闭环 |
| 断点续传 | ✕ 待做（P3） | pCloud 未接 ResumableUploader；大文件中断从头来 |
| 作同步源真跑 | ✕ 待做 | 从未跑过（P0） |

### 9. 本地文件夹
| 功能 | 状态 | 备注 |
|---|---|---|
| 核心操作/容量/搜索 | ✅ 8 项 | 本地直接读文件 mtime；无服务端搜索接口是协议本性，本地索引可覆盖 |
| 版本/回收站/分享/缩略图 | ✕ 明确不做 | 本地无官方接口对应物 |
| 断点续传 | ✕ 不适用 | 本地不接续传 |
| 双向同步冲突判定 | ⚙️ 已知限制 | 任一边是本地文件夹一律保留双方（本地 mtime 与云端服务器时间不可比，roadmap 已定） |

### 10. 天翼云盘 cloud189
| 功能 | 状态 | 备注 |
|---|---|---|
| 家庭云 | ✅ 代码已做（v0.67.0，免费） | 独立第二挂载；真账号待验；家庭空间是否存在未确认（Mac 清单 v0.67.0 第 0 步先确认） |
| Phase 6 探针 P01–P11＋M01–M04 | ✕ 待跑（P0） | 工具 `internal/storage/providers/cloud189/probe_test.go`（`CLOUD189_PROBE=1`）＋手册 `docs/189-phase6-probe-manual.md` 已备好；VM 无凭证，只能 Mac 跑；大文件类探针待充值确认，不要擅自跑 |
| 分享 | ✕ 协议无 | PC 协议面里没有分享端点，明确不做 |
| 服务端搜索 | ✕ 已定走本地索引 | PC 协议无全局服务端搜索；网页版 FileSearch 是单文件夹过滤且走不互通的 WebLoginToken 会话，2023 年被报过 404；已接通用本地索引，只搜浏览过的目录文件名 |
| 回收站 | ✕ 已定停做 | PC 协议无列表/还原；网页版端点方法/路径/参数查不到、路径不可猜；重开条件是 Mac 抓包拿到端点形状 |
| 版本/私密空间/在线解压/文档协作 | ✕ 协议无 | 官方客户端领先的 8 项中其余几项同理 |
| 搜索/回收站结论来源 | — | `docs/189-search-trash-probe.md`＋`search_trash_probe_test.go`，直接引用，不重复造清单 |
| 容量 | ✅ 但证据薄 | 2026-12-02 扫码登录显示 9.9 TB / 30.1 TB，仅一次显示；充值状态至今未确认，不要断言已充值 |
| 认证（密码/-133 短信/刷新链） | ⚙️ | 仅扫码登录单次成功（mount 159）；密码登录、短信、刷新链全 mock；v0.65.0 信封形态刷新修复待真账号重验 |
| 浏览子文件夹 | ⚙️（已修待重验） | v0.59.0 修 Str 精度 bug（18 位 id 经 float64 丢精度）；根目录 21 项列出过，子文件夹 FileNotFound 待重验 |
| 同步端到端 | ✕ 待做 | 引擎通用逻辑＋驱动 resumable 均在，仅缺真账号整轮 |

---

## 三、总优先级清单（跨盘）

### P0 — 证据/主链路优先（先做这些，别的都是锦上添花）
| # | 做什么 | 涉及盘 | 用户价值 | 工作量 | 前置条件 |
|---|---|---|---|---|---|
| P0-1 | Drime2sp 端到端重跑（桌面最新＋Agent 0.53.0，理想含一次中途断网） | Drime→OneDrive | 常驻同步任务到底通不通，是 ZyDrive 的主链路证明 | M（跑通本身不大，断网恢复验证占大头） | 真账号；服务器 Agent 状态确认 |
| P0-2 | Drive/Dropbox/OneDrive 作同步源真账号跑通 | Drive、Dropbox、OneDrive | 三大盘至今只当过同步目标，从未当过源；源侧读路径全是空白 | M（每盘一轮端到端，含一次大文件） | 真账号各一 |
| P0-3 | Box/pCloud 认证真账号验证（自建应用注册＋授权全流程） | Box、pCloud | 两盘 ✅ 均为 0，连“能不能连上”都没答案 | S–M（主要是注册流程走通＋排错） | 真账号；Box/pCloud 各一自建应用 |
| P0-4 | Dropbox/Box/pCloud/Drime 核心操作 mock 测试补齐（Stat/Mkdir/Rename/Delete 等 0 调用的盘） | Dropbox、Box、pCloud、Drime | 方法都在但 0 调用，等于没进质量门；补齐后矩阵 ❌ 才能 honest 降级 | S（纯测试代码） | 无 |
| P0-5 | 断点续传恢复分支真账号验证 | S3、OneDrive、Drive、Dropbox、Box、Drime、189 | 续传“能断点”是卖点，恢复分支全 mock 等于没验过最关键的一半 | M（每盘一次中断＋续传） | 真账号；大文件 |
| P0-6 | 189 Phase 6 探针 P01–P11＋M01–M04 跑完 | cloud189 | 189 驱动 v1 完整但真账号证据只有 2 项半，探针是补证据的唯一现成工具 | S–M（按手册 Day 1–4 跑） | Mac＋真账号；充值确认后才能跑大文件类探针 |

### P1 — 功能补齐（有接口/有代码，只差接线或真验）
| # | 做什么 | 涉及盘 | 用户价值 | 工作量 | 前置条件 |
|---|---|---|---|---|---|
| P1-1 | 回收站列表/还原接线＋真验 | Drive、OneDrive（代码在，待真验）、Box、pCloud、MEGA（未接线） | 回收站是用户反复问的类别；Drive/OneDrive 只差真验，Box/pCloud/MEGA 差接线 | S–M（接线 S，真验 M） | 真账号 |
| P1-2 | 版本恢复真账号验证 | Drive、OneDrive、Dropbox、S3 | 版本功能“真做”是已定项，但恢复分支全 mock；S3 须版本化桶（AWS S3/B2/MinIO，R2 不支持） | M | 真账号；版本化桶 |
| P1-3 | 分享链接真账号验证 | Drive、Dropbox、OneDrive、Drime、Box、pCloud、MEGA | 分享是用户反复问的类别；代码全在，只差真验 | S–M | 真账号 |
| P1-4 | Box/pCloud 缩略图 API 核查 | Box、pCloud | 表 D “✗（待查）”挂了很久，核查本身就是闭环 | S（查证＋结论） | 官方文档/真账号 |
| P1-5 | S3 未完成分片残留清理＋文件夹删除残留修 | S3 | 残留分片会持续计费，是真金白银的缺口 | S–M | 真账号复现 |
| P1-6 | Drive 深层文件搜索导航回退修（不回根目录） | Drive | 搜到文件点进去却回根目录，体验断点 | S | 真账号复现 |
| P1-7 | 检查更新 feed 接线 | 全盘（产品级） | roadmap #5 未做；设置页仍诚实标“暂不支持检查更新”（`Settings.tsx:2566`） | S–M | 官网/更新 feed 域名先定（roadmap #15 未定） |
| P1-8 | S3 容量估算 | S3 | roadmap #13 未做；无桶级配额 API，只能估算 | M（估算口径要定） | 用户定估算口径 |

### P2 — 产品完整性（待用户定或待排期）
| # | 做什么 | 涉及盘 | 用户价值 | 工作量 | 前置条件 |
|---|---|---|---|---|---|
| P2-1 | 文件去重 | 全盘 | roadmap #10 只有设计稿，零代码 | M–L | 用户定去重口径（内容 hash/大小＋名） |
| P2-2 | Google 应用发布与验证 | Drive | 内置一键授权至今无真账号成功；发布＋验证＋年度付费 CASA | L（流程＋合规，非纯代码） | 用户定是否走发布流程、付 CASA |
| P2-3 | 完整英文翻译 | 全盘（前端） | roadmap #9 未做完；`i18n.ts` 仅 38 行小字典，各页大量硬编码中文 | M–L | 用户定范围（全站还是设置/侧栏先行） |
| P2-4 | 客户端加密 | 全盘 | roadmap #19 仅设计稿 `docs/client-encryption.md`，无实现 | L | 用户定免费还是 Pro（解密永远免费已定方向） |
| P2-5 | Box Events/pCloud diff 的 Delta 接入核查 | Box、pCloud | Delta 能力已登记但未核查能否用于同步增量 | S（核查） | 官方文档 |
| P2-6 | 双向“保留右”no-op 修 | 全盘（同步引擎） | 冲突选了“保留右”下次同步再报，是已披露的诚实缺口 | S–M | 无 |
| P2-7 | 本日/本周传输总量统计 | 全盘（产品级） | roadmap #11 只做了实时速度（`TransferDock.tsx:184`、`run.go:365`），总量无代码 | S | 无 |
| P2-8 | 桌面↔Agent 单一执行器核查 | 全盘（同步引擎） | 同一任务桌面与 Agent 是否会双跑，未核查 | S（核查） | 无 |

### P3 / 已搁置 / 明确不做（写明，不重提议）
| 项 | 状态 | 来源 |
|---|---|---|
| WebDAV 客户端驱动＋Agent 上 WebDAV 服务 | ✕ 方向已定，0 行代码 | roadmap #16；全仓库 grep 0 命中 |
| FUSE / File Provider | FUSE 代码在（v0.19.0，仅三盘），FP 仅设计稿；用户 2026-11-30 定 FP 替代 FUSE、不共存，FP 原型暂不做，先完善文档 | `docs/file-provider-architecture.md` 头注；FUSE-T 与 go-fuse v2.12.1 不兼容，只有 macFUSE 能走通 |
| 手机版 | ✕ 已搁置（用户 2026-11-27 定） | 只做查看/下载/上传，不加网盘；`docs/mobile-app.md:9` |
| 云同步设计稿 | ✕ 搁置，仅文档 | `docs/cloud-sync-design.md`，无实现代码 |
| Web 部署 | ✕ 暂缓 | 已确认可行，暂缓；无 `deploy/web` 代码 |
| MEGA 断点续传 | ✕ 已验证不可行 | 明确不做 |
| 189 分享/服务端搜索/回收站/版本/私密空间/在线解压/文档协作 | ✕ 协议无 | PC 协议面里没有对应端点；搜索已定走本地索引，回收站已定停做 |
| Dropbox 回收站、S3 回收站/搜索/缩略图 | ✕ 协议无 | 官方没给接口 |
| Google 原生文档恢复 | ✕ 协议限制 | 无字节，打不开 |

---

## 四、用户反复问过的类别 — 对照表
| 类别 | 现状一句话 |
|---|---|
| 分享链接 | 7 盘代码在（Drive/Dropbox/OneDrive/Drime/Box/pCloud/MEGA），ShareLister 仅 Dropbox/pCloud；**全盘无真账号验** |
| 版本/历史 | 4 盘有 Versioner（Drive/Dropbox/OneDrive/S3）；恢复分支全 mock；S3 须版本化桶，R2 不支持 |
| 回收站 | Drive/OneDrive 代码在待真验；Box/pCloud/MEGA 未接线；Dropbox/S3/189/Drime 协议无；能力矩阵无“回收站列表”行 |
| 服务端搜索 | 6 盘服务端 Searcher 在（Drive/Dropbox/OneDrive/Drime/Box/pCloud）；MEGA 是客户端全树遍历；S3/本地/189 无服务端搜索，189 已定本地索引 |
| 缩略图 | 5 盘有 Thumber（Drive/Dropbox/OneDrive/Drime/189）；Box/pCloud 待查未闭环；MEGA/S3/本地无 |
| 断点续传恢复分支 | 7 盘有 ResumableUploader（Drive/Dropbox/OneDrive/S3/Drime/Box/189）；**恢复分支全 mock**；pCloud 未接；MEGA 已验证不可行 |
| 同步作源真跑 | 只跑通过 S3/R2、MEGA（部分）；Drive/Dropbox/OneDrive/Drime/Box/pCloud/189 从未真跑 |
| FUSE/File Provider | FUSE 代码在仅三盘、Mac 未验；FP 仅设计稿，用户已定 FP 替代 FUSE、原型暂不做 |
| 手机版 | 已搁置（2026-11-27），不重提议 |

---

## 五、诚实缺口（单独列）

**协议上根本做不了：**Dropbox 回收站列表、S3 回收站/搜索/缩略图/桶级配额、189 分享/服务端搜索/回收站/版本/私密空间/在线解压/文档协作、Google 原生文档恢复、MEGA 断点续传（已验证不可行）。

**做了性价比低的：**pCloud 断点续传（P3，大文件中断从头来是已知代价）；Box/pCloud 缩略图核查（S 级核查，先查再定做不做）；S3 容量估算（无官方口径，估算本身就有误差）。

**矩阵本身已过时、需要先修的格子（不修会继续误导）：**
1. 能力矩阵 §5.3 Drime 句与验证矩阵 §1/§3.1 直接矛盾——aigo Python 流水线证据被记在 ZyDrive Go 驱动名下，应改。
2. 能力矩阵缺 **RangedReader** 整项：10 盘全接了 `OpenReadRange`（Phase 3，v0.61.0），§0 接口表、各表、§4 清单全无登记；`domain/caps.go:17–58` 也无对应 Caps 键。
3. 能力矩阵缺“回收站列表”行：TrashLister 只在 §0 接口表与 §4.2 提及，表 A–G 无行；契约测试实际断言 **8 项**（v0.32.0 加了 `SupportsTrashList ⇔ TrashLister`，`contract.go:126`），矩阵三处仍写“七项”。
4. 两矩阵头注滞后：能力矩阵基线 v0.30.0 但正文已含 v0.49.0/v0.65.0/v0.67.0；验证矩阵头注基线 v0.45.0（2026-12-01）但已含 2026-12-04 重数与家庭云行。
5. 验证矩阵缺 9 类行：DirectURL、RevokeShare、ListShares、Range 下载、播放、本地索引搜索、冲突处理、删除安全闸、Agent 调度；同步行从未按方向拆分。
6. 189 对标文档（2026-12-04 版）已被 v0.66.0/v0.67.0 推翻多处：家庭云仍写“✕ 明确不做（Phase 7）”而实际已做且免费；>2 GB 拒绝仍写“只有 Caps 声明、无拦截代码”而实际 `cloud189/upload.go:411` 已拦截；列表排序仍写“驱动写死 filename”而 v0.66.0 已接 ListSorted；§6 第 1、2 项所指问题已修但文档未同步。
7. roadmap-next.md 自 v0.24.0 后未更新：v0.25–v0.67 的功能（分享页、回收站页、189、播放器、挂载编辑等）与方向变化（FUSE→FP、许可证 MPL-2.0、手机版搁置、云同步搁置）均未记入；#5/#9/#10/#11（总量部分）/#12/#13 仍是未做/未做完；§1 现状盘点多处过时。
8. 易误读的格子：验证矩阵 ❌ 常指“mock 零调用”而非“无实现”（Dropbox/Box/pCloud/Drime 核心方法齐全）；OneDrive 认证 ✅ 掩盖了“源侧未跑”；Google Drive 认证 ✅ 同格内嵌“内置应用 ❌”；189 容量 ✅ 仅一次挂载页显示，充值未确认；S3/R2 ✅×8 的测试桶令牌已删、不可复现。

---

## 六、来源与核对路径（每项可复核）

- **能力矩阵：**`~/workspace/zy-drive/docs/provider-capability-matrix.md`（§0 接口表、表 B/C/D/E、§4.1/§4.2、§5.1/§5.3、§6）
- **验证矩阵：**`~/workspace/zy-drive/docs/verification-matrix.md`（§1–§4，§2 统计经按盘重数复核：MEGA 9、S3/R2 8、本地 8、OneDrive 4、Drime 2、Dropbox 2、189 2、Drive 1、Box 0、pCloud 0，合计 36 一致）
- **roadmap：**`~/workspace/zy-drive/docs/roadmap-next.md`（§2 #1–#22、§4 待拍板 6 项、附录 v0.9.0–v0.24.0）
- **189 对标：**`~/workspace/zy-drive/docs/189-competitor-comparison.md`（2026-12-04 版，已部分过时，见 §五第 6 条）
- **代码核对点：**`internal/storage/contracttest/contract.go:126`（8 项断言）；`internal/sync/run.go:322/337/342`（续传路由：`size > MinPartSize` 严格大于）；`internal/mount/uploader.go:316`（挂载写回不走续传）；`internal/storage/providers/*/` 各 `resume.go` 与 `var _ storage.RangedReader` 断言（10 盘全有）；`frontend/src/pages/Settings.tsx:15,2566`（检查更新未接线）；`frontend/src/lib/i18n.ts` 38 行（英文未做完）；`frontend/src/components/TransferDock.tsx:184`、`internal/sync/run.go:365`（实时速度已做，总量无代码）
- **未改动：**本轮只读盘点，未写实现代码、未改仓库任何文件。
