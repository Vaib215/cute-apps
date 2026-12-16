import AppKit
import Combine

/// The menu-bar icon and its menu.
final class StatusController: NSObject, NSMenuDelegate {
    private let model: AppModel
    private let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
    private let menu = NSMenu()
    private var pollTimer: Timer?
    private var animTimer: Timer?
    private var animFrame = 0
    private var menuOpen = false
    private var bag: Set<AnyCancellable> = []

    var showSettings: () -> Void = {}
    var showSetup: () -> Void = {}

    private let header = NSMenuItem()
    private let headerView = HeaderView()
    private let approval = NSMenuItem(title: "Allow Cute Disk in Login Items…", action: #selector(openLoginItems), keyEquivalent: "")
    private let openItem = NSMenuItem(title: "Open Cute Disk", action: #selector(openDisk), keyEquivalent: "o")
    private let setupItem = NSMenuItem(title: "Set Up Cute Disk…", action: #selector(setupAction), keyEquivalent: "")
    private let startItem = NSMenuItem(title: "Start Disk", action: #selector(startDisk), keyEquivalent: "")
    private let syncItem = NSMenuItem(title: "Sync Now", action: #selector(syncNow), keyEquivalent: "s")
    private let pauseItem = NSMenuItem(title: "Pause Uploads", action: #selector(togglePause), keyEquivalent: "")
    private let stopItem = NSMenuItem(title: "Stop Disk…", action: #selector(stopDisk), keyEquivalent: "")

    init(model: AppModel) {
        self.model = model
        super.init()
        item.button?.setAccessibilityLabel("Cute Disk")
        header.view = headerView
        header.isEnabled = false   // not a command: no highlight
        let settingsItem = NSMenuItem(title: "Settings…", action: #selector(settingsAction), keyEquivalent: ",")
        let quit = NSMenuItem(title: "Quit Cute Disk", action: #selector(quitApp), keyEquivalent: "q")
        quit.toolTip = "Quits the menu-bar icon only; the disk keeps running."
        stopItem.toolTip = "Unmounts the disk and stops it until you start it again."
        for i in [header, approval, .separator(), openItem, setupItem, startItem, syncItem, pauseItem,
                  .separator(), settingsItem, .separator(), stopItem, quit] {
            if i.action != nil { i.target = self }
            menu.addItem(i)
        }
        menu.autoenablesItems = false
        menu.delegate = self
        item.menu = menu

        model.objectWillChange
            .receive(on: RunLoop.main)
            .sink { [weak self] in DispatchQueue.main.async { self?.update() } }
            .store(in: &bag)
        update()
        schedulePolling()
    }

    // MARK: polling

    private func schedulePolling() {
        pollTimer?.invalidate()
        let t = Timer(timeInterval: menuOpen ? 2 : 10, repeats: true) { [weak self] _ in self?.model.refresh() }
        RunLoop.main.add(t, forMode: .common)   // keeps firing while the menu is tracking
        pollTimer = t
    }

    func menuWillOpen(_ menu: NSMenu) {
        menuOpen = true
        model.refresh()
        if model.setup != .ready || !model.reachable { model.checkSetup() }
        schedulePolling()
    }

    func menuDidClose(_ menu: NSMenu) {
        menuOpen = false
        schedulePolling()
    }

    // MARK: rendering

    private func update() {
        let s = model.status
        let state = model.state
        let running = model.reachable

        let (headline, sub) = headlineText()
        var lines: [String] = []
        if running, let s {
            var parts = ["\(Fmt.bytes(s.usedBytes ?? 0)) on disk"]
            if let max = s.cacheMaxBytes, max > 0 {
                parts.append("cache \(Fmt.bytes(s.cacheBytes ?? 0)) of \(Fmt.bytes(max))")
            }
            lines.append(parts.joined(separator: " · "))
            if let sub { lines.append(sub) }
            else if let d = Fmt.date(s.lastUpload) { lines.append("Last upload \(Fmt.ago(d))") }
        } else if let sub {
            lines.append(sub)
        }
        let progress = running && state == "uploading" ? s?.progress : nil
        headerView.show(headline, lines, problem: state == "error" || (model.actionError != nil && running), progress: progress)

        approval.isHidden = LoginService.daemon.state != .needsApproval
        openItem.isHidden = model.setup == .notSetUp
        openItem.isEnabled = running && (s?.mounted ?? false)
        setupItem.isHidden = model.setup != .notSetUp
        startItem.isHidden = running || model.setup != .ready
        syncItem.isHidden = !running
        syncItem.title = model.syncing ? "Syncing…" : "Sync Now"
        syncItem.isEnabled = !model.syncing && state != "paused"
        pauseItem.isHidden = !running
        pauseItem.title = state == "paused" ? "Resume Uploads" : "Pause Uploads"
        stopItem.isHidden = !running

        updateIcon()
    }

    private func headlineText() -> (String, String?) {
        if model.actionError != nil, model.reachable, model.status?.state != "error" {
            return (model.actionError!, nil)
        }
        guard model.reachable, let s = model.status else {
            switch model.setup {
            case .notSetUp: return ("Cute Disk isn't set up yet", "Set it up to mount your Telegram disk.")
            case .engineMissing: return ("Cute Disk engine missing", "This build has no bundled cutedisk.")
            case .unknown: return ("Checking…", nil)
            case .ready:
                if LoginService.daemon.state == .needsApproval {
                    return ("Waiting for approval", "Allow Cute Disk in System Settings → Login Items.")
                }
                if model.actionError == nil, FileManager.default.fileExists(atPath: Paths.keychainMarker) {
                    return ("Cute Disk needs Keychain permission",
                            "Click Start Disk, then Always Allow (it asks for your Mac password). macOS asks once after each update.")
                }
                return ("Cute Disk isn't running", model.actionError ?? "Files you haven't uploaded are safe on this Mac.")
            }
        }
        switch s.state ?? "" {
        case "synced": return ("All synced", nil)
        case "uploading":
            guard let p = s.progress, let total = s.batchTotalBytes else {
                var h = "Uploading \(Fmt.bytes(s.pendingBytes))"
                if let r = s.uploadRateBps, r > 0 { h += " · \(Fmt.rate(r))" }
                return (h, nil)
            }
            let left = max(0, total - (s.batchDoneBytes ?? 0))
            var sub = "\(Fmt.bytes(left)) of \(Fmt.bytes(total)) left"
            if let r = s.uploadRateBps, r > 0 { sub += " · \(Fmt.rate(r))" }
            if let eta = s.etaSeconds { sub += " · \(Fmt.timeLeft(eta))" }
            return ("Uploading · \(Int(p * 100))%", sub)
        case "paused":
            return ("Paused", s.pendingBytes > 0 ? "\(Fmt.bytes(s.pendingBytes)) waiting to upload" : nil)
        case "offline":
            return ("Offline: retrying", s.pendingBytes > 0 ? "\(Fmt.bytes(s.pendingBytes)) waiting to upload" : nil)
        case "error": return (s.lastError?.isEmpty == false ? s.lastError! : "Something went wrong", nil)
        case "starting": return ("Starting…", nil)
        default: return (s.state ?? "Unknown state", nil)
        }
    }

    private func updateIcon() {
        let state = model.reachable ? (model.status?.state ?? "") : "stopped"
        let uploading = state == "uploading" || model.syncing
        if uploading && animTimer == nil {
            let t = Timer(timeInterval: 0.6, repeats: true) { [weak self] _ in
                guard let self else { return }
                self.animFrame = (self.animFrame + 1) % 2
                self.item.button?.image = Icons.image(for: "uploading", frame: self.animFrame)
            }
            RunLoop.main.add(t, forMode: .common)
            animTimer = t
        } else if !uploading {
            animTimer?.invalidate()
            animTimer = nil
        }
        item.button?.image = Icons.image(for: uploading ? "uploading" : state, frame: animFrame)
        item.button?.appearsDisabled = state == "stopped"
        item.button?.toolTip = "Cute Disk: " + headlineText().0
    }

    // MARK: actions

    @objc private func openDisk() { NSWorkspace.shared.open(URL(fileURLWithPath: model.mountpoint)) }
    @objc private func syncNow() { model.sync() }
    @objc private func togglePause() { model.setPaused(model.state != "paused") }
    @objc private func settingsAction() { showSettings() }
    @objc private func setupAction() { showSetup() }
    @objc private func startDisk() { model.startDisk() }
    @objc private func openLoginItems() { LoginService.openLoginItemsSettings() }
    @objc private func quitApp() { NSApp.terminate(nil) }

    @objc private func stopDisk() {
        NSApp.activate(ignoringOtherApps: true)
        let a = NSAlert()
        a.messageText = "Stop Cute Disk?"
        a.informativeText = "The disk is unmounted and stays stopped until you start it again from this menu. "
            + "Files that haven't uploaded yet stay safe on this Mac and upload when Cute Disk starts again."
        a.addButton(withTitle: "Stop Disk")
        a.addButton(withTitle: "Cancel")
        if a.runModal() == .alertFirstButtonReturn { model.stopDisk() }
    }
}

/// The menu's status block: a bold headline and a few secondary lines. A real view (not disabled
/// items) so it stays readable and redraws while the menu is open.
final class HeaderView: NSView {
    private let title = NSTextField(wrappingLabelWithString: "")
    private let detail = NSTextField(wrappingLabelWithString: "")
    private let bar = NSProgressIndicator()
    private let width: CGFloat = 300

    init() {
        super.init(frame: NSRect(x: 0, y: 0, width: 300, height: 40))
        title.font = .boldSystemFont(ofSize: NSFont.systemFontSize)
        detail.font = .menuFont(ofSize: NSFont.smallSystemFontSize + 1)
        detail.textColor = .secondaryLabelColor
        for l in [title, detail] {
            l.preferredMaxLayoutWidth = width - 28
            l.isSelectable = false
            addSubview(l)
        }
        bar.style = .bar
        bar.isIndeterminate = false
        bar.minValue = 0
        bar.maxValue = 1
        bar.controlSize = .small
        bar.isHidden = true
        addSubview(bar)
        setAccessibilityElement(true)
        setAccessibilityRole(.group)
    }

    required init?(coder: NSCoder) { fatalError() }

    func show(_ headline: String, _ lines: [String], problem: Bool, progress: Double? = nil) {
        title.stringValue = headline
        title.textColor = problem ? .systemRed : .labelColor
        detail.stringValue = lines.joined(separator: "\n")
        detail.isHidden = lines.isEmpty
        bar.isHidden = progress == nil
        if let progress { bar.doubleValue = progress }
        setAccessibilityLabel(([headline] + lines).joined(separator: ". "))
        layoutLabels()
    }

    private func layoutLabels() {
        let inner = width - 28
        let t = title.sizeThatFits(NSSize(width: inner, height: .greatestFiniteMagnitude))
        let d = detail.isHidden ? .zero : detail.sizeThatFits(NSSize(width: inner, height: .greatestFiniteMagnitude))
        let barH: CGFloat = bar.isHidden ? 0 : 12
        let h = 6 + t.height + barH + (detail.isHidden ? 0 : 2 + d.height) + 6
        setFrameSize(NSSize(width: width, height: h))
        title.frame = NSRect(x: 14, y: h - 6 - t.height, width: inner, height: t.height)
        bar.frame = NSRect(x: 14, y: h - 6 - t.height - barH + 1, width: inner, height: 10)
        detail.frame = NSRect(x: 14, y: 6, width: inner, height: d.height)
    }
}

/// Template menu-bar images: a drive with a small state badge cut into its corner.
enum Icons {
    private static var cache: [String: NSImage] = [:]

    static func image(for state: String, frame: Int = 0) -> NSImage {
        let badge: String? = switch state {
        case "synced": "checkmark.circle.fill"
        case "uploading": frame == 0 ? "arrow.up.circle.fill" : "arrow.up.circle"
        case "paused": "pause.circle.fill"
        case "offline": "xmark.circle.fill"
        case "error": "exclamationmark.circle.fill"
        case "starting": "ellipsis.circle.fill"
        default: nil
        }
        let key = badge ?? "none"
        if let img = cache[key] { return img }
        let size = NSSize(width: 22, height: 17)
        let img = NSImage(size: size, flipped: false) { _ in
            let drive = symbol("externaldrive.fill", 13)
            let ds = drive.size
            drive.draw(in: NSRect(x: 0.5, y: size.height - ds.height - 1.5, width: ds.width, height: ds.height))
            if let badge {
                let b = symbol(badge, 7.5)
                let bs = b.size
                let r = NSRect(x: size.width - bs.width - 0.25, y: 0.25, width: bs.width, height: bs.height)
                NSGraphicsContext.current?.compositingOperation = .destinationOut
                NSBezierPath(ovalIn: r.insetBy(dx: -1.4, dy: -1.4)).fill()
                NSGraphicsContext.current?.compositingOperation = .sourceOver
                b.draw(in: r)
            }
            return true
        }
        img.isTemplate = true
        img.accessibilityDescription = "Cute Disk"
        cache[key] = img
        return img
    }

    /// Test hook (CUTEDISK_DUMP_ICONS=dir): writes every state's icon as PNG, black on clear.
    static func dump(to dir: String) {
        for state in ["synced", "uploading", "paused", "offline", "error", "starting", "stopped"] {
            for frame in state == "uploading" ? [0, 1] : [0] {
                let img = image(for: state, frame: frame)
                let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: 88, pixelsHigh: 72, bitsPerSample: 8,
                                           samplesPerPixel: 4, hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB,
                                           bytesPerRow: 0, bitsPerPixel: 0)!
                NSGraphicsContext.saveGraphicsState()
                NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
                img.draw(in: NSRect(x: 0, y: 0, width: 88, height: 72))
                NSGraphicsContext.restoreGraphicsState()
                let name = state + (state == "uploading" ? "-\(frame)" : "")
                try? rep.representation(using: .png, properties: [:])?.write(to: URL(fileURLWithPath: "\(dir)/icon-\(name).png"))
            }
        }
    }

    private static func symbol(_ name: String, _ pt: CGFloat) -> NSImage {
        let cfg = NSImage.SymbolConfiguration(pointSize: pt, weight: .regular)
        return NSImage(systemSymbolName: name, accessibilityDescription: nil)?.withSymbolConfiguration(cfg) ?? NSImage()
    }
}
