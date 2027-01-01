// SPDX-License-Identifier: MPL-2.0
// ZyDriveShell — Swift shell (docs/swift-shell-plan.md stages
// 0-2). NSWindow + WKWebView + tray + full menus, launching and
// supervising the Go core (zydrive-core) as a child process and
// injecting an origin-gated globalThis.zyBridge bridge
// (core loopback origin only; main-frame navigation off that
// origin goes to the system browser) so the existing
// frontend runs unchanged: RPC over fetch, events over
// fetch-stream SSE (Authorization header, token never in a URL),
// native file drop, zydrive-preview:// scheme forwarded to the
// core, shell callbacks (NSOpenPanel pickers, open-at-login
// LaunchAgent) relayed from core shell:* events.
import AppKit
import Carbon
import CryptoKit
import FileProvider
import UniformTypeIdentifiers
import UserNotifications
import WebKit

func shellLog(_ msg: String) {
    FileHandle.standardError.write(Data("[shell] \(msg)\n".utf8))
}

// Cold-start probe (plan stage 3): same [cold-start] line
// shape and desktop.log landing as the core, opt-in via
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
    // Per-launch token, rotated on EVERY core start (audit
    // item 9): it used to live for the whole shell lifetime,
    // so a local process squatting the fixed port 18765
    // during a crash gap could harvest it from the old
    // page's SSE reconnect / preview requests and then use
    // it against the restarted core. A harvested token is
    // now worthless the moment the next core starts.
    private(set) var token = UUID().uuidString + UUID().uuidString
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
        token = UUID().uuidString + UUID().uuidString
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
        // isRunning too: in the gap between the core dying
        // and terminationHandler clearing addr, a squatter
        // may already hold the port — never send the token
        // to an origin whose core is not our live child.
        guard isRunning, let addr = addr, let url = URL(string: "http://\(addr)\(path)") else {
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

extension CoreProcess {
    // Identity challenge (audit item 9): ask the process at
    // addr to prove it holds this launch's token via
    // HMAC(nonce) — the token itself is never sent to the
    // unverified source. The shell verifies before loading
    // or reloading the page and before injecting the bridge
    // script, so a squatter on the fixed port cannot be
    // loaded as if it were the core. (The ready address
    // itself comes from our child's stdout pipe; this
    // covers reloads and any stale-origin reuse.)
    func verifyIdentity(addr: String, completion: @escaping (Bool) -> Void) {
        let nonce = UUID().uuidString + UUID().uuidString
        guard let url = URL(string: "http://\(addr)/api/identity?nonce=\(nonce)") else {
            DispatchQueue.main.async { completion(false) }
            return
        }
        var req = URLRequest(url: url)
        req.timeoutInterval = 5
        let expected = HMAC<SHA256>.authenticationCode(
            for: Data("zydrive-core-identity:\(nonce)".utf8),
            using: SymmetricKey(data: Data(token.utf8)))
        let expectedHex = expected.map { String(format: "%02x", $0) }.joined()
        URLSession.shared.dataTask(with: req) { data, resp, _ in
            var ok = false
            if let data = data,
               (resp as? HTTPURLResponse)?.statusCode == 200,
               let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
               let proof = obj["proof"] as? String {
                ok = proof == expectedHex
            }
            DispatchQueue.main.async { completion(ok) }
        }.resume()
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
    // v0.73.66: full-size content view — the sidebar brand
    // row shares the traffic-light row (design demo), so the
    // web content runs under the transparent titlebar. Window
    // dragging from that strip: only the non-interactive brand
    // area (top 38pt, right of the traffic lights, within the
    // sidebar) drags the window; double-click zooms like a
    // titlebar. Everything else keeps normal web mouse
    // handling, traffic lights stay system-drawn.
    // 批3: sidebar width follows the frontend breakpoint —
    // <=1100pt window the sidebar is the 64pt icon rail, so
    // the drag strip must stop at 64, not eat main-area
    // top-bar clicks in x in [80, 224).
    override func mouseDown(with event: NSEvent) {
        let p = convert(event.locationInWindow, from: nil)
        let fromTop = bounds.height - p.y
        let inFullScreen = window?.styleMask.contains(.fullScreen) ?? false
        let sidebarWidth: CGFloat = bounds.width <= 1100 ? 64 : 224
        if fromTop < 38 && p.x >= (inFullScreen ? 0 : 80) && p.x < sidebarWidth {
            if event.clickCount == 2 {
                window?.zoom(nil)
            } else {
                window?.performDrag(with: event)
            }
            return
        }
        super.mouseDown(with: event)
    }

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
                evaluateJavaScript("window.__zyDispatch && window.__zyDispatch('zydrive:file-drop', \(text))")
                shellLog("file-drop \(urls.count) path(s)")
                return true
            }
        }
        return super.performDragOperation(sender)
    }
}

// MARK: - Bridge JS (globalThis.zyBridge, the shell bridge)

// Parse the core's "host:port" ready address (ln.Addr().String()
// core-side: normally 127.0.0.1:18765, a random loopback port
// when 18765 was taken, or an explicit --addr in dev).
func coreOrigin(_ addr: String) -> (host: String, port: Int)? {
    guard let colon = addr.lastIndex(of: ":"),
          let port = Int(addr[addr.index(after: colon)...]),
          (1...65535).contains(port) else { return nil }
    var host = String(addr[..<colon])
    if host.hasPrefix("[") && host.hasSuffix("]") {
        host = String(host.dropFirst().dropLast())
    }
    guard !host.isEmpty else { return nil }
    return (host, port)
}

func isLoopbackHost(_ host: String?) -> Bool {
    guard let host = host else { return false }
    return host == "localhost" || host == "::1" || host.hasPrefix("127.")
}

// The script is generated only once the core reports its
// actual address (installBridgeScript, from onReady before
// the page load; regenerated on every core restart, whose
// port may differ). It still re-checks the origin inside the
// page before binding the token: WKUserScript runs on every
// main-frame document, so if any other page ever lands in
// this WebView (a stray link, a redirect) it must not find
// globalThis.zyBridge or the token. The navigation delegate is
// the first wall; this check is the second, and it fails
// closed on any mismatch.
func bridgeJS(token: String, coreHost: String, corePort: Int, fullScreen: Bool = false) -> String {
    return """
    (function(){
      var host = location.hostname.replace(/^\\[|\\]$/g, '');
      if (location.protocol !== 'http:' || host !== \(jsonString(coreHost)) || location.port !== '\(corePort)') return;
      const TOKEN = \(jsonString(token));
      window.__zyShell = {kind: \(jsonString(shellKind)), version: \(jsonString(shellVersion())), fullscreen: \(fullScreen ? "true" : "false")};
      const listeners = {};
      function dispatch(name, payload){
        (listeners[name]||[]).slice().forEach(fn=>{ try{ fn(payload); }catch(e){ console.error(e); } });
      }
      window.__zyDispatch = dispatch;
      async function callWith(method, args, options){
        const resp = await fetch('/api/rpc', {method:'POST',
          headers:{'Content-Type':'application/json','Authorization':'Bearer '+TOKEN},
          signal: options && options.signal ? options.signal : undefined,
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
      globalThis.zyBridge = {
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
      console.log('[bridge] globalThis.zyBridge installed');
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

// 图床 single-image cap, pre-checked before any read or
// encode: same 50 MB the core enforces
// (imageHostMaxBytes) and the 图床 page checks. A
// 48–50 MB image used to be read whole, base64'd past
// the RPC body limit, and misreported as 没连上核心.
let imageHostMaxBytes = 50 * 1024 * 1024

func menuSizeText(_ bytes: Int) -> String {
    if bytes >= 1024 * 1024 {
        return String(format: "%.1f MB", Double(bytes) / 1048576.0)
    }
    return "\(max(bytes / 1024, 1)) KB"
}

func imageHostTooBigText(_ bytes: Int) -> String {
    "图片超过 50 MB（这张约 \(menuSizeText(bytes))），图床暂不支持这么大的图，请压缩或换一张小一点的"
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
    // Retained so the bridge user script can be (re)installed
    // when the core reports its actual address; the script
    // embeds that host:port for its in-page origin gate, so
    // it cannot be built at window-creation time.
    let userContentController = WKUserContentController()
    // Core origin from the last verified ready report.
    // Revoked the moment the core exits (revokeCoreTrust):
    // during the restart gap the fixed port may be held by
    // a squatter, and that origin must not count as core
    // navigation or receive the bridge token.
    var coreHost: String?
    var corePort: Int?
    var statusItem: NSStatusItem!
    let previewHandler = PreviewSchemeHandler()
    var quitting = false
    var quitWaitingDecision = false
    // Quit handshake with the page: ack = page received
    // exit-request and is deciding (summary read / dialog
    // about to open); dialogShown = the frontend confirm
    // is on screen. Either cancels the 5s native fallback
    // — it exists only for a page that never responds,
    // and firing it over an open frontend dialog stacked
    // two confirms when the user thought for >5s.
    // quitFallbackGen invalidates a scheduled fallback
    // when ack/decision lands first.
    var quitPageAcked = false
    var quitDialogShown = false
    var quitFallbackGen = 0
    // Native fallback bookkeeping: the exit-state fetch and
    // the modal alert each suppress a second fallback (a
    // repeat Cmd+Q must not stack native-on-native), and
    // quitEscape* arms the acked-but-no-dialog escape hatch
    // only after a repeat quit re-asks the page and another
    // 5s passes with still no dialog/decision.
    var quitFallbackFetchInFlight = false
    var quitNativeAlertShown = false
    var quitEscapeArmed = false
    var quitEscapeGen = 0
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
    // pageReadyForRoutes: the frontend's menu-action
    // listener is registered (page-ready shell message).
    // Routes clicked before that — core still starting,
    // page reloading — queue in pendingMenuRoutes and
    // flush on ready, instead of broadcasting into a page
    // with no listener and silently losing the click.
    var pageReadyForRoutes = false
    var pendingMenuRoutes: [[String: Any]] = []
    var hotKeyRegistered = false
    var hotKeyRef: EventHotKeyRef?
    var hotKeyHandlerRef: EventHandlerRef?
    var notificationDeniedLogged = false
    // Last known notification authorization: when denied,
    // every menu result notification is silently dropped
    // by macOS, so the menu itself must say so (refreshed
    // on menu open and whenever notify() learns it).
    var notificationAuthDenied = false
    var lastMenuPlaceholder: String?
    // Menu-action in-flight guards: a second click while
    // the first is still running must not repeat the
    // action (⌃⌥U double-press uploaded twice, same-second
    // same-name; run/pause/update double-clicks stacked
    // requests with no feedback until completion).
    var imageHostUploadInFlight = false
    var runJobInFlight: Set<String> = []
    var pauseAllInFlight = false
    var updateCheckInFlight = false
    var uploadFilesInFlight: Set<String> = []
    var revealInFlight: Set<String> = []

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)
        DistributedNotificationCenter.default().addObserver(
            self, selector: #selector(showWindow),
            name: SingleInstance.activateNotification, object: nil)
        NSWorkspace.shared.notificationCenter.addObserver(
            self, selector: #selector(systemWillSleep),
            name: NSWorkspace.willSleepNotification, object: nil)
        clearStaleProgressNotifications()
        buildMenu()
        buildWindow()
        buildTray()
        // previewHandler.token stays empty until the core's
        // identity is verified on ready — never hand a token
        // to an unverified origin (audit item 9).
        core.onReady = { [weak self] addr in
            guard let self = self else { return }
            self.core.verifyIdentity(addr: addr) { [weak self] verified in
                guard let self = self else { return }
                guard verified, self.core.isRunning, self.core.addr == addr else {
                    shellLog("core identity verification failed for \(addr); not loading page")
                    return
                }
                self.coreRestarts = 0
                self.previewHandler.coreAddr = addr
                self.previewHandler.token = self.core.token
                self.installBridgeScript(addr: addr)
                let url = URL(string: "http://\(addr)/" + (coldStartEnabled ? "?coldstart=1" : ""))!
                shellLog("loading \(url)")
                self.pageLoaded = false
                self.pageReadyForRoutes = false
                // 固定端口 origin 下 WKWebView 会启发式缓存旧
                // index.html，更新后页面还跑旧版前端（2026-12-30
                // 实测后端/壳 0.73.54、前端停在 0.73.47）。入口
                // 文档每次绕过本地缓存取新，带哈希的 assets
                // 仍走缓存；服务端也给了 no-store 双保险。
                var req = URLRequest(url: url)
                req.cachePolicy = .reloadIgnoringLocalCacheData
                self.webView.load(req)
                self.coreReadyOnce = true
                self.pollMenuStatusForDot()
            }
        }
        core.onExit = { [weak self] status in
            guard let self = self else { return }
            // A clean core exit (status 0) only ever comes from
            // the quit hook / a termination signal — never a
            // crash. That IS a quit decision, whether or not
            // this shell asked first: the update-install path
            // calls ConfirmExit(true) from the page without the
            // Cmd+Q handshake, and if the exit-decision event
            // is lost the shell must still terminate instead of
            // relaunching the old core while the installer
            // waits for the app to disappear (2026-12-29
            // 一键更新没换上; earlier 2026-12-23 measurement:
            // 5.8s quit, core relaunched once).
            if self.quitting || status == 0 {
                self.quitting = true
                self.quitWaitingDecision = false
                // Window disappears first: update flow must read
                // as auto-exit -> swap -> auto-relaunch, not a
                // page refresh in a lingering window.
                self.window.orderOut(nil)
                shellLog("core stopped for quit status=\(status); window hidden, terminating shell")
                NSApp.terminate(nil)
                return
            }
            self.revokeCoreTrust()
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
        alert.informativeText = "\(shellKind) + Go 核心构建\n挂载后台与同步引擎与桌面版一致。"
        alert.addButton(withTitle: "好")
        alert.runModal()
    }

    @objc func closeWindow() { window.orderOut(nil) }
    @objc func minimizeWindow() { window.miniaturize(nil) }
    @objc func zoomWindow() { window.zoom(nil) }
    // Core died: revoke trust in its origin immediately
    // (audit item 9). The bridge script (which carries the
    // token) is removed, the preview handler forgets the
    // address/token, and the old page is replaced so its JS
    // stops reconnecting SSE / fetching previews against
    // whoever may squat the fixed port in the gap. The next
    // core starts with a fresh token and is identity-
    // verified before anything loads again.
    func revokeCoreTrust() {
        userContentController.removeAllUserScripts()
        coreHost = nil
        corePort = nil
        previewHandler.coreAddr = nil
        previewHandler.token = ""
        pageLoaded = false
        pageReadyForRoutes = false
        webView.loadHTMLString(
            "<html><head><meta charset='utf-8'><style>"
            + ":root{color-scheme:light dark}"
            + "body{font-family:-apple-system,sans-serif;display:flex;"
            + "align-items:center;justify-content:center;height:100vh;margin:0}"
            + "</style></head><body><p>ZyDrive 核心意外退出，正在重启…</p></body></html>",
            baseURL: nil)
    }

    @objc func reloadPage() {
        // Cmd+R must never load whoever holds the fixed port
        // during a crash gap (audit item 9): only reload
        // when our core child is live, the page is on its
        // origin, and that origin just proved it holds this
        // launch's token.
        guard core.isRunning, let addr = core.addr,
              let url = webView.url, isCoreOrigin(url) else {
            shellLog("reload ignored: core not running or page not on core origin")
            return
        }
        core.verifyIdentity(addr: addr) { [weak self] verified in
            guard let self = self else { return }
            guard verified, self.core.isRunning, self.core.addr == addr else {
                shellLog("reload ignored: core identity verification failed")
                return
            }
            // Menu routes clicked during the reload queue
            // until the new page reports ready (didStart also
            // resets this; doing it here covers the gap before
            // navigation actually starts).
            self.pageLoaded = false
            self.pageReadyForRoutes = false
            // reloadFromOrigin 绕过本地缓存：普通 reload 可能
            // 继续用缓存的旧 index.html（同上，更新后前端
            // 版本停在旧版）。
            self.webView.reloadFromOrigin()
        }
    }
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
        config.userContentController = userContentController
        // No bridge user script yet: it embeds the core's
        // actual host:port for its origin gate, known only
        // when the core reports ready. installBridgeScript
        // adds it from onReady, before the page load.
        userContentController.add(self, name: "shell")
        webView = ShellWebView(frame: NSRect(x: 0, y: 0, width: 1280, height: 800), configuration: config)
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.registerForDraggedTypes([.fileURL])
        window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1280, height: 800),
                          styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
                          backing: .buffered, defer: false)
        // v0.73.66: logo/wordmark sit in the traffic-light row
        // (design demo) instead of below a native titlebar.
        // Title stays set for Window menu / accessibility,
        // just not drawn; traffic lights remain system buttons.
        window.titlebarAppearsTransparent = true
        window.titleVisibility = .hidden
        window.title = "ZyDrive"
        window.minSize = NSSize(width: 960, height: 600)
        window.contentView = webView
        window.delegate = self
        window.setFrameAutosaveName("main")
        window.center()
        // Dock icon comes from the bundle icns; never set at
        // runtime (stage 2 requirement).
    }

    // (Re)install the bridge script for the core's actual
    // address. Called from onReady before loading the page,
    // and again after every core restart (the fallback port
    // may differ from the previous run's). A non-loopback
    // core host (explicit --addr in dev) gets no token
    // injection at all: the page still loads, the bridge
    // stays absent, and the log says why — never inject the
    // token for a non-loopback origin.
    func installBridgeScript(addr: String) {
        guard let origin = coreOrigin(addr) else {
            shellLog("core addr unparseable; bridge not installed")
            coreHost = nil
            corePort = nil
            userContentController.removeAllUserScripts()
            return
        }
        coreHost = origin.host
        corePort = origin.port
        userContentController.removeAllUserScripts()
        guard isLoopbackHost(origin.host) else {
            shellLog("core host \(origin.host) is not loopback; bridge token not injected")
            return
        }
        let script = WKUserScript(
            source: bridgeJS(token: core.token,
                             coreHost: origin.host, corePort: origin.port,
                             fullScreen: window?.styleMask.contains(.fullScreen) ?? false),
            injectionTime: .atDocumentStart, forMainFrameOnly: true)
        userContentController.addUserScript(script)
    }

    func isCoreOrigin(_ url: URL) -> Bool {
        guard let host = coreHost, let port = corePort,
              url.scheme?.lowercased() == "http",
              var urlHost = url.host else { return false }
        if urlHost.hasPrefix("[") && urlHost.hasSuffix("]") {
            urlHost = String(urlHost.dropFirst().dropLast())
        }
        return urlHost == host && url.port == port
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

    // Notification kinds double as the grouping key. Without
    // a threadIdentifier macOS folds every ZyDrive
    // notification into one stack whose collapsed banner is
    // just "ZyDrive / N 个通知" — the title/body were filled
    // in all along, the user simply never saw them (reported
    // 2026-12-28). One thread per kind keeps unrelated
    // results in separate stacks, and summaryArgument +
    // categorySummaryFormat make even a folded stack say
    // what it holds ("3 条图床通知") instead of a bare count.
    enum NotifyKind: String, CaseIterable {
        case imageHost = "image-host"
        case upload
        case sync
        case update
        case auth
        case finder
        case core

        var groupId: String { "com.luckzk.zy-drive.notify.\(rawValue)" }
        var summary: String {
            switch self {
            case .imageHost: return "图床"
            case .upload: return "上传"
            case .sync: return "同步任务"
            case .update: return "检查更新"
            case .auth: return "授权"
            case .finder: return "Finder"
            case .core: return "核心"
            }
        }
    }

    private var notifyCategoriesRegistered = false

    private func registerNotifyCategories(_ center: UNUserNotificationCenter) {
        guard !notifyCategoriesRegistered else { return }
        notifyCategoriesRegistered = true
        center.setNotificationCategories(Set(NotifyKind.allCases.map { kind in
            UNNotificationCategory(
                identifier: kind.groupId, actions: [], intentIdentifiers: [],
                hiddenPreviewsBodyPlaceholder: nil,
                categorySummaryFormat: "%u 条%@通知", options: [])
        }))
    }

    // A progress banner ("正在上传…") left behind by a quit
    // or crash mid-upload would sit in Notification Center
    // forever and keep folding newer results into its stack;
    // drop those at launch. Finished results stay.
    func clearStaleProgressNotifications() {
        guard Bundle.main.bundleIdentifier != nil else { return }
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        registerNotifyCategories(center)
        center.getDeliveredNotifications { delivered in
            let stale = delivered
                .filter { $0.request.content.title.hasPrefix("正在上传") }
                .map { $0.request.identifier }
            if !stale.isEmpty {
                center.removeDeliveredNotifications(withIdentifiers: stale)
            }
        }
    }

    // System notifications for menu actions that finish
    // without opening the window. Permission is requested on
    // first use; if the user said no, stay silent (log once)
    // rather than nagging with alerts.
    //
    // Every call carries a kind (grouping, see NotifyKind)
    // and an id: reposting with the same id replaces the
    // delivered notification instead of stacking a new one,
    // so a flow's progress banner is replaced by its result
    // and repeated same-kind results keep only the latest.
    // Pass a per-entity id (mount/job) when results for
    // different drives or jobs must not replace each other;
    // ids are never shown to the user. Title must say what
    // happened to which drive/job on its own — it is the
    // one line a folded stack still shows — and body must
    // not be empty.
    func notify(_ title: String, _ body: String, sound: Bool = false,
                kind: NotifyKind, id: String? = nil, subtitle: String? = nil) {
        guard Bundle.main.bundleIdentifier != nil else {
            shellLog("notification skipped (no bundle id): \(title) — \(body)")
            return
        }
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        registerNotifyCategories(center)
        let post = {
            let content = UNMutableNotificationContent()
            content.title = title
            if let subtitle = subtitle, !subtitle.isEmpty {
                content.subtitle = subtitle
            }
            content.body = body
            content.threadIdentifier = kind.groupId
            content.categoryIdentifier = kind.groupId
            content.summaryArgument = kind.summary
            // .active for everything: these banners are the
            // only feedback for a menu action, so .passive
            // (Notification Center only) would hide the
            // result, and .timeSensitive needs an entitlement
            // this ad-hoc-signed app does not have. Sound
            // already marks "needs attention" at call sites;
            // reuse it to order a folded stack.
            content.interruptionLevel = .active
            content.relevanceScore = sound ? 1.0 : 0.5
            if sound { content.sound = .default }
            center.add(UNNotificationRequest(
                identifier: "zydrive.notify.\(id ?? kind.rawValue)",
                content: content, trigger: nil)) { error in
                if let error = error {
                    shellLog("notification post failed: \(error.localizedDescription)")
                }
            }
        }
        center.getNotificationSettings { [weak self] settings in
            DispatchQueue.main.async {
                switch settings.authorizationStatus {
                case .authorized, .provisional:
                    self?.notificationAuthDenied = false
                    post()
                case .notDetermined:
                    center.requestAuthorization(options: [.alert, .sound]) { granted, error in
                        DispatchQueue.main.async {
                            if granted {
                                self?.notificationAuthDenied = false
                                post()
                            } else {
                                // The menu carries a visible
                                // 通知已被系统关闭 row from
                                // here on; results are not
                                // just silently swallowed.
                                self?.notificationAuthDenied = true
                                shellLog("notification permission not granted"
                                    + (error.map { ": \($0.localizedDescription)" } ?? "")
                                    + "; menu results will be silent")
                            }
                        }
                    }
                default: // .denied
                    self?.notificationAuthDenied = true
                    if self?.notificationDeniedLogged != true {
                        self?.notificationDeniedLogged = true
                        shellLog("notifications denied for ZyDrive; menu results will be silent")
                    }
                }
            }
        }
    }

    // Refresh the denied flag for the menu row (the user
    // may have flipped it in System Settings since the
    // last notify). A change rebuilds the open menu in
    // place with the last known status.
    func refreshNotificationAuth() {
        guard Bundle.main.bundleIdentifier != nil else { return }
        UNUserNotificationCenter.current().getNotificationSettings { [weak self] settings in
            DispatchQueue.main.async {
                guard let self = self else { return }
                let denied = settings.authorizationStatus == .denied
                guard denied != self.notificationAuthDenied else { return }
                self.notificationAuthDenied = denied
                if self.trayMenu != nil {
                    self.rebuildTrayMenu(status: self.lastMenuStatus,
                                         placeholder: self.lastMenuStatus == nil
                                            ? self.lastMenuPlaceholder : nil)
                }
            }
        }
    }

    @objc func openNotificationSettings() {
        // Notifications pane; the legacy preference URL
        // redirects to the right pane on current macOS.
        if let url = URL(string: "x-apple.systempreferences:com.apple.preference.notifications") {
            NSWorkspace.shared.open(url)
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
    // frontend where to go (zydrive:menu-action). Until
    // the page reports its menu-action listener ready
    // (core still starting, page reloading, React not yet
    // mounted), routes queue here and flush on page-ready
    // — posting earlier broadcast into a page with no
    // listener and the click silently vanished (window
    // came forward, no navigation). The core additionally
    // queues menu-actions broadcast with no SSE
    // subscriber, covering the reconnect-backoff gap.
    func sendMenuRoute(_ action: String, mountId: String? = nil, jobId: String? = nil) {
        var payload: [String: Any] = ["action": action]
        if let mountId = mountId { payload["mountId"] = mountId }
        if let jobId = jobId { payload["jobId"] = jobId }
        showWindow()
        if pageReadyForRoutes {
            postMenuRoute(payload)
        } else {
            pendingMenuRoutes.append(payload)
            if pendingMenuRoutes.count > 8 {
                pendingMenuRoutes.removeFirst(pendingMenuRoutes.count - 8)
            }
            shellLog("menu route \(action) queued until page ready")
        }
    }

    func flushPendingMenuRoutes() {
        guard pageReadyForRoutes, !pendingMenuRoutes.isEmpty else { return }
        let queued = pendingMenuRoutes
        pendingMenuRoutes = []
        for payload in queued { postMenuRoute(payload) }
        shellLog("flushed \(queued.count) queued menu route(s)")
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
        refreshNotificationAuth()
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
        lastMenuPlaceholder = placeholder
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

        // Silent-failure warnings, in the menu itself (not
        // just the log): notifications denied means every
        // menu result below would vanish without a trace;
        // a failed hot-key registration means ⌃⌥U does
        // nothing system-wide. Both say so where the user
        // is looking.
        if notificationAuthDenied {
            let item = trayItem(menu, "通知已被系统关闭，菜单结果不会弹出（点这里打开系统设置）",
                                action: #selector(openNotificationSettings))
            item.toolTip = "在系统设置 → 通知 → ZyDrive 里打开通知后，上传/同步等菜单结果才会弹出"
        }
        if !hotKeyRegistered {
            _ = trayItem(menu, "⌃⌥U 快捷键没注册成功（可能被其他应用占用），可从下面菜单上传",
                         enabled: false)
        }

        // Image host: clipboard / pick / recent links. The
        // first two re-fetch status when clicked, so they stay
        // enabled even in the placeholder/failure menu —
        // unless an upload is already in flight, when both
        // disable so a double-press cannot upload twice.
        _ = trayItem(menu, imageHostUploadInFlight
                        ? "正在上传图片到图床…"
                        : "从剪贴板上传图片到图床",
                     action: #selector(uploadClipboardImage),
                     key: hotKeyRegistered ? "u" : "",
                     modifiers: [.control, .option],
                     enabled: !imageHostUploadInFlight)
        _ = trayItem(menu, "选择图片上传到图床…",
                     action: #selector(chooseImagesToImageHost),
                     enabled: !imageHostUploadInFlight)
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
                let mountId = menuStr(m["id"])
                if menuBool(m["loading"]) {
                    // Still loading at startup: listed as a
                    // placeholder, not dropped and not
                    // clickable into a half-built provider.
                    _ = trayItem(uploadMenu, menuShort(name) + "（正在加载）",
                                 enabled: false)
                    continue
                }
                // Expired drives stay clickable: the click
                // explains itself in a notification instead of
                // a dead grey row (preview behaviour). A drive
                // whose upload is already being queued
                // disables until that finishes.
                let busy = uploadFilesInFlight.contains(mountId)
                let item = trayItem(
                    uploadMenu,
                    menuShort(name) + (isExpired ? "（授权已过期）"
                                       : busy ? "（正在加入队列…）" : ""),
                    action: #selector(uploadFilesToMount),
                    enabled: !busy,
                    represented: ["mountId": mountId, "name": name,
                                  "authExpired": isExpired])
                item.toolTip = name
            }
        }
        menu.addItem(.separator())

        // Finder mounts (fpListed = a domain row exists in
        // any non-off state, ✓ = mounted right now).
        // Keying off fpEnabled (the Settings switch) hid
        // exactly the error / daemon_offline drives the
        // status header was reporting; fpListed keeps them
        // listed with their state. fpEnabled remains the
        // fallback for an older core without fpListed.
        let finderMenu = traySubmenu(menu, "在 Finder 中打开")
        let fpMounts = mounts.filter {
            menuBool($0["fpListed"]) || menuBool($0["fpEnabled"])
        }
        let loadingMounts = mounts.filter { menuBool($0["loading"]) }
        if status == nil {
            _ = trayItem(finderMenu, placeholder ?? "状态获取失败，稍后再试", enabled: false)
        } else if fpMounts.isEmpty && !loadingMounts.isEmpty {
            // Drives still loading: mount state is not
            // known yet — a placeholder, not 还没有开启挂载.
            _ = trayItem(finderMenu, "网盘正在加载，挂载状态稍后确认", enabled: false)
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
                let mountId = menuStr(m["id"])
                let item = trayItem(
                    finderMenu, menuShort(name) + suffix,
                    action: #selector(revealMountInFinder),
                    enabled: !revealInFlight.contains(mountId),
                    represented: ["mountId": mountId, "name": name,
                                  "authExpired": isExpired,
                                  "fpState": fpState,
                                  "loading": menuBool(m["loading"])],
                    state: (fpState == "on" || fpState == "on_readonly")
                        ? .on : .off)
                item.toolTip = name
            }
            // Loading drives with no domain row yet are not
            // listed above; say they exist instead of
            // letting the submenu look complete.
            let unlistedLoading = loadingMounts.filter {
                !menuBool($0["fpListed"]) && !menuBool($0["fpEnabled"])
            }
            if !unlistedLoading.isEmpty {
                _ = trayItem(finderMenu,
                             "另有 \(unlistedLoading.count) 个网盘正在加载",
                             enabled: false)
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
                             pauseAllInFlight
                                ? "正在暂停全部任务…"
                                : pausableJobs > 0
                                ? "暂停全部任务（\(pausableJobs) 个）"
                                : "暂停全部任务（已全部暂停）",
                             action: #selector(pauseAllJobs),
                             enabled: pausableJobs > 0 && !pauseAllInFlight)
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
                let jobId = menuStr(job["id"])
                let starting = runJobInFlight.contains(jobId)
                let item = trayItem(syncMenu,
                                    starting ? "\(menuShort(name))  正在启动…"
                                             : "\(menuShort(name))  \(note)",
                                    action: #selector(runJobFromMenu),
                                    enabled: !starting,
                                    represented: ["jobId": jobId,
                                                  "name": name])
                item.toolTip = starting
                    ? "\(name)（正在启动）"
                    : (state == "failed" || phase == "failed")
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
        _ = trayItem(menu, updateCheckInFlight ? "正在检查更新…" : "检查更新…",
                     action: #selector(checkUpdateFromMenu),
                     enabled: !updateCheckInFlight)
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
                            "图片没上传，打开主窗口看看核心是否正常", sound: true,
                            kind: .core, id: "core-unreachable")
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
                case "expired":
                    // Target drive's auth expired: name it
                    // and go straight to re-auth instead of
                    // uploading into a dead token.
                    let expiredName = menuStr(out["mountName"])
                    self.notify(expiredName.isEmpty
                                    ? "图床目标盘的授权已过期"
                                    : "「\(expiredName)」的授权已过期",
                                "图片没上传，也没有自动换到其他盘。重新授权后再试，或在图床页换一个网盘。",
                                sound: true,
                                kind: .auth, id: "auth-\(mountId)")
                    if mountId.isEmpty {
                        self.sendMenuRoute("imagehost")
                    } else {
                        self.sendMenuRoute("reauth", mountId: mountId)
                    }
                case "needs_domain":
                    let domainName = menuStr(out["mountName"])
                    self.notify(domainName.isEmpty
                                    ? "图床目标盘还没填公开访问域名"
                                    : "「\(domainName)」还没填公开访问域名",
                                "图片没上传。编辑这个 S3/R2 网盘填上公开访问域名，或在图床页换一个网盘。",
                                sound: true,
                                kind: .imageHost, id: "image-host-target")
                    self.sendMenuRoute("imagehost")
                case "pending":
                    self.notify("网盘还在加载",
                                "图床目标盘还没加载完，图片没上传。等几秒再试一次。",
                                kind: .imageHost, id: "image-host-target")
                case "missing":
                    self.notify("图床目标盘已不在",
                                "之前选的网盘可能已删除或不再支持图床，图片没上传，"
                                    + "也没有自动换到其他盘。请在图床页重新选择。",
                                sound: true,
                                kind: .imageHost, id: "image-host-target")
                    self.sendMenuRoute("imagehost")
                case "none":
                    self.notify("还没有支持图床的网盘",
                                "先添加一个 OneDrive 或 S3/R2 网盘，之后就能一键上传",
                                kind: .imageHost, id: "image-host-target")
                    self.sendMenuRoute("imagehost")
                default:
                    if mountId.isEmpty {
                        self.notify("图床还没设置好",
                                    "在图床页选一个网盘和文件夹，之后就能一键上传",
                                    kind: .imageHost, id: "image-host-target")
                    } else {
                        self.notify("图床目标盘已不在",
                                    "之前选的网盘可能已删除或不再支持图床，图片没上传，"
                                        + "也没有自动换到其他盘。请在图床页重新选择。",
                                    sound: true,
                                    kind: .imageHost, id: "image-host-target")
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
        // Last size gate before encoding (callers pre-check
        // earlier, before reading): over the cap must read
        // as 太大了 with the limit, never as a transport
        // failure. Base64 of a near-cap image is ~67 MB of
        // string work — off the main queue so the shell
        // does not beachball.
        guard data.count <= imageHostMaxBytes else {
            completion(nil, imageHostTooBigText(data.count))
            return
        }
        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            let encoded = data.base64EncodedString()
            DispatchQueue.main.async {
                guard let self = self else { return }
                self.core.rpc("DesktopService.ImageHostUpload",
                              args: [mountId, folder, name, encoded, 0],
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
        }
    }

    private func copyToPasteboard(_ text: String) {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
    }

    // Copy a finished upload's Markdown only if the
    // clipboard is still what it was when the upload
    // started: the user may have copied something else
    // mid-upload, and silently overwriting that is worse
    // than not copying. Returns whether it copied; the
    // caller tells the user where the link lives instead
    // (this notification + 图床记录).
    private func copyMarkdownIfClipboardUnchanged(_ markdown: String,
                                                  sinceChangeCount: Int) -> Bool {
        guard NSPasteboard.general.changeCount == sinceChangeCount else {
            return false
        }
        copyToPasteboard(markdown)
        return true
    }

    // Clipboard image -> PNG data, completion on main.
    // PNG passes through (size-checked before anything
    // else); TIFF conversion runs off the main queue so a
    // huge screenshot does not beachball the shell, and
    // the converted size is checked before upload. The
    // changeCount is captured with the read so the caller
    // can tell whether the user copied something newer
    // while the upload ran.
    private func clipboardPNGData(
        _ completion: @escaping (Data?, Int, String?) -> Void) {
        let pb = NSPasteboard.general
        let changeCount = pb.changeCount
        if let png = pb.data(forType: .png), !png.isEmpty {
            if png.count > imageHostMaxBytes {
                completion(nil, changeCount, imageHostTooBigText(png.count))
            } else {
                completion(png, changeCount, nil)
            }
            return
        }
        guard let tiff = pb.data(forType: .tiff) else {
            // Rare catch-all (no PNG/TIFF flavor): NSImage
            // is not documented thread-safe, so this path
            // stays on main as before; the common
            // screenshot flavors convert off-main below.
            if let image = NSImage(pasteboard: pb),
               let repData = image.tiffRepresentation,
               let rep = NSBitmapImageRep(data: repData),
               let png = rep.representation(using: .png, properties: [:]),
               !png.isEmpty {
                if png.count > imageHostMaxBytes {
                    completion(nil, changeCount, imageHostTooBigText(png.count))
                } else {
                    completion(png, changeCount, nil)
                }
            } else {
                completion(nil, changeCount, nil)
            }
            return
        }
        DispatchQueue.global(qos: .userInitiated).async {
            var png: Data?
            if let rep = NSBitmapImageRep(data: tiff) {
                png = rep.representation(using: .png, properties: [:])
            }
            DispatchQueue.main.async {
                guard let png = png, !png.isEmpty else {
                    completion(nil, changeCount, nil)
                    return
                }
                if png.count > imageHostMaxBytes {
                    completion(nil, changeCount, imageHostTooBigText(png.count))
                } else {
                    completion(png, changeCount, nil)
                }
            }
        }
    }

    @objc func uploadClipboardImage() {
        // In-flight guard first: ⌃⌥U连按 used to upload the
        // same clipboard repeatedly (same-second same-name
        // on the cloud). The menu item disables meanwhile;
        // the hot key lands here and is told, not queued.
        guard !imageHostUploadInFlight else {
            notify("图片正在上传", "上一张还没传完，传好后 Markdown 链接会自动复制",
                   kind: .imageHost, id: "image-host-upload")
            return
        }
        imageHostUploadInFlight = true
        clipboardPNGData { [weak self] data, changeCount, sizeError in
            guard let self = self else { return }
            guard let data = data else {
                self.imageHostUploadInFlight = false
                if let sizeError = sizeError {
                    self.notify("图片没传上去", sizeError, sound: true,
                                kind: .imageHost, id: "image-host-upload")
                } else {
                    self.notify("剪贴板里没有图片", "先截图或复制一张图片，再点这里上传",
                                kind: .imageHost, id: "image-host-hint")
                }
                return
            }
            self.imageHostTarget { [weak self] target in
                guard let self = self else { return }
                guard let target = target else {
                    self.imageHostUploadInFlight = false
                    return
                }
                let f = DateFormatter()
                f.locale = Locale(identifier: "en_US_POSIX")
                f.dateFormat = "yyyy-MM-dd HH.mm.ss"
                let name = "截图 \(f.string(from: Date())).png"
                self.notify("正在上传剪贴板图片到图床…",
                            "传好后 Markdown 链接会自动复制",
                            kind: .imageHost, id: "image-host-upload",
                            subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                self.uploadOneImage(mountId: target.mountId, folder: target.folder,
                                    name: name, data: data) { [weak self] markdown, error in
                    guard let self = self else { return }
                    self.imageHostUploadInFlight = false
                    if let markdown = markdown {
                        if self.copyMarkdownIfClipboardUnchanged(
                            markdown, sinceChangeCount: changeCount) {
                            self.notify("图片已上传，Markdown 链接已复制", markdown, sound: true,
                                        kind: .imageHost, id: "image-host-upload",
                                        subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                        } else {
                            self.notify("图片已上传，链接没覆盖剪贴板",
                                        "上传期间你复制了新内容，剪贴板保持原样。Markdown 链接：\(markdown)（也可在图床记录里复制）",
                                        sound: true,
                                        kind: .imageHost, id: "image-host-upload",
                                        subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                        }
                    } else {
                        self.notify("图片没传上去", error ?? "请稍后再试", sound: true,
                                    kind: .imageHost, id: "image-host-upload",
                                    subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                    }
                }
            }
        }
    }

    @objc func chooseImagesToImageHost() {
        guard !imageHostUploadInFlight else {
            notify("图片正在上传", "上一批还没传完，传好后再选新的",
                   kind: .imageHost, id: "image-host-upload")
            return
        }
        imageHostUploadInFlight = true
        imageHostTarget { [weak self] target in
            guard let self = self else { return }
            guard let target = target else {
                self.imageHostUploadInFlight = false
                return
            }
            let panel = NSOpenPanel()
            panel.canChooseFiles = true
            panel.canChooseDirectories = false
            panel.allowsMultipleSelection = true
            panel.allowedContentTypes = [.image]
            panel.prompt = "上传"
            panel.message = "选择要上传到图床的图片（可多选，单张不超过 50 MB），目标："
                + self.imageHostTargetText(target.mountName, target.folder)
            NSApp.activate(ignoringOtherApps: true)
            panel.begin { [weak self] response in
                guard let self = self else { return }
                guard response == .OK, !panel.urls.isEmpty else {
                    self.imageHostUploadInFlight = false
                    return
                }
                self.uploadChosenImages(panel.urls, target: target)
            }
        }
    }

    // Sequential uploads (order kept, cloud not hammered);
    // each file's size is stat-checked before it is read,
    // and reads happen off the main queue, so an oversize
    // pick is refused by name without being read whole.
    // All-success copies the last Markdown (unless the
    // clipboard changed meanwhile); partial success copies
    // the last good one and names what failed. Clears
    // imageHostUploadInFlight when the batch ends.
    private func uploadChosenImages(
        _ urls: [URL],
        target: (mountId: String, mountName: String, folder: String)) {
        let changeCount = NSPasteboard.general.changeCount
        notify("正在上传 \(urls.count) 张图片到图床…",
               urls.count == 1 ? "传好后 Markdown 链接会自动复制"
                   : "传好后最后一张的 Markdown 链接会自动复制",
               kind: .imageHost, id: "image-host-upload",
               subtitle: "目标：\(imageHostTargetText(target.mountName, target.folder))")
        var successes: [String] = []
        var failures: [String] = []
        func step(_ index: Int) {
            if index >= urls.count {
                self.imageHostUploadInFlight = false
                let copied = successes.last.map {
                    self.copyMarkdownIfClipboardUnchanged($0, sinceChangeCount: changeCount)
                } ?? false
                if failures.isEmpty, let last = successes.last {
                    if copied {
                        self.notify("图片已上传，Markdown 链接已复制",
                                    urls.count == 1 ? last
                                        : "共 \(urls.count) 张，最后一张的链接已复制：\(last)",
                                    sound: true,
                                    kind: .imageHost, id: "image-host-upload",
                                    subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                    } else {
                        self.notify("图片已上传，链接没覆盖剪贴板",
                                    "上传期间你复制了新内容，剪贴板保持原样。最后一张的 Markdown 链接：\(last)（也可在图床记录里复制）",
                                    sound: true,
                                    kind: .imageHost, id: "image-host-upload",
                                    subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                    }
                } else {
                    var body = failures.prefix(3).joined(separator: "\n")
                    if failures.count > 3 { body += "\n等 \(failures.count) 张没传上去" }
                    if !successes.isEmpty {
                        body += copied
                            ? "\n已传好的 \(successes.count) 张里，最后一张的链接已复制"
                            : "\n已传好的 \(successes.count) 张链接在图床记录里（剪贴板已被新内容占用，没覆盖）"
                    }
                    self.notify("有 \(failures.count) 张图片没传上去", body, sound: true,
                                kind: .imageHost, id: "image-host-upload",
                                subtitle: "目标：\(self.imageHostTargetText(target.mountName, target.folder))")
                }
                return
            }
            let url = urls[index]
            let name = url.lastPathComponent
            DispatchQueue.global(qos: .userInitiated).async { [weak self] in
                // Stat before read: an oversize file is
                // refused from its metadata, never read
                // whole just to be rejected.
                let attrs = try? FileManager.default.attributesOfItem(atPath: url.path)
                let size = (attrs?[.size] as? NSNumber)?.intValue
                if let size = size, size > imageHostMaxBytes {
                    DispatchQueue.main.async {
                        failures.append("\(name)：\(imageHostTooBigText(size))")
                        step(index + 1)
                    }
                    return
                }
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
        notify("Markdown 链接已复制", markdown,
               kind: .imageHost, id: "image-host-copy")
    }

    @objc func uploadFilesToMount(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let mountId = menuStr(info["mountId"])
        let name = menuStr(info["name"])
        if menuBool(info["authExpired"]) {
            notify("「\(name)」的授权已过期",
                   "重新授权后再上传，点菜单顶部状态区可直达", sound: true,
                   kind: .auth, id: "auth-\(mountId)")
            return
        }
        guard !uploadFilesInFlight.contains(mountId) else {
            notify("正在加入「\(name)」的上传队列", "上一批还没处理完，稍等一下",
                   kind: .upload, id: "upload-\(mountId)")
            return
        }
        uploadFilesInFlight.insert(mountId)
        let panel = NSOpenPanel()
        panel.canChooseFiles = true
        panel.canChooseDirectories = true // UploadFiles walks folders recursively
        panel.allowsMultipleSelection = true
        panel.prompt = "上传"
        panel.message = "选择要上传到「\(name)」根目录的文件（可多选）"
        NSApp.activate(ignoringOtherApps: true)
        panel.begin { [weak self] response in
            guard let self = self else { return }
            guard response == .OK, !panel.urls.isEmpty else {
                self.uploadFilesInFlight.remove(mountId)
                return
            }
            let paths = panel.urls.map { $0.path }
            // Immediate feedback: walking a big folder tree
            // can take a while before the result lands.
            self.notify("正在加入「\(name)」的上传队列…",
                        "正在检查选中的文件，好了会通知你",
                        kind: .upload, id: "upload-\(mountId)")
            self.core.rpc("DesktopService.UploadFiles",
                          args: [mountId, "", paths], timeout: 180) { [weak self] result, error in
                guard let self = self else { return }
                self.uploadFilesInFlight.remove(mountId)
                if let error = error {
                    self.notify("没能加入「\(name)」的上传队列",
                                menuHumanError(error, fallback: "打开主窗口看看原因后重试"),
                                sound: true,
                                kind: .upload, id: "upload-\(mountId)")
                    return
                }
                let dict = result as? [String: Any] ?? [:]
                let queued = (dict["transfers"] as? [Any])?.count ?? 0
                let skipped = menuDicts(dict["skipped"])
                let excluded = menuInt(dict["excluded"])
                // Skipped rows carry full local paths from
                // the core; notifications show the file
                // name only — a home-directory path is
                // nobody's business in a banner, and the
                // reason already says what happened.
                func skippedLine(_ row: [String: Any]) -> String {
                    let base = (menuStr(row["path"]) as NSString).lastPathComponent
                    let reason = menuStr(row["reason"])
                    return reason.isEmpty ? base : "\(base)：\(reason)"
                }
                // Excluded = the default exclude rules
                // (.DS_Store / *.log / *.tmp / .git/ …):
                // name the rules, not just "系统文件" — a
                // user's own .log/.tmp being refused needs
                // its reason, especially when nothing at
                // all queued.
                let excludedLine = "有 \(excluded) 个文件被默认排除规则挡下没传"
                    + "（.DS_Store、*.log、*.tmp、.git/ 等临时/系统文件）"
                if queued == 0 {
                    var lines: [String] = []
                    if excluded > 0 { lines.append(excludedLine) }
                    if let first = skipped.first {
                        lines.append(skippedLine(first))
                        if skipped.count > 1 {
                            lines.append("等 \(skipped.count) 个文件被跳过")
                        }
                    }
                    if lines.isEmpty { lines.append("选中的文件没有加入队列") }
                    self.notify("没有文件加入「\(name)」的上传队列",
                                lines.joined(separator: "\n"), sound: true,
                                kind: .upload, id: "upload-\(mountId)")
                    return
                }
                var body = "\(queued) 个文件将传到根目录，进度在主窗口右下角看"
                if !skipped.isEmpty {
                    body += "\n有 \(skipped.count) 个文件被跳过"
                    if let first = skipped.first {
                        body += "（如 \(skippedLine(first))）"
                    }
                }
                if excluded > 0 { body += "\n" + excludedLine }
                self.notify("已加入「\(name)」上传队列", body, sound: true,
                            kind: .upload, id: "upload-\(mountId)")
            }
        }
    }

    @objc func revealMountInFinder(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let mountId = menuStr(info["mountId"])
        let name = menuStr(info["name"])
        if menuBool(info["authExpired"]) {
            notify("「\(name)」的授权已过期",
                   "点菜单顶部状态区重新授权后，再在 Finder 中打开", sound: true,
                   kind: .auth, id: "auth-\(mountId)")
            return
        }
        // Only a drive actually mounted (on / on_readonly)
        // goes to the reveal RPC. Every other state explains
        // itself here instead: the RPC's fallback opens the
        // CloudStorage parent folder, which for a
        // not-yet-enabled drive silently showed a folder of
        // other drives with no word about this one.
        switch menuStr(info["fpState"]) {
        case "on", "on_readonly":
            break
        case "system_disabled":
            notify("「\(name)」还没在 Finder 中启用",
                   "在 Finder 边栏「位置」里点这个网盘，按提示点「启用」后就能打开；已打开挂载管理页",
                   sound: true, kind: .finder, id: "finder-\(mountId)")
            sendMenuRoute("settings-mount")
            return
        case "loading":
            notify("「\(name)」还在加载",
                   "网盘加载完后就能在 Finder 中打开，稍等几秒再试",
                   kind: .finder, id: "finder-\(mountId)")
            return
        case "enabling":
            notify("「\(name)」正在开启挂载",
                   "开启完成后就能在 Finder 中打开，稍等一下再试",
                   kind: .finder, id: "finder-\(mountId)")
            return
        case "daemon_offline":
            notify("「\(name)」的挂载后台没运行",
                   "打开 ZyDrive 主窗口看看挂载状态；已打开挂载管理页",
                   sound: true, kind: .finder, id: "finder-\(mountId)")
            sendMenuRoute("settings-mount")
            return
        case "error":
            notify("「\(name)」挂载异常",
                   "在挂载管理页看失败原因，重新开启挂载后再试；已打开挂载管理页",
                   sound: true, kind: .finder, id: "finder-\(mountId)")
            sendMenuRoute("settings-mount")
            return
        case "off":
            notify("「\(name)」还没开启挂载",
                   "在挂载管理页开启后，就能在 Finder 中打开；已打开挂载管理页",
                   kind: .finder, id: "finder-\(mountId)")
            sendMenuRoute("settings-mount")
            return
        default:
            notify("「\(name)」挂载状态未知",
                   "系统没确认挂载状态，打开挂载管理页看看；已打开挂载管理页",
                   sound: true, kind: .finder, id: "finder-\(mountId)")
            sendMenuRoute("settings-mount")
            return
        }
        guard !revealInFlight.contains(mountId) else { return }
        revealInFlight.insert(mountId)
        core.rpc("DesktopService.RevealFPDomainInFinder",
                 args: [mountId], timeout: 30) { [weak self] _, error in
            self?.revealInFlight.remove(mountId)
            if let error = error {
                self?.notify("没能在 Finder 中打开「\(name)」",
                             menuHumanError(error, fallback: "打开挂载管理页看看挂载状态"),
                             sound: true,
                             kind: .finder, id: "finder-\(mountId)")
            }
        }
    }

    @objc func runJobFromMenu(_ sender: NSMenuItem) {
        let info = sender.representedObject as? [String: Any] ?? [:]
        let name = menuStr(info["name"])
        let jobId = menuStr(info["jobId"])
        // Immediate feedback + anti-double-click: starting
        // an Agent job can take seconds, and silence until
        // the result invited repeat clicks.
        guard !runJobInFlight.contains(jobId) else {
            notify("「\(name)」正在启动", "上一点击还在处理，稍等一下",
                   kind: .sync, id: "sync-job-\(jobId)")
            return
        }
        runJobInFlight.insert(jobId)
        notify("正在启动「\(name)」…", "好了会通知你，进度在菜单「同步任务」里看",
               kind: .sync, id: "sync-job-\(jobId)")
        core.api("POST", "/api/menu-action",
                 body: ["action": "run-job", "jobId": jobId],
                 timeout: 30) { [weak self] out in
            guard let self = self else { return }
            self.runJobInFlight.remove(jobId)
            if let out = out, menuBool(out["ok"]) {
                self.notify("已开始运行「\(name)」", "进度在菜单「同步任务」里看",
                            kind: .sync, id: "sync-job-\(jobId)")
            } else {
                let raw = menuStr(out?["error"])
                shellLog("menu-action run-job failed: \(raw.isEmpty ? "core unreachable" : raw)")
                self.notify("没能开始运行「\(name)」",
                            menuHumanError(raw, fallback: out == nil
                                ? "没能确认是否已启动（可能只是慢），打开同步任务页看看"
                                : "打开主窗口同步任务页看看原因"),
                            sound: true,
                            kind: .sync, id: "sync-job-\(jobId)")
            }
        }
    }

    @objc func pauseAllJobs() {
        guard !pauseAllInFlight else {
            notify("正在暂停全部任务", "上一点击还在处理，好了会通知你",
                   kind: .sync, id: "sync-pause-all")
            return
        }
        pauseAllInFlight = true
        notify("正在暂停全部任务…", "好了会通知你",
               kind: .sync, id: "sync-pause-all")
        // The core pauses in parallel, bounded by one
        // Agent round-trip; 30s is headroom, and a timeout
        // here means unconfirmed — not "core dead", since
        // the core may still finish pausing after we give
        // up waiting.
        core.api("POST", "/api/menu-action",
                 body: ["action": "pause-all"], timeout: 30) { [weak self] out in
            guard let self = self else { return }
            self.pauseAllInFlight = false
            guard let out = out else {
                shellLog("menu-action pause-all failed: core unreachable or timed out")
                self.notify("没能确认是否已暂停",
                            "等太久没等到结果，任务可能已经暂停了。打开同步任务页确认一下",
                            sound: true,
                            kind: .sync, id: "sync-pause-all")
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
                                "在主窗口同步任务页恢复",
                                kind: .sync, id: "sync-pause-all")
                } else {
                    self.notify("没有新暂停的同步任务",
                                "可能已经暂停或没有任务在运行，在主窗口同步任务页确认",
                                kind: .sync, id: "sync-pause-all")
                }
            } else if unknown > 0 {
                let title = paused > 0
                    ? "已暂停 \(paused) 个，另有 \(unknown) 个状态未知"
                    : "有 \(unknown) 个任务状态未知，没能确认暂停"
                self.notify(title,
                            menuHumanError(raw, fallback:
                                "连不上 Agent 的任务没能确认是否暂停，打开同步任务页看看"),
                            sound: true,
                            kind: .sync, id: "sync-pause-all")
            } else if paused > 0 {
                self.notify("已暂停 \(paused) 个，但有任务没暂停成功",
                            menuHumanError(raw, fallback:
                                "打开主窗口同步任务页看看哪些还在运行"),
                            sound: true,
                            kind: .sync, id: "sync-pause-all")
            } else {
                self.notify("没能暂停同步任务",
                            menuHumanError(raw, fallback:
                                "打开主窗口同步任务页看看原因"),
                            sound: true,
                            kind: .sync, id: "sync-pause-all")
            }
        }
    }

    @objc func checkUpdateFromMenu() {
        guard !updateCheckInFlight else {
            notify("正在检查更新", "上一点击还在处理，好了会通知你",
                   kind: .update, id: "update-check")
            return
        }
        updateCheckInFlight = true
        notify("正在检查更新…", "好了会通知你",
               kind: .update, id: "update-check")
        core.rpc("DesktopService.CheckDesktopUpdate", args: [],
                 timeout: 30) { [weak self] result, error in
            guard let self = self else { return }
            self.updateCheckInFlight = false
            if let error = error {
                self.notify("检查更新没成功",
                            menuHumanError(error, fallback: "没能连上 GitHub，稍后再试"),
                            sound: true,
                            kind: .update, id: "update-check")
                return
            }
            let dict = result as? [String: Any] ?? [:]
            func versioned(_ v: String) -> String {
                v.isEmpty || v.hasPrefix("v") ? v : "v\(v)"
            }
            let current = versioned(menuStr(dict["currentVersion"]))
            let latest = versioned(menuStr(dict["latestVersion"]))
            if menuBool(dict["hasUpdate"]) {
                self.notify(latest.isEmpty ? "有新版本可用" : "有新版本 \(latest)",
                            current.isEmpty ? "已打开设置页，可在那里下载并更新"
                                : "当前 \(current)，已打开设置页，可在那里下载并更新",
                            sound: true,
                            kind: .update, id: "update-check")
                self.sendMenuRoute("settings-about")
            } else if menuBool(dict["available"]) {
                self.notify("已是最新版本",
                            current.isEmpty ? "没有发现新版本"
                                : "当前 \(current) 就是最新",
                            kind: .update, id: "update-check")
            } else {
                let message = menuStr(dict["message"])
                self.notify("检查更新没成功",
                            message.isEmpty ? "没能从 GitHub 查到更新信息，稍后再试" : message,
                            sound: true,
                            kind: .update, id: "update-check")
            }
        }
    }

    // MARK: Quit flow
    //
    // Cmd+Q / tray quit -> ask the page first (exit dialog
    // via zydrive:exit-request; decision returns as
    // shell:exit-decision through the bridge). The page
    // acks on receipt (exit-request-ack) and again when
    // its dialog opens (exit-dialog-open); either cancels
    // the native fallback, which exists only for a page
    // that never responds at all. The old unconditional
    // 5s timer fired while the frontend dialog was open
    // whenever the user thought for >5s, stacking a
    // second native confirm on top of the first.
    //
    // Shell-side uploads the core cannot count yet: 图床
    // clipboard/pick uploads are in flight from encode /
    // panel / between-batch gaps where the backend
    // imageHostUploads counter is still (or again) zero,
    // and menu file uploads sit in uploadFilesInFlight
    // while the panel is up / the queueing RPC runs. The
    // exit judgement must include these or quitting in
    // those gaps interrupts with no warning at all.
    var shellUploadInFlight: Bool {
        imageHostUploadInFlight || !uploadFilesInFlight.isEmpty
    }

    // Ask (or re-ask) the page to decide/refresh the exit
    // dialog. The payload carries the shell-side in-flight
    // state above so the page can merge it into its
    // summary; a repeat quit while the dialog is open is
    // the refresh signal (the dialog must not stay a
    // static snapshot). Old frontends ignore the payload.
    func sendExitRequest() {
        let shellInFlight: [String: Any] = [
            "imageHostUpload": imageHostUploadInFlight,
            "fileUploadBatches": uploadFilesInFlight.count,
        ]
        core.api("POST", "/api/shell-event",
                 body: ["name": "zydrive:exit-request",
                        "payload": ["shellInFlight": shellInFlight]]) { _ in }
    }

    @objc func quit() {
        if quitting { return }
        showWindow()
        if quitNativeAlertShown || quitFallbackFetchInFlight {
            // The native confirm (or its exit-state fetch)
            // is already up: a repeat quit must not stack
            // a second native alert on top of it.
            shellLog("quit already in native fallback; ignoring repeat")
            return
        }
        guard core.isRunning, core.addr != nil else {
            if shellUploadInFlight {
                // Core is gone but a shell upload is mid-
                // encode/panel: still warn before killing
                // it (the fallback's state fetch will fail
                // and say the state is unconfirmed).
                quitWaitingDecision = true
                shellLog("quit with core down but shell upload in flight; native fallback")
                nativeQuitFallback()
                return
            }
            quitting = true
            core.stop()
            NSApp.terminate(nil)
            return
        }
        if quitWaitingDecision {
            // A quit is already being decided. Dialog open:
            // bring it forward and re-ask so the page
            // refreshes its summary in place, never stack
            // another confirm. Acked but no dialog and no
            // decision (summary read hung): re-ask first,
            // and only if another 5s passes with still no
            // dialog/decision does the native fallback act
            // as the escape hatch — popping it immediately
            // stacked it over a dialog that was merely slow
            // to open. Not even acked: re-ask below.
            if quitDialogShown {
                shellLog("quit already waiting on open dialog; asking page to refresh summary")
                sendExitRequest()
                return
            }
            if quitPageAcked {
                shellLog("repeat quit while page decision pending; re-asking page")
                sendExitRequest()
                if !quitEscapeArmed {
                    quitEscapeArmed = true
                    quitEscapeGen += 1
                    let gen = quitEscapeGen
                    DispatchQueue.main.asyncAfter(deadline: .now() + 5) { [weak self] in
                        guard let self = self, gen == self.quitEscapeGen else { return }
                        self.quitEscapeArmed = false
                        guard self.quitWaitingDecision, !self.quitting,
                              !self.quitDialogShown, !self.quitNativeAlertShown,
                              !self.quitFallbackFetchInFlight else { return }
                        shellLog("page still no dialog 5s after repeat quit; native fallback")
                        self.nativeQuitFallback()
                    }
                }
                return
            }
        }
        quitWaitingDecision = true
        quitPageAcked = false
        quitDialogShown = false
        quitEscapeArmed = false
        quitEscapeGen += 1
        quitFallbackGen += 1
        if shellUploadInFlight {
            // The page summary cannot see the shell-side
            // upload gaps, so it would decide "nothing
            // running" and quit unwarned. The native
            // fallback lists backend + shell state instead.
            shellLog("quit with shell upload in flight; native fallback")
            nativeQuitFallback()
            return
        }
        let gen = quitFallbackGen
        shellLog("quit requested; asking page (exit-request)")
        sendExitRequest()
        DispatchQueue.main.asyncAfter(deadline: .now() + 5) { [weak self] in
            guard let self = self, gen == self.quitFallbackGen,
                  self.quitWaitingDecision, !self.quitting,
                  !self.quitPageAcked, !self.quitDialogShown else { return }
            shellLog("no page ack in 5s; native fallback")
            self.nativeQuitFallback()
        }
    }

    // Page received exit-request (summary read / dialog
    // opening): the page is alive and deciding, so the
    // native fallback stands down however long the user
    // takes.
    func exitRequestAcked(dialogOpen: Bool) {
        guard quitWaitingDecision else { return }
        quitPageAcked = true
        if dialogOpen {
            quitDialogShown = true
            quitEscapeArmed = false
            quitEscapeGen += 1
        }
        quitFallbackGen += 1 // invalidate the scheduled fallback
        shellLog("exit-request acked dialogOpen=\(dialogOpen); native fallback cancelled")
        if quitNativeAlertShown {
            // The page took over while the native alert was
            // modal (its dialog is opening / decision is
            // coming): dismiss the native alert instead of
            // stacking the two confirms. runModal returns
            // aborted and its handler leaves the handshake
            // state to the page.
            shellLog("page took over during native alert; dismissing it")
            NSApp.abortModal()
        }
    }

    func exitDecision(quit: Bool) {
        quitWaitingDecision = false
        quitPageAcked = false
        quitDialogShown = false
        quitEscapeArmed = false
        quitEscapeGen += 1
        quitFallbackGen += 1
        if quitNativeAlertShown {
            // Decision supersedes the native alert still on
            // screen; dismiss it (its handler sees the
            // cleared handshake and does not act again).
            NSApp.abortModal()
        }
        shellLog("exit decision quit=\(quit)")
        if quit {
            quitting = true
            // Hide immediately on decision, before core exit
            // completes: user sees the app auto-exit (update
            // installer then swaps and relaunches), not a
            // frozen/refreshing page.
            window.orderOut(nil)
            shellLog("exit decision: window hidden, waiting core exit")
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
        // Re-check at alert time: the frontend dialog may
        // have opened while exit-state was in flight, and
        // stacking the native alert over it is the bug
        // this whole handshake exists to prevent.
        if quitDialogShown {
            shellLog("native fallback skipped: frontend dialog is open")
            return
        }
        if quitNativeAlertShown || quitFallbackFetchInFlight {
            shellLog("native fallback skipped: already in progress")
            return
        }
        // Keep quitWaitingDecision true during the fetch:
        // clearing it here made exitRequestAcked drop a
        // late ack/dialog-open arriving mid-fetch, so the
        // completion check below never saw the page take
        // over and the native alert stacked over the
        // frontend dialog. The acked-at-entry snapshot
        // distinguishes the escape hatch (page acked long
        // ago, still no dialog — alert may proceed) from
        // a fresh takeover during the fetch (stand down).
        quitWaitingDecision = true
        quitFallbackFetchInFlight = true
        let ackedAtEntry = quitPageAcked
        quitFallbackGen += 1
        core.api("GET", "/api/exit-state", timeout: 5) { [weak self] state in
            guard let self = self else { return }
            self.quitFallbackFetchInFlight = false
            guard !self.quitting else { return }
            if self.quitDialogShown || (self.quitPageAcked && !ackedAtEntry) {
                // Page took over during the fetch; its
                // dialog/decision drives the quit from here.
                self.quitWaitingDecision = true
                shellLog("native fallback aborted: page took over during exit-state fetch")
                return
            }
            guard self.quitWaitingDecision else {
                // A decision already landed during the fetch.
                shellLog("native fallback aborted: decision already made")
                return
            }
            // A failed/unreadable exit-state (nil, or an
            // error body without the count fields) is NOT
            // "all zero": never force-quit unwarned on it.
            // The alert below says the state could not be
            // confirmed and lets the user choose.
            let countKeys = ["runningSyncJobs", "activeTransfers",
                             "externalPlaybacks", "systemOpenDownloads",
                             "imageHostUploads"]
            let stateKnown = state != nil
                && countKeys.allSatisfy { (state?[$0] as? NSNumber) != nil }
            func count(_ key: String) -> Int {
                (state?[key] as? NSNumber)?.intValue ?? 0
            }
            let jobs = count("runningSyncJobs")
            let transfers = count("activeTransfers")
            let playbacks = count("externalPlaybacks")
            let downloads = count("systemOpenDownloads")
            let imageUploads = count("imageHostUploads")
            let shellImageUpload = self.imageHostUploadInFlight
            let shellFileBatches = self.uploadFilesInFlight.count
            if stateKnown
                && jobs + transfers + playbacks + downloads + imageUploads == 0
                && !shellImageUpload && shellFileBatches == 0 {
                self.forceQuit()
                return
            }
            var lines: [String] = []
            if !stateKnown {
                lines.append("没能确认现在有没有同步任务或传输在跑（核心没回应退出状态查询），直接退出可能会中断正在进行的工作。")
                shellLog("exit-state unreadable; warning instead of force quit")
            }
            if jobs > 0 { lines.append("有 \(jobs) 个同步任务正在运行，退出会中断（下次打开可续跑）。") }
            if transfers > 0 { lines.append("有 \(transfers) 个传输正在进行，退出会中断（已传部分保留）。") }
            if playbacks > 0 { lines.append("有 \(playbacks) 个外部播放器正在播放，退出后播放会中断。") }
            if downloads > 0 { lines.append("有 \(downloads) 个文件正在下载打开，退出会中断。") }
            if imageUploads > 0 { lines.append("有 \(imageUploads) 张图片正在上传到图床，退出会中断。") }
            if shellImageUpload && imageUploads == 0 {
                // Encode / panel / between-batch gap: the
                // core counter is zero but the shell upload
                // is still in flight.
                lines.append("有图片正在准备上传到图床（还没开始传或批次间隙），退出会中断，拿不到链接。")
            }
            if shellFileBatches > 0 {
                lines.append("有 \(shellFileBatches) 批文件正在准备加入上传队列，退出会中断。")
            }
            let alert = NSAlert()
            alert.messageText = stateKnown
                ? "确定要退出 ZyDrive？" : "没能确认任务状态，确定要退出？"
            alert.informativeText = lines.joined(separator: "\n")
            alert.addButton(withTitle: "留在应用里")
            alert.addButton(withTitle: "直接退出")
            self.quitNativeAlertShown = true
            let response = alert.runModal()
            self.quitNativeAlertShown = false
            if response == .alertSecondButtonReturn,
               self.quitWaitingDecision, !self.quitDialogShown {
                self.forceQuit()
            } else if response == .alertFirstButtonReturn,
                      self.quitWaitingDecision, !self.quitDialogShown {
                self.quitWaitingDecision = false
                self.quitPageAcked = false
                self.quitEscapeArmed = false
                self.quitEscapeGen += 1
                shellLog("quit cancelled in native fallback")
            } else {
                // Aborted by a page takeover / decision
                // while modal: that path owns the handshake
                // state now, do not clear or re-decide it.
                shellLog("native fallback alert superseded response=\(response.rawValue)")
            }
        }
    }

    func forceQuit() {
        quitting = true
        quitWaitingDecision = false
        quitPageAcked = false
        quitDialogShown = false
        quitEscapeArmed = false
        quitEscapeGen += 1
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

    // v0.73.67: fullscreen has no traffic lights, so the
    // frontend drops the 84pt brand-row reserve (and the top
    // toolbar keeps its full 38pt row either way). Initial
    // state rides the bridge script (__zyShell.fullscreen)
    // for a page reload while already fullscreen.
    func windowDidEnterFullScreen(_ notification: Notification) {
        postFullScreenState(true)
    }

    func windowDidExitFullScreen(_ notification: Notification) {
        postFullScreenState(false)
    }

    func postFullScreenState(_ fullScreen: Bool) {
        webView?.evaluateJavaScript(
            "window.__zyDispatch && window.__zyDispatch('zydrive:fullscreen', {fullscreen: \(fullScreen ? "true" : "false")})")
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
        shellLog("shell terminating quitting=\(quitting)")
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
        // The handler is reachable from every frame, but only
        // the core-origin main frame may drive the shell
        // (close, clipboard write, shell events, ...). A
        // preview iframe or any foreign frame posting here is
        // ignored, not acted on.
        guard message.frameInfo.isMainFrame,
              let frameURL = message.frameInfo.request.url,
              isCoreOrigin(frameURL) else {
            shellLog("ignored shell message from non-core frame")
            return
        }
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
        case "exit-request-ack":
            exitRequestAcked(dialogOpen: false)
        case "exit-dialog-open":
            exitRequestAcked(dialogOpen: true)
        case "page-ready":
            // Menu-action listener registered: queued
            // routes can go out now.
            pageReadyForRoutes = true
            flushPendingMenuRoutes()
        default: shellLog("unknown shell action \(action)")
        }
    }

    // Main-frame navigation stays on the core origin. Any
    // other main-frame target (a plain external link, a
    // redirect off the core, location= from page content)
    // opens in the system browser and the WebView navigation
    // is cancelled, so a foreign page never lands in the
    // window that carries the bridge script and the shell
    // message handler. Subframes (the PDF preview iframe)
    // and subresources are not gated here: the bridge script
    // is main-frame only and origin-gated in-page, and the
    // shell message handler checks frame + origin itself.
    func webView(_ webView: WKWebView,
                 decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let targetFrame = navigationAction.targetFrame else {
            // target=_blank / window.open: createWebViewWith
            // below routes http(s) to the system browser.
            decisionHandler(.allow)
            return
        }
        guard targetFrame.isMainFrame else {
            decisionHandler(.allow)
            return
        }
        guard let url = navigationAction.request.url else {
            decisionHandler(.allow)
            return
        }
        if isCoreOrigin(url) || url.absoluteString == "about:blank" {
            decisionHandler(.allow)
            return
        }
        let scheme = url.scheme?.lowercased() ?? ""
        // Blob/data downloads (the sync-log export clicks an
        // a[download] blob URL) keep their pre-existing path;
        // a download never replaces the page.
        if navigationAction.shouldPerformDownload
            && (scheme == "blob" || scheme == "data") {
            decisionHandler(.allow)
            return
        }
        switch scheme {
        case "http", "https":
            if isLoopbackHost(url.host) {
                // Loopback but not the core origin: a stale
                // core port during a restart gap, or another
                // local service. Neither belongs in this
                // window, and opening it in the browser would
                // just show a dead or foreign local page.
                shellLog("blocked main-frame navigation to non-core loopback port \(url.port ?? -1)")
                decisionHandler(.cancel)
                return
            }
            // Host only in the log: an external URL may carry
            // query secrets (OAuth codes) that must not land
            // in the shell log.
            shellLog("external main-frame navigation -> system browser host=\(url.host ?? "-")")
            NSWorkspace.shared.open(url)
            decisionHandler(.cancel)
        case "mailto", "tel", "sms":
            shellLog("external main-frame navigation -> system handler scheme=\(scheme)")
            NSWorkspace.shared.open(url)
            decisionHandler(.cancel)
        default:
            // Custom schemes from page content are not handed
            // to LaunchServices; zydrive-preview: is a
            // subresource scheme, never a main-frame target.
            shellLog("blocked main-frame navigation scheme=\(scheme)")
            decisionHandler(.cancel)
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

    // A new navigation (reload, core restart) takes the
    // old page's listener away: routes clicked from here
    // queue until the new page reports page-ready.
    // Without this reset pageLoaded stayed true through
    // reloads and routes broadcast into the gap vanished.
    func webView(_ webView: WKWebView,
                 didStartProvisionalNavigation navigation: WKNavigation!) {
        pageLoaded = false
        pageReadyForRoutes = false
    }

    func webView(_ webView: WKWebView,
                 didFailProvisionalNavigation navigation: WKNavigation!,
                 withError error: Error) {
        pageLoaded = false
        pageReadyForRoutes = false
        shellLog("provisional navigation failed: \(error)")
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        pageLoaded = true
        // Queued routes normally flush on the page-ready
        // shell message (listener registered). Fallback
        // for a frontend that never sends it: deliver
        // after a beat anyway — the core queues
        // menu-actions with no SSE subscriber, so even a
        // still-connecting page receives them.
        if !pendingMenuRoutes.isEmpty && !pageReadyForRoutes {
            DispatchQueue.main.asyncAfter(deadline: .now() + 2) { [weak self] in
                guard let self = self, self.pageLoaded,
                      !self.pendingMenuRoutes.isEmpty else { return }
                if !self.pageReadyForRoutes {
                    shellLog("no page-ready in 2s; delivering queued menu routes anyway")
                    self.pageReadyForRoutes = true
                }
                self.flushPendingMenuRoutes()
            }
        }
        coldStartMark("page-loaded")
        shellLog("page loaded: \(webView.url?.absoluteString ?? "?") title=\(webView.title ?? "")")
        let probe = """
          const out = {hasBridge: typeof globalThis.zyBridge !== 'undefined',
                       shell: window.__zyShell || null};
          for (const m of ['DesktopService.ListMounts','DesktopService.AgentStatus','DesktopService.ListSyncJobs','DesktopService.GetVersions']) {
            try { const r = await globalThis.zyBridge.callWith(m, []);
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
