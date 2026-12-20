import Foundation

/// The root half of the helper. It only shifts the system clock and renews
/// the guest's DHCP lease, for one user's helper.
struct PrivilegedRequest: Codable {
    var op: String
    var offset_ms: Int64?
}

struct PrivilegedReply: Codable {
    var ok: Bool
    var error: String?
}

func unixAddress(_ path: String) throws -> sockaddr_un {
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    address.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
    let bytes = Array(path.utf8) + [0]
    guard bytes.count <= MemoryLayout.size(ofValue: address.sun_path) else { throw HTTPError(500, "socket path too long") }
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
    return address
}

func readLine(_ fd: Int32, limit: Int = 4096) -> Data? {
    var line = Data()
    var byte: UInt8 = 0
    while line.count < limit {
        let n = read(fd, &byte, 1)
        if n <= 0 { return line.isEmpty ? nil : line }
        if byte == 10 { return line }
        line.append(byte)
    }
    return nil
}

func writeLine<T: Encodable>(_ fd: Int32, _ value: T) {
    var data = (try? JSONEncoder().encode(value)) ?? Data("{}".utf8)
    data.append(10)
    _ = data.withUnsafeBytes { write(fd, $0.baseAddress, $0.count) }
}

func shiftClock(by offsetMS: Int64) throws {
    var now = timeval()
    gettimeofday(&now, nil)
    let micros = Int64(now.tv_sec) * 1_000_000 + Int64(now.tv_usec) + offsetMS * 1000
    var next = timeval(tv_sec: Int(micros / 1_000_000), tv_usec: Int32(micros % 1_000_000))
    guard settimeofday(&next, nil) == 0 else {
        throw HTTPError(500, "settimeofday: \(String(cString: strerror(errno)))")
    }
}

/// The first interface with an IPv4 address other than loopback.
func primaryInterface() -> (String, String)? {
    var list: UnsafeMutablePointer<ifaddrs>?
    guard getifaddrs(&list) == 0 else { return nil }
    defer { freeifaddrs(list) }
    var cursor = list
    while let entry = cursor {
        defer { cursor = entry.pointee.ifa_next }
        guard let address = entry.pointee.ifa_addr, address.pointee.sa_family == sa_family_t(AF_INET),
              entry.pointee.ifa_flags & UInt32(IFF_LOOPBACK) == 0, entry.pointee.ifa_flags & UInt32(IFF_UP) != 0
        else { continue }
        var host = [CChar](repeating: 0, count: Int(NI_MAXHOST))
        getnameinfo(address, socklen_t(address.pointee.sa_len), &host, socklen_t(host.count), nil, 0, NI_NUMERICHOST)
        return (String(cString: entry.pointee.ifa_name), String(cString: host))
    }
    return nil
}

func privilegedDaemon(socket path: String, uid allowed: uid_t) throws -> Never {
    let fd = socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else { throw HTTPError(500, "socket failed") }
    try? FileManager.default.createDirectory(atPath: (path as NSString).deletingLastPathComponent, withIntermediateDirectories: true)
    unlink(path)
    var address = try unixAddress(path)
    let rc = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
    }
    guard rc == 0, listen(fd, 8) == 0 else { throw HTTPError(500, "cannot listen on \(path)") }
    chmod(path, 0o666)
    log("privileged helper listening on \(path) for uid \(allowed)")
    while true {
        let client = accept(fd, nil, nil)
        if client < 0 { continue }
        var peer: uid_t = 0
        var group: gid_t = 0
        guard getpeereid(client, &peer, &group) == 0, peer == allowed || peer == 0 else {
            writeLine(client, PrivilegedReply(ok: false, error: "uid not allowed"))
            close(client)
            continue
        }
        var reply = PrivilegedReply(ok: true)
        if let line = readLine(client), let request = try? JSONDecoder().decode(PrivilegedRequest.self, from: line) {
            do {
                switch request.op {
                case "clock":
                    try shiftClock(by: request.offset_ms ?? 0)
                case "renew":
                    let name = primaryInterface()?.0 ?? "en0"
                    let task = Process()
                    task.executableURL = URL(fileURLWithPath: "/usr/sbin/ipconfig")
                    task.arguments = ["set", name, "DHCP"]
                    try task.run()
                    task.waitUntilExit()
                    if task.terminationStatus != 0 { throw HTTPError(500, "ipconfig set \(name) DHCP exited \(task.terminationStatus)") }
                default:
                    throw HTTPError(400, "unknown operation \(request.op)")
                }
            } catch let error as HTTPError {
                reply = PrivilegedReply(ok: false, error: error.message)
            } catch {
                reply = PrivilegedReply(ok: false, error: error.localizedDescription)
            }
        } else {
            reply = PrivilegedReply(ok: false, error: "malformed request")
        }
        writeLine(client, reply)
        close(client)
    }
}

let privilegedSocket = "/var/run/clivm/privileged.sock"

/// Ask the root helper to do something on this helper's behalf.
func privileged(_ request: PrivilegedRequest) throws {
    let fd = socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else { throw HTTPError(500, "socket failed") }
    defer { close(fd) }
    var timeout = timeval(tv_sec: 5, tv_usec: 0)
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
    var address = try unixAddress(privilegedSocket)
    let rc = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size)) }
    }
    guard rc == 0 else {
        throw HTTPError(503, "the privileged helper is not running (\(privilegedSocket): \(String(cString: strerror(errno))))")
    }
    writeLine(fd, request)
    guard let line = readLine(fd), let reply = try? JSONDecoder().decode(PrivilegedReply.self, from: line) else {
        throw HTTPError(502, "no reply from the privileged helper")
    }
    if !reply.ok { throw HTTPError(500, reply.error ?? "privileged helper failed") }
}

func unixMS() -> Int64 { Int64((Date().timeIntervalSince1970 * 1000).rounded()) }
