# 天翼云盘家庭云（Phase 7，v0.67.0）

> **状态：mock 已验，真账号未验。** 驱动 15 个测试 + App 层 2 个测试全部基于 mock 服务器。
> **家庭空间是否存在未确认**：VM 上没有 189 凭证，2026-12-02 的登录数据在用户 Mac 上，无法确认
> 测试账号到底有没有家庭云空间。Mac 验证的第 0 步就是先确认这一点——若账号没有家庭云空间，
> 本功能在真机上无法验证（创建时会直接报“该账号没有家庭云空间”）。
>
> **免费功能**（用户 2026-12-04 16:38 拍板）：家庭云不放 Pro 门后面；能力矩阵表 D 与本
> 文档都写明是免费功能。向导里没有家庭云的单独入口（创建在侧栏右键菜单里），所以没有
> 向导文案要改。

## 1. 形态决策：独立的第二个 Mount

家庭云是一个**独立的第二个 Mount**（kind 仍是 `cloud189`，非 secret 配置里
`cloud189_cloud_type=family` + `cloud189_family_id` + `cloud189_personal_mount_id`），
不是“同一挂载下的模式切换”。理由按驱动现实：

- Mount 是浏览状态、容量轮询、同步任务、Agent 分包的单位——一个 Mount 只持有一套会话、
  一份 idMap、一份容量；模式切换要在一个 Mount 里同时维护两套会话/idMap/容量，处处
  要分支，比多一个 Mount 复杂得多。
- 家庭会话密钥（`familySessionKey` / `familySessionSecret`）与个人云密钥在**同一次
  登录响应**（`getSessionForPC`）里一起下发，不用重新登录；创建家庭云挂载就是复用个人
  挂载已保存的凭证建第二个 Mount，成本很低。
- 同步任务的源/目标本来就是按 Mount 选的：个人云↔家庭云互相同步不需要任何新机制，
  只要两个 Mount 都在列表里。

## 2. 三条路

| 路 | 做法 | 代码 |
|---|---|---|
| 家庭云会话 | 复用个人云的刷新链模式：`Session` 多存 `FamilySessionKey/Secret`；`signingKeys()` 按 Mount 类型切整套签名密钥（transport + `EncryptParams`）；家庭密钥为空时建 Mount 直接失败，不用空密钥签名 | `cloud189/auth.go`、`cloud189/cloud189.go`、`cloud189/http.go` |
| 家庭云容量 | 同一个 `getUserSizeInfo.action`，家庭云取 `familyCapacityInfo{freeSize,totalSize,usedSize}` | `cloud189/quota.go` |
| 转存 | 见 §3 | `cloud189/family.go`、`internal/app/cloud189.go` |

### 家庭 id 的发现

`GET {API}/family/manage/getFamilyList.action` → `FamilyInfoListResp{familyInfoResp[]}`。
选法照 OpenList 189pc 的行为：`remarkName` 被 `loginName` 包含的那个家庭，否则取第一个；
列表为空 → 建 Mount 直接失败，报错是人话：“该账号没有家庭云空间，请先在天翼云盘 App 里
确认已开通家庭云”。解析出的 id 存进挂载的非 secret 配置（`cloud189_family_id`），
以后加载直接用，不再调发现接口。

### 家庭云端点（相对个人云的区别）

| 操作 | 家庭云端点 | 与个人云的不同 |
|---|---|---|
| 列表 | `GET {API}/family/file/listFiles.action` | 根 id 是 `""`（个人云是 `-11`）；参数多 `familyId`；排序 `orderBy` 1=文件名 / 2=大小 / 3=修改时间 |
| 下载直链 | `GET /family/file/getFileDownloadUrl.action` + `familyId` | 无 `dt`/`flag` 参数 |
| 建文件夹 | `POST /family/file/createFolder.action` + `familyId` | 参数是 `parentId`，不是 `parentFolderId` |
| 重命名 | `GET /family/file/renameFile.action` / `renameFolder.action` + `familyId` | 个人云是 POST，这里是 GET |
| 上传 | `{UPLOAD}/family/initMultiUpload`（+ `familyId`）、`/family/getMultiUploadUrls`、`/family/commitMultiUploadFile`、`/family/checkTransSecond` | 后三者不带 `familyId`；前缀 `/family` 替代 `/person` |
| 断点续传状态 | `GET {API}/family/file/getFamilyFileStatus.action` + `familyId` | — |
| 批量任务 | 与个人云同端点 | 请求体多 `familyId` 字段；签名用家庭密钥 |
| 容量 | `getUserSizeInfo.action`（同端点） | 取 `familyCapacityInfo` 一半 |

## 3. 转存

### 家庭云 → 个人云：服务端直转（有端点）

`Provider.TransferToPersonal(ctx, srcRef, dstPersonalFolderID, overwrite)`（`cloud189/family.go`）：

1. 在家庭云里解析源（`resolveNode` 走家庭云列表）；
2. 建 COPY 批量任务：`type=COPY`，`targetFolderId`= 个人云目标文件夹 id，`other={groupId:"null", copyType:"2", shareId:"null"}`；
3. 轮询任务状态（与 `waitBatchTask` 同样的 5 分钟超时 + ctx 取消）；状态 2（冲突）→ 调 `manageBatchTask`，
   `dealWay` 默认 **2 保留双方**，`overwrite=true` 时才用 3 覆盖；状态 4 完成；
4. 返回新个人云文件 id（`successedFileIdList[0]`，服务端没报时返回 `""`）。

入口：家庭云挂载里的文件右键 → “转存到个人云…” → 在**对应的个人云挂载**里选目标文件夹
（目标框固定在该个人云挂载上，不能换盘）。UI 不给覆盖开关：转存永远保留双方、不覆盖。
App 层方法 `TransferCloud189FamilyToPersonal`（`internal/app/cloud189.go`），前端
`api.transferCloud189FamilyToPersonal`。

### 个人云 → 家庭云：无服务端端点，走同步引擎（诚实说明）

冻结的 OpenList 189pc 参照里**没有**个人云→家庭云的服务端转存端点，所以这条方向
不假装有直转。做法：

- 在同步任务里把个人云挂载作源、家庭云挂载作目标（或反过来），引擎下载再上传；
- 或用右键“复制到…”选家庭云挂载作目标（同样是下载再上传）。

两者都不额外收费、不走 Pro；只是速度上不如服务端直转（要过一次本地）。

## 4. 入口与界面

| 入口 | 位置 | 条件 |
|---|---|---|
| 添加家庭云 | 侧栏挂载右键菜单 → “添加家庭云” → 确认弹窗（不填任何凭证，不重新登录） | 只在天翼云盘**个人**挂载上出现；家庭云挂载本身、其他厂商的盘不显示 |
| 转存到个人云… | 文件右键菜单，在“移动到…”之后 | 只在家庭云挂载里、且能找到对应的个人云挂载时出现；多选时不出现（一次一个） |
| 家庭云容量 | 侧栏挂载卡片的容量条（与所有挂载同一处） | 家庭云挂载显示 `familyCapacityInfo` 的数字 |
| 同步任务 | 同步任务编辑器，源/目标下拉里直接选两个挂载 | 无特殊入口 |

通知规则（与全站一致）：成功走右上角 Toast；失败留在行内 error-box（添加弹窗、
文件浏览器的 `batchError`）。新挂载默认名是“个人挂载名（家庭云）”，同分组、同代理。

## 5. Mac 验证步骤（真账号）

**第 0 步：确认账号有家庭云空间。** 打开天翼云盘 App → 设置/容量，确认能看到
“家庭云”容量（或家庭云入口）。若看不到，**停止**：本功能无法真机验证，后续步骤
全部跳过，创建家庭云挂载时会报“该账号没有家庭云空间”（这句报错本身是对的，不算 bug）。
充值状态未确认（2026-12-02 用户说“暂时免费的，我待会充值”，至今没明确确认），
探针与验证都用小文件，不要用大文件上传类操作。

以下步骤默认第 0 步已通过（账号有家庭云空间），在 Mac 桌面版 v0.67.0 上做：

1. **创建家庭云挂载**：侧栏右键 mount 159（个人云挂载）→ “添加家庭云”→ 点“添加”。
   预期：不弹扫码/登录；新挂载出现，名字是“159 的名字（家庭云）”，同分组。
2. **浏览**：点进家庭云挂载，根目录能列出；进子文件夹、回根目录正常。
3. **容量**：家庭云挂载卡片的容量条显示家庭云的数字（与 App 里看到的家庭云容量对得上，
   不是个人云的 9.9 TB / 30.1 TB）。
4. **建文件夹 / 重命名**：在家庭云里建一个文件夹、改一次名，刷新后仍在。
5. **上传 / 下载**：传一个小文件（< 10 MB）到家庭云，再下载回来，比对内容一致。
6. **转存家庭云→个人云**：在家庭云里右键一个小文件 → “转存到个人云…”→ 在个人云
   根目录确认 → 成功 Toast；个人云根目录出现该文件。**冲突**：再转存一次同名文件，
   预期个人云里出现两个（保留双方），不是覆盖。
7. **同步个人云→家庭云**：新建同步任务，源=个人云挂载某小文件夹、目标=家庭云挂载，
   跑一次，文件出现在家庭云里（这是个人云→家庭云的唯一路径，见 §3）。
8. **同步家庭云→个人云**：反向任务跑一次，文件出现在个人云里。
9. **重授权不断链**：在设置里对个人云挂载“重新授权”（扫码）后，家庭云挂载仍能浏览
   （家庭密钥随个人会话一起刷新）；若提示重新扫码，家庭云挂载应标“需要重新扫码”
   而不是静默失败。
10. **Agent 分包**：桌面导出 Agent 任务包（含家庭云挂载的任务）→ 服务器 Agent 能跑，
    家庭云任务正常执行（分包里含家庭会话密钥）。
11. **无空间账号**（若有第二个无家庭云空间的 189 账号可试）：对它点“添加家庭云”，
    预期弹窗里出现“该账号没有家庭云空间，请先在天翼云盘 App 里确认已开通家庭云”，
    且不产生新挂载。

## 6. 已知缺口（未修，不装作已做）

- 真账号证据为 0：驱动与 App 层只有 mock 测试；容量、上传、转存、同步在真账号上
  均未跑过（见 §5）。
- 家庭云没有回收站列表/还原端点（与个人云同一结论，PC 协议无此端点），所以家庭云
  挂载的回收站视图不做；删除走同一批量 DELETE 任务（带 `familyId`），机制上与
  个人云一致（进回收站），但真账号未验。
- 家庭云没有分享、服务端搜索端点（与个人云 v1 同款缺口）；搜索走本地索引。
- 家庭云的 `familySessionKey` 刷新：个人云刷新链刷新时若服务端回了新的家庭密钥，
  驱动会写回（`refreshSessionWithRetry` 只在非空时覆盖）；若服务端刷新响应里根本不
  带家庭密钥，驱动保留旧值——旧值过期后挂载会标“需要重新扫码”，属预期行为。
- 一个账号只建一个家庭云挂载：第二次点“添加家庭云”会被拒绝（“该账号的家庭云已经
  添加过了”）。多家庭（一个账号多个家庭空间）暂不支持——`getFamilyList` 的选法
  只取一个，没给用户选家庭的入口。
