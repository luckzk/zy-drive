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
import FileProvider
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
    func api(_ method: String, _ path: String, body: [String: Any]? = nil,
             completion: @escaping ([String: Any]?) -> Void) {
        guard let addr = addr, let url = URL(string: "http://\(addr)\(path)") else {
            completion(nil); return
        }
        var req = URLRequest(url: url)
        req.httpMethod = method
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


// MARK: - App

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate,
                         WKScriptMessageHandler, WKNavigationDelegate, WKUIDelegate {
    let core = CoreProcess()
    var window: NSWindow!
    var webView: ShellWebView!
    var statusItem: NSStatusItem!
    let previewHandler = PreviewSchemeHandler()
    var quitting = false
    var quitWaitingDecision = false
    var coreRestarts = 0
    var coreReadyOnce = false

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
            self.webView.load(URLRequest(url: url))
            self.coreReadyOnce = true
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
                button.image = img
                shellLog("tray icon loaded: \(url.path)")
            } else {
                shellLog("tray icon missing in bundle Resources, falling back to title")
                button.title = "Zy"
            }
            button.toolTip = "ZyDrive"
        }
        let menu = NSMenu()
        menu.addItem(withTitle: "显示主窗口", action: #selector(showWindow), keyEquivalent: "")
        menu.addItem(.separator())
        menu.addItem(withTitle: "退出", action: #selector(quit), keyEquivalent: "")
        statusItem.menu = menu
        shellLog("tray installed")
    }

    @objc func showWindow() {
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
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
