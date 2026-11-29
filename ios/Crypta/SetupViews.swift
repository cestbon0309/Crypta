import AVFoundation
import SwiftUI
import UniformTypeIdentifiers

/// First launch: choose how to connect to the encrypted folder.
struct SetupView: View {
    @EnvironmentObject var model: AppModel
    @State private var error: String?
    @State private var working = false

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 22) {
                    Image(systemName: "lock.rectangle.stack.fill")
                        .font(.system(size: 64)).foregroundStyle(.tint).padding(.top, 36)
                    VStack(spacing: 6) {
                        Text("Crypta").font(.largeTitle.bold())
                        Text("你的 Google Drive 加密网盘，与 rclone crypt 完全兼容。")
                            .font(.subheadline).foregroundStyle(.secondary).multilineTextAlignment(.center)
                    }
                    VStack(spacing: 12) {
                        NavigationLink { PairView() } label: {
                            option("qrcode.viewfinder", "与服务器配对", "在服务器上运行 crypta pair，扫码或输入配对码")
                        }
                        NavigationLink { ImportView() } label: {
                            option("doc.badge.gearshape", "导入 rclone.conf", "直接使用电脑上 rclone 的配置，不需要服务器")
                        }
                        Button {
                            working = true
                            Task {
                                do { try await model.configure("api/setup/demo") } catch let e { error = e.localizedDescription }
                                working = false
                            }
                        } label: {
                            option("play.circle", "先试用演示模式", "文件加密后只保存在本机，不连接 Google Drive")
                        }
                        .disabled(working)
                    }
                    .buttonStyle(.plain)
                    if let error { Text(error).font(.footnote).foregroundStyle(.red) }
                }
                .padding(.horizontal, 20)
            }
        }
    }

    private func option(_ symbol: String, _ title: String, _ detail: String) -> some View {
        HStack(spacing: 14) {
            Image(systemName: symbol).font(.title2).foregroundStyle(.tint).frame(width: 34)
            VStack(alignment: .leading, spacing: 2) {
                Text(title).font(.headline)
                Text(detail).font(.footnote).foregroundStyle(.secondary)
            }
            Spacer(minLength: 0)
            Image(systemName: "chevron.right").font(.footnote).foregroundStyle(.tertiary)
        }
        .padding(14)
        .background(Color(.secondarySystemGroupedBackground), in: RoundedRectangle(cornerRadius: 14))
        .overlay(RoundedRectangle(cornerRadius: 14).stroke(Color(.separator).opacity(0.5)))
    }
}

struct PairView: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.dismiss) private var dismiss
    @State var server = ""
    @State var code = ""
    var autoStart = false
    @State private var scanning = false
    @State private var working = false
    @State private var error: String?

    var body: some View {
        Form {
            Section {
                Button { scanning = true } label: { Label("扫描二维码", systemImage: "qrcode.viewfinder") }
            } footer: {
                Text("在服务器上运行 docker compose exec core crypta pair，终端会显示二维码和配对码。")
            }
            Section("或手动输入") {
                TextField("服务器地址，如 crypta.example.com", text: $server)
                    .keyboardType(.URL).textInputAutocapitalization(.never).autocorrectionDisabled()
                TextField("配对码，如 ABCD-EFGH", text: $code)
                    .textInputAutocapitalization(.characters).autocorrectionDisabled()
            }
            Section {
                Button { pair() } label: {
                    HStack {
                        Text("配对")
                        if working { Spacer(); ProgressView() }
                    }
                }
                .disabled(working || server.trimmingCharacters(in: .whitespaces).isEmpty || code.trimmingCharacters(in: .whitespaces).isEmpty)
            } footer: {
                if let error { Text(error).foregroundStyle(.red) }
            }
        }
        .navigationTitle("与服务器配对")
        .navigationBarTitleDisplayMode(.inline)
        .sheet(isPresented: $scanning) {
            QRScanner { text in
                scanning = false
                if let url = URL(string: text), url.scheme == "crypta",
                   let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems,
                   let s = items.first(where: { $0.name == "server" })?.value,
                   let c = items.first(where: { $0.name == "code" })?.value {
                    server = s
                    code = c
                    pair()
                } else {
                    error = "这不是 Crypta 的配对二维码。"
                }
            }
        }
        .onAppear { if autoStart, !server.isEmpty, !code.isEmpty { pair() } }
    }

    private func pair() {
        working = true
        error = nil
        Task {
            do {
                try await model.configure("api/setup/pair", ["server": server, "code": code, "name": UIDevice.current.name])
                model.pendingPair = nil
                dismiss()
            } catch let e {
                error = e.localizedDescription
            }
            working = false
        }
    }
}

struct ImportView: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.dismiss) private var dismiss
    @State private var conf = ""
    @State private var remotes: [String] = []
    @State private var remote = ""
    @State private var picking = false
    @State private var working = false
    @State private var error: String?

    var body: some View {
        Form {
            Section {
                Button { picking = true } label: { Label("选择 rclone.conf 文件", systemImage: "folder") }
                Button {
                    if let s = UIPasteboard.general.string { conf = s; inspect() }
                } label: { Label("从剪贴板粘贴", systemImage: "doc.on.clipboard") }
            } footer: {
                Text("在电脑上运行 rclone config file 可以看到配置文件的位置。文件里需要有一个建立在 Google Drive 之上的 crypt 远程。配置只保存在这台手机上。")
            }
            if !conf.isEmpty {
                Section("加密远程") {
                    if remotes.isEmpty {
                        Text("这份配置里没有 crypt 远程。").foregroundStyle(.red)
                    } else {
                        Picker("使用", selection: $remote) {
                            ForEach(remotes, id: \.self) { Text($0).tag($0) }
                        }
                    }
                }
                Section {
                    Button { apply() } label: {
                        HStack {
                            Text("连接")
                            if working { Spacer(); ProgressView() }
                        }
                    }
                    .disabled(working || remote.isEmpty)
                } footer: {
                    if let error { Text(error).foregroundStyle(.red) }
                }
            }
        }
        .navigationTitle("导入 rclone.conf")
        .navigationBarTitleDisplayMode(.inline)
        .fileImporter(isPresented: $picking, allowedContentTypes: [.item]) { result in
            guard case .success(let url) = result else { return }
            let scoped = url.startAccessingSecurityScopedResource()
            defer { if scoped { url.stopAccessingSecurityScopedResource() } }
            if let data = try? Data(contentsOf: url), data.count < 4_000_000, let s = String(data: data, encoding: .utf8) {
                conf = s
                inspect()
            } else {
                error = "读不了这个文件。"
            }
        }
    }

    private struct Remotes: Decodable { let remotes: [String]? }

    private func inspect() {
        error = nil
        Task {
            let r: Remotes? = try? await model.api?.post("api/setup/remotes", ["rcloneConf": conf])
            remotes = r?.remotes ?? []
            remote = remotes.first ?? ""
        }
    }

    private func apply() {
        working = true
        error = nil
        Task {
            do {
                try await model.configure("api/setup/rclone", ["rcloneConf": conf, "remote": remote])
                dismiss()
            } catch let e {
                error = e.localizedDescription
            }
            working = false
        }
    }
}

private struct ExportFile: Identifiable {
    let id = UUID()
    let url: URL
}

struct SettingsView: View {
    @EnvironmentObject var model: AppModel
    @State private var confirmReset = false
    @State private var confirmUnpair = false
    @State private var exportFile: ExportFile?
    @State private var logNotice: String?
    @State private var exportingLogs = false
    @AppStorage(Prefs.showThumbnails) private var showThumbnails = true

    var body: some View {
        Form {
            Section {
                Toggle("显示缩略图", isOn: $showThumbnails)
            } header: {
                Text("浏览")
            } footer: {
                Text("打开后，图片会显示缩略图。文件是加密保存的，所以第一次显示时要把图片下载下来才能生成缩略图（超过 30 MB 的图片除外），之后会保存在本机。")
            }
            Section {
                Picker("同时上传的分片数", selection: Binding(
                    get: { model.setup.parallel },
                    set: { n in
                        model.setup.parallel = n
                        Task { if let s: SetupStatus = try? await model.api?.post("api/setup/parallel", ["parallel": n]) { model.setup = s } }
                    })) {
                    ForEach([1, 2, 4, 6, 8, 12, 16], id: \.self) { Text("\($0)").tag($0) }
                }
            } header: {
                Text("上传")
            } footer: {
                Text("超过 256 MB 的文件会按 rclone chunker 的格式切成分片，几片同时上传。数值越大越快，占用的内存也越多（每片约 16 MB）。对新开始的上传生效。")
            }
            Section {
                Picker("同时下载的分片数", selection: Binding(
                    get: { model.setup.segments },
                    set: { n in
                        model.setup.segments = n
                        Task { if let s: SetupStatus = try? await model.api?.post("api/setup/segments", ["segments": n]) { model.setup = s } }
                    })) {
                    ForEach([1, 2, 4, 6, 8, 12, 16], id: \.self) { Text("\($0)").tag($0) }
                }
            } header: {
                Text("下载")
            } footer: {
                Text("下载到本机时，一个文件分成几段同时下载，每段一条连接。数值越大通常越快，网络较差时可以调小。对新开始的下载生效。")
            }
            Section("存储") {
                LabeledContent("当前", value: model.setup.demo ? "演示模式（仅本机）" : "Google Drive（rclone crypt）")
                NavigationLink { ImportView() } label: { Label("导入 rclone.conf", systemImage: "doc.badge.gearshape") }
            }
            Section {
                if model.setup.server.isEmpty {
                    NavigationLink { PairView() } label: { Label("与服务器配对", systemImage: "qrcode.viewfinder") }
                } else {
                    LabeledContent("地址", value: model.setup.server)
                    Button("取消配对", role: .destructive) { confirmUnpair = true }
                }
            } header: {
                Text("服务器")
            } footer: {
                Text("服务器是可选的：它负责离线下载，下载完成后加密上传到 Google Drive。在“文件”页右上角的 + 里添加离线下载，进度在“传输”页的“下载”里。")
            }
            Section {
                Button("退出并清除本机配置", role: .destructive) { confirmReset = true }
            } footer: {
                Text("只清除这台手机上的配置，Google Drive 里的文件不会被删除。")
            }
            Section {
                NavigationLink {
                    PlaybackBenchmarkView()
                } label: {
                    Label("播放性能自动测试", systemImage: "speedometer")
                }
                Button {
                    exportPlaybackLogs(copyOnly: false)
                } label: {
                    HStack {
                        Label("导出播放日志", systemImage: "square.and.arrow.up")
                        if exportingLogs { Spacer(); ProgressView() }
                    }
                }
                .disabled(exportingLogs)
                Button {
                    exportPlaybackLogs(copyOnly: true)
                } label: {
                    Label("复制播放日志", systemImage: "doc.on.doc")
                }
                .disabled(exportingLogs)
                Button("清空播放日志", role: .destructive) {
                    Task {
                        await PlaybackLog.shared.clear(api: model.api)
                        showLogNotice("已清空播放日志")
                    }
                }
                if let logNotice {
                    Text(logNotice).font(.footnote).foregroundStyle(.secondary)
                }
            } header: {
                Text("诊断")
            } footer: {
                Text("记录视频播放各阶段耗时用于排查加载速度。文件名、路径和云盘 ID 已自动脱敏，日志仅保存在内存中。")
            }
            Section("关于") {
                LabeledContent("版本", value: Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "")
                Text("视频播放使用 VLCKit（LGPL 2.1）。").font(.footnote).foregroundStyle(.secondary)
            }
        }
        .navigationTitle("设置")
        .onChange(of: showThumbnails) { on in
            if !on { Task { await ThumbnailStore.shared.clear() } }
        }
        .confirmationDialog("清除本机配置？", isPresented: $confirmReset, titleVisibility: .visible) {
            Button("清除", role: .destructive) { Task { try? await model.configure("api/setup/reset") } }
        }
        .confirmationDialog("取消与服务器的配对？", isPresented: $confirmUnpair, titleVisibility: .visible) {
            Button("取消配对", role: .destructive) { Task { try? await model.configure("api/setup/unpair") } }
        } message: {
            Text("如果要让这台手机的令牌失效，请在服务器上运行 crypta revoke。")
        }
        .sheet(item: $exportFile) { file in
            ActivityShareSheet(items: [file.url])
        }
    }

    private func exportPlaybackLogs(copyOnly: Bool) {
        exportingLogs = true
        let backend = model.setup.demo ? "demo" : model.setup.backend
        Task {
            let text = await PlaybackLog.shared.exportText(api: model.api, backend: backend)
            if copyOnly {
                UIPasteboard.general.string = text
                showLogNotice("已复制播放日志到剪贴板")
            } else if let url = PlaybackLog.shared.writeExportFile(text: text) {
                exportFile = ExportFile(url: url)
            } else {
                showLogNotice("生成日志文件失败")
            }
            exportingLogs = false
        }
    }

    private func showLogNotice(_ msg: String) {
        logNotice = msg
        Task {
            try? await Task.sleep(nanoseconds: 2_500_000_000)
            if logNotice == msg { logNotice = nil }
        }
    }
}

// MARK: - QR scanner

struct QRScanner: View {
    let onCode: (String) -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var denied = false

    var body: some View {
        NavigationStack {
            ZStack {
                Color.black.ignoresSafeArea()
                if denied {
                    VStack(spacing: 10) {
                        Image(systemName: "camera.fill").font(.largeTitle)
                        Text("没有相机权限").font(.headline)
                        Text("请在系统“设置 > Crypta”里允许使用相机，或者手动输入配对码。")
                            .font(.footnote).multilineTextAlignment(.center)
                    }
                    .foregroundStyle(.white).padding(30)
                } else {
                    CameraPreview(onCode: onCode, denied: $denied).ignoresSafeArea()
                    RoundedRectangle(cornerRadius: 18).stroke(.white.opacity(0.9), lineWidth: 3).frame(width: 240, height: 240)
                }
            }
            .navigationTitle("扫描配对二维码")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { ToolbarItem(placement: .cancellationAction) { Button("取消") { dismiss() } } }
            .toolbarBackground(.visible, for: .navigationBar)
        }
    }
}

private struct CameraPreview: UIViewRepresentable {
    let onCode: (String) -> Void
    @Binding var denied: Bool

    final class PreviewView: UIView {
        override class var layerClass: AnyClass { AVCaptureVideoPreviewLayer.self }
        var previewLayer: AVCaptureVideoPreviewLayer { layer as! AVCaptureVideoPreviewLayer }
    }

    final class Coordinator: NSObject, AVCaptureMetadataOutputObjectsDelegate {
        let session = AVCaptureSession()
        var onCode: ((String) -> Void)?
        private var found = false

        func metadataOutput(_ output: AVCaptureMetadataOutput, didOutput objects: [AVMetadataObject], from connection: AVCaptureConnection) {
            guard !found, let s = (objects.first as? AVMetadataMachineReadableCodeObject)?.stringValue else { return }
            found = true
            session.stopRunning()
            onCode?(s)
        }
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> PreviewView {
        let view = PreviewView()
        let c = context.coordinator
        c.onCode = onCode
        view.previewLayer.session = c.session
        view.previewLayer.videoGravity = .resizeAspectFill
        AVCaptureDevice.requestAccess(for: .video) { granted in
            DispatchQueue.main.async {
                guard granted, let device = AVCaptureDevice.default(for: .video), let input = try? AVCaptureDeviceInput(device: device), c.session.canAddInput(input) else {
                    denied = true
                    return
                }
                c.session.addInput(input)
                let output = AVCaptureMetadataOutput()
                guard c.session.canAddOutput(output) else { return }
                c.session.addOutput(output)
                output.setMetadataObjectsDelegate(c, queue: .main)
                output.metadataObjectTypes = [.qr]
                DispatchQueue.global(qos: .userInitiated).async { c.session.startRunning() }
            }
        }
        return view
    }

    func updateUIView(_ uiView: PreviewView, context: Context) {}

    static func dismantleUIView(_ uiView: PreviewView, coordinator: Coordinator) {
        coordinator.session.stopRunning()
    }
}
