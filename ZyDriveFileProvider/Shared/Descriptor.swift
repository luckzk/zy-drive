//
//  Descriptor.swift
//  ZyDriveFileProvider（Shared：扩展与小助手共用）
//
//  描述符：daemon 启动时写入、扩展每次调用前重读的 JSON
//  （架构 §2.5 无状态铁律）。内容只有回环端口、暂存目录与
//  domain 列表；回环 token 直接放在描述符内（回退阶梯①，
//  架构 §8.3：无付费账号时共享 Keychain 可能不可用，描述符文件
//  0600 权限保护）。云盘凭证永远不进描述符。
//
//  落点顺序（回退阶梯）：
//    ① App Group 容器 group.com.luckzk.zy-drive 下 descriptor.json
//    ② 扩展自身沙箱容器 Documents/descriptor.json
//  两处都读不到 → 抛 daemonOffline（Finder 里报「请打开 ZyDrive」）。
//

import Foundation

public enum FPConstants {
    /// App Group 标识。待 Mac 核实：无 provisioning profile 时
    /// containerURL 是否返回非 nil、容器是否真共享（架构 §8.3 清单第 5 项）。
    public static let appGroupIdentifier = "group.com.luckzk.zy-drive"

    /// 扩展 bundle id（阶梯②容器路径由系统按它派生，不写死路径）。
    public static let extensionBundleIdentifier = "com.luckzk.zy-drive.fileprovider"

    /// 本扩展实现的 fpapi 协议号（计划 §2.1）。
    public static let protocolVersion = 1

    public static let descriptorFileName = "descriptor.json"
}

/// 描述符里的一条 domain 记录。token 是每 domain 一个的回环
/// Bearer token，只证明「调用者是本机 ZyDrive 扩展」，
/// 不代表任何云盘身份（架构 §7.4）。
public struct DescriptorDomain: Codable, Equatable, Sendable {
    public var domainId: String
    public var mountId: String
    public var displayName: String
    public var token: String

    public init(domainId: String, mountId: String,
                displayName: String, token: String) {
        self.domainId = domainId
        self.mountId = mountId
        self.displayName = displayName
        self.token = token
    }

    private enum CodingKeys: String, CodingKey {
        case domainId, mountId, displayName, token
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        domainId = try c.decode(String.self, forKey: .domainId)
        mountId = try c.decodeIfPresent(String.self, forKey: .mountId) ?? ""
        displayName = try c.decodeIfPresent(String.self, forKey: .displayName) ?? ""
        token = try c.decodeIfPresent(String.self, forKey: .token) ?? ""
    }
}

/// 描述符全文：
/// {"protocol":1,"port":54321,"stagingDir":"/…/Group Containers/…",
///  "domains":[{"domainId":"…","mountId":"…","displayName":"…","token":"…"}]}
/// stagingDir 是绝对路径，暂存文件在其下 staging/<domainId>/…
/// （计划 §4.1 布局；阶梯②时 stagingDir 指向扩展容器内目录）。
public struct Descriptor: Codable, Equatable, Sendable {
    /// JSON 键 `protocol`（Swift 关键字，属性改名）。
    public var protocolVersion: Int
    /// daemon 回环 HTTP 端口（127.0.0.1 临时端口，每次启动可变）。
    public var port: Int
    /// 暂存根目录绝对路径。
    public var stagingDir: String
    public var domains: [DescriptorDomain]

    private enum CodingKeys: String, CodingKey {
        case port, stagingDir, domains
        case protocolVersion = "protocol"
    }

    public init(protocolVersion: Int, port: Int,
                stagingDir: String, domains: [DescriptorDomain]) {
        self.protocolVersion = protocolVersion
        self.port = port
        self.stagingDir = stagingDir
        self.domains = domains
    }

    public func domain(_ domainId: String) -> DescriptorDomain? {
        domains.first { $0.domainId == domainId }
    }

    public var stagingDirURL: URL {
        URL(fileURLWithPath: stagingDir, isDirectory: true)
    }

    /// 结构校验：端口范围、stagingDir 必须绝对路径、协议号兼容。
    /// 校验不过按 daemon 不可用/版本不匹配报错，不拿坏描述符硬闯。
    public func validate() throws {
        guard protocolVersion == FPConstants.protocolVersion else {
            throw FPError.versionMismatch(
                "描述符 protocol=\(protocolVersion)，扩展支持 \(FPConstants.protocolVersion)")
        }
        guard (1...65535).contains(port) else {
            throw FPError.daemonOffline("描述符端口无效：\(port)")
        }
        guard stagingDir.hasPrefix("/") else {
            throw FPError.daemonOffline("描述符 stagingDir 不是绝对路径")
        }
    }
}

/// 描述符读取器。无状态：每次 load() 都重新读文件，
/// 不缓存（daemon 重启换端口后扩展自动跟上，计划 WP-08）。
public enum DescriptorLoader {

    /// 候选落点，按阶梯顺序。App Group 容器拿不到（nil）时
    /// 直接落到阶梯②，不报错——那正是阶梯②存在的意义。
    public static func candidateURLs(
        fileManager: FileManager = .default
    ) -> [URL] {
        var urls: [URL] = []
        // 阶梯①：App Group 共享容器。
        // 待 Mac 核实：自签无 profile 时此处是否返回 nil（架构 §8.3）。
        if let group = fileManager.containerURL(
            forSecurityApplicationGroupIdentifier: FPConstants.appGroupIdentifier) {
            urls.append(group.appendingPathComponent(FPConstants.descriptorFileName))
        }
        // 阶梯②：扩展自身沙箱容器 Documents。
        // 沙箱下 .documentDirectory 即 ~/Library/Containers/<bundle id>/Data/Documents。
        // 小助手进程里读到的是小助手自己的容器——小助手不靠它找描述符，
        // 此回退只对扩展进程有意义。
        if let docs = fileManager.urls(for: .documentDirectory,
                                       in: .userDomainMask).first {
            urls.append(docs.appendingPathComponent(FPConstants.descriptorFileName))
        }
        return urls
    }

    /// 从候选落点依次读，第一个读到且解析成功的为准。
    /// 全部失败抛 daemonOffline。解析失败不静默跳到下一落点假装没事：
    /// 第一处文件存在但坏了，说明 daemon 写了一半或版本对不上，
    /// 继续试第二处（可能是旧副本）只会更难查——但阶梯切换期两处
    /// 可能并存，故仍继续试，最后把首个错误细节带进报错文案。
    public static func load(
        from urls: [URL] = DescriptorLoader.candidateURLs()
    ) throws -> Descriptor {
        var firstProblem: String?
        for url in urls {
            guard let data = try? Data(contentsOf: url) else { continue }
            do {
                let descriptor = try JSONDecoder().decode(Descriptor.self, from: data)
                try descriptor.validate()
                return descriptor
            } catch let error as FPError {
                // 版本不匹配是确定性结论，不再试其他落点。
                if error.code == .versionMismatch { throw error }
                if firstProblem == nil { firstProblem = error.message }
            } catch {
                if firstProblem == nil {
                    firstProblem = "描述符解析失败（\(url.lastPathComponent)）"
                }
            }
        }
        throw FPError.daemonOffline(firstProblem ?? "描述符不存在，ZyDrive 可能未运行")
    }

    /// 读描述符并取出指定 domain 的记录；domain 不在描述符里
    /// （开关已关/描述符未更新）同样按 daemonOffline 报错，
    /// 不误报授权问题。
    public static func load(
        domainId: String,
        from urls: [URL] = DescriptorLoader.candidateURLs()
    ) throws -> (descriptor: Descriptor, domain: DescriptorDomain) {
        let descriptor = try load(from: urls)
        guard let domain = descriptor.domain(domainId) else {
            throw FPError.daemonOffline("描述符里没有这个网盘的记录")
        }
        guard !domain.token.isEmpty else {
            throw FPError.daemonOffline("描述符里缺少回环 token")
        }
        return (descriptor, domain)
    }
}
