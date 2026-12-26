// Diagrams the voice agent draws on the screen to explain something: boxes, circles, arrows and words on a
// dark card. Clicks go straight through it.
import AppKit

struct Drawing {
    enum Kind: String { case text, box, circle, arrow, line }
    struct Item { var kind: Kind; var from: CGPoint; var to: CGPoint; var size: CGSize; var text: String; var color: NSColor }
    var title: String
    var items: [Item]

    static let colors: [String: NSColor] = ["white": .white, "yellow": .systemYellow, "green": .systemGreen, "blue": .systemCyan,
                                            "red": .systemRed, "orange": .systemOrange, "pink": .systemPink]

    /// From the model's arguments; positions are 0-100, from the top left. What makes no sense is left out.
    init(_ args: [String: Any]) {
        title = String((args["title"] as? String ?? "").prefix(80))
        items = (args["items"] as? [[String: Any]] ?? []).prefix(40).compactMap { a in
            func n(_ k: String) -> Double? {
                guard let v = (a[k] as? NSNumber)?.doubleValue ?? (a[k] as? String).flatMap(Double.init), v.isFinite else { return nil }
                return min(100, max(0, v))
            }
            guard let kind = Kind(rawValue: a["kind"] as? String ?? ""), let x = n("x"), let y = n("y") else { return nil }
            let text = String((a["text"] as? String ?? "").prefix(160))
            var to = CGPoint(x: x, y: y)
            switch kind {
            case .arrow, .line:
                guard let x2 = n("x2"), let y2 = n("y2"), hypot(x2 - x, y2 - y) > 1 else { return nil }
                to = CGPoint(x: x2, y: y2)
            case .text: if text.isEmpty { return nil }
            case .box, .circle: break
            }
            return Item(kind: kind, from: CGPoint(x: x, y: y), to: to, size: CGSize(width: max(4, n("w") ?? 22), height: max(4, n("h") ?? 14)),
                        text: text, color: Self.colors[a["color"] as? String ?? ""] ?? .white)
        }
    }
}

final class DrawingView: NSView {
    var drawing: Drawing { didSet { needsDisplay = true } }
    init(_ d: Drawing, frame: NSRect) { drawing = d; super.init(frame: frame) }
    required init?(coder: NSCoder) { fatalError() }
    override var isFlipped: Bool { true }

    override func draw(_ dirty: NSRect) {
        NSColor(white: 0.07, alpha: 0.93).setFill()
        NSBezierPath(roundedRect: bounds, xRadius: 22, yRadius: 22).fill()
        let head: CGFloat = drawing.title.isEmpty ? 0 : 44
        if head > 0 { write(drawing.title, in: NSRect(x: 24, y: 14, width: bounds.width - 48, height: 32), size: 20, bold: true, .white) }
        let area = NSRect(x: 24, y: head + 18, width: bounds.width - 48, height: bounds.height - head - 36)
        func at(_ p: CGPoint) -> CGPoint { CGPoint(x: area.minX + p.x / 100 * area.width, y: area.minY + p.y / 100 * area.height) }
        // Arrows first, so they end behind the shapes they connect.
        for i in drawing.items where i.kind == .arrow || i.kind == .line { stroke(i, at(i.from), at(i.to)) }
        for i in drawing.items where i.kind != .arrow && i.kind != .line {
            let c = at(i.from), w = i.size.width / 100 * area.width, h = i.size.height / 100 * area.height
            // Kept inside the card, whatever size and place the model picked.
            let r = NSRect(x: min(max(c.x - w / 2, area.minX), area.maxX - w), y: min(max(c.y - h / 2, area.minY), area.maxY - h), width: w, height: h)
            if i.kind != .text {
                let p = i.kind == .box ? NSBezierPath(roundedRect: r, xRadius: 10, yRadius: 10) : NSBezierPath(ovalIn: r)
                NSColor(white: 0.07, alpha: 1).setFill(); p.fill()
                i.color.withAlphaComponent(0.22).setFill(); p.fill()
                i.color.setStroke(); p.lineWidth = 2.5; p.stroke()
            }
            write(i.text, in: i.kind == .circle ? r.insetBy(dx: w * 0.14, dy: h * 0.14) : r.insetBy(dx: 5, dy: 3), size: 17, bold: i.kind != .text, i.kind == .text ? i.color : .white)
        }
        for i in drawing.items where (i.kind == .arrow || i.kind == .line) && !i.text.isEmpty {
            let a = at(i.from), b = at(i.to), m = CGPoint(x: (a.x + b.x) / 2, y: (a.y + b.y) / 2)
            write(i.text, in: NSRect(x: m.x - 75, y: m.y - 20, width: 150, height: 40), size: 14, bold: false, i.color, backed: true)
        }
    }

    private func stroke(_ i: Drawing.Item, _ a: CGPoint, _ b: CGPoint) {
        i.color.setStroke()
        let p = NSBezierPath()
        p.lineWidth = 3; p.lineCapStyle = .round; p.lineJoinStyle = .round
        p.move(to: a); p.line(to: b)
        if i.kind == .arrow {
            let angle = atan2(b.y - a.y, b.x - a.x)
            for turn in [2.6, -2.6] { p.move(to: b); p.line(to: CGPoint(x: b.x + 14 * cos(angle + turn), y: b.y + 14 * sin(angle + turn))) }
        }
        p.stroke()
    }

    /// Centred, and smaller until it fits.
    private func write(_ s: String, in r: NSRect, size: CGFloat, bold: Bool, _ color: NSColor, backed: Bool = false) {
        guard !s.isEmpty, r.width > 8 else { return }
        let style = NSMutableParagraphStyle(); style.alignment = .center
        var size = size, text = NSAttributedString(), h: CGFloat = 0, w: CGFloat = 0
        while true {
            text = NSAttributedString(string: s, attributes: [.font: NSFont.systemFont(ofSize: size, weight: bold ? .semibold : .medium), .foregroundColor: color, .paragraphStyle: style])
            let b = text.boundingRect(with: NSSize(width: r.width, height: 10_000), options: [.usesLineFragmentOrigin])
            h = ceil(b.height); w = ceil(b.width)
            if h <= r.height || size <= 10 { break }
            size -= 1
        }
        let box = NSRect(x: r.minX, y: r.midY - h / 2, width: r.width, height: h)
        if backed { NSColor(white: 0.07, alpha: 0.9).setFill(); NSBezierPath(roundedRect: NSRect(x: box.midX - w / 2 - 4, y: box.minY - 1, width: w + 8, height: h + 2), xRadius: 5, yRadius: 5).fill() }
        text.draw(with: box, options: [.usesLineFragmentOrigin])
    }
}

/// Shows one drawing at a time in the middle of the screen, until it's replaced, cleared or 90 s old.
final class DrawingBoard {
    private var panel: NSPanel?
    private var hide: DispatchWorkItem?

    func show(_ d: Drawing) {
        guard !d.items.isEmpty, let screen = NSScreen.main ?? NSScreen.screens.first else { clear(); return }
        let v = screen.visibleFrame, w = min(960, v.width * 0.72), h = min(w * 0.62, v.height * 0.8)
        let frame = NSRect(x: v.midX - w / 2, y: v.midY - h / 2, width: w, height: h)
        let p = panel ?? {
            let p = NSPanel(contentRect: frame, styleMask: [.borderless, .nonactivatingPanel], backing: .buffered, defer: false)
            p.isOpaque = false; p.backgroundColor = .clear; p.hasShadow = true
            p.level = .statusBar; p.ignoresMouseEvents = true
            p.collectionBehavior = [.canJoinAllSpaces, .stationary, .fullScreenAuxiliary, .ignoresCycle]
            p.sharingType = UserDefaults.standard.bool(forKey: "ShowInRecordings") ? .readOnly : .none
            return p
        }()
        panel = p
        p.setFrame(frame, display: false)
        p.contentView = DrawingView(d, frame: NSRect(origin: .zero, size: frame.size))
        p.orderFrontRegardless()
        hide?.cancel()
        let work = DispatchWorkItem { [weak self] in self?.clear() }
        hide = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 90, execute: work)
    }

    func clear() { hide?.cancel(); hide = nil; panel?.orderOut(nil); panel = nil }
}
