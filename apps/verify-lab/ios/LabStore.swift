import Foundation
import SQLite3

// Both native builds use the same on-disk schema.
struct LabState {
    var counter = 0
    var dark = false
    var sync = false
    var selected = 0
    var tasks = 0

    var selection: String { selected == 0 ? "None" : "Item #\(selected)" }
    var summary: String {
        "Counter: \(counter)    •    Tasks: \(tasks)\nDark Theme: \(dark ? "On" : "Off")\nSelected: \(selection)"
    }
}

@MainActor
final class LabStore {
    private let file: URL
    private let readOnly: Bool
    private(set) var state = LabState()

    init(directory: URL, readOnly: Bool = false) throws {
        self.readOnly = readOnly
        file = directory.appendingPathComponent("verifylab.sqlite")
        if !readOnly {
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            try execute(
                """
                CREATE TABLE IF NOT EXISTS tasks(id INTEGER PRIMARY KEY, title TEXT NOT NULL);
                CREATE TABLE IF NOT EXISTS state(id INTEGER PRIMARY KEY CHECK(id=1),
                    counter INTEGER, dark INTEGER, sync INTEGER, selected INTEGER);
                INSERT OR IGNORE INTO state VALUES (1,0,0,0,0);
                """)
        }
        let rows = try select("SELECT *, (SELECT count(*) FROM tasks) AS tasks FROM state")
        guard let row = rows.first as? [String: Int] else { throw StoreError.invalidState }
        state = LabState(
            counter: row["counter"] ?? 0, dark: row["dark"] == 1,
            sync: row["sync"] == 1, selected: row["selected"] ?? 0, tasks: row["tasks"] ?? 0)
    }

    func update(_ change: (inout LabState) -> Void) throws {
        var next = state
        change(&next)
        try execute(
            """
            UPDATE state SET counter=\(next.counter), dark=\(next.dark ? 1 : 0),
                sync=\(next.sync ? 1 : 0), selected=\(next.selected) WHERE id=1
            """)
        state = next
    }

    func add(_ task: String) throws {
        try execute("INSERT INTO tasks(title) VALUES (?)", text: task)
        state.tasks += 1
    }

    private enum StoreError: Error {
        case invalidState, database, invalidQuery, resultTooLarge
    }

    private func connect(readOnly: Bool) throws -> OpaquePointer {
        var db: OpaquePointer?
        let flags = readOnly ? SQLITE_OPEN_READONLY : SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE
        guard sqlite3_open_v2(file.path, &db, flags, nil) == SQLITE_OK, let db else {
            sqlite3_close(db)
            throw StoreError.database
        }
        sqlite3_busy_timeout(db, 500)
        return db
    }

    private func execute(_ sql: String, text: String? = nil) throws {
        guard !readOnly else { throw StoreError.database }
        let db = try connect(readOnly: false)
        defer { sqlite3_close(db) }
        if let text {
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            guard sqlite3_prepare_v2(db, sql, -1, &statement, nil) == SQLITE_OK,
                sqlite3_bind_text(statement, 1, text, -1, unsafeBitCast(-1, to: sqlite3_destructor_type.self))
                    == SQLITE_OK,
                sqlite3_step(statement) == SQLITE_DONE
            else { throw StoreError.database }
        } else if sqlite3_exec(db, sql, nil, nil, nil) != SQLITE_OK {
            throw StoreError.database
        }
    }

    func select(_ query: String) throws -> [[String: Any]] {
        let sql = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard sql.prefix(6).uppercased() == "SELECT", !sql.utf8.contains(0) else { throw StoreError.invalidQuery }
        let db = try connect(readOnly: true)
        defer { sqlite3_close(db) }
        sqlite3_limit(db, SQLITE_LIMIT_LENGTH, 1_048_576)
        // Bound VM work on the UI thread, including joins without a LIMIT.
        sqlite3_progress_handler(db, 2_000_000, { _ in 1 }, nil)
        var statement: OpaquePointer?
        defer { sqlite3_finalize(statement) }
        let valid = sql.withCString { cString in
            var tail: UnsafePointer<CChar>?
            return sqlite3_prepare_v2(db, cString, -1, &statement, &tail) == SQLITE_OK
                && tail?.pointee == 0 && sqlite3_stmt_readonly(statement) != 0
        }
        guard valid else { throw StoreError.invalidQuery }
        var rows = [[String: Any]]()
        var bytes = 0
        while true {
            switch sqlite3_step(statement) {
            case SQLITE_DONE: return rows
            case SQLITE_ROW:
                var row = [String: Any]()
                for col in 0..<sqlite3_column_count(statement) {
                    let name = String(cString: sqlite3_column_name(statement, col))
                    switch sqlite3_column_type(statement, col) {
                    case SQLITE_INTEGER: row[name] = Int(sqlite3_column_int64(statement, col))
                    case SQLITE_FLOAT: row[name] = sqlite3_column_double(statement, col)
                    case SQLITE_TEXT: row[name] = String(cString: sqlite3_column_text(statement, col))
                    case SQLITE_BLOB:
                        let size = Int(sqlite3_column_bytes(statement, col))
                        row[name] =
                            sqlite3_column_blob(statement, col).map {
                                Data(bytes: $0, count: size).base64EncodedString()
                            } ?? ""
                    default: row[name] = NSNull()
                    }
                    bytes += name.utf8.count + Int(sqlite3_column_bytes(statement, col)) + 8
                    guard bytes <= 8_388_608 else { throw StoreError.resultTooLarge }
                }
                rows.append(row)
            default: throw StoreError.invalidQuery
            }
        }
    }
}
