import AppKit
import ApplicationServices
import Foundation

let helperVersion = "0.5.0"
/// Bumped when a route or field changes meaning. The host checks it.
/// 3: POST /clock steps the clock by an offset the host measured, and a
/// barrier with "clock": "host" leaves the clock to it.
/// 4: GET /frame?raw=1 sends the image itself with its fields in headers,
/// and fresh=0 takes the newest frame without waiting after input.
let protocolVersion = 4

func emit(_ object: [String: Any]) throws {
    let data = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
    FileHandle.standardOutput.write(data)
    FileHandle.standardOutput.write(Data([10]))
}

struct ClockBody: Decodable {
    var offset_ms: Int64
}

struct BarrierBody: Decodable {
    var host_unix_ms: Int64?
    /// "host": the host sets the clock with POST /clock afterwards, so the
    /// barrier leaves it alone. host_unix_ms is one-way: a request held up
    /// in a guest busy booting would count its wait as clock error.
    var clock: String?
    /// "guest" checks the canary with ScreenCaptureKit here. "host" leaves
    /// it to the host, which reads the VM display itself.
    var canary: String?
}

func sessionState() -> (onConsole: Bool, locked: Bool) {
    let session = CGSessionCopyCurrentDictionary() as? [String: Any]
    return (session?[kCGSessionOnConsoleKey as String] as? Bool ?? false,
            session?["CGSSessionScreenIsLocked"] as? Bool ?? false)
}

nonisolated(unsafe) var firstBarrier = true

func barrier(_ body: BarrierBody) -> [String: Any] {
    let received = unixMS()
    let start = DispatchTime.now()
    var reply: [String: Any] = ["channel_ok": true, "helper_version": helperVersion, "protocol": protocolVersion]
    var failure = ""
    var applied: Int64 = 0
    if let host = body.host_unix_ms, body.clock != "host" {
        let skew = received - host
        if abs(skew) > 100 {
            do {
                try privileged(PrivilegedRequest(op: "clock", offset_ms: -skew))
                applied = -skew
            } catch let error as HTTPError {
                reply["clock_error"] = error.message
            } catch {
                reply["clock_error"] = error.localizedDescription
            }
        }
        let elapsed = Int64((DispatchTime.now().uptimeNanoseconds - start.uptimeNanoseconds) / 1_000_000)
        reply["clock_skew_ms"] = unixMS() - (host + elapsed)
    } else if let host = body.host_unix_ms {
        reply["clock_skew_ms"] = received - host
    } else {
        reply["clock_skew_ms"] = 0
    }
    reply["clock_offset_ms"] = applied
    var network = primaryInterface()
    for _ in 0..<50 where network == nil {
        usleep(100_000)
        network = primaryInterface()
    }
    reply["network_reset_ok"] = network != nil
    reply["ip"] = network?.1 ?? ""
    let trusted = AXIsProcessTrusted()
    reply["accessibility"] = trusted
    reply["screen_recording"] = CGPreflightScreenCaptureAccess()
    let session = sessionState()
    reply["screen_locked"] = session.locked
    var cleared = trusted ? clearSystemPrompts() : []
    var canary = true
    if body.canary ?? "guest" == "guest" {
        do {
            canary = try guestCanary()
            if !canary { failure = "the graphics canary never appeared in a guest screen capture" }
        } catch let error as HTTPError {
            canary = false
            failure = error.message
        } catch {
            canary = false
            failure = error.localizedDescription
        }
    }
    reply["graphics_canary_ok"] = canary
    if trusted {
        // This helper's first capture after login can raise macOS's screen
        // capture confirmation a moment later. Wait for it once.
        let until = Date().addingTimeInterval(firstBarrier ? 3 : 0)
        firstBarrier = false
        repeat {
            cleared += clearSystemPrompts()
            if Date() >= until { break }
            usleep(250_000)
        } while true
    }
    reply["cleared_prompts"] = cleared
    if !trusted {
        failure = "Accessibility permission is missing for \(executablePath). Run clivm template prepare --target macos again"
    } else if session.locked {
        failure = "the guest screen is locked"
    } else if !session.onConsole {
        failure = "the helper's login session is not on the console"
    }
    reply["failure_reason"] = failure
    reply["guest_unix_ms"] = unixMS()
    return reply
}

struct CanaryBody: Decodable { var color: String }
struct AppBody: Decodable { var app_id: String? }

/// Routes that change the screen. A frame right after them waits for the
/// change.
let screenChangingRoutes: Set<String> = ["/input", "/launch", "/stop", "/deploy", "/reset", "/canary",
                                         "/prompts/clear", "/barrier"]

func route(_ request: HTTPRequest) throws -> HTTPResponse {
    if request.method == "POST", screenChangingRoutes.contains(request.path) {
        defer { ScreenStream.shared.noteInput() }
        return try dispatch(request)
    }
    return try dispatch(request)
}

func dispatch(_ request: HTTPRequest) throws -> HTTPResponse {
    switch (request.method, request.path) {
    case ("GET", "/version"):
        let (onConsole, locked) = sessionState()
        return .json([
            "version": helperVersion, "protocol": protocolVersion, "user": NSUserName(),
            "os": ProcessInfo.processInfo.operatingSystemVersionString,
            "accessibility": AXIsProcessTrusted(), "screen_recording": CGPreflightScreenCaptureAccess(),
            "on_console": onConsole, "screen_locked": locked, "path": executablePath,
            "scale": onMain { NSScreen.main?.backingScaleFactor ?? 1 },
        ])
    case ("GET", "/clock"):
        return .json(["unix_ms": unixMS()])
    case ("POST", "/clock"):
        let offset = try request.json(ClockBody.self).offset_ms
        guard abs(offset) < 366 * 86_400_000 else { throw HTTPError(400, "offset_ms is more than a year") }
        try privileged(PrivilegedRequest(op: "clock", offset_ms: offset))
        return .json(["unix_ms": unixMS(), "applied_ms": offset])
    case ("POST", "/barrier"):
        return .json(barrier(try request.json(BarrierBody.self)))
    case ("POST", "/prompts/clear"):
        guard AXIsProcessTrusted() else { throw HTTPError(503, "Accessibility permission is missing for \(executablePath)") }
        return .json(["cleared": clearSystemPrompts()])
    case ("POST", "/canary"):
        let body = try request.json(CanaryBody.self)
        if body.color == "hide" {
            Canary.shared.hide()
            return .json(["hidden": true])
        }
        guard body.color.count == 6, let rgb = Int(body.color, radix: 16) else {
            throw HTTPError(400, "color must be RRGGBB or hide")
        }
        return .json(Canary.shared.show(red: Double(rgb >> 16 & 255) / 255, green: Double(rgb >> 8 & 255) / 255,
                                        blue: Double(rgb & 255) / 255))
    case ("GET", "/frame"):
        let epoch = UInt64(request.query["epoch"] ?? "0") ?? 0
        var frame: ScreenFrame
        if request.query["source"] == "screenshot" {
            let began = DispatchTime.now().uptimeNanoseconds
            let (image, scale) = try captureScreen()
            let data = try png(image)
            frame = ScreenFrame(data: data, width: image.width, height: image.height, scale: scale, captured: Date(),
                                encodeMS: Double(DispatchTime.now().uptimeNanoseconds - began) / 1e6, source: "screenshot")
        } else {
            let fresh = Double(request.query["fresh"] ?? "").map { $0 / 1000 }
            frame = try ScreenStream.shared.frame(fresh: fresh)
        }
        let captured = ISO8601DateFormatter.withFractions.string(from: frame.captured)
        let headers = [
            "X-Clivm-Epoch": String(epoch), "X-Clivm-Width": String(frame.width), "X-Clivm-Height": String(frame.height),
            "X-Clivm-Scale": String(frame.scale), "X-Clivm-Captured": captured, "X-Clivm-Source": frame.source,
            "X-Clivm-Wait-Ms": String(format: "%.1f", frame.waitMS), "X-Clivm-Encode-Ms": String(format: "%.1f", frame.encodeMS),
            "X-Clivm-Callbacks": String(ScreenStream.shared.callbackCount),
        ]
        // raw=1 sends the image itself, without base64 and JSON.
        if request.query["raw"] == "1" {
            return HTTPResponse(body: frame.data, contentType: "image/\(frame.format)", headers: headers)
        }
        var response = HTTPResponse.json([
            "epoch": epoch, "format": frame.format, "width": frame.width, "height": frame.height, "scale": frame.scale,
            "data": frame.data.base64EncodedString(), "captured": captured,
        ])
        response.headers = headers
        return response
    case ("GET", "/tree"):
        guard let pid = pid_t(request.query["pid"] ?? ""), pid > 0 else { throw HTTPError(400, "expected pid") }
        return .json(try applicationTree(pid: pid))
    case ("GET", "/frontmost"):
        let app = NSWorkspace.shared.frontmostApplication
        return .json(["pid": app?.processIdentifier ?? 0, "app_id": app?.bundleIdentifier ?? "", "name": app?.localizedName ?? ""])
    case ("POST", "/input"):
        try perform(try request.json(InputRequest.self))
        // CGEvents enter the window server like a device's events.
        return .json(["ok": true, "input_method": "physical"])
    case ("POST", "/launch"):
        return .json(["pid": try launch(try AppState.shared.resolve(try request.json(AppBody.self).app_id))])
    case ("POST", "/stop"):
        let id = try AppState.shared.resolve(try request.json(AppBody.self).app_id)
        stop(id)
        return .json(["app_id": id, "stopped": running(id).isEmpty])
    case ("GET", "/proc"):
        return .json(processGroup(try AppState.shared.resolve(request.query["app_id"])))
    case ("POST", "/deploy"):
        return .json(try deploy(request))
    case ("POST", "/reset"):
        return .json(try reset(try request.json(ResetBody.self)))
    case ("GET", "/state/roots"):
        return .json(stateRootsReply(try AppState.shared.resolve(request.query["app_id"])))
    case ("POST", "/state/sql"):
        return .json(try querySQLite(try request.json(SQLBody.self)))
    case ("GET", "/events"):
        return .json(Events.shared.drain(since: UInt64(request.query["since"] ?? "0") ?? 0,
                                         epoch: UInt64(request.query["epoch"] ?? "0") ?? 0))
    default:
        throw HTTPError(404, "no route \(request.method) \(request.path)")
    }
}

func flag(_ args: [String], _ name: String) -> String? {
    guard let i = args.firstIndex(of: name), i + 1 < args.count else { return nil }
    return args[i + 1]
}

func serve(_ args: [String]) throws -> Never {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    var listeners: [(fd: Int32, peerAllowed: ((Int32) -> Bool)?)] = []
    let vsock = UInt32(flag(args, "--vsock-port") ?? "7733") ?? 7733
    if vsock > 0 { listeners.append((try vsockListener(port: vsock), nil)) }
    if let tcp = flag(args, "--tcp"), let port = UInt16(tcp) {
        listeners.append((try tcpListener(port: port), tcpPeerAllowed))
    }
    guard !listeners.isEmpty else { throw HTTPError(400, "no listener: give --vsock-port or --tcp") }
    let server = HTTPServer(streamedPaths: ["/deploy"]) { try route($0) }
    listeners.forEach { server.serve(listener: $0.fd, peerAllowed: $0.peerAllowed) }
    Events.shared.watch()
    log("clivm-macos-helper \(helperVersion) serving (vsock \(vsock), accessibility \(AXIsProcessTrusted()), screen recording \(CGPreflightScreenCaptureAccess()))")
    app.run()
    exit(0)
}

let args = Array(CommandLine.arguments.dropFirst())
do {
    if args == ["--version"] {
        print("clivm-macos-helper \(helperVersion)")
    } else if args == ["--check-permissions"] {
        try emit(["trusted": AXIsProcessTrusted(), "screen_recording": CGPreflightScreenCaptureAccess()])
    } else if args.count == 3, args[0] == "--tree", args[1] == "--pid", let pid = pid_t(args[2]), pid > 0 {
        try emit(try applicationTree(pid: pid))
    } else if args.first == "serve" {
        try serve(args)
    } else if args.first == "privileged", let path = flag(args, "--socket"), let uid = uid_t(flag(args, "--uid") ?? "") {
        try privilegedDaemon(socket: path, uid: uid)
    } else {
        try emit(["error": "Usage: clivm-macos-helper --version | --check-permissions | --tree --pid PID | serve [--vsock-port N] [--tcp PORT] | privileged --socket PATH --uid UID"])
        exit(64)
    }
} catch let error as HTTPError {
    try? emit(["error": error.message])
    exit(error.status == 503 ? 77 : 1)
} catch {
    try? emit(["error": error.localizedDescription])
    exit(1)
}
