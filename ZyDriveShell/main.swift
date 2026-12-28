// SPDX-License-Identifier: MPL-2.0
// ZyDriveShell — Swift shell (docs/swift-shell-plan.md stages
// 0-2). NSWindow + WKWebView + tray + full menus, launching and
// supervising the Go core (zydrive-core) as a child process and
// injecting a globalThis.mygo-compatible bridge so the existing
// frontend runs unchanged: RPC over fetch, events over
// fetch-stream SSE (Authorization header, token never in a URL),
// native file drop, zydrive-preview:// scheme forwarded to the
// core, shell callbacks (NSOpenPanel pickers, open-at-login
// LaunchAgent) relayed from core shell:* events.
import AppKit
import Carbon
import FileProvider
import UniformTypeIdentifiers
import UserNotifications
import WebKit

func shellLog(_ msg: String) {
    FileHandle.standardError.write(Data("[shell] \(msg)\n".utf8))
}

// Cold-start probe (plan stage 3): same [cold-start] line
// shape and desktop.log landing as the mygo shell, opt-in via
// ZYDRIVE_COLD_START_PROBE=1. t0 is shell launch; it is passed
// to the core so core-side stages share this t0.
let coldStartT0 = Date()
let coldStartEnabled = ProcessInfo.processInfo.environment["ZYDRIVE_COLD_START_PROBE"] == "1"
var coldStartMarked = Set<String>()
func coldStartMark(_ stage: String) {
    guard coldStartEnabled, !coldStartMarked.contains(stage) else { return }
    coldStartMarked.insert(stage)
    let ms = Int(Date().timeIntervalSince(coldStartT0) * 1000)
    let line = "[cold-start] shell=swift stage=\(stage) elapsed_ms=\(ms)"
    shellLog(line)
    let configDir = ProcessInfo.processInfo.environment["ZYDRIVE_CONFIG_DIR"]
        ?? FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".config/zy-drive").path
    let logPath = (configDir as NSString).appendingPathComponent("logs/desktop.log")
    if let fh = FileHandle(forWritingAtPath: logPath) {
        fh.seekToEndOfFile()
        fh.write(Data((line + "\n").utf8))
        fh.closeFile()
    }
}

let shellKind = "Swift 壳"
func shellVersion() -> String {
    if let v = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String, !v.isEmpty {
        return v
    }
    return ProcessInfo.processInfo.environment["ZYDRIVE_SHELL_VERSION"] ?? ""
}

// MARK: - Single instance

// Lock-file based (plan §3): a second launch pokes the first via
// a distributed notification to show its window, then exits, so
// two cores never write the same config DB.
final class SingleInstance {
    private var fd: Int32 = -1
    static let activateNotification = Notification.Name("com.luckzk.zy-drive.shell.activate")

    func acquire() -> Bool {
        let dir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/Application Support/ZyDrive")
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let path = dir.appendingPathComponent("shell.lock").path
        fd = open(path, O_CREAT | O_RDWR, 0o600)
        guard fd >= 0 else { return true } // cannot lock: don't block startup
        if flock(fd, LOCK_EX | LOCK_NB) != 0 {
            DistributedNotificationCenter.default().postNotificationName(
                Self.activateNotification, object: nil, userInfo: nil, deliverImmediately: true)
            shellLog("another shell instance is running; asked it to show its window")
            return false
        }
        return true
    }
}

// MARK: - Core process (supervised)

final class CoreProcess {
    let token = UUID().uuidString + UUID().uuidString
    private var process: Process?
    private(set) var addr: String?
    var onReady: ((String) -> Void)?
    var onExit: ((Int32) -> Void)?

    var isRunning: Bool { process?.isRunning ?? false }

    func locateCore() -> String? {
        let env = ProcessInfo.processInfo.environment
        var candidates: [String] = []
        if let p = env["ZYDRIVE_CORE_BIN"] { candidates.append(p) }
        let exeDir = (Bundle.main.executablePath as NSString?)?.deletingLastPathComponent ?? "."
        candidates += [
            (exeDir as NSString).appendingPathComponent("../Helpers/zydrive-core"),
            (exeDir as NSString).appendingPathComponent("zydrive-core"),
            "zydrive-core",
        ]
        return candidates.first { FileManager.default.isExecutableFile(atPath: $0) }
    }

    func start() {
        guard let bin = locateCore() else {
            shellLog("zydrive-core not found (set ZYDRIVE_CORE_BIN)")
            onExit?(-1)
            return
        }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: bin)
        var args: [String] = []
        let env0 = ProcessInfo.processInfo.environment
        if let fd = env0["ZYDRIVE_FRONTEND_DIR"] { args += ["--frontend-dir", fd] }
        if let cd = env0["ZYDRIVE_CONFIG_DIR"] { args += ["--config-dir", cd] }
        if let extra = env0["ZYDRIVE_CORE_ARGS"] {
            args += extra.split(separator: " ").map(String.init)
        }
        p.arguments = args
        var env = env0
        env["ZYDRIVE_CORE_TOKEN"] = token
        if coldStartEnabled {
            env["ZYDRIVE_COLD_START_T0_MS"] = String(Int(coldStartT0.timeIntervalSince1970 * 1000))
        }
        p.environment = env
        let out = Pipe()
        p.standardOutput = out
        p.standardError = FileHandle.standardError
        out.fileHandleForReading.readabilityHandler = { [weak self] fh in
            let data = fh.availableData
            guard !data.isEmpty, let text = String(data: data, encoding: .utf8) else { return }
            for line in text.split(separator: "\n") {
                shellLog("core stdout: \(line)")
                if line.hasPrefix("ZYCORE_READY "),
                   let json = String(line.dropFirst("ZYCORE_READY ".count)).data(using: .utf8),
                   let obj = try? JSONSerialization.jsonObject(with: json) as? [String: Any],
                   let addr = obj["addr"] as? String {
                    // Half-update guard (plan §5): shell and core
                    // ship in one bundle at one version; a mismatch
                    // means a partial overwrite — refuse to load
                    // the page against a foreign core.
                    let coreVersion = obj["version"] as? String ?? ""
                    let sv = shellVersion()
                    if !sv.isEmpty, !coreVersion.isEmpty, sv != coreVersion {
                        shellLog("version mismatch shell=\(sv) core=\(coreVersion); refusing")
                        DispatchQueue.main.async {
                            let alert = NSAlert()
                            alert.messageText = "ZyDrive 组件版本不一致"
                            alert.informativeText = "桌面壳 \(sv) 与核心 \(coreVersion) 不是同一版（多半是更新只覆盖了一半）。请重新安装完整的 ZyDrive.app 后再打开。"
                            alert.addButton(withTitle: "退出")
                            alert.runModal()
                            NSApp.terminate(nil)
                        }
                        return
                    }
                    DispatchQueue.main.async {
                        self?.addr = addr
                        self?.onReady?(addr)
                    }
                }
            }
        }
        p.terminationHandler = { [weak self] proc in
            shellLog("core exited status=\(proc.terminationStatus)")
            DispatchQueue.main.async {
                self?.addr = nil
                self?.onExit?(proc.terminationStatus)
            }
        }
        do {
            try p.run()
            process = p
            shellLog("core launched pid=\(p.processIdentifier) bin=\(bin)")
        } catch {
            shellLog("core launch failed: \(error)")
            onExit?(-1)
        }
    }

    func stop() {
        guard let p = process, p.isRunning else { return }
        p.terminate() // SIGTERM: core shuts down gracefully then exits
        let deadline = Date().addingTimeInterval(10)
        while p.isRunning && Date() < deadline {
            Thread.sleep(forTimeInterval: 0.1)
        }
        if p.isRunning { kill(p.processIdentifier, SIGKILL) }
    }

    // Authenticated core API call from the shell itself.
    // Completion always lands on the main queue, including the
    // core-not-up case (callers rebuild menus inside it; doing
    // that synchronously inside NSMenuDelegate.menuNeedsUpdate
    // would re-enter the menu while AppKit is still in it).
    func api(_ method: String, _ path: String, body: [String: Any]? = nil,
             timeout: TimeInterval? = nil,
             completion: @escaping ([String: Any]?) -> Void) {
        guard let addr = addr, let url = URL(string: "http://\(addr)\(path)") else {
            DispatchQueue.main.async { completion(nil) }
            return
        }
        var req = URLRequest(url: url)
        req.httpMethod = method
        if let timeout = timeout { req.timeoutInterval = timeout }
        req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if let body = body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONSerialization.data(withJSONObject: body)
        }
        URLSession.shared.dataTask(with: req) { data, _, _ in
            var out: [String: Any]?
            if let data = data {
                out = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
            }
            DispatchQueue.main.async { completion(out) }
        }.resume()
    }

    // DesktopService RPC from the shell (menu-bar actions):
    // POST /api/rpc {method, args} -> {result} | {error}. The
    // core's error text is already human wording; only the
    // internal "app: " prefix is stripped before it reaches a
    // notification. The raw error goes to the shell log.
    func rpc(_ method: String, args: [Any], timeout: TimeInterval = 120,
             completion: @escaping (Any?, String?) -> Void) {
        api("POST", "/api/rpc", body: ["method": method, "args": args],
            timeout: timeout) { out in
            guard let out = out else {
                shellLog("rpc \(method) failed: core unreachable")
                completion(nil, "没连上 ZyDrive 核心，请打开主窗口看看")
                return
            }
            if let raw = out["error"] as? String, !raw.isEmpty {
                shellLog("rpc \(method) failed: \(raw)")
                var msg = raw
                if msg.hasPrefix("app: ") { msg = String(msg.dropFirst("app: ".count)) }
                completion(nil, msg)
                return
            }
            let result = out["result"]
            completion(result is NSNull ? nil : result, nil)
        }
    }
}

// MARK: - Open at login (LaunchAgent, same route as fpdaemon)

enum LoginItem {
    static let label = "com.luckzk.zy-drive.shell"
    static var plistPath: String {
        FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent("Library/LaunchAgents/\(label).plist").path
    }
    static var isEnabled: Bool { FileManager.default.fileExists(atPath: plistPath) }

    static func set(_ on: Bool) throws {
        if !on {
            try? FileManager.default.removeItem(atPath: plistPath)
            shellLog("login item removed")
            return
        }
        // ProgramArguments: the .app via open(1) when bundled so
        // LaunchServices applies bundle identity; bare binary
        // path otherwise (dev/prototype).
        let args: [String]
        if Bundle.main.bundlePath.hasSuffix(".app") {
            args = ["/usr/bin/open", Bundle.main.bundlePath]
        } else if let exe = Bundle.main.executablePath {
            args = [exe]
        } else {
            throw NSError(domain: "shell", code: 10,
                          userInfo: [NSLocalizedDescriptionKey: "找不到 ZyDrive 程序路径，无法设置开机启动"])
        }
        let plist: [String: Any] = [
            "Label": label,
            "ProgramArguments": args,
            "RunAtLoad": true,
        ]
        let data = try PropertyListSerialization.data(fromPropertyList: plist, format: .xml, options: 0)
        try FileManager.default.createDirectory(
            atPath: (plistPath as NSString).deletingLastPathComponent,
            withIntermediateDirectories: true)
        try data.write(to: URL(fileURLWithPath: plistPath))
        shellLog("login item installed: \(args.joined(separator: " "))")
    }
}


// MARK: - Preview scheme handler (zydrive-preview:// -> core)

final class PreviewSchemeHandler: NSObject, WKURLSchemeHandler {
    var coreAddr: String?
    var token: String = ""
    private var tasks: [ObjectIdentifier: URLSessionDataTask] = [:]

    func webView(_ webView: WKWebView, start task: WKURLSchemeTask) {
        guard let addr = coreAddr, let url = task.request.url else {
            task.didFailWithError(NSError(domain: "shell", code: 1))
            return
        }
        var rest = url.absoluteString
        if let r = rest.range(of: "://") { rest = String(rest[r.upperBound...]) }
        guard let target = URL(string: "http://\(addr)/api/preview/\(rest)") else {
            task.didFailWithError(NSError(domain: "shell", code: 2))
            return
        }
        var req = URLRequest(url: target)
        req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if let range = task.request.value(forHTTPHeaderField: "Range") {
            req.setValue(range, forHTTPHeaderField: "Range")
        }
        let dataTask = URLSession.shared.dataTask(with: req) { [weak self] data, resp, err in
            DispatchQueue.main.async {
                self?.tasks.removeValue(forKey: ObjectIdentifier(task as AnyObject))
                if let err = err { task.didFailWithError(err); return }
                if let resp = resp { task.didReceive(resp) }
                if let data = data { task.didReceive(data) }
                task.didFinish()
            }
        }
        tasks[ObjectIdentifier(task as AnyObject)] = dataTask
        dataTask.resume()
    }

    func webView(_ webView: WKWebView, stop task: WKURLSchemeTask) {
        tasks.removeValue(forKey: ObjectIdentifier(task as AnyObject))?.cancel()
    }
}

// MARK: - WebView with native file drop

final class ShellWebView: WKWebView {
    override func performDragOperation(_ sender: NSDraggingInfo) -> Bool {
        let pb = sender.draggingPasteboard
        if let urls = pb.readObjects(forClasses: [NSURL.self],
                                      options: [.urlReadingFileURLsOnly: true]) as? [URL],
           !urls.isEmpty {
            let p = convert(sender.draggingLocation, from: nil)
            let payload: [String: Any] = [
                "paths": urls.map { $0.path },
                "x": p.x, "y": bounds.height - p.y,
            ]
            if let json = try? JSONSerialization.data(withJSONObject: payload),
               let text = String(data: json, encoding: .utf8) {
                evaluateJavaScript("window.__zyDispatch && window.__zyDispatch('mygo:file-drop', \(text))")
                shellLog("file-drop \(urls.count) path(s)")
                return true
            }
        }
        return super.performDragOperation(sender)
    }
}

// MARK: - Bridge JS (globalThis.mygo, mygo-runtime compatible)

func bridgeJS(token: String) -> String {
    return """
    (function(){
      const TOKEN = \(jsonString(token));
      window.__zyShell = {kind: \(jsonString(shellKind)), version: \(jsonString(shellVersion()))};
      const listeners = {};
      function dispatch(name, payload){
        (listeners[name]||[]).slice().forEach(fn=>{ try{ fn(payload); }catch(e){ console.error(e); } });
      }
      window.__zyDispatch = dispatch;
      async function callWith(method, args){
        const resp = await fetch('/api/rpc', {method:'POST',
          headers:{'Content-Type':'application/json','Authorization':'Bearer '+TOKEN},
          body: JSON.stringify({method: method, args: args||[]})});
        const out = await resp.json().catch(()=>null);
        if(!resp.ok){ const e=new Error((out && out.error) || ('core rpc '+resp.status)); e.name='CallError'; throw e; }
        if(out && out.error){ const e=new Error(out.error); e.name='CallError'; throw e; }
        return out ? out.result : null;
      }
      function on(name, listener){
        (listeners[name] = listeners[name]||[]).push(listener);
        return function(){ listeners[name] = (listeners[name]||[]).filter(f=>f!==listener); };
      }
      function shellMsg(action, extra){
        const m = Object.assign({action: action}, extra||{});
        if(window.webkit && window.webkit.messageHandlers.shell)
          window.webkit.messageHandlers.shell.postMessage(m);
      }
      // Events via fetch-stream SSE so the token rides the
      // Authorization header, never a URL (plan stage 2).
      let backoff = 1000;
      async function connectEvents(){
        try {
          const resp = await fetch('/api/events', {headers:{'Authorization':'Bearer '+TOKEN}});
          if(!resp.ok || !resp.body) throw new Error('events '+resp.status);
          backoff = 1000;
          console.log('[bridge] events connected');
          const reader = resp.body.getReader();
          const decoder = new TextDecoder();
          let buf = '';
          for(;;){
            const {done, value} = await reader.read();
            if(done) break;
            buf += decoder.decode(value, {stream:true});
            let idx;
            while((idx = buf.indexOf('\\n\\n')) >= 0){
              const block = buf.slice(0, idx); buf = buf.slice(idx+2);
              let name = 'message', data = '';
              block.split('\\n').forEach(function(line){
                if(line.startsWith('event:')) name = line.slice(6).trim();
                else if(line.startsWith('data:')) data += line.slice(5).trim();
              });
              if(!data) continue;
              let payload = {}; try{ payload = JSON.parse(data); }catch(e){}
              if(name.startsWith('shell:')){
                shellMsg('shell-event', {name: name, payload: payload});
              } else {
                dispatch(name, payload);
              }
            }
          }
        } catch(e){ console.log('[bridge] events error', e && e.message); }
        setTimeout(connectEvents, backoff);
        backoff = Math.min(backoff*2, 15000);
      }
      connectEvents();
      // Clipboard: WKWebView navigator.clipboard needs a secure
      // context; loopback http may not qualify, so fall back to
      // the native pasteboard through the shell.
      try {
        const clip = navigator.clipboard;
        if(clip && clip.writeText){
          const orig = clip.writeText.bind(clip);
          clip.writeText = function(text){
            return orig(text).catch(function(){ shellMsg('clipboard-write', {text: String(text)}); });
          };
        } else if(!clip){
          Object.defineProperty(navigator, 'clipboard', {value: {
            writeText: function(text){ shellMsg('clipboard-write', {text: String(text)}); return Promise.resolve(); },
            readText: function(){ return Promise.reject(new Error('clipboard read via shell not supported')); }
          }});
        }
      } catch(e){ console.log('[bridge] clipboard shim skipped', e); }
      globalThis.mygo = {
        call: function(method){ return callWith(method, Array.prototype.slice.call(arguments,1)); },
        callWith: callWith,
        on: on,
        once: function(name, listener){
          const off = on(name, function(p){ off(); listener(p); });
          return off;
        },
        channel: function(){ throw new Error('channel not supported in shell bridge'); },
        locale: navigator.language || 'zh-CN',
        dir: 'ltr',
        preferences: {},
        windowActive: true,
        window: {
          minimize: async function(){ shellMsg('minimize'); },
          maximize: async function(){ shellMsg('zoom'); },
          unmaximize: async function(){ shellMsg('zoom'); },
          toggleMaximize: async function(){ shellMsg('zoom'); },
          isMaximized: async function(){ return false; },
          toggleFullScreen: async function(){ shellMsg('fullscreen'); },
          close: async function(){ shellMsg('close'); },
          setTitle: async function(t){ shellMsg('title', {title: t}); }
        }
      };
      console.log('[bridge] globalThis.mygo installed');
    })();
    """
}

func jsonString(_ s: String) -> String {
    let data = try! JSONSerialization.data(withJSONObject: [s])
    let text = String(data: data, encoding: .utf8)!
    return String(text.dropFirst().dropLast())
}


// MARK: - Menu-bar helpers (full menu, preview fragment.html)
//
// The status menu is a native NSMenu so light/dark follows the
// system; nothing here hard-codes menu colours. The only
// self-drawn parts are the two-line status header and the sync
// progress bar, both NSMenuItem custom views (a disabled
// NSMenuItem would grey the status text out, but the preview
// keeps it at normal strength; a custom view also gives the
// second line and the clickable expired-auth state).

// Loose JSON field readers for /api/menu-status: the shell
// must not break if the core adds/renames optional fields, so
// every read has a neutral default instead of a Decodable
// contract that fails the whole menu on one surprise field.
func menuStr(_ v: Any?) -> String {
    if let s = v as? String { return s }
    if let n = v as? NSNumber { return n.stringValue }
    return ""
}
func menuBool(_ v: Any?) -> Bool {
    if let b = v as? Bool { return b }
    if let n = v as? NSNumber { return n.boolValue }
    return false
}
func menuInt(_ v: Any?) -> Int {
    if let n = v as? NSNumber { return n.intValue }
    if let s = v as? String { return Int(s) ?? 0 }
    return 0
}
func menuDouble(_ v: Any?) -> Double {
    if let n = v as? NSNumber { return n.doubleValue }
    if let s = v as? String { return Double(s) ?? 0 }
    return 0
}
func menuDicts(_ v: Any?) -> [[String: Any]] {
    (v as? [[String: Any]]) ?? []
}

// expiredMounts is a list of drives in both the full and the
// light status; tolerate a bare count so a shape tweak on the
// core side cannot silently turn the orange dot off.
func menuExpiredCount(_ v: Any?) -> Int {
    if let list = v as? [Any] { return list.count }
    return max(menuInt(v), 0)
}

// Backend menu-action errors are already human wording
// (desensitised core-side) and are shown as-is. The fallback
// only guards the shell against an empty or clearly raw
// string (no Chinese, or a dump-length blob) reaching a
// notification; the raw text always goes to the shell log.
func menuHumanError(_ raw: String, fallback: String) -> String {
    var msg = raw.trimmingCharacters(in: .whitespacesAndNewlines)
    if msg.hasPrefix("app: ") { msg = String(msg.dropFirst("app: ".count)) }
    let hasChinese = msg.unicodeScalars.contains {
        (0x3400...0x9FFF).contains(Int($0.value))
    }
    guard hasChinese, msg.count <= 200 else { return fallback }
    return msg
}

// Menu titles size the whole menu; a very long drive/job name
// must not stretch it across the screen.
func menuShort(_ s: String, limit: Int = 30) -> String {
    s.count <= limit ? s : String(s.prefix(limit - 1)) + "…"
}

// lastSyncAt / lastSuccessAt / createdAt may arrive as an
// ISO-8601 string or epoch seconds/millis; accept all three.
// Same-day times show HH:mm (preview), older ones get the date
// so "上次同步 23:02" never silently means yesterday.
func menuTimeText(_ v: Any?) -> String? {
    var date: Date?
    if let n = v as? NSNumber {
        let t = n.doubleValue
        if t > 0 { date = Date(timeIntervalSince1970: t > 1e12 ? t / 1000 : t) }
    } else if let s = v as? String, !s.isEmpty {
        let iso = ISO8601DateFormatter()
        iso.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        date = iso.date(from: s)
        if date == nil {
            iso.formatOptions = [.withInternetDateTime]
            date = iso.date(from: s)
        }
        if date == nil {
            let f = DateFormatter()
            f.locale = Locale(identifier: "en_US_POSIX")
            f.dateFormat = "yyyy-MM-dd HH:mm:ss"
            date = f.date(from: s)
        }
    }
    guard let date = date else { return nil }
    let f = DateFormatter()
    f.locale = Locale(identifier: "zh_CN")
    f.dateFormat = Calendar.current.isDateInToday(date) ? "HH:mm" : "M月d日 HH:mm"
    return f.string(from: date)
}

// Sync phase wording mirrors the run panel
// (frontend/src/pages/sync-jobs/run-panel.tsx). A phase the
// shell does not know yet (or one already in Chinese from the
// core) passes through instead of vanishing.
func menuPhaseText(_ phase: String, paused: Bool) -> String {
    // Waiting for the delete confirmation outranks the
    // generic paused wording: it needs the user's answer.
    if phase == "waiting-confirm" { return "等待你确认删除" }
    if paused { return "已暂停" }
    switch phase {
    case "scanning": return "扫描中"
    case "comparing": return "比对差异中"
    case "transferring": return "传输中"
    case "done": return "同步完成"
    case "failed": return "同步失败"
    case "cancelled": return "已取消"
    case "interrupted": return "已中断"
    case "unavailable": return "连不上 Agent，状态未知"
    case "", "running": return "运行中"
    default: return phase
    }
}

// Markdown image snippet, same escaping as the image-host
// page's formats() (frontend/src/pages/ImageHost.tsx): escape
// \ [ ] in the alt text, percent-encode ( ) in the URL.
func menuMarkdown(name: String, url: String) -> String {
    var alt = ""
    for ch in name {
        if ch == "\\" || ch == "[" || ch == "]" { alt.append("\\") }
        alt.append(ch)
    }
    let link = url.replacingOccurrences(of: "(", with: "%28")
        .replacingOccurrences(of: ")", with: "%29")
    return "![\(alt)](\(link))"
}

// Two-line status header as a custom view: coloured dot +
// semibold main line + muted sub line, at normal text
// strength (labelColor/secondaryLabelColor follow the menu's
// appearance). When clickable (expired auth) it highlights on
// hover and acts like a button: click closes the menu first,
// then runs the action.
final class MenuStatusView: NSView {
    private let onClick: (() -> Void)?
    private var hovering = false

    init(main: String, sub: String, dotColor: NSColor, onClick: (() -> Void)?) {
        self.onClick = onClick
        super.init(frame: NSRect(x: 0, y: 0, width: 300, height: sub.isEmpty ? 34 : 50))
        let dot = NSView(frame: NSRect(x: 14, y: 11, width: 9, height: 9))
        dot.wantsLayer = true
        dot.layer?.cornerRadius = 4.5
        dot.layer?.backgroundColor = dotColor.cgColor
        addSubview(dot)
        let mainLabel = NSTextField(labelWithString: main)
        mainLabel.frame = NSRect(x: 30, y: 7, width: 258, height: 18)
        mainLabel.font = NSFont.systemFont(ofSize: 13, weight: .semibold)
        mainLabel.textColor = .labelColor
        mainLabel.lineBreakMode = .byTruncatingTail
        mainLabel.autoresizingMask = [.width]
        addSubview(mainLabel)
        if !sub.isEmpty {
            let subLabel = NSTextField(labelWithString: sub)
            subLabel.frame = NSRect(x: 30, y: 27, width: 258, height: 16)
            subLabel.font = NSFont.systemFont(ofSize: 12)
            subLabel.textColor = .secondaryLabelColor
            subLabel.lineBreakMode = .byTruncatingTail
            subLabel.autoresizingMask = [.width]
            addSubview(subLabel)
        }
    }

    required init?(coder: NSCoder) { fatalError("not used") }
    override var isFlipped: Bool { true }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        trackingAreas.forEach { removeTrackingArea($0) }
        if onClick != nil {
            addTrackingArea(NSTrackingArea(
                rect: bounds,
                options: [.mouseEnteredAndExited, .activeAlways, .inVisibleRect],
                owner: self, userInfo: nil))
        }
    }

    override func mouseEntered(with event: NSEvent) { hovering = true; needsDisplay = true }
    override func mouseExited(with event: NSEvent) { hovering = false; needsDisplay = true }

    override func resetCursorRects() {
        if onClick != nil { addCursorRect(bounds, cursor: .pointingHand) }
    }

    override func draw(_ dirtyRect: NSRect) {
        guard hovering, onClick != nil else { return }
        NSColor.labelColor.withAlphaComponent(0.08).setFill()
        NSBezierPath(roundedRect: bounds.insetBy(dx: 5, dy: 2),
                     xRadius: 6, yRadius: 6).fill()
    }

    // Labels must not swallow the click: the whole header is
    // the button when clickable (and inert otherwise).
    override func hitTest(_ point: NSPoint) -> NSView? {
        let p = convert(point, from: superview)
        return bounds.contains(p) ? self : nil
    }

    override func mouseDown(with event: NSEvent) {
        guard let onClick = onClick else { return }
        enclosingMenuItem?.menu?.cancelTracking()
        onClick()
    }
}

// Thin sync progress bar under a running job (preview
// .zm-prog): track in label colour at low alpha so it reads
// in both appearances, fill system green.
final class MenuProgressView: NSView {
    private let fraction: Double

    init(percent: Double) {
        fraction = min(max(percent, 0), 100) / 100
        super.init(frame: NSRect(x: 0, y: 0, width: 272, height: 14))
    }

    required init?(coder: NSCoder) { fatalError("not used") }
    override var isFlipped: Bool { true }

    override func draw(_ dirtyRect: NSRect) {
        let track = NSRect(x: 32, y: 4, width: max(bounds.width - 46, 0), height: 4)
        NSColor.labelColor.withAlphaComponent(0.18).setFill()
        NSBezierPath(roundedRect: track, xRadius: 2, yRadius: 2).fill()
        if fraction > 0 {
            var fill = track
            fill.size.width = max(track.width * CGFloat(fraction), 4)
            NSColor.systemGreen.setFill()
            NSBezierPath(roundedRect: fill, xRadius: 2, yRadius: 2).fill()
        }
    }
}

// MARK: - App

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate,
                         WKScriptMessageHandler, WKNavigationDelegate, WKUIDelegate,
                         NSMenuDelegate, UNUserNotificationCenterDelegate {
    let core = CoreProcess()
    var window: NSWindow!
    var webView: ShellWebView!
    var statusItem: NSStatusItem!
    let previewHandler = PreviewSchemeHandler()
    var quitting = false
    var quitWaitingDecision = false
    var coreRestarts = 0
    var coreReadyOnce = false
    // Menu bar (full menu): tray menu rebuilt on every open
    // from a fresh /api/menu-status; the 30s poll only moves
    // the orange expired-auth dot on the cloud icon.
    var trayMenu: NSMenu!
    var trayBaseIcon: NSImage?
    var trayDotShown = false
    var lastMenuStatus: [String: Any]?
    var menuFetchSeq = 0
    // In-flight guards: a slow fetch must not stack up polls
    // or menu-open fetches behind it.
    var menuPollInFlight = false
    var menuFetchInFlight = false
    var menuPollTimer: Timer?
    var pageLoaded = false
    var pendingMenuRoute: [String: Any]?
    var hotKeyRegistered = false
    var hotKeyRef: EventHotKeyRef?
    var hotKeyHandlerRef: EventHandlerRef?
    var notificationDeniedLogged = false

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)
        DistributedNotificationCenter.default().addObserver(
            self, selector: #selector(showWindow),
            name: SingleInstance.activateNotification, object: nil)
        NSWorkspace.shared.notificationCenter.addObserver(
            self, selector: #selector(systemWillSleep),
            name: NSWorkspace.willSleepNotification, object: nil)
        buildMenu()
        buildWindow()
        buildTray()
        previewHandler.token = core.token
        core.onReady = { [weak self] addr in
            guard let self = self else { return }
            self.coreRestarts = 0
            self.previewHandler.coreAddr = addr
            let url = URL(string: "http://\(addr)/" + (coldStartEnabled ? "?coldstart=1" : ""))!
            shellLog("loading \(url)")
            self.pageLoaded = false
            self.webView.load(URLRequest(url: url))
            self.coreReadyOnce = true
            self.pollMenuStatusForDot()
        }
        core.onExit = { [weak self] status in
            guard let self = self else { return }
            // Clean core exit while a quit decision is pending
            // means the page confirmed via ConfirmExit and the
            // core quit hook fired: that IS the decision. The
            // shell must terminate, not restart the core and
            // wait out the 5s native fallback (2026-12-23
            // compile-Mac measurement: 5.8s quit, core already
            // gone and relaunched once).
            if self.quitting || (self.quitWaitingDecision && status == 0) {
                self.quitting = true
                self.quitWaitingDecision = false
                shellLog("core stopped for quit; terminating shell")
                NSApp.terminate(nil)
                return
            }
            self.scheduleCoreRestart(status: status)
        }
        core.start()
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
        shellLog("shell launched version=\(shellVersion()) kind=\(shellKind)")
        coldStartMark("window-created")
    }

    @objc func systemWillSleep() {
        shellLog("system will sleep (core/fpdaemon keep state in DB)")
    }

    // Core supervision: exponential backoff 1s..30s, give up
    // after 5 consecutive failures with a visible alert (plan §3).
    func scheduleCoreRestart(status: Int32) {
        coreRestarts += 1
        if coreRestarts > 5 {
            shellLog("core failed \(coreRestarts) times; giving up")
            let alert = NSAlert()
            alert.messageText = "ZyDrive 核心多次意外退出"
            alert.informativeText = "已自动重启 5 次仍失败。请查看日志 ~/.config/zy-drive/logs/desktop.log，或重新打开 ZyDrive。"
            alert.addButton(withTitle: "重新打开")
            alert.addButton(withTitle: "退出")
            if alert.runModal() == .alertFirstButtonReturn {
                coreRestarts = 0
                core.start()
            } else {
                quitting = true
                NSApp.terminate(nil)
            }
            return
        }
        let delay = min(pow(2.0, Double(coreRestarts - 1)), 30.0)
        shellLog("core died status=\(status); restart #\(coreRestarts) in \(delay)s")
        DispatchQueue.main.asyncAfter(deadline: .now() + delay) { [weak self] in
            guard let self = self, !self.quitting, !self.core.isRunning else { return }
            self.core.start()
        }
    }

    // MARK: Menus

    func buildMenu() {
        let main = NSMenu()

        let appItem = NSMenuItem()
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "关于 ZyDrive", action: #selector(showAbout), keyEquivalent: "")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "隐藏 ZyDrive", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        let hideOthers = appMenu.addItem(withTitle: "隐藏其他", action: #selector(NSApplication.hideOtherApplications(_:)), keyEquivalent: "h")
        hideOthers.keyEquivalentModifierMask = [.command, .option]
        appMenu.addItem(withTitle: "显示全部", action: #selector(NSApplication.unhideAllApplications(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "退出 ZyDrive", action: #selector(quit), keyEquivalent: "q")
        appItem.submenu = appMenu
        main.addItem(appItem)

        let fileItem = NSMenuItem()
        let file = NSMenu(title: "文件")
        file.addItem(withTitle: "显示主窗口", action: #selector(showWindow), keyEquivalent: "n")
        file.addItem(.separator())
        file.addItem(withTitle: "关闭窗口", action: #selector(closeWindow), keyEquivalent: "w")
        fileItem.submenu = file
        main.addItem(fileItem)

        let editItem = NSMenuItem()
        let edit = NSMenu(title: "编辑")
        edit.addItem(withTitle: "撤销", action: Selector(("undo:")), keyEquivalent: "z")
        edit.addItem(withTitle: "重做", action: Selector(("redo:")), keyEquivalent: "Z")
        edit.addItem(.separator())
        edit.addItem(withTitle: "剪切", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "复制", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "粘贴", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "全选", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = edit
        main.addItem(editItem)

        let viewItem = NSMenuItem()
        let view = NSMenu(title: "视图")
        view.addItem(withTitle: "重新加载", action: #selector(reloadPage), keyEquivalent: "r")
        view.addItem(.separator())
        view.addItem(withTitle: "放大", action: #selector(zoomIn), keyEquivalent: "+")
        view.addItem(withTitle: "缩小", action: #selector(zoomOut), keyEquivalent: "-")
        view.addItem(withTitle: "实际大小", action: #selector(zoomReset), keyEquivalent: "0")
        view.addItem(.separator())
        let fs = view.addItem(withTitle: "进入全屏幕", action: #selector(toggleFullScreen), keyEquivalent: "f")
        fs.keyEquivalentModifierMask = [.command, .control]
        viewItem.submenu = view
        main.addItem(viewItem)

        let windowItem = NSMenuItem()
        let win = NSMenu(title: "窗口")
        win.addItem(withTitle: "最小化", action: #selector(minimizeWindow), keyEquivalent: "m")
        win.addItem(withTitle: "缩放", action: #selector(zoomWindow), keyEquivalent: "")
        win.addItem(.separator())
        win.addItem(withTitle: "前置全部窗口", action: #selector(NSApplication.arrangeInFront(_:)), keyEquivalent: "")
        windowItem.submenu = win
        main.addItem(windowItem)
        NSApp.windowsMenu = win

        let helpItem = NSMenuItem()
        let help = NSMenu(title: "帮助")
        help.addItem(withTitle: "打开日志文件夹", action: #selector(openLogs), keyEquivalent: "")
        help.addItem(withTitle: "关于 ZyDrive", action: #selector(showAbout), keyEquivalent: "")
        helpItem.submenu = help
        main.addItem(helpItem)
        NSApp.helpMenu = help

        NSApp.mainMenu = main
    }

    @objc func showAbout() {
        let v = shellVersion()
        let alert = NSAlert()
        alert.messageText = "ZyDrive\(v.isEmpty ? "" : " \(v)")"
        alert.informativeText = "\(shellKind) + Go 核心构建（去 mygo 路线）\n挂载后台与同步引擎与桌面版一致。"
        alert.addButton(withTitle: "好")
        alert.runModal()
    }

    @objc func closeWindow() { window.orderOut(nil) }
    @objc func minimizeWindow() { window.miniaturize(nil) }
    @objc func zoomWindow() { window.zoom(nil) }
    @objc func reloadPage() { webView.reload() }
    @objc func zoomIn() { webView.pageZoom = min(webView.pageZoom * 1.1, 3) }
    @objc func zoomOut() { webView.pageZoom = max(webView.pageZoom / 1.1, 0.5) }
    @objc func zoomReset() { webView.pageZoom = 1 }
    @objc func toggleFullScreen() { window.toggleFullScreen(nil) }
    @objc func openLogs() {
        let dir = FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".config/zy-drive/logs")
        NSWorkspace.shared.open(dir)
    }

    func buildWindow() {
        let config = WKWebViewConfiguration()
        config.setURLSchemeHandler(previewHandler, forURLScheme: "zydrive-preview")
        let script = WKUserScript(source: bridgeJS(token: core.token),
                                  injectionTime: .atDocumentStart, forMainFrameOnly: true)
        config.userContentController.addUserScript(script)
        config.userContentController.add(self, name: "shell")
        webView = ShellWebView(frame: NSRect(x: 0, y: 0, width: 1280, height: 800), configuration: config)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.registerForDraggedTypes([.fileURL])
        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1280, height: 800),
                          styleMask: [.titled, .closable, .miniaturizable, .resizable],
                          backing: .buffered, defer: false)
        window.title = "ZyDrive"
        window.minSize = NSSize(width: 960, height: 600)
        window.contentView = webView
        window.delegate = self
        window.setFrameAutosaveName("main")
        window.center()
        // Dock icon comes from the bundle icns; never set at
        // runtime (stage 2 requirement).
    }

    func buildTray() {
        // Variable length: the cloud is wide (398:281), a square
        // slot squeezed it to ~12pt tall and it read as a cropped
        // plate icon (2026-12-24 user screenshot). Display 18pt
        // tall, width by cloud aspect.
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        if let button = statusItem.button {
            // Only the bundled tray-icon.png (pure colour cloud,
            // transparent, from frontend/public/logo.svg). No env
            // or cwd candidates: a stray file must never become
            // the menu-bar icon, and the app icon (plate) must
            // never be substituted here.
            if let url = Bundle.main.url(forResource: "tray-icon", withExtension: "png"),
               let img = NSImage(contentsOf: url) {
                img.size = NSSize(width: 25.5, height: 18)
                img.isTemplate = false // colour cloud, never template (macOS 26 white-block lesson)
                trayBaseIcon = img
                button.image = img
                shellLog("tray icon loaded: \(url.path)")
            } else {
                shellLog("tray icon missing in bundle Resources, falling back to title")
                button.title = "Zy"
            }
            button.toolTip = "ZyDrive"
        }
        registerClipboardHotKey()
        trayMenu = NSMenu()
        trayMenu.delegate = self
        // Enabled state is managed per item below (disabled
        // transfer queue, expired drives stay clickable to
        // explain themselves, ...); AppKit auto-enabling would
        // override isEnabled for anything whose target responds.
        trayMenu.autoenablesItems = false
        rebuildTrayMenu(status: nil, placeholder: "正在获取状态…")
        statusItem.menu = trayMenu
        // Orange-dot poll: light status only, never rebuilds
        // the menu. A failed poll keeps the dot as it was
        // (unknown is not "all clear"); the menu itself
        // reports the failure on open.
        let timer = Timer(timeInterval: 30, repeats: true) { [weak self] _ in
            self?.pollMenuStatusForDot()
        }
        RunLoop.main.add(timer, forMode: .common)
        menuPollTimer = timer
        shellLog("tray installed")
    }

    // MARK: Menu bar — status fetch, orange dot, hot key

    func fetchMenuStatus(timeout: TimeInterval = 4,
                         completion: @escaping ([String: Any]?) -> Void) {
        core.api("GET", "/api/menu-status", timeout: timeout) { out in
            // A JSON error body (endpoint missing, core error)
            // is a failure, not an empty status.
            guard let out = out, out["error"] == nil,
                  out["mounts"] != nil || out["expiredMounts"] != nil
                    || out["version"] != nil else {
                completion(nil)
                return
            }
            completion(out)
        }
    }

    // Light status for the orange-dot poll: {version,
    // expiredMounts} only, so the 30s poll never triggers the
    // full aggregation (Agent pulls included).
    func fetchMenuStatusLight(timeout: TimeInterval = 4,
                              completion: @escaping ([String: Any]?) -> Void) {
        core.api("GET", "/api/menu-status?light=1", timeout: timeout) { out in
            guard let out = out, out["error"] == nil,
                  out["expiredMounts"] != nil else {
                completion(nil)
                return
            }
            completion(out)
        }
    }

    func pollMenuStatusForDot() {
        // Core not up yet / fetch failed: the expired state is
        // unknown, so keep the dot exactly as it was. Only a
        // successful answer with no expired drive turns it off.
        guard core.addr != nil, !menuPollInFlight else { return }
        menuPollInFlight = true
        fetchMenuStatusLight { [weak self] status in
            guard let self = self else { return }
            self.menuPollInFlight = false
            guard let status = status else { return }
            self.setTrayDot(menuExpiredCount(status["expiredMounts"]) > 0)
        }
    }

    // Orange dot composited onto the cloud at its display size
    // (25.5x18) when any drive's auth has expired; the plain
    // icon comes back when none has (or the core is down).
    func setTrayDot(_ on: Bool) {
        guard on != trayDotShown, let button = statusItem?.button else { return }
        trayDotShown = on
        guard let base = trayBaseIcon else {
            button.title = on ? "Zy ●" : "Zy" // icon-missing fallback only
            return
        }
        if !on {
            button.image = base
            return
        }
        let size = base.size
        let img = NSImage(size: size, flipped: false) { rect in
            base.draw(in: rect)
            let d: CGFloat = 7
            let dot = NSRect(x: rect.width - d - 0.5, y: rect.height - d - 0.5,
                             width: d, height: d)
            NSColor.systemOrange.setFill()
            NSBezierPath(ovalIn: dot).fill()
            NSColor.windowBackgroundColor.setStroke()
            let ring = NSBezierPath(ovalIn: dot.insetBy(dx: 0.5, dy: 0.5))
            ring.lineWidth = 1
            ring.stroke()
            return true
        }
        img.isTemplate = false
        button.image = img
    }

    // Global ⌃⌥U (clipboard image -> image host) via Carbon:
    // the only public API for a system-wide hot key without
    // Accessibility permission. If registration fails (combo
    // taken by another app) the menu item simply shows no
    // shortcut; the menu entry itself keeps working.
    func registerClipboardHotKey() {
        var eventType = EventTypeSpec(eventClass: OSType(kEventClassKeyboard),
                                      eventKind: UInt32(kEventHotKeyPressed))
        let selfPtr = Unmanaged.passUnretained(self).toOpaque()
        let installStatus = InstallEventHandler(
            GetApplicationEventTarget(),
            { _, _, userData -> OSStatus in
                guard let userData = userData else { return noErr }
                let delegate = Unmanaged<AppDelegate>.fromOpaque(userData)
                    .takeUnretainedValue()
                DispatchQueue.main.async { delegate.uploadClipboardImage() }
                return noErr
            },
            1, &eventType, selfPtr, &hotKeyHandlerRef)
        guard installStatus == noErr else {
            shellLog("hot key handler install failed status=\(installStatus); ⌃⌥U disabled")
            return
        }
        var hotKeyID = EventHotKeyID(signature: OSType(0x5A59_444B), id: 1) // 'ZYDK'
        let status = RegisterEventHotKey(
            UInt32(kVK_ANSI_U), UInt32(controlKey | optionKey), hotKeyID,
            GetApplicationEventTarget(), 0, &hotKeyRef)
        hotKeyRegistered = status == noErr && hotKeyRef != nil
        if hotKeyRegistered {
            shellLog("global hot key ⌃⌥U registered (clipboard image to image host)")
        } else {
            shellLog("global hot key ⌃⌥U registration failed status=\(status); menu shows no shortcut")
        }
    }

    // MARK: Menu bar — notifications and page routes

    // System notifications for menu actions that finish
    // without opening the window. Permission is requested on
    // first use; if the user said no, stay silent (log once)
    // rather than nagging with alerts.
    func notify(_ title: String, _ body: String, sound: Bool = false) {
        guard Bundle.main.bundleIdentifier != nil else {
            shellLog("notification skipped (no bundle id): \(title) — \(body)")
            return
        }
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        let post = {
            let content = UNMutableNotificationContent()
            content.title = title
            content.body = body
            if sound { content.sound = .default }
            center.add(UNNotificationRequest(
                identifier: UUID().uuidString, content: content, trigger: nil)) { error in
                if let error = error {
                    shellLog("notification post failed: \(error.localizedDescription)")
                }
            }
        }
        center.getNotificationSettings { [weak self] settings in
            DispatchQueue.main.async {
                switch settings.authorizationStatus {
                case .authorized, .provisional:
                    post()
                case .notDetermined:
                    center.requestAuthorization(options: [.alert, .sound]) { granted, error in
                        DispatchQueue.main.async {
                            if granted {
                                post()
                            } else {
                                shellLog("notification permission not granted"
                                    + (error.map { ": \($0.localizedDescription)" } ?? "")
                                    + "; menu results will be silent")
                            }
                        }
                    }
                default: // .denied
                    if self?.notificationDeniedLogged != true {
                        self?.notificationDeniedLogged = true
                        shellLog("notifications denied for ZyDrive; menu results will be silent")
                    }
                }
            }
        }
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter,
                                willPresent notification: UNNotification,
                                withCompletionHandler completionHandler:
                                    @escaping (UNNotificationPresentationOptions) -> Void) {
        // .sound included so a notification that carries a
        // sound (upload done/failed, pause problems) also
        // sounds while ZyDrive is frontmost, matching how it
        // behaves in the background.
        completionHandler([.banner, .list, .sound])
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter,
                                didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        completionHandler() // click routing intentionally none
    }

    // Menu action -> page: show the window and tell the
    // frontend where to go (zydrive:menu-action). If the page
    // has not loaded yet (core still starting), hold the route
    // and deliver it from didFinish instead of dropping it.
    func sendMenuRoute(_ action: String, mountId: String? = nil, jobId: String? = nil) {
        var payload: [String: Any] = ["action": action]
        if let mountId = mountId { payload["mountId"] = mountId }
        if let jobId = jobId { payload["jobId"] = jobId }
        showWindow()
        if pageLoaded {
            postMenuRoute(payload)
        } else {
            pendingMenuRoute = payload
            shellLog("menu route \(action) queued until page loads")
        }
    }

    func postMenuRoute(_ payload: [String: Any]) {
        core.api("POST", "/api/shell-event",
                 body: ["name": "zydrive:menu-action", "payload": payload]) { _ in }
    }

    @objc func menuRouteItem(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let action = menuStr(info["action"])
        guard !action.isEmpty else { return }
        sendMenuRoute(action,
                      mountId: info["mountId"] as? String,
                      jobId: info["jobId"] as? String)
    }

    // MARK: Menu bar — menu construction
    //
    // Every open re-fetches /api/menu-status: first a
    // placeholder menu ("正在获取状态…", static entries still
    // usable), then a rebuild in place when the answer lands
    // (AppKit supports adding/removing items while tracking).
    // A failed/timed-out fetch rebuilds as the failure menu:
    // status explains, data-driven submenus say so, and the
    // entries that do not need status (show window, logs,
    // quit, clipboard upload which re-fetches itself, page
    // routes) stay usable.
    func menuNeedsUpdate(_ menu: NSMenu) {
        guard menu === trayMenu else { return }
        rebuildTrayMenu(status: nil, placeholder: "正在获取状态…")
        // One menu fetch at a time: reopening while the last
        // fetch is still out reuses it (its completion rebuilds
        // the menu in place) instead of stacking another pull.
        guard !menuFetchInFlight else { return }
        menuFetchInFlight = true
        menuFetchSeq += 1
        let seq = menuFetchSeq
        // Timeout stays above the core's own Agent-pull bound
        // (3s) so a slow Agent reads as "unavailable job", not
        // as a dead core.
        fetchMenuStatus(timeout: 5) { [weak self] status in
            guard let self = self else { return }
            self.menuFetchInFlight = false
            guard seq == self.menuFetchSeq else { return }
            if let status = status {
                self.lastMenuStatus = status
                self.setTrayDot(menuExpiredCount(status["expiredMounts"]) > 0)
                self.rebuildTrayMenu(status: status, placeholder: nil)
            } else {
                // Fetch failed: expired state unknown, keep the
                // orange dot as it was instead of clearing it.
                self.rebuildTrayMenu(status: nil, placeholder: nil)
            }
        }
    }

    private func trayItem(_ menu: NSMenu, _ title: String,
                          action: Selector? = nil,
                          key: String = "",
                          modifiers: NSEvent.ModifierFlags = [.command],
                          enabled: Bool = true,
                          represented: [String: Any]? = nil,
                          state: NSControl.StateValue = .off) -> NSMenuItem {
        let item = NSMenuItem(title: title, action: action, keyEquivalent: key)
        if !key.isEmpty { item.keyEquivalentModifierMask = modifiers }
        item.target = self
        item.isEnabled = enabled
        item.state = state
        item.representedObject = represented
        menu.addItem(item)
        return item
    }

    private func traySubmenu(_ menu: NSMenu, _ title: String) -> NSMenu {
        let sub = NSMenu(title: title)
        sub.autoenablesItems = false
        let parent = NSMenuItem(title: title, action: nil, keyEquivalent: "")
        parent.submenu = sub
        menu.addItem(parent)
        return sub
    }

    private func trayRoute(_ menu: NSMenu, _ title: String, _ action: String,
                           mountId: String? = nil, jobId: String? = nil,
                           key: String = "") {
        var info: [String: Any] = ["action": action]
        if let mountId = mountId { info["mountId"] = mountId }
        if let jobId = jobId { info["jobId"] = jobId }
        _ = trayItem(menu, title, action: #selector(menuRouteItem),
                     key: key, represented: info)
    }

    private func trayStatusItem(_ menu: NSMenu, main: String, sub: String,
                                dot: NSColor, onClick: (() -> Void)? = nil) {
        let item = NSMenuItem(title: main, action: nil, keyEquivalent: "")
        item.view = MenuStatusView(main: main, sub: sub, dotColor: dot, onClick: onClick)
        menu.addItem(item)
    }

    func rebuildTrayMenu(status: [String: Any]?, placeholder: String?) {
        let menu = trayMenu!
        menu.removeAllItems()
        let mounts = menuDicts(status?["mounts"])
        let expired = menuDicts(status?["expiredMounts"])
        let runningJobs = menuDicts(status?["runningJobs"])
        let jobs = menuDicts(status?["jobs"])
        // Counts come from the core's classified state table
        // (menubar_header.go); the shell renders, never
        // re-derives. unavailable/failed keep a phase-derived
        // fallback for an older core.
        let unavailableJobs = status?["unavailableJobs"] != nil
            ? max(menuInt(status?["unavailableJobs"]), 0)
            : jobs.filter { menuStr($0["phase"]) == "unavailable" }.count
        let failedJobs = status?["failedJobs"] != nil
            ? max(menuInt(status?["failedJobs"]), 0)
            : jobs.filter { menuStr($0["phase"]) == "failed" }.count
        let activeTransfers = max(menuInt(status?["activeTransfers"]), 0)
        let pausedTransfers = max(menuInt(status?["pausedTransfers"]), 0)
        let failedTransfers = max(menuInt(status?["failedTransfers"]), 0)
            + max(menuInt(status?["interruptedTransfers"]), 0)
        let pausableJobs = status?["pausableJobs"] != nil
            ? max(menuInt(status?["pausableJobs"]), 0)
            : runningJobs.filter { !menuBool($0["paused"]) }.count

        // Status header: computed core-side from the full
        // state table (never-ran / cancelled / paused /
        // waiting-confirm / mount errors / unknown all have
        // their own row; idle only when every source is
        // known and settled). The shell maps tone to a dot
        // and, for expired auth, wires the click: one drive
        // re-auths directly, several go to 设置-网盘.
        if let placeholder = placeholder {
            trayStatusItem(menu, main: placeholder, sub: "", dot: .secondaryLabelColor)
        } else if status == nil {
            trayStatusItem(menu, main: "状态获取失败",
                           sub: "核心没响应，点「显示主窗口」看看",
                           dot: .systemOrange)
        } else if let header = status?["header"] as? [String: Any],
                  !menuStr(header["main"]).isEmpty {
            let dot: NSColor
            switch menuStr(header["tone"]) {
            case "orange": dot = .systemOrange
            case "green": dot = .systemGreen
            default: dot = .secondaryLabelColor
            }
            var onClick: (() -> Void)? = nil
            if menuStr(header["state"]) == "expired", !expired.isEmpty {
                if expired.count == 1 {
                    let mountId = menuStr(expired[0]["id"])
                    onClick = { [weak self] in
                        self?.sendMenuRoute("reauth", mountId: mountId)
                    }
                } else {
                    onClick = { [weak self] in
                        self?.sendMenuRoute("settings-mount")
                    }
                }
            }
            trayStatusItem(menu, main: menuStr(header["main"]),
                           sub: menuStr(header["sub"]), dot: dot,
                           onClick: onClick)
        } else {
            // Older core without a computed header: say
            // unknown rather than dressing partial counts
            // up as idle/syncing.
            trayStatusItem(menu, main: "状态未知",
                           sub: "打开主窗口看看同步和挂载状态",
                           dot: .systemOrange)
        }
        menu.addItem(.separator())

        // Image host: clipboard / pick / recent links. The
        // first two re-fetch status when clicked, so they stay
        // enabled even in the placeholder/failure menu.
        _ = trayItem(menu, "从剪贴板上传图片到图床",
                     action: #selector(uploadClipboardImage),
                     key: hotKeyRegistered ? "u" : "",
                     modifiers: [.control, .option])
        _ = trayItem(menu, "选择图片上传到图床…",
                     action: #selector(chooseImagesToImageHost))
        let recentMenu = traySubmenu(menu, "复制最近一张图的链接")
        let recents = menuDicts(status?["recentImages"])
        if status == nil {
            _ = trayItem(recentMenu, placeholder ?? "状态获取失败，稍后再试", enabled: false)
        } else if recents.isEmpty {
            _ = trayItem(recentMenu, "还没有图床记录", enabled: false)
        } else {
            for rec in recents.prefix(8) {
                let name = menuStr(rec["name"])
                var markdown = menuStr(rec["markdown"])
                if markdown.isEmpty {
                    markdown = menuMarkdown(name: name, url: menuStr(rec["url"]))
                }
                let item = trayItem(recentMenu, "\(menuShort(name))  Markdown",
                                    action: #selector(copyRecentImage),
                                    represented: ["name": name, "markdown": markdown])
                item.toolTip = name
            }
        }
        recentMenu.addItem(.separator())
        trayRoute(recentMenu, "打开图床记录", "imagehost-records")

        // Upload files to a drive root.
        let uploadMenu = traySubmenu(menu, "上传文件到网盘")
        if status == nil {
            _ = trayItem(uploadMenu, placeholder ?? "状态获取失败，稍后再试", enabled: false)
        } else if mounts.isEmpty {
            _ = trayItem(uploadMenu, "还没有添加网盘", enabled: false)
            uploadMenu.addItem(.separator())
            trayRoute(uploadMenu, "去添加网盘…", "settings-mount")
        } else {
            for m in mounts {
                let name = menuStr(m["name"])
                let isExpired = menuBool(m["authExpired"])
                // Expired drives stay clickable: the click
                // explains itself in a notification instead of
                // a dead grey row (preview behaviour).
                let item = trayItem(
                    uploadMenu,
                    menuShort(name) + (isExpired ? "（授权已过期）" : ""),
                    action: #selector(uploadFilesToMount),
                    represented: ["mountId": menuStr(m["id"]), "name": name,
                                  "authExpired": isExpired])
                item.toolTip = name
            }
        }
        menu.addItem(.separator())

        // Finder mounts (fpEnabled only, ✓ = mounted).
        let finderMenu = traySubmenu(menu, "在 Finder 中打开")
        let fpMounts = mounts.filter { menuBool($0["fpEnabled"]) }
        if status == nil {
            _ = trayItem(finderMenu, placeholder ?? "状态获取失败，稍后再试", enabled: false)
        } else if fpMounts.isEmpty {
            _ = trayItem(finderMenu, "还没有开启挂载", enabled: false)
        } else {
            for m in fpMounts {
                let name = menuStr(m["name"])
                let fpState = menuStr(m["fpState"])
                let isExpired = menuBool(m["authExpired"]) || fpState == "auth_expired"
                // fpState values from the core: off / loading /
                // enabling / on / on_readonly / system_disabled
                // / auth_expired / daemon_offline / error. The
                // ✓ means actually mounted in Finder right now,
                // so only on / on_readonly earn it; every other
                // state says plainly why it is not usable yet.
                var notes: [String] = []
                if isExpired { notes.append("授权已过期") }
                switch fpState {
                case "on": break
                case "on_readonly": notes.append("只读")
                case "system_disabled": notes.append("待在 Finder 中启用")
                case "loading": notes.append("正在加载挂载")
                case "enabling": notes.append("正在开启挂载")
                case "daemon_offline": notes.append("挂载后台没运行")
                case "auth_expired": break // already noted above
                case "error": notes.append("挂载异常")
                case "off": notes.append("挂载未开启")
                default: notes.append("挂载状态未知")
                }
                let suffix = notes.isEmpty
                    ? "" : "（" + notes.joined(separator: " · ") + "）"
                let item = trayItem(
                    finderMenu, menuShort(name) + suffix,
                    action: #selector(revealMountInFinder),
                    represented: ["mountId": menuStr(m["id"]), "name": name,
                                  "authExpired": isExpired],
                    state: (fpState == "on" || fpState == "on_readonly")
                        ? .on : .off)
                item.toolTip = name
            }
        }
        finderMenu.addItem(.separator())
        trayRoute(finderMenu, "管理挂载…", "settings-mount")

        // Sync jobs. Running first (name + percent/phase +
        // progress bar, click opens that job; pause-all right
        // under them), then the rest: unavailable jobs are
        // greyed and cannot be run from here (the Agent that
        // would run them is unreachable), failed jobs can be
        // re-run and say so, idle jobs show their last finish
        // and run on click. The list caps at 8 in total, the
        // overflow goes to the sync page.
        // Submenu title follows the same classified counts
        // as the header: waiting/paused/missing are named,
        // an all-paused set is never "运行中".
        let waitingJobs = max(menuInt(status?["waitingConfirmJobs"]), 0)
        let pausedJobCount = max(menuInt(status?["pausedJobs"]), 0)
        let missingJobs = max(menuInt(status?["agentMissingJobs"]), 0)
        let syncTitle: String
        if waitingJobs > 0 {
            syncTitle = "同步任务（\(waitingJobs) 个等你确认删除）"
        } else if pausableJobs > 0 {
            syncTitle = "同步任务（\(pausableJobs) 个运行中）"
        } else if pausedJobCount > 0 {
            syncTitle = "同步任务（\(pausedJobCount) 个已暂停）"
        } else if unavailableJobs > 0 {
            syncTitle = "同步任务（\(unavailableJobs) 个状态未知）"
        } else if missingJobs > 0 {
            syncTitle = "同步任务（\(missingJobs) 个找不到 Agent）"
        } else if failedJobs > 0 {
            syncTitle = "同步任务（\(failedJobs) 个上次失败）"
        } else {
            syncTitle = "同步任务"
        }
        let syncMenu = traySubmenu(menu, syncTitle)
        if status == nil {
            _ = trayItem(syncMenu, placeholder ?? "状态获取失败，稍后再试", enabled: false)
        } else if jobs.isEmpty && runningJobs.isEmpty {
            _ = trayItem(syncMenu, "还没有同步任务", enabled: false)
        } else {
            var shown = 0
            for job in runningJobs.prefix(8) {
                shown += 1
                let name = menuStr(job["name"])
                let paused = menuBool(job["paused"])
                // Percent is 0-100, or -1 when unknown yet
                // (scanning / no totals): unknown shows the
                // phase alone, no invented bar.
                let percent = menuDouble(job["percent"])
                var note = menuPhaseText(menuStr(job["phase"]), paused: paused)
                if percent >= 0 {
                    note = "\(Int(percent.rounded()))% · \(note)"
                }
                let item = trayItem(syncMenu, "\(menuShort(name))  \(note)",
                                    action: #selector(menuRouteItem),
                                    represented: ["action": "sync-job",
                                                  "jobId": menuStr(job["id"])])
                item.toolTip = name
                if percent >= 0 {
                    let bar = NSMenuItem(title: "", action: nil, keyEquivalent: "")
                    bar.view = MenuProgressView(percent: percent)
                    syncMenu.addItem(bar)
                }
            }
            if !runningJobs.isEmpty {
                syncMenu.addItem(.separator())
                // Enablement + count from the core table:
                // only unpaused, non-waiting runs can be
                // newly paused.
                _ = trayItem(syncMenu,
                             pausableJobs > 0
                                ? "暂停全部任务（\(pausableJobs) 个）"
                                : "暂停全部任务（已全部暂停）",
                             action: #selector(pauseAllJobs),
                             enabled: pausableJobs > 0)
            }
            let runningIds = Set(runningJobs.map { menuStr($0["id"]) })
            let restJobs = jobs.filter {
                !menuBool($0["running"]) && !runningIds.contains(menuStr($0["id"]))
            }
            if !runningJobs.isEmpty && !restJobs.isEmpty && shown < 8 {
                syncMenu.addItem(.separator())
            }
            for job in restJobs.prefix(max(8 - shown, 0)) {
                let name = menuStr(job["name"])
                let phase = menuStr(job["phase"])
                let state = menuStr(job["state"])
                // canRun from the core table; an older core
                // without it falls back to phase != unavailable.
                let canRun = job["canRun"] != nil
                    ? menuBool(job["canRun"]) : phase != "unavailable"
                if !canRun {
                    // Unavailable / agent-missing: nobody to
                    // run the job from here — grey it out and
                    // say which, in human words.
                    let why = state == "agent-missing"
                        ? "找不到 Agent，去同步页重新选择执行位置"
                        : "连不上 Agent，状态未知"
                    let item = trayItem(
                        syncMenu, "\(menuShort(name))  \(why)",
                        enabled: false)
                    item.toolTip = "\(name)（\(why)，暂时不能从这里运行）"
                    continue
                }
                let note: String
                switch state {
                case "failed":
                    note = menuTimeText(job["lastRunAt"])
                        .map { "上次失败（\($0)）" } ?? "上次失败"
                case "cancelled":
                    note = menuTimeText(job["lastRunAt"])
                        .map { "上次被取消（\($0)）" } ?? "上次被取消"
                case "interrupted":
                    note = menuTimeText(job["lastRunAt"])
                        .map { "上次被中断（\($0)）" } ?? "上次被中断"
                case "never-ran":
                    note = "还没运行过"
                default:
                    if phase == "failed" {
                        note = menuTimeText(job["lastRunAt"])
                            .map { "上次失败（\($0)）" } ?? "上次失败"
                    } else if let done = menuTimeText(job["lastSuccessAt"]) {
                        note = "上次完成 \(done)"
                    } else if let ran = menuTimeText(job["lastRunAt"]) {
                        note = "上次运行 \(ran)"
                    } else {
                        note = "还没运行过"
                    }
                }
                let item = trayItem(syncMenu, "\(menuShort(name))  \(note)",
                                    action: #selector(runJobFromMenu),
                                    represented: ["jobId": menuStr(job["id"]),
                                                  "name": name])
                item.toolTip = (state == "failed" || phase == "failed")
                    ? "\(name)（上次失败，点击立即重试）"
                    : "\(name)（点击立即运行）"
            }
        }
        syncMenu.addItem(.separator())
        let jobOverflow = max(jobs.count, runningJobs.count) > 8
        trayRoute(syncMenu, jobOverflow ? "打开同步任务页看全部" : "打开同步任务页", "sync")

        // Transfer queue. No status (placeholder / fetch
        // failed) is "状态未知", never dressed up as empty;
        // paused/failed entries are named, and only a
        // successful all-zero answer earns "（空）".
        if status == nil {
            _ = trayItem(menu, "传输队列（状态未知）", enabled: false)
        } else if activeTransfers > 0 || pausedTransfers > 0 || failedTransfers > 0 {
            var bits: [String] = []
            if activeTransfers > 0 { bits.append("\(activeTransfers) 个进行中") }
            if pausedTransfers > 0 { bits.append("\(pausedTransfers) 个已暂停") }
            if failedTransfers > 0 { bits.append("\(failedTransfers) 个失败") }
            trayRoute(menu, "查看传输队列（" + bits.joined(separator: " · ") + "）",
                      "transfers")
        } else {
            _ = trayItem(menu, "传输队列（空）", enabled: false)
        }
        menu.addItem(.separator())

        // Quick open (main window, straight to the page).
        trayRoute(menu, "搜索所有网盘…", "search", key: "k")
        trayRoute(menu, "打开画廊", "gallery")
        trayRoute(menu, "最近文件", "recents")
        trayRoute(menu, "分享管理", "shares")
        menu.addItem(.separator())

        _ = trayItem(menu, "显示主窗口", action: #selector(showWindow))
        trayRoute(menu, "设置…", "settings")
        _ = trayItem(menu, "检查更新…", action: #selector(checkUpdateFromMenu))
        _ = trayItem(menu, "打开日志文件夹", action: #selector(openLogs))
        menu.addItem(.separator())
        _ = trayItem(menu, "退出 ZyDrive", action: #selector(quit))
    }

    @objc func showWindow() {
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    // MARK: Menu bar — actions

    // Image-host target from its own light endpoint (never
    // the full menu status: a slow Agent pull must not make a
    // clipboard upload look like a dead core). Short timeout.
    // Returns nil after notifying: unreachable, never
    // configured, or the remembered drive is gone — the last
    // two also open the image-host page to re-pick, and
    // neither silently falls back to another drive.
    private func imageHostTarget(
        _ completion: @escaping ((mountId: String, mountName: String,
                                  folder: String)?) -> Void) {
        core.api("GET", "/api/menu-image-host", timeout: 4) { [weak self] out in
            guard let self = self else { completion(nil); return }
            guard let out = out, out["error"] == nil,
                  out["configured"] != nil else {
                shellLog("menu-image-host fetch failed: "
                    + (out.map { menuStr($0["error"]) } ?? "core unreachable"))
                self.notify("连不上 ZyDrive 核心",
                            "图片没上传，打开主窗口看看核心是否正常", sound: true)
                completion(nil)
                return
            }
            let mountId = menuStr(out["mountId"])
            guard menuBool(out["configured"]), !mountId.isEmpty else {
                // Status from the core (ready/default are
                // configured above): pending is still
                // loading at startup — not deleted, and not
                // a reason to open the page; missing is the
                // remembered drive gone — say so, never
                // quietly upload somewhere else; none is no
                // supported drive at all. An older core
                // without status falls back to mountId.
                switch menuStr(out["status"]) {
                case "pending":
                    self.notify("网盘还在加载",
                                "图床目标盘还没加载完，图片没上传。等几秒再试一次。")
                case "missing":
                    self.notify("图床目标盘已不在",
                                "之前选的网盘可能已删除或不再支持图床，图片没上传，"
                                    + "也没有自动换到其他盘。请在图床页重新选择。",
                                sound: true)
                    self.sendMenuRoute("imagehost")
                case "none":
                    self.notify("还没有支持图床的网盘",
                                "先添加一个 OneDrive 或 S3/R2 网盘，之后就能一键上传")
                    self.sendMenuRoute("imagehost")
                default:
                    if mountId.isEmpty {
                        self.notify("图床还没设置好",
                                    "在图床页选一个网盘和文件夹，之后就能一键上传")
                    } else {
                        self.notify("图床目标盘已不在",
                                    "之前选的网盘可能已删除或不再支持图床，图片没上传，"
                                        + "也没有自动换到其他盘。请在图床页重新选择。",
                                    sound: true)
                    }
                    self.sendMenuRoute("imagehost")
                }
                completion(nil)
                return
            }
            let mountName = menuStr(out["mountName"])
            // folder "" is the drive root, a real pick: pass
            // it through to the upload untouched.
            completion((mountId,
                        mountName.isEmpty ? "已选网盘" : mountName,
                        menuStr(out["folder"])))
        }
    }

    private func imageHostTargetText(_ mountName: String, _ folder: String) -> String {
        folder.isEmpty ? "\(mountName) / 根目录" : "\(mountName) / \(folder)"
    }

    // One image -> ImageHostUpload; completion gets the
    // Markdown snippet or a human error.
    private func uploadOneImage(mountId: String, folder: String, name: String,
                                data: Data,
                                completion: @escaping (String?, String?) -> Void) {
        core.rpc("DesktopService.ImageHostUpload",
                 args: [mountId, folder, name, data.base64EncodedString(), 0],
                 timeout: 300) { result, error in
            if let error = error { completion(nil, error); return }
            let dict = result as? [String: Any] ?? [:]
            let markdown = menuStr(dict["markdown"])
            if !markdown.isEmpty { completion(markdown, nil); return }
            let url = menuStr(dict["url"])
            guard !url.isEmpty else {
                completion(nil, "上传没有返回链接，请打开图床页确认")
                return
            }
            let hostedName = menuStr(dict["name"]).isEmpty ? name : menuStr(dict["name"])
            completion(menuMarkdown(name: hostedName, url: url), nil)
        }
    }

    private func copyToPasteboard(_ text: String) {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }

    // Clipboard image (PNG first, TIFF converted, NSImage as
    // the catch-all) -> PNG data.
    private func clipboardPNGData() -> Data? {
        let pb = NSPasteboard.general
        if let png = pb.data(forType: .png), !png.isEmpty { return png }
        if let tiff = pb.data(forType: .tiff),
           let rep = NSBitmapImageRep(data: tiff),
           let png = rep.representation(using: .png, properties: [:]) {
            return png
        }
        if let image = NSImage(pasteboard: pb),
           let tiff = image.tiffRepresentation,
           let rep = NSBitmapImageRep(data: tiff),
           let png = rep.representation(using: .png, properties: [:]) {
            return png
        }
        return nil
    }

    @objc func uploadClipboardImage() {
        guard let data = clipboardPNGData() else {
            notify("剪贴板里没有图片", "先截图或复制一张图片，再点这里上传")
            return
        }
        imageHostTarget { [weak self] target in
            guard let self = self, let target = target else { return }
            let f = DateFormatter()
            f.locale = Locale(identifier: "en_US_POSIX")
            f.dateFormat = "yyyy-MM-dd HH.mm.ss"
            let name = "截图 \(f.string(from: Date())).png"
            self.notify("正在上传剪贴板图片到图床…",
                        "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
            self.uploadOneImage(mountId: target.mountId, folder: target.folder,
                                name: name, data: data) { [weak self] markdown, error in
                guard let self = self else { return }
                if let markdown = markdown {
                    self.copyToPasteboard(markdown)
                    self.notify("图片已上传，Markdown 链接已复制", markdown, sound: true)
                } else {
                    self.notify("图片上传失败", error ?? "请稍后再试", sound: true)
                }
            }
        }
    }

    @objc func chooseImagesToImageHost() {
        imageHostTarget { [weak self] target in
            guard let self = self, let target = target else { return }
            let panel = NSOpenPanel()
            panel.canChooseFiles = true
            panel.canChooseDirectories = false
            panel.allowsMultipleSelection = true
            panel.allowedContentTypes = [.image]
            panel.prompt = "上传"
            panel.message = "选择要上传到图床的图片（可多选），目标："
                + self.imageHostTargetText(target.mountName, target.folder)
            NSApp.activate(ignoringOtherApps: true)
            panel.begin { [weak self] response in
                guard let self = self, response == .OK, !panel.urls.isEmpty else { return }
                self.uploadChosenImages(panel.urls, target: target)
            }
        }
    }

    // Sequential uploads (order kept, cloud not hammered);
    // file reads happen off the main queue so a huge TIFF
    // does not freeze the shell. All-success copies the last
    // Markdown; partial success copies the last good one and
    // names what failed.
    private func uploadChosenImages(
        _ urls: [URL],
        target: (mountId: String, mountName: String, folder: String)) {
        notify("正在上传 \(urls.count) 张图片到图床…",
               "目标：\(imageHostTargetText(target.mountName, target.folder))")
        var successes: [String] = []
        var failures: [String] = []
        func step(_ index: Int) {
            if index >= urls.count {
                if failures.isEmpty, let last = successes.last {
                    self.copyToPasteboard(last)
                    self.notify("图片已上传，Markdown 链接已复制",
                                urls.count == 1 ? last
                                    : "共 \(urls.count) 张，最后一张的链接已复制：\(last)",
                                sound: true)
                } else {
                    if let last = successes.last { self.copyToPasteboard(last) }
                    var body = failures.prefix(3).joined(separator: "\n")
                    if failures.count > 3 { body += "\n等 \(failures.count) 张没传上去" }
                    if !successes.isEmpty {
                        body += "\n已传好的 \(successes.count) 张里，最后一张的链接已复制"
                    }
                    self.notify("有 \(failures.count) 张图片没传上去", body, sound: true)
                }
                return
            }
            let url = urls[index]
            let name = url.lastPathComponent
            DispatchQueue.global(qos: .userInitiated).async { [weak self] in
                let data = try? Data(contentsOf: url)
                DispatchQueue.main.async {
                    guard let self = self else { return }
                    guard let data = data, !data.isEmpty else {
                        shellLog("image-host pick unreadable: \(url.path)")
                        failures.append("\(name)：文件读不出来")
                        step(index + 1)
                        return
                    }
                    self.uploadOneImage(mountId: target.mountId, folder: target.folder,
                                        name: name, data: data) { markdown, error in
                        if let markdown = markdown {
                            successes.append(markdown)
                        } else {
                            failures.append("\(name)：\(error ?? "上传失败")")
                        }
                        step(index + 1)
                    }
                }
            }
        }
        step(0)
    }

    @objc func copyRecentImage(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let markdown = menuStr(info["markdown"])
        guard !markdown.isEmpty else { return }
        copyToPasteboard(markdown)
        notify("Markdown 链接已复制", markdown)
    }

    @objc func uploadFilesToMount(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let mountId = menuStr(info["mountId"])
        let name = menuStr(info["name"])
        if menuBool(info["authExpired"]) {
            notify("「\(name)」的授权已过期",
                   "重新授权后再上传，点菜单顶部状态区可直达", sound: true)
            return
        }
        let panel = NSOpenPanel()
        panel.canChooseFiles = true
        panel.canChooseDirectories = true // UploadFiles walks folders recursively
        panel.allowsMultipleSelection = true
        panel.prompt = "上传"
        panel.message = "选择要上传到「\(name)」根目录的文件（可多选）"
        NSApp.activate(ignoringOtherApps: true)
        panel.begin { [weak self] response in
            guard let self = self, response == .OK, !panel.urls.isEmpty else { return }
            let paths = panel.urls.map { $0.path }
            self.core.rpc("DesktopService.UploadFiles",
                          args: [mountId, "", paths], timeout: 180) { [weak self] result, error in
                guard let self = self else { return }
                if let error = error {
                    self.notify("没能加入上传队列", error, sound: true)
                    return
                }
                let dict = result as? [String: Any] ?? [:]
                let queued = (dict["transfers"] as? [Any])?.count ?? 0
                let skipped = menuDicts(dict["skipped"])
                let excluded = menuInt(dict["excluded"])
                if queued == 0 {
                    var body = skipped.first.map {
                        "\(menuStr($0["path"]))：\(menuStr($0["reason"]))"
                    } ?? "选中的文件没有加入队列"
                    if skipped.count > 1 { body += "\n等 \(skipped.count) 个文件被跳过" }
                    self.notify("没有文件加入上传队列", body, sound: true)
                    return
                }
                var body = "\(queued) 个文件将上传到「\(name)」根目录，进度在主窗口右下角看"
                if !skipped.isEmpty { body += "\n有 \(skipped.count) 个文件被跳过" }
                if excluded > 0 { body += "\n另有 \(excluded) 个系统文件（如 .DS_Store）没传" }
                self.notify("已加入上传队列", body, sound: true)
            }
        }
    }

    @objc func revealMountInFinder(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let name = menuStr(info["name"])
        if menuBool(info["authExpired"]) {
            notify("「\(name)」的授权已过期",
                   "点菜单顶部状态区重新授权后，再在 Finder 中打开", sound: true)
            return
        }
        core.rpc("DesktopService.RevealFPDomainInFinder",
                 args: [menuStr(info["mountId"])], timeout: 30) { [weak self] _, error in
            if let error = error {
                self?.notify("没能在 Finder 中打开「\(name)」", error, sound: true)
            }
        }
    }

    @objc func runJobFromMenu(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let name = menuStr(info["name"])
        core.api("POST", "/api/menu-action",
                 body: ["action": "run-job", "jobId": menuStr(info["jobId"])],
                 timeout: 30) { [weak self] out in
            guard let self = self else { return }
            if let out = out, menuBool(out["ok"]) {
                self.notify("已开始运行「\(name)」", "进度在菜单「同步任务」里看")
            } else {
                let raw = menuStr(out?["error"])
                shellLog("menu-action run-job failed: \(raw.isEmpty ? "core unreachable" : raw)")
                self.notify("没能开始运行「\(name)」",
                            menuHumanError(raw, fallback: out == nil
                                ? "核心没响应，打开主窗口看看"
                                : "打开主窗口同步任务页看看原因"),
                            sound: true)
            }
        }
    }

    @objc func pauseAllJobs() {
        core.api("POST", "/api/menu-action",
                 body: ["action": "pause-all"], timeout: 30) { [weak self] out in
            guard let self = self else { return }
            guard let out = out else {
                shellLog("menu-action pause-all failed: core unreachable")
                self.notify("没能暂停同步任务",
                            "核心没响应，打开主窗口看看", sound: true)
                return
            }
            let paused = max(menuInt(out["paused"]), 0)
            let unknown = max(menuInt(out["unknown"]), 0)
            let raw = menuStr(out["error"])
            if !raw.isEmpty {
                shellLog("menu-action pause-all error: \(raw)")
            }
            // "已暂停全部" is only claimed when the core says
            // ok with nothing unknown and no error; unknown
            // (Agent-unreachable) jobs are named as unconfirmed
            // instead of being swept under the success wording.
            if menuBool(out["ok"]), unknown == 0, raw.isEmpty {
                if paused > 0 {
                    self.notify("已暂停 \(paused) 个同步任务",
                                "在主窗口同步任务页恢复")
                } else {
                    self.notify("没有新暂停的同步任务",
                                "可能已经暂停或没有任务在运行，在主窗口同步任务页确认")
                }
            } else if unknown > 0 {
                let title = paused > 0
                    ? "已暂停 \(paused) 个，另有 \(unknown) 个状态未知"
                    : "有 \(unknown) 个任务状态未知，没能确认暂停"
                self.notify(title,
                            menuHumanError(raw, fallback:
                                "连不上 Agent 的任务没能确认是否暂停，打开同步任务页看看"),
                            sound: true)
            } else if paused > 0 {
                self.notify("已暂停 \(paused) 个，但有任务没暂停成功",
                            menuHumanError(raw, fallback:
                                "打开主窗口同步任务页看看哪些还在运行"),
                            sound: true)
            } else {
                self.notify("没能暂停同步任务",
                            menuHumanError(raw, fallback:
                                "打开主窗口同步任务页看看原因"),
                            sound: true)
            }
        }
    }

    @objc func checkUpdateFromMenu() {
        core.rpc("DesktopService.CheckDesktopUpdate", args: [],
                 timeout: 30) { [weak self] result, error in
            guard let self = self else { return }
            if let error = error {
                self.notify("检查更新没成功", error, sound: true)
                return
            }
            let dict = result as? [String: Any] ?? [:]
            func versioned(_ v: String) -> String {
                v.isEmpty || v.hasPrefix("v") ? v : "v\(v)"
            }
            let current = versioned(menuStr(dict["currentVersion"]))
            let latest = versioned(menuStr(dict["latestVersion"]))
            if menuBool(dict["hasUpdate"]) {
                self.notify("有新版本 \(latest)",
                            "当前 \(current)，已打开设置页看更新", sound: true)
                self.sendMenuRoute("settings-about")
            } else if menuBool(dict["available"]) || !latest.isEmpty {
                self.notify("已是最新版本", current.isEmpty ? "" : "当前 \(current)")
            } else {
                let message = menuStr(dict["message"])
                self.notify("检查更新没成功",
                            message.isEmpty ? "暂无更新信息，稍后再试" : message,
                            sound: true)
            }
        }
    }

    // MARK: Quit flow
    //
    // Cmd+Q / tray quit -> ask the page first (exit dialog
    // via zydrive:exit-request; decision returns as
    // shell:exit-decision through the bridge). If no decision
    // arrives in 5s (page dead / not loaded), fall back to a
    // native alert fed by /api/exit-state, which also covers
    // running sync jobs and active transfers.
    @objc func quit() {
        if quitting { return }
        showWindow()
        guard core.isRunning, core.addr != nil else {
            quitting = true
            core.stop()
            NSApp.terminate(nil)
            return
        }
        quitWaitingDecision = true
        shellLog("quit requested; asking page (exit-request)")
        core.api("POST", "/api/shell-event", body: ["name": "zydrive:exit-request"]) { _ in }
        DispatchQueue.main.asyncAfter(deadline: .now() + 5) { [weak self] in
            guard let self = self, self.quitWaitingDecision, !self.quitting else { return }
            shellLog("no exit decision in 5s; native fallback")
            self.nativeQuitFallback()
        }
    }

    func exitDecision(quit: Bool) {
        quitWaitingDecision = false
        shellLog("exit decision quit=\(quit)")
        if quit {
            quitting = true
            // ConfirmExit(true) already triggered the core quit
            // hook; core exit terminates the shell. Safety net:
            DispatchQueue.main.asyncAfter(deadline: .now() + 10) { [weak self] in
                guard let self = self else { return }
                self.core.stop()
                NSApp.terminate(nil)
            }
        }
    }

    func nativeQuitFallback() {
        quitWaitingDecision = false
        core.api("GET", "/api/exit-state") { [weak self] state in
            guard let self = self else { return }
            let jobs = (state?["runningSyncJobs"] as? NSNumber)?.intValue ?? 0
            let transfers = (state?["activeTransfers"] as? NSNumber)?.intValue ?? 0
            if jobs == 0 && transfers == 0 {
                self.forceQuit()
                return
            }
            var lines: [String] = []
            if jobs > 0 { lines.append("有 \(jobs) 个同步任务正在运行，退出会中断（下次打开可续跑）。") }
            if transfers > 0 { lines.append("有 \(transfers) 个传输正在进行，退出会中断（已传部分保留）。") }
            let alert = NSAlert()
            alert.messageText = "确定要退出 ZyDrive？"
            alert.informativeText = lines.joined(separator: "\n")
            alert.addButton(withTitle: "留在应用里")
            alert.addButton(withTitle: "直接退出")
            if alert.runModal() == .alertSecondButtonReturn {
                self.forceQuit()
            } else {
                shellLog("quit cancelled in native fallback")
            }
        }
    }

    func forceQuit() {
        quitting = true
        shellLog("force quit; stopping core")
        core.stop()
        NSApp.terminate(nil)
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if quitting { return .terminateNow }
        // System logout/shutdown and Cmd+Q land here: run the
        // same confirmation, reply later via forceQuit/decision.
        quit()
        return .terminateCancel
    }

    // Red-X: hide, don't quit (tray/Dock reopens).
    func windowShouldClose(_ sender: NSWindow) -> Bool {
        window.orderOut(nil)
        shellLog("window hidden (close intercepted)")
        return false
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showWindow()
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        menuPollTimer?.invalidate()
        if let ref = hotKeyRef { UnregisterEventHotKey(ref); hotKeyRef = nil }
        if let ref = hotKeyHandlerRef { RemoveEventHandler(ref); hotKeyHandlerRef = nil }
        if !quitting { core.stop() }
    }

    // MARK: Shell callbacks from core (via bridge)

    func handleShellEvent(name: String, payload: [String: Any]) {
        let id = payload["id"] as? String ?? ""
        switch name {
        case "shell:exit-decision":
            exitDecision(quit: (payload["quit"] as? NSNumber)?.boolValue ?? false)
        case "shell:pick-files":
            pickPaths(id: id, folders: false)
        case "shell:pick-folders":
            pickPaths(id: id, folders: true)
        case "shell:fp-domain":
            fpDomain(id: id,
                     cmd: payload["cmd"] as? String ?? "",
                     domainID: payload["domainID"] as? String ?? "",
                     displayName: payload["displayName"] as? String ?? "")
        case "shell:open-with-apps":
            openWithApps(id: id, fileName: payload["fileName"] as? String ?? "")
        case "shell:login-get":
            core.api("POST", "/api/shell-result", body: ["id": id, "on": LoginItem.isEnabled]) { _ in }
        case "shell:login-set":
            let on = (payload["on"] as? NSNumber)?.boolValue ?? false
            do {
                try LoginItem.set(on)
                core.api("POST", "/api/shell-result", body: ["id": id, "on": on]) { _ in }
            } catch {
                core.api("POST", "/api/shell-result",
                         body: ["id": id, "error": error.localizedDescription]) { _ in }
            }
        default:
            shellLog("unknown shell event \(name)")
        }
    }

    // File Provider domain management MUST run in this (the
    // containing app's) main process: NSFileProviderManager
    // add/remove/getDomains from the core Helpers/ child fail
    // with "no valid file provider (null)" (stage 3 compile-Mac
    // finding 2026-12-23). Semantics mirror Helper/Bridge.swift.
    func fpDomain(id: String, cmd: String, domainID: String, displayName: String) {
        func reply(_ body: [String: Any]) {
            var b = body; b["id"] = id
            core.api("POST", "/api/shell-result", body: b) { _ in }
        }
        func fail(_ what: String, _ error: Error) {
            shellLog("fp-domain \(cmd) failed: \(error.localizedDescription)")
            reply(["error": "\(what)：\(error.localizedDescription)"])
        }
        let domain = NSFileProviderDomain(
            identifier: NSFileProviderDomainIdentifier(domainID),
            displayName: displayName)
        switch cmd {
        case "register", "rename":
            NSFileProviderManager.add(domain) { error in
                if let error { fail("注册 domain 失败", error) }
                else { shellLog("fp-domain \(cmd) ok name=\(displayName) id=\(domainID)"); reply([:]) }
            }
        case "remove":
            NSFileProviderManager.remove(domain, mode: .preserveDirtyUserData) { preserved, error in
                if let error { fail("注销 domain 失败", error) }
                else {
                    shellLog("fp-domain remove ok preserved=\(preserved?.path ?? "-")")
                    reply([:])
                }
            }
        case "list":
            NSFileProviderManager.getDomainsWithCompletionHandler { domains, error in
                if let error { fail("列举 domain 失败", error); return }
                reply(["domains": domains.map { d in
                    ["id": d.identifier.rawValue,
                     "displayName": d.displayName,
                     "userEnabled": d.userEnabled,
                     "disconnected": d.isDisconnected] as [String: Any]
                }])
            }
        case "signal":
            guard let manager = NSFileProviderManager(for: domain) else {
                reply(["error": "找不到该 domain 的管理器，挂载可能还没开启"])
                return
            }
            manager.signalEnumerator(for: .workingSet) { error in
                if let error { fail("通知系统刷新失败", error) }
                else {
                    // Match the bridge/helper signal: root too,
                    // so an open Finder window re-enumerates.
                    manager.signalEnumerator(for: .rootContainer) { _ in }
                    reply([:])
                }
            }
        default:
            reply(["error": "未知命令：\(cmd)"])
        }
    }

    // "用其他应用打开" app list: LaunchServices decides which
    // apps can open the file's type. The probe URL is a
    // same-named path in the temp dir — only the extension
    // matters, the file never has to exist.
    func openWithApps(id: String, fileName: String) {
        let base = (fileName as NSString).lastPathComponent
        let probe = FileManager.default.temporaryDirectory.appendingPathComponent(base)
        let ws = NSWorkspace.shared
        let def = ws.urlForApplication(toOpen: probe)
        let apps = ws.urlsForApplications(toOpen: probe).map { url -> [String: Any] in
            var name = url.deletingPathExtension().lastPathComponent
            if let bundle = Bundle(url: url),
               let display = bundle.object(forInfoDictionaryKey: "CFBundleDisplayName") as? String,
               !display.isEmpty {
                name = display
            }
            return ["name": name, "path": url.path, "isDefault": url == def]
        }
        core.api("POST", "/api/shell-result", body: ["id": id, "apps": apps]) { _ in }
    }

    func pickPaths(id: String, folders: Bool) {
        showWindow()
        let panel = NSOpenPanel()
        panel.canChooseFiles = !folders
        panel.canChooseDirectories = folders
        panel.allowsMultipleSelection = true
        panel.prompt = folders ? "选择文件夹" : "选择文件"
        panel.beginSheetModal(for: window) { [weak self] response in
            guard let self = self else { return }
            let paths = response == .OK ? panel.urls.map { $0.path } : [String]()
            shellLog("pick \(folders ? "folders" : "files") -> \(paths.count) path(s)")
            self.core.api("POST", "/api/shell-result", body: ["id": id, "paths": paths]) { _ in }
        }
    }

    func userContentController(_ ucc: WKUserContentController, didReceive message: WKScriptMessage) {
        guard let body = message.body as? [String: Any],
              let action = body["action"] as? String else { return }
        switch action {
        case "close": window.orderOut(nil)
        case "minimize": window.miniaturize(nil)
        case "zoom": window.zoom(nil)
        case "fullscreen": window.toggleFullScreen(nil)
        case "title": if let t = body["title"] as? String { window.title = t }
        case "clipboard-write":
            if let text = body["text"] as? String {
                NSPasteboard.general.clearContents()
                NSPasteboard.general.setString(text, forType: .string)
            }
        case "shell-event":
            if let name = body["name"] as? String {
                handleShellEvent(name: name, payload: body["payload"] as? [String: Any] ?? [:])
            }
        default: shellLog("unknown shell action \(action)")
        }
    }

    // External links (target=_blank / window.open) go to the
    // system browser, not a bare WKWebView window.
    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = navigationAction.request.url,
           url.scheme == "http" || url.scheme == "https" {
            NSWorkspace.shared.open(url)
        }
        return nil
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        pageLoaded = true
        if let pending = pendingMenuRoute {
            pendingMenuRoute = nil
            // Give the page a beat to register its menu-action
            // listener after load before delivering the route
            // the user picked while the core was still starting.
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.4) { [weak self] in
                self?.postMenuRoute(pending)
            }
        }
        coldStartMark("page-loaded")
        shellLog("page loaded: \(webView.url?.absoluteString ?? "?") title=\(webView.title ?? "")")
        let probe = """
          const out = {isMyGo: typeof globalThis.mygo !== 'undefined',
                       shell: window.__zyShell || null};
          for (const m of ['DesktopService.ListMounts','DesktopService.AgentStatus','DesktopService.ListSyncJobs','DesktopService.GetVersions']) {
            try { const r = await globalThis.mygo.callWith(m, []);
                  out[m] = Array.isArray(r) ? 'array:'+r.length : JSON.stringify(r).slice(0,120); }
            catch(e){ out[m] = 'ERR '+e.message; }
          }
          out.bodyText = document.body ? document.body.innerText.slice(0,200) : '';
          return JSON.stringify(out);
        """
        webView.callAsyncJavaScript(probe, arguments: [:], in: nil, in: .page) { result in
            switch result {
            case .success(let value): shellLog("probe: \(value)")
            case .failure(let err): shellLog("probe error: \(err)")
            }
        }
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        shellLog("navigation failed: \(error)")
    }
}

let singleInstance = SingleInstance()
if !singleInstance.acquire() {
    exit(0)
}
let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.run()
