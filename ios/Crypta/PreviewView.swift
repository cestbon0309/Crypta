import AVFoundation
import MobileVLCKit
import SwiftUI
import UIKit

struct PreviewView: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.dismiss) private var dismiss
    let item: Item
    @State private var note: String?
    @State private var showPlayerControls = true

    var body: some View {
        Group {
            if item.kind == .video || item.kind == .audio {
                PlayerView(item: item, controls: $showPlayerControls, onClose: { dismiss() }, onDownload: { download() })
                    .overlay(alignment: .top) { toastOverlay }
            } else {
                NavigationStack {
                    Group {
                        switch item.kind {
                        case .image: ImagePreview(item: item)
                        case .text: TextPreview(item: item)
                        default: fileInfo
                        }
                    }
                    .navigationTitle(item.name)
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar {
                        ToolbarItem(placement: .cancellationAction) { Button("关闭") { dismiss() } }
                        ToolbarItem(placement: .primaryAction) {
                            Button { download() } label: { Image(systemName: "arrow.down.circle") }
                                .accessibilityLabel("下载到本机")
                        }
                    }
                    .overlay(alignment: .top) { toastOverlay }
                }
            }
        }
    }

    @ViewBuilder private var toastOverlay: some View {
        if let note {
            Text(note).font(.footnote)
                .padding(.horizontal, 14).padding(.vertical, 8)
                .background(.thinMaterial, in: Capsule())
                .padding(.top, 56)
        }
    }

    private var fileInfo: some View {
        VStack(spacing: 14) {
            Image(systemName: "doc").font(.system(size: 56)).foregroundStyle(.secondary)
            Text(item.name).font(.headline).multilineTextAlignment(.center)
            Text(formatSize(item.size)).foregroundStyle(.secondary)
            Text("这种文件不能预览，可以下载后用其他 App 打开。").font(.footnote).foregroundStyle(.secondary)
            Button("下载到本机") { download() }.buttonStyle(.borderedProminent)
        }
        .padding()
    }

    private func download() {
        Task {
            do {
                try await model.download(item)
                note = "已加入下载，在“传输”里查看"
            } catch {
                note = error.localizedDescription
            }
            try? await Task.sleep(nanoseconds: 2_500_000_000)
            note = nil
        }
    }
}

private struct LoadFailed: View {
    let message: String
    var body: some View {
        VStack(spacing: 10) {
            Image(systemName: "exclamationmark.triangle").font(.largeTitle).foregroundStyle(.orange)
            Text(message).font(.footnote).foregroundStyle(.secondary).multilineTextAlignment(.center)
        }.padding()
    }
}

struct ImagePreview: View {
    @EnvironmentObject var model: AppModel
    let item: Item
    @State private var image: UIImage?
    @State private var failure: String?
    @State private var scale: CGFloat = 1
    @State private var baseScale: CGFloat = 1
    @State private var offset: CGSize = .zero
    @State private var baseOffset: CGSize = .zero

    var body: some View {
        ZStack {
            Color.black.ignoresSafeArea()
            if let image {
                Image(uiImage: image)
                    .resizable()
                    .scaledToFit()
                    .scaleEffect(scale)
                    .offset(offset)
                    .gesture(
                        MagnificationGesture()
                            .onChanged { scale = max(1, baseScale * $0) }
                            .onEnded { _ in
                                baseScale = scale
                                if scale == 1 { withAnimation { offset = .zero; baseOffset = .zero } }
                            }
                            .simultaneously(with: DragGesture()
                                .onChanged { v in
                                    guard scale > 1 else { return }
                                    offset = CGSize(width: baseOffset.width + v.translation.width, height: baseOffset.height + v.translation.height)
                                }
                                .onEnded { _ in baseOffset = offset })
                    )
                    .onTapGesture(count: 2) {
                        withAnimation {
                            scale = scale > 1 ? 1 : 2.5
                            baseScale = scale
                            offset = .zero
                            baseOffset = .zero
                        }
                    }
            } else if let failure {
                LoadFailed(message: failure)
            } else {
                ProgressView().tint(.white)
            }
        }
        .task {
            do {
                guard let api = model.api else { return }
                let data = try await api.data(item.path)
                if let img = UIImage(data: data) { image = img } else { failure = "这张图片的格式无法显示。" }
            } catch {
                failure = error.localizedDescription
            }
        }
    }
}

struct TextPreview: View {
    @EnvironmentObject var model: AppModel
    let item: Item
    @State private var text: String?
    @State private var failure: String?
    @State private var truncated = false
    private let limit: Int64 = 1024 * 1024

    var body: some View {
        Group {
            if let text {
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        Text(text)
                            .font(.system(.footnote, design: .monospaced))
                            .textSelection(.enabled)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        if truncated {
                            Text("只显示了前 1 MB，下载后可查看完整内容。").font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    .padding()
                }
            } else if let failure {
                LoadFailed(message: failure)
            } else {
                ProgressView()
            }
        }
        .task {
            do {
                guard let api = model.api else { return }
                if item.size == 0 { text = ""; return }
                truncated = item.size > limit
                let data = try await api.data(item.path, range: 0...(min(item.size, limit) - 1))
                text = String(data: data, encoding: .utf8)
                    ?? String(data: data, encoding: String.Encoding(rawValue: CFStringConvertEncodingToNSStringEncoding(CFStringEncoding(CFStringEncodings.GB_18030_2000.rawValue))))
                    ?? String(decoding: data, as: UTF8.self)
            } catch {
                failure = error.localizedDescription
            }
        }
    }
}

// MARK: - Video and audio (AVPlayer for MP4/MOV + MobileVLCKit fallback)

private func formatClock(_ seconds: Double) -> String {
    let total = max(0, Int(seconds.rounded(.down)))
    let h = total / 3600
    let m = (total % 3600) / 60
    let s = total % 60
    return h > 0 ? String(format: "%d:%02d:%02d", h, m, s) : String(format: "%02d:%02d", m, s)
}

final class Player: NSObject, ObservableObject, VLCMediaPlayerDelegate {
    enum EngineKind: String {
        case av = "av"
        case vlc = "vlc"
    }

    let avPlayer = AVPlayer()
    private var _vlc: VLCMediaPlayer?
    private var vlcInitMs: Int = 0
    var vlc: VLCMediaPlayer {
        if let existing = _vlc { return existing }
        let t0 = CFAbsoluteTimeGetCurrent()
        let p = VLCMediaPlayer()
        vlcInitMs = Int(((CFAbsoluteTimeGetCurrent() - t0) * 1000).rounded())
        _vlc = p
        return p
    }

    @Published var engineKind: EngineKind = .vlc
    @Published var playing = false
    @Published var buffering = true
    @Published var failed = false
    @Published var position: Double = 0
    @Published var elapsed = "00:00"
    @Published var total = "--:--"
    @Published var durationSeconds: Double = 0
    @Published var currentSeconds: Double = 0
    @Published var videoAspect: CGFloat = 0
    @Published var firstFrameReady = false
    @Published var firstFrameTTFFMs: Int?
    @Published var lastSeekMs: Int?
    @Published var stallCount: Int = 0
    @Published var stallTotalMs: Int = 0
    @Published var fallbackReason: String?
    var muted = false
    var scrubbing = false

    // VLC does not seek reliably while paused, so a seek made then is kept
    // here and applied when playback resumes.
    private var pending: Double?
    // Tracks the target time during a rapid burst of seeks/skips so chained
    // double-taps accumulate accurately before seek settles.
    private var seekTargetSeconds: Double?
    private var seekTargetAt: Date = .distantPast
    // Playback diagnostic trace state (strictly filename-free).
    private var sid = ""
    private var currentURL: URL?
    private var isVideoItem = true
    private var avDidFallback = false
    private var avEnded = false
    private var openStartedAt: CFAbsoluteTime = 0
    private var audioSessionMs: Int = 0
    private var stallStartedAt: CFAbsoluteTime?
    private var firstFrameLogged = false
    private var lastLoggedState: VLCMediaPlayerState?
    private var lastAVStatus: String?
    private var seekLoggedAt: CFAbsoluteTime?
    private var seekTargetLogSec: Double = 0

    // AVPlayer observation state
    private weak var avLayer: AVPlayerLayer?
    private var avLayerReadyObs: NSKeyValueObservation?
    private var avObservations: [NSKeyValueObservation] = []
    private var avTimeObserver: Any?
    private var avEndObserver: NSObjectProtocol?
    private var avFallbackWork: DispatchWorkItem?
    private var avSeekGeneration: Int = 0
    private var avSeekInFlight = false
    private var avSeekStartedAt: Date = .distantPast
    private weak var vlcDrawableView: UIView?

    override init() {
        super.init()
        avPlayer.actionAtItemEnd = .pause
    }

    deinit {
        teardownAV()
    }

    private var isAVSeekActive: Bool {
        avSeekInFlight && Date().timeIntervalSince(avSeekStartedAt) < 10.0
    }

    var effectiveCurrentSeconds: Double {
        if let target = seekTargetSeconds, isAVSeekActive || Date().timeIntervalSince(seekTargetAt) < 1.2 {
            return target
        }
        return currentSeconds
    }

    func attachAVLayer(_ layer: AVPlayerLayer) {
        if avLayer === layer && avLayerReadyObs != nil { return }
        avLayer = layer
        layer.player = avPlayer
        ensureAVLayerObservation()
    }

    private func ensureAVLayerObservation() {
        guard let layer = avLayer else { return }
        avLayerReadyObs?.invalidate()
        avLayerReadyObs = layer.observe(\.isReadyForDisplay, options: [.initial, .new]) { [weak self] l, _ in
            guard l.isReadyForDisplay else { return }
            DispatchQueue.main.async { [weak self] in
                self?.markAVFirstFrame(trigger: "layer_ready")
            }
        }
    }

    func attachVLCDrawable(_ view: UIView) {
        vlcDrawableView = view
        if let existing = _vlc {
            existing.drawable = view
        }
    }

    private func stateName(_ s: VLCMediaPlayerState) -> String {
        switch s {
        case .stopped: return "stopped"
        case .opening: return "opening"
        case .buffering: return "buffering"
        case .ended: return "ended"
        case .error: return "error"
        case .playing: return "playing"
        case .paused: return "paused"
        case .esAdded: return "esAdded"
        @unknown default: return "state(\(s.rawValue))"
        }
    }

    private static let audioSessionQueue = DispatchQueue(label: "app.crypta.audio-session", qos: .userInitiated)

    private func configureAudioSession() {
        // Activate AVAudioSession asynchronously so cold IPC (30-60ms on iOS,
        // longer with Bluetooth) overlaps with the first Drive RTT instead of
        // delaying AVPlayer/VLC's initial HTTP request.
        audioSessionMs = 0
        Self.audioSessionQueue.async {
            let session = AVAudioSession.sharedInstance()
            do {
                if session.category != .playback || session.mode != .moviePlayback {
                    try session.setCategory(.playback, mode: .moviePlayback)
                }
                try session.setActive(true)
            } catch {}
        }
    }

    private func beginStallIfNeeded() {
        guard firstFrameLogged, stallStartedAt == nil else { return }
        stallStartedAt = CFAbsoluteTimeGetCurrent()
        stallCount += 1
    }

    private func finishStallIfNeeded() {
        guard let started = stallStartedAt else { return }
        stallStartedAt = nil
        let dt = Int(((CFAbsoluteTimeGetCurrent() - started) * 1000).rounded())
        if dt > 0 {
            stallTotalMs += dt
        }
    }

    private func recordAVAccessLog() {
        guard let ev = avPlayer.currentItem?.accessLog()?.events.last else { return }
        var fields: [(String, String)] = [
            ("stalls", "\(ev.numberOfStalls)"),
            ("local_stalls", "\(stallCount)"),
            ("local_stall_ms", "\(stallTotalMs)")
        ]
        if ev.startupTime >= 0 && ev.startupTime.isFinite {
            fields.append(("startup_ms", "\(Int((ev.startupTime * 1000).rounded()))"))
        }
        if ev.indicatedBitrate > 0 && ev.indicatedBitrate.isFinite {
            fields.append(("indicated_kbps", "\(Int((ev.indicatedBitrate / 1000).rounded()))"))
        }
        if ev.observedBitrate > 0 && ev.observedBitrate.isFinite {
            fields.append(("observed_kbps", "\(Int((ev.observedBitrate / 1000).rounded()))"))
        }
        if ev.numberOfBytesTransferred > 0 {
            fields.append(("bytes_tx", "\(ev.numberOfBytesTransferred)"))
        }
        PlaybackLog.shared.record("player.av_access", sid: sid, fields)
    }

    /// Opens media using native AVPlayer for standard Apple containers (MP4/MOV/M4V)
    /// for fastest hardware first-frame, falling back seamlessly to MobileVLCKit on
    /// unsupported codecs or non-native formats (MKV, AVI, FLV, etc.).
    func open(_ url: URL, sid: String = "", preferNative: Bool = false, isVideo: Bool = true, media info: API.Media? = nil, resumeAt: Double? = nil) {
        teardownAV()
        _vlc?.delegate = nil
        _vlc?.stop()

        self.sid = sid
        self.currentURL = url
        self.isVideoItem = isVideo
        self.avDidFallback = false
        self.avEnded = false
        self.openStartedAt = CFAbsoluteTimeGetCurrent()
        self.audioSessionMs = 0
        self.stallStartedAt = nil
        self.firstFrameLogged = false
        self.firstFrameReady = false
        self.firstFrameTTFFMs = nil
        self.lastSeekMs = nil
        self.stallCount = 0
        self.stallTotalMs = 0
        self.fallbackReason = nil
        self.failed = false
        self.buffering = true
        self.playing = false
        self.position = 0
        self.elapsed = "00:00"
        self.total = "--:--"
        self.durationSeconds = 0
        self.currentSeconds = 0
        self.pending = nil
        self.seekTargetSeconds = nil
        self.seekTargetAt = .distantPast
        self.lastLoggedState = nil
        self.lastAVStatus = nil
        self.seekLoggedAt = nil

        configureAudioSession()

        if preferNative && info == nil {
            openAV(url, resumeAt: resumeAt)
        } else {
            openVLC(url, media: info, resumeAt: resumeAt)
        }
    }

    private func openAV(_ url: URL, resumeAt: Double?) {
        engineKind = .av
        let asset = AVURLAsset(url: url)
        let item = AVPlayerItem(asset: asset)
        item.preferredForwardBufferDuration = 2.0
        // Start decoding the first keyframe immediately without waiting for
        // AVPlayer's multi-second stall-estimation buffer; once the first frame
        // is on screen we re-enable automatic stall handling.
        avPlayer.isMuted = muted
        avPlayer.automaticallyWaitsToMinimizeStalling = false
        avPlayer.replaceCurrentItem(with: item)
        avLayer?.player = avPlayer
        if avLayerReadyObs == nil {
            ensureAVLayerObservation()
        }

        PlaybackLog.shared.record("player.open_called", sid: sid, [
            ("engine", "av"),
            ("vlc_init_ms", "0"),
            ("audio_session_ms", "\(audioSessionMs)")
        ])

        let statusObs = item.observe(\.status, options: [.new]) { [weak self] it, _ in
            DispatchQueue.main.async { [weak self] in
                self?.handleAVItemStatus(it)
            }
        }
        let sizeObs = item.observe(\.presentationSize, options: [.new]) { [weak self] it, _ in
            DispatchQueue.main.async { [weak self] in
                self?.updateAVAspect(it.presentationSize)
            }
        }
        let durObs = item.observe(\.duration, options: [.new]) { [weak self] it, _ in
            DispatchQueue.main.async { [weak self] in
                self?.updateAVDuration(it.duration)
            }
        }
        let ctrlObs = avPlayer.observe(\.timeControlStatus, options: [.new]) { [weak self] p, _ in
            DispatchQueue.main.async { [weak self] in
                self?.handleAVTimeControlStatus(p.timeControlStatus)
            }
        }
        avObservations = [statusObs, sizeObs, durObs, ctrlObs]

        avTimeObserver = avPlayer.addPeriodicTimeObserver(
            forInterval: CMTime(seconds: 0.15, preferredTimescale: 600),
            queue: .main
        ) { [weak self] time in
            self?.handleAVTimeTick(time)
        }

        avEndObserver = NotificationCenter.default.addObserver(
            forName: .AVPlayerItemDidPlayToEndTime,
            object: item,
            queue: .main
        ) { [weak self] _ in
            guard let self else { return }
            self.avEnded = true
            self.playing = false
            self.buffering = false
        }

        // Guard against exotic codecs that never produce a frame in AVPlayer.
        let watchdog = DispatchWorkItem { [weak self] in
            guard let self, self.engineKind == .av, !self.firstFrameLogged, self.openStartedAt > 0 else { return }
            self.fallbackToVLC(reason: "av_timeout")
        }
        avFallbackWork = watchdog
        DispatchQueue.main.asyncAfter(deadline: .now() + 10.0, execute: watchdog)

        if let resumeAt, resumeAt > 0.001 {
            pending = resumeAt
        }
        avPlayer.playImmediately(atRate: 1.0)
    }

    private func handleAVItemStatus(_ item: AVPlayerItem) {
        guard engineKind == .av else { return }
        let dt = openStartedAt > 0 ? Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded()) : 0
        switch item.status {
        case .readyToPlay:
            PlaybackLog.shared.record("player.av_state", sid: sid, [
                ("state", "readyToPlay"),
                ("elapsed_ms", "\(dt)")
            ])
            for (i, t) in item.tracks.enumerated() {
                guard let at = t.assetTrack else { continue }
                PlaybackLog.shared.record("player.av_track", sid: sid, [
                    ("idx", "\(i)"),
                    ("type", at.mediaType.rawValue),
                    ("enabled", "\(t.isEnabled)"),
                    ("kbps", "\(Int(at.estimatedDataRate / 1000))"),
                    ("bytes", "\(at.totalSampleDataLength)")
                ])
            }
            updateAVDuration(item.duration)
            updateAVAspect(item.presentationSize)
            if let p = pending, durationSeconds > 0 {
                pending = nil
                let targetSec = durationSeconds * p
                seekTargetSeconds = targetSec
                seekTargetAt = Date()
                position = p
                currentSeconds = targetSec
                elapsed = formatClock(targetSec)
                avSeekGeneration &+= 1
                let gen = avSeekGeneration
                avSeekInFlight = true
                avSeekStartedAt = Date()
                let target = CMTime(seconds: targetSec, preferredTimescale: 600)
                let tol = CMTime(seconds: 0.5, preferredTimescale: 600)
                avPlayer.seek(to: target, toleranceBefore: tol, toleranceAfter: tol) { [weak self] _ in
                    DispatchQueue.main.async { [weak self] in
                        guard let self, self.avSeekGeneration == gen else { return }
                        self.avSeekInFlight = false
                        self.seekTargetAt = Date()
                    }
                }
            }
            if avPlayer.timeControlStatus != .playing {
                avPlayer.playImmediately(atRate: 1.0)
            }
            // If this is a video item whose codec AVPlayer cannot decode visually
            // (presentationSize stays zero), fall back to VLC promptly.
            if isVideoItem && item.presentationSize == .zero {
                let asset = item.asset
                Task { [weak self] in
                    let playable = (try? await asset.load(.isPlayable)) ?? true
                    if !playable {
                        await MainActor.run { self?.fallbackToVLC(reason: "asset_unplayable") }
                        return
                    }
                    try? await Task.sleep(nanoseconds: 1_200_000_000)
                    await MainActor.run {
                        guard let self, self.engineKind == .av, !self.firstFrameLogged else { return }
                        if self.avPlayer.currentItem?.presentationSize == .zero && !(self.avLayer?.isReadyForDisplay ?? false) {
                            self.fallbackToVLC(reason: "no_video_frame")
                        }
                    }
                }
            }
        case .failed:
            let code = (item.error as NSError?)?.code ?? -1
            PlaybackLog.shared.record("player.av_state", sid: sid, [
                ("state", "failed"),
                ("code", "\(code)"),
                ("elapsed_ms", "\(dt)")
            ])
            fallbackToVLC(reason: "item_failed_\(code)")
        default:
            break
        }
    }

    private func handleAVTimeControlStatus(_ status: AVPlayer.TimeControlStatus) {
        guard engineKind == .av else { return }
        let name: String
        switch status {
        case .playing:
            name = "playing"
            finishStallIfNeeded()
            playing = true
            buffering = false
            avEnded = false
        case .waitingToPlayAtSpecifiedRate:
            name = "buffering"
            beginStallIfNeeded()
            playing = false
            buffering = true
        case .paused:
            name = "paused"
            finishStallIfNeeded()
            playing = false
            buffering = false
        @unknown default:
            name = "unknown"
        }
        if name != lastAVStatus {
            lastAVStatus = name
            let dt = openStartedAt > 0 ? Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded()) : 0
            PlaybackLog.shared.record("player.av_state", sid: sid, [
                ("state", name),
                ("elapsed_ms", "\(dt)")
            ])
        }
    }

    private func handleAVTimeTick(_ time: CMTime) {
        guard engineKind == .av else { return }
        let sec = CMTimeGetSeconds(time)
        guard time.isNumeric, !time.isIndefinite, sec.isFinite, sec >= 0 else { return }
        if let item = avPlayer.currentItem {
            updateAVDuration(item.duration)
            updateAVAspect(item.presentationSize)
        }
        if sec > 0.01 && (!isVideoItem || (avLayer?.isReadyForDisplay ?? false)) {
            markAVFirstFrame(trigger: "time_tick")
        }
        // Keep the scrubber pinned to the seek target for the entire lifetime of
        // AVPlayer's async remote seek, plus a brief grace window to absorb any
        // stale pre-seek periodic tick already queued on the main thread.
        let postSeekGrace = Date().timeIntervalSince(seekTargetAt) < 0.25
        if !scrubbing && !isAVSeekActive && !postSeekGrace {
            currentSeconds = sec
            elapsed = formatClock(sec)
            if durationSeconds > 0 {
                position = min(max(sec / durationSeconds, 0), 1)
            }
            seekTargetSeconds = nil
        }
    }

    private func markAVFirstFrame(trigger: String) {
        guard engineKind == .av, !firstFrameLogged, openStartedAt > 0 else { return }
        if isVideoItem && !(avLayer?.isReadyForDisplay ?? false) && trigger != "layer_ready" {
            return
        }
        firstFrameLogged = true
        firstFrameReady = true
        buffering = false
        avFallbackWork?.cancel()
        avFallbackWork = nil
        // Now that the first frame is on screen, enable Apple's smooth mid-playback stall recovery.
        avPlayer.automaticallyWaitsToMinimizeStalling = true
        avPlayer.currentItem?.preferredForwardBufferDuration = 30.0

        let ttff = Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded())
        firstFrameTTFFMs = ttff
        let sz = avPlayer.currentItem?.presentationSize ?? .zero
        let curMs = Int((max(0, CMTimeGetSeconds(avPlayer.currentTime())) * 1000).rounded())
        PlaybackLog.shared.record("player.first_frame", sid: sid, [
            ("engine", "av"),
            ("trigger", trigger),
            ("ttff_ms", "\(ttff)"),
            ("av_time_ms", "\(curMs)"),
            ("dur_s", String(format: "%.1f", durationSeconds)),
            ("video_size", "\(Int(sz.width))x\(Int(sz.height))")
        ])
    }

    private func updateAVDuration(_ duration: CMTime) {
        let d = CMTimeGetSeconds(duration)
        if duration.isNumeric, !duration.isIndefinite, d.isFinite, d > 0 {
            durationSeconds = d
            total = formatClock(d)
        }
    }

    private func updateAVAspect(_ sz: CGSize) {
        if sz.width > 0, sz.height > 0 {
            let ratio = sz.width / sz.height
            if abs(videoAspect - ratio) > 0.001 {
                videoAspect = ratio
            }
        }
    }

    private func fallbackToVLC(reason: String) {
        guard !avDidFallback, let url = currentURL else {
            failed = true
            buffering = false
            return
        }
        avDidFallback = true
        fallbackReason = reason
        let dt = openStartedAt > 0 ? Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded()) : 0
        recordAVAccessLog()
        PlaybackLog.shared.record("player.fallback_vlc", sid: sid, [
            ("reason", reason),
            ("elapsed_ms", "\(dt)")
        ])
        teardownAV()
        openVLC(url, media: nil, resumeAt: nil)
    }

    private func teardownAV() {
        avSeekGeneration &+= 1
        avSeekInFlight = false
        avFallbackWork?.cancel()
        avFallbackWork = nil
        avObservations.forEach { $0.invalidate() }
        avObservations.removeAll()
        if let obs = avTimeObserver {
            avPlayer.removeTimeObserver(obs)
            avTimeObserver = nil
        }
        if let endObs = avEndObserver {
            NotificationCenter.default.removeObserver(endObs)
            avEndObserver = nil
        }
        avPlayer.pause()
        avPlayer.replaceCurrentItem(with: nil)
    }

    /// media.splitTracks: the file keeps the audio far from the video of the
    /// same moment, so the audio is read over a second connection. With one,
    /// VLC reconnects on every switch between the tracks and stalls after a
    /// seek.
    private func openVLC(_ url: URL, media info: API.Media?, resumeAt: Double?) {
        engineKind = .vlc
        let player = vlc
        if let drawable = vlcDrawableView {
            player.drawable = drawable
        }
        let media = VLCMedia(url: url)
        media.addOption(":network-caching=300")
        media.addOption(":http-reconnect")
        if let info, info.splitTracks {
            media.addOption(":input-slave=\(url.absoluteString)")
            media.addOption(":audio-track=\(info.audioTracks)")
        }
        if let resumeAt, resumeAt > 0.001 {
            pending = resumeAt
        }
        PlaybackLog.shared.record("player.open_called", sid: sid, [
            ("engine", "vlc"),
            ("vlc_init_ms", "\(vlcInitMs)"),
            ("audio_session_ms", "\(audioSessionMs)"),
            ("net_cache_ms", "300"),
            ("split", "\(info?.splitTracks ?? false)")
        ])
        player.media = media
        player.delegate = self
        player.audio?.volume = muted ? 0 : 100
        player.play()
    }

    func reopenWithSplitTracks(_ url: URL, media info: API.Media) {
        guard engineKind == .vlc else { return }
        let pos = position
        PlaybackLog.shared.record("player.reopen_split", sid: sid, [
            ("audio_tracks", "\(info.audioTracks)"),
            ("at_pos", String(format: "%.3f", pos))
        ])
        _vlc?.stop()
        open(url, sid: sid, preferNative: false, isVideo: isVideoItem, media: info, resumeAt: pos > 0.005 ? pos : nil)
    }

    func toggle() {
        if engineKind == .av {
            if avPlayer.timeControlStatus == .playing {
                avPlayer.pause()
                return
            }
            if avEnded {
                avEnded = false
                avPlayer.seek(to: .zero)
            }
            avPlayer.play()
            return
        }
        let player = vlc
        if player.isPlaying {
            player.pause()
            return
        }
        // VLC ignores play() on a media that has played to its end until it
        // is stopped. It may report the end as .stopped.
        if player.state == .ended || player.state == .stopped { player.stop() }
        player.play()
    }

    func skipBy(_ deltaSeconds: Double) {
        if durationSeconds > 0 {
            let target = min(max(effectiveCurrentSeconds + deltaSeconds, 0), durationSeconds)
            seek(toSeconds: target)
        } else if engineKind == .vlc {
            let secs = Int32(deltaSeconds)
            if secs > 0 { vlc.jumpForward(secs) } else if secs < 0 { vlc.jumpBackward(-secs) }
        }
    }

    func seek(toSeconds seconds: Double) {
        guard durationSeconds > 0 else { return }
        let clamped = min(max(seconds, 0), durationSeconds)
        seekTargetSeconds = clamped
        seekTargetAt = Date()
        seek(to: clamped / durationSeconds)
    }

    func seek(to p: Double) {
        let clamped = min(max(p, 0), 1)
        if durationSeconds > 0 {
            let sec = durationSeconds * clamped
            seekTargetSeconds = sec
            seekTargetAt = Date()
            currentSeconds = sec
            elapsed = formatClock(sec)
            seekTargetLogSec = sec
        }
        let seekAt = CFAbsoluteTimeGetCurrent()
        seekLoggedAt = seekAt
        PlaybackLog.shared.record("player.seek_start", sid: sid, [
            ("engine", engineKind.rawValue),
            ("pos", String(format: "%.3f", clamped)),
            ("target_s", String(format: "%.1f", seekTargetLogSec))
        ])
        position = clamped

        if engineKind == .av {
            guard durationSeconds > 0 else {
                pending = clamped
                return
            }
            avEnded = false
            avSeekGeneration &+= 1
            let gen = avSeekGeneration
            avSeekInFlight = true
            avSeekStartedAt = Date()
            avPlayer.currentItem?.cancelPendingSeeks()
            let targetSec = durationSeconds * clamped
            let target = CMTime(seconds: targetSec, preferredTimescale: 600)
            let tol = CMTime(seconds: 0.5, preferredTimescale: 600)
            avPlayer.seek(to: target, toleranceBefore: tol, toleranceAfter: tol) { [weak self] finished in
                DispatchQueue.main.async { [weak self] in
                    guard let self, self.avSeekGeneration == gen else { return }
                    self.avSeekInFlight = false
                    self.seekTargetAt = Date()
                    guard finished else { return }
                    let cur = max(0, CMTimeGetSeconds(self.avPlayer.currentTime()))
                    if !self.scrubbing, cur.isFinite, abs(cur - targetSec) <= 2.0 {
                        self.currentSeconds = cur
                        self.elapsed = formatClock(cur)
                        if self.durationSeconds > 0 {
                            self.position = min(max(cur / self.durationSeconds, 0), 1)
                        }
                    }
                    guard self.seekLoggedAt == seekAt else { return }
                    self.seekLoggedAt = nil
                    let dtMs = Int(((CFAbsoluteTimeGetCurrent() - seekAt) * 1000).rounded())
                    self.lastSeekMs = dtMs
                    PlaybackLog.shared.record("player.seek_ready", sid: self.sid, [
                        ("engine", "av"),
                        ("seek_ms", "\(dtMs)"),
                        ("cur_s", String(format: "%.1f", cur)),
                        ("target_s", String(format: "%.1f", targetSec))
                    ])
                }
            }
            return
        }

        let player = vlc
        if player.isPlaying {
            pending = nil
            player.position = Float(clamped)
            return
        }
        pending = clamped
    }

    func stop() {
        finishStallIfNeeded()
        if openStartedAt > 0 {
            if engineKind == .av {
                recordAVAccessLog()
            }
            let dur = Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded())
            PlaybackLog.shared.record("player.close", sid: sid, [
                ("engine", engineKind.rawValue),
                ("session_ms", "\(dur)"),
                ("first_frame", "\(firstFrameLogged)"),
                ("stalls", "\(stallCount)"),
                ("stall_ms", "\(stallTotalMs)")
            ])
            openStartedAt = 0
        }
        teardownAV()
        avLayerReadyObs?.invalidate()
        avLayerReadyObs = nil
        _vlc?.delegate = nil
        _vlc?.stop()
    }

    func mediaPlayerStateChanged(_ notification: Notification) {
        DispatchQueue.main.async { [self] in
            guard engineKind == .vlc, let player = _vlc else { return }
            let st = player.state
            if st != lastLoggedState {
                lastLoggedState = st
                let dt = openStartedAt > 0 ? Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded()) : 0
                PlaybackLog.shared.record("player.vlc_state", sid: sid, [
                    ("state", stateName(st)),
                    ("elapsed_ms", "\(dt)"),
                    ("is_playing", "\(player.isPlaying)")
                ])
            }
            playing = player.isPlaying
            switch st {
            case .error:
                finishStallIfNeeded()
                failed = true
                buffering = false
            case .opening, .buffering:
                buffering = !player.isPlaying
                if buffering { beginStallIfNeeded() } else { finishStallIfNeeded() }
            default:
                finishStallIfNeeded()
                buffering = false
            }
            updateVideoAspect()
        }
    }

    func mediaPlayerTimeChanged(_ notification: Notification) {
        DispatchQueue.main.async { [self] in
            guard engineKind == .vlc, let player = _vlc else { return }
            finishStallIfNeeded()
            buffering = false
            playing = player.isPlaying
            updateVideoAspect()
            if let length = player.media?.length, length.intValue > 0 {
                let dur = Double(length.intValue) / 1000.0
                durationSeconds = dur
                total = formatClock(dur)
            }
            let cur = max(0, Double(player.time.intValue) / 1000.0)
            if !firstFrameLogged && openStartedAt > 0 {
                firstFrameLogged = true
                firstFrameReady = true
                let ttff = Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded())
                firstFrameTTFFMs = ttff
                let sz = player.videoSize
                PlaybackLog.shared.record("player.first_frame", sid: sid, [
                    ("engine", "vlc"),
                    ("ttff_ms", "\(ttff)"),
                    ("vlc_time_ms", "\(player.time.intValue)"),
                    ("dur_s", String(format: "%.1f", durationSeconds)),
                    ("video_size", "\(Int(sz.width))x\(Int(sz.height))")
                ])
            }
            if let seekAt = seekLoggedAt {
                let dtMs = Int(((CFAbsoluteTimeGetCurrent() - seekAt) * 1000).rounded())
                let tol = max(4.0, durationSeconds * 0.03)
                if abs(cur - seekTargetLogSec) <= tol || dtMs > 4000 {
                    seekLoggedAt = nil
                    lastSeekMs = dtMs
                    PlaybackLog.shared.record("player.seek_ready", sid: sid, [
                        ("engine", "vlc"),
                        ("seek_ms", "\(dtMs)"),
                        ("cur_s", String(format: "%.1f", cur)),
                        ("target_s", String(format: "%.1f", seekTargetLogSec))
                    ])
                }
            }
            if let p = pending {
                guard player.isPlaying else { return }
                pending = nil
                player.position = Float(p)
                return
            }
            let recentSeek = Date().timeIntervalSince(seekTargetAt) < 0.8
            if !scrubbing && !recentSeek {
                position = Double(player.position)
                currentSeconds = cur
                elapsed = formatClock(cur)
                seekTargetSeconds = nil
            }
        }
    }

    private func updateVideoAspect() {
        guard let player = _vlc else { return }
        if let tracks = player.media?.tracksInformation as? [[AnyHashable: Any]] {
            for track in tracks {
                guard (track[VLCMediaTracksInformationType] as? String) == VLCMediaTracksInformationTypeVideo else { continue }
                let w = (track[VLCMediaTracksInformationVideoWidth] as? NSNumber)?.doubleValue ?? 0
                let h = (track[VLCMediaTracksInformationVideoHeight] as? NSNumber)?.doubleValue ?? 0
                guard w > 0, h > 0 else { continue }
                let orientation = (track[VLCMediaTracksInformationVideoOrientation] as? NSNumber)?.intValue ?? 0
                // libvlc_video_orientation_t values 4..7 represent 90°/270° rotations
                // or transpositions where display width and height are swapped.
                let ratio = CGFloat(orientation >= 4 ? (h / w) : (w / h))
                if abs(videoAspect - ratio) > 0.001 {
                    videoAspect = ratio
                }
                return
            }
        }
        let sz = player.videoSize
        if sz.width > 0, sz.height > 0 {
            let ratio = sz.width / sz.height
            if abs(videoAspect - ratio) > 0.001 {
                videoAspect = ratio
            }
        }
    }
}

final class AVPlayerLayerView: UIView {
    override class var layerClass: AnyClass { AVPlayerLayer.self }
    var playerLayer: AVPlayerLayer { layer as! AVPlayerLayer }

    override init(frame: CGRect) {
        super.init(frame: frame)
        backgroundColor = .black
        playerLayer.videoGravity = .resizeAspect
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError() }
}

/// Hosts VLC's drawable inside an aspect-locked inner view so screen rotation
/// scales the video proportionally without stretching across the full screen.
final class VLCContainerView: UIView {
    let drawableView = UIView()
    var aspectRatio: CGFloat = 0 {
        didSet {
            if abs(oldValue - aspectRatio) > 0.001 {
                UIView.performWithoutAnimation {
                    setNeedsLayout()
                    layoutIfNeeded()
                }
            }
        }
    }

    override init(frame: CGRect) {
        super.init(frame: frame)
        backgroundColor = .black
        clipsToBounds = true
        drawableView.backgroundColor = .black
        drawableView.clipsToBounds = true
        addSubview(drawableView)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError() }

    override func layoutSubviews() {
        super.layoutSubviews()
        drawableView.frame = fittedRect(in: bounds, aspect: aspectRatio)
        for sub in drawableView.subviews {
            sub.frame = drawableView.bounds
            sub.layer.contentsGravity = .resizeAspect
        }
    }

    private func fittedRect(in bounds: CGRect, aspect: CGFloat) -> CGRect {
        guard bounds.width > 0, bounds.height > 0, aspect > 0 else { return bounds }
        let containerAspect = bounds.width / bounds.height
        let width: CGFloat
        let height: CGFloat
        if aspect > containerAspect {
            width = bounds.width
            height = bounds.width / aspect
        } else {
            height = bounds.height
            width = bounds.height * aspect
        }
        return CGRect(
            x: (bounds.width - width) / 2,
            y: (bounds.height - height) / 2,
            width: width,
            height: height
        )
    }
}

final class DualVideoHostView: UIView {
    let avView = AVPlayerLayerView()
    let vlcContainer = VLCContainerView()

    override init(frame: CGRect) {
        super.init(frame: frame)
        backgroundColor = .black
        clipsToBounds = true
        addSubview(avView)
        addSubview(vlcContainer)
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError() }

    override func layoutSubviews() {
        super.layoutSubviews()
        avView.frame = bounds
        vlcContainer.frame = bounds
    }
}

struct VideoSurface: UIViewRepresentable {
    let player: Player
    let engineKind: Player.EngineKind
    let videoAspect: CGFloat

    func makeUIView(context: Context) -> DualVideoHostView {
        let host = DualVideoHostView()
        player.attachAVLayer(host.avView.playerLayer)
        player.attachVLCDrawable(host.vlcContainer.drawableView)
        host.avView.isHidden = (engineKind != .av)
        host.vlcContainer.isHidden = (engineKind != .vlc)
        return host
    }

    func updateUIView(_ uiView: DualVideoHostView, context: Context) {
        uiView.avView.isHidden = (engineKind != .av)
        uiView.vlcContainer.isHidden = (engineKind != .vlc)
        uiView.vlcContainer.aspectRatio = videoAspect
    }
}

/// Custom native-UIKit seek bar that mirrors the iOS 26+ Liquid Glass slider
/// appearance (opaque white pill at rest -> crystal-clear refractive glass
/// capsule on press via UIGlassEffect) while owning touch tracking directly so
/// there is zero flick momentum, zero snap-back, and zero state-machine loss
/// on rapid repeated drags.
private final class LiquidGlassSeekBarView: UIView {
    var onValueChanged: ((Double) -> Void)?
    var onEditingChanged: ((Bool, Double) -> Void)?

    private(set) var isDragging = false
    private var currentValue: CGFloat = 0
    private var isPressed = false
    private var grabOffsetX: CGFloat = 0

    // Matches native iOS 26/27 UISlider proportions: constant 6pt track
    // (magnified optically by the glass lens rather than resized) and a fuller
    // pill that expands ~1.47x on press.
    private let trackHeight: CGFloat = 6.0
    private let restThumbSize = CGSize(width: 38, height: 24)
    private let pressedThumbSize = CGSize(width: 56, height: 35)

    private let trackBackgroundView = UIView()
    private let trackFillView = UIView()
    // Decouples instant horizontal thumb tracking (never animated, zero inertia)
    // from the spring-animated press/release Liquid Glass morph on glassView.
    private let thumbPositionView = UIView()
    private let glassView = UIVisualEffectView(effect: nil)
    private let solidFillView = UIView()

    override var intrinsicContentSize: CGSize {
        CGSize(width: UIView.noIntrinsicMetric, height: 32)
    }

    override init(frame: CGRect) {
        super.init(frame: frame)
        backgroundColor = .clear
        clipsToBounds = false
        isMultipleTouchEnabled = false
        isExclusiveTouch = true

        isAccessibilityElement = true
        accessibilityLabel = "进度"
        accessibilityTraits = .adjustable

        trackBackgroundView.backgroundColor = UIColor.white.withAlphaComponent(0.30)
        trackBackgroundView.clipsToBounds = true
        trackBackgroundView.isUserInteractionEnabled = false
        addSubview(trackBackgroundView)

        trackFillView.backgroundColor = .white
        trackFillView.isUserInteractionEnabled = false
        trackFillView.autoresizingMask = [.flexibleHeight]
        trackBackgroundView.addSubview(trackFillView)

        thumbPositionView.backgroundColor = .clear
        thumbPositionView.clipsToBounds = false
        thumbPositionView.isUserInteractionEnabled = false
        thumbPositionView.bounds = CGRect(x: 0, y: 0, width: 1, height: 1)
        addSubview(thumbPositionView)

        glassView.isUserInteractionEnabled = false
        glassView.bounds = CGRect(origin: .zero, size: restThumbSize)
        glassView.center = CGPoint(x: 0.5, y: 0.5)
        if #available(iOS 26.0, *) {
            // Keep UIGlassEffect permanently installed instead of toggling
            // nil <-> UIGlassEffect (which snaps abruptly on iOS 26/27). The
            // opaque white fill inside contentView melts away smoothly to
            // reveal the already-active refractive lens underneath.
            let glass = UIGlassEffect(style: .clear)
            glass.isInteractive = true
            glass.tintColor = UIColor.white.withAlphaComponent(0.08)
            glassView.effect = glass
            glassView.cornerConfiguration = .capsule()
            glassView.clipsToBounds = false
        } else {
            glassView.effect = UIBlurEffect(style: .systemUltraThinMaterialLight)
            glassView.clipsToBounds = true
            glassView.layer.cornerRadius = restThumbSize.height / 2
            glassView.layer.cornerCurve = .continuous
            glassView.layer.borderWidth = 0.75
            glassView.layer.borderColor = UIColor.white.withAlphaComponent(0.55).cgColor
        }
        thumbPositionView.addSubview(glassView)

        solidFillView.backgroundColor = .white
        solidFillView.isUserInteractionEnabled = false
        if #available(iOS 26.0, *) {
            solidFillView.frame = CGRect(origin: .zero, size: restThumbSize)
            solidFillView.autoresizingMask = [.flexibleWidth, .flexibleHeight]
            solidFillView.cornerConfiguration = .capsule()
            solidFillView.clipsToBounds = true
            glassView.contentView.addSubview(solidFillView)
        } else {
            solidFillView.bounds = CGRect(origin: .zero, size: restThumbSize)
            solidFillView.center = CGPoint(x: 0.5, y: 0.5)
            solidFillView.clipsToBounds = false
            solidFillView.layer.cornerRadius = restThumbSize.height / 2
            solidFillView.layer.cornerCurve = .continuous
            solidFillView.layer.shadowColor = UIColor.black.cgColor
            solidFillView.layer.shadowOpacity = 0.28
            solidFillView.layer.shadowRadius = 4.0
            solidFillView.layer.shadowOffset = CGSize(width: 0, height: 1.5)
            thumbPositionView.addSubview(solidFillView)
        }

        updateAccessibilityValue()
    }

    @available(*, unavailable)
    required init?(coder: NSCoder) { fatalError() }

    func setExternalValue(_ value: Double) {
        guard !isDragging else { return }
        let clamped = CGFloat(min(max(value, 0), 1))
        if abs(currentValue - clamped) > 0.0004 {
            currentValue = clamped
            updatePositionGeometry()
            updateAccessibilityValue()
        }
    }

    override func point(inside point: CGPoint, with event: UIEvent?) -> Bool {
        // Generous vertical hit band so thumb grabs feel effortless without
        // colliding with controls below the time labels.
        bounds.insetBy(dx: -8, dy: -12).contains(point)
    }

    override func layoutSubviews() {
        super.layoutSubviews()
        updateTrackVerticalGeometry()
        updatePositionGeometry()
    }

    private var minThumbCenterX: CGFloat {
        min(restThumbSize.width / 2, bounds.width / 2)
    }

    private var maxThumbCenterX: CGFloat {
        max(bounds.width - restThumbSize.width / 2, bounds.width / 2)
    }

    private func thumbCenterX(for value: CGFloat) -> CGFloat {
        let minX = minThumbCenterX
        let maxX = maxThumbCenterX
        guard maxX > minX else { return bounds.midX }
        return minX + value * (maxX - minX)
    }

    private func value(forCenterX x: CGFloat) -> CGFloat {
        let minX = minThumbCenterX
        let maxX = maxThumbCenterX
        guard maxX > minX else { return 0 }
        return min(max((x - minX) / (maxX - minX), 0), 1)
    }

    private func updateTrackVerticalGeometry() {
        let w = bounds.width
        let targetFrame = CGRect(x: 0, y: (bounds.height - trackHeight) / 2, width: w, height: trackHeight)
        if trackBackgroundView.frame != targetFrame {
            trackBackgroundView.frame = targetFrame
        }
        let radius = trackHeight / 2
        if trackBackgroundView.layer.cornerRadius != radius {
            trackBackgroundView.layer.cornerRadius = radius
        }
    }

    private func updatePositionGeometry() {
        let w = bounds.width
        guard w > 0 else { return }
        trackFillView.frame = CGRect(x: 0, y: 0, width: w * currentValue, height: trackHeight)
        thumbPositionView.center = CGPoint(x: thumbCenterX(for: currentValue), y: bounds.midY)
    }

    private func setPressed(_ pressed: Bool, animated: Bool) {
        guard isPressed != pressed else { return }
        isPressed = pressed

        let targetBounds = CGRect(origin: .zero, size: pressed ? pressedThumbSize : restThumbSize)
        let targetRadius = targetBounds.height / 2

        let applyGeometry = {
            self.glassView.bounds = targetBounds
            if #available(iOS 26.0, *) {
                self.glassView.layoutIfNeeded()
                self.solidFillView.frame = targetBounds
            } else {
                self.glassView.layer.cornerRadius = targetRadius
                self.solidFillView.bounds = targetBounds
                self.solidFillView.layer.cornerRadius = targetRadius
            }
        }

        let applyMaterial = {
            self.solidFillView.alpha = pressed ? 0 : 1
        }

        if animated {
            // Separate spring physics for capsule expansion from a gentle
            // ease curve for opacity so the white pill melts gradually into
            // translucent Liquid Glass instead of snapping out on frame 1.
            let geomDuration: TimeInterval = pressed ? 0.38 : 0.34
            let geomDamping: CGFloat = pressed ? 0.78 : 0.86
            let geomVelocity: CGFloat = pressed ? 0.15 : 0.10
            UIView.animate(
                withDuration: geomDuration,
                delay: 0,
                usingSpringWithDamping: geomDamping,
                initialSpringVelocity: geomVelocity,
                options: [.beginFromCurrentState, .allowUserInteraction],
                animations: applyGeometry
            )

            let matDuration: TimeInterval = pressed ? 0.28 : 0.24
            let matOptions: UIView.AnimationOptions = pressed
                ? [.curveEaseOut, .beginFromCurrentState, .allowUserInteraction]
                : [.curveEaseInOut, .beginFromCurrentState, .allowUserInteraction]
            UIView.animate(
                withDuration: matDuration,
                delay: 0,
                options: matOptions,
                animations: applyMaterial
            )
        } else {
            applyGeometry()
            applyMaterial()
        }
    }

    override func touchesBegan(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard let touch = touches.first else { return }
        let x = touch.location(in: self).x
        let currentX = thumbCenterX(for: currentValue)

        isDragging = true
        if abs(x - currentX) <= 24 {
            // Grabbed the thumb directly: preserve finger offset so touching
            // the pill does not jolt playback position.
            grabOffsetX = currentX - x
        } else {
            // Tapped elsewhere on the track: jump immediately under the finger.
            grabOffsetX = 0
            currentValue = value(forCenterX: x)
            updatePositionGeometry()
            updateAccessibilityValue()
            onValueChanged?(Double(currentValue))
        }

        setPressed(true, animated: true)
        onEditingChanged?(true, Double(currentValue))
    }

    override func touchesMoved(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard isDragging, let touch = touches.first else { return }
        let x = touch.location(in: self).x + grabOffsetX
        let next = value(forCenterX: x)
        if abs(next - currentValue) > 0.0001 {
            currentValue = next
            updatePositionGeometry()
            updateAccessibilityValue()
            onValueChanged?(Double(currentValue))
            onEditingChanged?(true, Double(currentValue))
        }
    }

    override func touchesEnded(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard isDragging else { return }
        if let touch = touches.first {
            let x = touch.location(in: self).x + grabOffsetX
            currentValue = value(forCenterX: x)
            updatePositionGeometry()
            updateAccessibilityValue()
        }
        finishDragging()
    }

    override func touchesCancelled(_ touches: Set<UITouch>, with event: UIEvent?) {
        guard isDragging else { return }
        finishDragging()
    }

    private func finishDragging() {
        isDragging = false
        grabOffsetX = 0
        setPressed(false, animated: true)
        let finalVal = Double(currentValue)
        onValueChanged?(finalVal)
        onEditingChanged?(false, finalVal)
    }

    private func updateAccessibilityValue() {
        accessibilityValue = "\(Int((currentValue * 100).rounded()))%"
    }

    override func accessibilityIncrement() {
        let next = min(currentValue + 0.05, 1)
        currentValue = next
        updatePositionGeometry()
        updateAccessibilityValue()
        onValueChanged?(Double(next))
        onEditingChanged?(false, Double(next))
    }

    override func accessibilityDecrement() {
        let next = max(currentValue - 0.05, 0)
        currentValue = next
        updatePositionGeometry()
        updateAccessibilityValue()
        onValueChanged?(Double(next))
        onEditingChanged?(false, Double(next))
    }
}

/// Custom UIKit seek bar with native Liquid Glass press morph and zero inertia.
private struct SeekBar: UIViewRepresentable {
    @Binding var value: Double
    let onScrubbing: (Bool, Double) -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> LiquidGlassSeekBarView {
        let view = LiquidGlassSeekBarView(frame: .zero)
        view.setExternalValue(value)
        view.onValueChanged = { [weak coord = context.coordinator] v in
            coord?.handleValueChanged(v)
        }
        view.onEditingChanged = { [weak coord = context.coordinator] editing, v in
            coord?.handleEditingChanged(editing, value: v)
        }
        return view
    }

    func updateUIView(_ uiView: LiquidGlassSeekBarView, context: Context) {
        context.coordinator.parent = self
        uiView.setExternalValue(value)
    }

    final class Coordinator {
        var parent: SeekBar

        init(_ parent: SeekBar) {
            self.parent = parent
        }

        func handleValueChanged(_ v: Double) {
            var tx = Transaction()
            tx.animation = nil
            withTransaction(tx) {
                parent.value = v
            }
        }

        func handleEditingChanged(_ editing: Bool, value: Double) {
            parent.onScrubbing(editing, value)
        }
    }
}

struct PlayerView: View {
    private enum DragAxis { case none, horizontal, vertical }
    private enum TapSide { case left, center, right }

    @EnvironmentObject var model: AppModel
    let item: Item
    @Binding var controls: Bool
    let onClose: () -> Void
    let onDownload: () -> Void
    @StateObject private var player = Player()

    // Horizontal swipe-to-seek state
    @State private var dragAxis: DragAxis = .none
    @State private var dragStartSeconds: Double = 0
    @State private var dragTargetSeconds: Double = 0
    @State private var dragDeltaSeconds: Double = 0
    @State private var isHorizontalSeeking = false

    // Chainable double-tap skip state
    @State private var lastTapAt: Date = .distantPast
    @State private var lastTapSide: TapSide = .center
    @State private var singleTapTask: Task<Void, Never>?
    @State private var skipSide: TapSide?
    @State private var skipAccumulated = 0
    @State private var skipHideTask: Task<Void, Never>?

    // Auto-hide controls & live transfer speed
    @State private var controlsHideTask: Task<Void, Never>?
    @State private var streamSpeed: Int64 = 0
    @State private var activeSID = ""
    @State private var activeURL: URL?
    @State private var splitProbed = false

    private var showPanel: Bool { controls || !player.playing }

    var body: some View {
        ZStack {
            Color.black.ignoresSafeArea()
            if item.kind == .audio {
                Image(systemName: "music.note").font(.system(size: 72)).foregroundStyle(.white.opacity(0.5))
            }
            // Fullscreen fixed canvas: toggling floating overlays never shifts the video frame.
            VideoSurface(player: player, engineKind: player.engineKind, videoAspect: player.videoAspect)
                .opacity(item.kind == .audio ? 0 : 1)
                .ignoresSafeArea()
            gestureLayer
                .ignoresSafeArea()
            if isHorizontalSeeking {
                dragSeekHUD
            } else if let side = skipSide, skipAccumulated != 0 {
                skipHUD(side: side, delta: skipAccumulated)
            }
            if player.failed {
                LoadFailed(message: "无法播放这个文件。")
            } else if player.buffering {
                ProgressView().tint(.white).scaleEffect(1.3)
            }
            if showPanel {
                VStack(spacing: 0) {
                    topBar
                    Spacer()
                    panel
                }
                .transition(.opacity)
            }
        }
        .statusBarHidden(item.kind == .video && !showPanel)
        .task {
            guard let api = model.api else { return }
            let sid = PlaybackLog.shared.newSessionID()
            activeSID = sid
            splitProbed = false
            let ext = (item.name as NSString).pathExtension.lowercased()
            let preferNative = ["mp4", "m4v", "mov", "mp3", "m4a", "aac", "wav"].contains(ext)
            PlaybackLog.shared.record("player.tap", sid: sid, [
                ("ext", PlaybackLog.shared.safeExt(item.name)),
                ("size_bytes", "\(item.size)"),
                ("prefer", preferNative ? "av" : "vlc")
            ])
            let url = api.fileURL(item.path, sid: sid)
            activeURL = url
            player.open(url, sid: sid, preferNative: preferNative, isVideo: item.kind == .video)
        }
        .onChange(of: player.firstFrameReady) { ready in
            // Only VLC needs split-track probing; AVPlayer handles non-interleaved MP4 natively.
            guard ready, !splitProbed, player.engineKind == .vlc, let api = model.api, let url = activeURL else { return }
            let ext = (item.name as NSString).pathExtension.lowercased()
            guard item.kind == .video && ["mp4", "m4v", "mov", "3gp"].contains(ext) else { return }
            splitProbed = true
            let sid = activeSID
            Task {
                let probeStart = CFAbsoluteTimeGetCurrent()
                if let info = try? await api.media(item.path, sid: sid), !Task.isCancelled {
                    let ms = Int(((CFAbsoluteTimeGetCurrent() - probeStart) * 1000).rounded())
                    PlaybackLog.shared.record("player.media_probe_done", sid: sid, [
                        ("ms", "\(ms)"),
                        ("split", "\(info.splitTracks)"),
                        ("audio", "\(info.audioTracks)"),
                        ("ok", "true")
                    ])
                    if info.splitTracks {
                        player.reopenWithSplitTracks(url, media: info)
                    }
                } else if !Task.isCancelled {
                    let ms = Int(((CFAbsoluteTimeGetCurrent() - probeStart) * 1000).rounded())
                    PlaybackLog.shared.record("player.media_probe_done", sid: sid, [
                        ("ms", "\(ms)"),
                        ("ok", "false")
                    ])
                }
            }
        }
        .task {
            guard let api = model.api else { return }
            var lastBytes = (try? await api.streamBytes()) ?? 0
            var lastAt = Date()
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 1_000_000_000)
                guard !Task.isCancelled else { break }
                if let nowBytes = try? await api.streamBytes() {
                    let now = Date()
                    let dt = now.timeIntervalSince(lastAt)
                    if dt > 0 {
                        let diff = max(Int64(0), nowBytes - lastBytes)
                        streamSpeed = Int64(Double(diff) / dt)
                    }
                    lastBytes = nowBytes
                    lastAt = now
                }
            }
        }
        .onChange(of: player.playing) { isPlaying in
            if isPlaying {
                scheduleControlsAutoHide()
            } else {
                controlsHideTask?.cancel()
                controls = true
            }
        }
        .onAppear {
            UIApplication.shared.isIdleTimerDisabled = true
            controls = true
        }
        .onDisappear {
            singleTapTask?.cancel()
            skipHideTask?.cancel()
            controlsHideTask?.cancel()
            player.stop()
            UIApplication.shared.isIdleTimerDisabled = false
        }
    }

    private var gestureLayer: some View {
        GeometryReader { geo in
            Color.clear
                .contentShape(Rectangle())
                .gesture(
                    DragGesture(minimumDistance: 0)
                        .onChanged { v in
                            let dx = v.translation.width
                            let dy = v.translation.height
                            if dragAxis == .none {
                                guard hypot(dx, dy) >= 12 else { return }
                                if abs(dx) > abs(dy) * 1.15 {
                                    dragAxis = .horizontal
                                    singleTapTask?.cancel()
                                    skipHideTask?.cancel()
                                    controlsHideTask?.cancel()
                                    skipSide = nil
                                    skipAccumulated = 0
                                    isHorizontalSeeking = true
                                    player.scrubbing = true
                                    dragStartSeconds = player.effectiveCurrentSeconds
                                    dragTargetSeconds = dragStartSeconds
                                    dragDeltaSeconds = 0
                                } else {
                                    dragAxis = .vertical
                                    return
                                }
                            }
                            guard dragAxis == .horizontal else { return }
                            let duration = player.durationSeconds
                            guard duration > 0 else { return }
                            let span = min(max(duration * 0.5, 60), min(duration, 180))
                            let rawDelta = Double(dx / max(geo.size.width, 1)) * span
                            let target = min(max(dragStartSeconds + rawDelta, 0), duration)
                            dragTargetSeconds = target
                            dragDeltaSeconds = target - dragStartSeconds
                            var tx = Transaction()
                            tx.animation = nil
                            withTransaction(tx) {
                                player.position = target / duration
                                player.elapsed = formatClock(target)
                            }
                        }
                        .onEnded { v in
                            let axis = dragAxis
                            dragAxis = .none
                            if axis == .horizontal {
                                isHorizontalSeeking = false
                                player.scrubbing = false
                                if player.durationSeconds > 0 {
                                    player.seek(toSeconds: dragTargetSeconds)
                                }
                                scheduleControlsAutoHide()
                            } else if axis == .none {
                                handleTap(at: v.location.x, width: geo.size.width)
                            }
                        }
                )
        }
    }

    private func handleTap(at x: CGFloat, width: CGFloat) {
        let side: TapSide
        if x < width * 0.42 {
            side = .left
        } else if x > width * 0.58 {
            side = .right
        } else {
            side = .center
        }
        let now = Date()

        // Already in an active left/right skip streak: each additional rapid tap chains +15s / -15s.
        if let activeSide = skipSide, activeSide == side, (side == .left || side == .right) {
            triggerSkip(side: side)
            return
        }

        // Second tap on the same left/right side within 0.30s starts the skip streak.
        if (side == .left || side == .right), lastTapSide == side, now.timeIntervalSince(lastTapAt) < 0.30 {
            singleTapTask?.cancel()
            singleTapTask = nil
            lastTapAt = .distantPast
            skipAccumulated = 0
            triggerSkip(side: side)
            return
        }

        // Single tap candidate.
        lastTapAt = now
        lastTapSide = side
        if skipSide != nil {
            skipHideTask?.cancel()
            skipSide = nil
            skipAccumulated = 0
        }
        singleTapTask?.cancel()
        if side == .center {
            toggleControls()
        } else {
            singleTapTask = Task {
                try? await Task.sleep(nanoseconds: 250_000_000)
                guard !Task.isCancelled else { return }
                await MainActor.run { toggleControls() }
            }
        }
    }

    private func triggerSkip(side: TapSide) {
        let step = side == .right ? 15 : -15
        skipSide = side
        skipAccumulated += step
        player.skipBy(Double(step))
        skipHideTask?.cancel()
        skipHideTask = Task {
            try? await Task.sleep(nanoseconds: 700_000_000)
            guard !Task.isCancelled else { return }
            await MainActor.run {
                withAnimation(.easeOut(duration: 0.2)) {
                    skipSide = nil
                    skipAccumulated = 0
                }
            }
        }
    }

    private func toggleControls() {
        withAnimation(.easeInOut(duration: 0.2)) {
            controls.toggle()
        }
        if controls {
            scheduleControlsAutoHide()
        } else {
            controlsHideTask?.cancel()
        }
    }

    private func scheduleControlsAutoHide() {
        controlsHideTask?.cancel()
        guard player.playing && !player.scrubbing && !isHorizontalSeeking else { return }
        controlsHideTask = Task {
            try? await Task.sleep(nanoseconds: 4_000_000_000)
            guard !Task.isCancelled else { return }
            await MainActor.run {
                if player.playing && !player.scrubbing && !isHorizontalSeeking {
                    withAnimation(.easeInOut(duration: 0.2)) { controls = false }
                }
            }
        }
    }

    private var dragSeekHUD: some View {
        let delta = Int(dragDeltaSeconds.rounded())
        let sign = delta >= 0 ? "+" : ""
        let frac = player.durationSeconds > 0 ? min(max(dragTargetSeconds / player.durationSeconds, 0), 1) : 0
        return VStack(spacing: 8) {
            HStack(spacing: 6) {
                Image(systemName: delta >= 0 ? "forward.fill" : "backward.fill")
                Text("\(formatClock(dragTargetSeconds)) / \(player.total)")
                    .monospacedDigit()
                Text("(\(sign)\(delta)s)")
                    .monospacedDigit()
                    .foregroundStyle(.white.opacity(0.8))
            }
            .font(.subheadline.weight(.semibold))
            GeometryReader { g in
                ZStack(alignment: .leading) {
                    Capsule().fill(.white.opacity(0.3))
                    Capsule().fill(.white).frame(width: g.size.width * frac)
                }
            }
            .frame(width: 150, height: 4)
        }
        .foregroundStyle(.white)
        .padding(.horizontal, 18)
        .padding(.vertical, 12)
        .background(.black.opacity(0.72), in: RoundedRectangle(cornerRadius: 12))
        .allowsHitTesting(false)
    }

    private func skipHUD(side: TapSide, delta: Int) -> some View {
        let forward = delta > 0
        let label = "\(forward ? "+" : "-")\(abs(delta)) 秒"
        return HStack {
            if side == .right { Spacer() }
            VStack(spacing: 6) {
                Image(systemName: forward ? "goforward.15" : "gobackward.15")
                    .font(.title2.weight(.semibold))
                Text(label)
                    .font(.caption.weight(.semibold))
                    .monospacedDigit()
            }
            .foregroundStyle(.white)
            .padding(.horizontal, 20)
            .padding(.vertical, 14)
            .background(.black.opacity(0.65), in: RoundedRectangle(cornerRadius: 14))
            .padding(.horizontal, 28)
            if side == .left { Spacer() }
        }
        .allowsHitTesting(false)
    }

    private var topBar: some View {
        HStack(spacing: 12) {
            Button("关闭") { onClose() }
                .font(.body)
            Text(item.name)
                .font(.subheadline.weight(.semibold))
                .lineLimit(1)
                .truncationMode(.middle)
                .frame(maxWidth: .infinity)
            Button { onDownload() } label: { Image(systemName: "arrow.down.circle").font(.title3) }
                .accessibilityLabel("下载到本机")
        }
        .foregroundStyle(.white)
        .padding(.horizontal, 18)
        .padding(.vertical, 12)
        .background(.black.opacity(0.55), ignoresSafeAreaEdges: .top)
    }

    private var panel: some View {
        VStack(spacing: 6) {
            SeekBar(value: $player.position) { editing, frac in
                player.scrubbing = editing
                if editing {
                    controlsHideTask?.cancel()
                    if player.durationSeconds > 0 {
                        player.elapsed = formatClock(player.durationSeconds * frac)
                    }
                } else {
                    player.seek(to: frac)
                    scheduleControlsAutoHide()
                }
            }
            .frame(height: 32)
            HStack {
                Text(player.elapsed).monospacedDigit()
                Spacer()
                Text(player.total).monospacedDigit()
            }
            .font(.caption)
            ZStack {
                HStack(spacing: 44) {
                    Button {
                        player.skipBy(-15)
                        scheduleControlsAutoHide()
                    } label: { Image(systemName: "gobackward.15") }
                        .accessibilityLabel("后退 15 秒")
                    Button {
                        player.toggle()
                        scheduleControlsAutoHide()
                    } label: {
                        Image(systemName: player.playing ? "pause.fill" : "play.fill").font(.system(size: 34))
                    }
                    .accessibilityLabel(player.playing ? "暂停" : "播放")
                    Button {
                        player.skipBy(15)
                        scheduleControlsAutoHide()
                    } label: { Image(systemName: "goforward.15") }
                        .accessibilityLabel("前进 15 秒")
                }
                .font(.title2)
                HStack {
                    Spacer()
                    HStack(spacing: 3) {
                        Image(systemName: "arrow.down")
                        Text("\(formatSize(streamSpeed))/s")
                    }
                    .font(.caption2.monospacedDigit())
                    .foregroundStyle(.white.opacity(0.85))
                }
            }
            .padding(.bottom, 4)
        }
        .foregroundStyle(.white)
        .tint(.white)
        .padding(.horizontal, 20).padding(.vertical, 12)
        .background(.black.opacity(0.55), ignoresSafeAreaEdges: .bottom)
    }
}
