//
//  ErrorMappingTests.swift
//  ZyDriveFileProvider Tests（纯逻辑单测，VM 内无法运行，见 DTOTests 头）
//
//  覆盖计划 §2.2 错误码 → 系统错误语义映射表全行，
//  以及 DaemonClient 的退避/信封合成逻辑。
//

import XCTest

final class ErrorMappingTests: XCTestCase {

    func testSystemErrorKindMappingTable() {
        let table: [(FPErrorCode, FPSystemErrorKind)] = [
            (.notFound, .noSuchItem),
            (.alreadyExists, .itemAlreadyExists),
            (.authExpired, .notAuthenticated),
            (.daemonOffline, .serverUnreachable),
            (.rateLimited, .serverUnreachable),
            (.busy, .serverUnreachable),
            (.quotaExceeded, .insufficientQuota),
            (.diskFull, .insufficientQuota),
            (.anchorExpired, .syncAnchorExpired),
            (.pageExpired, .pageExpired),
            (.conflict, .cannotSynchronize),
            (.tooLarge, .cannotSynchronize),
            (.readOnlyNative, .cannotSynchronize),
            (.proExpired, .cannotSynchronize),
            (.invalidName, .cannotSynchronize),
            (.badRequest, .cannotSynchronize),
            (.versionMismatch, .cannotSynchronize),
            (.internal, .cannotSynchronize),
            (.unknown("whatever"), .cannotSynchronize),
        ]
        for (code, expected) in table {
            let error = FPError(code: code, message: "x")
            XCTAssertEqual(error.systemErrorKind, expected,
                           "code=\(code.rawValue)")
        }
    }

    // 错误码 rawValue 与计划 §2.2 表逐字一致（daemon 按字符串对）。
    func testErrorCodeRawValues() {
        XCTAssertEqual(FPErrorCode.notFound.rawValue, "not_found")
        XCTAssertEqual(FPErrorCode.alreadyExists.rawValue, "already_exists")
        XCTAssertEqual(FPErrorCode.authExpired.rawValue, "auth_expired")
        XCTAssertEqual(FPErrorCode.daemonOffline.rawValue, "daemon_offline")
        XCTAssertEqual(FPErrorCode.rateLimited.rawValue, "rate_limited")
        XCTAssertEqual(FPErrorCode.quotaExceeded.rawValue, "quota_exceeded")
        XCTAssertEqual(FPErrorCode.diskFull.rawValue, "disk_full")
        XCTAssertEqual(FPErrorCode.tooLarge.rawValue, "too_large")
        XCTAssertEqual(FPErrorCode.readOnlyNative.rawValue, "read_only_native")
        XCTAssertEqual(FPErrorCode.proExpired.rawValue, "pro_expired")
        XCTAssertEqual(FPErrorCode.invalidName.rawValue, "invalid_name")
        XCTAssertEqual(FPErrorCode.anchorExpired.rawValue, "anchor_expired")
        XCTAssertEqual(FPErrorCode.pageExpired.rawValue, "page_expired")
        XCTAssertEqual(FPErrorCode.busy.rawValue, "busy")
        XCTAssertEqual(FPErrorCode.badRequest.rawValue, "bad_request")
        XCTAssertEqual(FPErrorCode.internal.rawValue, "internal")
    }

    // 退避表 1s/4s/15s（计划 §2.4）。
    func testRetryDelayTable() {
        let busy = FPError(code: .busy, message: "x", retryable: true)
        XCTAssertEqual(DaemonClient.retryDelay(for: busy, attempt: 0), 1)
        XCTAssertEqual(DaemonClient.retryDelay(for: busy, attempt: 1), 4)
        XCTAssertEqual(DaemonClient.retryDelay(for: busy, attempt: 2), 15)
    }

    // rate_limited 按 retryAfterSec，不叠加自己的退避；封顶 60s。
    func testRetryDelayRateLimited() {
        let limited = FPError(code: .rateLimited, message: "x",
                              retryable: true, retryAfterSec: 30)
        XCTAssertEqual(DaemonClient.retryDelay(for: limited, attempt: 0), 30)
        let huge = FPError(code: .rateLimited, message: "x",
                           retryable: true, retryAfterSec: 3600)
        XCTAssertEqual(DaemonClient.retryDelay(for: huge, attempt: 0), 60)
        let missing = FPError(code: .rateLimited, message: "x",
                              retryable: true, retryAfterSec: nil)
        XCTAssertEqual(DaemonClient.retryDelay(for: missing, attempt: 1), 4)
    }

    // 非 2xx 无信封时按状态码合成（daemon 旧版本/代理层错误兜底）。
    func testErrorSynthesisFromStatus() {
        XCTAssertEqual(DaemonClient.error(from: Data(), httpStatus: 401).code,
                       .authExpired)
        XCTAssertEqual(DaemonClient.error(from: Data(), httpStatus: 404).code,
                       .notFound)
        XCTAssertEqual(DaemonClient.error(from: Data(), httpStatus: 409).code,
                       .alreadyExists)
        let limited = DaemonClient.error(from: Data(), httpStatus: 429)
        XCTAssertEqual(limited.code, .rateLimited)
        XCTAssertTrue(limited.retryable)
        let busy = DaemonClient.error(from: Data(), httpStatus: 503)
        XCTAssertEqual(busy.code, .busy)
        XCTAssertTrue(busy.retryable)
        XCTAssertFalse(DaemonClient.error(from: Data(), httpStatus: 400).retryable)
    }

    // 有信封时信封为准，状态码只作记录。
    func testErrorEnvelopeWinsOverStatus() {
        let json = #"{"error":{"code":"pro_expired","message":"订阅已过期","retryable":false}}"#
        let error = DaemonClient.error(from: Data(json.utf8), httpStatus: 403)
        XCTAssertEqual(error.code, .proExpired)
        XCTAssertEqual(error.httpStatus, 403)
        XCTAssertFalse(error.retryable)
    }

    func testPathEscape() {
        XCTAssertEqual(DaemonClient.pathEscape("abc-123"), "abc-123")
        XCTAssertEqual(DaemonClient.pathEscape("a/b"), "a%2Fb")
        XCTAssertEqual(DaemonClient.pathEscape("a b"), "a%20b")
    }
}
