import Foundation
import SwiftUI
import UIKit

/// In-memory ring buffer for sanitized playback timing diagnostics.
/// Never records plaintext filenames, folder names, Drive IDs, or tokens.
final class PlaybackLog: @unchecked Sendable {
    static let shared = PlaybackLog()

    struct Entry {
        let ts: Int64
        let source: String
        let line: String
    }

    private let lock = NSLock()
    private var entries: [Entry] = []
    private let maxEntries = 4000

    private init() {}

    /// Generates a short random hex session ID to correlate iOS and Go core events.
    func newSessionID() -> String {
        String(UUID().uuidString.replacingOccurrences(of: "-", with: "").prefix(8)).lowercased()
    }

    /// Returns a strictly whitelisted lowercase extension (e.g. ".mp4"), never a filename.
    func safeExt(_ name: String) -> String {
        let raw = (name as NSString).pathExtension.lowercased()
        guard !raw.isEmpty, raw.count <= 8,
              raw.unicodeScalars.allSatisfy({
                  ($0.value >= 97 && $0.value <= 122) || ($0.value >= 48 && $0.value <= 57)
              }) else {
            return ".bin"
        }
        return "." + raw
    }

    func record(_ event: String, sid: String? = nil, _ fields: [(String, String)] = []) {
        var parts = [event]
        if let sid, !sid.isEmpty {
            parts.append("sid=\(sid)")
        }
        for (k, v) in fields where !k.isEmpty {
            let cleanV = v.replacingOccurrences(of: "\n", with: " ").replacingOccurrences(of: "\r", with: " ")
            parts.append("\(k)=\(cleanV)")
        }
        let entry = Entry(
            ts: Int64((Date().timeIntervalSince1970 * 1000).rounded()),
            source: "ios",
            line: parts.joined(separator: " ")
        )
        lock.lock()
        entries.append(entry)
        if entries.count > maxEntries {
            entries.removeFirst(entries.count - maxEntries)
        }
        lock.unlock()
    }

    func clear(api: API?) async {
        lock.lock()
        entries.removeAll()
        lock.unlock()
        try? await api?.clearDebugLogs()
    }

    func exportText(api: API?, backend: String, preamble: String? = nil) async -> String {
        lock.lock()
        let iosEntries = entries
        lock.unlock()

        let coreRaw = (try? await api?.debugLogs()) ?? []
        var merged: [(idx: Int, entry: Entry)] = []
        merged.reserveCapacity(iosEntries.count + coreRaw.count)
        for e in iosEntries {
            merged.append((merged.count, e))
        }
        for e in coreRaw {
            merged.append((merged.count, Entry(ts: e.ts, source: e.source, line: e.line)))
        }
        merged.sort { a, b in
            if a.entry.ts != b.entry.ts { return a.entry.ts < b.entry.ts }
            return a.idx < b.idx
        }

        let deviceInfo = await MainActor.run {
            (model: UIDevice.current.model, ios: UIDevice.current.systemVersion)
        }
        let appVer = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "unknown"
        let iso = ISO8601DateFormatter()
        iso.formatOptions = [.withInternetDateTime, .withFractionalSeconds]

        let clock = DateFormatter()
        clock.locale = Locale(identifier: "en_US_POSIX")
        clock.dateFormat = "HH:mm:ss.SSS"

        var out: [String] = [
            "# Crypta Playback Diagnostic Log",
            "# app_version: \(appVer)",
            "# ios: \(deviceInfo.ios)",
            "# device: \(deviceInfo.model)",
            "# backend: \(backend.isEmpty ? "unknown" : backend)",
            "# exported_at: \(iso.string(from: Date()))",
            "# entries: \(merged.count) (filenames and paths anonymized)",
            ""
        ]
        if let preamble, !preamble.isEmpty {
            out.append(preamble)
            out.append("")
        }
        if merged.isEmpty {
            out.append("(暂无播放日志，请先打开播放 1～2 个视频后再导出)")
        } else {
            for item in merged {
                let date = Date(timeIntervalSince1970: Double(item.entry.ts) / 1000.0)
                let src = item.entry.source.padding(toLength: 4, withPad: " ", startingAt: 0)
                out.append("\(clock.string(from: date)) [\(src)] \(item.entry.line)")
            }
        }
        return out.joined(separator: "\n") + "\n"
    }

    func writeExportFile(text: String) -> URL? {
        let fmt = DateFormatter()
        fmt.locale = Locale(identifier: "en_US_POSIX")
        fmt.dateFormat = "yyyyMMdd-HHmmss"
        let name = "crypta-playback-log-\(fmt.string(from: Date())).txt"
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(name)
        do {
            try text.write(to: url, atomically: true, encoding: .utf8)
            return url
        } catch {
            return nil
        }
    }
}

struct ActivityShareSheet: UIViewControllerRepresentable {
    let items: [Any]

    func makeUIViewController(context: Context) -> UIActivityViewController {
        UIActivityViewController(activityItems: items, applicationActivities: nil)
    }

    func updateUIViewController(_ uiViewController: UIActivityViewController, context: Context) {}
}
