#if DEBUG
import Foundation
import Network

// Retain one instance for the lifetime of a debug session. Handlers execute
// on a serial background queue. Dispatch to the app's model queue as needed.
final class CLIVMAppBridge: @unchecked Sendable {
    typealias Object = [String: Any]
    typealias Handler = @Sendable (Object) throws -> Object
    private let listener: NWListener
    private let queue = DispatchQueue(label: "clivm.debug.bridge")
    private let handlers: [String: Handler]

    init(port: UInt16 = 7332, handlers: [String: Handler]) throws {
        self.handlers = handlers
        let tcp = NWParameters.tcp
        tcp.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .init(rawValue: port)!)
        listener = try NWListener(using: tcp)
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            connection.start(queue: self.queue)
            self.queue.asyncAfter(deadline: .now() + 5) { connection.cancel() }
            self.receive(connection, Data())
        }
        listener.start(queue: queue)
    }

    deinit { listener.cancel() }

    private func receive(_ connection: NWConnection, _ prefix: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 65536) { [weak self] chunk, _, done, error in
            guard let self, let chunk, error == nil else { connection.cancel(); return }
            let data = prefix + chunk
            guard data.count <= 1048576 + 8192 else { connection.cancel(); return }
            let delimiter = Data("\r\n\r\n".utf8)
            guard let split = data.range(of: delimiter) else {
                if done || data.count > 8192 { connection.cancel(); return }
                self.receive(connection, data)
                return
            }
            let lines = String(decoding: data[..<split.lowerBound], as: UTF8.self)
                .components(separatedBy: "\r\n")
            guard lines.first == "POST /__clivm/rpc HTTP/1.1",
                  let line = lines.first(where: { $0.lowercased().hasPrefix("content-length:") }),
                  let size = Int(line.dropFirst(15).trimmingCharacters(in: .whitespaces)),
                  (1...1048576).contains(size) else { connection.cancel(); return }
            let body = data[split.upperBound...]
            guard body.count >= size else {
                if done { connection.cancel(); return }
                self.receive(connection, data)
                return
            }
            let response = self.rpc(Data(body.prefix(size)))
            let head = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: \(response.count)\r\nConnection: close\r\n\r\n"
            connection.send(content: Data(head.utf8) + response, completion: .contentProcessed { _ in
                connection.cancel()
            })
        }
    }

    private func rpc(_ data: Data) -> Data {
        let request = (try? JSONSerialization.jsonObject(with: data)) as? Object
        let id = request?["id"] ?? NSNull()
        func failure(_ code: Int, _ message: String) -> Data {
            let error: Object = ["code": code, "message": message]
            let reply: Object = ["jsonrpc": "2.0", "id": id, "error": error]
            return (try? JSONSerialization.data(withJSONObject: reply)) ?? Data()
        }
        guard request?["jsonrpc"] as? String == "2.0", id is NSNumber,
              let method = request?["method"] as? String, let params = request?["params"] as? Object
        else { return failure(-32600, "Invalid request") }
        do {
            let result: Object
            switch method {
            case "ping": result = ["ok": true]
            case "capabilities":
                result = ["capabilities": handlers.mapValues { _ in ["status": "available"] }]
            case "fixture.apply", "fixture.verify", "sql.query", "kv.get",
                 "clock.freeze", "clock.advance", "events.drain":
                guard let handler = handlers[method] else { return failure(-32601, "Unsupported method") }
                result = try handler(params)
            default: return failure(-32601, "Unknown method")
            }
            let reply: Object = ["jsonrpc": "2.0", "id": id, "result": result]
            guard JSONSerialization.isValidJSONObject(reply) else { return failure(-32603, "Invalid result") }
            return try JSONSerialization.data(withJSONObject: reply)
        } catch { return failure(-32000, "Handler failed") }
    }
}
#endif
