# ZyDrive 内置音乐播放器方案稿 v2

> 方案稿 v2，2026-12-03。v1（2026-12-03 上午）只覆盖最小音乐条；v2 按已确认的 UI 原型 v4（`docs/music-player-mockup.html`，OnePlayer 5.4 布局参考）重写范围：播放页两页式 + 歌词 + 待播拖拽 + 主题色 + 可视化 + VU 表样式。
>
> 引擎仍是视频播放器同一套（mpv 子进程 + IPC + loopback 代理 + 播放 token + 断点续播，Phase 1–3，v0.61.0 已推）。目标随 v0.62.0 发。

## 1. 目标与决策

- **引擎**：mpv 子进程，与视频同一个（`internal/player.Service`，同一套 spawn/IPC/状态机）。不引入第二个音频引擎，不链任何音频解码库进 ZyDrive 二进制（许可证与视频一致：子进程干净，Pro 不受影响）。
- **模式**：音频模式是同一 Service 的一个模式（`kind: video | audio`），不是第二个 Service。同一时间只活一个会话：播音频时正在播的视频停掉，反之亦然（与现在“一个 Service 一个 mpv 进程”一致，不改会话模型）。
- **控制面在 ZyDrive 里**：音频没有视频窗口，音乐条本来就该长在主窗口底部（Apple Music 那样）。这与视频的决策不矛盾：视频的焦点是 mpv 窗口，音频的焦点是 ZyDrive 窗口。zy-osc 脚本只用于视频，音频不加载它。
- **播放页**：点音乐条的封面/歌名（或 ⤢）展开全屏播放页——左页封面 + 控制，右页歌词 / 待播两个页签。播放页是主窗口里的一个视图（mygo 单窗口，没有第二个窗口），收起回到文件列表。原型 v4 已确认这个布局。
- **歌词进主版本**：v1 方案把歌词放 v2，demo 里歌词是右页的第一页签，改进 M1：同名 `.lrc` 发现 + 解析 + 行级同步（1 秒轮询）+ 自动滚动。逐字/平滑滚动（250ms）以后再说。
- **可视化**：✦ 打开，四种画面（频谱柱 / 封面环 / 极光 / VU 表），底部实时预览条点选，控制 4 秒自动隐藏、点画面呼出。数据来源是本方案最大的未定项，见 §9：mpv 的 JSON IPC **不给**音频电平与频谱（2026-12-03 实测核过，见 §9.1），走 ffmpeg sidecar（只在可视化打开时跑）。
- **VU 表播放器样式**：播放页 ··· 菜单可把左页封面换成双声道指针表，三种皮肤（暖光琥珀 / 深蓝夜窗 / 开盘银），参考电平默认自动。电平数据与可视化同一来源（§9）。
- **主题色**：每首歌一个主题色，贯穿整页（背景晕染、进度条、播放键、喜欢、页签、待播高亮）。v1 没有封面可取色，用专辑名哈希进固定调色板（确定性、可复现，见 §6）；封面提取（M3）之后改从封面取主色。
- **封面占位**：v1 不做内嵌封面提取（M3），但占位按原型 v4 的设计封面做：调色板渐变 + 大字歌名 + 歌手/专辑排版 + 噪点 + 反光 + 唱片纹。不是一张灰色音符图。
- **无缝衔接**：mpv 原生 gapless，播专辑不断气（`--gapless-audio=yes`，实施时以 `mpv --show-options` 核实默认值与取值）。
- **音量归一**：ReplayGain，v1 默认按单曲（`--replaygain=track`），设置里可切专辑/关（实施时核实选项名与默认值）。
- **媒体键**：macOS 播放/暂停/上下曲媒体键由 mpv 接（`--input-media-keys`，实施时核实默认行为，真机验）。
- **元数据**：标题/歌手/专辑等来自 mpv 的 `metadata` 属性（文件内嵌标签）；没有标签时回落文件名。封面 v1 不做（见 §6 与 §11）。
- **免费/Pro**：与视频播放器同一个未定事项（方案推荐免费，Air Explorer 前例 + 预览免费；用户未定）。音乐与视频同进退，不单独立项收费。

## 2. 现状与复用点

视频播放器已落地的东西，音乐直接复用，不重写：

| 已有（v0.60.0–v0.61.0） | 音乐怎么用 |
|---|---|
| `internal/player.Service`：spawn/IPC/状态机/播放列表/定时/410 恢复/Shutdown 杀进程 | 同一个 Service，加一个音频模式（§3） |
| `Deps.PlaybackURL` + loopback 代理 + 播放 token（24h TTL + 滑动续期 + 停止吊销） | 一字不改；音频 seek 同样走代理，Phase 3 的 Range 直通同样受益 |
| `playback_progress` 表（迁移 v58）+ `ResumeInfo`/`WatchList` | 同一张表；音频续播阈值不同（§8），不加字段 |
| `PlayerState` 轮询（App 1 秒 active / 5 秒 inactive） | 加 `kind`、`metadata`、`accent` 三个字段（§10），轮询节奏不变 |
| `NowPlayingBar`（视频正在播放条，仅状态展示） | 视频继续用它；音乐另做 `MusicBar`（§7，带完整控制） |
| 前端 `previewShared.ts` 的 `AUDIO_EXT`（mp3/m4a/wav/ogg/flac/aac） | 扩展到 mpv 能解的常用集（§5），后端 `isAudioFile` 与之一致 |
| `buildPlaylist`（同目录建队列，mpv 拥有列表） | 加 `isAudioFile` 分支（§5），其余逻辑不动 |
| 字幕/音轨/画面/章节/截图/A-B/逐帧/跳过片头 | 音频用不上，不接；音轨选择、音量、倍速、变速不变调、音频输出设备复用现有方法 |

现状的缺口（必须补的）：

- Service 没有模式概念：`spawnArgs`（`internal/player/mpv.go`）只拼视频参数；`observeProps`（`service.go`）15 个属性里没有 `metadata`；`PlayerState` 没有 `kind`/`metadata` 字段；`internal/player` 里没有任何 `metadata` 引用。
- 入口：现在音频文件在 PreviewOverlay 里走 webview `<audio>`（`PreviewOverlay.tsx` 的 `tier === 'audio'` 分支），双击/右键播的是视频路径（`contextMenu.ts` 的“用内置播放器播放”只对视频文件出现）。
- 可视化没有数据源：mpv 不给电平/频谱（§9.1），要新起一个 ffmpeg sidecar（§9.2）。

## 3. 架构

```
ZyDrive 主窗口（webview，mygo 单窗口）
  ├─ MusicBar（底部音乐条，kind=audio 时出现）+ NowPlayingPage（播放页，两页式）
  └─ NowPlayingBar（底部视频条，kind=video 时出现，两者互斥）
        │  DesktopService.Player*（bind.go，mygo 绑定；新增 PlayerPlayAudio）
        ▼
internal/player.Service（Go，桌面端独有；加 kind 模式）
  ├─ mpv 进程管理：spawn / quit / 崩溃检测 / 日志（复用）
  ├─ IPC 客户端：Unix socket + JSON 行协议（复用；observeProps 加 "metadata"）
  ├─ 播放状态机：当前文件、进度、播放列表、音轨表（复用）
  ├─ 断点续播存储：SQLite playback_progress（复用；阈值见 §8）
  ├─ 元数据：metadata 属性 → AudioMetadata（新增，§6）
  ├─ 歌词：.lrc 发现 + 解析 + 行同步（新增，§7.3）
  └─ 可视化分析器：ffmpeg sidecar，只在可视化打开时跑（新增，§9）
        │  播放 URL：loopback 代理（复用；Range 直通已接）
        ▼
internal/app.previewProxy（zydrive-preview://）
        │  mpv 子进程（无窗口）
        └─ mpv --input-ipc-server=<sock> --idle=yes --osc=no --vo=null
               --audio-display=no --force-window=no
               --gapless-audio=yes --replaygain=track <代理 URL>
```

### 3.1 mpv 发现与版本

复用 `findMpv`（设置路径 → PATH → 两 Homebrew 路径）与最低版本 0.36。mpv 未安装指引卡（Phase 3 已做）共用，文案不分视频/音频（“播放器需要 mpv”）。

### 3.2 音频模式启动参数

`spawnArgs` 加一个 `audio bool` 参数（或 Service 上一个 `kind` 字段，实施时选一种，保持调用点可读）：

- 音频模式：`--vo=null --audio-display=no --force-window=no --gapless-audio=yes --replaygain=track`；`--osc=no`，**不传 `--script`**（zy-osc 不加载）；`--hwdec`、`--screenshot-directory`、`--sub-auto` 这些视频参数不传；`--volume-max=130`、`--cache`、`--demuxer-max-bytes`、`--demuxer-readahead-secs`、`--title`、`--input-ipc-server`、`--idle=yes` 照常。
- 视频模式：保持 v0.61.0 原样不动。
- 实施时以 `mpv --show-options` 核实每个选项的准确名字与默认值（gapless、replaygain、input-media-keys 三个最要紧），写进代码注释，不凭记忆写死。

### 3.3 IPC

- 同一个 Unix socket、同一个 `ipcClient`、`request_id` 关联、每命令 5 秒超时（复用）。
- `observeProps` 加一项 `{16, "metadata"}`；`handlePropertyChange` 加 `case "metadata"`，把标签 map 存进内存态（不每次都问 mpv）。
- 其余观察项复用：`time-pos`、`pause`、`duration`、`playlist-pos`、`playlist`、`volume`、`mute`、`speed`。`track-list`（音轨表）与 `audio-device-list`（输出设备，现状是按需取的）复用；`chapter-list`、`sid`、`secondary-sid`、`fullscreen`、`ontop` 音频用不上，不观察也不展示。

### 3.4 状态机与会话切换

- 一个 Service、一个会话、一个 `kind`。`PlayerPlayAudio` 与 `PlayerPlay`（视频）都走同一个 `playAt`：进新会话前先停掉当前会话（现有 `stopSessionLocked`），再按 `kind` 拼启动参数。不存在“视频播着、音频同时播”。
- `end-file eof` → 下一首（复用 `handleEndFile`，循环三态逻辑与视频一致：关 = 停在末尾，全部 = 回第一首，单个 = 重播当前首）。
- `ExitReason` 文案分 kind：视频是“播放器窗口已关闭”，音频没有窗口，改成“音乐已停止”/“mpv 意外退出（退出码 N）”。`State()` 返回的 `exitReason` 按当前 kind 拼，`Stop()` 后照常为空。

## 4. 播放 URL 与 token

全部复用，不新增：

- `PlaybackURL`（Stat 后一律走代理，不走 DirectURL）+ loopback HTTP 服务 + 播放 token（24h TTL + 滑动续期 + 停止吊销 + 一次 410 恢复）。
- Gapless 的前提是下一首的 URL 已备好：`mintPlaylist` 现在就是 Play 时一次性全 mint（已知限制：上百首的目录会产生上百次 Stat+mint，视频与音乐共用这一限制，优化为按需 mint 是以后的事），所以 gapless 不需要额外工作。
- 音频文件普遍比视频小，seek 压力也小；Range 直通（Phase 3）照样生效。

## 5. 音乐队列

- **建队列**：播一首歌时，List 所在目录，按当前文件列表顺序取全部音频文件建成队列（与视频 `buildPlaylist` 同款逻辑，只把 `isVideoFile` 换成 `isAudioFile`）。
- **扩展名集**：前端 `AUDIO_EXT` 现有 6 个（mp3/m4a/wav/ogg/flac/aac），后端 `isAudioFile` 与之对齐并扩展到 mpv 能解的常用集：加 `opus`、`ape`、`alac`、`wma`、`dsf`、`dff`（实施时以 mpv/ffprobe 的解码表核对一遍再定稿，不要凭记忆加）。`previewShared.ts` 的 tier 判定与后端集合保持一致（一处改，两处同步，写进代码注释）。
- **归属**：与视频一致，mpv 拥有队列（`loadfile append-play`），ZyDrive 经 `playlist` 属性镜像。上一首/下一首、跳播（`playlist-play-index`）、随机、移除、清空全部复用现有方法（`Next`/`Prev`/`PlayIndex`/`Shuffle`/`RemoveFromPlaylist`/`ClearPlaylist`）。
- **拖拽改顺序**：待播页签里拖把手改顺序，走 mpv 的 `playlist-move` 命令（mpv 手册有此命令，实施时用 IPC 实测核实）；改完以 `playlist` 属性回读为准，前端不自己维护顺序。
- **时长列**：与视频一样的限制——mpv 的 `playlist` 属性不带时长，逐个探时长要多发请求。v1 队列里不显示时长（播过之后该项的时长由 `duration` 回填，与视频一致）；要全量时长是以后用 ffprobe/元数据缓存做的事，不在 v1。
- **专辑顺序**：队列按目录文件列表顺序，不按专辑/曲目号排。按标签排（专辑 → 碟 → 曲目号）是以后媒体库的事，不在 v1。

## 6. 元数据、封面与主题色

- **元数据**：`metadata` 属性是标签 map（常见键：`title`、`artist`、`album`、`track`、`date`、`genre`，各家写法不统一，实施时以真文件实测为准）。Go 侧解析成 `AudioMetadata{Title, Artist, Album, Track, Date, Genre}`，随 `PlayerState.metadata` 下发；缺哪个键就空着，前端显示时回落：无标题 → 文件名（去扩展名），无歌手/专辑 → 不显示那一行，不编假数据。
- **主题色（v1）**：没有封面可取色，用专辑名（无专辑名用文件名）哈希进一个固定调色板（8–10 个色，手工挑过、深色底上都够亮），同一首歌每次算出来同一个色，随 `PlayerState.accent` 下发。前端整页用这个色（背景晕染、进度条、播放键、喜欢、页签、待播高亮）。M3 封面提取之后改从封面取主色，哈希调色板退为无封面时的回落。
- **封面占位（v1）**：按原型 v4 的设计封面做——调色板渐变（用主题色 + 一个深色）+ 大字歌名 + 歌手/专辑排版 + 噪点 + 反光 + 唱片纹。纯前端画，不读文件字节。
- **封面提取（M3，不在 v1）**：mpv 没有“把内嵌封面字节交出来”的 IPC 命令；ZyDrive 要自己取就得按 Range 读标签头（ID3v2 在文件头、FLAC 图片在首个元数据块，MP4 的 covr 在 moov 里，moov 可能在文件尾），各家格式不统一，工作量不小。
- **云盘缩略图不顶用**：Drive/OneDrive 的缩略图接口给的是文件缩略图，不是内嵌专辑封面，不要拿来冒充封面。

## 7. UI（按原型 v4）

原型：`docs/music-player-mockup.html` v4。实现时逐项对照，通不过的不推。

### 7.1 MusicBar（主窗口底部迷你条）

只在 `kind=audio` 的会话存活时出现，与 `NowPlayingBar`（视频条）互斥。按 Apple Music 排布，一行里：上一首 / 播放 / 下一首 ｜ 封面（设计封面小图，播放中叠加跳动的均衡器小条）/ 标题·歌手 ｜ 时间 ｜ 歌词按钮 / 待播按钮 ｜ 展开（⤢） ｜ 音量滑条 + 百分比 + 静音。顶部一根细进度线（点按 seek）。点封面/歌名/⤢ 展开播放页；点歌词/待播按钮展开播放页并切到对应页签。

### 7.2 NowPlayingPage（播放页，两页式）

- **左页**：设计封面（大）+ 歌名/歌手·专辑 + 喜欢（♥）+ 进度条（悬停出圆点、悬停变粗；点右下角时间在剩余 / 总时长之间切）+ 上一首/播放/下一首 + 随机/循环（激活态下面一个小圆点）+ 音量滑条 + 百分比（图标按静音/小声/大声换）+ 输出设备按钮 + 可视化按钮（✦）。
- **右页**：歌词 / 待播两个页签。
  - 歌词页签：滚动歌词，当前行放大加粗，上下淡出（遮罩），跟着播自动滚到中间（§7.3）。
  - 待播页签：队列（序号 / 封面小图 / 歌名·歌手·专辑 / 时长），当前项高亮 + 跳动的均衡器小条；点一行跳播；拖把手改顺序（§5）；悬停 × 移除；清空保留正在播的。
  - 右页底部：音频输出设备按钮。
- **··· 菜单**：播放器样式（标准大封面 / VU 表）+ VU 表设置（参考电平自动）+ 查看专辑 + 分享这首歌（后两个 v1 只出菜单项，点后 Toast“演示”占位是不行的——用户可见处不许 mock：v1 要么接真功能，要么不画这两个菜单项；实施时定）。
- **VU 表样式**：左页封面换成双声道指针表（VU 表 + PEAK 灯 + 刻度数字 + 红区），三种皮肤（暖光琥珀 / 深蓝夜窗 / 开盘银），参考电平默认自动跟随每首歌响度（§9 的电平数据）。

### 7.3 歌词

- **发现**：播一首歌时 List 所在目录，找同名 + `.lrc` 的文件（与外挂字幕同款做法）；以后再接内嵌歌词（USLT/SYLT）。
- **解析**：`[mm:ss.xx]文本` 行解析，时间戳转秒；一行多时间戳的展开成多行；元标签（`[ti:]`、`[ar:]`）忽略；解析失败（不是 lrc 格式）就当没有歌词，不报错、不显示错行。
- **同步**：按 `time-pos` 对时间，行级同步 1 秒轮询够用；当前行高亮 + 自动滚到中间；点一行跳转到对应时间（`Seek`）。要做到逐字/逐行平滑滚动，轮询要提到 250ms（只在歌词页签打开时），那是 M3 的事。
- **没有歌词**：右页歌词页签显示空态（“没有找到歌词文件”+ 同名 .lrc 放在同一目录即可），不编假歌词。

### 7.4 入口与继续听

- **入口**：双击音频文件 → 播放（新建会话）；右键菜单“播放”（音频文件；视频文件仍是“用内置播放器播放”）；PreviewOverlay 里音频文件点播放 → 走音乐会话（替代现在 webview `<audio>` 的直播；`<audio>` 标签不再用于音频预览）；文件行上的 ▶ 按钮同样。
- **正在播放态**：文件列表里正在播的音频行标“正在播放”+ 跳动的均衡器小条（与视频一致）；`NowPlayingBar`（视频条）与 `MusicBar` 互斥，只出现一个。
- **继续听**：`WatchList` 返回的视频与音频混在一起，前端按扩展名分成“继续观看”与“继续听”两个区（后端不改 `PlayerWatchItem`，不加 `kind` 字段）；点一行即从断点续播（`PlayerPlayAt`）。
- **断点续播提示**：复用 `ResumePrompt` 组件（“上次听到 1:23”，按钮 [继续播放] [从头开始]，常驻行，不是 Toast 不是 Modal）。

## 8. 断点续播

- 同一张 `playback_progress` 表，不加字段（`mount_id` + `ref` 主键；视频与音频不会撞 ref，扩展名不同）。
- **阈值不同**：视频是 `position > 30 秒 且 < duration - 30 秒`；音频改成 `position > 10 秒 且 < duration - 10 秒`（歌短，30 秒门槛会漏掉一大半）。阈值按 `kind` 分支，写在 `progress.go` 里，前后端同值（前端 `ResumePrompt` 的显示条件与后端一致）。
- **看完判定**（`position >= duration * 0.95` 清行）与视频一致。
- **写**：播放中每 10 秒 + 暂停/seek/播完/Stop 时写（复用 `saveProgress`）。

## 9. 可视化：数据来源（本方案最大的未定项）

### 9.1 实测结论：mpv 不给电平与频谱

2026-12-03 在 VM（mpv 0.37.0）上实测：

- `mpv --list-properties` 里与音频相关的只有 `audio-bitrate`、`audio-params`、`audio-device`、`volume`、`mute` 等，**没有音量电平、RMS、峰值、频谱这四个属性中的任何一个**。
- mpv 的 `af` 滤镜里有 `astats`（时域统计：RMS/峰值）和 `ebur128`（响度），但它们的输出走 mpv 日志，不走 JSON IPC；`showspectrum` 是 A→V（音频变视频），要视频输出才能跑，与音频模式“无窗口”冲突。
- 结论：**正在播的那个 mpv 进程交不出可视化要的数据**，不要在 IPC 这条路上再花时间。

### 9.2 方案：ffmpeg sidecar（只在可视化打开时跑）

- **是什么**：可视化打开时，另起一个 ffmpeg 进程读同一首歌（同一个 loopback 代理 URL），只做分析不发声：
  - 电平：`-af astats=metadata=1:reset=10,ametadata=print:key=lavfi.astats.Overall.RMS_level:file=-`，stderr 里持续出 RMS/峰值（VU 表、极光、封面环脉动够用）。
  - 频谱：`-af showspectrum=s=64x16:mode=separate -f rawvideo -pix_fmt gray -`，每帧 64 列灰度 = 64 段频谱（频谱柱、封面环够用）。
  - 两个可以合进一个 ffmpeg 命令（一个 `-af` 链出两路，或起两个进程；实施时选简单可靠的）。
- **同步**：`ffmpeg -re` 按真实时间读；从当前 `time-pos` 起（`-ss <pos>`）；暂停时给 sidecar 发 SIGSTOP，恢复时 SIGCONT；seek / 切歌时重启 sidecar（可视化画面顿一下可以接受，播音不受影响）。sidecar 只画画面，与播音的 mpv 完全独立，sidecar 挂了只停画面、不停歌。
- **成本**：同一首歌要下两遍（播音一路 + 分析一路），只在可视化打开时花这个流量；关掉可视化立刻杀掉 sidecar。ffmpeg CLI 依赖：mpv 的 Homebrew 依赖里带 ffmpeg（`brew install mpv` 会一起装），**Mac 上核实 `which ffmpeg`** 再定稿；没有就提示装（与 mpv 未安装指引卡同一处）。
- **退路**：如果 sidecar 在 spike 里证伪（见 §9.3），M2 只上电平驱动的画面（VU 表 + 极光 + 封面环脉动，用 mpv 内置 `af=astats` 的日志解析兜底），频谱柱进 M3。

### 9.3 先做 spike（M2 动手前，半天）

1. 本地一个 flac/mp3：`ffmpeg -re -ss 10 -i <file> -af astats=metadata=1:reset=10,ametadata=print -f null -`，看 RMS 行是不是持续出、速率多少。
2. 同一个文件：`ffmpeg -re -ss 10 -i <file> -af showspectrum=s=64x16:mode=separate -f rawvideo -pix_fmt gray -` 读帧，确认 64 段能取出来。
3. 再走 loopback 代理 URL 跑一遍（Range 直通那路），确认云盘文件同样通。
4. SIGSTOP/SIGCONT 暂停恢复、seek 后重启，确认画面跟得上。
- 四步全过才写 M2 的可视化；不过就按 §9.2 的退路走，不硬上。

### 9.4 可视化 UI（spike 过后做）

- ✦ 打开：画面铺满播放页，底部一排实时预览（四个小画面都在动，点选切换）；控制条（歌名、进度、上下曲、关闭）4 秒不动自动隐藏，点画面呼出。
- 四种画面：频谱柱（64 段，峰值小横条缓缓回落）、封面环（封面进圆环，四周光柱随音乐跳动）、极光（颜色跟主题色走）、VU 表（与 §7.2 的 VU 样式同一套画法）。
- 画面与播音解耦：可视化卡住、sidecar 挂了，都只影响画面，播音继续。

## 10. 接口清单

```go
// internal/player/types.go
type AudioMetadata struct {
    Title  string `json:"title"`
    Artist string `json:"artist"`
    Album  string `json:"album"`
    Track  string `json:"track"` // "3/12" 原样
    Date   string `json:"date"`
    Genre  string `json:"genre"`
}
// PlayerState 新增：
Kind     string         `json:"kind"`     // "video" | "audio"
Metadata *AudioMetadata `json:"metadata,omitempty"`
Accent   string         `json:"accent"`   // 主题色，#rrggbb，§6
```

```go
// internal/player/service.go
PlayAudio(ctx, mountID, ref, dirRef string, resume bool) error // = playAt(kind=audio)
isAudioFile(name string) bool                                   // 与前端 AUDIO_EXT 对齐
MoveInPlaylist(from, to int) error                              // playlist-move，§5
// 其余复用：Play/PlayAt/Stop/Pause/Resume/Seek/Next/Prev/PlayIndex/
// Shuffle/RemoveFromPlaylist/ClearPlaylist/SetLoop/SetSpeed/
// SetVolume/SetMuted/SetAudioDevice/SetPitchCorrection/State/WatchList/ResumeInfo
```

```go
// internal/player/mpv.go
spawnArgs(..., audio bool, ...) // 音频模式拼 §3.2 的参数，不传 --script
```

```go
// internal/player/visualizer.go（新增，M2）
// sidecar 管理：Start/Stop/Pause/Resume/SeekTo + 帧解析（电平 + 64 段频谱）
// 对外只给两个读接口：Levels() (L/R RMS+Peak) 与 Spectrum() [64]float64
// 前端经 PlayerState 轮询拿（1 秒太粗——可视化要 100ms 级，见 §10.1）
```

```tsx
// frontend/src/components/MusicBar.tsx       音乐条（§7.1）
// frontend/src/components/NowPlayingPage.tsx 播放页两页式（§7.2，含 VU 样式切换）
// frontend/src/components/VisualizerView.tsx 可视化（§9.4，canvas 画）
// frontend/src/components/LyricsView.tsx     歌词页签（§7.3，可并进 NowPlayingPage）
// frontend/src/components/previewShared.ts   AUDIO_EXT 扩展（§5）
// frontend/src/App.tsx                      MusicBar + NowPlayingPage 挂载 + kind 分支
// frontend/src/components/FileBrowser.tsx    音频入口（双击/右键/▶）+ 继续听分区
// frontend/src/components/PreviewOverlay.tsx 音频 tier 改走音乐会话
```

### 10.1 可视化数据的推送频率

`PlayerState` 现在是 App 1 秒轮询（active）/ 5 秒（inactive），可视化要 100ms 级才顺滑，1 秒轮询不够。M2 二选一（spike 时定）：

- (a) 前端在可视化打开时单独开一个 100ms 的 `PlayerVisualizerState` 轮询（只问电平 + 频谱，不问整 State）；
- (b) 后端推（mygo 有没有推送通道，实施时查；没有就用 (a)）。
- 默认选 (a)，简单可靠；VU 表样式（§7.2）也走这条数据。

## 11. 分阶段与估算

- **Phase M1（3–4 天）**：音频模式进 Service（`kind` + 启动参数 + `metadata` 观察 + `isAudioFile` 队列 + `PlayAudio` 入口）+ MusicBar（§7.1）+ NowPlayingPage 两页式（§7.2，含歌词页签 §7.3、待播页签拖拽改顺序、主题色 §6、设计封面占位）+ 入口接线（双击/右键/PreviewOverlay）+ 断点续播（§8）+ 继续听分区。验收：播一张专辑，上下曲、seek、音量、歌词跟唱、待播拖拽都通，元数据对。
- **Phase M2（2–3 天）**：先做 §9.3 的 spike（半天）；spike 过了做可视化（§9.4，四种画面 + 预览条 + 自动隐藏）+ VU 表播放器样式（§7.2）+ ReplayGain、媒体键 + 前端对照原型 v4 核对 + 文档。验收：可视化四种画面都随音乐动，VU 指针摆，播音不受 sidecar 影响。
- 合计约 5–7 个有效工作日。目标随 v0.62.0 发。
- **M3（以后，不估算）**：封面提取（Range 读标签头，§6）+ 封面取主色（替代哈希调色板）+ 歌词平滑滚动（250ms）+ 内嵌歌词（USLT/SYLT）+ 按需 mint 播放列表 URL（与视频共用）+ 按专辑/曲目号排队列（媒体库的事）+ 频谱柱的退路（如果 M2 只上了电平驱动）。

## 12. 风险与未定事项

- mpv 选项名与默认值（gapless、replaygain、input-media-keys）以 `mpv --show-options` 为准，实施时逐项核实，不凭记忆写。
- **可视化数据源是最大风险**：mpv 不给数据（§9.1 已实测），ffmpeg sidecar 是 M2 的前提，spike（§9.3）不过就按退路走，不硬上；sidecar 的双倍流量只在可视化打开时产生，关了就停。
- Gapless 真机验：拿一张现场专辑/无缝专辑实测两首衔接处，确认不断气；mock 测不出来。
- 媒体键在 macOS 上是否与系统其他播放器抢焦点，真机验。
- `metadata` 各家标签写法不统一（有的写 `artist` 有的写 `ARTIST`，有的专辑名在 `album` 有的在 `ALBUM`），解析时大小写不敏感匹配，实测几张真专辑再定。
- `playlist-move` 以 IPC 实测为准（mpv 手册有此命令，VM 上 `--input-commands` 选项在 0.37 已不存在，改用 IPC 的 `command-list` 核实）。
- 免费/Pro 与视频同进退（§1），用户未定。
- 音频与视频共用一个会话：切台时当前会话停掉是既定行为（§3.4），不要在 M1/M2 里做“视频画中画 + 音乐后台播”这种双会话。
- ··· 菜单里的“查看专辑 / 分享这首歌”：v1 要么接真功能，要么不画，不要留点后只 Toast 的假按钮（§7.2）。
