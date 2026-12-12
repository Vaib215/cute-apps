import AppKit
import SwiftUI
import UniformTypeIdentifiers

/// First-run window: Telegram credentials and the disk password, then `cutedisk setup` or `restore`.
final class SetupWindowController {
    private var window: NSWindow?
    private let form: SetupForm

    init(model: AppModel) {
        form = SetupForm()
        form.onSuccess = { [weak self] in
            model.didFinishSetup()
            self?.window?.close()
        }
    }

    func show() {
        if window == nil {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 520, height: 700),
                             styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
                             backing: .buffered, defer: false)
            w.title = "Set Up Cute Disk"
            w.isReleasedWhenClosed = false
            w.contentView = NSHostingView(rootView: SetupView(form: form))
            w.center()
            window = w
        }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }
}

final class SetupForm: ObservableObject {
    enum Mode: String, CaseIterable, Identifiable {
        case new = "New disk", restore = "Restore existing disk"
        var id: String { rawValue }
    }

    @Published var mode: Mode = .new
    @Published var appID = ""
    @Published var appHash = ""
    @Published var botToken = ""
    @Published var chatID = ""
    @Published var password = ""
    @Published var confirm = ""
    @Published private(set) var running = false
    @Published private(set) var error: String?
    @Published private(set) var importedFrom: String?
    var onSuccess: () -> Void = {}
    private var run: CLIRun?

    static let minPassword = 8

    init() {
        if FileManager.default.fileExists(atPath: Paths.defaultDotEnv) { importEnv(Paths.defaultDotEnv) }
    }

    func importEnv(_ path: String) {
        let env = EnvFile.read(path)
        var got = 0
        func take(_ key: String, _ field: ReferenceWritableKeyPath<SetupForm, String>) {
            if let v = env[key], !v.isEmpty { self[keyPath: field] = v; got += 1 }
        }
        take("TG_APP_ID", \.appID)
        take("TG_APP_HASH", \.appHash)
        take("TG_BOT_TOKEN", \.botToken)
        take("TG_CHAT_ID", \.chatID)
        importedFrom = got > 0 ? "Filled \(got) field\(got == 1 ? "" : "s") from \((path as NSString).lastPathComponent)" : "No Telegram keys found in \((path as NSString).lastPathComponent)"
    }

    func pickEnvFile() {
        let p = NSOpenPanel()
        p.title = "Import Telegram settings"
        p.message = "Choose a .env file with TG_APP_ID, TG_APP_HASH, TG_BOT_TOKEN and TG_CHAT_ID."
        p.showsHiddenFiles = true
        p.canChooseDirectories = false
        p.allowsMultipleSelection = false
        let def = URL(fileURLWithPath: Paths.defaultDotEnv)
        p.directoryURL = def.deletingLastPathComponent()
        p.nameFieldStringValue = def.lastPathComponent
        if p.runModal() == .OK, let url = p.url { importEnv(url.path) }
    }

    private func trimmed(_ s: String) -> String { s.trimmingCharacters(in: .whitespacesAndNewlines) }

    /// The first thing stopping the form from being submitted, or nil.
    var problem: String? {
        if trimmed(appID).isEmpty { return "Enter the API ID." }
        if Int(trimmed(appID)) == nil { return "The API ID is a number." }
        if trimmed(appHash).isEmpty { return "Enter the API hash." }
        if trimmed(botToken).isEmpty { return "Enter the bot token." }
        if trimmed(chatID).isEmpty { return "Enter the channel ID." }
        if Int64(trimmed(chatID)) == nil { return "The channel ID is a number, like -1001234567890." }
        if password.isEmpty { return "Choose a password." }
        if mode == .new {
            if password.count < Self.minPassword { return "Use at least \(Self.minPassword) characters for the password." }
            if confirm.isEmpty { return "Type the password again to confirm it." }
            if confirm != password { return "The passwords don't match." }
        }
        return nil
    }

    func submit() {
        guard problem == nil, !running, CLIRun.exists else {
            if !CLIRun.exists { error = "This build has no cutedisk engine (\(Paths.cutedisk))." }
            return
        }
        error = nil
        running = true
        let args = [mode == .new ? "setup" : "restore",
                    "--app-id", trimmed(appID), "--app-hash", trimmed(appHash),
                    "--bot-token", trimmed(botToken), "--chat-id", trimmed(chatID), "--password-stdin"]
        let pw = password
        let r = CLIRun()
        run = r
        DispatchQueue.global().async {
            let result = Result { try r.run(args, stdin: pw) }
            DispatchQueue.main.async {
                self.running = false
                self.run = nil
                switch result {
                case .success(let res) where res.code == 0:
                    self.password = ""
                    self.confirm = ""
                    self.onSuccess()
                case .success(let res):
                    self.error = res.code == 15 ? "Cancelled." : res.errorLine.prefix(1).uppercased() + res.errorLine.dropFirst()
                case .failure(let e):
                    self.error = e.localizedDescription
                }
            }
        }
    }

    func cancel() { run?.cancel() }
}

struct SetupView: View {
    @ObservedObject var form: SetupForm

    var body: some View {
        VStack(spacing: 0) {
            form_
            Divider()
            actionBar.padding(.horizontal, 20).padding(.vertical, 14)
        }
        .frame(minWidth: 480, minHeight: 560)
    }

    private var actionBar: some View {
        HStack(spacing: 10) {
            if form.running {
                ProgressView().controlSize(.small)
                Text(form.mode == .new ? "Setting up…" : "Restoring…").foregroundStyle(.secondary)
            } else if let err = form.error {
                Image(systemName: "xmark.octagon.fill").foregroundStyle(.red)
                Text(err).foregroundStyle(.red).textSelection(.enabled)
            } else if let p = form.problem {
                Text(p).foregroundStyle(.secondary)
            }
            Spacer()
            if form.running {
                Button("Cancel") { form.cancel() }
            }
            Button(form.mode == .new ? "Create Disk" : "Restore Disk") { form.submit() }
                .keyboardShortcut(.defaultAction)
                .disabled(form.problem != nil || form.running)
        }
    }

    private var form_: some View {
        Form {
            Section {
                Picker("Disk", selection: $form.mode) {
                    ForEach(SetupForm.Mode.allCases) { Text($0.rawValue).tag($0) }
                }
                .pickerStyle(.segmented)
                .labelsHidden()
            } footer: {
                Text(form.mode == .new
                     ? "Creates a new encrypted disk in your private Telegram channel."
                     : "Mounts a disk you made before, using the same channel and password.")
            }

            Section {
                FormField(title: "API ID", text: $form.appID, prompt: "1234567")
                FormField(title: "API hash", text: $form.appHash, prompt: "0123456789abcdef…")
                FormField(title: "Bot token", text: $form.botToken, prompt: "123456:ABC…", secure: true)
                FormField(title: "Channel ID", text: $form.chatID, prompt: "-1001234567890")
                HStack {
                    if let msg = form.importedFrom { Text(msg).font(.caption).foregroundStyle(.secondary) }
                    Spacer()
                    Button("Import from .env…") { form.pickEnvFile() }
                }
            } header: {
                Text("Telegram")
            } footer: {
                Text("API ID and hash come from my.telegram.org. The bot must be an admin of the private channel.")
            }

            Section {
                FormField(title: "Password", text: $form.password, secure: true)
                if form.mode == .new {
                    FormField(title: "Confirm password", text: $form.confirm, secure: true)
                }
                Label {
                    Text(form.mode == .new
                         ? "This password encrypts everything on the disk. It can't be recovered or reset: if you lose it, the data in Telegram is lost for good. Write it down somewhere safe."
                         : "Use the password you chose when you made this disk.")
                } icon: {
                    Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                }
                .font(.callout)
            } header: {
                Text("Password")
            }
        }
        .formStyle(.grouped)
    }
}
