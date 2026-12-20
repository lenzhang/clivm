import AppKit

@MainActor
final class Bridge {
    let lab: Lab
    let recorder: Recorder
    let directory: URL
    private let appID = "com.clivm.verifylab.mac"
    private let pid = ProcessInfo.processInfo.processIdentifier

    init() throws {
        func option(_ flag: String) throws -> URL? {
            let args = CommandLine.arguments
            guard let index = args.firstIndex(of: flag) else { return nil }
            guard index + 1 < args.count, !args[index + 1].hasPrefix("--") else { throw BridgeError.malformed }
            return URL(fileURLWithPath: args[index + 1], isDirectory: true)
        }
        // Like any Mac app outside a sandbox, keep data in Application
        // Support, where app-data resets and state queries look.
        directory = try option("--data-dir")
            ?? URL.applicationSupportDirectory.appendingPathComponent(appID, isDirectory: true)
        lab = try Lab(directory: directory, readOnly: CommandLine.arguments.contains("--read-only"))
        let recording = try option("--record-dir")
        recorder = Recorder(directory: recording ?? directory.appendingPathComponent("frames"))
        if recording != nil { try recorder.start(lab) }
    }

    func handle(_ request: Request) async throws -> Any {
        let epoch = UInt64(request.param("epoch") ?? "") ?? 0
        let body = request.body
        switch request.route {
        case "POST /barrier":
            _ = try lab.png()
            return ["channel_ok": true, "clock_skew_ms": 0, "network_reset_ok": true, "graphics_canary_ok": true]
                as JSON
        case "POST /deploy", "POST /launch":
            lab.running = true
            return ["pid": pid, "app_id": appID] as JSON
        case "POST /stop":
            lab.resetSession()
            lab.running = false
            return JSON()
        case "GET /proc":
            let member: JSON = ["name": appID, "role": "main", "pid": pid, "running": lab.running]
            return ["app_id": appID, "members": [member]] as JSON
        case "GET /tree":
            guard lab.running, let root = lab.nodes().first else { throw BridgeError.unavailable }
            return root.json
        case "POST /act":
            let status = try await lab.act(body, epoch: epoch)
            return ["status": status, "input_method": "accessibility"]
        case "GET /frame":
            lab.nextFrame += 1
            return [
                "epoch": epoch, "frame_id": lab.nextFrame, "format": "png", "width": 960, "height": 620,
                "scale": 1, "captured": Date().ISO8601Format(), "data": try lab.png().base64EncodedString(),
            ] as JSON
        case "POST /input":
            let status = try await lab.remote(body)
            guard status == "applied" else { throw BridgeError.missingTarget }
            return ["status": status]
        case "GET /state/roots":
            return [["alias": "@sandbox", "status": "available", "access": "ro", "real_path": directory.path]]
        case "POST /state/sql":
            guard (body["root"] as? String ?? "@sandbox") == "@sandbox",
                (body["db"] as? String ?? "verifylab.sqlite") == "verifylab.sqlite",
                let sql = body["query"] as? String
            else { throw BridgeError.malformed }
            return try lab.store.select(sql)
        case "GET /events": return ["events": [], "cursor": 0] as JSON
        case "POST /record/start":
            try recorder.start(lab)
            return ["recording": true]
        case "POST /record/stop":
            try recorder.stop()
            return ["frames": recorder.count]
        default: throw BridgeError.unknownRoute
        }
    }
}

@main
enum VerifyLabMac {
    @MainActor static func main() {
        do { try run() } catch {
            NSLog("Cannot start Verify Lab: %@", String(describing: error))
            exit(1)
        }
    }

    @MainActor private static func run() throws {
        // Opened from Finder or LaunchServices, as in a macOS guest, it is a
        // normal app with a window. With arguments, as tests and demos run
        // it on a host, it stays headless and serves the bridge.
        if CommandLine.arguments.dropFirst().allSatisfy({ $0.hasPrefix("-psn_") }) {
            try runWindowed()
            return
        }
        requireHeadlessApp()
        let bridge = try Bridge()
        let server = try Loopback(variable: "CLIVM_MACOS_BRIDGE_PORT", defaultPort: 7743) { request in
            try await bridge.handle(request)
        }
        withExtendedLifetime(server) { RunLoop.main.run() }
    }

    @MainActor private static func runWindowed() throws {
        let app = NSApplication.shared
        app.setActivationPolicy(.regular)
        let directory = URL.applicationSupportDirectory.appendingPathComponent("com.clivm.verifylab.mac", isDirectory: true)
        let lab = try Lab(directory: directory, windowed: true)
        lab.window.title = "CLIVM Verify Lab"
        lab.window.center()
        lab.window.makeKeyAndOrderFront(nil)
        app.activate()
        withExtendedLifetime(lab) { app.run() }
    }
}
