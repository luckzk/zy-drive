//
//  DescriptorTests.swift
//  ZyDriveFileProvider Tests（纯逻辑单测，VM 内无法运行，见 DTOTests 头）
//
//  描述符解析与落点阶梯（架构 §8.3 阶梯①②）。
//

import XCTest

final class DescriptorTests: XCTestCase {

    private func writeTemp(_ contents: String) throws -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("fp-descriptor-\(UUID().uuidString).json")
        try contents.write(to: url, atomically: true, encoding: .utf8)
        addTeardownBlock { try? FileManager.default.removeItem(at: url) }
        return url
    }

    private var validJSON: String {
        """
        {"protocol":1,"port":54321,
         "stagingDir":"/Users/x/Library/Group Containers/group.com.luckzk.zy-drive",
         "domains":[{"domainId":"d1","mountId":"m1",
                     "displayName":"工作","token":"tok-1"}]}
        """
    }

    func testParseValidDescriptor() throws {
        let url = try writeTemp(validJSON)
        let descriptor = try DescriptorLoader.load(from: [url])
        XCTAssertEqual(descriptor.protocolVersion, 1)
        XCTAssertEqual(descriptor.port, 54321)
        XCTAssertEqual(descriptor.domains.count, 1)
        XCTAssertEqual(descriptor.domain("d1")?.token, "tok-1")
        XCTAssertNil(descriptor.domain("nope"))
    }

    func testLoadDomain() throws {
        let url = try writeTemp(validJSON)
        let (descriptor, domain) = try DescriptorLoader.load(
            domainId: "d1", from: [url])
        XCTAssertEqual(descriptor.port, 54321)
        XCTAssertEqual(domain.displayName, "工作")
    }

    // 阶梯：第一处不存在时落到第二处。
    func testFallbackToSecondCandidate() throws {
        let missing = FileManager.default.temporaryDirectory
            .appendingPathComponent("fp-missing-\(UUID().uuidString).json")
        let url = try writeTemp(validJSON)
        let descriptor = try DescriptorLoader.load(from: [missing, url])
        XCTAssertEqual(descriptor.port, 54321)
    }

    // 多份副本取 writtenAt 最新：组容器里写不进时留下的旧
    // 副本（旧端口/旧暂存根、无 writtenAt）不能遮蔽扩展
    // 容器里的新副本，哪怕旧副本排在候选第一位。
    func testNewestDescriptorCopyWins() throws {
        let stale = try writeTemp(validJSON) // 无 writtenAt，port 54321
        let fresh = try writeTemp("""
        {"protocol":1,"port":60001,"writtenAt":1766534400000000000,
         "stagingDir":"/Users/x/Library/Containers/com.luckzk.zy-drive.fileprovider/Data",
         "domains":[{"domainId":"d1","mountId":"m1",
                     "displayName":"工作","token":"tok-1"}]}
        """)
        let descriptor = try DescriptorLoader.load(from: [stale, fresh])
        XCTAssertEqual(descriptor.port, 60001)
        // 顺序反过来结论不变。
        let reversed = try DescriptorLoader.load(from: [fresh, stale])
        XCTAssertEqual(reversed.port, 60001)
    }

    // 两处都读不到 → daemon_offline（不是授权错误）。
    func testMissingDescriptorIsDaemonOffline() {
        let missing = FileManager.default.temporaryDirectory
            .appendingPathComponent("fp-missing-\(UUID().uuidString).json")
        XCTAssertThrowsError(try DescriptorLoader.load(from: [missing])) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    func testCorruptDescriptorIsDaemonOffline() throws {
        let url = try writeTemp("{not json")
        XCTAssertThrowsError(try DescriptorLoader.load(from: [url])) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    // 协议号不兼容是确定性结论，报 version_mismatch 不硬闯。
    func testProtocolMismatch() throws {
        let url = try writeTemp(
            #"{"protocol":99,"port":1,"stagingDir":"/tmp","domains":[]}"#)
        XCTAssertThrowsError(try DescriptorLoader.load(from: [url])) { error in
            XCTAssertEqual((error as? FPError)?.code, .versionMismatch)
        }
    }

    func testInvalidPortRejected() throws {
        let url = try writeTemp(
            #"{"protocol":1,"port":0,"stagingDir":"/tmp","domains":[]}"#)
        XCTAssertThrowsError(try DescriptorLoader.load(from: [url])) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    func testRelativeStagingDirRejected() throws {
        let url = try writeTemp(
            #"{"protocol":1,"port":1234,"stagingDir":"relative/path","domains":[]}"#)
        XCTAssertThrowsError(try DescriptorLoader.load(from: [url])) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    // domain 不在描述符里 / token 为空 → daemon_offline。
    func testUnknownDomain() throws {
        let url = try writeTemp(validJSON)
        XCTAssertThrowsError(
            try DescriptorLoader.load(domainId: "nope", from: [url])
        ) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    // 审计项 7：关最后一个挂载写的 "domains":null 必须解码
    // 为空列表，且新副本胜出——不能回退组容器旧副本继续
    // 服务已关的挂载。
    func testNullDomainsDecodesEmptyAndNewestWins() throws {
        let stale = try writeTemp(validJSON) // 含 d1，无 writtenAt
        let fresh = try writeTemp("""
        {"protocol":1,"port":60001,"writtenAt":1766534400000000000,
         "stagingDir":"/tmp","domains":null}
        """)
        let descriptor = try DescriptorLoader.load(from: [stale, fresh])
        XCTAssertEqual(descriptor.port, 60001)
        XCTAssertTrue(descriptor.domains.isEmpty)
        XCTAssertThrowsError(
            try DescriptorLoader.load(domainId: "d1", from: [stale, fresh])
        ) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    // 新副本损坏（writtenAt 更新但解码失败）同样不回退旧副本。
    func testCorruptNewestCopyDoesNotFallBack() throws {
        let stale = try writeTemp(validJSON)
        let corrupt = try writeTemp(
            #"{"protocol":1,"port":"bad","writtenAt":1766534400000000000,"stagingDir":"/tmp","domains":[]}"#)
        XCTAssertThrowsError(
            try DescriptorLoader.load(from: [stale, corrupt])
        ) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
        XCTAssertThrowsError(
            try DescriptorLoader.load(from: [corrupt, stale])
        ) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }

    func testEmptyTokenRejected() throws {
        let json = """
        {"protocol":1,"port":1234,"stagingDir":"/tmp",
         "domains":[{"domainId":"d1","mountId":"m1","displayName":"x","token":""}]}
        """
        let url = try writeTemp(json)
        XCTAssertThrowsError(
            try DescriptorLoader.load(domainId: "d1", from: [url])
        ) { error in
            XCTAssertEqual((error as? FPError)?.code, .daemonOffline)
        }
    }
}
