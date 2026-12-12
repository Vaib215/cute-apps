import AppKit
import SwiftUI

final class SettingsWindowController {
    private var window: NSWindow?
    private let model: AppModel
    private let settings: SettingsModel

    init(model: AppModel) {
        self.model = model
        settings = SettingsModel(app: model)
    }

    func show() {
        settings.reload()
        if window == nil {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 500, height: 560),
                             styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
                             backing: .buffered, defer: false)
            w.title = "Cute Disk Settings"
            w.isReleasedWhenClosed = false
            w.contentView = NSHostingView(rootView: SettingsView(app: model, settings: settings))
            w.center()
            window = w
        }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }
}

final class SettingsModel: ObservableObject {
    static let cacheChoices: [Int] = [5, 10, 20, 50, 100]

    @Published var cacheGB = 20
    @Published var configExists = false
    @Published var cacheChanged = false
    @Published var message: String?
    @Published var daemonState = LoginService.State.off
    @Published var appState = LoginService.State.off
    private let app: AppModel

    init(app: AppModel) {
        self.app = app
        reload()
    }

    func reload() {
        configExists = FileManager.default.fileExists(atPath: Paths.config)
        cacheGB = Int(EnvFile.read(Paths.config)["CACHE_MAX_GB"] ?? "") ?? 20
        daemonState = LoginService.daemon.state
        appState = LoginService.menuApp.state
    }

    var cacheOptions: [Int] { Set(Self.cacheChoices + [cacheGB]).sorted() }

    func setCache(_ gb: Int) {
        guard gb != cacheGB || !configExists else { return }
        do {
            try EnvFile.set("CACHE_MAX_GB", String(gb), in: Paths.config)
            cacheGB = gb
            cacheChanged = true
            message = nil
        } catch {
            message = "Couldn't save: \(error.localizedDescription)"
        }
    }

    func restartDaemon() {
        LoginService.restartDaemon()
        cacheChanged = false
        message = "Restarting Cute Disk…"
        DispatchQueue.main.asyncAfter(deadline: .now() + 2) {
            self.message = nil
            self.app.refresh()
        }
    }

    func setDaemon(_ on: Bool) {
        message = nil
        if on {
            do { try LoginService.daemon.register() } catch { message = "Couldn't turn it on: \(error.localizedDescription)" }
            app.servicesTick += 1
            DispatchQueue.main.asyncAfter(deadline: .now() + 1.5) { self.app.refresh() }
            reload()
        } else {
            app.stopDisk { self.reload() }
        }
    }

    func setMenuApp(_ on: Bool) {
        message = nil
        do {
            if on { try LoginService.menuApp.register() } else { try LoginService.menuApp.unregister() }
        } catch {
            message = "Couldn't change it: \(error.localizedDescription)"
        }
        reload()
    }

    func showLog() {
        guard FileManager.default.fileExists(atPath: Paths.log) else {
            message = "No log yet (\((Paths.log as NSString).abbreviatingWithTildeInPath))."
            return
        }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: "/usr/bin/open")
        p.arguments = ["-a", "Console", Paths.log]
        try? p.run()
    }
}

struct SettingsView: View {
    @ObservedObject var app: AppModel
    @ObservedObject var settings: SettingsModel

    var body: some View {
        Form {
            Section {
                Picker("Cache size", selection: Binding(get: { settings.cacheGB }, set: { settings.setCache($0) })) {
                    ForEach(settings.cacheOptions, id: \.self) { Text("\($0) GB").tag($0) }
                }
                .disabled(!settings.configExists)
                if settings.cacheChanged {
                    HStack {
                        Text("Applies after Cute Disk restarts.").foregroundStyle(.secondary)
                        Spacer()
                        Button("Restart Now") { settings.restartDaemon() }
                            .disabled(!app.reachable && !Paths.testMode)
                    }
                }
            } header: {
                Text("Disk")
            } footer: {
                Text(settings.configExists
                     ? "Recently used files stay on this Mac up to this size, so they open instantly. Files not yet uploaded never count against it."
                     : "Available after Cute Disk is set up.")
            }

            Section {
                Toggle("Start Cute Disk at login", isOn: Binding(
                    get: { settings.daemonState == .enabled || settings.daemonState == .needsApproval },
                    set: { settings.setDaemon($0) }))
                    .disabled(app.setup != .ready)
                if settings.daemonState == .needsApproval || settings.appState == .needsApproval {
                    HStack {
                        Label("Allow Cute Disk in Login Items", systemImage: "exclamationmark.triangle.fill")
                            .foregroundStyle(.orange)
                        Spacer()
                        Button("Open Login Items…") { LoginService.openLoginItemsSettings() }
                    }
                }
                Toggle("Show menu-bar icon at login", isOn: Binding(
                    get: { settings.appState == .enabled || settings.appState == .needsApproval },
                    set: { settings.setMenuApp($0) }))
            } header: {
                Text("Login")
            } footer: {
                Text("Cute Disk keeps the disk mounted and uploading in the background, even when the menu-bar icon is quit. Turning it off stops the disk now; files not yet uploaded stay safe on this Mac.")
            }

            Section {
                HStack {
                    Button("Show Log") { settings.showLog() }
                    Spacer()
                    Text(about).foregroundStyle(.secondary).textSelection(.enabled)
                }
                if let m = settings.message {
                    Text(m).foregroundStyle(.secondary)
                }
                if Paths.testMode {
                    Text("Test mode: \(Paths.socket)").font(.caption).foregroundStyle(.orange)
                }
            }
        }
        .formStyle(.grouped)
        .frame(minWidth: 460, minHeight: 420)
        .onReceive(app.$servicesTick) { _ in settings.reload() }
    }

    private var about: String {
        let v = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev"
        var s = "Cute Disk \(v)"
        if let dv = app.status?.version { s += " · engine \(dv)" }
        return s
    }
}
