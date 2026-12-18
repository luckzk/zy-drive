//
//  Enumerator.swift
//  ZyDriveFileProvider（扩展 target）
//
//  NSFileProviderEnumerator：目录子项枚举 + 变化枚举（计划 §5、
//  架构 §5.3 懒枚举）。
//
//  - 目录枚举：GET children 分页，pageToken 不透明原样透传
//    （系统 NSFileProviderPage 的 rawValue 里存 token 字符串）。
//  - 变化枚举：GET changes?anchor=，deleted 条目走
//    didDeleteItems、其余 didUpdate，anchor 原样传回系统。
//    anchor_expired 映射成 syncAnchorExpired，系统自动回退
//    全量枚举（计划 §2.2）。
//  - working set（第一版简化）：enumerateItems 按 children
//    parentId=""（只回根一层），enumerateChanges 与目录枚举器
//    同走 changes 语义。架构 §5.3 的完整口径是「只回系统已知
//    范围（已枚举/已下载/固定保留）」，需要 daemon 提供
//    working-set 专用接口或 children 带 scope 参数后替换此处；
//    简化的代价是深层已下载文件的远端变化靠 changes 推送、
//    不靠 working set 全量对账。待 daemon 接口定稿后回填。
//  - trashContainer：第一版不做 FP 内回收站枚举（计划 §8.1），
//    回空列表。
//
//  待 Mac 核实：NSFileProviderPage.initialPageSortedByName/Date
//  常量名、observer 回调签名、currentSyncAnchor 签名，
//  以 SDK 头文件为准。
//

import FileProvider
import Foundation

public final class DirectoryEnumerator: NSObject, NSFileProviderEnumerator {
    private let domainId: String
    private let containerIdentifier: NSFileProviderItemIdentifier
    private var runningTask: Task<Void, Never>?

    public init(domainId: String,
                containerIdentifier: NSFileProviderItemIdentifier) {
        self.domainId = domainId
        self.containerIdentifier = containerIdentifier
        super.init()
    }

    public func invalidate() {
        runningTask?.cancel()
        runningTask = nil
    }

    // MARK: - 子项枚举

    public func enumerateItems(
        for observer: NSFileProviderEnumerationObserver,
        startingAt page: NSFileProviderPage
    ) {
        // 废纸篓容器：不枚举（见文件头）。
        if containerIdentifier == .trashContainer {
            observer.finishEnumerating(upTo: nil)
            return
        }

        let parentId: String
        if containerIdentifier == .rootContainer
            || containerIdentifier == .workingSet {
            // working set 简化口径见文件头：根一层。
            parentId = ""
        } else {
            parentId = containerIdentifier.rawValue
        }
        let pageToken = Self.pageToken(from: page)
        let domainId = self.domainId

        runningTask = Task {
            do {
                let client = try DaemonClient.make(domainId: domainId)
                let result = try await client.children(
                    parentId: parentId, pageToken: pageToken)
                try Task.checkCancellation()
                // 墓碑条目不该出现在 children 里；真出现就过滤掉，
                // 不把已删文件枚举回 Finder。
                let items = result.items
                    .filter { !$0.deleted }
                    .map { FileProviderItem(dto: $0) }
                observer.didEnumerate(items)
                if let next = result.nextPageToken, !next.isEmpty {
                    observer.finishEnumerating(
                        upTo: NSFileProviderPage(Data(next.utf8)))
                } else {
                    observer.finishEnumerating(upTo: nil)
                }
            } catch is CancellationError {
                // 系统已放弃这次枚举，不再回调 observer。
            } catch {
                observer.finishEnumeratingWithError(
                    FPErrorMapping.nsError(error))
            }
        }
    }

    // MARK: - 变化枚举

    public func enumerateChanges(
        for observer: NSFileProviderChangeObserver,
        from syncAnchor: NSFileProviderSyncAnchor
    ) {
        let anchor = Self.anchorString(from: syncAnchor)
        let domainId = self.domainId

        runningTask = Task {
            do {
                let client = try DaemonClient.make(domainId: domainId)
                var currentAnchor = anchor
                var pageToken: String?
                var newAnchor = anchor ?? ""
                // daemon 若对 changes 分页，内部循环取完再 finish：
                // 中途 finish 会让系统拿着中间 anchor 下次再来，
                // 与「anchor 推进到日志尾」语义打架（计划 §2.5）。
                // 页数封顶防 daemon 异常时死循环。
                for _ in 0..<100 {
                    let result = try await client.changes(
                        anchor: currentAnchor, pageToken: pageToken)
                    try Task.checkCancellation()

                    let deletedIds = result.items
                        .filter { $0.deleted }
                        .map { FileProviderItem.identifier(forProxyId: $0.id) }
                    let updated = result.items
                        .filter { !$0.deleted }
                        .map { FileProviderItem(dto: $0) }
                    if !updated.isEmpty { observer.didUpdate(updated) }
                    if !deletedIds.isEmpty {
                        observer.didDeleteItems(withIdentifiers: deletedIds)
                    }
                    if !result.newAnchor.isEmpty {
                        newAnchor = result.newAnchor
                    }
                    guard let next = result.nextPageToken, !next.isEmpty else {
                        pageToken = nil
                        break
                    }
                    pageToken = next
                    currentAnchor = result.newAnchor.isEmpty
                        ? currentAnchor : result.newAnchor
                }
                observer.finishEnumeratingChanges(
                    upTo: NSFileProviderSyncAnchor(Data(newAnchor.utf8)),
                    moreComing: pageToken != nil)
            } catch is CancellationError {
                // 同上：系统已放弃，不回调。
            } catch {
                // anchor_expired 在此映射成 syncAnchorExpired，
                // 系统随后走全量枚举恢复（计划 §2.2）。
                observer.finishEnumeratingWithError(
                    FPErrorMapping.nsError(error))
            }
        }
    }

    /// 当前锚点：问 daemon 要日志尾（changes 空 anchor 返回
    /// newAnchor 且不重放历史，架构 §5.3）。
    /// 待 Mac 核实：此可选方法的确切签名与调用时机。
    public func currentSyncAnchor(
        completionHandler: @escaping (NSFileProviderSyncAnchor?) -> Void
    ) {
        let domainId = self.domainId
        Task {
            do {
                let client = try DaemonClient.make(domainId: domainId)
                let result = try await client.changes(anchor: nil)
                if result.newAnchor.isEmpty {
                    completionHandler(nil)
                } else {
                    completionHandler(
                        NSFileProviderSyncAnchor(Data(result.newAnchor.utf8)))
                }
            } catch {
                completionHandler(nil)
            }
        }
    }

    // MARK: - token / anchor 编解码

    /// 系统分页 token → daemon pageToken。初始页（按名/按日期
    /// 排序的两个系统常量）与空 rawValue 都表示第一页。
    /// Mac 核实（2026-12-17，SDK 15.2 编译）：常量名无误，
    /// 但常量本身是 NSData（非 NSFileProviderPage），转 Data 再比。
    static func pageToken(from page: NSFileProviderPage) -> String? {
        if page.rawValue == (NSFileProviderPage.initialPageSortedByName as Data)
            || page.rawValue == (NSFileProviderPage.initialPageSortedByDate as Data) {
            return nil
        }
        guard !page.rawValue.isEmpty,
              let token = String(data: page.rawValue, encoding: .utf8),
              !token.isEmpty else {
            return nil
        }
        return token
    }

    /// 系统锚点 → daemon anchor 字符串。空锚点表示从现在开始。
    static func anchorString(from anchor: NSFileProviderSyncAnchor) -> String? {
        guard !anchor.rawValue.isEmpty,
              let s = String(data: anchor.rawValue, encoding: .utf8),
              !s.isEmpty else {
            return nil
        }
        return s
    }
}
