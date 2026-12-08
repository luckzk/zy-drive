-- zy-osc.lua -- ZyDrive 自研 mpv OSC（控制条在播放器窗口内）
--
-- 原创脚本：为 ZyDrive 内置播放器（mpv 子进程方案）从零编写，未复制
-- uosc 或任何现成 OSC 脚本的代码。实现思路参考了 uosc 这类脚本的通用
-- 做法（ASS 绘制 + 自记命中矩形 + 鼠标移开自动隐藏），具体绘制、布局、
-- 菜单与交互逻辑均为本文件原创。
--
-- 依赖的 mpv Lua API（mpv >= 0.36）：
--   mp.get_property / get_property_native / get_property_number / bool
--   mp.set_property(_number/_bool/_native), mp.command / commandv
--   mp.observe_property, mp.register_event, mp.add_periodic_timer
--   mp.add_key_binding, mp.create_osd_overlay("ass-events")
--   mp.options.read_options, mp.osd_message, mp.get_time
--   assdraw（require "mp.assdraw"）：ass_new / new_event / pos / an /
--   append / draw_start / draw_stop / round_rect_cw / circle_cw
--
-- 启动方式（Go 侧，见 docs/mpv-player-design.md §3.2/§3.6）：
--   mpv --osc=no --script=<本文件> \
--       --script-opts=zydrive-resume=<秒数> \
--       --volume-max=130 --screenshot-directory=$HOME/Pictures/ZyDrive
-- 与 Go 的唯一通信通道是 user-data 属性：
--   脚本写 user-data/zydrive/timer（"off" | "episode" | "<秒数>"）；
--   Go 每秒轮询并执行定时，把倒计时写回 user-data/zydrive/timer-left，
--   脚本读它显示在定时按钮上。脚本不连 socket、不调 Go、不读数据库。
--   Go 还可能写 user-data/zydrive/done（已看完的 playlist 下标 JSON 数组），
--   脚本只读它，在抽屉行里画“已看完”徽标；属性不存在时当作空。
-- 其余数据全部来自 mpv 原生属性/命令（track-list、playlist、
-- chapter-list、time-pos、duration、demuxer-cache-state、video-params、
-- file-size、audio-device-list 等）。
--
-- UI 对照 docs/mpv-player-mockup.html 原型 v3：深色半透明底 + 白字 +
-- 绿 #56E16C 强调；字体走系统 fontconfig，不假定任何字体已装。

local assdraw = require "mp.assdraw"
local options = require "mp.options"
local utils = require "mp.utils"

----------------------------------------------------------------------
-- 启动参数
----------------------------------------------------------------------
-- read_options 会去掉 "zydrive-" 前缀并把 - 转 _，所以表里的键是 resume
--（命令行 --script-opts=zydrive-resume=754 读进来就是 opts.resume）。
local script_opts = { resume = 0 }
options.read_options(script_opts, "zydrive")
local RESUME_POS = tonumber(script_opts.resume) or 0

----------------------------------------------------------------------
-- 常量
----------------------------------------------------------------------
local GREEN      = "56E16C"  -- ZyDrive 品牌绿（原型）
local GREEN_DK   = "48CC5D"
local AMBER      = "F59E0B"  -- A-B 循环段
local WHITE      = "FFFFFF"
local BAR_BG     = "101418"  -- 控制条底（深蓝灰，半透明透画面）
local MENU_BG    = "101418"  -- 菜单底与控制条同色半透明
local MENU_LINE  = "3A3A3E"
local MENU_HOVER = "FFFFFF"
local TEXT_DIM   = "AAAAAA"
local HIDE_AFTER = 3         -- 鼠标移开 N 秒后隐藏控制条
local UI_SCALE   = 0.8       -- v0.72.3：控制条/菜单整体缩小一档（用户实机反馈偏大）
local SKIP_INTRO = 85        -- 跳过片头固定秒数（原型 v3）
local SPEEDS     = { 0.5, 0.75, 1, 1.25, 1.5, 2 }
local TIMER_OPTS = {         -- 定时菜单：{写给 Go 的值, 显示}
    { "off",     "关闭定时" },
    { "episode", "播完本集停止" },
    { "1800",    "30 分钟后停止" },
    { "3600",    "60 分钟后停止" },
    { "5400",    "90 分钟后停止" },
}
local ASPECTS = { { "auto", "自动" }, { "16:9", "16:9" },
                  { "4:3", "4:3" }, { "2.35:1", "2.35:1" } }
local ROTATES = { 0, 90, 180, 270 }

----------------------------------------------------------------------
-- 小工具
----------------------------------------------------------------------
local function clamp(v, lo, hi)
    if v < lo then return lo end
    if v > hi then return hi end
    return v
end

local function round(v) return math.floor(v + 0.5) end

-- 安全读属性：任何一次读取失败都不让脚本崩溃，返回缺省值。
local function getp(name, def)
    local ok, v = pcall(mp.get_property, name)
    if ok and v ~= nil then return v end
    return def
end
local function getn(name, def)
    local ok, v = pcall(mp.get_property_native, name)
    if ok and v ~= nil then return v end
    return def
end
local function getnum(name, def)
    local ok, v = pcall(mp.get_property_number, name)
    if ok and v ~= nil then return v end
    return def
end
local function getbool(name, def)
    local ok, v = pcall(mp.get_property_bool, name)
    if ok and v ~= nil then return v end
    return def
end
local function setp(name, value)
    pcall(mp.set_property, name, value)
end
local function setnum(name, value)
    pcall(mp.set_property_number, name, value)
end
local function setbool(name, value)
    pcall(mp.set_property_bool, name, value)
end
local function cmd(...)
    local ok, err = pcall(mp.commandv, ...)
    if not ok then mp.osd_message("操作失败：" .. tostring(err), 2) end
    return ok
end

-- 123:45 / 1:23:45
local function fmt_time(sec)
    if sec == nil then return "--:--" end
    sec = math.max(0, math.floor(sec + 0.5))
    local h = math.floor(sec / 3600)
    local m = math.floor(sec % 3600 / 60)
    local s = sec % 60
    if h > 0 then
        return string.format("%d:%02d:%02d", h, m, s)
    end
    return string.format("%d:%02d", m, s)
end

local function fmt_delay(v)
    v = tonumber(v) or 0
    if v > 0 then return string.format("+%.1fs", v) end
    return string.format("%.1fs", v)
end

local function fmt_size(bytes)
    bytes = tonumber(bytes)
    if not bytes then return "—" end
    if bytes >= 1024 * 1024 * 1024 then
        return string.format("%.1f GB", bytes / 1024 / 1024 / 1024)
    elseif bytes >= 1024 * 1024 then
        return string.format("%.1f MB", bytes / 1024 / 1024)
    elseif bytes >= 1024 then
        return string.format("%.0f KB", bytes / 1024)
    end
    return string.format("%d B", bytes)
end

-- "29:30" / "1800" / 1800 都解析成秒数；解析不出返回 nil。
local function parse_seconds(v)
    if v == nil then return nil end
    if type(v) == "number" then return v end
    local s = tostring(v)
    local n = tonumber(s)
    if n ~= nil then return n end
    local m, ss = s:match("^(%d+):(%d+)$")
    if m then return tonumber(m) * 60 + tonumber(ss) end
    local h, mm, s2 = s:match("^(%d+):(%d+):(%d+)$")
    if h then return tonumber(h) * 3600 + tonumber(mm) * 60 + tonumber(s2) end
    return nil
end

-- ASS 文本转义：{ } \ 换行。
local function ass_escape(s)
    s = tostring(s or "")
    s = s:gsub("\\", "\\\\")
    s = s:gsub("{", "\\{"):gsub("}", "\\}")
    s = s:gsub("\n", "\\N")
    return s
end

-- 按 UTF-8 码点估算文本像素宽（ASS 没有量字宽 API，只能估算）。
-- 3 字节字符（中文/全角）按 1.0 倍字号，1-2 字节按 0.55 倍字号。
local function text_width(s, fs)
    local w = 0
    local i = 1
    local n = #s
    while i <= n do
        local b = s:byte(i)
        if b < 128 then
            w = w + fs * 0.55
            i = i + 1
        elseif b >= 0xE0 then
            w = w + fs * 1.0
            i = i + 3
        elseif b >= 0xC0 then
            w = w + fs * 0.55
            i = i + 2
        else
            i = i + 1
        end
    end
    return w
end

-- 按像素宽截断文本，超长加 …（按字节截，不断在 UTF-8 字符中间）。
local function truncate(s, max_w, fs)
    s = tostring(s or "")
    if text_width(s, fs) <= max_w then return s end
    local out = ""
    local w = 0
    local i = 1
    local ellipsis_w = fs * 1.0
    while i <= #s do
        local b = s:byte(i)
        local len = 1
        local cw = fs * 0.55
        if b >= 0xF0 then len, cw = 4, fs * 1.0
        elseif b >= 0xE0 then len, cw = 3, fs * 1.0
        elseif b >= 0xC0 then len, cw = 2, fs * 0.55 end
        if w + cw + ellipsis_w > max_w then break end
        out = out .. s:sub(i, i + len - 1)
        w = w + cw
        i = i + len
    end
    return out .. "…"
end

----------------------------------------------------------------------
-- ASS 颜色：输入 "RRGGBB" + 不透明度（0 透明 .. 1 不透明），
-- 输出 {\1c&HBBGGRR&\1a&HAA&}（ASS 是 BGR 序，alpha 00 不透明）。
----------------------------------------------------------------------
local function ass_color(hex, opacity)
    local r = hex:sub(1, 2)
    local g = hex:sub(3, 4)
    local b = hex:sub(5, 6)
    local a = math.floor((1 - clamp(opacity or 1, 0, 1)) * 255 + 0.5)
    return string.format("{\\1c&H%s%s%s&\\1a&H%02X&}", b, g, r, a)
end

-- 一个 ASS 事件：圆角矩形。
local function draw_box(ass, x0, y0, x1, y1, r, hex, opacity)
    ass:new_event()
    ass:an(7)
    ass:pos(0, 0)
    ass:append("{\\bord0\\shad0}")
    ass:append(ass_color(hex, opacity))
    ass:draw_start()
    if r and r > 0 then
        ass:round_rect_cw(x0, y0, x1, y1, r)
    else
        ass:rect_cw(x0, y0, x1, y1)
    end
    ass:draw_stop()
end

-- 一个 ASS 事件：圆。
-- 注意：mpv 0.37 的 assdraw 没有 circle_cw/circle_ccw（实测方法表里
-- 只有 bezier_curve / hexagon_* / line_to / move_to / rect_* /
-- round_rect_*），所以用 4 段三次贝塞尔曲线逼近圆（kappa = 0.551915）。
local function draw_circle(ass, x, y, r, hex, opacity)
    local k = 0.551915024494 * r
    ass:new_event()
    ass:an(7)
    ass:pos(0, 0)
    ass:append("{\\bord0\\shad0}")
    ass:append(ass_color(hex, opacity))
    ass:draw_start()
    ass:move_to(x + r, y)
    ass:bezier_curve(x + r, y + k, x + k, y + r, x, y + r)
    ass:bezier_curve(x - k, y + r, x - r, y + k, x - r, y)
    ass:bezier_curve(x - r, y - k, x - k, y - r, x, y - r)
    ass:bezier_curve(x + k, y - r, x + r, y - k, x + r, y)
    ass:draw_stop()
end

-- 一个 ASS 事件：多边形（图标矢量绘制，不依赖字体字形）。
local function draw_poly(ass, pts, hex, opacity)
    ass:new_event()
    ass:an(7)
    ass:pos(0, 0)
    ass:append("{\\bord0\\shad0}")
    ass:append(ass_color(hex, opacity))
    ass:draw_start()
    ass:move_to(pts[1][1], pts[1][2])
    for i = 2, #pts do ass:line_to(pts[i][1], pts[i][2]) end
    ass:draw_stop()
end

-- 一个 ASS 事件：文本（左上角锚点 \an7）。
local function draw_text(ass, x, y, fs, hex, opacity, text, bold)
    ass:new_event()
    ass:an(7)
    ass:pos(x, y)
    ass:append("{\\bord0\\shad0\\fs" .. fs .. "}")
    if bold then ass:append("{\\b1}") end
    ass:append(ass_color(hex, opacity))
    ass:append(ass_escape(text))
end

-- 一个 ASS 事件：右对齐文本（右上角锚点 \an9）。
local function draw_text_r(ass, x, y, fs, hex, opacity, text, bold)
    ass:new_event()
    ass:an(9)
    ass:pos(x, y)
    ass:append("{\\bord0\\shad0\\fs" .. fs .. "}")
    if bold then ass:append("{\\b1}") end
    ass:append(ass_color(hex, opacity))
    ass:append(ass_escape(text))
end

-- 一个 ASS 事件：居中文本（上中锚点 \an8）。
local function draw_text_c(ass, x, y, fs, hex, opacity, text, bold)
    ass:new_event()
    ass:an(8)
    ass:pos(x, y)
    ass:append("{\\bord0\\shad0\\fs" .. fs .. "}")
    if bold then ass:append("{\\b1}") end
    ass:append(ass_color(hex, opacity))
    ass:append(ass_escape(text))
end

----------------------------------------------------------------------
-- 状态（全部来自 mpv 属性；本脚本不保存任何 ZyDrive 数据）
----------------------------------------------------------------------
local S = {
    visible = true,          -- 控制条当前是否显示
    last_activity = 0,       -- 上次鼠标活动时间（mp.get_time）
    paused = false,
    pos = 0,
    duration = nil,
    buffered_end = nil,      -- 已缓冲到的位置（demuxer-cache-state）
    speed = 1,
    volume = 100,
    mute = false,
    loop = "off",            -- off / all / one
    ab_a = nil,              -- A-B 循环 A 点（秒），nil 表示未设
    ab_b = nil,
    fullscreen = false,
    ontop = false,
    sid = "no",              -- 主字幕 track id，"no" 为关闭
    secondary_sid = "no",
    aid = "no",
    sub_delay = 0,
    audio_delay = 0,
    sub_size = nil,          -- nil 时读 mpv 当前值
    sub_pos = nil,
    pitch = true,
    audio_device = nil,
    brightness = 0, contrast = 0, saturation = 0, hue = 0,
    rotate = 0,
    aspect = "auto",
    timer = "off",           -- off / episode / "<秒数>"（写给 Go）
    timer_left = nil,        -- Go 写回的倒计时（秒）
    menu = nil,              -- 当前打开的菜单名
    menu_scroll = 0,         -- 菜单滚动到的首行下标（矮窗口限高后翻页用）
    done_idx = {},           -- 已看完的 playlist 下标集合（读 user-data/zydrive/done）
    drawer = false,          -- 播放列表抽屉
    drawer_scroll = 0,
    shuffle = false,
    orig_order = nil,        -- 随机前的原始播放顺序（文件名数组）
    hover = nil,             -- 悬停命中的 id
    dragging = nil,          -- { kind="seek"|"vol"|"slider", ... }
    last_drag_move = 0,      -- 上次拖动中鼠标移动的时间（防拖动态卡住）
    tracks_sub = {},         -- { {id, label, lang} }
    tracks_audio = {},
    tracks_video = {},
    chapters = {},           -- { {time, title} }
    playlist = {},           -- { {filename, title} }
    playlist_pos = 0,
    audio_devices = {},      -- { {name, label} }
    has_file = false,
}

-- 命中矩形表：每次 render 重建。hit = { id, x0,y0,x1,y1, kind, data }
local hits = {}
local function add_hit(id, x0, y0, x1, y1, kind, data)
    hits[#hits + 1] = { id = id, x0 = x0, y0 = y0, x1 = x1, y1 = y1,
                        kind = kind or "btn", data = data }
end
local function hit_at(x, y)
    for i = #hits, 1, -1 do
        local h = hits[i]
        if x >= h.x0 and x <= h.x1 and y >= h.y0 and y <= h.y1 then
            return h
        end
    end
    return nil
end

----------------------------------------------------------------------
-- 从 mpv 属性刷新状态（pcall 保护：任一属性缺失只影响对应项）
----------------------------------------------------------------------
local function track_label(t)
    -- 字幕/音轨菜单里的行：标题 > 语言 > 类型+序号
    local parts = {}
    if t.title and t.title ~= "" then parts[#parts + 1] = t.title end
    if t.lang and t.lang ~= "" then parts[#parts + 1] = t.lang end
    if t.codec and t.codec ~= "" then parts[#parts + 1] = t.codec end
    if #parts == 0 then
        return (t.type == "sub" and "字幕 " or t.type == "audio" and "音轨 " or "视频 ")
            .. tostring(t.id)
    end
    return table.concat(parts, " · ")
end

local function poll_props()
    S.paused = getbool("pause", S.paused)
    S.pos = getnum("time-pos", S.pos) or 0
    local dur = getnum("duration", nil)
    S.duration = dur
    S.speed = getnum("speed", S.speed) or 1
    S.volume = getnum("volume", S.volume) or 100
    S.mute = getbool("mute", S.mute)
    S.fullscreen = getbool("fullscreen", S.fullscreen)
    S.ontop = getbool("ontop", S.ontop)
    S.has_file = getp("filename", nil) ~= nil

    -- 循环三态：loop-file=inf 优先于 loop-playlist=inf。
    local loop_file = tostring(getp("loop-file", "no"))
    local loop_pl = tostring(getp("loop-playlist", "no"))
    if loop_file == "inf" then S.loop = "one"
    elseif loop_pl == "inf" then S.loop = "all"
    else S.loop = "off" end

    -- A-B 循环点（属性值是数字或 "no"）。
    local a = getp("ab-loop-a", "no")
    local b = getp("ab-loop-b", "no")
    S.ab_a = (a == "no" or a == nil) and nil or tonumber(a)
    S.ab_b = (b == "no" or b == nil) and nil or tonumber(b)

    S.sid = tostring(getp("sid", "no"))
    S.secondary_sid = tostring(getp("secondary-sid", "no"))
    S.aid = tostring(getp("aid", "no"))
    S.sub_delay = getnum("sub-delay", S.sub_delay) or 0
    S.audio_delay = getnum("audio-delay", S.audio_delay) or 0
    S.sub_size = getnum("sub-font-size", S.sub_size)
    S.sub_pos = getnum("sub-pos", S.sub_pos)
    S.pitch = getbool("audio-pitch-correction", S.pitch)
    S.audio_device = getp("audio-device", S.audio_device)
    S.brightness = getnum("brightness", S.brightness) or 0
    S.contrast = getnum("contrast", S.contrast) or 0
    S.saturation = getnum("saturation", S.saturation) or 0
    S.hue = getnum("hue", S.hue) or 0
    S.rotate = getnum("video-rotate", S.rotate) or 0
    local asp = getp("video-aspect-override", -1)
    if asp == -1 or asp == "-1" or asp == "no" then S.aspect = "auto"
    else S.aspect = tostring(asp) end

    -- 已缓冲位置：demuxer-cache-state 的 seekable-ranges 取最远一段的末端。
    S.buffered_end = nil
    local cache = getn("demuxer-cache-state", nil)
    if type(cache) == "table" and type(cache["seekable-ranges"]) == "table" then
        for _, r in ipairs(cache["seekable-ranges"]) do
            if type(r) == "table" and r["end"] then
                local e = tonumber(r["end"])
                if e and (S.buffered_end == nil or e > S.buffered_end) then
                    S.buffered_end = e
                end
            end
        end
    end
    if S.buffered_end == nil and type(cache) == "table" and cache["cache-end"] then
        S.buffered_end = tonumber(cache["cache-end"])
    end

    -- track-list：分出字幕 / 音轨 / 视频。
    local tl = getn("track-list", nil)
    if type(tl) == "table" then
        local subs, audios, videos = {}, {}, {}
        for _, t in ipairs(tl) do
            if type(t) == "table" and t.id ~= nil then
                local item = { id = t.id, label = track_label(t),
                               lang = t.lang or "", title = t.title or "",
                               codec = t.codec or "", type = t.type,
                               external = t.external == true }
                if t.type == "sub" then subs[#subs + 1] = item
                elseif t.type == "audio" then audios[#audios + 1] = item
                elseif t.type == "video" then videos[#videos + 1] = item end
            end
        end
        S.tracks_sub, S.tracks_audio, S.tracks_video = subs, audios, videos
    end

    -- chapter-list：无章节时为空表，章节按钮随之不显示。
    local cl = getn("chapter-list", nil)
    if type(cl) == "table" then
        local chs = {}
        for _, c in ipairs(cl) do
            if type(c) == "table" and c.time ~= nil then
                chs[#chs + 1] = { time = tonumber(c.time) or 0,
                                  title = c.title or ("章节 " .. (#chs + 1)) }
            end
        end
        S.chapters = chs
    end

    -- playlist：只取文件名与标题；当前项位置单独读 playlist-pos。
    local pl = getn("playlist", nil)
    if type(pl) == "table" then
        local items = {}
        for _, e in ipairs(pl) do
            if type(e) == "table" then
                local fn = e.filename or ""
                local title = e.title or fn
                -- 文件名只留最后一段（代理 URL 很长时取标题/尾段）。
                local base = fn:match("([^/\\]+)$") or fn
                if title == fn then title = base end
                items[#items + 1] = { filename = fn, title = title }
            end
        end
        local was_shuffled = S.shuffle
        S.playlist = items
        S.playlist_pos = getnum("playlist-pos", S.playlist_pos) or 0
        -- 未随机时，原始顺序 = 当前顺序；随机后只做过滤（移除项剔除）。
        if not was_shuffled then
            local order = {}
            for _, it in ipairs(items) do order[#order + 1] = it.filename end
            S.orig_order = order
        elseif S.orig_order then
            local keep, have = {}, {}
            for _, it in ipairs(items) do have[it.filename] = true end
            for _, fn in ipairs(S.orig_order) do
                if have[fn] then keep[#keep + 1] = fn end
            end
            S.orig_order = keep
        end
    end

    -- audio-device-list：为空时音轨菜单里不显示输出设备一节。
    local devs = getn("audio-device-list", nil)
    if type(devs) == "table" then
        local list = {}
        for _, d in ipairs(devs) do
            if type(d) == "table" and d.name then
                list[#list + 1] = { name = d.name,
                                    label = d.description or d.name }
            end
        end
        S.audio_devices = list
    end

    -- 定时：Go 写回的倒计时（user-data/zydrive/timer-left）。
    -- 注意：user-data 必须用 get_property_native 读——mp.get_property
    -- 会把字符串值按 JSON 加引号（"episode" 读成 "\"episode\""），
    -- 比较与 parse_json 都会错；native 读回的是原值（timer-left 是数字，
    -- native 直接给数字，parse_seconds 照常处理）。
    local tl_left = getn("user-data/zydrive/timer-left", nil)
    S.timer_left = parse_seconds(tl_left)
    -- Go 也可能改写 timer 本身（如执行完清除），以它为准同步一次。
    local tmode = getn("user-data/zydrive/timer", nil)
    if tmode ~= nil and tmode ~= "" then S.timer = tostring(tmode) end

    -- 已看完下标：Go 推 user-data/zydrive/done（JSON 数组，如 "[0,2]"）；
    -- 属性不存在就当作空；解析失败保留上一次的值，不报错。
    local done_raw = getn("user-data/zydrive/done", nil)
    if type(done_raw) == "string" and done_raw ~= "" then
        local ok, parsed = pcall(utils.parse_json, done_raw)
        if ok and type(parsed) == "table" then
            local set = {}
            for _, v in ipairs(parsed) do
                local n = tonumber(v)
                if n ~= nil then set[n] = true end
            end
            S.done_idx = set
        end
    elseif done_raw == nil then
        S.done_idx = {}
    end
end

----------------------------------------------------------------------
-- 尺寸：OSD 分辨率优先，取不到回落 dwidth/dheight，再回落 1280x720。
----------------------------------------------------------------------
local function screen_size()
    local w = getnum("osd-width", nil) or getnum("dwidth", nil) or 1280
    local h = getnum("osd-height", nil) or getnum("dheight", nil) or 720
    -- 注意：这里不做任何 <320 / <240 回落——旧的回落会让 OSD 分辨率与
    -- 真实窗口脱节、等比缩到约 3px 字（见 #16）；窄/矮窗口交给折行逻辑。
    return w, h
end

local overlay = mp.create_osd_overlay("ass-events")

local function wake()
    S.visible = true
    S.last_activity = mp.get_time()
end

----------------------------------------------------------------------
-- 布局与绘制
----------------------------------------------------------------------
local btn_rects = {}  -- id -> {x0,y0,x1,y1}，菜单锚点用

local function speed_label(v)
    if v == math.floor(v) then return string.format("%.1fx", v) end
    return string.format("%gx", v)
end

local function short_track_label(list, id)
    for _, t in ipairs(list) do
        if tostring(t.id) == tostring(id) then
            local first = t.label:match("^([^·]+)") or t.label
            first = first:gsub("^%s+", ""):gsub("%s+$", "")
            return first
        end
    end
    return ""
end

-- 控制条（v0.72.0 按参考图重排）：底部悬浮的半透明深色圆角条。
-- 主条只留标题/副标题、时间、细进度条、播放/暂停、±10 秒、
-- 音量、字幕、全屏、更多（⋮）；其余功能全部收进「更多」菜单
-- （build_menu 的 "more"），不丢功能。ASS 画不了真毛玻璃模糊，
-- 用深色半透明 + 细描边近似。
local function bar_title()
    local t = getp("media-title", nil) or getp("filename", nil) or ""
    -- 代理 URL 时 media-title 可能是长 URL，只留最后一段。
    if t:match("^https?://") then t = t:match("([^/]+)$") or t end
    return t
end

local function bar_subtitle()
    if #S.playlist > 1 then
        return string.format("第 %d / %d 个",
            (S.playlist_pos or 0) + 1, #S.playlist)
    end
    if S.buffered_end ~= nil and S.duration ~= nil
        and S.buffered_end < S.duration then
        return "已缓冲 " .. fmt_time(S.buffered_end)
    end
    return ""
end

local function render_bar(ass, w, h)
    -- 按窗口高缩放：720p 为基准 1，Retina/大窗图标不缩水。
    local u = clamp(h / 720, 0.85, 1.7) * UI_SCALE
    local margin_b = math.max(16, h * 0.032)  -- 底部悬浮边距
    local pad = 20 * u
    -- 最大宽度上限并居中：宽屏/全屏不拉满（窗口宽 60% 与 1150u 取小，
    -- u 已含 UI_SCALE，720p 基准下上限约 920px；窄窗口保底不小于
    -- 可用宽，按钮不挤叠）。
    local bar_w = math.min(w * 0.60, 1150 * u)
    bar_w = math.max(bar_w, math.min(w - 32, 680 * u))
    bar_w = math.min(bar_w, w - 24)
    local bar_x0 = (w - bar_w) / 2
    local bar_x1 = bar_x0 + bar_w
    local title_h, seek_h, btn_h = 30 * u, 16 * u, 42 * u
    local bar_h = 12 * u + title_h + seek_h + btn_h + 10 * u
    local bar_y1 = h - margin_b
    local bar_top = bar_y1 - bar_h
    if bar_top < 0 then bar_top = 0 end
    local inner_x0, inner_x1 = bar_x0 + pad, bar_x1 - pad
    local radius = 18 * u

    -- 条底：轻阴影 + 细描边 + 深色半透明（约 52% 不透明，透画面色，
    -- ASS 无真毛玻璃模糊，半透明近似）。
    draw_box(ass, bar_x0, bar_top + 5 * u, bar_x1, bar_y1 + 5 * u,
             radius, "000000", 0.28)
    draw_box(ass, bar_x0, bar_top, bar_x1, bar_y1, radius, WHITE, 0.20)
    draw_box(ass, bar_x0 + 1, bar_top + 1, bar_x1 - 1, bar_y1 - 1,
             radius - 1, BAR_BG, 0.52)

    -- 第一行：左标题 + 副标题，右时间（当前 / 总时长）。
    local ty = bar_top + 10 * u
    local time_txt = fmt_time(S.pos) .. " / " .. fmt_time(S.duration)
    local time_w = text_width(time_txt, 13 * u)
    draw_text_r(ass, inner_x1, ty + 2 * u, 13 * u, WHITE, 0.92, time_txt)
    local title_max = math.min((inner_x1 - inner_x0) * 0.62,
                               inner_x1 - inner_x0 - time_w - 28 * u)
    local title = truncate(bar_title(), title_max, 16 * u)
    draw_text(ass, inner_x0, ty, 16 * u, WHITE, 1, title)
    local sub = bar_subtitle()
    if sub ~= "" then
        draw_text(ass, inner_x0, ty + 19 * u, 13 * u, TEXT_DIM, 0.95, sub)
    end

    -- 第二行：细进度条（底 / 已缓冲 / A-B 段 / 已播 / 圆点滑块）。
    local seek_y = bar_top + 12 * u + title_h
    local track_y = seek_y + seek_h / 2
    draw_box(ass, inner_x0, track_y - 1.5 * u, inner_x1, track_y + 1.5 * u,
             2 * u, WHITE, 0.35)
    if S.duration ~= nil and S.duration > 0 then
        local frac = function(t)
            return inner_x0 + clamp(t / S.duration, 0, 1)
                * (inner_x1 - inner_x0)
        end
        if S.buffered_end ~= nil and S.buffered_end > S.pos then
            draw_box(ass, frac(S.pos), track_y - 1.5 * u, frac(S.buffered_end),
                     track_y + 1.5 * u, 2 * u, WHITE, 0.45)
        end
        if S.ab_a ~= nil and S.ab_b ~= nil then
            draw_box(ass, frac(S.ab_a), track_y - 1.5 * u, frac(S.ab_b),
                     track_y + 1.5 * u, 2 * u, AMBER, 0.7)
        end
        draw_box(ass, inner_x0, track_y - 1.5 * u, frac(S.pos),
                 track_y + 1.5 * u, 2 * u, WHITE, 0.95)
        draw_circle(ass, frac(S.pos), track_y, 6 * u, WHITE, 1)
    end
    add_hit("seek", inner_x0, track_y - 11 * u, inner_x1, track_y + 11 * u,
            "seek")

    -- 第三行：左播放/暂停 + ±10 秒；右音量/字幕/全屏/更多。
    -- 图标矢量绘制（不依赖 Mac 字体字形），间距拉开。
    local by = seek_y + seek_h
    local cy = by + btn_h / 2
    btn_rects = {}
    local function icon_btn(id, cx, draw)
        local bw = 52 * u
        local x0, x1 = cx - bw / 2, cx + bw / 2
        btn_rects[id] = { x0 = x0, y0 = by, x1 = x1, y1 = by + btn_h }
        if S.hover == id then
            draw_circle(ass, cx, cy, 21 * u, WHITE, 0.18)
        end
        draw(cx)
        add_hit(id, x0, by, x1, by + btn_h, "btn", id)
    end
    local function draw_play(cx)
        if S.paused then
            draw_poly(ass, { { cx - 7 * u, cy - 10 * u },
                             { cx - 7 * u, cy + 10 * u },
                             { cx + 10 * u, cy } }, WHITE, 0.97)
        else
            draw_box(ass, cx - 8 * u, cy - 10 * u, cx - 2.5 * u,
                     cy + 10 * u, 1.5 * u, WHITE, 0.97)
            draw_box(ass, cx + 2.5 * u, cy - 10 * u, cx + 8 * u,
                     cy + 10 * u, 1.5 * u, WHITE, 0.97)
        end
    end
    local function draw_skip(cx, dir)
        -- 矢量圆弧箭头（不依赖字体字形）：小圆点连成 250° 弧，
        -- 箭头在弧顶指向 dir 方向（快退朝左、快进朝右），
        -- 数字 10 居中在弧内，与播放图标同高。
        local r = 12.5 * u
        local a0 = dir < 0 and -35 or 215   -- 弧起点（度，0=右，逆时针为正的数学角取反）
        local sweep = dir < 0 and -250 or 250
        for i = 0, 28 do
            local ang = math.rad(a0 + sweep * i / 28)
            draw_circle(ass, cx + r * math.cos(ang), cy - r * math.sin(ang),
                        1.7 * u, WHITE, 0.97)
        end
        -- 箭头：弧终点在顶部，三角指向 dir 水平方向。
        local tipx = cx + dir * 3 * u
        local tipy = cy - r - 1 * u
        draw_poly(ass, { { tipx + dir * 7 * u, tipy },
                         { tipx - dir * 3 * u, tipy - 5.5 * u },
                         { tipx - dir * 3 * u, tipy + 5.5 * u } },
                  WHITE, 0.97)
        draw_text_c(ass, cx, cy - 6 * u, 11.5 * u, WHITE, 0.97, "10")
    end
    icon_btn("play", inner_x0 + 26 * u, draw_play)
    icon_btn("back10", inner_x0 + 92 * u, function(cx) draw_skip(cx, -1) end)
    icon_btn("fwd10", inner_x0 + 158 * u, function(cx) draw_skip(cx, 1) end)

    -- 右侧组：音量图标 + 滑条、字幕、全屏、更多，56u 间距。
    local rx = inner_x1 - 26 * u
    icon_btn("more", rx, function(cx)
        for _, dy in ipairs({ -9, 0, 9 }) do
            draw_circle(ass, cx, cy + dy * u, 2.6 * u, WHITE, 0.97)
        end
    end)
    icon_btn("fs", rx - 56 * u, function(cx)
        -- 四角括号全屏图标，线宽 2.4u。
        local a, b, t = 10 * u, 4.5 * u, 2.4 * u
        for _, sx in ipairs({ -1, 1 }) do
            for _, sy in ipairs({ -1, 1 }) do
                local ex, ey = cx + sx * a, cy + sy * a
                draw_box(ass, math.min(ex, ex - sx * (a - b)), ey - t / 2,
                         math.max(ex, ex - sx * (a - b)), ey + t / 2,
                         1 * u, WHITE, 0.97)
                draw_box(ass, ex - t / 2, math.min(ey, ey - sy * (a - b)),
                         ex + t / 2, math.max(ey, ey - sy * (a - b)),
                         1 * u, WHITE, 0.97)
            end
        end
    end)
    icon_btn("sub", rx - 112 * u, function(cx)
        draw_text_c(ass, cx, cy - 8 * u, 13.5 * u, WHITE, 0.97, "字幕")
    end)
    -- 音量滑条（图标左侧，76u）。
    local vol_x1 = rx - 112 * u - 34 * u
    local vol_x0 = vol_x1 - 76 * u
    draw_box(ass, vol_x0, cy - 1.5 * u, vol_x1, cy + 1.5 * u, 2 * u,
             WHITE, 0.35)
    local fx = vol_x0 + clamp(S.volume, 0, 130) / 130 * (vol_x1 - vol_x0)
    draw_box(ass, vol_x0, cy - 1.5 * u, fx, cy + 1.5 * u, 2 * u, WHITE, 0.95)
    draw_circle(ass, fx, cy, 5.5 * u, WHITE, 1)
    add_hit("vol", vol_x0 - 2, by, vol_x1 + 2, by + btn_h, "vol")
    btn_rects["vol"] = { x0 = vol_x0, y0 = by, x1 = vol_x1, y1 = by + btn_h }
    icon_btn("mute", vol_x0 - 30 * u, function(cx)
        -- 喇叭：方块 + 三角锥 + 声波弧（用细竖条近似）；静音画叉。
        draw_box(ass, cx - 11 * u, cy - 4 * u, cx - 6 * u, cy + 4 * u,
                 1 * u, WHITE, 0.97)
        draw_poly(ass, { { cx - 6 * u, cy - 4 * u }, { cx - 6 * u, cy + 4 * u },
                         { cx + 2 * u, cy + 10 * u }, { cx + 2 * u, cy - 10 * u } },
                  WHITE, 0.97)
        if S.mute or S.volume == 0 then
            draw_text_c(ass, cx + 9 * u, cy - 8 * u, 15 * u, WHITE, 0.97, "✕")
        else
            draw_box(ass, cx + 6 * u, cy - 5 * u, cx + 8 * u, cy + 5 * u,
                     1 * u, WHITE, 0.9)
            draw_box(ass, cx + 11 * u, cy - 8 * u, cx + 13 * u, cy + 8 * u,
                     1 * u, WHITE, 0.65)
        end
    end)

    -- 暂停态：画面中央圆形半透明暂停按钮（参考图）。
    if S.paused and S.has_file then
        draw_circle(ass, w / 2, h * 0.44, 44 * u, BAR_BG, 0.45)
        draw_circle(ass, w / 2, h * 0.44, 44 * u, WHITE, 0.10)
        draw_box(ass, w / 2 - 11 * u, h * 0.44 - 14 * u, w / 2 - 3.5 * u,
                 h * 0.44 + 14 * u, 2 * u, WHITE, 0.97)
        draw_box(ass, w / 2 + 3.5 * u, h * 0.44 - 14 * u, w / 2 + 11 * u,
                 h * 0.44 + 14 * u, 2 * u, WHITE, 0.97)
    end

    return bar_top
end

----------------------------------------------------------------------
-- 动作（按钮 / 菜单项 / 抽屉的执行体；全部是 mpv 原生命令与属性）
----------------------------------------------------------------------
local function toast(msg, dur) mp.osd_message(msg, dur or 2) end

local function set_loop(mode)
    if mode == "one" then
        setp("loop-file", "inf")
        setp("loop-playlist", "no")
    elseif mode == "all" then
        setp("loop-file", "no")
        setp("loop-playlist", "inf")
    else
        setp("loop-file", "no")
        setp("loop-playlist", "no")
    end
    S.loop = mode
    poll_props()
end

local function cycle_loop()
    local next = S.loop == "off" and "all" or S.loop == "all" and "one" or "off"
    set_loop(next)
    toast(next == "off" and "已关闭循环"
        or next == "all" and "全部循环" or "单片循环")
end

local function cycle_ab()
    local pos = S.pos or 0
    if S.ab_a == nil then
        setnum("ab-loop-a", pos)
        toast("A 点已设 " .. fmt_time(pos) .. "，再点设 B 点")
    elseif S.ab_b == nil then
        if pos <= S.ab_a + 1 then
            toast("B 点要在 A 点之后")
            return
        end
        setnum("ab-loop-b", pos)
        toast("A-B 循环 " .. fmt_time(S.ab_a) .. "–" .. fmt_time(pos))
    else
        setp("ab-loop-a", "no")
        setp("ab-loop-b", "no")
        toast("已清除 A-B 循环")
    end
    poll_props()
end

local function skip_intro()
    if S.duration ~= nil and S.duration > 0 then
        local target = math.min(S.duration - 1, S.pos + SKIP_INTRO)
        cmd("seek", target, "absolute")
    else
        cmd("seek", SKIP_INTRO, "relative")
    end
    toast("已跳过片头 85 秒")
end

local function set_timer_mode(value)
    S.timer = value
    setp("user-data/zydrive/timer", value)
    if value == "off" then
        S.timer_left = nil
        toast("已关闭定时停止")
    elseif value == "episode" then
        toast("播完本集后停止")
    else
        local mins = math.floor(tonumber(value) / 60 + 0.5)
        S.timer_left = tonumber(value)
        toast("定时 " .. mins .. " 分钟后停止")
    end
end

local function reset_picture()
    setnum("brightness", 0)
    setnum("contrast", 0)
    setnum("saturation", 0)
    setnum("hue", 0)
    setnum("video-rotate", 0)
    setnum("video-aspect-override", -1)
    toast("画面已恢复默认")
    poll_props()
end

-- 随机播放恢复原顺序：按记住的原始顺序逐项 playlist-move 归位。
-- 只移动顺序，不重建播放列表，正在播的项不会重载。
local function restore_order()
    local orig = S.orig_order
    if not orig or #orig == 0 then return end
    local cur = {}
    for _, it in ipairs(S.playlist) do cur[#cur + 1] = it.filename end
    for i, fn in ipairs(orig) do
        local j = nil
        for k, v in ipairs(cur) do
            if v == fn then j = k break end
        end
        if j ~= nil and j ~= i then
            if cmd("playlist-move", j - 1, i - 1) then
                table.remove(cur, j)
                table.insert(cur, i, fn)
            end
        end
    end
    poll_props()
end

local function toggle_shuffle()
    if not S.shuffle then
        -- 原始顺序在 poll_props 里已随未随机状态持续记录。
        cmd("playlist-shuffle")
        S.shuffle = true
        toast("已随机播放")
    else
        restore_order()
        S.shuffle = false
        toast("已恢复原顺序")
    end
end

local function clear_except_current()
    local cur = S.playlist_pos or 0
    for i = #S.playlist, 1, -1 do
        if i - 1 ~= cur then
            cmd("playlist-remove", i - 1)
        end
    end
    toast("已清空播放列表（正在播的保留）")
    poll_props()
end

local function toggle_menu(name)
    if S.menu == name then
        S.menu = nil
    else
        S.menu = name
        S.drawer = false  -- 菜单与抽屉互斥（见 #13）：开菜单就关抽屉
        S.menu_scroll = 0
    end
end

-- 截图后找新文件拼路径进 Toast（设计 §9）：
-- 截图前记下截图目录里的文件，截图后轮询找多出来的那个；
-- 模板/命名由 mpv 决定，这里不猜文件名，找不到就退回一句“已截图”。
local function screenshot_files(dir)
    local list = utils.readdir(dir, "files")
    local set = {}
    if type(list) == "table" then
        for _, f in ipairs(list) do set[f] = true end
    end
    return set
end

local function take_screenshot()
    local dir = getp("screenshot-directory", "") or ""
    local scan_dir = dir ~= "" and dir or "."
    local before = screenshot_files(scan_dir)
    cmd("screenshot")
    local tries = 0
    local function check()
        tries = tries + 1
        local after = screenshot_files(scan_dir)
        local found = nil
        for f in pairs(after) do
            if not before[f] then found = f break end
        end
        if found then
            local path = dir ~= "" and (dir .. "/" .. found) or found
            toast("已截图：" .. path, 3)
        elseif tries < 10 then
            mp.add_timeout(0.3, check)
        else
            toast("已截图")
        end
    end
    mp.add_timeout(0.3, check)
end

-- 底部按钮分发。
local function do_button(id)
    if id == "play" then cmd("cycle", "pause")
    elseif id == "prev" then cmd("playlist-prev")
    elseif id == "next" then cmd("playlist-next")
    elseif id == "skip" then skip_intro()
    elseif id == "loop" then cycle_loop()
    elseif id == "ab" then cycle_ab()
    elseif id == "frame" then cmd("frame-step")
    elseif id == "speed" then toggle_menu("speed")
    elseif id == "mute" then cmd("cycle", "mute")
    elseif id == "sub" then toggle_menu("sub")
    elseif id == "audio" then toggle_menu("audio")
    elseif id == "video" then toggle_menu("video")
    elseif id == "chapter" then toggle_menu("chapter")
    elseif id == "list" then
        S.drawer = not S.drawer
        S.menu = nil
        S.drawer_scroll = 0
    elseif id == "shot" then
        take_screenshot()
    elseif id == "top" then setbool("ontop", not S.ontop)
    elseif id == "timer" then toggle_menu("timer")
    elseif id == "info" then toggle_menu("info")
    elseif id == "back10" then cmd("seek", -10, "relative")
    elseif id == "fwd10" then cmd("seek", 10, "relative")
    elseif id == "more" then toggle_menu("more")
    elseif id == "fs" then cmd("cycle", "fullscreen")
    elseif id == "close" then cmd("quit") end
    poll_props()
end

----------------------------------------------------------------------
-- 菜单内容
-- 每项：head / sep / item{label,sub,checked,fn,keep} /
--       step{label,value,fmt,minus,plus} / slider{label,value,min,max,set} /
--       toggle{label,on,fn} / seg{options={{label,value,selected}},fn} /
--       info{label,value}
----------------------------------------------------------------------
local function menu_item(label, sub, checked, fn, keep)
    return { t = "item", label = label, sub = sub or "", checked = checked,
             fn = fn, keep = keep or false }
end

local function build_menu(name)
    local items = {}
    if name == "speed" then
        for _, v in ipairs(SPEEDS) do
            items[#items + 1] = menu_item(speed_label(v), "",
                S.speed == v, function() setnum("speed", v) end)
        end
    elseif name == "sub" then
        items[#items + 1] = { t = "head", label = "主字幕" }
        items[#items + 1] = menu_item("关闭字幕", "", S.sid == "no",
            function() setp("sid", "no") end)
        for _, t in ipairs(S.tracks_sub) do
            local id = t.id
            local tag = t.external and "外挂" or "内嵌"
            items[#items + 1] = menu_item(t.label, tag,
                tostring(S.sid) == tostring(id),
                function() setnum("sid", tonumber(id)) end)
        end
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = { t = "head", label = "第二字幕" }
        items[#items + 1] = menu_item("关闭第二字幕", "",
            S.secondary_sid == "no",
            function() setp("secondary-sid", "no") end)
        for _, t in ipairs(S.tracks_sub) do
            local id = t.id
            local tag = t.external and "外挂" or "内嵌"
            items[#items + 1] = menu_item(t.label, tag,
                tostring(S.secondary_sid) == tostring(id),
                function() setnum("secondary-sid", tonumber(id)) end)
        end
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = { t = "head", label = "字幕样式" }
        items[#items + 1] = { t = "slider", label = "大小",
            value = S.sub_size or 55, min = 24, max = 120,
            -- 显示换算成百分比（55 点 = 100%）；内部仍是 mpv 点数，不改功能。
            fmt = function(v)
                return math.floor(v / 55 * 100 + 0.5) .. "%"
            end,
            set = function(v) setnum("sub-font-size", v) end }
        items[#items + 1] = { t = "slider", label = "位置",
            value = S.sub_pos or 100, min = 0, max = 100,
            set = function(v) setnum("sub-pos", v) end }
        items[#items + 1] = { t = "seg", label = "上下句跳转",
            options = { { label = "上一句", value = -1 },
                        { label = "下一句", value = 1 } },
            fn = function(v) cmd("sub-seek", v) end }
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = { t = "step", label = "字幕延迟",
            value = fmt_delay(S.sub_delay),
            minus = function()
                setnum("sub-delay",
                    round(clamp(S.sub_delay - 0.1, -5, 5) * 10) / 10)
            end,
            plus = function()
                setnum("sub-delay",
                    round(clamp(S.sub_delay + 0.1, -5, 5) * 10) / 10)
            end }
    elseif name == "audio" then
        items[#items + 1] = { t = "head", label = "音轨" }
        if #S.tracks_audio == 0 then
            items[#items + 1] = menu_item("无可用音轨", "", false, function() end)
        end
        for _, t in ipairs(S.tracks_audio) do
            local id = t.id
            items[#items + 1] = menu_item(t.label, "",
                tostring(S.aid) == tostring(id),
                function() setnum("aid", tonumber(id)) end)
        end
        if #S.audio_devices > 0 then
            items[#items + 1] = { t = "sep" }
            items[#items + 1] = { t = "head", label = "音频输出" }
            for _, d in ipairs(S.audio_devices) do
                local nm = d.name
                items[#items + 1] = menu_item(d.label, "",
                    S.audio_device == nm,
                    function() setp("audio-device", nm) end)
            end
        end
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = { t = "toggle", label = "变速不变调",
            on = S.pitch,
            fn = function() setbool("audio-pitch-correction", not S.pitch) end }
        items[#items + 1] = { t = "step", label = "音轨延迟",
            value = fmt_delay(S.audio_delay),
            minus = function()
                setnum("audio-delay",
                    round(clamp(S.audio_delay - 0.1, -5, 5) * 10) / 10)
            end,
            plus = function()
                setnum("audio-delay",
                    round(clamp(S.audio_delay + 0.1, -5, 5) * 10) / 10)
            end }
    elseif name == "video" then
        items[#items + 1] = { t = "head", label = "画面设置" }
        local function eq_slider(label, value, set)
            return { t = "slider", label = label, value = value,
                     min = -100, max = 100, set = set }
        end
        items[#items + 1] = eq_slider("亮度", S.brightness,
            function(v) setnum("brightness", v) end)
        items[#items + 1] = eq_slider("对比度", S.contrast,
            function(v) setnum("contrast", v) end)
        items[#items + 1] = eq_slider("饱和度", S.saturation,
            function(v) setnum("saturation", v) end)
        items[#items + 1] = eq_slider("色调", S.hue,
            function(v) setnum("hue", v) end)
        items[#items + 1] = { t = "head", label = "旋转" }
        local rots = {}
        for _, r in ipairs(ROTATES) do
            rots[#rots + 1] = { label = r .. "°", value = r,
                               selected = S.rotate == r }
        end
        items[#items + 1] = { t = "seg", options = rots,
            fn = function(v) setnum("video-rotate", v) end }
        items[#items + 1] = { t = "head", label = "画面比例" }
        local asps = {}
        for _, a in ipairs(ASPECTS) do
            asps[#asps + 1] = { label = a[2], value = a[1],
                               selected = S.aspect == a[1] }
        end
        items[#items + 1] = { t = "seg", options = asps,
            fn = function(v)
                if v == "auto" then setnum("video-aspect-override", -1)
                else setp("video-aspect-override", v) end
            end }
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = menu_item("恢复画面默认", "", false,
            function() reset_picture() end, true)
    elseif name == "chapter" then
        items[#items + 1] = { t = "head", label = "章节" }
        for i, c in ipairs(S.chapters) do
            local cur = S.pos >= c.time
                and (i == #S.chapters or S.pos < S.chapters[i + 1].time)
            local t0 = c.time
            items[#items + 1] = menu_item(c.title, fmt_time(t0), cur,
                function() cmd("seek", t0, "absolute") end)
        end
    elseif name == "timer" then
        items[#items + 1] = { t = "head", label = "定时停止" }
        for _, o in ipairs(TIMER_OPTS) do
            local v = o[1]
            items[#items + 1] = menu_item(o[2], "", S.timer == v,
                function() set_timer_mode(v) end)
        end
    elseif name == "info" then
        local vp = getn("video-params", nil) or {}
        local vcodec, acodec = "—", "—"
        for _, t in ipairs(S.tracks_video) do
            if t.codec and t.codec ~= "" then vcodec = t.codec break end
        end
        for _, t in ipairs(S.tracks_audio) do
            if t.codec and t.codec ~= "" then acodec = t.codec break end
        end
        local fps = vp.fps or getnum("container-fps", nil)
        local vbr = getnum("video-bitrate", nil)
        local title = getp("media-title", nil) or getp("filename", nil) or "—"
        local res = "—"
        if vp.w and vp.h then
            res = string.format("%d × %d", vp.w, vp.h)
        end
        local function info_row(label, value)
            items[#items + 1] = { t = "info", label = label, value = value }
        end
        items[#items + 1] = { t = "head", label = "视频信息" }
        info_row("文件名", title)
        info_row("分辨率", res)
        info_row("视频编码", vcodec)
        info_row("帧率", fps and string.format("%.3f fps", fps) or "—")
        info_row("视频码率",
            vbr and string.format("%.1f Mbps", vbr / 1e6) or "—")
        info_row("音频编码", acodec)
        info_row("容器", getp("file-format", nil) or "—")
        info_row("文件大小", fmt_size(getp("file-size", nil)))
        info_row("时长", fmt_time(S.duration))
    elseif name == "more" then
        -- v0.72.0：主条收纳进来的全部功能，一项不少。
        local function sub(label, sub_txt, menu)
            items[#items + 1] = menu_item(label, sub_txt, false,
                function() S.menu = menu; S.menu_scroll = 0 end, true)
        end
        items[#items + 1] = menu_item("上一集", "", false,
            function() cmd("playlist-prev") end)
        items[#items + 1] = menu_item("下一集", "", false,
            function() cmd("playlist-next") end)
        items[#items + 1] = menu_item("跳过片头", "+85 秒", false,
            function() skip_intro() end)
        items[#items + 1] = { t = "sep" }
        local loop_label = S.loop == "all" and "全部"
            or S.loop == "one" and "单个" or "关"
        items[#items + 1] = menu_item("循环", loop_label, S.loop ~= "off",
            function() cycle_loop() end, true)
        local ab_label = "未设"
        if S.ab_a ~= nil and S.ab_b == nil then
            ab_label = "A 点 " .. fmt_time(S.ab_a) .. " · 设 B"
        elseif S.ab_a ~= nil and S.ab_b ~= nil then
            ab_label = fmt_time(S.ab_a) .. "–" .. fmt_time(S.ab_b)
        end
        items[#items + 1] = menu_item("A-B 循环", ab_label,
            S.ab_a ~= nil and S.ab_b ~= nil,
            function() cycle_ab() end, true)
        items[#items + 1] = menu_item("逐帧", "", false,
            function() cmd("frame-step") end)
        sub("倍速", speed_label(S.speed), "speed")
        sub("音轨", "", "audio")
        sub("画面设置", "", "video")
        if #S.chapters > 0 then sub("章节", "", "chapter") end
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = menu_item("播放列表", "", S.drawer,
            function() S.drawer = true; S.menu = nil; S.drawer_scroll = 0 end,
            true)
        items[#items + 1] = menu_item("截图", "", false,
            function() take_screenshot() end)
        items[#items + 1] = { t = "toggle", label = "窗口置顶",
            on = S.ontop,
            fn = function() setbool("ontop", not S.ontop) end }
        local timer_label = "关"
        if S.timer == "episode" then timer_label = "本集"
        elseif S.timer ~= "off" then
            local left = S.timer_left or parse_seconds(S.timer)
            timer_label = left and (math.ceil(left / 60) .. " 分") or "开"
        end
        sub("定时停止", timer_label, "timer")
        sub("视频信息", "", "info")
        items[#items + 1] = { t = "sep" }
        items[#items + 1] = menu_item("关闭播放器", "", false,
            function() cmd("quit") end)
    end
    return items
end

local function item_height(it, u)
    u = u or 1
    if it.t == "head" then return 24 * u
    elseif it.t == "sep" then return 10 * u
    elseif it.t == "item" then return 34 * u
    elseif it.t == "step" then return 36 * u
    elseif it.t == "slider" then return 36 * u
    elseif it.t == "toggle" then return 34 * u
    elseif it.t == "seg" then return 36 * u
    elseif it.t == "info" then return 30 * u end
    return 34 * u
end

local MENU_ANCHOR = { speed = "more", sub = "sub", audio = "more",
    video = "more", chapter = "more", timer = "more", info = "more",
    more = "more" }

local function render_menu(ass, w, h, bar_top)
    local name = S.menu
    if not name then return end
    if S.drawer then return end  -- 菜单与抽屉互斥（见 #13）
    local items = build_menu(name)
    if #items == 0 then return end
    -- 菜单与控制条同一缩放（按窗口高），字阶统一 14u 一档，
    -- 不再出现条大菜单小的脱节。
    local u = clamp(h / 720, 0.85, 1.7) * UI_SCALE
    local mw = (name == "info" and 320 or 285) * u
    local sum_h = 0
    for _, it in ipairs(items) do sum_h = sum_h + item_height(it, u) end
    local anchor = btn_rects[MENU_ANCHOR[name]]
    local mx = 8
    if anchor then mx = clamp(anchor.x0, 8, w - mw - 8) end
    local bottom = bar_top - 8
    -- 限高 + 内部滚动（见 #15）：菜单再高也不盖控制条，超出的行翻页看。
    local mh_full = 8 * u + sum_h
    local mh = math.min(mh_full, bottom - 16)
    if mh < 40 then mh = 40 end
    local my = bottom - mh
    if my < 8 then my = 8 end
    local scrollable = mh_full > mh
    local foot_h = scrollable and 30 * u or 0
    local area_h = mh - 8 * u - foot_h
    S.menu_scroll = clamp(S.menu_scroll or 0, 0, #items - 1)
    -- 往下滚到底也要让最后一行露出来：尾巴不够一页时往回挪。
    local function tail_h(from)
        local t = 0
        for i = from, #items do t = t + item_height(items[i], u) end
        return t
    end
    while S.menu_scroll > 0 and tail_h(S.menu_scroll + 1) < area_h do
        S.menu_scroll = S.menu_scroll - 1
    end

    draw_box(ass, mx - 1, my - 1, mx + mw + 1, my + mh + 1, 14 * u, WHITE, 0.20)
    draw_box(ass, mx, my, mx + mw, my + mh, 14 * u, MENU_BG, 0.88)

    local y = my + 4 * u
    local first_visible, last_visible = nil, nil
    for idx = S.menu_scroll + 1, #items do
        local it = items[idx]
        local ih = item_height(it, u)
        if y + ih > my + 4 * u + area_h then break end
        local hid = "menu-" .. idx
        if first_visible == nil then first_visible = idx end
        last_visible = idx
        if it.t == "head" then
            draw_text(ass, mx + 16 * u, y + 4 * u, 12.5 * u, TEXT_DIM, 1, it.label)
        elseif it.t == "sep" then
            draw_box(ass, mx + 12 * u, y + 4 * u, mx + mw - 12 * u, y + 5 * u, 0, MENU_LINE, 0.8)
        elseif it.t == "item" then
            if S.hover == hid then
                draw_box(ass, mx + 4 * u, y, mx + mw - 4 * u, y + ih, 6 * u, MENU_HOVER, 0.08)
            end
            local label = it.label
            if it.checked then
                draw_text(ass, mx + 14 * u, y + 9 * u, 14 * u, GREEN, 1, "✓", true)
            end
            local lw = mw - 38 * u - (it.sub ~= "" and text_width(it.sub, 12.5 * u) + 12 * u or 0)
            draw_text(ass, mx + 36 * u, y + 9 * u, 14 * u, WHITE, 1,
                      truncate(label, lw, 14 * u))
            if it.sub ~= "" then
                draw_text_r(ass, mx + mw - 14 * u, y + 10 * u, 12.5 * u, TEXT_DIM, 1, it.sub)
            end
            add_hit(hid, mx + 4 * u, y, mx + mw - 4 * u, y + ih, "menu-item", it)
        elseif it.t == "step" then
            draw_text(ass, mx + 12 * u, y + 8 * u, 14 * u, WHITE, 1, it.label)
            local plus_x = mx + mw - 36 * u
            local val_x = plus_x - 48 * u
            local minus_x = val_x - 28 * u
            draw_box(ass, minus_x, y + 4 * u, minus_x + 24 * u, y + 28 * u, 5 * u, "2A2A2E", 1)
            draw_text_c(ass, minus_x + 12 * u, y + 8 * u, 14 * u, WHITE, 1, "−")
            draw_text_c(ass, val_x + 24 * u, y + 8 * u, 14 * u, TEXT_DIM, 1, tostring(it.value))
            draw_box(ass, plus_x, y + 4 * u, plus_x + 24 * u, y + 28 * u, 5 * u, "2A2A2E", 1)
            draw_text_c(ass, plus_x + 12 * u, y + 8 * u, 14 * u, WHITE, 1, "＋")
            add_hit(hid .. "-minus", minus_x, y + 4 * u, minus_x + 24 * u, y + 28 * u,
                    "menu-step", it.minus)
            add_hit(hid .. "-plus", plus_x, y + 4 * u, plus_x + 24 * u, y + 28 * u,
                    "menu-step", it.plus)
        elseif it.t == "slider" then
            draw_text(ass, mx + 12 * u, y + 8 * u, 14 * u, WHITE, 1, it.label)
            local tx0, tx1 = mx + 72 * u, mx + mw - 46 * u
            local cy = y + ih / 2
            draw_box(ass, tx0, cy - 2 * u, tx1, cy + 2 * u, 2 * u, MENU_LINE, 1)
            local fx = tx0 + clamp((it.value - it.min) / (it.max - it.min), 0, 1)
                * (tx1 - tx0)
            draw_box(ass, tx0, cy - 2 * u, fx, cy + 2 * u, 2 * u, GREEN, 1)
            draw_circle(ass, fx, cy, 5.5 * u, WHITE, 1)
            local disp = it.fmt and it.fmt(it.value)
                or tostring(math.floor(it.value + 0.5))
            draw_text_r(ass, mx + mw - 10 * u, y + 8 * u, 12.5 * u, TEXT_DIM, 1, disp)
            add_hit(hid, tx0 - 4 * u, y, tx1 + 4 * u, y + ih, "menu-slider", it)
        elseif it.t == "toggle" then
            if S.hover == hid then
                draw_box(ass, mx + 4 * u, y, mx + mw - 4 * u, y + ih, 6 * u, MENU_HOVER, 0.08)
            end
            if it.on then
                draw_text(ass, mx + 14 * u, y + 9 * u, 14 * u, GREEN, 1, "✓", true)
            end
            draw_text(ass, mx + 30 * u, y + 7 * u, 14 * u, WHITE, 1, it.label)
            local sx = mx + mw - 42 * u
            local sy = y + 6 * u
            draw_box(ass, sx, sy, sx + 30 * u, sy + 17 * u, 8 * u,
                     it.on and GREEN or "555555", 1)
            draw_circle(ass, it.on and sx + 21 * u or sx + 9 * u, sy + 8.5 * u, 6.5 * u,
                        WHITE, 1)
            add_hit(hid, mx + 4 * u, y, mx + mw - 4 * u, y + ih, "menu-toggle", it)
        elseif it.t == "seg" then
            if it.label then
                draw_text(ass, mx + 12 * u, y + 8 * u, 14 * u, WHITE, 1, it.label)
            end
            local sx = mx + 12 * u + (it.label and text_width(it.label, 14 * u) + 10 * u or 0)
            for oi, opt in ipairs(it.options) do
                local ow = round(text_width(opt.label, 12.5 * u)) + 18 * u
                if sx + ow > mx + mw - 8 * u then break end
                local oy = y + 4 * u
                if opt.selected then
                    draw_box(ass, sx, oy, sx + ow, oy + 24 * u, 5 * u, GREEN, 0.16)
                    draw_text_c(ass, sx + ow / 2, oy + 5 * u, 12.5 * u, GREEN, 1,
                                opt.label, true)
                else
                    draw_box(ass, sx, oy, sx + ow, oy + 24 * u, 5 * u, "2A2A2E", 1)
                    draw_text_c(ass, sx + ow / 2, oy + 5 * u, 12.5 * u, WHITE, 1,
                                opt.label)
                end
                add_hit(hid .. "-seg" .. oi, sx, oy, sx + ow, oy + 24 * u,
                        "menu-seg", { fn = it.fn, value = opt.value })
                sx = sx + ow + 4 * u
            end
        elseif it.t == "info" then
            draw_text(ass, mx + 12 * u, y + 5 * u, 14 * u, TEXT_DIM, 1, it.label)
            draw_text(ass, mx + 96 * u, y + 5 * u, 14 * u, WHITE, 1,
                      truncate(tostring(it.value), mw - 120 * u, 14 * u))
        end
        y = y + ih
    end
    -- 底部 ▲▼ 翻页（抽屉同款做法，一页 = 本次可见的行数）。
    if scrollable then
        local page = (last_visible or 0) - (first_visible or 1) + 1
        if page < 1 then page = 1 end
        local fy = my + mh - 28 * u
        local up_x, dn_x = mx + mw / 2 - 34 * u, mx + mw / 2 + 6 * u
        draw_box(ass, up_x, fy, up_x + 28 * u, fy + 24 * u, 5 * u, "2A2A2E", 1)
        draw_text_c(ass, up_x + 14 * u, fy + 4 * u, 12.5 * u, WHITE, 1, "▲")
        draw_box(ass, dn_x, fy, dn_x + 28 * u, fy + 24 * u, 5 * u, "2A2A2E", 1)
        draw_text_c(ass, dn_x + 14 * u, fy + 4 * u, 12.5 * u, WHITE, 1, "▼")
        add_hit("menu-up", up_x, fy, up_x + 28 * u, fy + 24 * u, "menu-scroll", -page)
        add_hit("menu-down", dn_x, fy, dn_x + 28 * u, fy + 24 * u, "menu-scroll",
                page)
    end
end

----------------------------------------------------------------------
-- 播放列表抽屉（右侧滑出）
----------------------------------------------------------------------
local function render_drawer(ass, w, h, bar_top)
    if not S.drawer then return end
    local u = clamp(h / 720, 0.85, 1.7) * UI_SCALE
    local dw = math.min(320 * u, math.floor(w * 0.38))
    local x0, y0, y1 = w - dw, 0, bar_top
    if y1 < 60 then y1 = h end
    draw_box(ass, x0, y0, w, y1, 0, "121214", 0.96)
    draw_box(ass, x0, y0, x0 + 1, y1, 0, WHITE, 0.14)

    -- 窄抽屉收起标题（见 #14）：dw < 212 时“随机”会盖住标题“列表”两字。
    if dw >= 212 then
        draw_text(ass, x0 + 14 * u, 15 * u, 14 * u, WHITE, 1, "播放列表", true)
    end
    -- 头部工具：随机 / 清空 / 关闭。
    local hx = w - 14 * u
    local function head_btn(id, label, on, bw)
        hx = hx - bw
        local bx = hx
        if S.hover == id then
            draw_box(ass, bx, 10 * u, bx + bw, 34 * u, 5 * u, WHITE, 0.14)
        elseif on then
            draw_box(ass, bx, 10 * u, bx + bw, 34 * u, 5 * u, GREEN, 0.16)
        else
            draw_box(ass, bx, 10 * u, bx + bw, 34 * u, 5 * u, WHITE, 0.08)
        end
        draw_text_c(ass, bx + bw / 2, 15 * u, 12.5 * u, on and GREEN or WHITE, 1, label)
        add_hit(id, bx, 10 * u, bx + bw, 34 * u, "drawer-btn", id)
        hx = hx - 6 * u
    end
    -- 按钮组共 128px：dw < 150 时只留关闭，否则溢出抽屉左边缘（见 #14）。
    local close_w = math.min(28 * u, dw - 8 * u)
    if close_w >= 16 * u then
        head_btn("drawer-close", "✕", false, close_w)
    end
    if dw >= 150 then
        head_btn("drawer-clear", "清空", false, 44 * u)
        head_btn("drawer-shuffle", "随机", S.shuffle, 44 * u)
    end

    local list_y = 48 * u
    local row_h = 36 * u
    local n = #S.playlist
    if n == 0 then
        draw_text_c(ass, x0 + dw / 2, list_y + 20 * u, 14 * u, TEXT_DIM, 1, "列表为空")
        return
    end
    local visible = math.max(1, math.floor((y1 - list_y - 8 * u) / row_h))
    local max_scroll = math.max(0, n - visible)
    S.drawer_scroll = clamp(S.drawer_scroll, 0, max_scroll)
    -- 溢出时底部放 ▲▼ 翻页。
    local list_bottom = y1 - 8 * u
    if max_scroll > 0 then
        list_bottom = y1 - 34 * u
        local up_x, dn_x = x0 + dw / 2 - 34 * u, x0 + dw / 2 + 6 * u
        draw_box(ass, up_x, y1 - 30 * u, up_x + 28 * u, y1 - 6 * u, 5 * u, "2A2A2E", 1)
        draw_text_c(ass, up_x + 14 * u, y1 - 26 * u, 12.5 * u, WHITE, 1, "▲")
        draw_box(ass, dn_x, y1 - 30 * u, dn_x + 28 * u, y1 - 6 * u, 5 * u, "2A2A2E", 1)
        draw_text_c(ass, dn_x + 14 * u, y1 - 26 * u, 12.5 * u, WHITE, 1, "▼")
        add_hit("drawer-up", up_x, y1 - 30 * u, up_x + 28 * u, y1 - 6 * u,
                "drawer-scroll", -1)
        add_hit("drawer-down", dn_x, y1 - 30 * u, dn_x + 28 * u, y1 - 6 * u,
                "drawer-scroll", 1)
    end
    for vi = 1, visible do
        local i = S.drawer_scroll + vi
        if i > n then break end
        local it = S.playlist[i]
        local ry = list_y + (vi - 1) * row_h
        if ry + row_h > list_bottom then break end
        local is_cur = (i - 1) == S.playlist_pos
        local hid = "drawer-row-" .. i
        if is_cur then
            draw_box(ass, x0 + 6 * u, ry, w - 6 * u, ry + row_h - 2 * u, 6 * u, GREEN, 0.16)
        elseif S.hover == hid then
            draw_box(ass, x0 + 6 * u, ry, w - 6 * u, ry + row_h - 2 * u, 6 * u, WHITE, 0.08)
        end
        local num = is_cur and "▶" or tostring(i)
        draw_text(ass, x0 + 16 * u, ry + 9 * u, 12.5 * u, is_cur and GREEN or TEXT_DIM, 1,
                  num, is_cur)
        -- 已看完徽标（见 #22）：下标在 user-data/zydrive/done 数组里且不是
        -- 当前行时，行尾画绿色“已看完”（原型 v3 同款，当前行不画）。
        local show_done = not is_cur and S.done_idx
            and S.done_idx[i - 1] == true
        local name_w = dw - 62 * u - (is_cur and 0 or 26 * u)
            - (show_done and 44 * u or 0)
        draw_text(ass, x0 + 40 * u, ry + 9 * u, 14 * u, WHITE, 1,
                  truncate(it.title, name_w, 14 * u))
        if show_done then
            draw_text_r(ass, w - 12 * u, ry + 9 * u, 12 * u, GREEN, 1, "已看完")
        end
        if not is_cur and S.hover == hid then
            local rm_x = show_done and (w - 72 * u) or (w - 28 * u)
            draw_text(ass, rm_x, ry + 9 * u, 14 * u, TEXT_DIM, 1, "✕")
            add_hit("drawer-rm-" .. i, rm_x - 4 * u, ry + 4 * u, rm_x + 20 * u,
                    ry + row_h - 4 * u, "drawer-rm", i - 1)
        end
        add_hit(hid, x0 + 6 * u, ry, w - 6 * u, ry + row_h - 2 * u, "drawer-row", i - 1)
    end
end

----------------------------------------------------------------------
-- 总渲染
----------------------------------------------------------------------
local function render()
    local w, h = screen_size()
    overlay.res_x = w
    overlay.res_y = h
    hits = {}
    if not S.visible then
        overlay.data = ""
        overlay:update()
        return
    end
    local ass = assdraw.ass_new()
    local bar_top = render_bar(ass, w, h)
    render_menu(ass, w, h, bar_top)
    render_drawer(ass, w, h, bar_top)
    overlay.data = ass.text
    overlay:update()
end

----------------------------------------------------------------------
-- 鼠标输入：点击命中判定 + 拖动 + 悬停唤醒
----------------------------------------------------------------------
local function seek_to_frac(x, hit)
    if S.duration == nil or S.duration <= 0 then return end
    local frac = clamp((x - hit.x0) / (hit.x1 - hit.x0), 0, 1)
    cmd("seek", frac * S.duration, "absolute")
end

local function vol_to_frac(x, hit)
    local frac = clamp((x - hit.x0) / (hit.x1 - hit.x0), 0, 1)
    local v = round(frac * 130)
    setnum("volume", v)
    if v > 0 and S.mute then setbool("mute", false) end
end

local function slider_to_frac(x, hit, it)
    local frac = clamp((x - hit.x0) / (hit.x1 - hit.x0), 0, 1)
    local v = it.min + frac * (it.max - it.min)
    it.set(round(v))
end

local function on_click()
    local mpos = getn("mouse-pos", nil)
    if type(mpos) ~= "table" then return end
    local x, y = mpos.x, mpos.y
    if x == nil or y == nil then return end
    local was_visible = S.visible
    wake()
    -- 控制条隐藏时，第一次点击只唤醒，不触发任何按钮。
    if not was_visible then
        render()
        return
    end
    local hit = hit_at(x, y)
    -- mpv 不向脚本暴露鼠标左键的松开事件：一次新的按下意味着上一次
    -- 拖动已经结束（用户已松开）。不是滑条的点击先清掉旧拖动态，
    -- 否则松开后控制条永远不自动隐藏、移动鼠标还会继续改滑条。
    if S.dragging ~= nil and (hit == nil or (hit.kind ~= "seek"
            and hit.kind ~= "vol" and hit.kind ~= "menu-slider")) then
        S.dragging = nil
    end
    if hit ~= nil then
        if hit.kind == "btn" then
            do_button(hit.data or hit.id)
        elseif hit.kind == "seek" then
            S.dragging = { kind = "seek", y0 = hit.y0, y1 = hit.y1,
                           x0 = hit.x0, x1 = hit.x1 }
            S.last_drag_move = mp.get_time()
            seek_to_frac(x, hit)
        elseif hit.kind == "vol" then
            S.dragging = { kind = "vol", y0 = hit.y0, y1 = hit.y1,
                           x0 = hit.x0, x1 = hit.x1 }
            S.last_drag_move = mp.get_time()
            vol_to_frac(x, hit)
        elseif hit.kind == "menu-item" then
            local it = hit.data
            local ok, err = pcall(it.fn)
            if not ok then toast("操作失败") end
            if not it.keep then S.menu = nil end
            poll_props()
        elseif hit.kind == "menu-step" then
            pcall(hit.data)
            poll_props()
        elseif hit.kind == "menu-slider" then
            S.dragging = { kind = "menu-slider", it = hit.data,
                           x0 = hit.x0, x1 = hit.x1,
                           y0 = hit.y0, y1 = hit.y1 }
            S.last_drag_move = mp.get_time()
            slider_to_frac(x, hit, hit.data)
            poll_props()
        elseif hit.kind == "menu-seg" then
            pcall(hit.data.fn, hit.data.value)
            poll_props()
        elseif hit.kind == "menu-toggle" then
            pcall(hit.data.fn)
            poll_props()
        elseif hit.kind == "drawer-row" then
            cmd("playlist-play-index", hit.data)
            poll_props()
        elseif hit.kind == "drawer-rm" then
            cmd("playlist-remove", hit.data)
            poll_props()
        elseif hit.kind == "drawer-btn" then
            if hit.data == "drawer-shuffle" then toggle_shuffle()
            elseif hit.data == "drawer-clear" then clear_except_current()
            elseif hit.data == "drawer-close" then S.drawer = false end
            poll_props()
        elseif hit.kind == "drawer-scroll" then
            S.drawer_scroll = S.drawer_scroll + hit.data
        elseif hit.kind == "menu-scroll" then
            S.menu_scroll = math.max(0, (S.menu_scroll or 0) + hit.data)
        end
        render()
        return
    end
    -- 点在所有控件之外：先关菜单 / 再关抽屉 / 最后当作画面点击（暂停切换，
    -- 与 mpv 默认的鼠标左键行为一致；默认按键本身未被改动）。
    if S.menu ~= nil then
        S.menu = nil
        render()
        return
    end
    if S.drawer then
        S.drawer = false
        render()
        return
    end
    cmd("cycle", "pause")
    poll_props()
    render()
end

local function on_move()
    local mpos = getn("mouse-pos", nil)
    if type(mpos) ~= "table" then return end
    local x, y = mpos.x, mpos.y
    if x == nil or y == nil then return end
    wake()
    local hit = hit_at(x, y)
    local new_hover = hit and hit.id or nil
    if new_hover ~= S.hover then S.hover = new_hover end
    -- 拖动中：鼠标离开滑条纵带即结束拖动，避免松开后移动仍误触发。
    if S.dragging ~= nil then
        local d = S.dragging
        S.last_drag_move = mp.get_time()
        if y < d.y0 - 14 or y > d.y1 + 14 then
            S.dragging = nil
        elseif d.kind == "seek" then
            -- 用按下时记下的滑条范围换算，鼠标横向移出滑条也不丢拖动。
            seek_to_frac(x, { x0 = d.x0, x1 = d.x1 })
        elseif d.kind == "vol" then
            vol_to_frac(x, { x0 = d.x0, x1 = d.x1 })
        elseif d.kind == "menu-slider" then
            slider_to_frac(x, { x0 = d.x0, x1 = d.x1 }, d.it)
            poll_props()
        end
    end
    render()
end

----------------------------------------------------------------------
-- 定时刷新（0.25 秒）：轮询进度/缓冲/定时倒计时 + 自动隐藏。
----------------------------------------------------------------------
mp.add_periodic_timer(0.25, function()
    local ok, err = pcall(poll_props)
    if not ok then return end
    local now = mp.get_time()
    -- 拖动态兜底：1 秒内没有拖动中的鼠标移动就清掉（用户早已松开，
    -- 只是没再点按）。否则控制条会被 dragging 永久挡住不隐藏。
    if S.dragging ~= nil and now - (S.last_drag_move or 0) > 1 then
        S.dragging = nil
    end
    if S.visible and not S.paused and S.menu == nil and not S.drawer
            and S.dragging == nil
            and now - S.last_activity > HIDE_AFTER then
        S.visible = false
    end
    local ok2 = pcall(render)
    if not ok2 then
        -- 渲染异常时清掉 overlay，不让半截画面残留，也不崩脚本。
        overlay.data = ""
        pcall(function() overlay:update() end)
    end
end)

----------------------------------------------------------------------
-- 事件与属性观察（即时刷新；time-pos 靠定时轮询，不单独观察）
----------------------------------------------------------------------
mp.register_event("file-loaded", function()
    poll_props()
    wake()
    S.menu = nil
    -- 恢复 OSD：实际 seek 由 Go 做，脚本只提示一句。
    if RESUME_POS > 0 then
        toast("已从 " .. fmt_time(RESUME_POS) .. " 继续播放", 3)
    end
    -- 只提示一次：同一会话内切集不再误报（见 #19）。
    RESUME_POS = 0
    render()
end)

mp.register_event("playback-restart", function()
    poll_props()
    render()
end)

mp.register_event("end-file", function()
    poll_props()
    render()
end)

local OBSERVED = {
    "pause", "duration", "volume", "mute", "speed",
    "sid", "aid", "secondary-sid", "fullscreen", "ontop",
    "ab-loop-a", "ab-loop-b", "sub-delay", "audio-delay",
    "sub-font-size", "sub-pos", "audio-pitch-correction",
    "audio-device", "brightness", "contrast", "saturation", "hue",
    "video-rotate", "video-aspect-override",
    "playlist-pos", "track-list", "playlist", "chapter-list",
    "audio-device-list", "demuxer-cache-state",
    "user-data/zydrive/timer", "user-data/zydrive/timer-left",
    "user-data/zydrive/done",
}
for _, prop in ipairs(OBSERVED) do
    mp.observe_property(prop, "native", function()
        pcall(poll_props)
        pcall(render)
    end)
end

----------------------------------------------------------------------
-- 鼠标绑定（不改 mpv 默认按键：空格/方向键/f/m 照常可用）
----------------------------------------------------------------------
mp.add_key_binding("mouse_btn0", "zydrive-click", on_click)
mp.add_key_binding("mouse_move", "zydrive-move", on_move)

----------------------------------------------------------------------
-- 启动
----------------------------------------------------------------------
S.last_activity = mp.get_time()
poll_props()
render()
