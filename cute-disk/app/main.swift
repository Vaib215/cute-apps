import AppKit

final class CuteDiskApp: NSObject, NSApplicationDelegate {
    private let model = AppModel()
    private var status: StatusController!
    private lazy var settings = SettingsWindowController(model: model)
    private lazy var setup = SetupWindowController(model: model)

    func applicationDidFinishLaunching(_ note: Notification) {
        // Single instance: login, Launchpad and Finder can all start us. A second copy asks the
        // running one to come forward and exits.
        let me = ProcessInfo.processInfo.processIdentifier
        if NSRunningApplication.runningApplications(withBundleIdentifier: "com.vaib215.cutedisk").contains(where: { $0.processIdentifier != me }) {
            DistributedNotificationCenter.default().postNotificationName(
                .init("com.vaib215.cutedisk.show"), object: nil, deliverImmediately: true)
            exit(0)
        }
        DistributedNotificationCenter.default().addObserver(forName: .init("com.vaib215.cutedisk.show"), object: nil, queue: .main) { [weak self] _ in
            self?.showMain()
        }
        if Paths.testMode, let dir = ProcessInfo.processInfo.environment["CUTEDISK_DUMP_ICONS"] { Icons.dump(to: dir) }
        if Paths.testMode { NSLog("Cute Disk: test mode (socket \(Paths.socket), cutedisk \(Paths.cutedisk), config \(Paths.config))") }

        LoginService.refreshAfterUpdate()
        installMainMenu()
        status = StatusController(model: model)
        status.showSettings = { [weak self] in self?.settings.show() }
        status.showSetup = { [weak self] in self?.setup.show() }

        model.refresh { [weak self] in
            guard let self, !self.model.reachable else { return }
            self.model.checkSetup {
                if self.model.setup == .notSetUp { self.setup.show() }
            }
        }
    }

    /// Opening the app again (Finder, Spotlight) shows setup or settings.
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows: Bool) -> Bool {
        showMain()
        return false
    }

    private func showMain() {
        if model.setup == .notSetUp { setup.show() } else { settings.show() }
    }

    /// An accessory app has no visible menu bar, but text fields still need the Edit menu's key
    /// equivalents (⌘V to paste a bot token, ⌘W to close a window).
    private func installMainMenu() {
        let main = NSMenu()
        let appItem = NSMenuItem()
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "Quit Cute Disk", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        appItem.submenu = appMenu
        main.addItem(appItem)

        let editItem = NSMenuItem()
        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Undo", action: Selector(("undo:")), keyEquivalent: "z")
        edit.addItem(withTitle: "Redo", action: Selector(("redo:")), keyEquivalent: "Z")
        edit.addItem(.separator())
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = edit
        main.addItem(editItem)

        let winItem = NSMenuItem()
        let win = NSMenu(title: "Window")
        win.addItem(withTitle: "Close", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        winItem.submenu = win
        main.addItem(winItem)
        NSApp.mainMenu = main
    }
}

signal(SIGPIPE, SIG_IGN)   // a CLI that exits before reading the password mustn't take the app down
let app = NSApplication.shared
let delegate = CuteDiskApp()
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
