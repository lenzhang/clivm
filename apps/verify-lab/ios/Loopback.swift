#if os(macOS) || DEBUG
import Foundation
import Network

typealias JSON = [String: Any]

// Leave normal automation at full speed. Demo runs pace input for the 15 Hz recorder.
let animateInput = ProcessInfo.processInfo.environment["CLIVM_ANIMATE_INPUT"] == "1"

struct Request {
    let route: String
    let url: URLComponents
    let body: JSON

    func param(_ name: String) -> String? {
        url.queryItems?.first { $0.name == name }?.value
    }
}

enum BridgeError: Error {
    case malformed, unknownRoute, unavailable, missingTarget
}

// One bounded HTTP request per connection. The native bridges only need
// JSON with Content-Length. All view access stays on the main actor.
@MainActor
final class Loopback {
    typealias Handler = @MainActor (Request) async throws -> Any
    private let listener: NWListener

    init(variable: String, defaultPort: UInt16, handler: @escaping Handler) throws {
        let raw = ProcessInfo.processInfo.environment[variable] ?? String(defaultPort)
        guard let number = UInt16(raw), number > 0, let port = NWEndpoint.Port(rawValue: number) else {
            throw BridgeError.malformed
        }
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: port)
        listener = try NWListener(using: parameters)
        listener.stateUpdateHandler = { state in
            if case .failed(let error) = state {
                NSLog("Loopback listener failed: %@", String(describing: error))
                exit(1)
            }
        }
        listener.newConnectionHandler = { connection in
            connection.start(queue: .main)
            DispatchQueue.main.asyncAfter(deadline: .now() + 10) { [weak connection] in connection?.cancel() }
            Task { @MainActor in
                do {
                    let request = try await Self.read(connection)
                    let result = try await handler(request)
                    try Self.reply(connection, 200, result)
                } catch {
                    try? Self.reply(connection, 400, ["status": 1, "value": String(describing: error)])
                }
            }
        }
        listener.start(queue: .main)
    }

    private static func read(_ connection: NWConnection) async throws -> Request {
        var data = Data()
        while data.count <= 1_048_576 {
            let chunk: Data = try await withCheckedThrowingContinuation { continuation in
                connection.receive(minimumIncompleteLength: 1, maximumLength: 65536) { part, _, _, _ in
                    if let part, !part.isEmpty {
                        continuation.resume(returning: part)
                    } else {
                        continuation.resume(throwing: BridgeError.malformed)
                    }
                }
            }
            data.append(chunk)
            guard let boundary = data.range(of: Data("\r\n\r\n".utf8)) else {
                if data.count > 16384 { throw BridgeError.malformed }
                continue
            }
            let lines = String(decoding: data[..<boundary.lowerBound], as: UTF8.self).components(separatedBy: "\r\n")
            let start = lines[0].split(separator: " ")
            guard start.count == 3, let url = URLComponents(string: String(start[1])) else {
                throw BridgeError.malformed
            }
            var length = 0
            for line in lines.dropFirst() {
                let field = line.lowercased().split(separator: ":", maxSplits: 1)
                if field.first == "content-length" {
                    guard field.count == 2, let count = Int(field[1].trimmingCharacters(in: .whitespaces)),
                        (0...1_048_576).contains(count)
                    else { throw BridgeError.malformed }
                    length = count
                }
            }
            let payload = data[boundary.upperBound...]
            if payload.count < length { continue }
            var body = JSON()
            if length > 0 {
                guard let object = try JSONSerialization.jsonObject(with: payload.prefix(length)) as? JSON else {
                    throw BridgeError.malformed
                }
                body = object
            }
            return Request(route: "\(start[0]) \(url.path)", url: url, body: body)
        }
        throw BridgeError.malformed
    }

    private static func reply(_ connection: NWConnection, _ code: Int, _ result: Any) throws {
        let body = try JSONSerialization.data(withJSONObject: result)
        let status = code == 200 ? "200 OK" : "400 Bad Request"
        let header =
            "HTTP/1.1 \(status)\r\nContent-Type: application/json\r\nContent-Length: \(body.count)\r\nConnection: close\r\n\r\n"
        connection.send(content: Data(header.utf8) + body, completion: .contentProcessed { _ in connection.cancel() })
    }
}
#endif
