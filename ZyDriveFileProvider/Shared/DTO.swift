//
//  DTO.swift
//  ZyDriveFileProvider（Shared：扩展与小助手共用）
//
//  fpapi 协议 DTO，与实施计划 §2.6 的 JSON 对齐（camelCase 字段名，
//  Swift 属性名与 JSON 键同名，不做 CodingKeys 改名，唯 Descriptor 的
//  `protocol` 是 Swift 关键字，见 Descriptor.swift）。
//
//  铁律（架构 §3.1）：本文件只有协议形状，没有任何云 API 地址、
//  OAuth 逻辑或云 token。`id` 永远是 daemon 发的代理 ID，驱动 ref
//  不出 daemon（架构 §3.2/§5.5）。
//
//  未知字段一律忽略（Codable 默认行为），向前兼容（计划 §2.5）。
//

import Foundation

// MARK: - 条目

/// daemon 与扩展之间的条目模型（计划 §2.6）。
/// 时间字段保留 RFC3339 原文字符串，解析失败不拖垮整批枚举；
/// 需要 Date 时用 `modTimeDate` / `createdAtDate`。
public struct FPItem: Codable, Equatable, Sendable {
    /// ZyDrive 代理 ID（持久 UUID）；根条目为 `root:<domainId>`（计划 §2.5）。
    public var id: String
    /// 父目录代理 ID；根的子项为 ""（空串）。
    public var parentId: String
    /// 显示名（Google 原生文档为导出名带扩展名，架构 §6.2）。
    public var name: String
    public var isDir: Bool
    /// 字节数；目录或未知为 -1（与 fp_items 表约定一致，架构 §5.5）。
    public var size: Int64
    /// RFC3339 UTC，如 "2026-12-17T08:00:00Z"；可为空串。
    public var modTime: String
    /// 内容哈希（驱动能提供时）；不可信哈希的盘 daemon 应留空。
    public var hash: String?
    /// 哈希种类：sha1 / md5 / content_hash / etag …（计划 §2.6）。
    public var hashKind: String?
    public var mime: String?
    /// 远端版本号 / ETag / rev，条件写与 itemVersion 的依据；无则空/缺失。
    public var version: String?
    /// 只读条目（Google 原生文档、Pro 过期降级等由 daemon 标，计划 §6.4）。
    public var readOnly: Bool
    /// 墓碑标记：changes 里 deleted=true 的条目走 didDeleteItems（计划 §5）。
    public var deleted: Bool
    /// 架构 §3.2 的 FPItem 含 createdAt，计划 §2.6 示例未列；
    /// 这里可选接收，daemon 不发也不报错。待 daemon 侧确认是否发。
    public var createdAt: String?

    public init(
        id: String, parentId: String, name: String, isDir: Bool,
        size: Int64 = -1, modTime: String = "", hash: String? = nil,
        hashKind: String? = nil, mime: String? = nil, version: String? = nil,
        readOnly: Bool = false, deleted: Bool = false, createdAt: String? = nil
    ) {
        self.id = id
        self.parentId = parentId
        self.name = name
        self.isDir = isDir
        self.size = size
        self.modTime = modTime
        self.hash = hash
        self.hashKind = hashKind
        self.mime = mime
        self.version = version
        self.readOnly = readOnly
        self.deleted = deleted
        self.createdAt = createdAt
    }

    // daemon 可能省略 readOnly/deleted/size/modTime，给缺省值兜底，
    // 避免一个字段缺失整页枚举失败。
    private enum CodingKeys: String, CodingKey {
        case id, parentId, name, isDir, size, modTime, hash, hashKind
        case mime, version, readOnly, deleted, createdAt
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        parentId = try c.decodeIfPresent(String.self, forKey: .parentId) ?? ""
        name = try c.decode(String.self, forKey: .name)
        isDir = try c.decodeIfPresent(Bool.self, forKey: .isDir) ?? false
        size = try c.decodeIfPresent(Int64.self, forKey: .size) ?? -1
        modTime = try c.decodeIfPresent(String.self, forKey: .modTime) ?? ""
        hash = try c.decodeIfPresent(String.self, forKey: .hash)
        hashKind = try c.decodeIfPresent(String.self, forKey: .hashKind)
        mime = try c.decodeIfPresent(String.self, forKey: .mime)
        version = try c.decodeIfPresent(String.self, forKey: .version)
        readOnly = try c.decodeIfPresent(Bool.self, forKey: .readOnly) ?? false
        deleted = try c.decodeIfPresent(Bool.self, forKey: .deleted) ?? false
        createdAt = try c.decodeIfPresent(String.self, forKey: .createdAt)
    }

    /// 是否为根条目（计划 §2.5：根代理 ID 固定 `root:<domainId>`）。
    public var isRoot: Bool { id.hasPrefix("root:") }

    public var modTimeDate: Date? { FPRFC3339.parse(modTime) }
    public var createdAtDate: Date? { createdAt.flatMap(FPRFC3339.parse) }
}

/// RFC3339 解析：兼容带/不带小数秒。ISO8601DateFormatter 非线程安全，
/// 每次新建（枚举量级下开销可接受；真机若成瓶颈再改缓存+锁）。
public enum FPRFC3339 {
    public static func parse(_ s: String) -> Date? {
        guard !s.isEmpty else { return nil }
        let withFraction = ISO8601DateFormatter()
        withFraction.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let d = withFraction.date(from: s) { return d }
        let plain = ISO8601DateFormatter()
        plain.formatOptions = [.withInternetDateTime]
        return plain.date(from: s)
    }

    public static func string(from date: Date) -> String {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        return f.string(from: date)
    }
}

// MARK: - 分页 / 变化

/// GET children 响应（计划 §2.6）。nextPageToken 为不透明字符串，
/// 扩展只原样传回，不解析（计划 §2.3）。
public struct ChildrenPage: Codable, Equatable, Sendable {
    public var items: [FPItem]
    public var nextPageToken: String?
    /// 浏览缓存命中时 daemon 标 true（计划 §2.5），仅供日志。
    public var cached: Bool?

    public init(items: [FPItem], nextPageToken: String? = nil, cached: Bool? = nil) {
        self.items = items
        self.nextPageToken = nextPageToken
        self.cached = cached
    }
}

/// GET changes 响应。items 含 deleted 墓碑；newAnchor 推进到日志尾
/// 而非最后一条返回项（计划 §2.5）。nextPageToken 若 daemon 分页返回
/// 才有，扩展内部循环取完再向系统 finish（见 Enumerator.swift）。
public struct ChangesPage: Codable, Equatable, Sendable {
    public var items: [FPItem]
    public var newAnchor: String
    public var nextPageToken: String?
    public var cached: Bool?

    public init(items: [FPItem], newAnchor: String,
                nextPageToken: String? = nil, cached: Bool? = nil) {
        self.items = items
        self.newAnchor = newAnchor
        self.nextPageToken = nextPageToken
        self.cached = cached
    }

    private enum CodingKeys: String, CodingKey {
        case items, newAnchor, nextPageToken, cached
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        items = try c.decodeIfPresent([FPItem].self, forKey: .items) ?? []
        // newAnchor 缺失时退化为空串，调用方按「锚点不变」处理，
        // 不把整批变化丢掉。
        newAnchor = try c.decodeIfPresent(String.self, forKey: .newAnchor) ?? ""
        nextPageToken = try c.decodeIfPresent(String.self, forKey: .nextPageToken)
        cached = try c.decodeIfPresent(Bool.self, forKey: .cached)
    }
}

// MARK: - 长任务（download / upload，计划 §2.4）

public enum FPTaskState: String, Codable, Equatable, Sendable {
    case running
    case done
    case failed
}

/// POST download/upload 的立即响应与 GET tasks/{taskId} 的轮询响应共用。
public struct TaskInfo: Codable, Equatable, Sendable {
    public var taskId: String
    public var state: FPTaskState
    public var bytesDone: Int64
    public var bytesTotal: Int64
    /// 下载完成时 .done 文件相对 stagingDir 的路径，
    /// 形如 `staging/<domainId>/<taskId>.done`（计划 §4.1）。
    /// 扩展拼绝对 URL 前必须校验落在 stagingDir 内（见 Staging.swift）。
    public var stagingPath: String?
    /// 上传哈希未变被跳过时 daemon 标 true（计划 §2.5），仅供日志核对。
    public var skipped: Bool?
    /// 上传/下载完成后的最新条目（daemon 若回带）。计划 §2.6 未定此字段，
    /// 扩展在缺失时自行 GET item 补齐；待 daemon 侧确认是否回带。
    public var item: FPItem?
    /// state=failed 时的错误信封体。
    public var error: FPErrorBody?

    public init(taskId: String, state: FPTaskState, bytesDone: Int64 = 0,
                bytesTotal: Int64 = -1, stagingPath: String? = nil,
                skipped: Bool? = nil, item: FPItem? = nil,
                error: FPErrorBody? = nil) {
        self.taskId = taskId
        self.state = state
        self.bytesDone = bytesDone
        self.bytesTotal = bytesTotal
        self.stagingPath = stagingPath
        self.skipped = skipped
        self.item = item
        self.error = error
    }

    private enum CodingKeys: String, CodingKey {
        case taskId, state, bytesDone, bytesTotal, stagingPath, skipped, item, error
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        taskId = try c.decode(String.self, forKey: .taskId)
        state = try c.decode(FPTaskState.self, forKey: .state)
        bytesDone = try c.decodeIfPresent(Int64.self, forKey: .bytesDone) ?? 0
        bytesTotal = try c.decodeIfPresent(Int64.self, forKey: .bytesTotal) ?? -1
        stagingPath = try c.decodeIfPresent(String.self, forKey: .stagingPath)
        skipped = try c.decodeIfPresent(Bool.self, forKey: .skipped)
        item = try c.decodeIfPresent(FPItem.self, forKey: .item)
        error = try c.decodeIfPresent(FPErrorBody.self, forKey: .error)
    }
}

// MARK: - health / domains

/// GET /fp/v1/health 响应（计划 §2.1）：扩展启动先比对协议版本，
/// 不兼容报「版本不匹配」，不硬闯。
public struct Health: Codable, Equatable, Sendable {
    public var ok: Bool
    /// daemon 版本字符串（人读）。
    public var version: String?
    /// daemon 协议号。JSON 键 `protocol` 是 Swift 关键字，属性改名映射。
    public var protocolVersion: Int?
    /// daemon 能接受的最低扩展协议号。
    public var minProtocol: Int?

    private enum CodingKeys: String, CodingKey {
        case ok, version, minProtocol
        case protocolVersion = "protocol"
    }

    public init(ok: Bool, version: String? = nil,
                protocolVersion: Int? = nil, minProtocol: Int? = nil) {
        self.ok = ok
        self.version = version
        self.protocolVersion = protocolVersion
        self.minProtocol = minProtocol
    }
}

/// GET /fp/v1/domains 的单条（架构 §3.2）。daemon 只回本 token 对应
/// domain 的状态，不枚举其他 domain（计划 §2.5）。
public struct DomainInfo: Codable, Equatable, Sendable {
    public var domainId: String
    public var mountId: String?
    public var displayName: String?
    public var provider: String?
    /// 状态机状态词（计划 §6.1：off/enabling/on/auth_expired/…）。
    public var status: String?

    public init(domainId: String, mountId: String? = nil,
                displayName: String? = nil, provider: String? = nil,
                status: String? = nil) {
        self.domainId = domainId
        self.mountId = mountId
        self.displayName = displayName
        self.provider = provider
        self.status = status
    }
}

/// domains 响应信封。daemon 若直接回裸数组，DaemonClient 会回退解码
/// `[DomainInfo]`，两种都认（待 daemon 侧定稿后收紧）。
public struct DomainsResponse: Codable, Equatable, Sendable {
    public var domains: [DomainInfo]
    public init(domains: [DomainInfo]) { self.domains = domains }
}

/// 无业务体的成功响应（ack / refresh 等）。daemon 可能回 `{}` 或
/// `{"ok":true}`，都认。
public struct OKResponse: Codable, Equatable, Sendable {
    public var ok: Bool?
    public init(ok: Bool? = nil) { self.ok = ok }
}

// MARK: - 请求体

public struct DownloadRequest: Codable, Equatable, Sendable {
    public var id: String
    public init(id: String) { self.id = id }
}

/// 上传暂存文件的入区方式（计划 §4.2），供 daemon 日志与 M0 统计
/// 各条路的可用性。daemon 侧只把 linkMode 当字符串收下、不校验
/// 取值（internal/fpapi UploadRequest.LinkMode 无 switch），新值
/// clone 不需要 daemon 改动。
/// - clone：APFS clonefile，写时复制隔离，上传中本地副本被原地
///   改写不影响暂存文件（首选）。
/// - copy：整份复制，同样隔离，只是占空间/耗时（clone 不可用时）。
/// - hardlink：与本地副本同一 inode，上传中原地改写会传出撕裂
///   内容；仅在 clone 与 copy 都失败时兜底，且扩展会打 error
///   日志明示降级，不静默。
public enum FPLinkMode: String, Codable, Equatable, Sendable {
    case clone
    case hardlink
    case copy
}

/// POST upload 请求体。新建文件传 parentId+name，改已有文件传 id。
/// stagingRelPath 是相对描述符 stagingDir 的路径
/// `staging/<domainId>/<uuid>.part`（扩展先把本地文件 clone/复制/
/// 硬链接到 stagingDir 下该位置，见 Staging.swift）；daemon 侧必须按计划 §4.4
/// 校验路径落在暂存区内，不信任扩展传来的路径。
public struct UploadRequest: Codable, Equatable, Sendable {
    public var id: String?
    public var parentId: String?
    public var name: String?
    public var stagingRelPath: String
    public var size: Int64
    /// 本地文件修改时间，RFC3339 UTC。
    public var mtime: String
    /// 物化时记下的远端 version（条件写依据，架构 §6.4）；
    /// 新建文件或无 version 时为空串/缺失。
    public var baseVersion: String?
    public var linkMode: FPLinkMode

    public init(id: String? = nil, parentId: String? = nil, name: String? = nil,
                stagingRelPath: String, size: Int64, mtime: String,
                baseVersion: String? = nil, linkMode: FPLinkMode) {
        self.id = id
        self.parentId = parentId
        self.name = name
        self.stagingRelPath = stagingRelPath
        self.size = size
        self.mtime = mtime
        self.baseVersion = baseVersion
        self.linkMode = linkMode
    }
}

public struct MkdirRequest: Codable, Equatable, Sendable {
    /// 父目录代理 ID；根下新建为 ""。
    public var parentId: String
    public var name: String
    public init(parentId: String, name: String) {
        self.parentId = parentId
        self.name = name
    }
}

/// 改名/移动：newName 与 newParentId 至少给一个；newParentId 为 ""
/// 表示移到根。代理 ID 不变（架构 §5.5）。
public struct RenameRequest: Codable, Equatable, Sendable {
    public var id: String
    public var newName: String?
    public var newParentId: String?
    public init(id: String, newName: String? = nil, newParentId: String? = nil) {
        self.id = id
        self.newName = newName
        self.newParentId = newParentId
    }
}

public struct DeleteRequest: Codable, Equatable, Sendable {
    public var id: String
    public init(id: String) { self.id = id }
}

// MARK: - 错误信封与错误码（计划 §2.2）

/// daemon 错误码。未知码不解码失败：落到 `.unknown(原文)`，
/// 保证 daemon 新增错误码时旧扩展不崩。
public enum FPErrorCode: Equatable, Sendable {
    case notFound           // not_found 404
    case alreadyExists      // already_exists 409
    case conflict           // conflict 409 条件写失败，daemon 应已走冲突副本
    case authExpired        // auth_expired 401
    case daemonOffline      // daemon_offline 连接失败（扩展本地合成）
    case rateLimited        // rate_limited 429
    case quotaExceeded      // quota_exceeded 507 云空间不足
    case diskFull           // disk_full 507 本地磁盘不足
    case tooLarge           // too_large 413
    case readOnlyNative     // read_only_native 403 Google 原生文档保存
    case proExpired         // pro_expired 403 Pro 过期只读降级
    case invalidName        // invalid_name 400
    case anchorExpired      // anchor_expired 410
    case pageExpired        // page_expired 410
    case busy               // busy 503 并发超限
    case badRequest         // bad_request 400 开发期参数错误（计划 §2.5）
    case versionMismatch    // version_mismatch 协议不兼容（扩展本地合成）
    case `internal`         // internal 500
    case unknown(String)

    public init(rawValue: String) {
        switch rawValue {
        case "not_found": self = .notFound
        case "already_exists": self = .alreadyExists
        case "conflict": self = .conflict
        case "auth_expired": self = .authExpired
        case "daemon_offline": self = .daemonOffline
        case "rate_limited": self = .rateLimited
        case "quota_exceeded": self = .quotaExceeded
        case "disk_full": self = .diskFull
        case "too_large": self = .tooLarge
        case "read_only_native": self = .readOnlyNative
        case "pro_expired": self = .proExpired
        case "invalid_name": self = .invalidName
        case "anchor_expired": self = .anchorExpired
        case "page_expired": self = .pageExpired
        case "busy": self = .busy
        case "bad_request": self = .badRequest
        case "version_mismatch": self = .versionMismatch
        case "internal": self = .internal
        default: self = .unknown(rawValue)
        }
    }

    public var rawValue: String {
        switch self {
        case .notFound: return "not_found"
        case .alreadyExists: return "already_exists"
        case .conflict: return "conflict"
        case .authExpired: return "auth_expired"
        case .daemonOffline: return "daemon_offline"
        case .rateLimited: return "rate_limited"
        case .quotaExceeded: return "quota_exceeded"
        case .diskFull: return "disk_full"
        case .tooLarge: return "too_large"
        case .readOnlyNative: return "read_only_native"
        case .proExpired: return "pro_expired"
        case .invalidName: return "invalid_name"
        case .anchorExpired: return "anchor_expired"
        case .pageExpired: return "page_expired"
        case .busy: return "busy"
        case .badRequest: return "bad_request"
        case .versionMismatch: return "version_mismatch"
        case .internal: return "internal"
        case .unknown(let s): return s
        }
    }
}

extension FPErrorCode: Codable {
    public init(from decoder: Decoder) throws {
        let raw = try decoder.singleValueContainer().decode(String.self)
        self.init(rawValue: raw)
    }

    public func encode(to encoder: Encoder) throws {
        var c = encoder.singleValueContainer()
        try c.encode(rawValue)
    }
}

/// 错误信封体：`{"error":{code,message,retryable,requestId,retryAfterSec}}`
/// 的内层。message 是 daemon 给的人话文案（计划 §12.2），不含 token/堆栈。
public struct FPErrorBody: Codable, Equatable, Sendable {
    public var code: FPErrorCode
    public var message: String
    public var retryable: Bool
    public var requestId: String?
    /// rate_limited 时 daemon 要求等待的秒数（计划 §2.4）。
    public var retryAfterSec: Double?

    public init(code: FPErrorCode, message: String, retryable: Bool,
                requestId: String? = nil, retryAfterSec: Double? = nil) {
        self.code = code
        self.message = message
        self.retryable = retryable
        self.requestId = requestId
        self.retryAfterSec = retryAfterSec
    }

    private enum CodingKeys: String, CodingKey {
        case code, message, retryable, requestId, retryAfterSec
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        code = try c.decodeIfPresent(FPErrorCode.self, forKey: .code) ?? .internal
        message = try c.decodeIfPresent(String.self, forKey: .message) ?? ""
        retryable = try c.decodeIfPresent(Bool.self, forKey: .retryable) ?? false
        requestId = try c.decodeIfPresent(String.self, forKey: .requestId)
        retryAfterSec = try c.decodeIfPresent(Double.self, forKey: .retryAfterSec)
    }
}

/// 错误信封外层。
public struct FPErrorEnvelope: Codable, Equatable, Sendable {
    public var error: FPErrorBody
    public init(error: FPErrorBody) { self.error = error }
}

/// 扩展内部统一错误类型：DaemonClient 一切失败都抛它，
/// Extension/Enumerator 再映射成 NSFileProviderError 交系统。
public struct FPError: Error, Equatable, Sendable {
    public var code: FPErrorCode
    public var message: String
    public var retryable: Bool
    public var requestId: String?
    public var retryAfterSec: Double?
    /// HTTP 状态码；本地合成错误（连接失败/描述符缺失）为 nil。
    public var httpStatus: Int?

    public init(code: FPErrorCode, message: String, retryable: Bool = false,
                requestId: String? = nil, retryAfterSec: Double? = nil,
                httpStatus: Int? = nil) {
        self.code = code
        self.message = message
        self.retryable = retryable
        self.requestId = requestId
        self.retryAfterSec = retryAfterSec
        self.httpStatus = httpStatus
    }

    public init(body: FPErrorBody, httpStatus: Int? = nil) {
        self.init(code: body.code, message: body.message,
                  retryable: body.retryable, requestId: body.requestId,
                  retryAfterSec: body.retryAfterSec, httpStatus: httpStatus)
    }

    /// daemon 不在（描述符读不到 / 连接被拒）：文案按计划 §12.2，
    /// 不要误导用户去重新授权（架构 §3.1 铁律 3）。
    public static func daemonOffline(_ detail: String = "") -> FPError {
        FPError(code: .daemonOffline,
                message: "无法连接 ZyDrive，请打开 ZyDrive 应用后重试"
                    + (detail.isEmpty ? "" : "（\(detail)）"),
                retryable: true)
    }

    public static func versionMismatch(_ detail: String) -> FPError {
        FPError(code: .versionMismatch,
                message: "ZyDrive 应用与挂载组件版本不匹配，请更新应用（\(detail)）",
                retryable: false)
    }
}

extension FPError: LocalizedError {
    public var errorDescription: String? { message }
}

// MARK: - 错误码 → 系统错误语义（纯逻辑，可单测）

/// 与 NSFileProviderError.Code 一一对应的语义枚举。放在 Shared 做纯
/// 逻辑映射（单测覆盖），Extension 侧再转成真正的
/// NSFileProviderError。确切枚举名待 Mac 核实（计划附录待核实 #5：
/// 以 SDK 头文件为准），见 Extension.swift 的转换函数。
public enum FPSystemErrorKind: Equatable, Sendable {
    case noSuchItem
    case itemAlreadyExists
    case notAuthenticated
    case serverUnreachable
    case insufficientQuota
    case syncAnchorExpired
    case pageExpired
    case cannotSynchronize
}

public extension FPError {
    /// 计划 §2.2 映射表。conflict 正常不应直接报错（daemon 走冲突
    /// 副本流程）；真冒出来时按 cannotSynchronize 交系统标未同步。
    var systemErrorKind: FPSystemErrorKind {
        switch code {
        case .notFound:
            return .noSuchItem
        case .alreadyExists:
            return .itemAlreadyExists
        case .authExpired:
            return .notAuthenticated
        case .daemonOffline, .rateLimited, .busy:
            return .serverUnreachable
        case .quotaExceeded, .diskFull:
            return .insufficientQuota
        case .anchorExpired:
            return .syncAnchorExpired
        case .pageExpired:
            return .pageExpired
        case .conflict, .tooLarge, .readOnlyNative, .proExpired,
             .invalidName, .badRequest, .versionMismatch, .internal,
             .unknown:
            return .cannotSynchronize
        }
    }
}
