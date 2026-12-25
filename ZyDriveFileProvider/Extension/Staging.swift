//
//  Staging.swift
//  ZyDriveFileProvider（扩展 target）
//
//  数据面暂存（架构 §2.3、计划 §4）：文件字节不穿过扩展进程。
//  - 上传：把系统给的本地文件硬链接进 stagingDir/staging/<domainId>/
//    <uuid>.part（同卷近零成本），硬链接失败回退复制；只把相对
//    路径 stagingRelPath 发给 daemon，daemon 直接读暂存文件上传。
//  - 下载：daemon 把文件写到 staging/<domainId>/<taskId>.done，
//    扩展校验路径后把 URL 交给系统物化，之后 ack 让 daemon 清理。
//
//  待 Mac 核实：沙箱扩展能否把 CloudStorage 内的文件硬链接到
//  App Group 容器（架构 §6.3、计划附录待核实 #2）；不能则恒走
//  复制，协议不变，linkMode 字段供 M0 统计哪条路通。
//

import Foundation
import os.log

public enum Staging {

    /// 一次上传入区的结果。
    public struct StagedUpload: Sendable {
        /// 相对 stagingDir 的路径：staging/<domainId>/<uuid>.part
        public let stagingRelPath: String
        public let linkMode: FPLinkMode
        public let size: Int64
        /// 本地文件修改时间（RFC3339 UTC），随 upload 发给 daemon。
        public let mtime: String
        /// 暂存文件绝对 URL（失败清理用）。
        public let fileURL: URL
    }

    /// Staging failure translation: only a real out-of-space
    /// error reports diskFull. Sandbox/TCC denial of the
    /// staging root used to surface as「本地磁盘空间不足」
    /// (non-retryable), sending diagnosis in the wrong
    /// direction for exactly the container-permission class
    /// of failure (2026-12-25 audit).
    static func stagingError(_ error: Error) -> FPError {
        let ns = error as NSError
        let underlying = ns.userInfo[NSUnderlyingErrorKey] as? NSError
        let outOfSpace = ns.code == NSFileWriteOutOfSpaceError
            || (ns.domain == NSPOSIXErrorDomain && ns.code == 28)
            || (underlying?.domain == NSPOSIXErrorDomain && underlying?.code == 28)
        if outOfSpace {
            return FPError(code: .diskFull,
                           message: "本地磁盘空间不足，无法暂存这个文件",
                           retryable: false)
        }
        os_log("fp staging failed: %{public}@",
               log: fpLog, type: .error, ns.localizedDescription)
        return FPError(code: .internal,
                       message: "暂存文件失败，请重试",
                       retryable: true)
    }

    /// 把本地文件放进暂存区。localURL 是系统在 createItem/modifyItem
    /// 回调里给的本地副本 URL；扩展只读它，不改它。
    public static func stageIn(
        localURL: URL,
        domainId: String,
        stagingDirURL: URL,
        fileManager: FileManager = .default
    ) throws -> StagedUpload {
        let relPath = "staging/\(domainId)/\(UUID().uuidString).part"
        let destURL = stagingDirURL.appendingPathComponent(relPath)
        do {
            try fileManager.createDirectory(
                at: destURL.deletingLastPathComponent(),
                withIntermediateDirectories: true)
        } catch {
            throw stagingError(error)
        }

        let linkMode: FPLinkMode
        do {
            // 硬链接：暂存文件与本地副本同一 inode，daemon 只读不改，
            // 上传完删链接不影响本地副本（计划 §4.2）。
            try fileManager.linkItem(at: localURL, to: destURL)
            linkMode = .hardlink
        } catch {
            // 跨卷/沙箱拒绝等：回退复制。复制前不做空间预检的精确
            // 计算，复制失败按 disk_full 报错（计划 §4.3 预检在
            // daemon 侧下载路径；上传复制预检待 M1 实测后补）。
            do {
                try fileManager.copyItem(at: localURL, to: destURL)
                linkMode = .copy
            } catch {
                try? fileManager.removeItem(at: destURL)
                throw stagingError(error)
            }
        }

        let attrs: [FileAttributeKey: Any]
        do {
            attrs = try fileManager.attributesOfItem(atPath: destURL.path)
        } catch {
            try? fileManager.removeItem(at: destURL)
            throw stagingError(error)
        }
        guard let size = (attrs[.size] as? NSNumber)?.int64Value else {
            try? fileManager.removeItem(at: destURL)
            throw FPError(code: .internal,
                          message: "暂存文件失败，请重试", retryable: true)
        }
        let mtimeDate = (attrs[.modificationDate] as? Date) ?? Date()
        return StagedUpload(
            stagingRelPath: relPath,
            linkMode: linkMode,
            size: size,
            mtime: FPRFC3339.string(from: mtimeDate),
            fileURL: destURL)
    }

    /// 新建空文件（createItem 无 contents 时）：在暂存区造一个
    /// 0 字节 .part 走同一条 upload 路径，不为「空文件」开特例协议。
    public static func stageEmpty(
        domainId: String,
        stagingDirURL: URL,
        fileManager: FileManager = .default
    ) throws -> StagedUpload {
        let relPath = "staging/\(domainId)/\(UUID().uuidString).part"
        let destURL = stagingDirURL.appendingPathComponent(relPath)
        do {
            try fileManager.createDirectory(
                at: destURL.deletingLastPathComponent(),
                withIntermediateDirectories: true)
            guard fileManager.createFile(atPath: destURL.path, contents: nil) else {
                throw FPError(code: .internal,
                              message: "暂存文件失败，请重试",
                              retryable: true)
            }
        } catch let error as FPError {
            throw error
        } catch {
            throw stagingError(error)
        }
        return StagedUpload(
            stagingRelPath: relPath,
            linkMode: .copy,
            size: 0,
            mtime: FPRFC3339.string(from: Date()),
            fileURL: destURL)
    }

    /// 下载完成：把 daemon 回的相对 stagingPath 拼成绝对 URL，
    /// 并校验它确实落在 stagingDir 内（daemon 回的路径同样不盲信：
    /// 拒绝 .. 穿越与绝对路径注入，与计划 §4.4 daemon 侧校验对称）。
    public static func downloadedFileURL(
        stagingRelPath: String,
        stagingDirURL: URL,
        fileManager: FileManager = .default
    ) throws -> URL {
        guard !stagingRelPath.hasPrefix("/") else {
            throw FPError(code: .internal,
                          message: "下载暂存路径无效，请重试", retryable: true)
        }
        let base = stagingDirURL.standardizedFileURL
        let url = base.appendingPathComponent(stagingRelPath).standardizedFileURL
        guard url.path.hasPrefix(base.path + "/") else {
            throw FPError(code: .internal,
                          message: "下载暂存路径无效，请重试", retryable: true)
        }
        guard fileManager.fileExists(atPath: url.path) else {
            // Daemon reported done but the extension cannot see
            // the .done file: staging root unreachable from the
            // sandbox (app-group container without authorised
            // entitlement, macOS 15+ protection) or the file
            // was cleaned early. Log it — this failure used to
            // be invisible while Finder retried forever
            // (2026-12-24). No filename/path in the log.
            os_log("fp fetch handoff missing staging file",
                   log: fpLog, type: .error)
            throw FPError(code: .internal,
                          message: "下载文件不存在，请重试", retryable: true)
        }
        return url
    }

    /// 上传启动失败时清理自己造的暂存文件；上传已交给 daemon 后
    /// 由 daemon 在终态清理（计划 §4.3），扩展不抢删。
    public static func cleanup(_ staged: StagedUpload,
                               fileManager: FileManager = .default) {
        try? fileManager.removeItem(at: staged.fileURL)
    }
}
