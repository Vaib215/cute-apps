import Foundation
import ServiceManagement

/// "Open at login" through a launchd agent embedded in the bundle
/// (Contents/Library/LaunchAgents), so it starts with --background and is restarted after a crash.
enum LoginItem {
    private static let service = SMAppService.agent(plistName: "com.vaib215.cutetouch.login.plist")

    static var isEnabled: Bool { service.status == .enabled }
    static var needsApproval: Bool { service.status == .requiresApproval }

    static func set(_ on: Bool) {
        do {
            if on { try service.register() } else { try service.unregister() }
        } catch {
            NSLog("Cute Touch: login item \(on ? "register" : "unregister") failed: \(error)")
        }
    }

    /// Turn it on the first time the app runs; after that it's the user's switch.
    static func enableOnFirstRun() {
        let key = "LoginItemInitialized"
        guard !UserDefaults.standard.bool(forKey: key) else { return }
        UserDefaults.standard.set(true, forKey: key)
        if !isEnabled { set(true) }
    }

    /// launchd remembers the signature of the build that was registered and won't start a newer one
    /// ("needs LWCR update"): after an update, register again.
    static func refreshAfterUpdate() {
        guard let exe = Bundle.main.executableURL,
              let built = (try? FileManager.default.attributesOfItem(atPath: exe.path)[.modificationDate]) as? Date else { return }
        let key = "LoginItemBuild", stamp = "\(built.timeIntervalSince1970)"
        guard UserDefaults.standard.string(forKey: key) != stamp else { return }
        guard isEnabled else { UserDefaults.standard.set(stamp, forKey: key); return }
        service.unregister { error in
            if let error { NSLog("Cute Touch: login item refresh failed: \(error)") }
            DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
                set(true)
                if isEnabled { UserDefaults.standard.set(stamp, forKey: key) }
            }
        }
    }

    static func openSystemSettings() { SMAppService.openSystemSettingsLoginItems() }
}
