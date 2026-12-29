//
//  ItemMappingTests.swift
//  ZyDriveFileProvider Tests（纯逻辑单测，VM 内无法运行，见 DTOTests 头）
//
//  FPItem DTO → NSFileProviderItem 映射（计划 §5）与暂存路径校验。
//  本文件 import FileProvider，test target 需链接 FileProvider.framework。
//

import FileProvider
import UniformTypeIdentifiers
import XCTest

final class ItemMappingTests: XCTestCase {

    private func dto(
        id: String = "item1", parentId: String = "", name: String = "a.txt",
        isDir: Bool = false, size: Int64 = 100,
        modTime: String = "2026-12-17T08:00:00Z",
        mime: String? = "text/plain", version: String? = "etag-1",
        readOnly: Bool = false
    ) -> FPItem {
        FPItem(id: id, parentId: parentId, name: name, isDir: isDir,
               size: size, modTime: modTime, mime: mime,
               version: version, readOnly: readOnly)
    }

    func testRootChildParentIsRootContainer() {
        let item = FileProviderItem(dto: dto(parentId: ""))
        XCTAssertEqual(item.parentItemIdentifier, .rootContainer)
        XCTAssertEqual(item.itemIdentifier.rawValue, "item1")
    }

    func testRootItemMapping() {
        let root = dto(id: "root:d1", parentId: "", name: "root",
                       isDir: true, size: -1, mime: nil)
        let item = FileProviderItem(dto: root, rootDisplayName: "工作")
        XCTAssertEqual(item.itemIdentifier, .rootContainer)
        XCTAssertEqual(item.parentItemIdentifier, .rootContainer)
        XCTAssertEqual(item.filename, "工作")
        XCTAssertEqual(item.contentType, .folder)
        XCTAssertTrue(item.capabilities.contains(.allowsContentEnumerating))
        XCTAssertFalse(item.capabilities.contains(.allowsDeleting))
        XCTAssertNil(item.documentSize)
    }

    func testNestedParent() {
        let item = FileProviderItem(dto: dto(parentId: "folder9"))
        XCTAssertEqual(item.parentItemIdentifier.rawValue, "folder9")
    }

    func testNormalFileCapabilities() {
        let item = FileProviderItem(dto: dto())
        XCTAssertTrue(item.capabilities.contains(.allowsReading))
        XCTAssertTrue(item.capabilities.contains(.allowsWriting))
        XCTAssertTrue(item.capabilities.contains(.allowsRenaming))
        XCTAssertTrue(item.capabilities.contains(.allowsReparenting))
        XCTAssertTrue(item.capabilities.contains(.allowsTrashing))
        XCTAssertTrue(item.capabilities.contains(.allowsEvicting))
        XCTAssertEqual(item.documentSize?.int64Value, 100)
        XCTAssertNotNil(item.contentModificationDate)
    }

    // 只读文件（Google 原生文档）：内容不可写，但改名/移动/
    // 删除是 daemon 允许的元数据操作（2026-12-25 审计）。
    func testReadOnlyFileCapabilities() {
        let item = FileProviderItem(
            dto: dto(name: "报告.docx", readOnly: true))
        XCTAssertTrue(item.capabilities.contains(.allowsReading))
        XCTAssertTrue(item.capabilities.contains(.allowsEvicting))
        XCTAssertFalse(item.capabilities.contains(.allowsWriting))
        XCTAssertTrue(item.capabilities.contains(.allowsRenaming))
        XCTAssertTrue(item.capabilities.contains(.allowsDeleting))
    }

    func testFolderCapabilities() {
        let item = FileProviderItem(
            dto: dto(name: "照片", isDir: true, size: -1, mime: nil))
        XCTAssertEqual(item.contentType, .folder)
        XCTAssertTrue(item.capabilities.contains(.allowsContentEnumerating))
        XCTAssertNil(item.documentSize)
    }

    // contentType：mime 优先，其次扩展名，最后 .data。
    func testContentTypeFallbacks() {
        XCTAssertEqual(FileProviderItem(dto: dto(mime: "image/jpeg")).contentType,
                       .jpeg)
        XCTAssertEqual(
            FileProviderItem(dto: dto(name: "a.pdf", mime: nil)).contentType,
            .pdf)
        XCTAssertEqual(
            FileProviderItem(dto: dto(name: "noext", mime: nil)).contentType,
            .data)
    }

    // itemVersion.contentVersion 存 daemon version 原文，
    // modifyItem 时解回作 baseVersion（条件写依据）。
    func testItemVersionCarriesDaemonVersion() {
        let item = FileProviderItem(dto: dto(version: "etag-42"))
        let decoded = String(
            data: item.itemVersion.contentVersion, encoding: .utf8)
        XCTAssertEqual(decoded, "etag-42")
    }

    func testItemVersionFallsBackToSizeAndModTime() {
        let item = FileProviderItem(dto: dto(version: nil))
        let decoded = String(
            data: item.itemVersion.contentVersion, encoding: .utf8)
        XCTAssertEqual(decoded, "100-2026-12-17T08:00:00Z")
    }

    func testProxyIdConversion() {
        XCTAssertEqual(FileProviderItem.proxyId(for: .rootContainer), "")
        XCTAssertEqual(
            FileProviderItem.proxyId(
                for: NSFileProviderItemIdentifier("item1")),
            "item1")
        XCTAssertEqual(
            FileProviderItem.identifier(forProxyId: "root:d1"),
            .rootContainer)
    }

    // MARK: 暂存路径校验（下载 .done 路径不盲信）

    func testDownloadedFileURLRejectsTraversal() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("fp-staging-\(UUID().uuidString)")
        try FileManager.default.createDirectory(
            at: base, withIntermediateDirectories: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: base) }

        XCTAssertThrowsError(try Staging.downloadedFileURL(
            stagingRelPath: "../escape.done", stagingDirURL: base))
        XCTAssertThrowsError(try Staging.downloadedFileURL(
            stagingRelPath: "/etc/passwd", stagingDirURL: base))
        // 文件不存在也报错，不把空 URL 交给系统物化。
        XCTAssertThrowsError(try Staging.downloadedFileURL(
            stagingRelPath: "staging/d1/missing.done", stagingDirURL: base))

        let rel = "staging/d1/t1.done"
        let file = base.appendingPathComponent(rel)
        try FileManager.default.createDirectory(
            at: file.deletingLastPathComponent(),
            withIntermediateDirectories: true)
        try Data("x".utf8).write(to: file)
        let url = try Staging.downloadedFileURL(
            stagingRelPath: rel, stagingDirURL: base)
        XCTAssertEqual(url.path, file.standardizedFileURL.path)
    }

    // stageIn：同卷应 clone 成功（非 APFS 环境回退复制/硬链接），
    // 内容一致，相对路径形状正确。
    func testStageInClone() throws {
        let base = FileManager.default.temporaryDirectory
            .appendingPathComponent("fp-stagein-\(UUID().uuidString)")
        try FileManager.default.createDirectory(
            at: base, withIntermediateDirectories: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: base) }

        let source = base.appendingPathComponent("source.txt")
        try Data("hello".utf8).write(to: source)
        let staged = try Staging.stageIn(
            localURL: source, domainId: "d1", stagingDirURL: base)
        XCTAssertTrue(staged.stagingRelPath.hasPrefix("staging/d1/"))
        XCTAssertTrue(staged.stagingRelPath.hasSuffix(".part"))
        XCTAssertEqual(staged.size, 5)
        XCTAssertEqual(try Data(contentsOf: staged.fileURL),
                       Data("hello".utf8))
        // 同一临时卷内 APFS clone 应成功；若环境不支持（非 APFS），
        // 复制/硬链接回退也算过，但 linkMode 必须如实报告。
        XCTAssertTrue(staged.linkMode == .clone
                      || staged.linkMode == .copy
                      || staged.linkMode == .hardlink)
    }
}
