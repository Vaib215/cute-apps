// Type a request instead of saying it: a small field under the pet. Shift + the voice key (⇧ Caps Lock),
// or "Type a request…" in the pet's menu. Return sends, Esc closes. The user's app stays in front.
import AppKit
import SwiftUI

private final class AskModel: ObservableObject {
    @Published var text = ""
    @Published var shown = 0   // goes up each time it opens, to put the cursor in the field
}

private struct AskView: View {
    @ObservedObject var model: AskModel
    var onSend: (String) -> Void
    @FocusState private var focused: Bool
    var body: some View {
        HStack(spacing: 10) {
            Image(systemName: "sparkle").foregroundStyle(hudPink)
            TextField("What should I do?", text: $model.text)
                .textFieldStyle(.plain)
                .font(.system(size: 15, weight: .medium))
                .focused($focused)
                .onSubmit {
                    let t = model.text.trimmingCharacters(in: .whitespacesAndNewlines)
                    if !t.isEmpty { onSend(t) }
                }
        }
        .padding(.horizontal, 16).padding(.vertical, 12)
        .frame(width: 380)
        .background(.ultraThinMaterial, in: Capsule())
        .background(Capsule().fill(.black.opacity(0.5)))
        .overlay(Capsule().stroke(hudPink.opacity(0.35), lineWidth: 1))
        .environment(\.colorScheme, .dark)
        .padding(12)
        .onChange(of: model.shown, initial: true) { focused = true }
    }
}

final class AskBar: NSPanel {
    private let model = AskModel()
    private var keyMonitor: Any?
    /// The pet's frame; the bar hangs just below it.
    var anchor: () -> NSRect? = { nil }

    init(onSend: @escaping (String) -> Void) {
        super.init(contentRect: NSRect(x: 0, y: 0, width: 404, height: 72), styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
        isOpaque = false
        backgroundColor = .clear
        level = .statusBar
        collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .ignoresCycle]
        sharingType = UserDefaults.standard.bool(forKey: "ShowInRecordings") ? .readOnly : .none
        contentView = NSHostingView(rootView: AskView(model: model) { [weak self] t in self?.close_(); onSend(t) })
    }
    override var canBecomeKey: Bool { true }

    func toggle() { isVisible ? close_() : open_() }

    private func open_() {
        guard let screen = NSScreen.screens.first else { return }
        let a = anchor() ?? NSRect(x: screen.frame.midX, y: screen.frame.maxY - 26, width: 0, height: 26)
        let x = min(max(a.midX - frame.width / 2, screen.frame.minX), screen.frame.maxX - frame.width)
        setFrameOrigin(NSPoint(x: x, y: a.minY - 4 - frame.height))
        model.text = ""
        model.shown += 1
        makeKeyAndOrderFront(nil)
        keyMonitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] e in
            if e.keyCode == 53 { self?.close_(); return nil }
            return e
        }
    }

    private func close_() {
        if let m = keyMonitor { NSEvent.removeMonitor(m); keyMonitor = nil }
        orderOut(nil)
    }

    /// Clicking anywhere else puts it away.
    override func resignKey() { super.resignKey(); close_() }
}
