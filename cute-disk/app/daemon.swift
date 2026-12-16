import Foundation

/// The daemon's `Status` (docs/control-api.md). Every field is optional so an older or newer
/// daemon never breaks decoding.
struct DiskStatus: Decodable, Equatable {
    var version: String?
    var state: String?
    var mounted: Bool?
    var mountpoint: String?
    var usedBytes: Int64?
    var dirtyBytes: Int64?
    var uploadingBytes: Int64?
    var uploadRateBps: Double?
    var downloadRateBps: Double?
    var cacheBytes: Int64?
    var cacheMaxBytes: Int64?
    var packs: Int?
    var lastUpload: String?
    var lastSnapshot: String?
    var lastError: String?
    var batchDoneBytes: Int64?
    var batchTotalBytes: Int64?   // 0 when nothing is waiting
    var etaSeconds: Int64?

    /// 0...1 for the current upload batch, or nil when there's nothing to show.
    var progress: Double? {
        guard let total = batchTotalBytes, total > 0 else { return nil }
        return min(1, max(0, Double(batchDoneBytes ?? 0) / Double(total)))
    }

    /// Not yet uploaded. The pack being uploaded is built from still-dirty blocks, so it's
    /// (about) a subset of dirtyBytes: the larger of the two, never the sum.
    var pendingBytes: Int64 { max(dirtyBytes ?? 0, uploadingBytes ?? 0) }
}

enum ControlError: LocalizedError {
    case notRunning
    case timedOut
    case server(String)
    case bad(String)

    var errorDescription: String? {
        switch self {
        case .notRunning: return "Cute Disk isn't running"
        case .timedOut: return "Cute Disk didn't answer"
        case .server(let m): return m
        case .bad(let m): return "Unexpected reply from Cute Disk: \(m)"
        }
    }
}

/// HTTP/1.1 over the daemon's unix socket: `POST /<name>`, empty body, JSON back.
enum ControlClient {
    /// Blocking; call off the main thread. `timeout` nil waits as long as it takes (for /sync).
    static func call(_ name: String, timeout: TimeInterval?) throws -> DiskStatus {
        let body = try request(name, timeout: timeout)
        let dec = JSONDecoder()
        dec.keyDecodingStrategy = .convertFromSnakeCase
        do { return try dec.decode(DiskStatus.self, from: body) } catch { throw ControlError.bad("\(error)") }
    }

    private static func request(_ name: String, timeout: TimeInterval?) throws -> Data {
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw ControlError.notRunning }
        defer { close(fd) }
        var on: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
        if let t = timeout {
            var tv = timeval(tv_sec: Int(t), tv_usec: Int32((t - floor(t)) * 1_000_000))
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
            setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let path = Array(Paths.socket.utf8)
        guard path.count < MemoryLayout.size(ofValue: addr.sun_path) else { throw ControlError.bad("socket path too long") }
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: path)
            buf[path.count] = 0
        }
        addr.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
        let rc = withUnsafePointer(to: &addr) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
        }
        guard rc == 0 else { throw ControlError.notRunning }

        let req = Array("POST /\(name) HTTP/1.1\r\nHost: cutedisk\r\nContent-Type: application/json\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".utf8)
        var sent = 0
        while sent < req.count {
            let n = req[sent...].withUnsafeBytes { send(fd, $0.baseAddress, $0.count, 0) }
            if n <= 0 { throw errno == EAGAIN ? ControlError.timedOut : ControlError.notRunning }
            sent += n
        }
        var resp = Data()
        var buf = [UInt8](repeating: 0, count: 16384)
        while true {
            let n = recv(fd, &buf, buf.count, 0)
            if n == 0 { break }
            if n < 0 {
                if errno == EINTR { continue }
                throw errno == EAGAIN ? ControlError.timedOut : ControlError.notRunning
            }
            resp.append(buf, count: n)
            if let body = complete(resp) { return try check(resp, body) }
        }
        guard let body = complete(resp, eof: true) else { throw ControlError.bad("truncated response") }
        return try check(resp, body)
    }

    /// The body once the response is complete (by Content-Length, chunked terminator, or EOF).
    private static func complete(_ resp: Data, eof: Bool = false) -> Data? {
        guard let sep = resp.range(of: Data("\r\n\r\n".utf8)) else { return nil }
        let head = String(decoding: resp[..<sep.lowerBound], as: UTF8.self).lowercased()
        let body = resp[sep.upperBound...]
        if head.contains("transfer-encoding: chunked") { return dechunk(Data(body)) }
        // Parse header lines explicitly: in Swift "\r\n" is ONE Character, so scanning for "\r"
        // runs past the line end when Content-Length isn't the last header (Go puts
        // "Connection: close" after it), which made every real reply look empty.
        if let line = head.components(separatedBy: "\r\n").first(where: { $0.hasPrefix("content-length:") }),
           let n = Int(line.dropFirst("content-length:".count).trimmingCharacters(in: .whitespaces)) {
            return body.count >= n ? Data(body.prefix(n)) : nil
        }
        return eof ? Data(body) : nil
    }

    private static func dechunk(_ d: Data) -> Data? {
        var out = Data()
        var i = d.startIndex
        while true {
            guard let crlf = d[i...].range(of: Data("\r\n".utf8)) else { return nil }
            let sizeText = String(decoding: d[i..<crlf.lowerBound], as: UTF8.self).split(separator: ";").first ?? ""
            guard let size = Int(sizeText.trimmingCharacters(in: .whitespaces), radix: 16) else { return nil }
            if size == 0 { return out }
            let start = crlf.upperBound
            guard d.distance(from: start, to: d.endIndex) >= size + 2 else { return nil }
            let end = d.index(start, offsetBy: size)
            out.append(d[start..<end])
            i = d.index(end, offsetBy: 2)
        }
    }

    private static func check(_ resp: Data, _ body: Data) throws -> Data {
        let statusLine = String(decoding: resp.prefix(64), as: UTF8.self).split(separator: "\r\n").first ?? ""
        let parts = statusLine.split(separator: " ")
        guard parts.count >= 2, let code = Int(parts[1]) else { throw ControlError.bad("no status line") }
        if code == 200 { return body }
        if let obj = try? JSONSerialization.jsonObject(with: body) as? [String: Any], let msg = obj["error"] as? String, !msg.isEmpty {
            throw ControlError.server(msg)
        }
        throw ControlError.server("HTTP \(code)")
    }
}

/// Runs the bundled `cutedisk` CLI.
final class CLIRun {
    struct Result {
        let code: Int32
        let stdout: String
        let stderr: String

        /// The one-line `error: …` the CLI prints on failure, without the prefix.
        var errorLine: String {
            let lines = stderr.split(whereSeparator: \.isNewline).map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
            if let e = lines.last(where: { $0.hasPrefix("error:") }) {
                return e.dropFirst("error:".count).trimmingCharacters(in: .whitespaces)
            }
            return lines.last ?? "cutedisk exited with code \(code)"
        }
    }

    static var exists: Bool { FileManager.default.isExecutableFile(atPath: Paths.cutedisk) }

    private let process = Process()

    /// Blocking; call off the main thread. `stdin` is written then closed (the password goes here,
    /// never on the command line).
    func run(_ args: [String], stdin: String? = nil) throws -> Result {
        process.executableURL = URL(fileURLWithPath: Paths.cutedisk)
        process.arguments = args
        let out = Pipe(), err = Pipe(), inp = Pipe()
        process.standardOutput = out
        process.standardError = err
        process.standardInput = inp
        try process.run()
        var outData = Data(), errData = Data()
        let group = DispatchGroup()
        DispatchQueue.global().async(group: group) { outData = out.fileHandleForReading.readDataToEndOfFile() }
        DispatchQueue.global().async(group: group) { errData = err.fileHandleForReading.readDataToEndOfFile() }
        if let s = stdin {
            try? inp.fileHandleForWriting.write(contentsOf: Data((s + "\n").utf8))
        }
        try? inp.fileHandleForWriting.close()
        process.waitUntilExit()
        group.wait()
        return Result(code: process.terminationStatus,
                      stdout: String(decoding: outData, as: UTF8.self),
                      stderr: String(decoding: errData, as: UTF8.self))
    }

    func cancel() { if process.isRunning { process.terminate() } }

    static func run(_ args: [String]) -> Result? {
        guard exists else { return nil }
        return try? CLIRun().run(args)
    }
}
