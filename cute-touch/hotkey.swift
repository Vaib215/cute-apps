// Caps Lock as the voice hotkey. macOS can't stop Caps Lock from toggling caps, so it's remapped to
// F18 with hidutil (the usual trick; lasts until restart, and we re-apply it at launch). Apps that use
// Caps Lock as a "Hyper" key (Tinycast) turn that F18 into ⌘⌃⌥⇧: a tap of all four with no other key
// in between counts too.
import AppKit
import Carbon

final class CapsLockHotkey {
    static let shared = CapsLockHotkey()
    var onPress: (() -> Void)?
    var onShiftPress: (() -> Void)?   // with Shift: type instead of talk

    private var monitors: [Any] = []
    private var hyperDownAt: TimeInterval?
    private var keyDuringHyper = false
    private var sawF18 = false
    private var lastFire: TimeInterval = 0
    private static let f18: UInt16 = 79
    private static let capsLock: UInt16 = 57

    private var hotKey: EventHotKeyRef?
    private var shiftHotKey: EventHotKeyRef?
    private var handler: EventHandlerRef?

    func setEnabled(_ on: Bool) {
        monitors.forEach(NSEvent.removeMonitor)
        monitors = []
        if let h = hotKey { UnregisterEventHotKey(h); hotKey = nil }
        if let h = shiftHotKey { UnregisterEventHotKey(h); shiftHotKey = nil }
        guard on else { return }
        Self.ensureMapping()
        // A system hotkey on F18 needs no Input Monitoring permission (the monitors below do).
        if handler == nil {
            var spec = EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))
            InstallEventHandler(GetApplicationEventTarget(), { _, event, ctx in
                guard let ctx else { return noErr }
                var id = EventHotKeyID()
                GetEventParameter(event, EventParamName(kEventParamDirectObject), EventParamType(typeEventHotKeyID), nil,
                                  MemoryLayout<EventHotKeyID>.size, nil, &id)
                Unmanaged<CapsLockHotkey>.fromOpaque(ctx).takeUnretainedValue().fire(shift: id.id == 2)
                return noErr
            }, 1, &spec, Unmanaged.passUnretained(self).toOpaque(), &handler)
        }
        RegisterEventHotKey(UInt32(kVK_F18), 0, EventHotKeyID(signature: OSType(0x4354_4B59), id: 1),
                            GetApplicationEventTarget(), 0, &hotKey)
        RegisterEventHotKey(UInt32(kVK_F18), UInt32(shiftKey), EventHotKeyID(signature: OSType(0x4354_4B59), id: 2),
                            GetApplicationEventTarget(), 0, &shiftHotKey)
        let mask: NSEvent.EventTypeMask = [.keyDown, .flagsChanged]
        if let g = NSEvent.addGlobalMonitorForEvents(matching: mask, handler: { [weak self] e in self?.handle(e) }) { monitors.append(g) }
        if let l = NSEvent.addLocalMonitorForEvents(matching: mask, handler: { [weak self] e in self?.handle(e); return e }) { monitors.append(l) }
    }

    fileprivate func fire(shift: Bool = false) {
        let now = ProcessInfo.processInfo.systemUptime
        guard now - lastFire > 0.35 else { return }
        lastFire = now
        NSLog("cutetouch hotkey: fire")
        DispatchQueue.main.async { shift ? self.onShiftPress?() : self.onPress?() }
    }

    private func handle(_ e: NSEvent) {
        let now = ProcessInfo.processInfo.systemUptime
        if e.type == .flagsChanged || e.keyCode == Self.f18 { NSLog("cutetouch hotkey: type=\(e.type.rawValue) key=\(e.keyCode) flags=\(e.modifierFlags.rawValue)") }
        switch e.type {
        case .keyDown:
            if e.keyCode == Self.f18 {
                if !e.isARepeat { sawF18 = true; fire(shift: e.modifierFlags.contains(.shift)) }
                return
            }
            if hyperDownAt != nil { keyDuringHyper = true }
        case .flagsChanged:
            if e.keyCode == Self.capsLock { fire(); return }   // not remapped (yet)
            let hyper: NSEvent.ModifierFlags = [.command, .control, .option]
            let f = e.modifierFlags.intersection(.deviceIndependentFlagsMask)
            if f.isSuperset(of: hyper) {
                if hyperDownAt == nil { hyperDownAt = now; keyDuringHyper = false }
            } else if let t = hyperDownAt, f.intersection(hyper).isEmpty {
                hyperDownAt = nil
                defer { sawF18 = false }
                if !keyDuringHyper, !sawF18, now - t < 0.8 { fire() }
            }
        default: break
        }
    }

    /// Caps Lock -> F18 on every keyboard, unless something (Tinycast) already did it.
    static func ensureMapping() {
        DispatchQueue.global(qos: .utility).async {
            let get = Process()
            get.executableURL = URL(fileURLWithPath: "/usr/bin/hidutil")
            get.arguments = ["property", "--get", "UserKeyMapping"]
            let pipe = Pipe()
            get.standardOutput = pipe
            get.standardError = FileHandle.nullDevice
            try? get.run()
            let out = String(data: pipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
            get.waitUntilExit()
            // 0x700000039 (Caps Lock) = 30064771129
            if out.contains("30064771129") { return }
            let set = Process()
            set.executableURL = URL(fileURLWithPath: "/usr/bin/hidutil")
            set.arguments = ["property", "--set",
                             #"{"UserKeyMapping":[{"HIDKeyboardModifierMappingSrc":0x700000039,"HIDKeyboardModifierMappingDst":0x70000006D}]}"#]
            set.standardOutput = FileHandle.nullDevice
            try? set.run()
            set.waitUntilExit()
        }
    }
}
