import AppKit
import Foundation
import SQLite3

/// The app the host deployed or launched last. Resets and events refer to it
/// when the request names none.
final class AppState {
    static let shared = AppState()
    private let lock = NSLock()
    private var current = ""
    private var installed: [String: URL] = [:]

    var appID: String {
        get { lock.lock(); defer { lock.unlock() }; return current }
        set { lock.lock(); current = newValue; lock.unlock() }
    }

    /// Where this helper installed each app. Launch Services can take a
    /// moment to learn a new bundle, longer while the guest is busy.
    func installed(_ id: String) -> URL? {
        lock.lock(); defer { lock.unlock() }
        return installed[id]
    }

    func setInstalled(_ id: String, at url: URL) {
        lock.lock(); installed[id] = url; lock.unlock()
    }

    func resolve(_ id: String?) throws -> String {
        let id = (id?.isEmpty == false ? id! : appID)
        guard !id.isEmpty else { throw HTTPError(400, "no app_id given and no app deployed or launched yet") }
        guard id.range(of: #"^[A-Za-z0-9][A-Za-z0-9.\-]{0,254}$"#, options: .regularExpression) != nil else {
            throw HTTPError(400, "invalid bundle ID \(id)")
        }
        return id
    }
}

let home = URL(fileURLWithPath: NSHomeDirectory())

func run(_ path: String, _ arguments: [String]) throws -> String {
    let task = Process()
    task.executableURL = URL(fileURLWithPath: path)
    task.arguments = arguments
    let pipe = Pipe()
    task.standardOutput = pipe
    task.standardError = pipe
    try task.run()
    let output = pipe.fileHandleForReading.readDataToEndOfFile()
    task.waitUntilExit()
    let text = String(decoding: output, as: UTF8.self)
    guard task.terminationStatus == 0 else {
        throw HTTPError(500, "\((path as NSString).lastPathComponent) \(arguments.joined(separator: " ")) exited \(task.terminationStatus): \(text.trimmingCharacters(in: .whitespacesAndNewlines))")
    }
    return text
}

func applicationURL(_ id: String) -> URL? {
    if let url = AppState.shared.installed(id), FileManager.default.fileExists(atPath: url.path) {
        return url
    }
    return NSWorkspace.shared.urlForApplication(withBundleIdentifier: id)
}

func running(_ id: String) -> [NSRunningApplication] {
    NSRunningApplication.runningApplications(withBundleIdentifier: id).filter { !$0.isTerminated }
}

func launch(_ id: String) throws -> pid_t {
    guard let url = applicationURL(id) else {
        throw HTTPError(404, "no application with bundle ID \(id) is installed in the guest")
    }
    AppState.shared.appID = id
    let config = NSWorkspace.OpenConfiguration()
    config.activates = true
    config.addsToRecentItems = false
    config.promptsUserIfNeeded = false
    let app = try wait(30) { try await NSWorkspace.shared.openApplication(at: url, configuration: config) }
    for _ in 0..<100 where !app.isFinishedLaunching {
        usleep(100_000)
    }
    _ = onMain { app.activate() }
    // A regular app's first window comes a moment after it finishes
    // launching. Actions sent before then find nothing, so wait a little.
    if app.activationPolicy == .regular, AXIsProcessTrusted() {
        let element = AXUIElementCreateApplication(app.processIdentifier)
        for _ in 0..<50 where (attribute(element, kAXWindowsAttribute) as? [AXUIElement] ?? []).isEmpty {
            usleep(100_000)
        }
    }
    Events.shared.add("proc", "launched \(id) (pid \(app.processIdentifier))", fields: ["pid": "\(app.processIdentifier)"])
    return app.processIdentifier
}

func stop(_ id: String) {
    let apps = running(id)
    apps.forEach { $0.terminate() }
    for _ in 0..<50 where apps.contains(where: { !$0.isTerminated }) {
        usleep(100_000)
    }
    for app in apps where !app.isTerminated {
        app.forceTerminate()
    }
    for _ in 0..<30 where apps.contains(where: { !$0.isTerminated }) {
        usleep(100_000)
    }
}

func processGroup(_ id: String) -> [String: Any] {
    let members: [[String: Any]] = running(id).map { app in
        ["role": "main", "name": app.localizedName ?? id, "pid": app.processIdentifier, "running": !app.isTerminated]
    }
    return ["app_id": id, "members": members]
}

/// Where an app keeps its data, sandboxed or not.
func dataPaths(_ id: String) -> [URL] {
    let library = home.appendingPathComponent("Library")
    return [
        "Containers/\(id)", "Application Support/\(id)", "Caches/\(id)", "Preferences/\(id).plist",
        "Saved Application State/\(id).savedState", "HTTPStorages/\(id)", "HTTPStorages/\(id).binarycookies",
        "WebKit/\(id)", "Cookies/\(id).binarycookies", "Logs/\(id)",
    ].map { library.appendingPathComponent($0) }
}

func clearData(_ id: String) throws {
    _ = try? run("/usr/bin/defaults", ["delete", id])
    for url in dataPaths(id) where FileManager.default.fileExists(atPath: url.path) {
        do {
            try FileManager.default.removeItem(at: url)
        } catch {
            throw HTTPError(500, "cannot remove \(url.path): \(error.localizedDescription)")
        }
    }
}

struct ResetBody: Decodable {
    var scope: String
    var app_id: String?
}

func reset(_ body: ResetBody) throws -> [String: Any] {
    let id = try AppState.shared.resolve(body.app_id)
    switch body.scope {
    case "process":
        stop(id)
    case "app-data":
        stop(id)
        try clearData(id)
    default:
        throw HTTPError(501, "reset scope \(body.scope) is not supported in the guest")
    }
    // The host runs the restore barrier next, which launches the app and
    // checks that it came up.
    return ["app_id": id, "scope": body.scope]
}

struct DeployBody: Decodable {
    var app_id: String?
    var artifact_path: String?
    var mode: String?
}

/// Install an app bundle and start it. The host sends the bundle as a tar
/// stream, or as JSON names one in the guest (a .app or a .tar of one);
/// JSON without a path restarts the installed app.
func deploy(_ request: HTTPRequest) throws -> [String: Any] {
    let started = Date()
    guard let upload = request.bodyFile else { throw HTTPError(400, "expected a tar stream of the .app bundle") }
    let files = FileManager.default
    var wanted = request.headers["x-clivm-app-id"] ?? ""
    var mode = request.headers["x-clivm-mode"] ?? "upgrade"
    var source = upload
    if (request.headers["content-type"] ?? "").hasPrefix("application/json") {
        let body: DeployBody
        do {
            body = try JSONDecoder().decode(DeployBody.self, from: Data(contentsOf: upload))
        } catch {
            throw HTTPError(400, "invalid JSON body: \(error.localizedDescription)")
        }
        wanted = body.app_id ?? ""
        mode = body.mode ?? "upgrade"
        guard let path = body.artifact_path, !path.isEmpty else {
            let id = try AppState.shared.resolve(wanted.isEmpty ? nil : wanted)
            stop(id)
            if mode == "clean" || mode == "reinstall" { try clearData(id) }
            return ["app_id": id, "pid": try launch(id), "replaced": false,
                    "duration_ms": Int(Date().timeIntervalSince(started) * 1000)]
        }
        source = URL(fileURLWithPath: path)
        guard files.fileExists(atPath: source.path) else {
            throw HTTPError(404, "\(path) does not exist in the guest; send the .app from the host instead")
        }
    }
    let staging = files.temporaryDirectory.appendingPathComponent("clivm-deploy-\(UUID().uuidString)")
    try files.createDirectory(at: staging, withIntermediateDirectories: true)
    defer { try? files.removeItem(at: staging) }
    if source.pathExtension == "app" {
        try files.copyItem(at: source, to: staging.appendingPathComponent(source.lastPathComponent))
    } else {
        _ = try run("/usr/bin/tar", ["-xf", source.path, "-C", staging.path])
    }
    let apps = try files.contentsOfDirectory(at: staging, includingPropertiesForKeys: nil).filter { $0.pathExtension == "app" }
    guard apps.count == 1, let app = apps.first else {
        throw HTTPError(400, "the upload must contain exactly one .app bundle at its top level, found \(apps.count)")
    }
    guard let info = NSDictionary(contentsOf: app.appendingPathComponent("Contents/Info.plist")),
          let bundleID = info["CFBundleIdentifier"] as? String else {
        throw HTTPError(400, "\(app.lastPathComponent) has no Contents/Info.plist with CFBundleIdentifier")
    }
    if !wanted.isEmpty && wanted != bundleID {
        throw HTTPError(409, "\(app.lastPathComponent) has bundle ID \(bundleID), not \(wanted)")
    }
    stop(bundleID)
    if mode == "clean" || mode == "reinstall" {
        try clearData(bundleID)
    }
    var parent = URL(fileURLWithPath: "/Applications")
    if !files.isWritableFile(atPath: parent.path) {
        parent = home.appendingPathComponent("Applications")
        try files.createDirectory(at: parent, withIntermediateDirectories: true)
    }
    let destination = parent.appendingPathComponent(app.lastPathComponent)
    let replaced = files.fileExists(atPath: destination.path)
    if replaced {
        try files.removeItem(at: destination)
    }
    try files.moveItem(at: app, to: destination)
    _ = try? run("/usr/bin/xattr", ["-dr", "com.apple.quarantine", destination.path])
    _ = try? run("/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister",
                 ["-f", "-R", "-trusted", destination.path])
    AppState.shared.appID = bundleID
    AppState.shared.setInstalled(bundleID, at: destination)
    let pid = try launch(bundleID)
    return [
        "app_id": bundleID, "build_id": info["CFBundleVersion"] as? String ?? "", "pid": pid, "replaced": replaced,
        "duration_ms": Int(Date().timeIntervalSince(started) * 1000), "path": destination.path,
    ]
}

/// Read-only roots an agent may query, by alias.
func stateRoots(_ id: String) -> [(String, URL)] {
    let library = home.appendingPathComponent("Library")
    let container = library.appendingPathComponent("Containers/\(id)/Data")
    let sandbox = FileManager.default.fileExists(atPath: container.path) ? container : library.appendingPathComponent("Application Support/\(id)")
    return [
        ("@sandbox", sandbox), ("@support", library.appendingPathComponent("Application Support/\(id)")),
        ("@cache", library.appendingPathComponent("Caches/\(id)")), ("@prefs", library.appendingPathComponent("Preferences")),
        ("@home", home),
    ]
}

func stateRootsReply(_ id: String) -> [[String: Any]] {
    stateRoots(id).map { alias, url in
        let exists = FileManager.default.fileExists(atPath: url.path)
        var root: [String: Any] = ["alias": alias, "real_path": url.path, "access": "ro", "status": exists ? "available" : "conditional"]
        if !exists { root["reason"] = "the app has not created it yet" }
        return root
    }
}

struct SQLBody: Decodable {
    var root: String
    var db: String
    var query: String
    var app_id: String?
}

func querySQLite(_ body: SQLBody) throws -> [[String: Any]] {
    let id = try AppState.shared.resolve(body.app_id)
    guard let (_, root) = stateRoots(id).first(where: { $0.0 == body.root }) else {
        throw HTTPError(400, "unknown state root \(body.root)")
    }
    let path = root.appendingPathComponent(body.db).standardizedFileURL.path
    guard !body.db.hasPrefix("/"), path.hasPrefix(root.standardizedFileURL.path + "/") else {
        throw HTTPError(400, "database path \(body.db) leaves \(body.root)")
    }
    guard FileManager.default.fileExists(atPath: path) else { throw HTTPError(404, "no database at \(path)") }
    var db: OpaquePointer?
    guard sqlite3_open_v2(path, &db, SQLITE_OPEN_READONLY, nil) == SQLITE_OK else {
        defer { sqlite3_close(db) }
        throw HTTPError(500, "open \(path): \(String(cString: sqlite3_errmsg(db)))")
    }
    defer { sqlite3_close(db) }
    sqlite3_busy_timeout(db, 2000)
    var statement: OpaquePointer?
    guard sqlite3_prepare_v2(db, body.query, -1, &statement, nil) == SQLITE_OK else {
        throw HTTPError(400, "SQL: \(String(cString: sqlite3_errmsg(db)))")
    }
    defer { sqlite3_finalize(statement) }
    guard sqlite3_stmt_readonly(statement) != 0 else { throw HTTPError(400, "only read-only statements are allowed") }
    var rows: [[String: Any]] = []
    while rows.count < 1000 {
        let rc = sqlite3_step(statement)
        if rc == SQLITE_DONE { break }
        guard rc == SQLITE_ROW else { throw HTTPError(500, "SQL: \(String(cString: sqlite3_errmsg(db)))") }
        var row: [String: Any] = [:]
        for i in 0..<sqlite3_column_count(statement) {
            let name = String(cString: sqlite3_column_name(statement, i))
            switch sqlite3_column_type(statement, i) {
            case SQLITE_INTEGER: row[name] = sqlite3_column_int64(statement, i)
            case SQLITE_FLOAT: row[name] = sqlite3_column_double(statement, i)
            case SQLITE_TEXT: row[name] = String(cString: sqlite3_column_text(statement, i))
            case SQLITE_BLOB:
                let count = Int(sqlite3_column_bytes(statement, i))
                row[name] = count == 0 ? "" : Data(bytes: sqlite3_column_blob(statement, i), count: count).base64EncodedString()
            default: row[name] = NSNull()
            }
        }
        rows.append(row)
    }
    return rows
}

/// App launches, exits and crash reports, for the host to drain.
final class Events {
    static let shared = Events()
    private struct Report {
        let modified: Date
        let bundleID: String
        let appName: String
        let bugType: String
        var emitted: Bool
    }
    private let lock = NSLock()
    private var items: [(UInt64, [String: Any])] = []
    private var seq: UInt64 = 0
    private var seen: [String: Report] = [:]
    private let started = Date()

    func add(_ category: String, _ summary: String, severity: String = "info", fields: [String: String] = [:]) {
        lock.lock()
        defer { lock.unlock() }
        seq += 1
        items.append((seq, ["seq": seq, "category": category, "summary": summary, "severity": severity,
                            "attribution": "temporal", "fields": fields,
                            "timestamp": ISO8601DateFormatter().string(from: Date())]))
        if items.count > 1000 { items.removeFirst(items.count - 1000) }
    }

    func drain(since: UInt64, epoch: UInt64) -> [String: Any] {
        lock.lock()
        defer { lock.unlock() }
        let events: [[String: Any]] = items.filter { $0.0 > since }.map { var e = $0.1; e["epoch"] = epoch; return e }
        return ["events": events, "cursor": seq]
    }

    func watch() {
        let center = NSWorkspace.shared.notificationCenter
        center.addObserver(forName: NSWorkspace.didTerminateApplicationNotification, object: nil, queue: nil) { note in
            guard let app = note.userInfo?[NSWorkspace.applicationUserInfoKey] as? NSRunningApplication,
                  let id = app.bundleIdentifier, id == AppState.shared.appID else { return }
            self.add("proc", "\(id) exited (pid \(app.processIdentifier))", fields: ["pid": "\(app.processIdentifier)"])
        }
        let reports = home.appendingPathComponent("Library/Logs/DiagnosticReports")
        Thread {
            while true {
                sleep(2)
                self.scan(reports)
            }
        }.start()
    }

    private func scan(_ dir: URL) {
        let id = AppState.shared.appID
        guard !id.isEmpty, let files = try? FileManager.default.contentsOfDirectory(
            at: dir, includingPropertiesForKeys: [.contentModificationDateKey]) else { return }
        for file in files where file.pathExtension == "ips" {
            let name = file.lastPathComponent
            guard let modified = try? file.resourceValues(forKeys: [.contentModificationDateKey]).contentModificationDate,
                  modified > started else { continue }
            if let known = seen[name], known.modified == modified {
                if known.bundleID == id && !known.emitted {
                    seen[name]?.emitted = true
                    add("crash", "\(known.appName) crashed", severity: "error",
                        fields: ["report": file.path, "bug_type": known.bugType])
                }
                continue
            }
            guard let handle = try? FileHandle(forReadingFrom: file) else { continue }
            let head = (try? handle.read(upToCount: 4096)) ?? Data()
            try? handle.close()
            guard let line = head.split(separator: 10).first,
                  let header = try? JSONSerialization.jsonObject(with: Data(line)) as? [String: Any] else { continue }
            let report = Report(modified: modified,
                                bundleID: header["bundleID"] as? String ?? "",
                                appName: header["app_name"] as? String ?? id,
                                bugType: "\(header["bug_type"] ?? "")",
                                emitted: header["bundleID"] as? String == id)
            seen[name] = report
            if report.emitted {
                add("crash", "\(report.appName) crashed", severity: "error",
                    fields: ["report": file.path, "bug_type": report.bugType])
            }
        }
    }
}
