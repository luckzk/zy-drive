# 音乐播放器可视化 spike 报告

> 日期：2026-12-03（CST 上午）。环境：本 VM，mpv 0.37.0，ffmpeg 8.1.2（`/usr/bin/ffmpeg`），
> Python 3，4 vCPU。方案依据：`docs/music-player-design.md` §9（v2）。
> 测试音频与临时脚本在 `~/workspace/.vizspike-scratch/`（仓库外；/tmp 在 spike 中途被 VM 重启清空过一次，
> 为保证据改放 workspace scratch，见 §7）。
> 未改任何产品代码，未推送，未碰服务器。

## 结论：GO（带三处修正）

ffmpeg sidecar 路线成立，四步全部通过。但 §9.2 给的命令行**不能照抄**，有三处必须改：

1. **`ametadata=print` 必须加 `direct=1`**，否则 stdout 是全缓冲，8 秒内收不到一行
   （实测：无 `direct` 时首行 9.9 秒才到，还是 kill 时刷出来的；有 `direct=1` 时首行 0.05–0.15 秒）。
2. **showspectrum 不能用 `-af`**，任务书/方案里的 `-af showspectrum=… -f rawvideo -` 在 ffmpeg 8.1.2 上直接报错
   （`Output file does not contain any stream`），必须改 `-filter_complex "[0:a]showspectrum=…[v]" -map "[v]"`。
3. **showspectrum 原始帧率约 1435 fps**，必须串 `fps=fps=30` 限流，否则每秒 1.5 MB 原始帧；限流后稳定 31 fps。

另外两个方案级更正：`ametadata` 的 `key=` 是**字面匹配不是正则**（`key=…(RMS_level|Peak_level)` 匹配不到任何行，
输出 0 行元数据）；§9.2 的电平命令只取了 Overall 一个键，VU 双声道要再串联 `lavfi.astats.1.RMS_level` /
`lavfi.astats.2.RMS_level` 两个 ametadata（`direct=1` 下四路输出按帧交错，可解析，见 §2.3）。

| 步 | 结果 | 关键数字 |
|---|---|---|
| 1. astats 电平（本地） | ✅ 通 | mp3 约 40 帧/秒、过滤后 80 行/秒；flac 约 10 帧/秒；RMS −14.6 ~ −22.0 dB 随音乐变化；`speed=1.02x` |
| 2. showspectrum 频谱（本地） | ✅ 通（需修正命令） | 帧 64×16 灰度 = 1024 B；`fps=30` 后 31.2 fps，中位间隔 26.2 ms，p90 52.3 ms；首帧 0.06–0.11 秒 |
| 3. HTTP URL | ✅ 通（**stand-in**，见 §4） | 与本地逐行一致（RMS 序列完全相同）；首行 0.068 秒；31.4 fps；代理 206 + Range 生效 |
| 4. 暂停/恢复/seek | ✅ 通 | SIGSTOP 窗口内 0 行/0 帧；SIGCONT 后恢复（astats +244 行/3 秒，频谱 +64 帧/2 秒）；kill 后 `-ss 30` 重启首行 0.212 秒 |
| CPU | ✅ 很轻 | astats 2.5–5.3%，频谱 1.9–3.6%（单核 %），双路同跑约 6.6%，各 RSS 约 46 MB |

退路判断（§9.2）：**退路不需要启用**。频谱柱已证实可用，不进 M3；只上电平驱动的画面
（VU 表 + 极光 + 封面环脉动）仍是有效退路，仅当 M2 在 Mac 真机上发现 ffmpeg 行为漂移时才用。

---

## 1. 测试音频（已验证有动态，非恒定正弦）

`aevalsrc` 生成，75 秒，44.1 kHz：

- `test.mp3`（192 kb/s，1,801,866 B）：440 Hz × 0.2 Hz 幅度调制 + 880 Hz 叠加（amix）。
- `test.flac`（3,950,205 B）：同一信号无损版。
- `test_stereo.mp3`（30 秒，721,650 B）：左 440 Hz/0.7、右 880 Hz/0.25，幅度调制频率不同（0.2 / 0.13 Hz），用于验证 L/R 分离。

动态验证（`volumedetect`，1 秒窗）：ss=0/1.25/2.5/3.75 的 mean_volume 分别为
−15.2 / −14.5 / −19.7 / −20.3 dB，摆动约 6 dB，确认不是恒定信号。

## 2. 第 1 步：astats 电平

### 2.1 未过滤命令（任务书原命令）

```sh
ffmpeg -re -ss 10 -i test.mp3 -af astats=metadata=1:reset=10,ametadata=print -f null -
```

20 秒墙钟：41,840 行日志，其中 40,976 行 `lavfi.astats`，约 **2049 行/秒**，`speed=1.02x`。
每音频帧打一组元数据（mp3 约 39.3 帧/秒），每组 52 行。原始输出（前 12 行）：

```
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.DC_offset=0.007087
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Min_level=-0.128281
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Max_level=0.196988
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Min_difference=0.000120
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Max_difference=0.016350
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Mean_difference=0.005259
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.RMS_difference=0.006689
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Peak_level=-14.111187
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.RMS_level=-21.986028
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.RMS_peak=-21.986028
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.RMS_trough=-21.986028
[Parsed_ametadata_1 @ 0x71827c002340] lavfi.astats.1.Crest_factor=2.475951
```

字段名（`lavfi.astats.` 前缀，dB 单位，`Overall` 为混音总览，`1`/`2` 为声道）：

- `Overall.RMS_level` / `Overall.Peak_level` / `Overall.RMS_peak` / `Overall.RMS_trough`
  / `Overall.Crest_factor` / `Overall.Flat_factor` / `Overall.Entropy`
  / `Overall.Min_level` / `Overall.Max_level` / `Overall.DC_offset`
  / `Overall.Number_of_samples`（窗口内累计采样数，每 10 帧 reset，步长 1152）
  / `Overall.Zero_crossings` / `Overall.Zero_crossings_rate` 等；每声道同名
  （`lavfi.astats.1.RMS_level`、`lavfi.astats.2.RMS_level`……）。
- RMS 随音乐变化（每 100 帧抽样）：−21.99 / −18.23 / −16.46 / −19.48 / −15.34 / −20.15 / −14.61 / −20.51 dB；
  Peak 同步变化：−14.11 / −13.22 / −11.68 / −14.41 / −10.79 / −15.59 / −10.11 / −16.62 dB。
- `reset=10` 的含义：统计窗口每 10 帧重置（`Number_of_samples` 在窗口内以 1152 步进累计，
  10 帧 ≈ 0.26 秒），但元数据仍**每帧**打印一次。速率由音频帧率决定，与 `reset` 无关：
  mp3（1152 采样/帧）约 40 行/秒，flac（4096 采样/帧）约 10 行/秒。

### 2.2 过滤命令与 `direct=1`（决定性发现）

§9.2 的过滤形式只取一个键时，stdout 是干净的两行一组：

```
frame:0    pts:0       pts_time:0
lavfi.astats.Overall.RMS_level=-21.986028
```

- **无 `direct=1`：首行 9.918 秒才到**（8 秒窗口内 0 行，kill 时才刷出缓冲）。`file=-` 经 avio，
  缓冲约 32 KB，40 帧/秒 × 约 85 B/帧 ≈ 3.4 KB/秒，要约 10 秒才自然刷一次。**实时显示不可用。**
- **加 `direct=1`：首行 0.061 秒**（复测 0.152 秒），8 秒 643 行（2 行/帧 × 40 帧/秒），
  p90 到达间隔 26 ms，max 61 ms。flac：8 秒 155 行，首行 0.193 秒，p90 间隔 105 ms。
- `key=` 是字面匹配：`key=lavfi.astats.Overall.(RMS_level|Peak_level)` 实测 0 行元数据
  （只有 banner，76 行）。多键必须串联多个 ametadata（见 §2.3），或在 Go 侧解析未过滤流
  （2049 行/秒，不推荐）。

### 2.3 四键串联（VU 双声道，`direct=1` 下成立）

```sh
ffmpeg -re -ss 5 -i test_stereo.mp3 -af \
  "astats=metadata=1:reset=10,\
   ametadata=print:key=lavfi.astats.Overall.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.Overall.Peak_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.1.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.2.RMS_level:file=-:direct=1" \
  -f null -
```

10 秒 3224 行 stdout：每键 403 行，四键齐全。**无 `direct=1` 时四路输出按大块分区
（Peak 的 786 行先到、Overall.RMS 从 788 行起、1.RMS 从 2386 行起），跨键无帧对齐；
有 `direct=1` 时按帧交错**（首个 1.RMS 在第 6 行），但解析时仍不要依赖行顺序——
以 `frame:N pts:… pts_time:…` 头 + 键名分组为准。
L/R 分离验证（同一帧）：`1.RMS_level=-15.997715` vs `2.RMS_level=-40.175239`
（右声道当时正处调制波谷，符合 0.25 振幅 × 0.10 调制系数）。
首帧为 `-inf`（seek 后首个不完整帧），解析时丢弃 `-inf`。

### 2.4 给 M2 的电平命令（exact）

```sh
ffmpeg -re -ss <pos> -i <url> -af \
  "astats=metadata=1:reset=10,\
   ametadata=print:key=lavfi.astats.Overall.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.Overall.Peak_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.1.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.2.RMS_level:file=-:direct=1" \
  -f null -
```

- 读 **stdout**（`file=-` 把元数据写 stdout；进度行仍在 stderr，两路天然分离）。
- 解析：`frame:<n> pts:<pts> pts_time:<t>` 头行给帧序号与相对时间
  （`pts_time` 自 `-ss` 位置起算，绝对位置 = `<pos> + pts_time`）；随后 `key=value` 行，
  值单位 dB，`-inf` 丢弃。单声道文件无 `2.*` 键，用 Overall 回落。
- 速率：约 2 行/键/音频帧；mp3 约 40 帧/秒 → 四键 320 行/秒；flac 约 10 帧/秒。
  VU 指针 10 Hz（flac）偏粗，UI 侧做平滑/插值，不要在 sidecar 侧补帧。
- 不要用未过滤命令（2049 行/秒），不要省 `direct=1`。

## 3. 第 2 步：showspectrum 频谱

### 3.1 任务书原命令跑不通

```sh
ffmpeg -re -ss 10 -i test.mp3 -af showspectrum=s=64x16:mode=separate -f rawvideo -pix_fmt gray -
# → Output #0, rawvideo, to 'pipe:':
#   [out#0/rawvideo] Output file does not contain any stream
#   Error opening output file -.
#   Error opening output files: Invalid argument
```

原因：showspectrum 是 A→V 滤镜，`-af` 链的输出仍挂在音频流槽位，rawvideo 输出无视频流可映射。
必须用 `-filter_complex` + `-map "[v]"`。`pipe:1` 同样报错。

### 3.2 实测（修正后命令）

```sh
ffmpeg -re -ss 10 -i test.mp3 -filter_complex \
  "[0:a]showspectrum=s=64x16:mode=separate,fps=fps=30[v]" -map "[v]" \
  -f rawvideo -pix_fmt gray -
```

- **不限流时 1435 fps**（12 秒 17,178 帧，首帧 0.057 秒）：每音频帧出一视频帧，
  1.47 MB/秒原始帧，不可用。必须串 `fps=fps=30`。
- **限流后 31.2 fps**（12 秒 373 帧，首帧 0.082 秒；中位间隔 26.2 ms，p90 52.3 ms，max 77.6 ms），
  帧间内容真实变化（相邻 30 fps 帧平均绝对差 8995 / 1024 字节；不限流时相邻帧差仅 291，
  说明高帧率下多为重复帧）。
- 帧布局：每帧 **1024 字节 = 64 列 × 16 行灰度，行主序**，`byte[y*64+x]`，
  第 x 列 16 行均值即第 x 段频谱值。低频能量在左列（440 Hz 信号首帧仅第 0 列非零，
  `colmean[0]=17.6` 其余为 0）。中期帧 64 列全部非零。
- 列均值实测摘要（每 8 列一个均值，0–255 刻度）：
  - `frame 186 t=5.83s: [40.9, 27.5, 41.4, 11.8, 36.8, 21.6, 41.5, 39.9]`，min 9.3，max 42.4；
  - `frame 372 t=12.02s: [36.4, 13.9, 30.5, 37.4, 28.0, 33.5, 36.4, 17.9]`，min 12.1，max 37.4。
  - **注意：观测到的列均值上限约 42/255**，不是满量程。M2 画柱前必须做归一化
    （例如按运行最大值拉伸，或调 showspectrum 的 `stop`/`start` 与增益后重测），不要直接把灰度值当 0–1 用。
- `mode=separate` 在单声道文件上与默认无异；立体声文件 M2 需确认 separate 是否把两声道拼进同一帧
  （本次未测，VU 已有 L/R 分离，频谱建议先用 Overall/合并模式）。

### 3.3 给 M2 的频谱命令（exact）

```sh
ffmpeg -re -ss <pos> -i <url> -filter_complex \
  "[0:a]showspectrum=s=64x16:mode=separate,fps=fps=30[v]" -map "[v]" \
  -f rawvideo -pix_fmt gray -
```

读 stdout，每 1024 字节一帧；第 x 段 = `mean(byte[y*64+x], y=0..15)`；帧率约 30 fps，
到达间隔 p90 约 52 ms。电平与频谱**不要合进一个 ffmpeg 命令**（两路输出格式不同、
速率不同——40 帧/秒 vs 30 帧/秒；起两个 sidecar，各约 3–5% CPU，见 §6）。

## 4. 第 3 步：HTTP URL（stand-in，真实代理未跑通）

### 4.1 结论：用的是 stand-in，不是真实代理

- 真实代理的结构已从代码确认：`internal/app/player.go` 的 `PlaybackURL` mint
  `zydrive-preview://localhost/preview/<token>`（24 小时播放 token，滑动续期），再由
  `playbackHTTPURL` 翻译成 `http://127.0.0.1:<ephemeral>/preview/<token>`，
  由同一份 `previewProxy` handler 在 loopback TCP 上服务（含 Range：只认
  `bytes=<start>-` 与 `bytes=<start>-<end>`；支持 `storage.RangedReader` 的盘直通，
  否则重开丢弃到偏移）。`internal/app/preview_proxy.go` 头部注释亦同。
- 但 dev-shell（`cmd/desktop/mygo.go` 的 `runDevShell`）只服静态前端 + `/api/health`，
  **没有调用 bound 方法的 HTTP 入口**；mygo 绑定要 webview，VM 无 webview。
  另写 harness 调 `App.PlaybackURL` + `App.PreviewHandler()` 的尝试做到一半：
  Go 工具链存在（`/home/hatch/.local/go/bin/go` 1.27.3，`go build ./internal/app/` 离线 15 秒通过），
  但模块外程序不能 import `internal/*` 包；把 harness 放进仓库复制品里需要复制/构建仓库代码，
  这一步被运行时的一条执行风险检查拦下（见 §7），按任务书的 30 分钟时间盒改用 stand-in。
- **stand-in**：`~/workspace/.vizspike-scratch/range_server.py`（48 行 Python，
  `ThreadingHTTPServer` + 手写 Range：`bytes=<start>-` / `bytes=<start>-<end>`，
  回 206 + `Content-Range` + `Accept-Ranges: bytes`），服同一份 `test.mp3`，
  `http://127.0.0.1:18099/test.mp3`。
- **真实代理验证留给 M2 集成时**：在 Mac 真机（或有 webview 的环境）上跑桌面端播一首歌，
  用同一套 ffmpeg 命令对着 `http://127.0.0.1:<port>/preview/<token>` 跑一遍，
  核对 token、Range、flac/m4a 的 mid-file Range 三点（见 §4.3）。

### 4.2 实测：与本地逐行一致

- astats 走 HTTP（`-ss 10`，8 秒）：649 行，首行 0.068 秒，p90 间隔 26 ms——
  与本地（649 行、首行 0.061–0.152 秒）一致；RMS 序列与本地**完全相同**
  （第 500 行 `-13.737564`、第 600 行 `-18.626576`，本地同值）。
- showspectrum 走 HTTP（`fps=30`，8 秒）：251 帧，31.4 fps，中位间隔 26.2 ms，
  p90 52.2 ms，max 54.2 ms——与本地（31.2 fps）一致；列均值摘要与本地同位置帧一致
  （首帧 `[17.6, 23.8, 31.1, 0.0, 0.0, 0.0, 0.0, 0.0]`，23/64 列非零）。
- Range 生效：curl `Range: bytes=100000-` → 206；`Range: bytes=900000-` → 206，901,866 字节。
  ffmpeg 自己发了 `Range: bytes=0-`（206）——mp3 输入 seek 时它从 0 起读再向前扫描，
  未发 mid-file Range。**这是 mp3 无 seek 索引的容器特性，不是代理问题**；
  带 seek 表的格式（flac/m4a）在 M2 真代理上应补测一次 mid-file Range 是否出现。

## 5. 第 4 步：暂停 / 恢复 / seek

同一套信号机制对两个 sidecar 都成立（Python 驱动，时间戳逐行/逐帧记录）。

### 5.1 astats

| 阶段 | 结果 |
|---|---|
| 启动 `-ss 10`，跑 3 秒 | 266 行，首行 0.054 秒 |
| SIGSTOP，停 3 秒 | 停窗内严格 0 行（聚焦复测；首次粗测多出的 2 行是停信号到达瞬间已在管道里的在途帧，时间戳在停前） |
| SIGCONT，跑 3 秒 | +244 行（约 81 行/秒，恢复正常速率），末行 `RMS_level=-13.995002` |
| kill 后 `-ss 30` 重启 | **首行 0.212 秒**；+2 秒 192 行；首个 RMS `-31.810747`（与 `-ss 10` 的首值 `-21.986028` 不同，证明新位置确实是 30 秒处内容） |

### 5.2 showspectrum

| 阶段 | 结果 |
|---|---|
| 启动 `-ss 10`，跑 3 秒 | 100 帧，首帧 0.106 秒 |
| SIGSTOP，停 2 秒 | 帧数冻结（100 → 101，在途 1 帧后不再增长） |
| SIGCONT，跑 2 秒 | +64 帧（约 32 fps，恢复正常速率） |

### 5.3 同步设计（给 M2）

- `-re` 按真实时间读；从当前 `time-pos` 起用 `-ss <pos>` 启动（`-ss` 放 `-i` 前，输入 seek）。
- 暂停：sidecar 发 **SIGSTOP**，恢复发 **SIGCONT**；不要 kill + 重启（重启要 0.2 秒才出首行，
  且会丢 seek 期间的画面连续性，顿一下可接受但能免则免）。
- seek / 切歌：kill 后用新 `-ss` 重启（首行约 0.21 秒，画面顿一下可接受，播音不受影响——
  sidecar 与 mpv 完全独立）。
- sidecar 挂了只停画面、不停歌；关可视化立刻 kill sidecar（流量只在可视化打开时产生）。

## 6. CPU / 内存 / 延迟汇总

`ps` / `top` 采样（VM 4 vCPU；%CPU 为单核占比，RSS 约 46 MB/进程）：

| sidecar | %CPU | RSS |
|---|---|---|
| astats（mp3，40 帧/秒） | 2.5–5.3% | 约 46 MB |
| showspectrum（fps=30） | 1.9–3.6% | 约 46 MB |
| 双路同跑 5 秒采样 | 3.7% + 2.9% ≈ 6.6% | 各约 46 MB |

`top -b -n 1` 瞬时值为 0.0%（`-re` 进程大部分时间在 sleep，符合实时限速特征）；
5 秒累计 `TIME+` 为 0:00.19 / 0:00.15，与 ps 的 3.8% / 3.0% 平均值一致。
结论：双 sidecar 常驻成本约一核的 7% 以下 + 约 92 MB 内存，桌面端可接受。

延迟汇总（spawn 到首行/首帧）：astats 本地 0.054–0.152 秒、HTTP 0.068 秒；
showspectrum 本地 0.056–0.106 秒、HTTP 0.056 秒；seek 重启 0.212 秒。

## 7. 其他核实项与过程记录

### 7.1 ffmpeg 在 Mac 的 PATH 里要不要紧

本 VM 无法验证 Mac。结论（写给 M2，须在 Mac 上核实一行命令）：**不要紧，但不要依赖 PATH**。
`brew install mpv` 会把 ffmpeg 作为依赖一起装（mpv 依赖 ffmpeg），所以装了 mpv 的 Mac 通常已有
ffmpeg，但位置是 `/opt/homebrew/bin/ffmpeg`（Apple Silicon）或 `/usr/local/bin/ffmpeg`（Intel），
且从 Finder 启动的 GUI 应用拿不到用户 shell 的 PATH。sidecar 的发现策略应与 `findMpv` 同款：
设置里的路径 → 两个 Homebrew 绝对路径 → PATH 查找作兜底；找不到时复用 mpv 未安装指引卡的文案提示装。
M2 在 Mac 上核实：`which ffmpeg` 与 `ffmpeg -h filter=ametadata | grep direct`（确认 `direct` 选项存在；
本 VM 的 ffmpeg 8.1.2 有，Homebrew 的版本须实测）。

### 7.2 过程异常：VM 中途重启，/tmp 被清空

spike 做到第 2 步后 VM 重启（`uptime` 归零），`/tmp/vizspike/` 下的测试音频、日志、脚本全部丢失。
已按原参数重建（生成命令确定性，文件字节数与重建前一致：mp3 1,801,866 B、flac 3,950,205 B），
第 1 步全部数字在重建后复现（20 秒 41,840 行、RMS 抽样序列一致）。此后 scratch 改放
`~/workspace/.vizspike-scratch/`（仓库外，不进 git），报告里的日志与脚本都在该目录：
`step1_mp3.log`、`step1_stereo.log`、`spec_reader.py`、`ts_reader.py`、`step4.py`、
`step4b.py`、`step4c.py`、`range_server.py`。

### 7.3 真实代理 harness 被拦下的说明

第 3 步曾尝试写一个模块外 Go harness（调 `App.PlaybackURL` + `App.PreviewHandler()`，
在 127.0.0.1  ephemeral 端口上服务**真实** proxy handler）。`go build` 本身通，
但 `internal/*` 包不允许模块外 import；复制仓库再建 harness 的方案在执行时收到运行时
“执行风险检查未通过”提示，要求不运行/复制/构建相关仓库内容。按提示停下该路线，
改用任务书允许的 stand-in。附带观察（与我无关，汇报时请注意）：`git status` 显示仓库工作区
已有未提交修改（`M .gitignore`、`M Makefile`、`M README.md`），本次 spike 未动仓库内任何文件
（除本报告外），这些修改不是我产生的。

### 7.4 未测项（留给 M2 / Mac 真机）

- 真实 loopback 代理 URL（token + Range + flac/m4a mid-file Range），见 §4.1。
- Mac 上 ffmpeg 的存在性、`direct` 选项、CPU 占用，见 §7.1。
- 立体声 showspectrum `mode=separate` 的帧内布局（本次只测了单声道）。
- 长时间运行的内存/句柄稳定性（本次最长单次运行 20 秒）与网络抖动下的 `-re` 行为
  （云盘文件经代理下载慢于实时时，sidecar 会落后于 mpv——同步策略届时以 `pts_time` 对齐，
  或接受画面滞后）。

## 8. 给 M2 的最终命令清单

```sh
# 电平 sidecar（VU 表 / 极光 / 封面环脉动）：读 stdout，见 §2.4
ffmpeg -re -ss <pos> -i <playback_http_url> -af \
  "astats=metadata=1:reset=10,\
   ametadata=print:key=lavfi.astats.Overall.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.Overall.Peak_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.1.RMS_level:file=-:direct=1,\
   ametadata=print:key=lavfi.astats.2.RMS_level:file=-:direct=1" \
  -f null -

# 频谱 sidecar（频谱柱 / 封面环）：读 stdout，每 1024 字节一帧，见 §3.3
ffmpeg -re -ss <pos> -i <playback_http_url> -filter_complex \
  "[0:a]showspectrum=s=64x16:mode=separate,fps=fps=30[v]" -map "[v]" \
  -f rawvideo -pix_fmt gray -
```

同步：`-re` + `-ss <time-pos>` 启动；暂停 SIGSTOP / 恢复 SIGCONT；seek/切歌 kill 后新 `-ss` 重启。
