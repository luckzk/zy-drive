//
//  main.swift
//  ZyDriveFPHelper（小助手 target，命令行工具）
//
//  domain 注册/注销/改名/列举（架构 §4.4：Swift 小助手代调
//  NSFileProviderManager，不赌 Go 绑定）。Go 侧以子进程方式调用，
//  只看 stdout 的一行 JSON 与退出码：
//    成功 {"ok":true}（list 另带 domains 数组）退出码 0
//    失败 {"ok":false,"error":"<人话原因>"} 退出码 1
//
//  用法：
//    ZyDriveFPHelper register --domain-id <UUID> --display-name <名字>
//    ZyDriveFPHelper remove   --domain-id <UUID>
//    ZyDriveFPHelper rename   --domain-id <UUID> --display-name <新名字>
//    ZyDriveFPHelper list
//    ZyDriveFPHelper signal   --domain-id <UUID>
//
//  domain identifier 用 domainId 字符串原样（与描述符/fp_domains
//  里的 UUID 同一个，架构 §4.1）。
//
//  小助手不碰云逻辑、不读云凭证；回环 token 生成与描述符写入
//  由 Go daemon 做（计划 §6.3 时序），不在本工具职责内。
//
//  待 Mac 核实（M0，架构 §4.4/§8.3/§8.5）：
//  - addDomain/removeDomain/getDomains 的确切签名与 async 形态
//  - 调用方是否必须是含扩展的宿主 App 进程（若是，小助手须改为
//    App 内嵌 XPC/登录项形态，或由桌面进程代调）
//  - removeDomain 是否有 mode 参数（保留本地副本 vs 全删）；
//    关开关保留本地副本是已定口径（架构 §4.2 Q5），若新 API
//    有 preserve 类 mode 应改用它
//  - 改名：无专用 rename API 时同 identifier 重新 addDomain
//    是否更新 displayName 且不丢本地副本
//  - 小助手是否须沙箱、须放在 .app/Contents/Helpers/ 内
//

import FileProvider
import Foundation

// MARK: - 输出

func emit(ok: Bool, error: String? = nil,
          domains: [[String: String]]? = nil) -> Never {
    var object: [String: Any] = ["ok": ok]
    if let error { object["error"] = error }
    if let domains { object["domains"] = domains }
    if let data = try? JSONSerialization.data(withJSONObject: object),
       let line = String(data: data, encoding: .utf8) {
        print(line)
    } else {
        print("{\"ok\":false,\"error\":\"output encoding failed\"}")
        exit(1)
    }
    exit(ok ? 0 : 1)
}

func fail(_ message: String) -> Never {
    emit(ok: false, error: message)
}

// MARK: - 参数解析

struct Args {
    var command: String = ""
    var domainId: String?
    var displayName: String?
}

func parseArgs(_ argv: [String]) -> Args {
    var args = Args()
    var i = 0
    while i < argv.count {
        let arg = argv[i]
        switch arg {
        case "--domain-id":
            i += 1
            guard i < argv.count else { fail("--domain-id 缺少值") }
            args.domainId = argv[i]
        case "--display-name":
            i += 1
            guard i < argv.count else { fail("--display-name 缺少值") }
            args.displayName = argv[i]
        default:
            if arg.hasPrefix("--") {
                fail("未知参数：\(arg)")
            }
            if args.command.isEmpty {
                args.command = arg
            } else {
                fail("多余的位置参数：\(arg)")
            }
        }
        i += 1
    }
    return args
}

func requireDomainId(_ args: Args) -> String {
    guard let id = args.domainId, !id.isEmpty else {
        fail("缺少 --domain-id")
    }
    return id
}

func requireDisplayName(_ args: Args) -> String {
    guard let name = args.displayName, !name.isEmpty else {
        fail("缺少 --display-name")
    }
    return name
}

// MARK: - NSFileProviderManager 桥接（completion → 同步等待）

/// 等待异步回调，带超时：系统不回调时不能让 Go 侧子进程挂死
/// （开启状态机 enabling 超时 30s 转 error，计划 §6.1；
/// 这里 25s 先自报失败，留余量给 Go 侧收尾）。
func waitFor(_ body: (@escaping (Error?) -> Void) -> Void) -> Error? {
    let semaphore = DispatchSemaphore(value: 0)
    var result: Error?
    var timedOut = false
    body { error in
        result = error
        semaphore.signal()
    }
    if semaphore.wait(timeout: .now() + 25) == .timedOut {
        timedOut = true
    }
    if timedOut {
        return NSError(domain: "com.luckzk.zy-drive.fphelper", code: 1,
                       userInfo: [NSLocalizedDescriptionKey:
                                    "系统未在 25 秒内响应 domain 操作"])
    }
    return result
}

func makeDomain(id: String, displayName: String) -> NSFileProviderDomain {
    NSFileProviderDomain(
        identifier: NSFileProviderDomainIdentifier(id),
        displayName: displayName)
}

// MARK: - 子命令

func cmdRegister(_ args: Args) -> Never {
    let id = requireDomainId(args)
    let name = requireDisplayName(args)
    let domain = makeDomain(id: id, displayName: name)
    // Mac 核实（2026-12-17）：Swift 名为 add(_:completionHandler:)，
    // addDomain 是 Swift 3 前旧名（已 obsoleted）。
    if let error = waitFor({ done in
        NSFileProviderManager.add(domain, completionHandler: done)
    }) {
        fail("注册 domain 失败：\(error.localizedDescription)")
    }
    emit(ok: true)
}

func cmdRemove(_ args: Args) -> Never {
    let id = requireDomainId(args)
    // removeDomain 需要 domain 对象；displayName 在注销时不重要，
    // 传空串。待 Mac 核实：系统按 identifier 匹配还是要求
    // 与注册时完全一致的对象。
    let domain = makeDomain(id: id, displayName: "")
    // Mac 核实（2026-12-17）：remove 有 mode 版
    // （removeAll/preserveDirtyUserData/preserveDownloadedUserData）。
    // 口径（2026-12-24 用户定）：只保留未上传的本地修改
    // （preserveDirtyUserData），已下载的干净副本随注销清掉，
    // 否则每次关开关都留一个带时间戳的 preserved 文件夹累积。
    if let error = waitFor({ done in
        NSFileProviderManager.remove(
            domain, mode: .preserveDirtyUserData
        ) { _, error in done(error) }
    }) {
        fail("注销 domain 失败：\(error.localizedDescription)")
    }
    emit(ok: true)
}

func cmdRename(_ args: Args) -> Never {
    let id = requireDomainId(args)
    let name = requireDisplayName(args)
    // Mac 核实（2026-12-17，SDK 头文件）：无专用 rename API；
    // 同 identifier 重新 add 官方注明更新 displayName。
    // 本地副本是否保留待真机验（架构 §4.1/§4.4）。
    let domain = makeDomain(id: id, displayName: name)
    if let error = waitFor({ done in
        NSFileProviderManager.add(domain, completionHandler: done)
    }) {
        fail("改名 domain 失败：\(error.localizedDescription)")
    }
    emit(ok: true)
}

func cmdList() -> Never {
    let semaphore = DispatchSemaphore(value: 0)
    var domains: [NSFileProviderDomain] = []
    var listError: Error?
    // 待 Mac 核实：getDomainsWithCompletionHandler 签名，
    // 以及它返回的是本 App 的 domain 还是全部已注册 domain。
    NSFileProviderManager.getDomainsWithCompletionHandler { result, error in
        domains = result
        listError = error
        semaphore.signal()
    }
    if semaphore.wait(timeout: .now() + 25) == .timedOut {
        fail("系统未在 25 秒内响应 domain 列举")
    }
    if let listError {
        fail("列举 domain 失败：\(listError.localizedDescription)")
    }
    let rows = domains.map {
        ["domainId": $0.identifier.rawValue, "displayName": $0.displayName]
    }
    emit(ok: true, domains: rows)
}

func cmdSignal(_ args: Args) -> Never {
    let id = requireDomainId(args)
    // 通知系统重新枚举该 domain（变更日志有新条目时 daemon
    // debounce 后调用，计划 §5.3）。待 Mac 核实：
    // NSFileProviderManager(for:) 构造与 signalEnumerator
    // 签名；workingSet 与 rootContainer 两个锚点都敲一遍，
    // 目录级枚举靠 changes 增量推进。
    let domain = makeDomain(id: id, displayName: "")
    guard let manager = NSFileProviderManager(for: domain) else {
        fail("找不到该 domain 的管理器，挂载可能还没开启")
    }
    if let error = waitFor({ done in
        manager.signalEnumerator(for: .workingSet, completionHandler: done)
    }) {
        fail("通知系统刷新失败：\(error.localizedDescription)")
    }
    _ = waitFor({ done in
        manager.signalEnumerator(for: .rootContainer, completionHandler: done)
    })
    emit(ok: true)
}

// MARK: - 入口

let args = parseArgs(Array(CommandLine.arguments.dropFirst()))
switch args.command {
case "register":
    cmdRegister(args)
case "remove":
    cmdRemove(args)
case "rename":
    cmdRename(args)
case "list":
    cmdList()
case "signal":
    cmdSignal(args)
case "":
    fail("缺少子命令（register/remove/rename/list/signal）")
default:
    fail("未知子命令：\(args.command)（可用 register/remove/rename/list/signal）")
}
