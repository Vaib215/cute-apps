import Foundation
import UserNotifications

/// "All files are safely in Telegram" after a long upload, and errors (at most one per 10 minutes
/// per distinct message).
final class Notifier {
    private var uploadStarted: Date?
    private var lastErrorPost: [String: Date] = [:]
    private var authorized: Bool?

    func observe(previous: DiskStatus?, current: DiskStatus?) {
        let now = Date()
        let state = current?.state
        if state == "uploading" {
            if uploadStarted == nil { uploadStarted = now }
        } else if state == "synced" {
            if let start = uploadStarted, previous?.state == "uploading", now.timeIntervalSince(start) > 30 {
                post(title: "Cute Disk", body: "All files are safely in Telegram.")
            }
            uploadStarted = nil
        }
        if state == "error", let msg = current?.lastError, !msg.isEmpty {
            if let last = lastErrorPost[msg], now.timeIntervalSince(last) < 600 { return }
            lastErrorPost[msg] = now
            post(title: "Cute Disk problem", body: msg)
        }
    }

    private func post(title: String, body: String) {
        if Paths.testMode {
            NSLog("Cute Disk [test]: notification: \(title): \(body)")
            if let path = Paths.notifyLog {
                let line = "\(ISO8601DateFormatter().string(from: Date()))\t\(title)\t\(body)\n"
                if let h = FileHandle(forWritingAtPath: path) {
                    h.seekToEndOfFile()
                    h.write(Data(line.utf8))
                    try? h.close()
                } else {
                    FileManager.default.createFile(atPath: path, contents: Data(line.utf8))
                }
            }
            return
        }
        let center = UNUserNotificationCenter.current()
        let deliver = {
            let content = UNMutableNotificationContent()
            content.title = title
            content.body = body
            center.add(UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil))
        }
        if authorized == true { deliver(); return }
        center.requestAuthorization(options: [.alert, .sound]) { ok, _ in
            self.authorized = ok
            if ok { deliver() }
        }
    }
}
