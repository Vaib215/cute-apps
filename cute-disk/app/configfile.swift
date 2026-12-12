import Foundation

/// KEY=VALUE files (.env style), read loosely and edited in place so other lines survive.
enum EnvFile {
    static func read(_ path: String) -> [String: String] {
        guard let text = try? String(contentsOfFile: path, encoding: .utf8) else { return [:] }
        var out: [String: String] = [:]
        for raw in text.split(whereSeparator: \.isNewline) {
            guard let (k, v) = parse(String(raw)) else { continue }
            out[k] = v
        }
        return out
    }

    private static func parse(_ line: String) -> (String, String)? {
        var t = line.trimmingCharacters(in: .whitespaces)
        if t.isEmpty || t.hasPrefix("#") { return nil }
        if t.hasPrefix("export ") { t = String(t.dropFirst(7)) }
        guard let eq = t.firstIndex(of: "=") else { return nil }
        let k = t[..<eq].trimmingCharacters(in: .whitespaces)
        var v = t[t.index(after: eq)...].trimmingCharacters(in: .whitespaces)
        if v.count >= 2, let f = v.first, f == v.last, f == "\"" || f == "'" { v = String(v.dropFirst().dropLast()) }
        return k.isEmpty ? nil : (k, v)
    }

    /// Sets one key, keeping every other line (comments, order, unknown keys) as it was.
    /// Writes atomically and keeps the file's permissions (0600 for a new file: it holds secrets).
    static func set(_ key: String, _ value: String, in path: String) throws {
        let text = (try? String(contentsOfFile: path, encoding: .utf8)) ?? ""
        var lines = text.components(separatedBy: "\n")
        if lines.last == "" { lines.removeLast() }
        var found = false
        lines = lines.compactMap { line in
            guard let (k, _) = parse(line), k == key else { return line }
            if found { return nil }          // drop duplicates of the key
            found = true
            return "\(key)=\(value)"
        }
        if !found { lines.append("\(key)=\(value)") }
        let fm = FileManager.default
        let mode = (try? fm.attributesOfItem(atPath: path)[.posixPermissions] as? NSNumber)?.int16Value ?? 0o600
        let tmp = path + ".tmp-\(getpid())"
        try fm.createDirectory(atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true,
                               attributes: [.posixPermissions: 0o700])
        guard fm.createFile(atPath: tmp, contents: Data((lines.joined(separator: "\n") + "\n").utf8),
                            attributes: [.posixPermissions: NSNumber(value: mode)]) else {
            throw CocoaError(.fileWriteUnknown, userInfo: [NSFilePathErrorKey: tmp])
        }
        if rename(tmp, path) != 0 {
            let err = POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            try? fm.removeItem(atPath: tmp)
            throw err
        }
    }
}
