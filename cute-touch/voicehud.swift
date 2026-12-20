// The voice HUD: a glass panel at the bottom centre of the screen that shows what you said,
// what the agent is doing, and its reply (which fades; questions stay until answered).
import AppKit
import SwiftUI

let hudPink = Color(red: 1, green: 0.38, blue: 0.55)

/// Same colours as the cute-desktop cursors: voice = pink, voice2 = blue, voice3 = green, voice4 = orange…
func workerColor(_ w: String) -> Color {
    let others = [Color(red: 0.3, green: 0.62, blue: 1), Color(red: 0.36, green: 0.85, blue: 0.5),
                  Color(red: 1, green: 0.7, blue: 0.25), Color(red: 0.72, green: 0.5, blue: 1)]
    guard w.hasPrefix("voice"), let n = Int(w.dropFirst(5)), n >= 2 else { return hudPink }
    return others[(n - 2) % others.count]
}

struct VoiceHUDView: View {
    @ObservedObject var caption: VoiceCaption

    var body: some View {
        VStack {
            Spacer(minLength: 0)
            if caption.mode != .hidden {
                card
                    .transition(.move(edge: .bottom).combined(with: .opacity))
            }
        }
        .frame(width: VoiceHUDView.size.width, height: VoiceHUDView.size.height)
        .animation(.spring(response: 0.32, dampingFraction: 0.86), value: caption.mode)
        .animation(.easeOut(duration: 0.2), value: caption.steps)
        .animation(.easeOut(duration: 0.25), value: caption.reply)
    }

    static let size = CGSize(width: 600, height: 420)

    var card: some View {
        VStack(alignment: .leading, spacing: 12) {
            header
            if !caption.heard.isEmpty {
                HStack(alignment: .firstTextBaseline, spacing: 8) {
                    Text("You").font(.system(size: 12, weight: .bold)).foregroundStyle(.secondary)
                    Text(caption.heard).font(.system(size: 16, weight: .medium)).lineLimit(3)
                }
            }
            if !caption.steps.isEmpty {
                VStack(alignment: .leading, spacing: 5) {
                    let shown = Array(caption.steps.suffix(caption.multi ? 5 : 4))
                    ForEach(Array(shown.enumerated()), id: \.offset) { i, s in
                        // The newest step of each running worker is "in progress".
                        let live = caption.busyWorkers.contains(s.worker) && caption.mode != .stopped
                            && !shown[(i + 1)...].contains { $0.worker == s.worker }
                        HStack(spacing: 8) {
                            Image(systemName: live ? "ellipsis.circle" : "checkmark.circle.fill")
                                .foregroundStyle(live ? workerColor(s.worker) : (caption.multi ? workerColor(s.worker).opacity(0.8) : .green.opacity(0.85)))
                                .symbolEffect(.pulse, isActive: live)
                            Text(s.text).font(.system(size: 13)).foregroundStyle(.secondary).lineLimit(1)
                        }
                    }
                }
            }
            if !caption.reply.isEmpty {
                VStack(alignment: .leading, spacing: 6) {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        if caption.multi { Circle().fill(workerColor(caption.replyWorker)).frame(width: 9, height: 9) }
                        Text(caption.reply)
                        .font(.system(size: 18, weight: .semibold))
                        .fixedSize(horizontal: false, vertical: true)
                        .lineLimit(8)
                    }
                    if caption.isQuestion {
                        Label("Answer by voice", systemImage: "mic.fill")
                            .font(.system(size: 12, weight: .medium)).foregroundStyle(hudPink)
                    }
                }
                .padding(12)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(RoundedRectangle(cornerRadius: 14).fill(.white.opacity(0.07)))
            }
        }
        .padding(18)
        .frame(width: 560, alignment: .leading)
        .background(.ultraThinMaterial, in: RoundedRectangle(cornerRadius: 24))
        .background(RoundedRectangle(cornerRadius: 24).fill(.black.opacity(0.55)))
        .overlay(RoundedRectangle(cornerRadius: 24).stroke(hudPink.opacity(0.45), lineWidth: 1))
        .shadow(color: .black.opacity(0.35), radius: 24, y: 10)
        .environment(\.colorScheme, .dark)
        .padding(.bottom, 18)
    }

    var header: some View {
        HStack(spacing: 10) {
            Orb(mode: caption.mode)
            VStack(alignment: .leading, spacing: 1) {
                Text(title).font(.system(size: 14, weight: .bold))
                if !caption.status.isEmpty {
                    Text(caption.status).font(.system(size: 12)).foregroundStyle(.secondary).lineLimit(1)
                }
            }
            Spacer()
            if caption.mode == .working || caption.mode == .listening || caption.mode == .speaking {
                Text("say \u{201C}stop\u{201D} or esc esc").font(.system(size: 11)).foregroundStyle(.tertiary)
            }
        }
    }

    var title: String {
        switch caption.mode {
        case .listening: caption.isQuestion ? "Needs your answer" : "Listening"
        case .working:
            caption.busyWorkers.count > 1 ? "Working on \(caption.busyWorkers.count) tasks" : (caption.slow ? "Still working…" : "Working")
        case .speaking: "Speaking"
        case .stopped: "Stopped"
        case .hidden: ""
        }
    }
}

/// A soft glowing orb that breathes with the state.
struct Orb: View {
    var mode: VoiceCaption.Mode
    var body: some View {
        TimelineView(.animation) { t in
            let p = (sin(t.date.timeIntervalSinceReferenceDate * (mode == .working ? 5 : 3)) + 1) / 2
            ZStack {
                Circle().fill(color.opacity(0.25)).frame(width: 30 + 6 * p, height: 30 + 6 * p)
                Circle().fill(LinearGradient(colors: [color, color.opacity(0.6)], startPoint: .topLeading, endPoint: .bottomTrailing))
                    .frame(width: 20, height: 20)
                Image(systemName: icon).font(.system(size: 9, weight: .bold)).foregroundStyle(.white)
            }
            .frame(width: 36, height: 36)
        }
    }
    var color: Color {
        switch mode {
        case .listening: hudPink
        case .working: Color(red: 0.36, green: 0.6, blue: 1)
        case .speaking: Color(red: 0.7, green: 0.5, blue: 1)
        case .stopped: .gray
        case .hidden: .clear
        }
    }
    var icon: String {
        switch mode {
        case .listening: "mic.fill"
        case .working: "cursorarrow"
        case .speaking: "speaker.wave.2.fill"
        case .stopped: "stop.fill"
        case .hidden: "mic.fill"
        }
    }
}

/// Turns a cute-desktop result line into something a person would say.
/// `clicked 6 "Wi-Fi"` → `Clicked "Wi-Fi"`, `typed into 17 "Search"` → `Typed into "Search"`.
func humanStep(_ summary: String, cmd: String) -> String {
    var s = summary.trimmingCharacters(in: .whitespaces)
    if s.hasPrefix("app \"") { s = "Looked at " + s.dropFirst(4) }
    s = s.replacingOccurrences(of: #"^(\w+(?: into)?) \d+ "#, with: "$1 ", options: .regularExpression)
    s = s.replacingOccurrences(of: #"^(\w+) \d+$"#, with: "$1", options: .regularExpression)
    if s.hasPrefix("error:") { s = "Retrying: " + s.dropFirst(6).trimmingCharacters(in: .whitespaces) }
    if s.isEmpty || s.hasPrefix("(") {
        let parts = cmd.split(separator: " ")
        s = parts.count > 1 ? String(parts[1]).capitalized : "Working"
    }
    return s.prefix(1).uppercased() + s.dropFirst()
}

/// A click-through panel at the bottom centre (only the stop button takes the mouse).
final class VoiceHUDPanel: NSPanel {
    init(caption: VoiceCaption) {
        super.init(contentRect: NSRect(origin: .zero, size: VoiceHUDView.size),
                   styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        isOpaque = false
        backgroundColor = .clear
        hasShadow = false
        level = .statusBar
        collectionBehavior = [.canJoinAllSpaces, .stationary, .fullScreenAuxiliary, .ignoresCycle]
        ignoresMouseEvents = true
        contentView = NSHostingView(rootView: VoiceHUDView(caption: caption))
        position()
    }
    override var canBecomeKey: Bool { false }

    func position() {
        guard let screen = NSScreen.main ?? NSScreen.screens.first else { return }
        let v = screen.visibleFrame
        setFrame(NSRect(x: v.midX - VoiceHUDView.size.width / 2, y: v.minY, width: VoiceHUDView.size.width,
                        height: VoiceHUDView.size.height), display: true)
    }
}
