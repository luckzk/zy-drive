//
//  DTOTests.swift
//  ZyDriveFileProvider Tests（纯逻辑单测）
//
//  状态：源码已写，无法在 Linux VM 运行（无 Swift 工具链）。
//  Mac 上接线：新建 Unit Test target，把 Shared/*.swift 与
//  Extension/Item.swift、Extension/Staging.swift 加入 test target
//  的 membership（或 @testable import ZyDriveFileProvider 后删
//  本文件顶部的说明），再跑 Cmd-U。见 README「单测」。
//

import XCTest

final class DTOTests: XCTestCase {

    // 计划 §2.6 的 children 示例原样解码。
    func testChildrenPageDecoding() throws {
        let json = """
        {"items":[{"id":"9f2c","parentId":"","name":"报告.docx","isDir":false,
          "size":12345,"modTime":"2026-12-17T08:00:00Z","hash":"abc",
          "hashKind":"sha1","mime":"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
          "version":"etag-1","readOnly":false,"deleted":false}],
         "nextPageToken":"v1.xyz","cached":false}
        """
        let page = try JSONDecoder().decode(
            ChildrenPage.self, from: Data(json.utf8))
        XCTAssertEqual(page.items.count, 1)
        XCTAssertEqual(page.items[0].id, "9f2c")
        XCTAssertEqual(page.items[0].parentId, "")
        XCTAssertEqual(page.items[0].size, 12345)
        XCTAssertEqual(page.items[0].version, "etag-1")
        XCTAssertFalse(page.items[0].readOnly)
        XCTAssertEqual(page.nextPageToken, "v1.xyz")
        XCTAssertEqual(page.cached, false)
        XCTAssertNotNil(page.items[0].modTimeDate)
    }

    // daemon 省略可选字段时不整页失败。
    func testFPItemDefaultsForMissingFields() throws {
        let json = #"{"id":"a","name":"x.txt"}"#
        let item = try JSONDecoder().decode(FPItem.self, from: Data(json.utf8))
        XCTAssertEqual(item.parentId, "")
        XCTAssertFalse(item.isDir)
        XCTAssertEqual(item.size, -1)
        XCTAssertFalse(item.readOnly)
        XCTAssertFalse(item.deleted)
    }

    // 未知字段忽略（向前兼容，计划 §2.5）。
    func testUnknownFieldsIgnored() throws {
        let json = #"{"id":"a","name":"x","futureField":{"nested":1}}"#
        let item = try JSONDecoder().decode(FPItem.self, from: Data(json.utf8))
        XCTAssertEqual(item.id, "a")
    }

    func testChangesPageWithTombstone() throws {
        let json = """
        {"items":[{"id":"gone","parentId":"","name":"old.txt","isDir":false,
                   "size":1,"modTime":"","deleted":true}],
         "newAnchor":"42"}
        """
        let page = try JSONDecoder().decode(
            ChangesPage.self, from: Data(json.utf8))
        XCTAssertEqual(page.newAnchor, "42")
        XCTAssertTrue(page.items[0].deleted)
    }

    func testTaskInfoDone() throws {
        let json = """
        {"taskId":"t1","state":"done","bytesDone":12345,"bytesTotal":12345,
         "stagingPath":"staging/d1/t1.done","skipped":false}
        """
        let task = try JSONDecoder().decode(TaskInfo.self, from: Data(json.utf8))
        XCTAssertEqual(task.state, .done)
        XCTAssertEqual(task.stagingPath, "staging/d1/t1.done")
        XCTAssertEqual(task.skipped, false)
    }

    func testHealthProtocolKey() throws {
        let json = #"{"ok":true,"version":"0.72.72","protocol":1,"minProtocol":1}"#
        let health = try JSONDecoder().decode(Health.self, from: Data(json.utf8))
        XCTAssertTrue(health.ok)
        XCTAssertEqual(health.protocolVersion, 1)
        XCTAssertEqual(health.minProtocol, 1)
    }

    func testErrorEnvelope() throws {
        let json = """
        {"error":{"code":"rate_limited","message":"操作太频繁",
                  "retryable":true,"requestId":"r1","retryAfterSec":30}}
        """
        let envelope = try JSONDecoder().decode(
            FPErrorEnvelope.self, from: Data(json.utf8))
        XCTAssertEqual(envelope.error.code, .rateLimited)
        XCTAssertTrue(envelope.error.retryable)
        XCTAssertEqual(envelope.error.retryAfterSec, 30)
    }

    // daemon 新增未知错误码时旧扩展不崩，落 unknown。
    func testUnknownErrorCode() throws {
        let json = #"{"error":{"code":"brand_new_code","message":"x","retryable":false}}"#
        let envelope = try JSONDecoder().decode(
            FPErrorEnvelope.self, from: Data(json.utf8))
        XCTAssertEqual(envelope.error.code, .unknown("brand_new_code"))
        XCTAssertEqual(envelope.error.code.rawValue, "brand_new_code")
    }

    // UploadRequest 编码字段名与协议一致（stagingRelPath 等）。
    func testUploadRequestEncodingKeys() throws {
        let req = UploadRequest(
            id: "item1", stagingRelPath: "staging/d1/u.part",
            size: 10, mtime: "2026-12-17T08:00:00Z",
            baseVersion: "etag-1", linkMode: .hardlink)
        let data = try JSONEncoder().encode(req)
        let object = try XCTUnwrap(
            JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertEqual(object["stagingRelPath"] as? String, "staging/d1/u.part")
        XCTAssertEqual(object["baseVersion"] as? String, "etag-1")
        XCTAssertEqual(object["linkMode"] as? String, "hardlink")
        XCTAssertEqual(object["size"] as? Int, 10)
        // nil 的 parentId/name 不应出现（新建/修改二选一靠字段有无区分）。
        XCTAssertNil(object["parentId"])
        XCTAssertNil(object["name"])
    }

    func testRFC3339Parsing() {
        XCTAssertNotNil(FPRFC3339.parse("2026-12-17T08:00:00Z"))
        XCTAssertNotNil(FPRFC3339.parse("2026-12-17T08:00:00.123Z"))
        XCTAssertNil(FPRFC3339.parse(""))
        XCTAssertNil(FPRFC3339.parse("not-a-date"))
    }
}
