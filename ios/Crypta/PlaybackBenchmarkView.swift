import Foundation
import SwiftUI
import UIKit

// MARK: - Benchmark configuration & result models

enum BenchmarkCacheMode: String, CaseIterable, Identifiable {
    case clearBlocks = "cold_cache"
    case fullCold = "cold_full"
    case keepCache = "keep_cache"

    var id: String { rawValue }

    var title: String {
        switch self {
        case .clearBlocks: return "冷启动（清缓存，保连接）"
        case .fullCold: return "完全冷启动（清缓存 + 断连接）"
        case .keepCache: return "不清缓存（首轮冷，后续热复播）"
        }
    }

    var shortTitle: String {
        switch self {
        case .clearBlocks: return "冷启动"
        case .fullCold: return "完全冷启动"
        case .keepCache: return "保留缓存"
        }
    }
}

struct BenchmarkConfig {
    var rounds: Int = 3
    var videoLimit: Int = 3
    var intervalSeconds: Int = 3
    var holdSeconds: Int = 5
    var testSeek: Bool = true
    var cacheMode: BenchmarkCacheMode = .clearBlocks
    var muteAudio: Bool = true
    var clearLogsFirst: Bool = true
}

struct BenchmarkSample: Identifiable {
    let id = UUID()
    let round: Int
    let videoIndex: Int // 1-based anonymous index
    let displayName: String
    let safeExt: String
    let sizeBytes: Int64
    let sid: String
    let engine: String
    let ttffMs: Int?
    let seekMs: Int?
    let stalls: Int
    let stallMs: Int
    let fallbackReason: String?
    let status: String // "ok", "timeout", "failed", "canceled"
}

struct BenchmarkStats {
    let count: Int
    let minMs: Int
    let p50Ms: Int
    let avgMs: Int
    let p90Ms: Int
    let maxMs: Int

    init?(values: [Int]) {
        guard !values.isEmpty else { return nil }
        let sorted = values.sorted()
        self.count = sorted.count
        self.minMs = sorted.first ?? 0
        self.maxMs = sorted.last ?? 0
        let sum = sorted.reduce(0, +)
        self.avgMs = Int((Double(sum) / Double(sorted.count)).rounded())
        self.p50Ms = Self.percentile(sorted, 0.50)
        self.p90Ms = Self.percentile(sorted, 0.90)
    }

    private static func percentile(_ sorted: [Int], _ p: Double) -> Int {
        guard !sorted.isEmpty else { return 0 }
        let idx = Int(ceil(Double(sorted.count) * p)) - 1
        return sorted[min(max(idx, 0), sorted.count - 1)]
    }
}

// MARK: - Benchmark runner

@MainActor
final class PlaybackBenchmarkRunner: ObservableObject {
    let player = Player()

    @Published var isRunning = false
    @Published var currentRound = 0
    @Published var totalRounds = 0
    @Published var currentVideoIdx = 0
    @Published var totalVideosInRound = 0
    @Published var currentVideoName = ""
    @Published var phaseText = "就绪"
    @Published var samples: [BenchmarkSample] = []
    @Published var lastRunConfig: BenchmarkConfig?
    @Published var finishedAt: Date?

    private var runTask: Task<Void, Never>?

    var completedCases: Int { samples.count }
    var totalPlannedCases: Int { max(0, totalRounds * totalVideosInRound) }

    var ttffStats: BenchmarkStats? {
        BenchmarkStats(values: samples.compactMap { $0.status == "ok" ? $0.ttffMs : nil })
    }

    var seekStats: BenchmarkStats? {
        BenchmarkStats(values: samples.compactMap { $0.status == "ok" ? $0.seekMs : nil })
    }

    var totalStalls: Int {
        samples.reduce(0) { $0 + $1.stalls }
    }

    var totalStallMs: Int {
        samples.reduce(0) { $0 + $1.stallMs }
    }

    func start(videos: [Item], config: BenchmarkConfig, api: API) {
        stop()
        let active = Array(videos.prefix(max(1, config.videoLimit)))
        guard !active.isEmpty else { return }

        isRunning = true
        samples = []
        lastRunConfig = config
        finishedAt = nil
        currentRound = 0
        totalRounds = config.rounds
        currentVideoIdx = 0
        totalVideosInRound = active.count
        currentVideoName = ""
        phaseText = "准备中..."

        UIApplication.shared.isIdleTimerDisabled = true

        runTask = Task { [weak self] in
            guard let self else { return }
            defer {
                self.player.stop()
                self.isRunning = false
                self.finishedAt = Date()
                UIApplication.shared.isIdleTimerDisabled = false
            }

            // Give SwiftUI one layout pass to mount VideoSurface and attach
            // AVPlayerLayer / VLC drawable before the first playback starts.
            try? await Task.sleep(nanoseconds: 150_000_000)
            if Task.isCancelled { return }

            if config.clearLogsFirst {
                self.phaseText = "清空旧日志..."
                await PlaybackLog.shared.clear(api: api)
            }

            PlaybackLog.shared.record("bench.start", [
                ("rounds", "\(config.rounds)"),
                ("videos", "\(active.count)"),
                ("interval_s", "\(config.intervalSeconds)"),
                ("hold_s", "\(config.holdSeconds)"),
                ("seek", "\(config.testSeek)"),
                ("cache_mode", config.cacheMode.rawValue),
                ("muted", "\(config.muteAudio)")
            ])

            let totalCases = config.rounds * active.count
            var caseNo = 0

            outer: for round in 1...config.rounds {
                if Task.isCancelled { break outer }
                self.currentRound = round

                for (idx, item) in active.enumerated() {
                    if Task.isCancelled { break outer }
                    caseNo += 1
                    self.currentVideoIdx = idx + 1
                    self.currentVideoName = item.name

                    let sample = await self.runOneCase(
                        round: round,
                        videoIndex: idx + 1,
                        item: item,
                        config: config,
                        api: api
                    )
                    self.samples.append(sample)

                    if Task.isCancelled { break outer }

                    if caseNo < totalCases && config.intervalSeconds > 0 {
                        for remaining in stride(from: config.intervalSeconds, through: 1, by: -1) {
                            if Task.isCancelled { break outer }
                            self.phaseText = "间隔等待 \(remaining)s..."
                            try? await Task.sleep(nanoseconds: 1_000_000_000)
                        }
                    }
                }
            }

            let okCount = self.samples.filter { $0.status == "ok" }.count
            let failCount = self.samples.count - okCount
            var doneFields: [(String, String)] = [
                ("cases", "\(self.samples.count)"),
                ("ok", "\(okCount)"),
                ("fail", "\(failCount)"),
                ("stalls", "\(self.totalStalls)"),
                ("stall_ms", "\(self.totalStallMs)"),
                ("canceled", "\(Task.isCancelled)")
            ]
            if let t = self.ttffStats {
                doneFields.append(("ttff_p50_ms", "\(t.p50Ms)"))
                doneFields.append(("ttff_p90_ms", "\(t.p90Ms)"))
                doneFields.append(("ttff_avg_ms", "\(t.avgMs)"))
            }
            if let s = self.seekStats {
                doneFields.append(("seek_p50_ms", "\(s.p50Ms)"))
                doneFields.append(("seek_p90_ms", "\(s.p90Ms)"))
            }
            PlaybackLog.shared.record("bench.done", doneFields)
            self.phaseText = Task.isCancelled ? "已手动停止" : "测试完成"
        }
    }

    func stop() {
        runTask?.cancel()
        runTask = nil
        player.stop()
        if isRunning {
            isRunning = false
            phaseText = "已手动停止"
            UIApplication.shared.isIdleTimerDisabled = false
        }
    }

    private func runOneCase(
        round: Int,
        videoIndex: Int,
        item: Item,
        config: BenchmarkConfig,
        api: API
    ) async -> BenchmarkSample {
        let sid = PlaybackLog.shared.newSessionID()
        let safeExt = PlaybackLog.shared.safeExt(item.name)
        let ext = (item.name as NSString).pathExtension.lowercased()
        let preferNative = ["mp4", "m4v", "mov", "mp3", "m4a", "aac", "wav"].contains(ext)

        if config.cacheMode != .keepCache {
            phaseText = config.cacheMode == .fullCold ? "清理缓存并断开连接..." : "清理播放缓存..."
            try? await api.clearPlaybackCache(closeConns: config.cacheMode == .fullCold, sid: sid)
            try? await Task.sleep(nanoseconds: 150_000_000)
        }

        if Task.isCancelled {
            return BenchmarkSample(
                round: round, videoIndex: videoIndex, displayName: item.name,
                safeExt: safeExt, sizeBytes: item.size, sid: sid,
                engine: preferNative ? "av" : "vlc", ttffMs: nil, seekMs: nil,
                stalls: 0, stallMs: 0, fallbackReason: nil, status: "canceled"
            )
        }

        PlaybackLog.shared.record("bench.case_start", sid: sid, [
            ("round", "\(round)"),
            ("video", "V\(videoIndex)"),
            ("ext", safeExt),
            ("size_bytes", "\(item.size)"),
            ("cache_mode", config.cacheMode.rawValue)
        ])
        PlaybackLog.shared.record("player.tap", sid: sid, [
            ("ext", safeExt),
            ("size_bytes", "\(item.size)"),
            ("prefer", preferNative ? "av" : "vlc"),
            ("bench", "true")
        ])

        phaseText = "加载首帧..."
        player.muted = config.muteAudio
        let url = api.fileURL(item.path, sid: sid)
        let openAt = CFAbsoluteTimeGetCurrent()
        player.open(url, sid: sid, preferNative: preferNative, isVideo: true)

        // Wait for first frame (up to 25s).
        let ffTimeout: TimeInterval = 25.0
        var status = "ok"
        while !Task.isCancelled {
            if player.firstFrameReady {
                break
            }
            if player.failed {
                status = "failed"
                break
            }
            if CFAbsoluteTimeGetCurrent() - openAt >= ffTimeout {
                status = "timeout"
                break
            }
            try? await Task.sleep(nanoseconds: 50_000_000)
        }
        if Task.isCancelled {
            status = "canceled"
        }

        let ttffMs: Int?
        if status == "ok" {
            ttffMs = player.firstFrameTTFFMs ?? Int(((CFAbsoluteTimeGetCurrent() - openAt) * 1000).rounded())
        } else {
            ttffMs = nil
        }

        var seekMs: Int?
        if status == "ok" && config.holdSeconds > 0 {
            let holdStart = CFAbsoluteTimeGetCurrent()
            if config.testSeek && config.holdSeconds >= 2 {
                phaseText = "首帧完成，稳定播放中..."
                let preSeekDeadline = CFAbsoluteTimeGetCurrent() + 2.0
                while !Task.isCancelled && CFAbsoluteTimeGetCurrent() < preSeekDeadline {
                    if player.durationSeconds > 5 && CFAbsoluteTimeGetCurrent() - holdStart >= 1.2 {
                        break
                    }
                    try? await Task.sleep(nanoseconds: 100_000_000)
                }

                if !Task.isCancelled && player.durationSeconds > 5 {
                    phaseText = "测试 Seek (50%)..."
                    let seekAt = CFAbsoluteTimeGetCurrent()
                    player.seek(to: 0.5)
                    let seekTimeout: TimeInterval = 15.0
                    while !Task.isCancelled {
                        if let ms = player.lastSeekMs {
                            seekMs = ms
                            break
                        }
                        if player.failed || CFAbsoluteTimeGetCurrent() - seekAt >= seekTimeout {
                            break
                        }
                        try? await Task.sleep(nanoseconds: 50_000_000)
                    }
                }
            }

            // Hold for the remaining configured duration (at least 1s post-seek if seek ran).
            let minPostSeek: TimeInterval = seekMs != nil ? 1.0 : 0.0
            let postSeekStart = CFAbsoluteTimeGetCurrent()
            phaseText = "持续播放观测卡顿..."
            while !Task.isCancelled {
                let totalHeld = CFAbsoluteTimeGetCurrent() - holdStart
                let postSeekHeld = CFAbsoluteTimeGetCurrent() - postSeekStart
                if totalHeld >= Double(config.holdSeconds) && postSeekHeld >= minPostSeek {
                    break
                }
                if player.failed {
                    break
                }
                try? await Task.sleep(nanoseconds: 100_000_000)
            }
        }

        let engine = player.engineKind.rawValue
        let fallback = player.fallbackReason
        player.stop()
        let stalls = player.stallCount
        let stallMs = player.stallTotalMs

        var doneFields: [(String, String)] = [
            ("round", "\(round)"),
            ("video", "V\(videoIndex)"),
            ("engine", engine),
            ("status", status),
            ("stalls", "\(stalls)"),
            ("stall_ms", "\(stallMs)")
        ]
        if let ttffMs { doneFields.append(("ttff_ms", "\(ttffMs)")) }
        if let seekMs { doneFields.append(("seek_ms", "\(seekMs)")) }
        if let fallback { doneFields.append(("fallback", fallback)) }
        PlaybackLog.shared.record("bench.case_done", sid: sid, doneFields)

        return BenchmarkSample(
            round: round,
            videoIndex: videoIndex,
            displayName: item.name,
            safeExt: safeExt,
            sizeBytes: item.size,
            sid: sid,
            engine: engine,
            ttffMs: ttffMs,
            seekMs: seekMs,
            stalls: stalls,
            stallMs: stallMs,
            fallbackReason: fallback,
            status: status
        )
    }

    /// Generates an anonymized baseline summary header safe to prepend to exported logs.
    func summaryReportText() -> String {
        guard let cfg = lastRunConfig, !samples.isEmpty else { return "" }
        let ok = samples.filter { $0.status == "ok" }.count
        var lines: [String] = [
            "# === Benchmark Baseline Summary (filenames anonymized as V1..Vn) ===",
            "# config: rounds=\(cfg.rounds) videos=\(totalVideosInRound) interval_s=\(cfg.intervalSeconds) hold_s=\(cfg.holdSeconds) seek=\(cfg.testSeek) cache_mode=\(cfg.cacheMode.rawValue) muted=\(cfg.muteAudio)",
            "# cases: total=\(samples.count) ok=\(ok) fail=\(samples.count - ok) stalls=\(totalStalls) stall_ms=\(totalStallMs)"
        ]
        if let t = ttffStats {
            lines.append("# ttff_ms: min=\(t.minMs) p50=\(t.p50Ms) avg=\(t.avgMs) p90=\(t.p90Ms) max=\(t.maxMs) (n=\(t.count))")
        }
        if let s = seekStats {
            lines.append("# seek_ms: min=\(s.minMs) p50=\(s.p50Ms) avg=\(s.avgMs) p90=\(s.p90Ms) max=\(s.maxMs) (n=\(s.count))")
        }
        lines.append("# per_case:")
        for s in samples {
            let mb = String(format: "%.1fMB", Double(s.sizeBytes) / 1_048_576.0)
            let ttff = s.ttffMs.map { "\($0)ms" } ?? "-"
            let seek = s.seekMs.map { "\($0)ms" } ?? "-"
            let fb = s.fallbackReason.map { " fallback=\($0)" } ?? ""
            lines.append("#   R\(s.round) V\(s.videoIndex) \(s.safeExt) \(mb) sid=\(s.sid) engine=\(s.engine) status=\(s.status) ttff=\(ttff) seek=\(seek) stalls=\(s.stalls)(\(s.stallMs)ms)\(fb)")
        }
        lines.append("# === Raw Trace Log ===")
        return lines.joined(separator: "\n")
    }
}

// MARK: - Benchmark main screen

private struct BenchmarkExportFile: Identifiable {
    let id = UUID()
    let url: URL
}

private struct BenchmarkLiveHeader: View {
    @ObservedObject var runner: PlaybackBenchmarkRunner
    @ObservedObject var player: Player

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            ZStack {
                Color.black
                VideoSurface(
                    player: player,
                    engineKind: player.engineKind,
                    videoAspect: player.videoAspect
                )
                if runner.isRunning && player.buffering {
                    ProgressView().tint(.white)
                } else if !runner.isRunning {
                    Text(runner.phaseText)
                        .font(.caption)
                        .foregroundStyle(.white.opacity(0.85))
                        .padding(.horizontal, 10)
                        .padding(.vertical, 5)
                        .background(.black.opacity(0.6), in: Capsule())
                }
            }
            .frame(height: 168)
            .clipShape(RoundedRectangle(cornerRadius: 10))

            if runner.totalPlannedCases > 0 {
                ProgressView(
                    value: Double(runner.completedCases),
                    total: Double(max(1, runner.totalPlannedCases))
                )
            }

            HStack {
                if runner.isRunning {
                    Text("第 \(runner.currentRound)/\(runner.totalRounds) 轮 · 视频 \(runner.currentVideoIdx)/\(runner.totalVideosInRound)")
                        .font(.subheadline.weight(.medium))
                } else {
                    Text("已完成 \(runner.completedCases)/\(runner.totalPlannedCases) 次")
                        .font(.subheadline.weight(.medium))
                }
                Spacer()
                Text(runner.phaseText)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            if runner.isRunning && !runner.currentVideoName.isEmpty {
                Text(runner.currentVideoName)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .truncationMode(.middle)
            }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 10)
        .background(Color(.secondarySystemGroupedBackground))
        .overlay(alignment: .bottom) {
            Divider()
        }
    }
}

struct PlaybackBenchmarkView: View {
    @EnvironmentObject var model: AppModel
    @StateObject private var runner = PlaybackBenchmarkRunner()

    @State private var selectedVideos: [Item] = []
    @State private var prevVideoCount = 0
    @State private var config = BenchmarkConfig()
    @State private var showingPicker = false
    @State private var exporting = false
    @State private var exportFile: BenchmarkExportFile?
    @State private var notice: String?

    private var activeVideos: [Item] {
        Array(selectedVideos.prefix(max(1, min(config.videoLimit, max(1, selectedVideos.count)))))
    }

    var body: some View {
        VStack(spacing: 0) {
            if runner.isRunning || !runner.samples.isEmpty {
                BenchmarkLiveHeader(runner: runner, player: runner.player)
            }
            Form {
                videoSelectionSection
                parametersSection
                actionSection
                if !runner.samples.isEmpty {
                    summarySection
                    detailsSection
                }
            }
        }
        .navigationTitle("播放性能自动测试")
        .navigationBarTitleDisplayMode(.inline)
        .sheet(isPresented: $showingPicker) {
            BenchmarkVideoPickerSheet(selected: $selectedVideos)
                .environmentObject(model)
        }
        .sheet(item: $exportFile) { file in
            ActivityShareSheet(items: [file.url])
        }
        .onChange(of: selectedVideos.count) { count in
            if count == 0 {
                config.videoLimit = 1
            } else if prevVideoCount == 0 || config.videoLimit >= prevVideoCount || config.videoLimit > count {
                config.videoLimit = count
            }
            prevVideoCount = count
        }
        .onDisappear {
            runner.stop()
        }
    }

    // MARK: Sections

    private var videoSelectionSection: some View {
        Section {
            Button {
                showingPicker = true
            } label: {
                HStack {
                    Label("选择测试视频", systemImage: "film.stack")
                    Spacer()
                    Text(selectedVideos.isEmpty ? "未选择" : "已选 \(selectedVideos.count) 个")
                        .foregroundStyle(.secondary)
                }
            }
            .disabled(runner.isRunning)

            if !selectedVideos.isEmpty {
                Stepper(
                    "每轮测试视频数：\(min(config.videoLimit, selectedVideos.count)) / \(selectedVideos.count)",
                    value: $config.videoLimit,
                    in: 1...selectedVideos.count
                )
                .disabled(runner.isRunning)

                ForEach(Array(selectedVideos.enumerated()), id: \.element.id) { idx, item in
                    HStack(spacing: 10) {
                        Text("V\(idx + 1)")
                            .font(.caption.monospacedDigit().weight(.semibold))
                            .foregroundStyle(idx < config.videoLimit ? Color.accentColor : Color.secondary)
                            .frame(width: 26, alignment: .leading)
                        VStack(alignment: .leading, spacing: 2) {
                            Text(item.name)
                                .font(.subheadline)
                                .lineLimit(1)
                                .truncationMode(.middle)
                                .foregroundStyle(idx < config.videoLimit ? .primary : .secondary)
                            Text("\(PlaybackLog.shared.safeExt(item.name)) · \(formatSize(item.size))")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                        Spacer()
                        if idx >= config.videoLimit {
                            Text("跳过")
                                .font(.caption2)
                                .foregroundStyle(.secondary)
                        }
                    }
                }
                .onDelete { offsets in
                    guard !runner.isRunning else { return }
                    selectedVideos.remove(atOffsets: offsets)
                }

                if !runner.isRunning {
                    Button("清空已选视频", role: .destructive) {
                        selectedVideos.removeAll()
                    }
                }
            }
        } header: {
            Text("测试样本")
        } footer: {
            Text("建议混合选择不同大小和封装的视频（如普通 MP4、大体积 MP4、MKV 等），以测出全面基线。左滑可移除单个视频。")
        }
    }

    private var parametersSection: some View {
        Section {
            Stepper("测试轮数：\(config.rounds) 轮", value: $config.rounds, in: 1...20)
                .disabled(runner.isRunning)

            Stepper("每次间隔：\(config.intervalSeconds) 秒", value: $config.intervalSeconds, in: 0...60)
                .disabled(runner.isRunning)

            Picker("首帧后播放时长", selection: $config.holdSeconds) {
                Text("0 秒（仅测首帧）").tag(0)
                Text("3 秒").tag(3)
                Text("5 秒").tag(5)
                Text("10 秒").tag(10)
                Text("15 秒").tag(15)
            }
            .disabled(runner.isRunning)

            Toggle("自动测试 Seek (50%)", isOn: $config.testSeek)
                .disabled(runner.isRunning || config.holdSeconds < 2)

            Picker("缓存策略", selection: $config.cacheMode) {
                ForEach(BenchmarkCacheMode.allCases) { mode in
                    Text(mode.title).tag(mode)
                }
            }
            .disabled(runner.isRunning)

            Toggle("测试时静音", isOn: $config.muteAudio)
                .disabled(runner.isRunning)

            Toggle("开始前清空旧日志", isOn: $config.clearLogsFirst)
                .disabled(runner.isRunning)
        } header: {
            Text("测试参数")
        } footer: {
            Text("冷启动模式会在每次起播前清空内存块缓存与 nonce，适合跑可复现的基线；完全冷启动会额外断开到 Google Drive 的空闲连接以测量冷建连耗时。")
        }
    }

    private var actionSection: some View {
        Section {
            if runner.isRunning {
                Button(role: .destructive) {
                    runner.stop()
                } label: {
                    HStack {
                        Spacer()
                        Label("停止测试", systemImage: "stop.fill")
                            .fontWeight(.semibold)
                        Spacer()
                    }
                }
            } else {
                Button {
                    guard let api = model.api else { return }
                    var runCfg = config
                    runCfg.videoLimit = min(config.videoLimit, max(1, selectedVideos.count))
                    runner.start(videos: selectedVideos, config: runCfg, api: api)
                } label: {
                    HStack {
                        Spacer()
                        Label(
                            selectedVideos.isEmpty
                                ? "请先选择测试视频"
                                : "开始测试（共 \(config.rounds * activeVideos.count) 次播放）",
                            systemImage: "play.fill"
                        )
                        .fontWeight(.semibold)
                        Spacer()
                    }
                }
                .disabled(selectedVideos.isEmpty || model.api == nil)
            }
        }
    }

    private var summarySection: some View {
        Section {
            let okCount = runner.samples.filter { $0.status == "ok" }.count
            LabeledContent("完成 / 成功") {
                Text("\(runner.samples.count) 次 / \(okCount) 成功")
                    .monospacedDigit()
            }
            if let t = runner.ttffStats {
                LabeledContent("首帧 TTFF（P50 / P90）") {
                    Text("\(t.p50Ms) ms / \(t.p90Ms) ms")
                        .fontWeight(.semibold)
                        .monospacedDigit()
                }
                LabeledContent("首帧范围（Min / Avg / Max）") {
                    Text("\(t.minMs) / \(t.avgMs) / \(t.maxMs) ms")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
            }
            if let s = runner.seekStats {
                LabeledContent("Seek 耗时（P50 / P90）") {
                    Text("\(s.p50Ms) ms / \(s.p90Ms) ms")
                        .fontWeight(.semibold)
                        .monospacedDigit()
                }
                LabeledContent("Seek 范围（Min / Avg / Max）") {
                    Text("\(s.minMs) / \(s.avgMs) / \(s.maxMs) ms")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
            }
            LabeledContent("播放中卡顿") {
                Text("\(runner.totalStalls) 次（共 \(runner.totalStallMs) ms）")
                    .monospacedDigit()
            }

            Button {
                exportReport(copyOnly: false)
            } label: {
                HStack {
                    Label("导出基线报告与完整日志", systemImage: "square.and.arrow.up")
                    if exporting { Spacer(); ProgressView() }
                }
            }
            .disabled(exporting || runner.isRunning)

            Button {
                exportReport(copyOnly: true)
            } label: {
                Label("复制基线报告与完整日志", systemImage: "doc.on.doc")
            }
            .disabled(exporting || runner.isRunning)

            if let notice {
                Text(notice).font(.footnote).foregroundStyle(.secondary)
            }
        } header: {
            Text("基线汇总")
        } footer: {
            Text("导出的日志顶部会附带本次脱敏基线统计表，并包含完整的 DNS/TCP/TLS/TTFB 网络分段耗时与播放器事件。")
        }
    }

    private var detailsSection: some View {
        Section("单次明细（\(runner.samples.count)）") {
            ForEach(runner.samples) { s in
                VStack(alignment: .leading, spacing: 4) {
                    HStack {
                        Text("R\(s.round) · V\(s.videoIndex)")
                            .font(.caption.monospacedDigit().weight(.semibold))
                            .foregroundStyle(.secondary)
                        Text(s.displayName)
                            .font(.subheadline)
                            .lineLimit(1)
                            .truncationMode(.middle)
                        Spacer()
                        statusBadge(s.status)
                    }
                    HStack(spacing: 10) {
                        Text(s.engine.uppercased())
                            .font(.caption2.weight(.semibold))
                            .padding(.horizontal, 5)
                            .padding(.vertical, 1)
                            .background(Color(.tertiarySystemFill), in: RoundedRectangle(cornerRadius: 4))
                        Text("TTFF: \(s.ttffMs.map { "\($0)ms" } ?? "-")")
                        if let seekMs = s.seekMs {
                            Text("Seek: \(seekMs)ms")
                        }
                        if s.stalls > 0 {
                            Text("卡顿: \(s.stalls)次")
                                .foregroundStyle(.orange)
                        }
                        if let fb = s.fallbackReason {
                            Text("回退:\(fb)")
                                .foregroundStyle(.orange)
                        }
                    }
                    .font(.caption.monospacedDigit())
                    .foregroundStyle(.secondary)
                }
                .padding(.vertical, 2)
            }
        }
    }

    @ViewBuilder
    private func statusBadge(_ status: String) -> some View {
        switch status {
        case "ok":
            Text("成功")
                .font(.caption2.weight(.medium))
                .foregroundStyle(.green)
        case "timeout":
            Text("超时")
                .font(.caption2.weight(.medium))
                .foregroundStyle(.orange)
        case "canceled":
            Text("取消")
                .font(.caption2.weight(.medium))
                .foregroundStyle(.secondary)
        default:
            Text("失败")
                .font(.caption2.weight(.medium))
                .foregroundStyle(.red)
        }
    }

    private func exportReport(copyOnly: Bool) {
        exporting = true
        let backend = model.setup.demo ? "demo" : model.setup.backend
        let summary = runner.summaryReportText()
        Task {
            let text = await PlaybackLog.shared.exportText(
                api: model.api,
                backend: backend,
                preamble: summary
            )
            if copyOnly {
                UIPasteboard.general.string = text
                showNotice("已复制基线报告与完整日志到剪贴板")
            } else if let url = PlaybackLog.shared.writeExportFile(text: text) {
                exportFile = BenchmarkExportFile(url: url)
            } else {
                showNotice("生成日志文件失败")
            }
            exporting = false
        }
    }

    private func showNotice(_ msg: String) {
        notice = msg
        Task {
            try? await Task.sleep(nanoseconds: 2_500_000_000)
            if notice == msg { notice = nil }
        }
    }
}

// MARK: - Multi-folder video picker

private struct BenchmarkVideoPickerSheet: View {
    @Binding var selected: [Item]
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            BenchmarkFolderBrowser(path: "", selected: $selected, onDone: { dismiss() })
        }
    }
}

private struct BenchmarkFolderBrowser: View {
    @EnvironmentObject var model: AppModel
    let path: String
    @Binding var selected: [Item]
    let onDone: () -> Void

    @State private var items: [Item] = []
    @State private var loading = true
    @State private var error: String?

    private var title: String {
        path.isEmpty ? "选择测试视频" : (path as NSString).lastPathComponent
    }

    private var visibleItems: [Item] {
        items.filter { $0.isDir || $0.kind == .video }
    }

    private var videosInFolder: [Item] {
        items.filter { !$0.isDir && $0.kind == .video }
    }

    private var allFolderVideosSelected: Bool {
        guard !videosInFolder.isEmpty else { return false }
        let selectedIDs = Set(selected.map(\.id))
        return videosInFolder.allSatisfy { selectedIDs.contains($0.id) }
    }

    var body: some View {
        Group {
            if loading && items.isEmpty {
                ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity)
            } else if let error, items.isEmpty {
                VStack(spacing: 10) {
                    Image(systemName: "wifi.exclamationmark").font(.largeTitle).foregroundStyle(.secondary)
                    Text(error).font(.footnote).foregroundStyle(.secondary).multilineTextAlignment(.center)
                    Button("重试") { Task { await load() } }.buttonStyle(.bordered)
                }
                .padding()
            } else if visibleItems.isEmpty {
                VStack(spacing: 8) {
                    Image(systemName: "film").font(.largeTitle).foregroundStyle(.tertiary)
                    Text("此文件夹没有视频或子文件夹").font(.footnote).foregroundStyle(.secondary)
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            } else {
                List {
                    if !videosInFolder.isEmpty {
                        Section {
                            Button {
                                toggleAllInFolder()
                            } label: {
                                Label(
                                    allFolderVideosSelected ? "取消全选当前目录视频" : "全选当前目录视频（\(videosInFolder.count) 个）",
                                    systemImage: allFolderVideosSelected ? "checkmark.circle.fill" : "checkmark.circle"
                                )
                            }
                        }
                    }
                    Section {
                        ForEach(visibleItems) { item in
                            if item.isDir {
                                NavigationLink {
                                    BenchmarkFolderBrowser(path: item.path, selected: $selected, onDone: onDone)
                                } label: {
                                    Label(item.name, systemImage: "folder.fill")
                                }
                            } else {
                                let picked = isSelected(item)
                                Button {
                                    toggle(item)
                                } label: {
                                    HStack(spacing: 12) {
                                        Image(systemName: picked ? "checkmark.circle.fill" : "circle")
                                            .foregroundStyle(picked ? Color.accentColor : Color.secondary)
                                            .font(.title3)
                                        VStack(alignment: .leading, spacing: 2) {
                                            Text(item.name)
                                                .foregroundStyle(.primary)
                                                .lineLimit(2)
                                            Text("\(PlaybackLog.shared.safeExt(item.name)) · \(formatSize(item.size))")
                                                .font(.caption)
                                                .foregroundStyle(.secondary)
                                        }
                                        Spacer(minLength: 0)
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
        .navigationTitle(title)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .confirmationAction) {
                Button("完成 (\(selected.count))") { onDone() }
            }
        }
        .task { await load() }
    }

    private func isSelected(_ item: Item) -> Bool {
        selected.contains { $0.id == item.id }
    }

    private func toggle(_ item: Item) {
        if let idx = selected.firstIndex(where: { $0.id == item.id }) {
            selected.remove(at: idx)
        } else {
            selected.append(item)
        }
    }

    private func toggleAllInFolder() {
        if allFolderVideosSelected {
            let folderIDs = Set(videosInFolder.map(\.id))
            selected.removeAll { folderIDs.contains($0.id) }
        } else {
            let existing = Set(selected.map(\.id))
            for v in videosInFolder where !existing.contains(v.id) {
                selected.append(v)
            }
        }
    }

    private func load() async {
        guard let api = model.api else { return }
        loading = true
        error = nil
        do {
            items = try await api.list(path)
        } catch let e {
            error = e.localizedDescription
        }
        loading = false
    }
}
