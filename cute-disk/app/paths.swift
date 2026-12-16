import Foundation

/// Where things live. The CUTEDISK_* environment overrides exist for testing against
/// tools/fakedaemon.py; setting any of them puts the app in test mode, where it never touches
/// launchd or posts real notifications.
enum Paths {
    private static let env = ProcessInfo.processInfo.environment
    private static let home = FileManager.default.homeDirectoryForCurrentUser.path

    static let dataDir = home + "/Library/Application Support/Cute Disk"
    static let socket = env["CUTEDISK_SOCKET"] ?? dataDir + "/control.sock"
    /// Written by the engine when it stopped because Keychain access was denied.
    static let keychainMarker = dataDir + "/needs-keychain"
    static let config = env["CUTEDISK_CONFIG"] ?? dataDir + "/config.env"
    static let log = env["CUTEDISK_LOG"] ?? home + "/Library/Logs/Cute Disk.log"
    static let defaultMountpoint = home + "/Cute Disk"
    /// Default .env to prefill the setup form from (the developer checkout's Telegram credentials).
    static let defaultDotEnv = env["CUTEDISK_DOTENV"] ?? home + "/cute-apps/cute-disk/.env"

    static var cutedisk: String {
        env["CUTEDISK_BIN"] ?? Bundle.main.bundlePath + "/Contents/Resources/cutedisk"
    }

    static let testMode = ["CUTEDISK_SOCKET", "CUTEDISK_BIN", "CUTEDISK_CONFIG"].contains { env[$0] != nil }
    /// Test mode only: notifications are appended here instead of being posted.
    static let notifyLog = env["CUTEDISK_NOTIFY_LOG"]
    /// Test mode only: initial simulated status of the login services
    /// ("enabled", "notRegistered", "requiresApproval").
    static let fakeAgentStatus = env["CUTEDISK_FAKE_AGENT"]
}
