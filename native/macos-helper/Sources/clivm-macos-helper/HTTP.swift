import Foundation

/// An error the HTTP layer reports with its own status code.
struct HTTPError: Error {
    let status: Int
    let message: String
    init(_ status: Int, _ message: String) {
        self.status = status
        self.message = message
    }
}

struct HTTPRequest {
    var method = ""
    var path = ""
    var query: [String: String] = [:]
    var headers: [String: String] = [:]
    var body = Data()
    /// Large uploads go to a temporary file instead of memory.
    var bodyFile: URL?

    func json<T: Decodable>(_ type: T.Type) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: body.isEmpty ? Data("{}".utf8) : body)
        } catch {
            throw HTTPError(400, "invalid JSON body: \(error.localizedDescription)")
        }
    }
}

struct HTTPResponse {
    var status = 200
    var body = Data()
    var contentType = "application/json"
    var headers: [String: String] = [:]

    static func json(_ value: Any, status: Int = 200) -> HTTPResponse {
        let data = (try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys, .fragmentsAllowed])) ?? Data("{}".utf8)
        return HTTPResponse(status: status, body: data)
    }

    static func encoded<T: Encodable>(_ value: T) throws -> HTTPResponse {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        return HTTPResponse(body: try encoder.encode(value))
    }
}

/// Bodies up to this size stay in memory. Larger ones are only accepted by
/// routes that stream them to disk.
let memoryBodyLimit = 32 << 20
let fileBodyLimit: Int64 = 16 << 30

/// A minimal HTTP/1.1 server: one request per connection, then close. The
/// host client never keeps connections alive.
final class HTTPServer {
    let handler: (HTTPRequest) throws -> HTTPResponse
    let streamedPaths: Set<String>

    init(streamedPaths: Set<String>, handler: @escaping (HTTPRequest) throws -> HTTPResponse) {
        self.handler = handler
        self.streamedPaths = streamedPaths
    }

    func serve(listener fd: Int32, peerAllowed: ((Int32) -> Bool)? = nil) {
        let thread = Thread { [self] in
            while true {
                let client = accept(fd, nil, nil)
                if client < 0 {
                    if errno == EINTR { continue }
                    log("accept failed: \(String(cString: strerror(errno)))")
                    sleep(1)
                    continue
                }
                if let peerAllowed, !peerAllowed(client) {
                    log("rejected TCP connection from an address outside local and private networks")
                    close(client)
                    continue
                }
                var on: Int32 = 1
                setsockopt(client, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
                DispatchQueue.global().async { self.handle(client) }
            }
        }
        thread.start()
    }

    private func handle(_ fd: Int32) {
        defer { close(fd) }
        let connection = Connection(fd)
        var request = HTTPRequest()
        var response: HTTPResponse
        do {
            request = try connection.readRequest(streamed: streamedPaths)
            response = try handler(request)
        } catch let error as HTTPError {
            response = .json(["error": error.message], status: error.status)
        } catch {
            response = .json(["error": "\(error.localizedDescription)"], status: 500)
        }
        if let file = request.bodyFile { try? FileManager.default.removeItem(at: file) }
        connection.write(response)
    }
}

final class Connection {
    let fd: Int32
    var buffer = Data()

    init(_ fd: Int32) { self.fd = fd }

    private func fill() throws -> Bool {
        var chunk = [UInt8](repeating: 0, count: 1 << 16)
        let n = chunk.withUnsafeMutableBytes { read(fd, $0.baseAddress, $0.count) }
        if n < 0 { throw HTTPError(400, "read failed: \(String(cString: strerror(errno)))") }
        if n == 0 { return false }
        buffer.append(contentsOf: chunk[0..<n])
        return true
    }

    func readRequest(streamed: Set<String>) throws -> HTTPRequest {
        let separator = Data("\r\n\r\n".utf8)
        var end = buffer.range(of: separator)
        while end == nil {
            guard buffer.count < 65536 else { throw HTTPError(431, "request header too large") }
            guard try fill() else { throw HTTPError(400, "connection closed before the request ended") }
            end = buffer.range(of: separator)
        }
        let head = String(decoding: buffer[buffer.startIndex..<end!.lowerBound], as: UTF8.self)
        buffer.removeSubrange(buffer.startIndex..<end!.upperBound)
        var lines = head.components(separatedBy: "\r\n")
        let start = lines.removeFirst().split(separator: " ")
        guard start.count == 3 else { throw HTTPError(400, "malformed request line") }
        var request = HTTPRequest()
        request.method = String(start[0])
        let target = String(start[1])
        let parts = target.split(separator: "?", maxSplits: 1)
        request.path = String(parts[0])
        if parts.count == 2 {
            for item in parts[1].split(separator: "&") {
                let pair = item.split(separator: "=", maxSplits: 1)
                let key = String(pair[0]).removingPercentEncoding ?? String(pair[0])
                let value = pair.count == 2 ? (String(pair[1]).replacingOccurrences(of: "+", with: " ").removingPercentEncoding ?? "") : ""
                request.query[key] = value
            }
        }
        for line in lines where !line.isEmpty {
            guard let colon = line.firstIndex(of: ":") else { continue }
            let name = line[..<colon].trimmingCharacters(in: .whitespaces).lowercased()
            request.headers[name] = line[line.index(after: colon)...].trimmingCharacters(in: .whitespaces)
        }
        let length = Int64(request.headers["content-length"] ?? "0") ?? -1
        guard length >= 0 else { throw HTTPError(400, "invalid Content-Length") }
        if streamed.contains(request.path) {
            guard length <= fileBodyLimit else { throw HTTPError(413, "upload too large") }
            request.bodyFile = try readBody(toFileOfLength: length)
        } else {
            guard length <= memoryBodyLimit else { throw HTTPError(413, "request body too large") }
            while buffer.count < Int(length) {
                guard try fill() else { throw HTTPError(400, "connection closed before the body ended") }
            }
            request.body = buffer.prefix(Int(length))
        }
        return request
    }

    private func readBody(toFileOfLength length: Int64) throws -> URL {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("clivm-upload-\(UUID().uuidString)")
        guard FileManager.default.createFile(atPath: url.path, contents: nil, attributes: [.posixPermissions: 0o600]) else {
            throw HTTPError(500, "cannot create \(url.path)")
        }
        let file = try FileHandle(forWritingTo: url)
        defer { try? file.close() }
        var remaining = length
        do {
            while remaining > 0 {
                if buffer.isEmpty {
                    guard try fill() else { throw HTTPError(400, "connection closed before the upload ended") }
                }
                let take = Int(min(Int64(buffer.count), remaining))
                try file.write(contentsOf: buffer.prefix(take))
                buffer.removeFirst(take)
                remaining -= Int64(take)
            }
        } catch {
            try? FileManager.default.removeItem(at: url)
            throw error
        }
        return url
    }

    func write(_ response: HTTPResponse) {
        let reason = [200: "OK", 400: "Bad Request", 404: "Not Found", 409: "Conflict", 413: "Payload Too Large",
                      431: "Request Header Fields Too Large", 500: "Internal Server Error", 501: "Not Implemented",
                      503: "Service Unavailable"][response.status] ?? "Error"
        var head = "HTTP/1.1 \(response.status) \(reason)\r\nContent-Type: \(response.contentType)\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n"
        for (name, value) in response.headers.sorted(by: { $0.key < $1.key }) {
            head += "\(name): \(value)\r\n"
        }
        var data = Data((head + "\r\n").utf8)
        data.append(response.body)
        data.withUnsafeBytes { raw in
            var offset = 0
            while offset < raw.count {
                let n = Foundation.write(fd, raw.baseAddress! + offset, raw.count - offset)
                if n <= 0 { return }
                offset += n
            }
        }
    }
}

/// Listen on a vsock port inside the guest. The VZ runner connects the host
/// to it through the VM's virtio socket device.
func vsockListener(port: UInt32) throws -> Int32 {
    let fd = socket(AF_VSOCK, SOCK_STREAM, 0)
    guard fd >= 0 else { throw HTTPError(500, "vsock socket: \(String(cString: strerror(errno)))") }
    var address = sockaddr_vm()
    address.svm_len = UInt8(MemoryLayout<sockaddr_vm>.size)
    address.svm_family = sa_family_t(AF_VSOCK)
    address.svm_port = port
    address.svm_cid = UInt32(bitPattern: -1)
    let rc = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_vm>.size)) }
    }
    guard rc == 0, listen(fd, 32) == 0 else {
        let message = String(cString: strerror(errno))
        close(fd)
        throw HTTPError(500, "vsock port \(port): \(message)")
    }
    return fd
}

/// tcpPeerAllowed accepts loopback, link-local and private IPv4 peers. QEMU
/// user-network forwarding arrives from 10.0.2.2, and host-managed bridges
/// use a private address; public peers cannot drive the helper.
func tcpPeerAllowed(_ fd: Int32) -> Bool {
    var address = sockaddr_in()
    var length = socklen_t(MemoryLayout<sockaddr_in>.size)
    let rc = withUnsafeMutablePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getpeername(fd, $0, &length) }
    }
    guard rc == 0, address.sin_family == sa_family_t(AF_INET) else { return false }
    let ip = UInt32(bigEndian: address.sin_addr.s_addr)
    let b0 = Int(ip >> 24), b1 = Int((ip >> 16) & 0xff)
    switch b0 {
    case 127, 10:
        return true
    case 172:
        return (16...31).contains(b1)
    case 192, 169:
        return b0 == 192 && b1 == 168 || b0 == 169 && b1 == 254
    default:
        return false
    }
}

/// Listen on a TCP port for guests that reach the host through a forwarded
/// port instead of a virtio socket.
func tcpListener(port: UInt16) throws -> Int32 {
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { throw HTTPError(500, "tcp socket: \(String(cString: strerror(errno)))") }
    var on: Int32 = 1
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, socklen_t(MemoryLayout<Int32>.size))
    var address = sockaddr_in()
    address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
    address.sin_family = sa_family_t(AF_INET)
    address.sin_port = port.bigEndian
    address.sin_addr = in_addr(s_addr: INADDR_ANY)
    let rc = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) }
    }
    guard rc == 0, listen(fd, 32) == 0 else {
        let message = String(cString: strerror(errno))
        close(fd)
        throw HTTPError(500, "tcp port \(port): \(message)")
    }
    return fd
}

let logLock = NSLock()
func log(_ message: String) {
    let line = "\(ISO8601DateFormatter().string(from: Date())) \(message)\n"
    logLock.lock()
    FileHandle.standardError.write(Data(line.utf8))
    logLock.unlock()
}
