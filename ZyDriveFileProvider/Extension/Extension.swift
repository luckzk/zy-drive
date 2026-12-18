//
//  Extension.swift
//  ZyDriveFileProvider（扩展 target，.appex 主类）
//
//  NSFileProviderReplicatedExtension 薄翻译层（架构 §2/§3.1）：
//  系统回调 → DaemonClient（回环 HTTP）→ 结果翻译回
//  NSFileProviderItem / NSFileProviderError。
//
//  三条铁律（架构 §3.1）：
//  1. 无状态：每个回调现读描述符、现造 DaemonClient，不持有
//     长期状态（扩展随时会被系统启停）。
//  2. 不直接调云：本进程无云 API 地址、无 OAuth、无云 token，
//     只调 DaemonClient。
//  3. 错误翻译成人话：daemon 错误码映射 NSFileProviderError，
//     daemon 挂了报 serverUnreachable（「请打开 ZyDrive」），
//     不误导用户去重新授权。
//
//  待 Mac 核实（以 SDK 头文件为准，计划附录待核实 #5）：
//  - NSFileProviderReplicatedExtension 各回调的确切签名
//    （参数顺序、options 类型、completionHandler 形状）
//  - NSFileProviderError.Code 枚举名（见 FPErrorMapping）
//  - importDidFinish / materializedItemsDidChange /
//    pendingItemsDidChange / fetchThumbnails 是否为该协议的
//    可选方法及其签名
//  - NSFileProviderItemFields 选项名（.contents/.filename/
//    .parentItemIdentifier）
//

import FileProvider
import Foundation
import UniformTypeIdentifiers

// MARK: - 错误映射

/// FPError → NSFileProviderError。语义映射表在 Shared 的
/// FPError.systemErrorKind（纯逻辑、已单测），这里只做
/// 语义 → 系统枚举的最后一跳。
/// 待 Mac 核实：下列 NSFileProviderError.Code 枚举名
/// （noSuchItem/itemAlreadyExists/notAuthenticated/
/// serverUnreachable/insufficientQuota/syncAnchorExpired/
/// pageExpired/cannotSynchronize）与构造方式
/// NSFileProviderError(_:) 以 SDK 头文件为准。
public enum FPErrorMapping {
    public static func nsError(_ error: Error) -> Error {
        if let fpError = error as? FPError {
            return nsError(kind: fpError.systemErrorKind, message: fpError.message)
        }
        if error is CancellationError {
            // 系统取消时一般不该再回调；真走到这里按不可达处理，
            // 不把 CancellationError 原样抛给 Finder。
            return NSFileProviderError(.serverUnreachable)
        }
        return NSFileProviderError(.cannotSynchronize)
    }

    static func nsError(kind: FPSystemErrorKind, message: String) -> Error {
        let code: NSFileProviderError.Code
        switch kind {
        case .noSuchItem: code = .noSuchItem
        case .itemAlreadyExists: code = .filenameCollision // Mac 核实：SDK 无 itemAlreadyExists，同名冲突码为 filenameCollision(-1001)
        case .notAuthenticated: code = .notAuthenticated
        case .serverUnreachable: code = .serverUnreachable
        case .insufficientQuota: code = .insufficientQuota
        case .syncAnchorExpired: code = .syncAnchorExpired
        case .pageExpired: code = .pageExpired
        case .cannotSynchronize: code = .cannotSynchronize
        }
        // 人话文案放进 userInfo 的本地化描述，Finder 是否展示
        // 待 Mac 核实；不展示也不丢信息（日志里有请求 ID 可查）。
        // 待 Mac 核实：NSFileProviderError 是否有带 userInfo 的
        // 构造方式；没有则退回 NSError(domain:code:userInfo:)，
        // domain 常量名同样待核实。
        return NSError(
            domain: NSFileProviderErrorDomain,
            code: code.rawValue,
            userInfo: [NSLocalizedDescriptionKey: message])
    }
}

// MARK: - 扩展主类

/// Info.plist 的 NSExtensionPrincipalClass 指向本类
/// （$(PRODUCT_MODULE_NAME).ZyDriveFileProviderExtension）。
public final class ZyDriveFileProviderExtension: NSObject,
    NSFileProviderReplicatedExtension {

    public let domain: NSFileProviderDomain
    private var domainId: String { domain.identifier.rawValue }

    /// 在途任务集合，invalidate 时统一取消。扩展无状态，
    /// 这里只登记取消句柄，不存业务状态。
    private let lock = NSLock()
    private var runningTasks: [UUID: Task<Void, Never>] = [:]

    public required init(domain: NSFileProviderDomain) {
        self.domain = domain
        super.init()
    }

    public func invalidate() {
        lock.lock()
        let tasks = Array(runningTasks.values)
        runningTasks.removeAll()
        lock.unlock()
        tasks.forEach { $0.cancel() }
    }

    // MARK: 枚举器

    public func enumerator(
        for containerItemIdentifier: NSFileProviderItemIdentifier,
        request: NSFileProviderRequest
    ) throws -> NSFileProviderEnumerator {
        DirectoryEnumerator(domainId: domainId,
                            containerIdentifier: containerItemIdentifier)
    }

    // MARK: 单条目元数据

    public func item(
        for identifier: NSFileProviderItemIdentifier,
        request: NSFileProviderRequest,
        completionHandler: @escaping (NSFileProviderItem?, Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            let dto: FPItem
            if identifier == .rootContainer {
                dto = try await client.root()
            } else if identifier == .workingSet
                        || identifier == .trashContainer {
                throw FPError(code: .notFound, message: "文件已不存在")
            } else {
                dto = try await client.item(id: identifier.rawValue)
            }
            completionHandler(
                FileProviderItem(dto: dto, rootDisplayName: client.displayName),
                nil)
        } onError: { error in
            completionHandler(nil, FPErrorMapping.nsError(error))
        }
        return progress
    }

    // MARK: 物化（下载）

    /// 打开占位符：POST download → 轮询 task → 把 stagingDir 下
    /// .done 文件 URL 交 completionHandler → ack 让 daemon 清理。
    /// ack 时机待 Mac 核实：系统物化是移动还是复制 .done 文件
    /// （计划 §4.2/附录待核实 #6）；若 ack 后 daemon 立即删文件
    /// 而系统还没拷完会丢数据，故 daemon 侧 ack 应延迟删除或
    /// 等清扫兜底（1 小时），扩展在 completion 之后才 ack。
    public func fetchContents(
        for itemIdentifier: NSFileProviderItemIdentifier,
        version requestedVersion: NSFileProviderItemVersion?,
        request: NSFileProviderRequest,
        completionHandler: @escaping (URL?, NSFileProviderItem?, Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            let id = itemIdentifier.rawValue
            let started = try await client.startDownload(
                id: id, idempotencyKey: UUID().uuidString)
            let finished = try await TaskProgress.waitForTask(
                client: client, taskId: started.taskId, progress: progress)
            guard let relPath = finished.stagingPath, !relPath.isEmpty else {
                throw FPError(code: .internal,
                              message: "下载完成但暂存路径缺失，请重试",
                              retryable: true)
            }
            let fileURL = try Staging.downloadedFileURL(
                stagingRelPath: relPath, stagingDirURL: client.stagingDirURL)
            let dto: FPItem
            if let item = finished.item {
                dto = item
            } else {
                dto = try await client.item(id: id)
            }
            completionHandler(fileURL, FileProviderItem(dto: dto), nil)
            // completion 之后再 ack（理由见上方注释）；ack 失败
            // 不影响已物化文件，daemon 清扫兜底。
            try? await client.ackTask(taskId: finished.taskId)
        } onError: { error in
            completionHandler(nil, nil, FPErrorMapping.nsError(error))
        }
        return progress
    }

    // MARK: 创建

    /// 新建文件夹 → mkdir；新建文件 → 本地内容硬链接/复制进
    /// 暂存后 upload（parentId+name）；无 contents 的空文件
    /// 造 0 字节暂存走同一路径（见 Staging.stageEmpty）。
    public func createItem(
        basedOn itemTemplate: NSFileProviderItem,
        fields: NSFileProviderItemFields,
        contents url: URL?,
        options: NSFileProviderCreateItemOptions,
        request: NSFileProviderRequest,
        completionHandler: @escaping (NSFileProviderItem?,
                                      NSFileProviderItemFields,
                                      Bool, Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            let parentId = FileProviderItem.proxyId(
                for: itemTemplate.parentItemIdentifier)
            let name = itemTemplate.filename

            if itemTemplate.contentType?.conforms(to: .folder) == true { // Mac 核实：contentType 为 UTType?
                let dto = try await client.mkdir(
                    parentId: parentId, name: name,
                    idempotencyKey: UUID().uuidString)
                completionHandler(FileProviderItem(dto: dto), [], false, nil)
                return
            }

            let staged: Staging.StagedUpload
            if let url {
                staged = try Staging.stageIn(
                    localURL: url, domainId: domainId,
                    stagingDirURL: client.stagingDirURL)
            } else {
                staged = try Staging.stageEmpty(
                    domainId: domainId, stagingDirURL: client.stagingDirURL)
            }
            do {
                let started = try await client.startUpload(
                    UploadRequest(parentId: parentId, name: name,
                                  stagingRelPath: staged.stagingRelPath,
                                  size: staged.size, mtime: staged.mtime,
                                  baseVersion: nil,
                                  linkMode: staged.linkMode),
                    idempotencyKey: UUID().uuidString)
                let finished = try await TaskProgress.waitForTask(
                    client: client, taskId: started.taskId, progress: progress)
                let dto: FPItem
                if let item = finished.item {
                    dto = item
                } else {
                    // daemon 未回带条目时按父目录+名字在 children 里找；
                    // 找不到说明协议对不上，报错不假装成功。
                    // 待 daemon 定稿 upload 完成是否回带 item 后简化。
                    dto = try await Self.findChild(
                        client: client, parentId: parentId, name: name)
                }
                completionHandler(FileProviderItem(dto: dto), [], false, nil)
            } catch {
                Staging.cleanup(staged)
                throw error
            }
        } onError: { error in
            completionHandler(nil, [], false, FPErrorMapping.nsError(error))
        }
        return progress
    }

    // MARK: 修改（保存回传 / 改名 / 移动）

    /// 内容变了 → 暂存 + upload（带 baseVersion 做条件写，
    /// 冲突由 daemon 走冲突副本，架构 §6.4）；
    /// 名字/父目录变了 → rename。两者都变先上传再改名，
    /// 返回最终条目。fieldsStillPending 恒回空：本扩展同步
    /// 等 daemon 做完才回调，不留待办字段。
    public func modifyItem(
        _ item: NSFileProviderItem,
        baseVersion version: NSFileProviderItemVersion,
        changedFields: NSFileProviderItemFields,
        contents newContents: URL?,
        options: NSFileProviderModifyItemOptions,
        request: NSFileProviderRequest,
        completionHandler: @escaping (NSFileProviderItem?,
                                      NSFileProviderItemFields,
                                      Bool, Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            let id = item.itemIdentifier.rawValue
            var latest: FPItem?

            if changedFields.contains(.contents), let newContents {
                let staged = try Staging.stageIn(
                    localURL: newContents, domainId: domainId,
                    stagingDirURL: client.stagingDirURL)
                do {
                    // baseVersion 从 itemVersion.contentVersion 解回
                    // 原文（Item.swift 存的是 daemon version 原文）。
                    let baseVersion = String(
                        data: version.contentVersion, encoding: .utf8)
                    let started = try await client.startUpload(
                        UploadRequest(id: id,
                                      stagingRelPath: staged.stagingRelPath,
                                      size: staged.size, mtime: staged.mtime,
                                      baseVersion: baseVersion,
                                      linkMode: staged.linkMode),
                        idempotencyKey: UUID().uuidString)
                    let finished = try await TaskProgress.waitForTask(
                        client: client, taskId: started.taskId,
                        progress: progress)
                    latest = finished.item
                } catch {
                    Staging.cleanup(staged)
                    throw error
                }
            }

            let nameChanged = changedFields.contains(.filename)
            let parentChanged = changedFields.contains(.parentItemIdentifier)
            if nameChanged || parentChanged {
                latest = try await client.rename(
                    id: id,
                    newName: nameChanged ? item.filename : nil,
                    newParentId: parentChanged
                        ? FileProviderItem.proxyId(for: item.parentItemIdentifier)
                        : nil,
                    idempotencyKey: UUID().uuidString)
            }

            let dto: FPItem
            if let latest {
                dto = latest
            } else {
                // 只有 favoriteRank/tagData 等本地字段变化：
                // 第一版不落云端，回当前条目确认已处理。
                dto = try await client.item(id: id)
            }
            completionHandler(FileProviderItem(dto: dto), [], false, nil)
        } onError: { error in
            completionHandler(nil, [], false, FPErrorMapping.nsError(error))
        }
        return progress
    }

    // MARK: 删除

    /// Finder 删除不走同步引擎的删除保护（架构 §6.5）：
    /// 直接调 daemon delete，进回收站还是永久删除由 daemon
    /// 按该盘 Caps 决定。结果幂等，删已删条目 daemon 回成功。
    public func deleteItem(
        identifier: NSFileProviderItemIdentifier,
        baseVersion version: NSFileProviderItemVersion,
        options: NSFileProviderDeleteItemOptions,
        request: NSFileProviderRequest,
        completionHandler: @escaping (Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            try await client.delete(id: identifier.rawValue,
                                    idempotencyKey: UUID().uuidString)
            completionHandler(nil)
        } onError: { error in
            completionHandler(FPErrorMapping.nsError(error))
        }
        return progress
    }

    // MARK: 可选回调（签名待 Mac 核实）

    /// 系统导入（拖入/复制进 FP 位置）完成后的通知。
    /// 触发 daemon 立即跑一轮变更发现，让 Finder 尽快对齐。
    /// Mac 核实（2026-12-17）：复制型扩展可选方法，async 形态
    /// （另有 completionHandler 形态，二选一实现即可）。
    public func importDidFinish() async {
        if let client = try? DaemonClient.make(domainId: domainId) {
            try? await client.refresh()
        }
    }

    /// 物化集合变化通知：第一版无动作（物化状态系统自管，
    /// 架构 §6.1），立即回调。签名待 Mac 核实。
    public func materializedItemsDidChange(
        completionHandler: @escaping () -> Void
    ) {
        completionHandler()
    }

    /// 待上传集合变化通知：第一版无动作，立即回调。
    /// 签名待 Mac 核实。
    public func pendingItemsDidChange(
        completionHandler: @escaping () -> Void
    ) {
        completionHandler()
    }

    /// 缩略图：逐个调 daemon thumbnail 接口回图片字节；
    /// 无缩略图能力的盘 daemon 回 404，这里把错误逐个回给
    /// 系统，系统退回 QuickLook（架构 §3.1）。
    /// 待 Mac 核实：fetchThumbnails 签名、是否需在 Info.plist
    /// 声明、requestedSize 是否要传给 daemon（当前协议未带尺寸）。
    public func fetchThumbnails(
        for itemIdentifiers: [NSFileProviderItemIdentifier],
        requestedSize size: CGSize,
        perThumbnailCompletionHandler: @escaping (NSFileProviderItemIdentifier,
                                                  Data?, Error?) -> Void,
        completionHandler: @escaping (Error?) -> Void
    ) -> Progress {
        let progress = TaskProgress.makeProgress()
        run(progress: progress) { [domainId] in
            let client = try DaemonClient.make(domainId: domainId)
            for identifier in itemIdentifiers {
                do {
                    let data = try await client.thumbnail(
                        id: identifier.rawValue)
                    perThumbnailCompletionHandler(identifier, data, nil)
                } catch {
                    perThumbnailCompletionHandler(
                        identifier, nil, FPErrorMapping.nsError(error))
                }
            }
            completionHandler(nil)
        } onError: { error in
            completionHandler(FPErrorMapping.nsError(error))
        }
        return progress
    }

    // 逐出（evict）没有扩展回调：系统按 capabilities 的
    // allowsEvicting 自行删本地副本留占位符，daemon 不参与
    // （架构 §3.1/§6.1）。待 Mac 核实复制型扩展确实无 evict 回调。

    // MARK: - 内部工具

    /// async 桥接：跑 operation，失败走 onError；
    /// Progress 取消联动 Task 取消（计划 §5 Progress 模块）。
    private func run(
        progress: Progress,
        operation: @escaping () async throws -> Void,
        onError: @escaping (Error) -> Void
    ) {
        let key = UUID()
        let task = Task { [weak self] in
            defer {
                if let self {
                    self.lock.lock()
                    self.runningTasks[key] = nil
                    self.lock.unlock()
                }
            }
            do {
                try await operation()
            } catch is CancellationError {
                // 系统已取消，不再回调 completionHandler。
                // 待 Mac 核实：取消后是否仍须回调一次带错误。
            } catch {
                onError(error)
            }
        }
        lock.lock()
        runningTasks[key] = task
        lock.unlock()
        progress.cancellationHandler = { task.cancel() }
    }

    /// createItem 后 daemon 未回带条目时的兜底查找（分页翻完）。
    private static func findChild(
        client: DaemonClient, parentId: String, name: String
    ) async throws -> FPItem {
        var pageToken: String?
        for _ in 0..<100 {
            let page = try await client.children(
                parentId: parentId, pageToken: pageToken)
            if let hit = page.items.first(where: { $0.name == name && !$0.deleted }) {
                return hit
            }
            guard let next = page.nextPageToken, !next.isEmpty else { break }
            pageToken = next
        }
        throw FPError(code: .internal,
                      message: "文件已上传但未能确认结果，请刷新后查看",
                      retryable: true)
    }
}
