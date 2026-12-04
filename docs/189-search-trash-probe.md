# 天翼云盘搜索与回收站端点探针手册（2026-12-04）

> 结论先行，细节在后。VM 上没有 189 凭证，本手册的公开资料部分已查完；
> 标 **[待 Mac]** 的是必须用真账号（挂载 159）确认的部分。

## 0. 结论（给协调人）

| 问题 | 结论 | 决策 |
|---|---|---|
| 服务端搜索（全局关键词搜全盘） | **不存在可用的端点**。PC 协议（`api.cloud.189.cn`，ZyDrive 现用会话体系）没有任何搜索方法；网页版有两个“搜索形”调用，但都是**限定父目录**的列表加关键词过滤，不是全局搜索，且走另一套会话体系；其中一个在 2023 年被公开报过 HTTP 404 | **走本地索引**。189 已接在通用本地索引上，零代码改动（见 §1.3）。`SupportsSearch` 保持 `false`，不新建 `search.go` |
| 回收站列表 / 还原 / 清空 | **PC 协议不存在列表与还原端点**，只有彻底删除（`CLEAR_RECYCLE` 批量任务，常量已在 `batch.go:35`）。网页版有完整回收站 API 表面（列表/还原/彻底删除/清空），但**端点路径与请求参数在公开资料里查不到**，且走网页版会话体系，ZyDrive 的 PC 会话调不调得动未知 | **停，不接 `TrashLister`**。`SupportsTrashList` 保持 `false`，不新建 `trash.go`。不要为了做而做。等 §3 的 Mac 探针拿到真实请求形状后再定 |

工作量：本次探针结论下，搜索与回收站的实施工作量都是 **0**（无代码改动）；
若 Mac 探针确认了可用端点，后续工作量见 §4（搜索约 S、回收站约 S–M，
大头在第二套会话，不在三个方法本身）。

## 1. 搜索：探过什么

### 1.1 PC 协议：无搜索端点（已确认）

- 行为参照：OpenList `drivers/189pc`（本地快照 `~/workspace/research_notes/OpenList`，
  frozen main `ef02ff04`，与计划稿 §2 一致）。
- 全驱动 grep `search|recycle|trash`：唯一相关的是 `utils.go:284`
  `findFileByName(ctx, searchName, folderId, isFamily)`——它只是对**单个文件夹**
  分页拉 `listFiles.action`（`pageSize 10`），逐项精确比对文件名，没有关键词参数。
- `listFiles.action` 本身的参数（`getFilesWithPage`，`utils.go:246`）：
  `folderId / fileType / mediaAttr / iconOption / pageNum / pageSize / recursive /
  orderBy / descending`——**无 keyword/name 参数**。ZyDrive 的 `listFolder`
  （`cloud189.go`）照抄了这套参数，同样无搜索位。
- AList 网页版 189 驱动（快照 `drivers/189/`）同样无搜索方法。

### 1.2 网页版：两个“搜索形”调用，都不是全局搜索

#### (a) cloudpan189-go（tickstep/cloudpan189-api，Apache-2.0，已归档）

公开 API 表面（pkg.go.dev，不含源码实现）：

- `PanClient.FileSearch(param *FileSearchParam) (*FileSearchResult, *apierror.ApiError)`
- `FileSearchParam` = 嵌入 `FileListParam` + `Keyword string`
- `FileListParam` 字段：`FileId string`（文件夹 ID）`、MediaType、InGroupSpace bool、
  OrderBy、OrderSort、PageNum、PageSize`（默认 60）
- `FileSearchResult` 字段：`Data FileList、PageNum、PageSize、Path PathList、
  RecordCount`

关键点：**搜索必须带 `FileId`（父目录）**——这是“在某文件夹下按关键词过滤”，
不是全盘全局搜索。它实现不了 ZyDrive 的 `Searcher` 契约
（`Search(ctx, query) → []domain.Node`，全局、无父目录入参）。

端点路径与现状（**未确认，是 Mac 探针 S3 的目标**）：

- 唯一公开线索是该仓库 issue #7 下一条 2023-11-29 的用户评论：
  执行 `FileSearch` 返回 HTTP 404，body 里 `path: "/portal/v2/listFiles.action"`。
  即当时 `FileSearch` 打的是 `https://cloud.189.cn/portal/v2/listFiles.action`，
  且已 404。**2023 年之后该端点是否恢复、改名、改参，公开资料里没有答案。**
- 该客户端走网页版会话（`WebLoginToken`，portal Cookie），与 ZyDrive 的 PC 会话
  （`sessionKey/sessionSecret` + `accessToken`，见 `cloud189.go` 包注释）是两套体系。
  没有证据表明 PC 会话能调 `cloud.189.cn` 的 portal 端点。

来源：

- <https://pkg.go.dev/github.com/tickstep/cloudpan189-api/cloudpan>
- <https://pkg.go.dev/github.com/rigidgroup/cloudpan189-api/cloudpan>（fork，同一 API 表面）
- <https://github.com/tickstep/cloudpan189-api/issues/7#issuecomment-1831278118>

#### (b) gowsp/cloud189（Apache-2.0，网页版协议）

- `DriveApi.Search(parent File, fileType FileType, name string) ([]File, error)`
  （pkg.go.dev v0.6.4 `pkg` 包；实现在 `pkg/web/req_search.go`）。
- 同样是**限定父目录 + 类型 + 名称**的范围搜索，不是全局搜索（计划稿 §2 已记此结论）。
- 请求形状（方法/路径/参数/鉴权）在公开资料里查不到：pkg.go.dev 只给接口签名；
  计划稿注记 2026-12-02 查 GitHub main 的 contents API 时 `pkg/web` 路径返回 404，
  疑似 v0.7.0 重组了布局——探针入口须以当日布局为准。
- 同样是网页版会话体系，与 PC 会话不互通（未证实可互通）。

来源：

- <https://pkg.go.dev/github.com/gowsp/cloud189@v0.6.4/pkg>
- <https://pkg.go.dev/github.com/gowsp/cloud189@v0.6.4/pkg/web>

#### (c) OpenList 189pc：无服务端搜索，靠自建索引

- OpenList 的搜索是**自建索引**（database / Bleve / meilisearch 三种），不是调 189
  服务端搜索：索引页选索引 → 构建索引 → 全局查自家索引库。
  这与 ZyDrive“本地索引”决策是同一路线，佐证了“PC 协议无搜索可调，只能本地建索引”。

来源：<https://migrate-v3.openlist-docs-next.pages.dev/guide/advanced/search>

### 1.3 决策：走本地索引——189 已接上，零改动

通用本地索引与提供商无关，189 自动在内：

- 浏览即建索引：`internal/app/browse.go:56,86`，`Browse` 成功后无条件调
  `a.DB.UpsertNodes(mountID, ref, nodes)`——189 的每次 `List` 结果都会写进 `nodes` 表。
- 同步扫描顺手建索引：`internal/app/search.go` 的 `indexingProvider`（包住任意
  `storage.Provider` 的 `List`）+ `SetSearchIndexEnabled`（桌面启动时开，Agent 不开）。
- 查询：`SearchAll` 对不实现 `storage.Searcher` 的挂载自动走
  `cache.DB.SearchLocal(mountID, query, 50)`，并在结果组里标 `Source: "local"`、
  带 `IndexUpdatedAt`（索引新鲜度），UI 如实说“本地索引可能不全”。
- 兜底已有测试：`internal/app/search_test.go:278 TestSearchAllLocalOnlyProviders`
  覆盖“无服务端搜索的挂载走本地索引”这一路；189 与 S3 / 本地文件夹同属这一路。
- 局限（须如实告诉用户，不粉饰）：本地索引只含浏览过或同步扫描过的目录，
  没浏览过的深目录搜不到；搜的是文件名，不含文件内容。

因此：**不需要新建 `search.go`，不需要改任何索引接线文件。**
本次新增的唯一测试是 `search_trash_probe_test.go`，把“189 不实现 Searcher”
这一结论钉在代码里（见 §5）。

### 1.4 什么时候值得重开服务端搜索

同时满足以下三条才重开（缺一条都不做）：

1. Mac 探针 S1/S3 证实网页版搜索端点当前可用（非 404），且拿到完整请求形状；
2. 证实它是**全局**搜索（S1 里搜一个深层未浏览目录的文件能命中），或至少明确其
   范围语义后由用户决定接不接受“限定父目录”的搜索；
3. 解决会话问题：PC 会话能直接调该端点（S2），或用户拍板接受第二套网页版登录
   （新登录流 + 会话持久化，工作量另计，见 §4）。

## 2. 回收站：探过什么

### 2.1 PC 协议：无列表、无还原，只有彻底删除（已确认）

- 行为参照：OpenList `drivers/189pc`（同 §1.1 快照）。
- `grep recycle|trash` 全驱动命中只有两处，都是 `CLEAR_RECYCLE` 批量任务：
  - `utils.go:1775-1779`：批量删文件夹后，对同一批 `tasks` 再发一次
    `CreateBatchTask("CLEAR_RECYCLE", …)` + `WaitBatchTask`（即删进回收站后再彻底删除）；
  - `utils.go:1869-1879`（`Delete` 方法）：同款两步——`DELETE` 批量任务 → 
    `CLEAR_RECYCLE` 批量任务，同一 `taskInfos`（`{fileId, fileName, isFolder}`）。
- **没有**回收站列表方法、没有还原方法。`Restore`/`RESTORE` 在 189pc 全驱动零命中。
- ZyDrive 侧现状：`batch.go:35` 已有 `batchTaskClearRecycle batchTaskType =
  "CLEAR_RECYCLE"` 常量（与 `createBatchTask` / `waitBatchTask` 同形，可直接复用），
  但目前没有任何调用方——因为没有列表就拿不到可彻底删除的条目引用，
  接上也是死代码，所以本次不接线。

### 2.2 网页版：回收站 API 表面完整，但端点路径查不到、会话体系不同

cloudpan189-go 公开 API 表面（pkg.go.dev，两个 fork 一致）：

| 方法 | 签名 | 说明 |
|---|---|---|
| 列表 | `RecycleList(pageNum, pageSize int) (*RecycleFileListResult, error)` | 分页列回收站 |
| 还原 | `RecycleRestore(fileList []*RecycleFileInfo) (taskId string, err)` | 返回批量任务 id（异步任务，需轮询） |
| 彻底删除 | `RecycleDelete(familyId int64, fileIdList []string) error` | 删指定条目 |
| 清空 | `RecycleClear(familyId int64) error` | 清空全部 |
| （批量任务类型） | `BatchTaskTypeRecycleRestore BatchTaskType = "RESTORE"` | 还原是批量任务的一种，与 PC 的 `DELETE/MOVE/COPY/CLEAR_RECYCLE` 同族 |

响应形状（`RecycleFileListResult` / `RecycleFileInfo`）：

- 列表：`{fileList: [...], count, res_code, res_message}`
- 单条：`{id(int64), name, size（文件夹为 0）, md5, mediaType(int),
  pathStr（完整路径）, createDate(string), lastOpTime(string)}`
- **缺失字段**：无 `isFolder` 布尔（文件夹只能靠 `size == 0` + `mediaType` 推断，
  不可靠）；无删除时间（只有 `createDate` 创建时间与 `lastOpTime` 最后修改时间，
  ZyDrive 的 `TrashItem.DeletedAt` 只能拿 `lastOpTime` 凑，须在 UI 注明精度）。

未确认（**Mac 探针 T1–T4 的目标**）：四个方法的 HTTP 方法、完整路径、
请求参数名、鉴权方式（Cookie 名 / 是否可用 PC 会话）。pkg.go.dev 只给方法签名，
不给端点；GitHub 源码页本次 fetch 失败（网络错误），未拿到实现。

来源：同 §1.2(a) 的两个 pkg.go.dev 链接。

### 2.3 决策：停

- `TrashLister` 是三方法一体（`ListTrash` / `RestoreTrash` /
  `DeleteTrashForever`，见 `internal/storage/provider.go:239`）：
  没有列表就拿不到条目引用，还原与彻底删除无从谈起；只接后两个是死代码。
- 还原的批量任务类型 `RESTORE` 与 PC 批量任务同族，是个利好信号（见 §4），
  但它不能代替“列表端点存在”这一前提。
- 因此：**不新建 `trash.go`，不改 `batch.go`，不加 `batchTaskRestore` 常量，
  `SupportsTrashList` 保持 `false`。**`Delete`（移入回收站，
  `Caps.DeleteToTrash = true`）语义不变。

## 3. Mac 探针步骤（真账号 159，待用户/协调人执行）

前置：挂载 159 登录态正常；准备一个测试文件（例如根目录新建
`zydrive-probe-20261204.txt`，写几个字即可）；另备一个已删除进回收站的文件
（删测试文件即可，不要删真实文件）。

通用抓包法：桌面 Chrome 打开 <https://cloud.189.cn>（网页版，同账号登录）→
F12 → Network → 勾选 Preserve log → 做下面每一步操作 → 在请求列表里找到对应请求
→ 点开记下 **方法 / 完整 URL / Query String Parameters / Form Data /
Request Headers（只记 Cookie 名与 Authorization 有无，不贴 Cookie 值）/
Response（状态码 + JSON 结构，只贴字段名）**。不要在任何聊天记录或文档里贴
Cookie 值、token、sessionKey。

### S1. 网页版搜索：端点与范围语义（最重要）

1. 在网页版搜索框输入一个**根目录文件名**（如 `zydrive-probe`），回车，看结果。
2. 再搜一个**深层目录、且 ZyDrive 从未浏览过**的文件名（如 189 根目录下某子文件夹里的旧文件）。
3. Network 里找到搜索请求，记：方法、完整 URL（含 host：是 `cloud.189.cn` 还是
   `api.cloud.189.cn`）、参数名（`keyword`？`fileName`？`folderId` 有无？值是多少？
   搜深层文件时 `folderId` 是否还是根 `-11`）、分页参数、响应 JSON 的顶层字段
   （是否 `fileListAO`？每条是否含 `pathStr` / `parentId`？）。
4. 判定并记下：
   - 命中深层文件 → 可能是全局搜索；只命中当前目录 → 限定父目录的范围搜索；
   - URL 里是否含 `/portal/v2/listFiles.action`（是则与 2023 年 404 的是同一端点，
     说明它已恢复；不是则记下新路径）。

### S2. PC 会话能否调网页版搜索端点（决定是否要第二套登录）

1. 取 S1 记下的完整搜索请求，在终端用 `curl` 原样重放一次（浏览器 Network 里右键
   请求 → Copy as cURL），确认能复现结果。
2. 逐步去掉 Cookie 项重放，看最小鉴权集是哪些 Cookie（记 Cookie 名，不贴值）。
3. 再试一次：去掉全部 Cookie，只带 ZyDrive PC 会话的 `accessToken`
   （从 ZyDrive 设置页“导出会话”或协调人给的探针方式取，不要贴出 token 值），
   看返回 200 还是 401/403/302 跳登录。
4. 记结论：PC 会话直调成功 / 失败（状态码 + 是否跳登录页）。

### S3. `/portal/v2/listFiles.action` 现状直测

1. 在网页版登录态的浏览器地址栏（或 curl 带网页版 Cookie）请求
   `https://cloud.189.cn/portal/v2/listFiles.action` 加 S1 观察到的搜索参数。
2. 记状态码：200（已恢复）/ 404（仍死）/ 其他。

### T1. 回收站列表：端点与字段

1. 网页版打开回收站页（先确认 T0 的测试文件已在回收站里）。
2. Network 里找到列表请求，记：方法、完整 URL、参数（`pageNum/pageSize` 名与值）、
   响应 JSON（顶层字段；每条是否含 `id/name/size/md5/mediaType/pathStr/
   createDate/lastOpTime`；**有无 `isFolder` 字段、有无删除时间字段**）。
3. 若列表为空或请求 404/500，记下状态码与 body 的 `res_code/res_message`。

### T2. 还原：是否为 RESTORE 批量任务

1. 在回收站页勾选测试文件，点“还原”。
2. 记请求：方法、URL、参数（是否为 `/batch/createBatchTask.action` 且
   `type=RESTORE`？`taskInfos` 每项含哪些字段？）、随后有无
   `checkBatchTask` 轮询、最终状态码。
3. 去 ZyDrive 里确认文件已回到原位置。

### T3. 彻底删除单个条目

1. 再删一个测试文件进回收站，在回收站页对它点“彻底删除”（或删除按钮）。
2. 记请求：是独立端点还是 `CLEAR_RECYCLE` 批量任务？参数里 `fileId` 的形态
   （字符串还是数字？）。

### T4. 清空回收站

1. 回收站页点“清空回收站”（**确认回收站里只剩测试文件**，不要在有真实文件时做）。
2. 记请求：方法、URL、参数（`familyId` 有无？`taskInfos` 是否为空数组？）。

### T5. PC 批量 RESTORE 可行性（可选，需协调人排期，不建议用户手写签名请求）

- 前提：T2 已证实还原 = `type=RESTORE` 的批量任务。
- 方法：协调人给 ZyDrive 驱动加一次性探针钩子（或等 trash.go 落地后用 mock + 真账号），
  以 PC 会话对已在回收站的测试文件 id 发一次 `createBatchTask(RESTORE)` 并轮询，
  看是否 200 + `taskStatus 4`。
- 记结论：PC 批量 RESTORE 通 / 不通（状态码与 body 错误码）。

### 记录模板（每条探针填一份）

```text
探针编号：S1 / S2 / S3 / T1 / T2 / T3 / T4 / T5
操作：……
请求：METHOD https://host/path（Query/Form 参数名与示例值，禁贴 token/Cookie 值）
鉴权：Cookie 名清单 / Authorization 有无 / PC 会话直调结果
响应：HTTP 状态码 + JSON 顶层字段名 + 单条示例字段名（禁贴真实文件名以外的隐私内容）
结论：可用 / 不可用 / 范围是全局还是父目录 / 缺什么字段
```

## 4. 若 Mac 探针确认可用，后续接线（给协调人，不在本次做）

### 4.1 搜索（需同时满足 §1.4 三条）

- 新建 `internal/storage/providers/cloud189/search.go`：`Search(ctx, query)`，
  调 S1 确认的端点；返回的节点 `Ref` 填逻辑路径——若服务端只给 `pathStr`，
  直接用它；若只给 `id`，须像 `Stat` 一样用父链或 `getFileInfo` 反查路径，
  细节按 S1 响应形状定，不可编造。
- `internal/storage/providers/cloud189/cloud189.go` 的 `Caps()`：
  `SupportsSearch: false` → `true`。
- mock 测试：沿用 `mock189`（`auth_test.go:382 newMock189`）加搜索端点桩，
  覆盖：命中 / 空结果 / 分页 / 服务端 404 时不谎称成功。
- 预计工作量：S（端点本身小；若需第二套网页版登录，另加 M，含登录流与会话持久化）。

### 4.2 回收站（需 T1 拿到列表端点 + T2/T3 拿到还原/彻底删除形状）

- 新建 `internal/storage/providers/cloud189/trash.go`：
  - `ListTrash`：调 T1 端点，分页拉全；`TrashItem.Ref` 填 189 文件 id（字符串），
    `OriginalPath` 取 `pathStr`（无则 ""），`DeletedAt` 取 `lastOpTime` 解析
    （UI 须注明这是最后修改时间、非删除时间），`IsDir` 按 T1 字段定
    （有 `isFolder` 直接用；无则 `size == 0 && mediaType == 0` 推断并在注释里写明不可靠）。
  - `RestoreTrash`：PC 批量任务 `type=RESTORE`（T5 证实后）——需在 `batch.go`
    `batchTaskClearRecycle` 附近加一行
    `batchTaskRestore batchTaskType = "RESTORE"`，再经 `createBatchTask` +
    `waitBatchTask`；原父目录不存在时按 `TrashLister` 约定恢复到根并返回
    `restoredToRoot=true`（须先探明服务端在父目录不存在时的行为，T2 记下）。
  - `DeleteTrashForever`：复用已有 `batchTaskClearRecycle`（`batch.go:35`），
    `createBatchTask(CLEAR_RECYCLE, "", [{fileId, fileName, isFolder}])` +
    `waitBatchTask`——与 OpenList 189pc `Delete` 的第二步同形。
    （“清空回收站”若 T4 证实是无 `taskInfos` 的 `CLEAR_RECYCLE`，可另接，
    不在 `TrashLister` 契约内。）
- `cloud189.go` 的 `Caps()`：`SupportsTrashList: false` → `true`。
- mock 测试：`mock189` 加回收站端点桩，覆盖列表分页、还原成功、原父目录不存在
  回根、彻底删除、服务端错误不谎报成功。
- 预计工作量：S–M（列表/还原/彻底删除三方法 + 字段推断 + 真账号验证；若列表端点
  只能走网页版会话，另加 M，含第二套登录）。

### 4.3 不需要做的

- 本地索引接线：189 已在通用索引里（§1.3），不改 `browse.go` / `search.go` /
  `cache/nodes.go`。
- `docs/verification-matrix.md` / `docs/189-integration-plan.md` / 六处版本文件：
  本次不动，由协调人按探针结论统一更新。

## 5. 本次交付物

- 本文件：`docs/189-search-trash-probe.md`（新建）。
- `internal/storage/providers/cloud189/search_trash_probe_test.go`（新建）：
  钉住本次结论——189 `Provider` 不实现 `storage.Searcher` 与
  `storage.TrashLister`，`Caps().SupportsSearch` / `Caps().SupportsTrashList`
  均为 `false`，且 `batchTaskClearRecycle == "CLEAR_RECYCLE"`（未来彻底删除的
  接线点已存在）。若将来任一端点落地，改实现时须同步改此测试，不得让测试
  与实现静默脱节。
- 未新建 `search.go` / `trash.go`：按 §0 决策，两个端点都不具备可实施条件，
  新建文件只会是无法验证的空壳。
- 未改文件：`cloud189.go`、`batch.go`、`docs/verification-matrix.md`、
  `docs/189-integration-plan.md`、六处版本文件、其他已有驱动文件（按任务分工）。
