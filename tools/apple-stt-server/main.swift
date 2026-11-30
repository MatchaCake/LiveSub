// livesub-apple-stt — streaming speech-to-text over WebSocket with Apple's on-device
// SpeechAnalyzer (SpeechTranscriber by default; DictationTranscriber optional). Backup STT for LiveSub.
//
// Network: front.js (resident, Developer-ID-signed node, launchd KeepAlive) listens on
// 192.168.1.211:8790 and starts this program per TCP connection with pipes as stdin/stdout.
// This program never touches a socket: the macOS application firewall silently drops
// data written to a LAN socket by an ad-hoc-signed binary. Nothing but node runs while idle.
//
// It never asks for any authorization: SpeechAnalyzer modules are not covered by the
// SFSpeechRecognizer authorization flow, no microphone is used, and models are only
// used if already installed (never downloaded here; see `install-assets`).
//
// HTTP surface (one request per connection):
//   GET /healthz                 200 {"ok":true,...}; no auth, no secrets. ?deep=1 also checks models.
//   GET /v1/stream?lang=ja-JP&engine=transcriber|dictation&fast=0|1   (default transcriber; fast=1 for live use)
//       Upgrade: websocket, Authorization: Bearer <shared secret>
//       client → server: binary frames = PCM s16le 16 kHz mono; text {"type":"end"} = finish
//       server → client: text JSON
//         {"type":"ready","engine":"transcriber/ja-JP+fast"}
//         {"type":"interim","text":"…","start":1.2,"end":3.4}   (volatile hypothesis, replaces the previous one)
//         {"type":"final","text":"…","start":1.2,"end":3.4}     (audio seconds since stream start)
//         {"type":"error","code":"busy|unauthorized|model|bad_request|internal","message":"…"}
//         {"type":"done","reason":"end|idle|max_duration"}
//   401 bad secret, 503 all session slots busy (before the upgrade).
//
// Other subcommands (run by hand): status, install-assets --lang ja-JP --engine dictation|transcriber,
// selftest <16k mono s16le .pcm|.wav> [--lang ja-JP] [--engine transcriber] (streams a file through the
// same code path faster than real time, prints JSON lines).

import Foundation
import AVFoundation
import Speech
import CryptoKit

let VERSION = "1.0.0"
setvbuf(stderr, nil, _IOLBF, 0)
signal(SIGPIPE, SIG_IGN)

// MARK: - args / logging

struct Args {
    var cmd = "serve"
    var positional: [String] = []
    var flags: [String: String] = [:]
    init(_ argv: [String]) {
        var it = argv.dropFirst().makeIterator()
        if let c = it.next() { cmd = c }
        while let a = it.next() {
            if a.hasPrefix("--") {
                let k = String(a.dropFirst(2))
                if let v = it.next() { flags[k] = v } else { flags[k] = "1" }
            } else { positional.append(a) }
        }
    }
}
let args = Args(CommandLine.arguments)

let isoFmt: ISO8601DateFormatter = { let f = ISO8601DateFormatter(); f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]; f.timeZone = .current; return f }()
func log(_ s: String) { FileHandle.standardError.write("\(isoFmt.string(from: Date())) [\(getpid())] \(s)\n".data(using: .utf8)!) }

/// Keep the launchd log file bounded: stderr is opened O_APPEND by launchd, so truncating is safe.
func trimLogIfLarge(_ limit: Int64 = 20 << 20) {
    var st = stat()
    if fstat(2, &st) == 0, (st.st_mode & S_IFMT) == S_IFREG, st.st_size > limit { ftruncate(2, 0); log("log truncated (was \(st.st_size) bytes)") }
}

// MARK: - connection on stdin/stdout

final class Conn {
    private var buf = [UInt8]()
    private var pos = 0
    private let wlock = NSLock()
    private(set) var closed = false
    /// Called when a read times out (SO_RCVTIMEO); return true to give up (sets timedOut).
    var giveUpOnTimeout: () -> Bool = { false }
    private(set) var timedOut = false

    /// Reads more bytes from fd 0 into the buffer. false on EOF / error.
    private func fill() -> Bool {
        if pos > 0 && pos == buf.count { buf.removeAll(keepingCapacity: true); pos = 0 }
        else if pos > 1 << 20 { buf.removeFirst(pos); pos = 0 }
        var tmp = [UInt8](repeating: 0, count: 65536)
        // poll() so the idle timeout works on a pipe (front.js) as well as a socket.
        while true {
            // Checked before every read, so a client trickling bytes cannot outlive the deadline.
            if giveUpOnTimeout() { timedOut = true; return false }
            var pfd = pollfd(fd: 0, events: Int16(POLLIN), revents: 0)
            let pr = poll(&pfd, 1, 5000)
            if pr == 0 { continue }
            if pr < 0 { if errno == EINTR { continue }; return false }
            break
        }
        var n = 0
        repeat { n = tmp.withUnsafeMutableBytes { read(0, $0.baseAddress, 65536) } } while n < 0 && errno == EINTR
        if n <= 0 { return false }
        buf.append(contentsOf: tmp[0..<n])
        return true
    }

    func readExact(_ n: Int) -> [UInt8]? {
        while buf.count - pos < n { if !fill() { return nil } }
        let out = Array(buf[pos..<(pos + n)]); pos += n
        return out
    }

    /// HTTP request head (up to and including CRLFCRLF), capped at 16 KiB.
    func readHead() -> String? {
        while true {
            let avail = buf[pos...]
            if let r = find(avail, [13, 10, 13, 10]) {
                let head = String(decoding: buf[pos..<r], as: UTF8.self)
                pos = r + 4
                return head
            }
            if buf.count - pos > 16384 { return nil }
            if !fill() { return nil }
        }
    }

    private func find(_ hay: ArraySlice<UInt8>, _ needle: [UInt8]) -> Int? {
        guard hay.count >= needle.count else { return nil }
        var i = hay.startIndex
        while i <= hay.endIndex - needle.count {
            if hay[i] == needle[0] && Array(hay[i..<(i + needle.count)]) == needle { return i }
            i += 1
        }
        return nil
    }

    @discardableResult
    func write(_ bytes: [UInt8]) -> Bool {
        wlock.lock(); defer { wlock.unlock() }
        if closed { return false }
        var off = 0
        while off < bytes.count {
            let n = bytes.withUnsafeBytes { Darwin.write(1, $0.baseAddress! + off, bytes.count - off) }
            if n <= 0 { closed = true; return false }
            off += n
        }
        return true
    }

    func httpResponse(_ status: Int, _ reason: String, _ body: String, contentType: String = "application/json") {
        let b = Array(body.utf8)
        let head = "HTTP/1.1 \(status) \(reason)\r\nContent-Type: \(contentType)\r\nContent-Length: \(b.count)\r\nConnection: close\r\nCache-Control: no-store\r\n\r\n"
        write(Array(head.utf8) + b)
    }

    // WebSocket framing (RFC 6455). Server frames are never masked.
    func wsSend(opcode: UInt8, _ payload: [UInt8]) -> Bool {
        var f: [UInt8] = [0x80 | opcode]
        let n = payload.count
        if n < 126 { f.append(UInt8(n)) }
        else if n < 65536 { f.append(126); f.append(UInt8(n >> 8)); f.append(UInt8(n & 0xff)) }
        else { f.append(127); for s in stride(from: 56, through: 0, by: -8) { f.append(UInt8((UInt64(n) >> UInt64(s)) & 0xff)) } }
        return write(f + payload)
    }
    func wsText(_ obj: [String: Any]) {
        guard let d = try? JSONSerialization.data(withJSONObject: obj, options: [.withoutEscapingSlashes]) else { return }
        _ = wsSend(opcode: 0x1, Array(d))
    }
    func wsClose(_ code: UInt16 = 1000) { _ = wsSend(opcode: 0x8, [UInt8(code >> 8), UInt8(code & 0xff)]) }

    enum Frame { case text(String), binary([UInt8]), close, eof, tooLarge }

    /// Next data frame (ping/pong handled here, fragments joined).
    func wsRead(maxPayload: Int = 1 << 20) -> Frame {
        var msg = [UInt8](); var msgOp: UInt8 = 0
        while true {
            guard let h = readExact(2) else { return .eof }
            let fin = h[0] & 0x80 != 0, op = h[0] & 0x0f, masked = h[1] & 0x80 != 0
            var len = UInt64(h[1] & 0x7f)
            if len == 126 { guard let e = readExact(2) else { return .eof }; len = UInt64(e[0]) << 8 | UInt64(e[1]) }
            else if len == 127 { guard let e = readExact(8) else { return .eof }; len = e.reduce(0) { $0 << 8 | UInt64($1) } }
            if len > UInt64(maxPayload) || msg.count + Int(len) > maxPayload { return .tooLarge }
            var mask: [UInt8] = [0, 0, 0, 0]
            if masked { guard let m = readExact(4) else { return .eof }; mask = m }
            guard var p = readExact(Int(len)) else { return .eof }
            if masked { for i in 0..<p.count { p[i] ^= mask[i & 3] } }
            switch op {
            case 0x8: return .close
            case 0x9: _ = wsSend(opcode: 0xA, p); continue
            case 0xA: continue
            case 0x0: msg += p
            case 0x1, 0x2: msgOp = op; msg = p
            default: return .close
            }
            if fin { return msgOp == 0x1 ? .text(String(decoding: msg, as: UTF8.self)) : .binary(msg) }
        }
    }
}

struct Request {
    var method = "", path = "", query: [String: String] = [:], headers: [String: String] = [:]
    init?(_ head: String) {
        let lines = head.components(separatedBy: "\r\n")
        let parts = lines.first?.split(separator: " ") ?? []
        guard parts.count >= 2 else { return nil }
        method = String(parts[0])
        let target = String(parts[1])
        if let comps = URLComponents(string: target) {
            path = comps.path
            for q in comps.queryItems ?? [] { query[q.name] = q.value ?? "" }
        } else { path = target }
        for l in lines.dropFirst() {
            guard let c = l.firstIndex(of: ":") else { continue }
            headers[l[..<c].trimmingCharacters(in: .whitespaces).lowercased()] = l[l.index(after: c)...].trimmingCharacters(in: .whitespaces)
        }
    }
}

func peerAddress() -> String {
    if let p = ProcessInfo.processInfo.environment["LIVESUB_STT_PEER"], !p.isEmpty { return p }
    var ss = sockaddr_storage(); var len = socklen_t(MemoryLayout<sockaddr_storage>.size)
    let ok = withUnsafeMutablePointer(to: &ss) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getpeername(0, $0, &len) } }
    guard ok == 0 else { return "-" }
    var host = [CChar](repeating: 0, count: Int(NI_MAXHOST))
    _ = withUnsafePointer(to: &ss) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getnameinfo($0, len, &host, socklen_t(host.count), nil, 0, NI_NUMERICHOST) } }
    return String(cString: host)
}

// MARK: - secret (macOS keychain via /usr/bin/security, which created the item and is on its ACL → no prompt)

func loadSecret() -> String? {
    if let f = args.flags["secret-file"] { return (try? String(contentsOfFile: f, encoding: .utf8))?.trimmingCharacters(in: .whitespacesAndNewlines) }
    let p = Process()
    p.executableURL = URL(fileURLWithPath: "/usr/bin/security")
    p.arguments = ["find-generic-password", "-a", args.flags["secret-account"] ?? "happyclaw",
                   "-s", args.flags["secret-service"] ?? "livesub-apple-stt", "-w"]
    let out = Pipe(); p.standardOutput = out; p.standardError = FileHandle.nullDevice
    do { try p.run() } catch { return nil }
    let d = out.fileHandleForReading.readDataToEndOfFile()
    p.waitUntilExit()
    guard p.terminationStatus == 0 else { return nil }
    let s = String(decoding: d, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
    return s.isEmpty ? nil : s
}

func constantTimeEqual(_ a: String, _ b: String) -> Bool {
    let x = Array(SHA256.hash(data: Data(a.utf8))), y = Array(SHA256.hash(data: Data(b.utf8)))
    var d: UInt8 = 0
    for i in 0..<x.count { d |= x[i] ^ y[i] }
    return d == 0
}

// MARK: - session slots (concurrency limit across processes)

/// Holds one of N flock()ed slot files for the life of the process; nil when all are taken.
func acquireSlot(max: Int) -> (fd: Int32, index: Int)? {
    let dir = (NSHomeDirectory() as NSString).appendingPathComponent("Library/Caches/livesub-apple-stt")
    try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
    for i in 0..<max {
        let fd = open("\(dir)/slot-\(i).lock", O_RDWR | O_CREAT, 0o600)
        if fd < 0 { continue }
        if flock(fd, LOCK_EX | LOCK_NB) == 0 { return (fd, i) }
        close(fd)
    }
    return nil
}

// MARK: - recognizer

enum EngineKind: String { case dictation, transcriber }

struct Picked { let module: any SpeechModule; let name: String }

/// Builds the streaming module for `lang` if its model is installed. Never downloads, never asks.
func pickModule(_ kind: EngineKind, _ lang: String, fast: Bool) async -> (Picked?, String) {
    let loc = Locale(identifier: lang)
    switch kind {
    case .dictation:
        guard let eq = await DictationTranscriber.supportedLocale(equivalentTo: loc) else { return (nil, "DictationTranscriber does not support \(lang)") }
        var rep: Set<DictationTranscriber.ReportingOption> = [.volatileResults]
        if fast { rep.insert(.frequentFinalization) }
        let m = DictationTranscriber(locale: eq, contentHints: [], transcriptionOptions: [.punctuation],
                                     reportingOptions: rep, attributeOptions: [.audioTimeRange])
        let s = await AssetInventory.status(forModules: [m])
        guard s == .installed else { return (nil, "dictation model for \(eq.identifier(.bcp47)) not installed (\(s))") }
        return (Picked(module: m, name: "dictation/\(eq.identifier(.bcp47))\(fast ? "+fast" : "")"), "")
    case .transcriber:
        guard let eq = await SpeechTranscriber.supportedLocale(equivalentTo: loc) else { return (nil, "SpeechTranscriber does not support \(lang)") }
        var rep: Set<SpeechTranscriber.ReportingOption> = [.volatileResults]
        if fast { rep.insert(.fastResults) }
        let m = SpeechTranscriber(locale: eq, transcriptionOptions: [], reportingOptions: rep, attributeOptions: [.audioTimeRange])
        let s = await AssetInventory.status(forModules: [m])
        guard s == .installed else { return (nil, "transcriber model for \(eq.identifier(.bcp47)) not installed (\(s))") }
        return (Picked(module: m, name: "transcriber/\(eq.identifier(.bcp47))\(fast ? "+fast" : "")"), "")
    }
}

/// Where results go: the WebSocket in serve mode, stdout JSON lines in selftest.
protocol Sink: AnyObject { func emit(_ obj: [String: Any]) }
final class WSSink: Sink { let c: Conn; init(_ c: Conn) { self.c = c }; func emit(_ o: [String: Any]) { c.wsText(o) } }
final class StdoutSink: Sink {
    let t0 = Date()
    func emit(_ o: [String: Any]) {
        var o = o; o["wall"] = (Date().timeIntervalSince(t0) * 1000).rounded() / 1000
        if let d = try? JSONSerialization.data(withJSONObject: o, options: [.sortedKeys, .withoutEscapingSlashes]) { print(String(decoding: d, as: UTF8.self)); fflush(stdout) }
    }
}

func r3(_ t: CMTime) -> Double { t.isNumeric ? (t.seconds * 1000).rounded() / 1000 : -1 }

/// Converts incoming 16 kHz mono s16le bytes to analyzer input buffers.
final class PCMFeeder {
    let inFmt = AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 16000, channels: 1, interleaved: true)!
    let outFmt: AVAudioFormat
    let conv: AVAudioConverter?
    let cont: AsyncStream<AnalyzerInput>.Continuation
    var carry: UInt8? = nil
    private(set) var samples: Int64 = 0
    init(outFmt: AVAudioFormat, cont: AsyncStream<AnalyzerInput>.Continuation) {
        self.outFmt = outFmt; self.cont = cont
        conv = outFmt == inFmt ? nil : AVAudioConverter(from: inFmt, to: outFmt)
    }
    func feed(_ bytesIn: [UInt8]) {
        var bytes = bytesIn
        if let c = carry { bytes.insert(c, at: 0); carry = nil }
        if bytes.count % 2 == 1 { carry = bytes.removeLast() }
        let frames = bytes.count / 2
        guard frames > 0, let b = AVAudioPCMBuffer(pcmFormat: inFmt, frameCapacity: AVAudioFrameCount(frames)) else { return }
        b.frameLength = AVAudioFrameCount(frames)
        bytes.withUnsafeBytes { src in memcpy(b.int16ChannelData![0], src.baseAddress!, frames * 2) }
        samples += Int64(frames)
        guard let conv else { cont.yield(AnalyzerInput(buffer: b)); return }
        let cap = AVAudioFrameCount(Double(frames) * outFmt.sampleRate / 16000 + 64)
        guard let o = AVAudioPCMBuffer(pcmFormat: outFmt, frameCapacity: cap) else { return }
        var given = false
        var err: NSError?
        conv.convert(to: o, error: &err) { _, status in
            if given { status.pointee = .noDataNow; return nil }
            given = true; status.pointee = .haveData; return b
        }
        if err == nil && o.frameLength > 0 { cont.yield(AnalyzerInput(buffer: o)) }
    }
}

enum EndReason: String { case end, idle, max_duration, client_gone, too_large }

/// Runs one recognition stream. `nextChunk` blocks until audio (bytes), end (nil + reason).
func runRecognition(picked: Picked, sink: Sink, nextChunk: @escaping () -> ([UInt8]?, EndReason)) async throws -> (EndReason, Int, Int64) {
    let module = picked.module
    guard let fmt = await SpeechAnalyzer.bestAvailableAudioFormat(compatibleWith: [module]) else {
        throw NSError(domain: "apple-stt", code: 1, userInfo: [NSLocalizedDescriptionKey: "no compatible audio format"])
    }
    let (stream, cont) = AsyncStream<AnalyzerInput>.makeStream(bufferingPolicy: .unbounded)
    let analyzer = SpeechAnalyzer(modules: [module], options: SpeechAnalyzer.Options(priority: .userInitiated, modelRetention: .whileInUse))
    try await analyzer.prepareToAnalyze(in: fmt)

    // Results → sink.
    let finals = Task { () -> Int in
        var n = 0
        func out(_ text: AttributedString, _ range: CMTimeRange, _ isFinal: Bool) {
            let s = String(text.characters)
            if isFinal { n += 1 }
            sink.emit(["type": isFinal ? "final" : "interim", "text": s, "start": r3(range.start), "end": r3(range.end)])
        }
        do {
            if let st = module as? SpeechTranscriber { for try await r in st.results { out(r.text, r.range, r.isFinal) } }
            else if let dt = module as? DictationTranscriber { for try await r in dt.results { out(r.text, r.range, r.isFinal) } }
        } catch { log("results error: \(error)") }
        return n
    }
    try await analyzer.start(inputSequence: stream)
    sink.emit(["type": "ready", "engine": picked.name])

    // Blocking reader on its own thread; hands the reason back when the client is done.
    let feeder = PCMFeeder(outFmt: fmt, cont: cont)
    let reason: EndReason = await withCheckedContinuation { (c: CheckedContinuation<EndReason, Never>) in
        Thread {
            while true {
                let (chunk, why) = nextChunk()
                guard let chunk else { c.resume(returning: why); return }
                feeder.feed(chunk)
            }
        }.start()
    }
    cont.finish()
    if reason == .client_gone {
        await analyzer.cancelAndFinishNow()
    } else {
        try await analyzer.finalizeAndFinishThroughEndOfInput()
    }
    let n = await finals.value
    return (reason, n, feeder.samples)
}

// MARK: - serve (one connection)

func serve() async {
    trimLogIfLarge()
    let conn = Conn()
    let peer = peerAddress()
    let opened = Date()
    conn.giveUpOnTimeout = { Date().timeIntervalSince(opened) > 10 } // request head must arrive within 10 s
    guard let head = conn.readHead(), let req = Request(head) else { conn.httpResponse(400, "Bad Request", #"{"error":"bad_request"}"#); return }

    if req.method == "GET" && req.path == "/healthz" {
        var body: [String: Any] = ["ok": true, "service": "livesub-apple-stt", "version": VERSION]
        if req.query["deep"] == "1" {
            let lang = req.query["lang"] ?? "ja-JP"
            let kind = EngineKind(rawValue: req.query["engine"] ?? (args.flags["engine"] ?? "transcriber")) ?? .transcriber
            let (p, why) = await pickModule(kind, lang, fast: false)
            body["model"] = p?.name ?? NSNull(); if p == nil { body["ok"] = false; body["reason"] = why }
        }
        let d = (try? JSONSerialization.data(withJSONObject: body, options: [.sortedKeys])) ?? Data()
        conn.httpResponse((body["ok"] as? Bool) == true ? 200 : 503, (body["ok"] as? Bool) == true ? "OK" : "Service Unavailable", String(decoding: d, as: UTF8.self))
        return
    }
    guard req.method == "GET" && req.path == "/v1/stream" else { conn.httpResponse(404, "Not Found", #"{"error":"not_found"}"#); return }
    guard req.headers["upgrade"]?.lowercased() == "websocket", let key = req.headers["sec-websocket-key"] else {
        conn.httpResponse(400, "Bad Request", #"{"error":"websocket upgrade required"}"#); return
    }
    guard let secret = loadSecret() else {
        log("session refused: cannot read shared secret from keychain (peer=\(peer))")
        conn.httpResponse(500, "Internal Server Error", #"{"error":"server secret unavailable"}"#); return
    }
    let auth = req.headers["authorization"] ?? ""
    guard auth.hasPrefix("Bearer "), constantTimeEqual(String(auth.dropFirst(7)), secret) else {
        log("session refused: bad secret (peer=\(peer))")
        conn.httpResponse(401, "Unauthorized", #"{"error":"unauthorized"}"#); return
    }
    let maxSessions = Int(args.flags["max-sessions"] ?? "") ?? 3
    guard let slot = acquireSlot(max: maxSessions) else {
        log("session refused: all \(maxSessions) slots busy (peer=\(peer))")
        conn.httpResponse(503, "Service Unavailable", #"{"error":"busy"}"#); return
    }
    defer { close(slot.fd) }

    let accept = Data(Insecure.SHA1.hash(data: Data((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").utf8))).base64EncodedString()
    conn.write(Array("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: \(accept)\r\n\r\n".utf8))

    let lang = req.query["lang"] ?? "ja-JP"
    let kind = EngineKind(rawValue: req.query["engine"] ?? (args.flags["engine"] ?? "transcriber")) ?? .transcriber
    let fast = (req.query["fast"] ?? args.flags["fast"] ?? "0") == "1"
    let (picked, why) = await pickModule(kind, lang, fast: fast)
    guard let picked else {
        log("session failed: \(why) (peer=\(peer) lang=\(lang))")
        conn.wsText(["type": "error", "code": "model", "message": why]); conn.wsClose(1011); return
    }

    // Idle / max-duration guards: the reader thread polls with a receive timeout on fd 0.
    let idle = Double(args.flags["idle-timeout"] ?? "") ?? 60
    let maxDur = Double(args.flags["max-duration"] ?? "") ?? 3600
    let t0 = Date()
    var lastData = Date()
    conn.giveUpOnTimeout = { Date().timeIntervalSince(lastData) > idle }
    log("session start peer=\(peer) lang=\(lang) engine=\(picked.name) slot=\(slot.index)/\(maxSessions)")
    do {
        let (reason, finals, samples) = try await runRecognition(picked: picked, sink: WSSink(conn)) {
            while true {
                if Date().timeIntervalSince(t0) > maxDur { return (nil, .max_duration) }
                let f = conn.wsRead()
                switch f {
                case .binary(let b): lastData = Date(); return (b, .end)
                case .text(let t):
                    if t.contains("\"end\"") { return (nil, .end) }
                    continue
                case .close: return (nil, .end)
                case .tooLarge: return (nil, .too_large)
                case .eof: return (nil, conn.timedOut ? .idle : .client_gone)
                }
            }
        }
        conn.wsText(["type": "done", "reason": reason.rawValue])
        conn.wsClose()
        log(String(format: "session end peer=%@ reason=%@ audio=%.1fs finals=%d wall=%.1fs", peer, reason.rawValue, Double(samples) / 16000, finals, Date().timeIntervalSince(t0)))
    } catch {
        log("session error peer=\(peer): \(error)")
        conn.wsText(["type": "error", "code": "internal", "message": "\(error)"]); conn.wsClose(1011)
    }
}

// MARK: - status / install-assets / selftest (manual)

func cmdStatus() async {
    for lang in (args.flags["lang"] ?? "ja-JP,zh-CN,en-US").split(separator: ",").map(String.init) {
        for k in [EngineKind.dictation, .transcriber] {
            let (p, why) = await pickModule(k, lang, fast: false)
            print("\(lang) \(k.rawValue): \(p != nil ? "ready" : why)")
        }
    }
    print("reserved locales: \(await AssetInventory.reservedLocales.map { $0.identifier(.bcp47) }.sorted()) (max \(AssetInventory.maximumReservedLocales))")
}

func cmdInstallAssets() async {
    let lang = args.flags["lang"] ?? "ja-JP"
    let kind = EngineKind(rawValue: args.flags["engine"] ?? "transcriber") ?? .transcriber
    let loc = Locale(identifier: lang)
    let m: any SpeechModule
    switch kind {
    case .dictation:
        guard let eq = await DictationTranscriber.supportedLocale(equivalentTo: loc) else { print("unsupported"); exit(4) }
        m = DictationTranscriber(locale: eq, preset: .progressiveLongDictation)
    case .transcriber:
        guard let eq = await SpeechTranscriber.supportedLocale(equivalentTo: loc) else { print("unsupported"); exit(4) }
        m = SpeechTranscriber(locale: eq, preset: .progressiveTranscription)
    }
    print("before: \(await AssetInventory.status(forModules: [m]))")
    do {
        if let r = try await AssetInventory.assetInstallationRequest(supporting: [m]) { try await r.downloadAndInstall() }
    } catch { print("install failed: \(error)"); exit(6) }
    print("after: \(await AssetInventory.status(forModules: [m]))")
}

func cmdSelftest() async {
    guard let path = args.positional.first else { print("usage: selftest <file.pcm|wav> [--lang ja-JP] [--engine dictation] [--fast 1] [--realtime 1]"); exit(2) }
    let kind = EngineKind(rawValue: args.flags["engine"] ?? "transcriber") ?? .transcriber
    let (picked, why) = await pickModule(kind, args.flags["lang"] ?? "ja-JP", fast: args.flags["fast"] == "1")
    guard let picked else { print(why); exit(4) }
    guard var data = FileManager.default.contents(atPath: path).map(Array.init) else { print("cannot read \(path)"); exit(5) }
    if path.hasSuffix(".wav") { data = Array(data.dropFirst(44)) }
    let realtime = args.flags["realtime"] == "1"
    var off = 0
    let t0 = Date()
    do {
        let (_, n, samples) = try await runRecognition(picked: picked, sink: StdoutSink()) {
            if off >= data.count { return (nil, .end) }
            let end = min(off + 3200, data.count)
            defer { off = end }
            if realtime { let due = Double(end) / 32000; let now = Date().timeIntervalSince(t0); if due > now { usleep(useconds_t((due - now) * 1e6)) } }
            return (Array(data[off..<end]), .end)
        }
        FileHandle.standardError.write(String(format: "selftest: %@ audio=%.1fs finals=%d wall=%.2fs\n", picked.name, Double(samples) / 16000, n, Date().timeIntervalSince(t0)).data(using: .utf8)!)
    } catch { print("error: \(error)"); exit(6) }
}

let watchdog = Double(args.flags["timeout"] ?? "") ?? 0
if watchdog > 0 { DispatchQueue.global().asyncAfter(deadline: .now() + watchdog) { log("watchdog timeout"); exit(124) } }

switch args.cmd {
case "serve": await serve()
case "status": await cmdStatus()
case "install-assets": await cmdInstallAssets()
case "selftest": await cmdSelftest()
default: print("usage: livesub-apple-stt serve|status|install-assets|selftest"); exit(2)
}
exit(0)
