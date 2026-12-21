// The voice card: a small glass card hanging under the menu-bar pet that shows what you said or the
// current step, and the reply (which fades; questions stay until answered).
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

    /// The window is a fixed transparent area under the pet; the card hangs from its top and grows down.
    static let size = CGSize(width: 400, height: 300)

    var body: some View {
        VStack(spacing: 0) {
            if caption.mode != .hidden {
                card.transition(.move(edge: .top).combined(with: .opacity))
            }
            Spacer(minLength: 0)
        }
        .frame(width: VoiceHUDView.size.width, height: VoiceHUDView.size.height)
        .animation(.spring(response: 0.3, dampingFraction: 0.85), value: caption.mode)
        .animation(.easeOut(duration: 0.2), value: caption.steps)
        .animation(.easeOut(duration: 0.2), value: caption.reply)
        .animation(.easeOut(duration: 0.2), value: caption.heard)
    }

    /// One line under the orb: what you said while it listens, else the latest step, else the state.
    private var line: String {
        if !caption.status.isEmpty, caption.mode != .working { return caption.status }
        if caption.mode == .working, let s = caption.steps.last { return s.text }
        if !caption.heard.isEmpty { return caption.heard }
        return title
    }

    var card: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 9) {
                Orb(mode: caption.mode, size: 0.75)
                Text(line)
                    .font(.system(size: 13, weight: .medium))
                    .foregroundStyle(caption.mode == .working ? .secondary : .primary)
                    .lineLimit(2)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            if !caption.reply.isEmpty {
                HStack(alignment: .firstTextBaseline, spacing: 7) {
                    if caption.multi { Circle().fill(workerColor(caption.replyWorker)).frame(width: 8, height: 8) }
                    Text(caption.reply)
                        .font(.system(size: 15, weight: .semibold))
                        .fixedSize(horizontal: false, vertical: true)
                        .lineLimit(7)
                    if caption.isQuestion {
                        Image(systemName: "mic.fill").font(.system(size: 11)).foregroundStyle(hudPink)
                    }
                }
            }
        }
        .padding(.horizontal, 14).padding(.vertical, 11)
        .frame(width: 340, alignment: .leading)
        .background(.ultraThinMaterial, in: RoundedRectangle(cornerRadius: 18))
        .background(RoundedRectangle(cornerRadius: 18).fill(.black.opacity(0.5)))
        .overlay(RoundedRectangle(cornerRadius: 18).stroke(hudPink.opacity(0.35), lineWidth: 1))
        .shadow(color: .black.opacity(0.3), radius: 14, y: 6)
        .environment(\.colorScheme, .dark)
        .padding(.top, 6)
    }

    var title: String {
        switch caption.mode {
        case .listening: caption.isQuestion ? "Your answer?" : "Listening…"
        case .working: caption.busyWorkers.count > 1 ? "Working on \(caption.busyWorkers.count) tasks" : (caption.slow ? "Still working…" : "Working…")
        case .speaking: "Speaking"
        case .stopped: "Stopped"
        case .hidden: ""
        }
    }
}

/// A soft glowing orb that breathes with the state.
struct Orb: View {
    var mode: VoiceCaption.Mode
    var size: CGFloat = 1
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
            .scaleEffect(size)
            .frame(width: 36 * size, height: 36 * size)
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

/// A click-through panel hanging under the pet (the card sits at its top).
final class VoiceHUDPanel: NSPanel {
    /// The pet's window frame; the card hangs just below it.
    var anchor: () -> NSRect? = { nil }

    init(caption: VoiceCaption) {
        super.init(contentRect: NSRect(origin: .zero, size: VoiceHUDView.size),
                   styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        isOpaque = false
        backgroundColor = .clear
        hasShadow = false
        level = .statusBar
        collectionBehavior = [.canJoinAllSpaces, .stationary, .fullScreenAuxiliary, .ignoresCycle]
        ignoresMouseEvents = true
        sharingType = UserDefaults.standard.bool(forKey: "ShowInRecordings") ? .readOnly : .none
        contentView = NSHostingView(rootView: VoiceHUDView(caption: caption))
        position()
    }
    override var canBecomeKey: Bool { false }

    func position() {
        guard let screen = NSScreen.screens.first else { return }
        let size = VoiceHUDView.size
        let a = anchor() ?? NSRect(x: screen.frame.midX, y: screen.frame.maxY - 26, width: 0, height: 26)
        let x = min(max(a.midX - size.width / 2, screen.frame.minX), screen.frame.maxX - size.width)
        setFrame(NSRect(x: x, y: a.minY - size.height, width: size.width, height: size.height), display: true)
    }
}
