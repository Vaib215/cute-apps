import AppKit
import SwiftUI

/// A form text field (plain or secure) backed by AppKit, so a value set through accessibility
/// (VoiceOver, password managers, UI automation) reaches the SwiftUI binding like typing does.
/// SwiftUI's own TextField/SecureField ignore AXValue changes.
struct FormField: View {
    let title: String
    @Binding var text: String
    var prompt = ""
    var secure = false

    var body: some View {
        LabeledContent(title) {
            FieldRep(title: title, text: $text, prompt: prompt, secure: secure)
                .frame(minWidth: 180, maxWidth: .infinity)
        }
    }
}

private protocol ValueReporting: NSTextField {
    var onValue: ((String) -> Void)? { get set }
}

private final class PlainField: NSTextField, ValueReporting {
    var onValue: ((String) -> Void)?
    override func setAccessibilityValue(_ v: Any?) {
        super.setAccessibilityValue(v)
        if let s = v as? String { stringValue = s; onValue?(s) }
    }
}

private final class SecretField: NSSecureTextField, ValueReporting {
    var onValue: ((String) -> Void)?
    override func setAccessibilityValue(_ v: Any?) {
        super.setAccessibilityValue(v)
        if let s = v as? String { stringValue = s; onValue?(s) }
    }
}

private struct FieldRep: NSViewRepresentable {
    let title: String
    @Binding var text: String
    let prompt: String
    let secure: Bool

    func makeCoordinator() -> Coordinator { Coordinator(text: $text) }

    func makeNSView(context: Context) -> NSTextField {
        let f: NSTextField & ValueReporting = secure ? SecretField() : PlainField()
        f.isBordered = false
        f.drawsBackground = false
        f.focusRingType = .none
        f.alignment = .right
        f.lineBreakMode = .byTruncatingTail
        f.usesSingleLineMode = true
        f.cell?.isScrollable = true
        f.placeholderString = prompt
        f.setAccessibilityLabel(title)
        f.delegate = context.coordinator
        f.onValue = { [weak coord = context.coordinator] in coord?.text.wrappedValue = $0 }
        f.stringValue = text
        return f
    }

    func updateNSView(_ f: NSTextField, context: Context) {
        context.coordinator.text = $text
        if f.stringValue != text { f.stringValue = text }
    }

    final class Coordinator: NSObject, NSTextFieldDelegate {
        var text: Binding<String>
        init(text: Binding<String>) { self.text = text }
        func controlTextDidChange(_ n: Notification) {
            if let f = n.object as? NSTextField { text.wrappedValue = f.stringValue }
        }
    }
}
