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

// MARK: - Video and audio (VLC)

private func formatClock(_ seconds: Double) -> String {
    let total = max(0, Int(seconds.rounded(.down)))
    let h = total / 3600
    let m = (total % 3600) / 60
    let s = total % 60
    return h > 0 ? String(format: "%d:%02d:%02d", h, m, s) : String(format: "%02d:%02d", m, s)
}

final class Player: NSObject, ObservableObject, VLCMediaPlayerDelegate {
    let vlc: VLCMediaPlayer
    private let vlcInitMs: Int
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
    var scrubbing = false
    // VLC does not seek reliably while paused, so a seek made then is kept
    // here and applied when playback resumes.
    private var pending: Double?
    // Tracks the target time during a rapid burst of seeks/skips so chained
    // double-taps accumulate accurately before VLC finishes seeking.
    private var seekTargetSeconds: Double?
    private var seekTargetAt: Date = .distantPast
    // Playback diagnostic trace state (strictly filename-free).
    private var sid = ""
    private var openStartedAt: CFAbsoluteTime = 0
    private var firstFrameLogged = false
    private var lastLoggedState: VLCMediaPlayerState?
    private var seekLoggedAt: CFAbsoluteTime?
    private var seekTargetLogSec: Double = 0

    override init() {
        let t0 = CFAbsoluteTimeGetCurrent()
        self.vlc = VLCMediaPlayer()
        self.vlcInitMs = Int(((CFAbsoluteTimeGetCurrent() - t0) * 1000).rounded())
        super.init()
    }

    var effectiveCurrentSeconds: Double {
        if let target = seekTargetSeconds, Date().timeIntervalSince(seekTargetAt) < 1.2 {
            return target
        }
        return currentSeconds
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

    /// media.splitTracks: the file keeps the audio far from the video of the
    /// same moment, so the audio is read over a second connection. With one,
    /// VLC reconnects on every switch between the tracks and stalls after a
    /// seek.
    func open(_ url: URL, sid: String = "", media info: API.Media? = nil, resumeAt: Double? = nil) {
        self.sid = sid
        self.openStartedAt = CFAbsoluteTimeGetCurrent()
        self.firstFrameLogged = false
        self.firstFrameReady = false
        self.lastLoggedState = nil
        self.seekLoggedAt = nil

        let media = VLCMedia(url: url)
        // Core runs parallel HTTP/1.1 prefetch + 32 MiB block cache over 127.0.0.1,
        // so VLC only needs a short 300ms decode jitter cache for fast first-frame.
        media.addOption(":network-caching=300")
        media.addOption(":http-reconnect")
        if let info, info.splitTracks {
            media.addOption(":input-slave=\(url.absoluteString)")
            // The first audio track of the second connection.
            media.addOption(":audio-track=\(info.audioTracks)")
        }
        if let resumeAt, resumeAt > 0.001 {
            pending = resumeAt
        }
        PlaybackLog.shared.record("player.open_called", sid: sid, [
            ("vlc_init_ms", "\(vlcInitMs)"),
            ("net_cache_ms", "300"),
            ("split", "\(info?.splitTracks ?? false)")
        ])
        vlc.media = media
        vlc.delegate = self
        vlc.play()
    }

    func reopenWithSplitTracks(_ url: URL, media info: API.Media) {
        let pos = position
        PlaybackLog.shared.record("player.reopen_split", sid: sid, [
            ("audio_tracks", "\(info.audioTracks)"),
            ("at_pos", String(format: "%.3f", pos))
        ])
        vlc.stop()
        open(url, sid: sid, media: info, resumeAt: pos > 0.005 ? pos : nil)
    }

    func toggle() {
        if vlc.isPlaying {
            vlc.pause()
            return
        }
        // VLC ignores play() on a media that has played to its end until it
        // is stopped. It may report the end as .stopped.
        if vlc.state == .ended || vlc.state == .stopped { vlc.stop() }
        vlc.play()
    }

    func skipBy(_ deltaSeconds: Double) {
        if durationSeconds > 0 {
            let target = min(max(effectiveCurrentSeconds + deltaSeconds, 0), durationSeconds)
            seek(toSeconds: target)
        } else {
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
        seekLoggedAt = CFAbsoluteTimeGetCurrent()
        PlaybackLog.shared.record("player.seek_start", sid: sid, [
            ("pos", String(format: "%.3f", clamped)),
            ("target_s", String(format: "%.1f", seekTargetLogSec))
        ])
        position = clamped
        if vlc.isPlaying {
            pending = nil
            vlc.position = Float(clamped)
            return
        }
        pending = clamped
    }

    func stop() {
        if openStartedAt > 0 {
            let dur = Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded())
            PlaybackLog.shared.record("player.close", sid: sid, [
                ("session_ms", "\(dur)"),
                ("first_frame", "\(firstFrameLogged)")
            ])
            openStartedAt = 0
        }
        vlc.delegate = nil
        vlc.stop()
    }

    func mediaPlayerStateChanged(_ notification: Notification) {
        DispatchQueue.main.async { [self] in
            let st = vlc.state
            if st != lastLoggedState {
                lastLoggedState = st
                let dt = openStartedAt > 0 ? Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded()) : 0
                PlaybackLog.shared.record("player.vlc_state", sid: sid, [
                    ("state", stateName(st)),
                    ("elapsed_ms", "\(dt)"),
                    ("is_playing", "\(vlc.isPlaying)")
                ])
            }
            playing = vlc.isPlaying
            switch st {
            case .error: failed = true; buffering = false
            case .opening, .buffering: buffering = !vlc.isPlaying
            default: buffering = false
            }
            updateVideoAspect()
        }
    }

    func mediaPlayerTimeChanged(_ notification: Notification) {
        DispatchQueue.main.async { [self] in
            buffering = false
            playing = vlc.isPlaying
            updateVideoAspect()
            if let length = vlc.media?.length, length.intValue > 0 {
                let dur = Double(length.intValue) / 1000.0
                durationSeconds = dur
                total = formatClock(dur)
            }
            let cur = max(0, Double(vlc.time.intValue) / 1000.0)
            if !firstFrameLogged && openStartedAt > 0 {
                firstFrameLogged = true
                firstFrameReady = true
                let ttff = Int(((CFAbsoluteTimeGetCurrent() - openStartedAt) * 1000).rounded())
                let sz = vlc.videoSize
                PlaybackLog.shared.record("player.first_frame", sid: sid, [
                    ("ttff_ms", "\(ttff)"),
                    ("vlc_time_ms", "\(vlc.time.intValue)"),
                    ("dur_s", String(format: "%.1f", durationSeconds)),
                    ("video_size", "\(Int(sz.width))x\(Int(sz.height))")
                ])
            }
            if let seekAt = seekLoggedAt {
                let dtMs = Int(((CFAbsoluteTimeGetCurrent() - seekAt) * 1000).rounded())
                let tol = max(4.0, durationSeconds * 0.03)
                if abs(cur - seekTargetLogSec) <= tol || dtMs > 4000 {
                    seekLoggedAt = nil
                    PlaybackLog.shared.record("player.seek_ready", sid: sid, [
                        ("seek_ms", "\(dtMs)"),
                        ("cur_s", String(format: "%.1f", cur)),
                        ("target_s", String(format: "%.1f", seekTargetLogSec))
                    ])
                }
            }
            if let p = pending {
                guard vlc.isPlaying else { return }
                pending = nil
                vlc.position = Float(p)
                return
            }
            let recentSeek = Date().timeIntervalSince(seekTargetAt) < 0.8
            if !scrubbing && !recentSeek {
                position = Double(vlc.position)
                currentSeconds = cur
                elapsed = formatClock(cur)
                seekTargetSeconds = nil
            }
        }
    }

    private func updateVideoAspect() {
        if let tracks = vlc.media?.tracksInformation as? [[AnyHashable: Any]] {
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
        let sz = vlc.videoSize
        if sz.width > 0, sz.height > 0 {
            let ratio = sz.width / sz.height
            if abs(videoAspect - ratio) > 0.001 {
                videoAspect = ratio
            }
        }
    }
}

/// Hosts VLC's drawable inside an aspect-locked inner view so screen rotation
/// scales the video proportionally without stretching across the full screen.
private final class VLCContainerView: UIView {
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

private struct VideoSurface: UIViewRepresentable {
    let player: Player
    let videoAspect: CGFloat

    func makeUIView(context: Context) -> VLCContainerView {
        let container = VLCContainerView()
        player.vlc.drawable = container.drawableView
        return container
    }

    func updateUIView(_ uiView: VLCContainerView, context: Context) {
        uiView.aspectRatio = videoAspect
    }
}

/// Native system UISlider that preserves the platform look (including Liquid
/// Glass) while suppressing post-release momentum/inertia glide.
private struct SeekBar: UIViewRepresentable {
    @Binding var value: Double
    let onScrubbing: (Bool, Double) -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> UISlider {
        let slider = UISlider(frame: .zero)
        slider.minimumValue = 0
        slider.maximumValue = 1
        slider.value = Float(min(max(value, 0), 1))
        slider.isContinuous = true
        slider.tintColor = .white
        slider.minimumTrackTintColor = .white
        slider.maximumTrackTintColor = UIColor.white.withAlphaComponent(0.3)
        slider.accessibilityLabel = "进度"

        slider.addTarget(context.coordinator, action: #selector(Coordinator.valueChanged(_:)), for: .valueChanged)
        slider.addTarget(context.coordinator, action: #selector(Coordinator.controlEnded(_:)), for: [.touchUpInside, .touchUpOutside, .touchCancel])

        // Simultaneous zero-delay touch recognizer captures the exact physical
        // finger-up moment before Liquid Glass fluid glide can coast onward.
        let touch = UILongPressGestureRecognizer(target: context.coordinator, action: #selector(Coordinator.touchGesture(_:)))
        touch.minimumPressDuration = 0
        touch.allowableMovement = .greatestFiniteMagnitude
        touch.cancelsTouchesInView = false
        touch.delegate = context.coordinator
        slider.addGestureRecognizer(touch)
        context.coordinator.slider = slider
        return slider
    }

    func updateUIView(_ uiView: UISlider, context: Context) {
        context.coordinator.parent = self
        guard !context.coordinator.fingerDown, !context.coordinator.isFrozen else { return }
        let target = Float(min(max(value, 0), 1))
        if abs(uiView.value - target) > 0.0005 {
            uiView.setValue(target, animated: false)
        }
    }

    final class Coordinator: NSObject, UIGestureRecognizerDelegate {
        var parent: SeekBar
        weak var slider: UISlider?
        var fingerDown = false
        private var didChangeDuringTouch = false
        private var lastFingerValue: Float = 0
        private var frozenValue: Float = 0
        private var freezeUntil: Date = .distantPast

        var isFrozen: Bool { Date() < freezeUntil }

        init(_ parent: SeekBar) {
            self.parent = parent
        }

        func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldRecognizeSimultaneouslyWith otherGestureRecognizer: UIGestureRecognizer) -> Bool {
            true
        }

        private func valueForLocation(_ x: CGFloat, in slider: UISlider) -> Float {
            let track = slider.trackRect(forBounds: slider.bounds)
            guard track.width > 0 else { return slider.value }
            let frac = (x - track.minX) / track.width
            return Float(min(max(frac, 0), 1))
        }

        @objc func touchGesture(_ gr: UILongPressGestureRecognizer) {
            guard let slider else { return }
            switch gr.state {
            case .began:
                fingerDown = true
                didChangeDuringTouch = false
                freezeUntil = .distantPast
                lastFingerValue = slider.value
                parent.onScrubbing(true, Double(slider.value))
            case .changed:
                guard fingerDown else { return }
                lastFingerValue = slider.value
            case .ended, .cancelled, .failed:
                guard fingerDown else { return }
                let finalVal = didChangeDuringTouch ? lastFingerValue : valueForLocation(gr.location(in: slider).x, in: slider)
                finishDrag(slider, at: finalVal)
            default:
                break
            }
        }

        @objc func valueChanged(_ sender: UISlider) {
            if !fingerDown {
                // Reject trailing post-release momentum ticks from Liquid Glass.
                if isFrozen {
                    sender.setValue(frozenValue, animated: false)
                }
                return
            }
            didChangeDuringTouch = true
            lastFingerValue = sender.value
            let v = Double(sender.value)
            var tx = Transaction()
            tx.animation = nil
            withTransaction(tx) {
                parent.value = v
            }
            parent.onScrubbing(true, v)
        }

        @objc func controlEnded(_ sender: UISlider) {
            if fingerDown {
                finishDrag(sender, at: didChangeDuringTouch ? lastFingerValue : sender.value)
            } else if isFrozen {
                sender.setValue(frozenValue, animated: false)
            }
        }

        private func finishDrag(_ slider: UISlider, at val: Float) {
            fingerDown = false
            frozenValue = min(max(val, 0), 1)
            freezeUntil = Date().addingTimeInterval(0.45)
            slider.layer.removeAllAnimations()
            slider.setValue(frozenValue, animated: false)
            let v = Double(frozenValue)
            var tx = Transaction()
            tx.animation = nil
            withTransaction(tx) {
                parent.value = v
            }
            parent.onScrubbing(false, v)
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
            VideoSurface(player: player, videoAspect: player.videoAspect)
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
            PlaybackLog.shared.record("player.tap", sid: sid, [
                ("ext", PlaybackLog.shared.safeExt(item.name)),
                ("size_bytes", "\(item.size)")
            ])
            let url = api.fileURL(item.path, sid: sid)
            activeURL = url
            // Give 100% of startup bandwidth to VLC + core's parallel MP4 prefetcher;
            // split-track probing runs after first frame when moov is already in RAM.
            player.open(url, sid: sid)
        }
        .onChange(of: player.firstFrameReady) { ready in
            guard ready, !splitProbed, let api = model.api, let url = activeURL else { return }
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
