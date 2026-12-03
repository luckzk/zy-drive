# 内置播放器设计：mpv 子进程 + IPC 控制

> 状态：方案稿（2026-12-02，用户拍板方向：内置、全格式、mpv 子进程 + IPC；ZyDrive 做控制条、字幕选择、播放列表、断点续播）。实施前须用户确认本方案。UI 原型：docs/mpv-player-mockup.html（浏览器直接打开可交互预览）。
> 2026-12-02 用户：功能要全，不要只做一部分——v1 范围包括循环、截图、章节、双字幕、字幕/音轨延迟、自动连播（见 §1、§6、§9、§10）。同日用户又要求再加功能：A-B 循环、逐帧、跳过片头、画面设置、字幕样式与上下句跳转、音频输出设备、变速不变调、窗口置顶、定时停止、视频信息、随机播放、列表移除/清空、继续观看（均已进原型 v2 与方案 v1）。同日用户：控制条放 ZyDrive 里有割裂感，要求功能做到播放器里面——改方案：mpv 窗口内用自研 Lua OSC 脚本画控制条（替代 mpv 自带 OSC），ZyDrive 只留断点续播提示、继续观看与正在播放条；libmpv 嵌窗仍不做（GPL 传染 Pro）。原型 v3 已按此改。
> 前置结论（2026-12-02 已与用户确认）：libmpv 链进同一二进制是 GPL，会传染 Pro（同二进制内 Pro 不能闭源、按设备卖授权的模式也卖不了）；libvlc 本体 LGPL 但解码插件大多 GPL，也不干净；mpv 当独立子进程拉起来（IPC 控制）则完全干净，Pro 照常闭源卖授权。见 §11。

## 1. 目标与非目标

**目标（v1）**
- 任意网盘里的视频都能在 ZyDrive 里播：mp4/webm/mov/m4v（浏览器能播的）与 mkv/avi/wmv/flv/rmvb（浏览器播不了的）同一入口，不再分“能播 / 播不了”两档。
- 播放控制条、字幕选择（内嵌 + 外挂 + 双字幕 + 延迟 + 样式 + 上下句跳转）、音轨选择（+ 延迟 + 输出设备 + 变速不变调）、播放列表（随机/移除/清空）+ 继续观看、章节、循环、A-B 循环、逐帧、跳过片头、画面设置、截图、定时停止、视频信息、窗口置顶、倍速、音量（最高 130%）、断点续播、播完自动下一曲，全部由 ZyDrive 的 UI 提供；画面在 mpv 自己的窗口里。
- 拖进度必须真 seek：10 GB 的文件拖到中间，不能从头重新下（见 §5 Range 直通）。
- token 过期不断播：播放中途直链/token 过期能自动恢复（见 §4）。

**非目标（v1 不做）**
- 画面嵌进 ZyDrive 窗口里（macOS 上这条路要链 libmpv，GPL 会传染 Pro；见 §11）。
- 转码：不做 ffmpeg 实时转 HLS。mpv 直放已覆盖全部格式，转码只剩“弱网降画质”一个收益，不值得。
- 音频文件：仍走现有应用内 `<audio>`；mpv 也能放音频，统一是后续项。
- 字幕在线搜索/下载（OpenSubtitles 之类）：只做同目录外挂字幕 + 内嵌字幕。
- 投屏（AirPlay/Cast）、画中画、弹幕。
- Agent 端播放：播放器只在桌面端；Agent 只跑同步任务。

**免费还是 Pro（待用户定，推荐免费）**：Air Explorer 的 Play 是免费功能；ZyDrive 的文件预览也是免费（v0.9.1）。播放器是文件管理器的基础能力，建议免费；Pro 以后再加的可以是“进度云同步”（但云同步整体已搁置，见设计稿 docs/cloud-sync-design.md）。

## 2. 总体架构

```
ZyDrive 主窗口（webview，mygo 单窗口）
  └─ 正在播放条（片名 + 进度 + 回到视频窗口 + 停止）+ 断点续播提示 + 继续观看
        │  DesktopService.Player*（bind.go，mygo 绑定）
        ▼
internal/player.Service（Go，桌面端独有）
  ├─ mpv 进程管理：spawn / quit / 崩溃检测 / 日志
  ├─ IPC 客户端：Unix socket + JSON 行协议（§3）
  ├─ 播放状态机：当前文件、进度、播放列表、音轨/字幕表
  ├─ 断点续播存储：SQLite playback_progress（§8）
  ├─ 字幕：列同目录字幕文件 → 下载到预览缓存 → sub-add
  └─ OSC 脚本：zy-osc.lua（go:embed 内嵌，启动时写临时文件交 --script）
        │  播放 URL：loopback 代理（§4）
        ▼
internal/app.previewProxy（zydrive-preview://）
  └─ Range 直通 → 各家驱动 OpenReadRange（§5）
        │  mpv 子进程（自己的窗口）
        └─ mpv --input-ipc-server=<sock> --idle=yes --osc=no --script=zy-osc.lua <代理 URL>
             └─ zy-osc 脚本在画面上画控制条与菜单（§3.6）
```

关键选择：
- **mpv 一个进程管一次播放会话**：点“播放”起一个 mpv，播完/点停止就退出；播列表时同一进程内换片（loadfile），不反复起进程。
- **控制面在播放器窗口里**：ZyDrive 自研 Lua OSC 脚本（`zy-osc`，见 §3.6）画控制条与菜单，跑在 mpv 进程内、画在视频画面上（鼠标移开自动隐藏，像 IINA/uosc 那样）；ZyDrive 的窗口不再画播放控制条，只留一条正在播放条（片名 + 进度 + 回到视频窗口 + 停止）。用户在 mpv 窗口按键盘（空格、方向键、f 全屏）也有效，状态经 property 观察回流到 ZyDrive 的正在播放条（§3.4）。
- **播前与播中分工**：播之前的选择留在 ZyDrive——点哪个文件播、断点续播提示、继续观看、建播放列表、下载外挂字幕；播之中的所有控制都在播放器窗口里。
- **播放一律走 loopback 代理**（§4），不直接把各家直链交给 mpv：直链有效期各家不同（Dropbox 4 小时、OneDrive 短、S3 预签名看 ZyDrive 设定、189 未知 G9），且 Google Drive 的下载链接还要带 Authorization 头、mpv 发不出来；代理统一处理鉴权与续期，恢复逻辑也只有一处。

## 3. mpv 子进程与 JSON IPC

### 3.1 发现与版本

- 找 mpv：`exec.LookPath("mpv")` + 常见 Homebrew 路径（`/opt/homebrew/bin/mpv`、`/usr/local/bin/mpv`）+ 设置里可填自定义路径（新增设置项“mpv 路径”，默认自动）。
- 版本检查：`mpv --version` 解析；最低 0.36（2023-01，用到的 IPC 能力都远早于它，设个底线即可），低于则提示升级。
- 找不到：播放入口不变成死按钮，点开给一张指引卡（`brew install mpv`，一行命令可复制 + mpv.io 链接）。v1 只认 mpv；VLC 兜底以后再说（VLC 的控制协议是另一套 RC/dbus，不共用）。

### 3.2 启动参数

```
mpv --input-ipc-server=<sock> --idle=yes --osc=no --sub-auto=no \
    --hwdec=auto --title=<文件名> --cache=yes \
    --demuxer-max-bytes=200M --demuxer-readahead-secs=60 \
    <代理 URL>
```

- `--idle=yes`：播完列表不退出，等 ZyDrive 的下一条指令；Stop 时 ZyDrive 主动 quit。
- `--osc=no`：关 mpv 自带的屏显控制器，换成 ZyDrive 自研的 zy-osc 脚本（§3.6），避免两套 UI。
- `--script=<zy-osc.lua 路径>`：加载自研 OSC 脚本；脚本文件由 Go 以 `go:embed` 内嵌，启动时写到 `$TMPDIR/zydrive-osc-<pid>.lua` 再传路径（mpv 只接受文件路径，不接受 stdin）。
- `--script-opts=zydrive-resume=<秒数>,zydrive-title=<片名>`：启动时把断点续播位置等一次性数据传给脚本（读法：Lua 里 `require 'mp.options'` + `read_options`）；脚本据此在开播时闪一句 OSD“已从 12:34 继续播放”。
- 默认按键保留（不设 `--no-input-default-bindings`）：空格暂停、方向键 seek、f 全屏、m 静音在 mpv 窗口里都能用，状态回流（§3.4）。
- `--sub-auto=no`：外挂字幕由 ZyDrive 显式 `sub-add`（文件在远端，mpv 也看不到同目录）；内嵌字幕不受影响。
- `--hwdec=auto`：macOS 走 VideoToolbox 硬解。
- 缓存两个数是起步值，Mac 真机测后再调（在线高码率 4K 的缓冲与 seek 手感）。
- stderr 接到 `/tmp/zydrive-mpv.log`（每次启动截断），排障用；正常播放不打扰用户。

### 3.3 JSON IPC 协议

- 传输：Unix socket，路径 `$TMPDIR/zydrive-mpv-<pid>.sock`（0600，退出时删除；注意 sun_path 长度上限，路径保持短）。
- 格式：换行分隔的 JSON。请求带 `request_id` 做关联；响应 `{"request_id": N, "error": "success"|"<原因>", "data": ...}`；事件是无 request_id 的 `{"event": ...}`。
- 常用命令（以 mpv 实际手册为准，接入时核对）：`loadfile`、`playlist-next`、`playlist-prev`、`playlist-play-index`、`seek`、`set_property`、`get_property`、`observe_property`、`sub-add`、`sub-remove`、`quit`。
- 常用属性：`time-pos`、`duration`、`pause`、`speed`、`volume`、`mute`、`fullscreen`、`sid`、`aid`、`secondary-sid`、`sub-delay`、`audio-delay`、`track-list`、`playlist`、`playlist-pos`、`chapter`、`chapter-list`、`media-title`、`video-format`、`hwdec`。
- 常用事件：`file-loaded`、`playback-restart`、`seek`、`end-file`（`reason`：`eof` / `stop` / `error` / `quit` / `redirect`）、`property-change`。
- Go 侧实现要点：一个 goroutine 专读 socket 行，按 request_id 分发响应、其余按事件回调；每个命令设超时（5 秒）；mpv 进程退出（`cmd.Wait` 返回）即认为会话结束，清理 socket 与 token，UI 回到未播放态。

### 3.4 状态同步

- ZyDrive 不在前端直接连 mpv：Go 服务是唯一 IPC 对端；前端只调 DesktopService + 轮询 `PlayerState`。
- 位置更新：Go 服务播放中每 1 秒取一次 `time-pos`（ticker），更新内存态；前端按现有轮询惯例（同步进度就是 10 秒一轮 poll，见 SyncJobs.tsx）以 1 秒一轮 poll `PlayerState`。1 秒粒度够画进度条，不用另建推送通道。
- 键盘/鼠标在 mpv 窗口的操作（空格暂停、拖 mpv 自己的进度条——没有，OSC 已关；方向键 seek）经 `pause` / `time-pos` 的 property-change 回流，ZyDrive 的控制条跟着变，不会出现两边状态打架。

### 3.5 生命周期与异常

- 点“播放”：若已有 mpv 会话，复用（`loadfile <新 URL> replace`）；没有则 spawn。
- Stop / 播完列表：quit mpv，删 socket，吊销播放 token（§4），清内存态。
- mpv 崩溃/被用户关掉窗口：`cmd.Wait` 收到退出，Go 服务清态，前端控制条消失，Toast 一句“播放器已退出”（不弹红错——用户自己关的是正常操作；崩溃才记日志）。
- ZyDrive 退出：必须杀掉 mpv 子进程（`cmd.Process.Kill` + Wait），不能留孤儿进程继续放声音。
- 挂载被删 / 文件被删：播放中收到挂载移除，Stop 并提示。

### 3.6 自研 OSC 脚本 zy-osc（控制条在播放器窗口里）

- **为什么不用 mpv 自带 OSC**：自带 OSC 只有播放/暂停、进度条、音量、全屏、上下曲，没有字幕菜单、章节、A-B 循环、播放列表这些；且样式是 mpv 默认的，改不了 ZyDrive 的样子。
- **脚本做什么**：在视频画面底部画控制条（鼠标移开 3 秒自动隐藏，移回出现；原型里常驻方便看），内容与原 PlayerBar 一致：播放/暂停、上下曲、跳过片头、循环、A-B 循环、逐帧、seek 滑条（带已缓冲段与 A-B 段）、时间、倍速、音量、字幕菜单、音轨菜单、画面菜单、章节菜单、列表、截图、置顶、定时、视频信息、全屏、关闭；播放列表抽屉从右侧滑出。画法是 mpv 的 ASS 绘制（`assdraw`），参考 uosc 的做法，但只实现 ZyDrive 需要的子集，不抄 uosc 的代码。
- **脚本的数据来源**：全部是 mpv 原生属性与命令——`track-list`（内嵌 + ZyDrive 已 sub-add 的外挂字幕都在里面）、`playlist`、`chapter-list`、`time-pos`/`duration`、`demuxer-cache-state`（已缓冲段）、`video-format` 等；选字幕/音轨、调速、调延迟、截图、循环全是 `set_property` / 命令。脚本不需要连回 ZyDrive——播放列表是 ZyDrive 建好后 `loadfile append-play` 推进 mpv 的，断点位置是启动时 `--script-opts` 传进去的，外挂字幕是 ZyDrive 下载好 `sub-add` 进去的。
- **ZyDrive 侧的配合**：Go 服务照常经 IPC 观察属性变化（暂停、进度、音轨/字幕切换）→ 更新正在播放条与断点续播存储；定时停止由 Go 服务做（读 `time-pos`，到点发 `pause`），不放进脚本，保持一处逻辑。
- **样式诚实说明**：ASS 绘制能画圆角矩形与文字，但精细度不如 webview——字体走系统 fontconfig（Schibsted Grotesk 未装时回落系统字体），菜单是脚本自己画的列表，不是原生控件；以 Mac 真机效果为准，原型里的深色菜单是目标样子，不是保证。
- **备选**：只开 mpv 自带 OSC（`--osc=yes`，不加载脚本）——实现零成本，但只有基础 transport，字幕菜单/章节/A-B/列表全没有；当作脚本出问题时的兜底开关（设置里留一个“使用 mpv 自带控制条”选项）。

## 4. 播放 URL 与 token

现状（internal/app/preview_proxy.go，已核实）：
- 代理支持 HTTP Range（`<video>` 能 seek），token 是 16 随机字节、TTL 10 分钟；过期后每次请求都返回 410 Gone（“link expired or unknown — open the preview again”）。
- 对预览这够用了（看一眼就走）；对播放不够：一部电影 2 小时，10 分钟后每个 Range 请求都 410，mpv 直接报错停播。

设计：
- **播放 token 单独发**：`PlayerURL`（新方法，区别于预览的 `PreviewURL`）mint 播放专用 token，TTL 24 小时；同时**滑动续期**——每次成功 lookup 把过期时间往后推 10 分钟（活跃播放永不过期，闲置 token 10 分钟后死）；Stop / 会话结束时显式吊销。
- **过期恢复**：mpv 播到一半报 `end-file` reason=`error`（或 seek 失败）时，服务先判定是不是 410（看 mpv 日志里的 URL 错误，或直接重 mint 后重试一次）：重 mint 一个新 token，用 `loadfile <新 URL> replace` 在上次位置续播（先 `seek` 到 last-pos 再放）。只自动重试一次，再失败就把错误原样报给用户，不循环。
- 播放 token 与预览 token 互不干扰：同一文件可以同时有一个预览 token 与一个播放 token；token 表加 `kind` 区分（preview / playback）与 `ref` + `mountID` 绑定；吊销只吊销自己的。

## 5. Range 直通（播放的前提，工作量大头）

现状（已核实，是 v1 必须修的缺口）：
- 代理的 ranged 读是**从头 discard**：`OpenRead(ref)` 从 0 开始读，`io.CopyN(io.Discard, rc, start)` 跳到 offset 再吐数据（preview_proxy.go 注释原话 "Discard to the offset (slow seek)"）。
- 10 GB 的文件拖到中间，等于先下载/丢弃 5 GB 再开始播；mpv seek 频繁（用户拖进度、mpv 自己为找关键帧 seek），这条路播视频不可用。

设计：新增可选接口（internal/storage/provider.go）：

```go
// RangedReader 由支持 HTTP Range 的驱动实现；代理优先用它，
// 不实现时回落到现有 discard 行为。
type RangedReader interface {
    OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error)
}
```

- 实现方式：各家驱动在已有的 HTTP GET 上加 `Range: bytes=<start>-<end>` 头——Google Drive（alt=media）、OneDrive（downloadUrl）、Dropbox（临时链接）、S3（预签名 GET）、pCloud（getfilelink）、189（直链）、Drime（R2 预签名）、Box（内容下载）都是标准 HTTP，逐家接；本地盘直接 `os.File.Seek`。
- MEGA：go-mega 是否支持 offset 读，实施时核实；不支持就回落 discard（MEGA 大文件 seek 会慢，写进已知限制）。
- 代理改动（preview_proxy.go `ServeHTTP`）：`lookup` 拿到 token 后，先断言 `RangedReader`，有则 `OpenReadRange(start, length)`，没有则走现有 discard 分支（并记一行日志，方便以后定位哪个盘 seek 慢）。
- 收益不只播放器：预览里拖视频进度也一样变快；属于顺带修。
- 验收：每个接了 Range 的盘，用一个 1 GB+ 文件从中间 seek，确认代理只传了请求的那段（看传输字节数 / 耗时，不从头下）。

> 完成状态（2026-12-02，v0.61.0）：10 家盘全部接上 `OpenReadRange`，**无回落**：本地（`Seek`）、Google Drive（`alt=media`）、OneDrive（`downloadUrl`，无 URL 时回落 Graph `…/content`）、Dropbox（POST `/2/files/download`）、S3（SDK `GetObject` 传 `Range`）、pCloud（`getfilelink`）、189（直链最终 GET）、Drime（R2 预签名直链，302 跟随后）、Box（`/files/{id}/content`）、MEGA（go-mega 按 chunk 取数 + `downloadReader.Seek`，字节范围写在 URL 路径里）。代理 ranged 请求优先走 Range，失败时回落 discard 并记一行日志（`preview: ref=…`）。真账号逐盘验证待 Mac（见 `docs/mac-verification-checklist.md` v0.61.0 一节）。

## 6. 字幕

- **内嵌字幕**：mpv 的 `track-list` 里自带（type=sub，含语言、标题、编码）；选择即 `set_property sid <id>`，`sid=no` 为关字幕。
- **外挂字幕**：mpv 看不到远端同目录，ZyDrive 自己做：
  1. 播一个视频时 List 所在目录，找同名（去扩展名）+ 字幕扩展名（`.srt` `.ass` `.ssa` `.vtt` `.sub` `.sup` `.smi` `.mks`）的文件；
  2. 经 `OpenRead` 下载到预览缓存（preview_cache.go，2 GB LRU 复用；单个字幕文件上限 50 MB——PGS 的 .sup 能很大，超了就跳过并在字幕菜单里注明）；
  3. `sub-add <本地路径>` 交给 mpv，成功后它出现在 `track-list` 里，与内嵌字幕同列。
- 字幕菜单：内嵌与外挂同列，标语言与来源（内嵌/外挂）；支持 `sub-delay`（±0.1 秒步进）、`secondary-sid` 双字幕（v1 就做，主副字幕各选一条）。
- ASS 特效字幕由 mpv 原生渲染，不用 ZyDrive 处理。
- 字幕文件随播放会话清理（Stop / 会话结束删临时文件；走预览缓存 LRU 的也可不主动删，写明一种即可）。

## 7. 音轨

- `track-list` 里 type=audio 的项，`set_property aid <id>` 切换；`audio-delay` 可调（v1 菜单里给 ±0.1 秒步进即可）。
- 多声道、DTS/Dolby 直通由 mpv 自己处理，ZyDrive 不干预。

## 8. 断点续播

- 存储：SQLite 新表 `playback_progress`（参照 internal/cache/migrate.go 的迁移方式，browse_state 是 v56 迁移先例），字段：`mount_id`、`ref`、`position_ms`、`duration_ms`、`size`、`mtime`、`updated_at`。主键 `(mount_id, ref)`。
- 写：播放中 Go 服务每 10 秒写一次 + 暂停/seek/播完/Stop 时各写一次（只写内存态里的最新值，不每次都问 mpv）。
- 读与失效：播一个文件前查表；`size` 或 `mtime` 对不上（文件换过）就丢弃当没看过。
- 续播提示：`position > 30 秒` 且 `position < duration - 30 秒` 时，在播放条区域（不是 Toast，Toast 会自己消失；也不是 Modal）出一行常驻提示：“上次看到 12:34”，按钮 [继续播放] [从头开始]，默认回车 = 继续播放；换片即消失。继续播放的实现：`loadfile` 后等 `file-loaded`/`playback-restart` 再 `seek <pos> absolute`（不要拼在 loadfile 参数里，时序不可靠）。
- 看完判定：`position >= duration * 0.95` 视为看完，清掉该行进度，下次播从头开始；同时播放列表里该项可标“已看完”（v1 可选）。

## 9. 播放列表

- 建表：播一个视频时，List 所在目录，按当前文件列表顺序取全部视频文件（扩展名集合与 previewShared.ts 的 `VIDEO_EXT` + `VIDEO_UNPLAYABLE_EXT` 一致）建成队列。
- 归属：**mpv 拥有播放列表**（`loadfile <url> append-play` 逐个追加），上一曲/下一曲原生可用；ZyDrive 经 `playlist` 属性观察镜像一份，用于画 UI。
- UI：播放条旁的列表按钮拉开抽屉：列出队列（文件名 + 当前项高亮），点一行即 `playlist-play-index <n>` 跳播；上一曲/下一曲按钮即 `playlist-next` / `playlist-prev`。时长列 v1 不做（mpv 的 playlist 属性不带时长，逐个探时长要多发请求）。
- 末尾行为与循环：播完一项自动下一曲（`end-file eof` → 下一项；最后一项播完按循环模式走：关 = 停在末尾并标“已播完”，全部循环 = 回到第一项，单个循环 = 重播当前项）。循环开关在播放条上三态切换（关 / 全部 / 单个）。
- A-B 循环：点两下设 A、B 点（`ab-loop`），在该段内循环；进度条里琥珀色一段标出 A-B 区；再点清除。
- 逐帧步进：`frame-step`，暂停态下一步一帧（25fps 一帧约 0.04 秒）。
- 跳过片头：播放条上的按钮，seek +85 秒（固定值 v1；可配置秒数以后再加）。
- 随机播放：`playlist-shuffle`，打乱当前队列；再点恢复原顺序。列表项悬停出现 × 可移除；清空保留正在播的；点文件行可把已移除的重新加入播放。
- 继续观看：列表抽屉第二页签，读 `playback_progress` 表，列出有进度的文件（名 + 看到哪 + 进度条），点一行即从断点续播。
- 定时停止：播完本集停，或 30 / 60 / 90 分钟后暂停；倒计时显示在定时按钮上。
- 视频信息：文件名、分辨率、视频/音频编码、帧率、码率、容器、大小、时长（mpv 各属性 + Stat）。
- 窗口置顶：mpv `ontop`，视频窗口保持在最前。
- 画面设置：亮度/对比度/饱和度/色调（mpv `brightness`/`contrast`/`saturation`/`hue`，-100…100）+ 旋转（`video-rotate`）+ 比例（`video-aspect-override`）。
- 字幕样式与上下句：`sub-font-size` 大小、`sub-pos` 位置；`sub-seek` 上一句/下一句跳转。
- 截图：播放条上的截图按钮调 mpv `screenshot`，存到 `~/Pictures/ZyDrive/`，成功后 Toast 一句路径。
- 章节：`chapter-list` 读出来放章节菜单，点一行即 seek 到该章；无章节的片子不显示章节按钮。
- 进度条带已缓冲段：浅绿一段表示 mpv 已缓存到的位置（`demuxer-cache-state`），与已播段区分。

## 10. 前端 UI 与入口

- mygo 是单窗口（cmd/desktop/main.go）；播之中的控制 UI 不在主窗口里，在 mpv 窗口内由 zy-osc 脚本画；主窗口只留正在播放条。
  - **控制条在 mpv 窗口里（zy-osc 脚本画的，§3.6）**：视频画面底部，鼠标移开 3 秒自动隐藏；内容：播放/暂停、上一曲/下一曲、跳过片头、循环（关 / 全部 / 单个）、A-B 循环、逐帧、seek 滑条（带已缓冲段与 A-B 琥珀段）、当前时间/总时长、倍速菜单（0.5 / 0.75 / 1 / 1.25 / 1.5 / 2）、音量滑条 + 百分比 + 静音（最高 130%，mpv `volume-max`）、字幕菜单（主字幕 + 第二字幕 + 字幕延迟 + 字幕样式大小/位置 + 上下句跳转）、音轨菜单（+ 音轨延迟 + 音频输出设备 + 变速不变调）、画面菜单（亮度/对比度/饱和度/色调 + 旋转 + 比例）、章节菜单、列表开关（抽屉从右侧滑出）、截图、窗口置顶（mpv `ontop`）、定时停止（播完本集 / 30 / 60 / 90 分钟）、视频信息、全屏（发 mpv `fullscreen` 属性）、关闭（Stop）。
  - **ZyDrive 主窗口只留三样**：① 正在播放条（主窗口底部细条：片名 + 进度 + 回到视频窗口 + 停止，不含任何播放控制）；② 断点续播提示（播前，见 §8）；③ 继续观看区（文件列表上方，见 §9）。文件浏览、右键菜单、PreviewOverlay 的播放按钮不变。
  - **PlaylistDrawer**：从 PlayerBar 拉开的右侧/底部抽屉（§9）。
  - **续播提示**：PlayerBar 上方一行（§8）。
  - **入口**：文件右键菜单“用内置播放器播放”；PreviewOverlay / PreviewPane 的视频区加一个播放按钮（播不了的档（mkv 等）也一样给这个按钮——这正是内置播放器的意义）；文件名双击行为不变（仍进预览/打开）。
- 状态轮询：PlayerBar 每 1 秒 poll 一次 `PlayerState`（位置、时长、暂停态、速度、音量、当前音轨/字幕 id、播放列表位置）；操作（暂停、seek、选字幕）调对应方法后不等轮询，乐观更新本地态（与同步进度轮询同一惯例）。
- mpv 窗口的键盘照常用（空格、方向键、f、m），状态回流（§3.4），两边不打架。

## 11. 为什么是这个架构（备选方案）

- **libmpv 链进 ZyDrive（cgo）**：画面能嵌进窗口，但 GPL 传染——同二进制里的 Pro 不能闭源、按设备卖授权的模式也卖不了。已排除。
- **libvlc 动态链接**：本体 LGPL 原则上能闭源，但解码插件大多 GPL，实际不干净；且多一套 C 绑定与插件分发。不选。
- **只做 ArtPlayer（网页播放器）**：小，但格式受浏览器限制，mkv 还是播不了；与本方案不冲突，可作以后“轻量预览”的升级（把裸 `<video>` 换成 ArtPlayer 得倍速与字幕 UI），不替代 mpv。
- **转码（ffmpeg 实时转 HLS）**：能让浏览器播 mkv，但要打包 ffmpeg、费 CPU、seek 复杂；mpv 直放已覆盖全部格式，转码只剩弱网降画质一个收益，v1 不做。
- **mpv 子进程 + IPC（本方案）**：Pro 干净（两个进程，不构成 GPL 衍生作品；只用用户自装的 mpv 时 ZyDrive 分发的 GPL 代码是零；以后捆绑 mpv 二进制也只需对 mpv 本身履行 GPL）；功能最全；工作量集中在 ZyDrive 一侧（服务 + UI），不碰原生窗口。

## 12. 内部接口（草案）

Go（`internal/player/` 新包，桌面端独有；Agent 不引用）：

```go
// service.go — 进程 + IPC + 状态机
type Service struct { /* mpv cmd、IPC 客户端、当前会话、播放列表、token */ }
func New(db *sql.DB, proxy *previewProxy, ...) *Service
func (s *Service) Play(ctx, mountID, ref string, resume bool) error
func (s *Service) Pause() / Resume() / Stop() error
func (s *Service) Seek(seconds float64) error
func (s *Service) SetSpeed(f float64) / SetVolume(v float64) / SetMuted(b bool) error
func (s *Service) SelectSubtitle(id string) / SelectAudio(id string) error
func (s *Service) SetSubtitleDelay(sec float64) / SetAudioDelay(sec float64) error
func (s *Service) Next() / Prev() / PlayIndex(n int) error
func (s *Service) SetFullscreen(b bool) error
func (s *Service) State() State // 位置、时长、暂停态、速度、音量、音轨/字幕表、播放列表、当前项
// ipc.go — socket 读写、request_id 关联、事件分发、超时
// subtitles.go — 列同目录字幕、下载到预览缓存、sub-add
// progress.go — playback_progress 读写、续播判定
// mpv.go — 发现 mpv（LookPath + Homebrew 路径 + 设置）、版本检查、spawn 参数
// osc.lua — 自研 OSC 脚本（go:embed 内嵌；启动时写 $TMPDIR 交 --script；只画控制条与菜单，不抄 uosc 代码）
```

DesktopService（internal/app/bind.go，参照 PreviewURL 的绑定方式）：`PlayerPlay(mountID, ref, resume)`、`PlayerPause/Resume/Stop`、`PlayerSeek`、`PlayerSetSpeed/Volume/Muted`、`PlayerSelectSubtitle/Audio`、`PlayerSetSubtitleDelay/AudioDelay`、`PlayerNext/Prev/PlayIndex`、`PlayerSetFullscreen`、`PlayerState`。

前端（frontend/src/components/，新增）：`PlayerBar.tsx`、`PlayerPlaylist.tsx`；`previewShared.ts` 的视频扩展名集合复用；文件右键菜单与 PreviewOverlay/PreviewPane 加播放入口。

## 13. 测试与验收

- 单元测试：IPC 客户端对一个假 mpv（测试里起一个讲 JSON IPC 的 Unix socket 服务）——命令/响应关联、事件分发、超时；`Str` 同款思路：拿真实 18 位 id 那种“照实测写”的方式，IPC 测试也照 mpv 的真实报文写。
- 集成测试（mock 驱动 + 假 mpv）：播一个文件走完 loadfile→file-loaded→seek→pause→字幕 sub-add→end-file eof→下一曲。
- Mac 真机验收（写进 docs/mac-verification-checklist.md，新增一节）：
  - 各家盘各播一个真文件：Google Drive（走代理 + Range）、OneDrive（直链盘也走代理）、189（直链寿命未知，播满 15 分钟 + 中途 seek，验证滑动续期与 410 恢复）、Drime、MEGA（Range 未接时 seek 慢是已知限制，先确认行为再定修不修）；
  - 拖进度到 1 GB+ 文件中间，确认代理只传了请求段（看耗时/流量，不从头下）；
  - mkv + 内嵌字幕 + 外挂 .ass 切换、音轨切换、倍速 2x、播一半关 ZyDrive（mpv 必须跟着退出，不留孤儿进程）；
  - 断点续播：播到一半 Stop，重播出现续播提示，继续播放回到同一位置；播完 95% 后重播不再提示；
  - 没装 mpv 的 Mac：入口给安装指引，不出现死按钮。
- 回归：预览（图片/PDF/文本/能播视频）不受影响；`make lint` 0 issues；`go test ./internal/...` 全过。

## 14. 分阶段与估算

- **Phase 1（2–3 天）**：`internal/player` 服务骨架 + IPC 客户端 + 播放/暂停/seek/停止 + 播放 token（滑动续期）+ 右键菜单入口 + PlayerBar 最小版（播放/暂停、进度条、时间、关闭）。验收：一个 mp4 从 Google Drive 播起来，能拖进度。
- **Phase 2（6–8 天）**：zy-osc 脚本（控制条 + 全部菜单 + 列表抽屉，替代原 PlayerBar 的 web 实现——PlayerBar 不做了，省约 1 天；脚本新写约 2–3 天）+ 播放列表（随机/移除/清空）+ 继续观看 + 自动连播 + 循环 + A-B 循环 + 逐帧 + 跳过片头 + 字幕（内嵌/外挂/双字幕/延迟/样式/上下句）+ 音轨（+ 延迟/输出设备/变速不变调）+ 画面设置 + 章节 + 截图 + 定时停止 + 视频信息 + 置顶 + 倍速/音量 + 断点续播（表 + 提示）。验收：播一集电视剧，控制条在 mpv 窗口里全可用，字幕切换、下一集自动续、断点续播。
- **Phase 3（3–4 天）**：Range 直通逐家接（§5）+ 410 恢复 + mpv 未安装指引 + 崩溃/退出清理 + Mac 真机验收 + 文档。Range 是工作量大头（10 家盘逐家验）。——已完成（v0.61.0）：10 家盘全接 Range，410 恢复 Phase 1+2 已做，指引卡 + 崩溃清理已做；Mac 真机验收待用户。
- 合计约 11–15 个有效工作日。用户决定 Phase 1+2（v0.60.0）与 Phase 3（v0.61.0）合并一次推 v0.61.0，v0.60.0 不单独发版。

## 15. 风险与未定事项

- mpv 没装：靠指引 + 设置里填路径；以后是否捆绑 mpv 二进制（要履行 mpv 自身的 GPL）另定。
- mpv 窗口与 ZyDrive 窗口是两个窗口：播的时候用户可能把 mpv 窗口找不着——mpv 启动时默认聚焦自己的窗口；PlayerBar 上给一个“显示视频窗口”按钮（发 `show-text`？不，用系统级把 mpv 窗口带到前台——macOS 上可用 `open`？v1 先不做，记为体验项）。
- `--wid` 嵌窗在 macOS 上不可靠，不依赖它；这也是本方案选子进程的原因之一。
- 字幕菜单里的语言名以 mpv `track-list` 的 `lang`/`title` 为准，缺失就显示“字幕 1/2…”。
- 4K 高码率在线播对网速要求高：缓冲参数（§3.2）按真机调；弱网降画质要转码，v1 不做。
- zy-osc 脚本的样式精细度不如 webview（ASS 绘制 + 系统字体），以 Mac 真机效果为准；mpv 不同版本的脚本 API 有差异，锁定最低版本 0.36 并在真机上验；脚本出问题时的兜底是设置里的“使用 mpv 自带控制条”。
- 免费/Pro 待用户定（§1 推荐免费）。
