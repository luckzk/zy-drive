//
//  Progress.swift
//  ZyDriveFileProvider（扩展 target）
//
//  长任务轮询 → NSProgress 报告（计划 §2.4/§5）：download/upload
//  的 POST 立即返回 taskId，扩展轮询 GET tasks/{taskId}
//  （50ms 起、退避到 2s），把 bytesDone/bytesTotal 写进系统
//  给的 Progress，Finder 显示下载/上传进度。
//
//  取消：Progress.cancellationHandler 由 Extension.swift 接到
//  Task 取消上，本文件轮询时检查取消并抛 CancellationError。
//  待 daemon 补 cancel 端点：目前协议里没有「放弃任务」接口，
//  取消后 daemon 侧任务会自己跑完/超时清扫（计划 §3.3），
//  扩展不拿 ack 冒充取消（ack 语义是物化完成删暂存）。
//

import Foundation

public enum TaskProgress {

    /// 轮询间隔序列：50ms 起翻倍封顶 2s。小文件 daemon
    /// 几百毫秒就下完，500ms 起步等于给每次打开垫半秒
    /// 地板（2026-12-29 真机「首次连接慢」）；50/100/200/
    /// 400/800ms 后封顶 2s，大文件轮询量与原来同量级。
    static func pollInterval(step: Int) -> TimeInterval {
        min(0.05 * pow(2.0, Double(step)), 2.0)
    }

    /// 轮询任务直到终态。done 返回最终 TaskInfo；
    /// failed 抛任务携带的 FPError（无信封时合成 internal）。
    /// progress 可为 nil（不需要向系统报告时）。
    /// 无字节进展上限：daemon 侧有停滞看门狗（下载 120s），
    /// 这里是兜底——daemon 任务若 wedged 在 running，扩展
    /// 不能无限轮询让 Finder 永远显示「下载中」
    /// （2026-12-24 真机反馈）。
    static let noProgressLimit: TimeInterval = 300

    public static func waitForTask(
        client: DaemonClient,
        taskId: String,
        progress: Progress?
    ) async throws -> TaskInfo {
        var step = 0
        var lastBytes: Int64 = -1
        var lastProgressAt = Date()
        while true {
            try Task.checkCancellation()
            if progress?.isCancelled == true { throw CancellationError() }

            let info = try await client.task(taskId: taskId)
            report(info, to: progress)
            if info.bytesDone != lastBytes {
                lastBytes = info.bytesDone
                lastProgressAt = Date()
            } else if info.state == .running,
                      Date().timeIntervalSince(lastProgressAt) > noProgressLimit {
                // waitForTask serves uploads too; keep the
                // wording direction-neutral (2026-12-25 audit:
                // a stalled save reported「下载」).
                throw FPError(code: .internal,
                              message: "传输长时间无进展，请重试",
                              retryable: true)
            }

            switch info.state {
            case .done:
                return info
            case .failed:
                if let body = info.error {
                    throw FPError(body: body)
                }
                throw FPError(code: .internal,
                              message: "操作失败，请重试", retryable: true)
            case .running:
                let interval = pollInterval(step: step)
                step += 1
                try await Task.sleep(
                    nanoseconds: UInt64(interval * 1_000_000_000))
            }
        }
    }

    /// 把字节进度写进 Progress。bytesTotal 未知（-1/0）时只报
    /// 已完成量、总量保持 1，Finder 显示为不确定进度；
    /// 待 Mac 核实 Progress 总量中途变更时 Finder 的显示行为。
    static func report(_ info: TaskInfo, to progress: Progress?) {
        guard let progress else { return }
        if info.bytesTotal > 0 {
            progress.totalUnitCount = info.bytesTotal
            progress.completedUnitCount = min(info.bytesDone, info.bytesTotal)
        } else if info.state == .done {
            progress.totalUnitCount = max(progress.totalUnitCount, 1)
            progress.completedUnitCount = progress.totalUnitCount
        }
    }

    /// 系统回调要立即返回的 Progress 占位：总量先给 1，
    /// 轮询拿到 bytesTotal 后再改真值。
    public static func makeProgress() -> Progress {
        Progress(totalUnitCount: 1)
    }
}
