//
//  Item.swift
//  ZyDriveFileProvider（扩展 target）
//
//  FPItem DTO → NSFileProviderItem 映射（计划 §5）。
//  身份用 daemon 代理 ID 原样作 itemIdentifier；根条目映射到
//  系统的 .rootContainer，根的子项 parentItemIdentifier 同样是
//  .rootContainer（daemon 用 parentId="" 表示根，计划 §2.6）。
//
//  待 Mac 核实：NSFileProviderItem 各可选属性的确切名字与语义
//  以 SDK 头文件为准（capabilities 选项名、itemVersion 构造等）。
//

import FileProvider
import Foundation
import UniformTypeIdentifiers

public final class FileProviderItem: NSObject, NSFileProviderItem {
    public let dto: FPItem
    /// domain 显示名，仅根条目用作 filename（Finder 边栏位置名）。
    private let rootDisplayName: String

    public init(dto: FPItem, rootDisplayName: String = "") {
        self.dto = dto
        self.rootDisplayName = rootDisplayName
        super.init()
    }

    // MARK: 身份

    public var itemIdentifier: NSFileProviderItemIdentifier {
        Self.identifier(forProxyId: dto.id)
    }

    public var parentItemIdentifier: NSFileProviderItemIdentifier {
        if dto.isRoot { return .rootContainer }
        if dto.parentId.isEmpty { return .rootContainer }
        return Self.identifier(forProxyId: dto.parentId)
    }

    /// 代理 ID → 系统标识。`root:<domainId>` 归一到 .rootContainer，
    /// 其余原样（UUID 字符串）。
    public static func identifier(
        forProxyId proxyId: String
    ) -> NSFileProviderItemIdentifier {
        if proxyId.hasPrefix("root:") { return .rootContainer }
        return NSFileProviderItemIdentifier(proxyId)
    }

    /// 系统标识 → daemon 代理 ID。根容器没有可传给 daemon 的 id
    /// （children 用 parentId=""、root 接口单独取），返回 ""。
    /// workingSet/trashContainer 不是条目，调用方须先分流。
    public static func proxyId(
        for identifier: NSFileProviderItemIdentifier
    ) -> String {
        if identifier == .rootContainer { return "" }
        return identifier.rawValue
    }

    // MARK: 基本属性

    public var filename: String {
        if dto.isRoot {
            return rootDisplayName.isEmpty ? dto.name : rootDisplayName
        }
        return dto.name
    }

    public var contentType: UTType {
        if dto.isDir { return .folder }
        if let mime = dto.mime, !mime.isEmpty,
           let type = UTType(mimeType: mime) {
            return type
        }
        let ext = (dto.name as NSString).pathExtension
        if !ext.isEmpty, let type = UTType(filenameExtension: ext) {
            return type
        }
        return .data
    }

    /// 能力位（计划 §5：按只读规则映射）。
    /// - 根：能枚举、能往里建（allowsWriting 对文件夹表示可新建子项，
    ///   待 Mac 核实此语义），不能改名/删除/移动本身。
    /// - 只读文件（原生文档等）：只能读与逐出；保存会在 modifyItem
    ///   被 daemon 以 read_only_native 拒绝并报人话（架构 §6.2）。
    /// - 普通文件：读写、改名、移动、进废纸篓、删除、逐出。
    /// - 文件夹：同普通文件 + 枚举子项。
    /// Pro 过期只读降级由 daemon 在写接口返回 pro_expired 兜底
    /// （计划 §6.4），扩展不预判订阅状态。
    public var capabilities: NSFileProviderItemCapabilities {
        if dto.isRoot {
            return [.allowsReading, .allowsWriting, .allowsContentEnumerating]
        }
        if dto.readOnly && !dto.isDir {
            // Content read-only (Google native doc): no
            // writing, but rename/move/trash/delete are
            // metadata operations the daemon allows — the
            // old capability set removed them from Finder
            // entirely (2026-12-25 audit).
            return [.allowsReading, .allowsEvicting, .allowsRenaming,
                    .allowsReparenting, .allowsTrashing, .allowsDeleting]
        }
        var caps: NSFileProviderItemCapabilities = [
            .allowsReading, .allowsWriting, .allowsRenaming,
            .allowsReparenting, .allowsTrashing, .allowsDeleting,
        ]
        if dto.isDir {
            caps.insert(.allowsContentEnumerating)
        } else {
            caps.insert(.allowsEvicting)
        }
        return caps
    }

    public var documentSize: NSNumber? {
        guard !dto.isDir, dto.size >= 0 else { return nil }
        return NSNumber(value: dto.size)
    }

    public var contentModificationDate: Date? { dto.modTimeDate }

    public var creationDate: Date? { dto.createdAtDate }

    /// 版本：contentVersion 优先用 daemon 的 version（ETag/rev），
    /// 没有就用 hash，再没有用 size+modTime 拼——必须随内容变化而变，
    /// 否则系统以为本地副本是最新的、不重新拉取。
    /// metadataVersion 随名字/父目录/修改时间变化。
    /// modifyItem 时系统把 baseVersion 原样带回，扩展从
    /// contentVersion 解出字符串作 upload 的 baseVersion
    /// （条件写依据，架构 §6.4）——所以这里存的是 version 原文，
    /// 不是哈希过的摘要。
    public var itemVersion: NSFileProviderItemVersion {
        let content = dto.version?.isEmpty == false
            ? dto.version!
            : (dto.hash?.isEmpty == false
                ? dto.hash!
                : "\(dto.size)-\(dto.modTime)")
        let metadata = "\(dto.name)|\(dto.parentId)|\(dto.modTime)|\(dto.size)"
        return NSFileProviderItemVersion(
            contentVersion: Data(content.utf8),
            metadataVersion: Data(metadata.utf8))
    }

    // MARK: 物化状态（刻意不实现）
    //
    // isDownloaded / isDownloading / isUploaded / isUploading 等
    // 可选属性不提供：本地副本物化状态由系统管理，daemon 不记录、
    // 扩展问了也不准（架构 §6.1）。若不实现导致 Finder 状态点
    // 异常，M1 真机再按系统行为补，待 Mac 核实。
}
