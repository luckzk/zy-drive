//
//  Bridge.swift
//  libzydrivefp.dylib：domain 管理的进程内桥。
//
//  2026-12-17 编译机实测结论：NSFileProviderManager 的
//  add/remove/getDomains 必须由含扩展的宿主 App 主进程调用；
//  裸命令行小助手、Contents/Helpers 里的独立 .app（即使 bundle
//  id 与宿主相同）都报「找不到有效文件提供者」。因此 domain
//  管理改走本 dylib，由桌面 Go 进程 dlopen 后在进程内调用
//  （purego），小助手保留作诊断工具。
//
//  C 接口：zydrive_fp_domain(cmd, domainId, displayName, out, outLen)
//  cmd 为 register/remove/rename/list/signal；结果 JSON 一行
//  {"ok":bool,"error":"..."} 写入 out，返回 0 成功 / 1 失败。
//

import FileProvider
import Foundation

private func waitBridge(_ body: (@escaping (Error?) -> Void) -> Void) -> Error? {
    let semaphore = DispatchSemaphore(value: 0)
    var result: Error?
    body { error in
        result = error
        semaphore.signal()
    }
    if semaphore.wait(timeout: .now() + 25) == .timedOut {
        return NSError(domain: "com.luckzk.zy-drive.fpbridge", code: 1,
                       userInfo: [NSLocalizedDescriptionKey:
                                    "系统未在 25 秒内响应 domain 操作"])
    }
    return result
}

private func bridgeDomain(_ id: String, _ name: String) -> NSFileProviderDomain {
    NSFileProviderDomain(
        identifier: NSFileProviderDomainIdentifier(id),
        displayName: name)
}

private var bridgeDomains: [[String: Any]] = []

private func runBridge(cmd: String, domainId: String,
                       displayName: String) -> (Bool, String) {
    switch cmd {
    case "register", "rename":
        let domain = bridgeDomain(domainId, displayName)
        if let error = waitBridge({ done in
            NSFileProviderManager.add(domain, completionHandler: done)
        }) {
            return (false, "注册 domain 失败：\(error.localizedDescription)")
        }
        return (true, "")
    case "remove":
        let domain = bridgeDomain(domainId, "")
        if let error = waitBridge({ done in
            NSFileProviderManager.remove(
                domain, mode: .preserveDownloadedUserData
            ) { _, error in done(error) }
        }) {
            return (false, "注销 domain 失败：\(error.localizedDescription)")
        }
        return (true, "")
    case "list":
        let semaphore = DispatchSemaphore(value: 0)
        var listError: Error?
        NSFileProviderManager.getDomainsWithCompletionHandler { domains, error in
            // 真实系统状态回给 Go：userEnabled=false 表示用户
            // 还没在系统里启用，设置页不能假报「已开启」
            // （2026-12-17 编译机实测假阳性）。
            bridgeDomains = domains.map { d in
                [
                    "id": d.identifier.rawValue,
                    "displayName": d.displayName,
                    "userEnabled": d.userEnabled,
                    "disconnected": d.isDisconnected,
                ]
            }
            listError = error
            semaphore.signal()
        }
        if semaphore.wait(timeout: .now() + 25) == .timedOut {
            return (false, "系统未在 25 秒内响应 domain 列举")
        }
        if let listError {
            return (false, "列举 domain 失败：\(listError.localizedDescription)")
        }
        return (true, "")
    case "signal":
        let domain = bridgeDomain(domainId, "")
        guard let manager = NSFileProviderManager(for: domain) else {
            return (false, "找不到该 domain 的管理器，挂载可能还没开启")
        }
        if let error = waitBridge({ done in
            manager.signalEnumerator(for: .workingSet, completionHandler: done)
        }) {
            return (false, "通知系统刷新失败：\(error.localizedDescription)")
        }
        _ = waitBridge({ done in
            manager.signalEnumerator(for: .rootContainer, completionHandler: done)
        })
        return (true, "")
    default:
        return (false, "未知命令：\(cmd)")
    }
}

@_cdecl("zydrive_fp_domain")
public func zydrive_fp_domain(
    _ cmd: UnsafePointer<CChar>?,
    _ domainId: UnsafePointer<CChar>?,
    _ displayName: UnsafePointer<CChar>?,
    _ out: UnsafeMutablePointer<CChar>?,
    _ outLen: Int32
) -> Int32 {
    let cmdStr = cmd.map { String(cString: $0) } ?? ""
    let idStr = domainId.map { String(cString: $0) } ?? ""
    let nameStr = displayName.map { String(cString: $0) } ?? ""
    let (ok, error) = runBridge(cmd: cmdStr, domainId: idStr,
                                displayName: nameStr)
    var object: [String: Any] = ["ok": ok]
    if !error.isEmpty { object["error"] = error }
    if cmdStr == "list" { object["domains"] = bridgeDomains }
    let json = (try? JSONSerialization.data(withJSONObject: object))
        .flatMap { String(data: $0, encoding: .utf8) }
        ?? "{\"ok\":false,\"error\":\"output encoding failed\"}"
    if let out, outLen > 0 {
        let bytes = Array(json.utf8)
        let count = min(bytes.count, Int(outLen) - 1)
        for i in 0..<count {
            out[i] = CChar(bitPattern: bytes[i])
        }
        out[count] = 0
    }
    return ok ? 0 : 1
}
