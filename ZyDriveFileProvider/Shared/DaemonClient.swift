//
//  DaemonClient.swift
//  ZyDriveFileProvider（Shared：扩展与小助手共用）
//
//  扩展与 Go daemon 之间的控制面：带鉴权的回环 HTTP，只传元数据
//  与指令，文件字节走暂存文件（架构 §2.3 数据面分离）。
//  本文件是扩展唯一能发起网络请求的地方；扩展内无云 API 地址、
//  无 OAuth、无云 token（架构 §3.1 铁律 2）。
//
//  约定（计划 §2.1/§2.4）：
//  - Authorization: Bearer <每 domain 回环 token>，health 也要鉴权
//  - 每请求带 X-Request-Id（UUID），daemon 日志与错误响应原样回带
//  - POST 带 Idempotency-Key（调用方生成、重试复用，daemon 去重 24h）
//  - 元数据类超时扩展侧 35s（daemon 侧 30s）
//  - 仅 retryable 错误重试，退避 1s/4s/15s（最多重试 3 次）；
//    rate_limited 按响应 retryAfterSec 等待，不叠加自己的退避
//  - 错误信封统一解成 FPError 抛出；连接失败合成 daemon_offline
//
//  待 Mac 核实：沙箱扩展连 127.0.0.1 回环 HTTP 是否被拦
//  （架构 §2.4；被拦则改 XPC broker 中转，线路契约不变）。
//

import Foundation
import os.log

/// 日志：只记错误码与请求 ID，不记文件名/token（计划 §12.1）。
/// subsystem 用扩展 bundle id。
public let fpLog = OSLog(subsystem: FPConstants.extensionBundleIdentifier,
                         category: "fpapi")

public final class DaemonClient: @unchecked Sendable {
    public let domainId: String
    private let descriptor: Descriptor
    private let token: String
    private let session: URLSession

    /// 元数据类请求超时（计划 §2.1：扩展侧 35s）。
    public static let metadataTimeout: TimeInterval = 35

    /// 重试退避表（计划 §2.4）。rate_limited 不用这张表。
    static let retryDelays: [TimeInterval] = [1, 4, 15]

    public init(descriptor: Descriptor, domain: DescriptorDomain,
                session: URLSession? = nil) {
        self.descriptor = descriptor
        self.domainId = domain.domainId
        self.token = domain.token
        if let session {
            self.session = session
        } else {
            let config = URLSessionConfiguration.ephemeral
            config.timeoutIntervalForRequest = Self.metadataTimeout
            config.timeoutIntervalForResource = Self.metadataTimeout + 5
            // 回环请求不走系统代理，避免代理设置把 127.0.0.1 劫走。
            // 待 Mac 核实：沙箱内 connectionProxyDictionary 置空是否生效。
            config.connectionProxyDictionary = [:]
            config.requestCachePolicy = .reloadIgnoringLocalCacheData
            self.session = URLSession(configuration: config)
        }
    }

    /// 无状态入口：每次调用前重读描述符（架构 §3.1 铁律 1）。
    /// 扩展的每个系统回调都应现造一个 client，不长期持有。
    public static func make(domainId: String) throws -> DaemonClient {
        let (descriptor, domain) = try DescriptorLoader.load(domainId: domainId)
        return DaemonClient(descriptor: descriptor, domain: domain)
    }

    public var stagingDirURL: URL { descriptor.stagingDirURL }
    public var displayName: String {
        descriptor.domain(domainId)?.displayName ?? ""
    }

    // MARK: - 接口（路径与任务书/计划 §2 对齐）

    /// GET /fp/v1/health，并校验协议兼容（计划 §2.1）。
    public func health() async throws -> Health {
        let health: Health = try await get(path: "/fp/v1/health")
        if let proto = health.protocolVersion,
           proto != FPConstants.protocolVersion {
            throw FPError.versionMismatch(
                "daemon protocol=\(proto)，扩展支持 \(FPConstants.protocolVersion)")
        }
        if let minProto = health.minProtocol,
           FPConstants.protocolVersion < minProto {
            throw FPError.versionMismatch(
                "daemon 要求扩展 protocol>=\(minProto)，当前 \(FPConstants.protocolVersion)")
        }
        return health
    }

    /// GET /fp/v1/domains（只回本 token 对应 domain，计划 §2.5）。
    public func domains() async throws -> [DomainInfo] {
        // 信封与裸数组都认，待 daemon 定稿后收紧为一种。
        do {
            let wrapped: DomainsResponse = try await get(path: "/fp/v1/domains")
            return wrapped.domains
        } catch let error as FPError where error.code == .internal {
            let bare: [DomainInfo] = try await get(path: "/fp/v1/domains")
            return bare
        }
    }

    /// GET /fp/v1/{domain}/root
    public func root() async throws -> FPItem {
        try await get(path: domainPath("/root"))
    }

    /// GET /fp/v1/{domain}/children?parentId=&pageToken=
    /// parentId 为 "" 表示根。pageToken 原样传回，不解析（计划 §2.3）。
    public func children(parentId: String,
                         pageToken: String?) async throws -> ChildrenPage {
        var query = [URLQueryItem(name: "parentId", value: parentId)]
        if let pageToken, !pageToken.isEmpty {
            query.append(URLQueryItem(name: "pageToken", value: pageToken))
        }
        return try await get(path: domainPath("/children"), query: query)
    }

    /// GET /fp/v1/{domain}/item?id=
    public func item(id: String) async throws -> FPItem {
        try await get(path: domainPath("/item"),
                      query: [URLQueryItem(name: "id", value: id)])
    }

    /// GET /fp/v1/{domain}/changes?anchor=
    /// anchor 为 nil/空 = 从现在开始、不重放历史（架构 §5.3）。
    /// pageToken 仅当 daemon 对 changes 分页时使用。
    public func changes(anchor: String?,
                        pageToken: String? = nil) async throws -> ChangesPage {
        var query: [URLQueryItem] = []
        if let anchor, !anchor.isEmpty {
            query.append(URLQueryItem(name: "anchor", value: anchor))
        }
        if let pageToken, !pageToken.isEmpty {
            query.append(URLQueryItem(name: "pageToken", value: pageToken))
        }
        return try await get(path: domainPath("/changes"), query: query)
    }

    /// POST /fp/v1/{domain}/download {id} → 立即返回任务（计划 §2.4）。
    public func startDownload(id: String,
                              idempotencyKey: String) async throws -> TaskInfo {
        try await post(path: domainPath("/download"),
                       body: DownloadRequest(id: id),
                       idempotencyKey: idempotencyKey)
    }

    /// POST /fp/v1/{domain}/upload。调用方须先把本地文件硬链接/复制到
    /// stagingDir 下 stagingRelPath 处（见 Staging.swift）。
    public func startUpload(_ request: UploadRequest,
                            idempotencyKey: String) async throws -> TaskInfo {
        try await post(path: domainPath("/upload"),
                       body: request,
                       idempotencyKey: idempotencyKey)
    }

    /// POST /fp/v1/{domain}/mkdir {parentId,name}
    /// 结果幂等：同名文件夹已存在返回已有条目（计划 §2.5）。
    public func mkdir(parentId: String, name: String,
                      idempotencyKey: String) async throws -> FPItem {
        try await post(path: domainPath("/mkdir"),
                       body: MkdirRequest(parentId: parentId, name: name),
                       idempotencyKey: idempotencyKey)
    }

    /// POST /fp/v1/{domain}/rename {id,newName,newParentId}
    public func rename(id: String, newName: String?, newParentId: String?,
                       idempotencyKey: String) async throws -> FPItem {
        try await post(path: domainPath("/rename"),
                       body: RenameRequest(id: id, newName: newName,
                                           newParentId: newParentId),
                       idempotencyKey: idempotencyKey)
    }

    /// POST /fp/v1/{domain}/delete {id}。结果幂等：已删返回成功。
    /// 进回收站还是永久删除由 daemon 按 Caps 决定（架构 §6.5）。
    public func delete(id: String,
                       idempotencyKey: String) async throws {
        let _: OKResponse = try await post(
            path: domainPath("/delete"),
            body: DeleteRequest(id: id),
            idempotencyKey: idempotencyKey)
    }

    /// GET /fp/v1/{domain}/tasks/{taskId}
    public func task(taskId: String) async throws -> TaskInfo {
        try await get(path: domainPath("/tasks/\(Self.pathEscape(taskId))"))
    }

    /// POST /fp/v1/{domain}/tasks/{taskId}/ack
    /// 扩展确认物化完成，daemon 删暂存；重复 ack 返回成功（计划 §2.5）。
    public func ackTask(taskId: String) async throws {
        let _: OKResponse = try await post(
            path: domainPath("/tasks/\(Self.pathEscape(taskId))/ack"),
            body: OKResponse(),
            idempotencyKey: nil)
    }

    /// POST /fp/v1/{domain}/refresh：触发发现器立即跑一轮。
    public func refresh() async throws {
        let _: OKResponse = try await post(
            path: domainPath("/refresh"),
            body: OKResponse(),
            idempotencyKey: nil)
    }

    /// GET /fp/v1/{domain}/thumbnail?id= → 图片字节。
    /// 无缩略图能力的盘 daemon 回 404（not_found），不重试（计划 §2.5）。
    public func thumbnail(id: String) async throws -> Data {
        try await sendData(path: domainPath("/thumbnail"),
                           query: [URLQueryItem(name: "id", value: id)])
    }

    // MARK: - 传输层

    private func domainPath(_ suffix: String) -> String {
        "/fp/v1/\(Self.pathEscape(domainId))\(suffix)"
    }

    /// 路径段转义（domainId/taskId 是 UUID 形状，仍按不可信输入处理）。
    static func pathEscape(_ segment: String) -> String {
        segment.addingPercentEncoding(
            withAllowedCharacters: .alphanumerics.union(
                CharacterSet(charactersIn: "-._~"))) ?? segment
    }

    private func makeURL(path: String, query: [URLQueryItem]) -> URL? {
        var components = URLComponents()
        components.scheme = "http"
        components.host = "127.0.0.1"
        components.port = descriptor.port
        components.percentEncodedPath = path
        if !query.isEmpty { components.queryItems = query }
        return components.url
    }

    private func get<T: Decodable>(path: String,
                                   query: [URLQueryItem] = []) async throws -> T {
        let data = try await sendData(path: path, query: query)
        return try Self.decode(T.self, from: data)
    }

    private func post<Body: Encodable, T: Decodable>(
        path: String, body: Body, idempotencyKey: String?
    ) async throws -> T {
        let bodyData: Data
        do {
            bodyData = try JSONEncoder().encode(body)
        } catch {
            throw FPError(code: .internal, message: "请求编码失败", retryable: false)
        }
        let data = try await sendData(path: path, method: "POST",
                                      body: bodyData,
                                      idempotencyKey: idempotencyKey)
        // ack/refresh/delete 等可能回空体：按空 JSON 对象解。
        if data.isEmpty {
            return try Self.decode(T.self, from: Data("{}".utf8))
        }
        return try Self.decode(T.self, from: data)
    }

    private static func decode<T: Decodable>(_ type: T.Type,
                                             from data: Data) throws -> T {
        do {
            return try JSONDecoder().decode(T.self, from: data)
        } catch {
            // 解码失败是协议对不上的信号，按 internal 处理并记日志；
            // 不把原始响应体写进日志（可能含文件名，计划 §12.1）。
            os_log("fpapi decode failed type=%{public}@",
                   log: fpLog, type: .error, String(describing: T.self))
            throw FPError(code: .internal,
                          message: "ZyDrive 返回了无法识别的数据，请重试",
                          retryable: true)
        }
    }

    /// 发请求并处理重试/错误信封，返回成功响应体。
    /// 重试复用同一 Idempotency-Key（daemon 去重）；X-Request-Id
    /// 每次尝试新生成，方便在 daemon 日志里区分尝试次数。
    private func sendData(path: String, query: [URLQueryItem] = [],
                          method: String = "GET", body: Data? = nil,
                          idempotencyKey: String? = nil) async throws -> Data {
        guard let url = makeURL(path: path, query: query) else {
            throw FPError(code: .internal, message: "请求地址无效", retryable: false)
        }

        var attempt = 0
        while true {
            try Task.checkCancellation()
            var request = URLRequest(url: url)
            request.httpMethod = method
            request.timeoutInterval = Self.metadataTimeout
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
            request.setValue(UUID().uuidString, forHTTPHeaderField: "X-Request-Id")
            request.setValue("application/json", forHTTPHeaderField: "Accept")
            if let idempotencyKey {
                request.setValue(idempotencyKey, forHTTPHeaderField: "Idempotency-Key")
            }
            if let body {
                request.httpBody = body
                request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            }

            do {
                let (data, response) = try await session.data(for: request)
                guard let http = response as? HTTPURLResponse else {
                    throw FPError(code: .internal,
                                  message: "ZyDrive 返回了无法识别的响应",
                                  retryable: true)
                }
                if (200...299).contains(http.statusCode) {
                    return data
                }
                throw Self.error(from: data, httpStatus: http.statusCode)
            } catch let error as FPError {
                guard error.retryable, attempt < Self.retryDelays.count else {
                    os_log("fpapi failed code=%{public}@ status=%{public}@ attempt=%{public}@",
                           log: fpLog, type: .error,
                           error.code.rawValue,
                           String(error.httpStatus ?? -1), String(attempt))
                    throw error
                }
                let delay = Self.retryDelay(for: error, attempt: attempt)
                attempt += 1
                try await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            } catch is CancellationError {
                throw CancellationError()
            } catch let urlError as URLError where urlError.code == .cancelled {
                throw CancellationError()
            } catch {
                // 连接被拒/超时/断网：daemon 不在或刚退出。
                // 合成 daemon_offline（retryable），走同一套退避；
                // 退避耗尽后 Finder 报「请打开 ZyDrive」（计划 §12.2）。
                let error = FPError.daemonOffline()
                guard attempt < Self.retryDelays.count else { throw error }
                let delay = Self.retryDelays[attempt]
                attempt += 1
                try await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            }
        }
    }

    /// 退避时长：rate_limited 按 retryAfterSec（封顶 60s 防 daemon
    /// 给出离谱值把 Finder 挂死），其余按 1s/4s/15s 表。
    static func retryDelay(for error: FPError, attempt: Int) -> TimeInterval {
        if error.code == .rateLimited, let after = error.retryAfterSec {
            return min(max(after, 0), 60)
        }
        return retryDelays[min(attempt, retryDelays.count - 1)]
    }

    /// 非 2xx 响应 → FPError。优先解错误信封；解不出按状态码合成。
    static func error(from data: Data, httpStatus: Int) -> FPError {
        if let envelope = try? JSONDecoder().decode(FPErrorEnvelope.self, from: data) {
            return FPError(body: envelope.error, httpStatus: httpStatus)
        }
        switch httpStatus {
        case 401:
            return FPError(code: .authExpired,
                           message: "授权已过期，请在 ZyDrive 设置里重新授权",
                           retryable: false, httpStatus: httpStatus)
        case 404:
            return FPError(code: .notFound, message: "文件已不存在",
                           retryable: false, httpStatus: httpStatus)
        case 409:
            return FPError(code: .alreadyExists, message: "已有同名文件",
                           retryable: false, httpStatus: httpStatus)
        case 429:
            return FPError(code: .rateLimited,
                           message: "操作太频繁，稍后会自动重试",
                           retryable: true, httpStatus: httpStatus)
        case 503:
            return FPError(code: .busy, message: "ZyDrive 正忙，稍后重试",
                           retryable: true, httpStatus: httpStatus)
        default:
            return FPError(code: .internal,
                           message: "操作失败，请重试",
                           retryable: httpStatus >= 500,
                           httpStatus: httpStatus)
        }
    }
}
