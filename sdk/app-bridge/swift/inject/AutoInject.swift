#if DEBUG
import Foundation

// Only transport metadata enters the bounded queue. URLs, headers, payloads
// and NSError descriptions can contain identifiers or credentials.
private final class NetworkEvents: @unchecked Sendable {
    static let shared = NetworkEvents()
    private let epoch = UInt64(ProcessInfo.processInfo.environment["CLIVM_APP_BRIDGE_EPOCH"] ?? "1") ?? 1
    private let lock = NSLock()
    private var sequence: UInt64 = 0
    private var events: [CLIVMAppBridge.Object] = []
    private let timestamp = ISO8601DateFormatter()

    func record(_ request: URLRequest, status: Int?, error: Error?, start: DispatchTime) {
        let allowed = ["GET", "POST", "PUT", "PATCH", "HEAD", "DELETE", "OPTIONS"]
        let method = request.httpMethod.flatMap { allowed.contains($0) ? $0 : nil } ?? "HTTP"
        let outcome = error == nil ? status.map(String.init) ?? "complete" : "failed"
        let ms = (DispatchTime.now().uptimeNanoseconds - start.uptimeNanoseconds) / 1_000_000
        lock.lock()
        defer { lock.unlock() }
        sequence += 1
        if events.count == 512 { events.removeFirst() }
        events.append([
            "seq": sequence, "epoch": epoch, "timestamp": timestamp.string(from: Date()),
            "category": "network", "attribution": "unknown", "summary": "\(method) \(outcome)",
            "fields": ["method": method, "status": outcome, "duration_ms": String(ms)]
        ])
    }

    func drain(_ params: CLIVMAppBridge.Object) -> CLIVMAppBridge.Object {
        let since = params["since"] as? UInt64 ?? 0
        lock.lock()
        defer { lock.unlock() }
        guard params["epoch"] as? UInt64 == epoch else { return ["cursor": since, "events": []] }
        return ["cursor": max(since, sequence),
                "events": events.filter { ($0["seq"] as? UInt64 ?? 0) > since }]
    }
}

private let bridgePort = UInt16(ProcessInfo.processInfo.environment["CLIVM_APP_BRIDGE_PORT"] ?? "7734")

// Forward incrementally so a long response never needs to fit in memory.
// Foundation only consults registered protocols for compatible URL loaders.
private final class TraceProtocol: URLProtocol, URLSessionDataDelegate, @unchecked Sendable {
    private static let handled = "com.clivm.debug.forwarded"
    private let start = DispatchTime.now()
    private var forwardedTask: URLSessionDataTask?
    private var status: Int?

    override class func canInit(with request: URLRequest) -> Bool {
        guard let url = request.url, let scheme = url.scheme?.lowercased(),
              scheme == "http" || scheme == "https",
              URLProtocol.property(forKey: handled, in: request) == nil else { return false }
        return !(url.host == "127.0.0.1" && url.port == bridgePort.map(Int.init))
    }

    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        let forwarded = (request as NSURLRequest).mutableCopy() as! NSMutableURLRequest
        URLProtocol.setProperty(true, forKey: Self.handled, in: forwarded)
        let config = URLSessionConfiguration.default
        config.protocolClasses = config.protocolClasses?.filter { $0 != TraceProtocol.self }
        let session = URLSession(configuration: config, delegate: self, delegateQueue: nil)
        let next = session.dataTask(with: forwarded as URLRequest)
        forwardedTask = next
        next.resume()
        session.finishTasksAndInvalidate()
    }

    override func stopLoading() { forwardedTask?.cancel() }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask,
                    didReceive response: URLResponse,
                    completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        status = (response as? HTTPURLResponse)?.statusCode
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        client?.urlProtocol(self, didLoad: data)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        NetworkEvents.shared.record(request, status: status, error: error, start: start)
        if let error {
            client?.urlProtocol(self, didFailWithError: error)
        } else {
            client?.urlProtocolDidFinishLoading(self)
        }
    }
}

// Swift static initialization retains the listener and makes startup idempotent.
private let bridge: CLIVMAppBridge? = {
    guard let port = bridgePort, port > 0 else { return nil }
    do {
        let instance = try CLIVMAppBridge(port: port, handlers: [
            "events.drain": { NetworkEvents.shared.drain($0) }
        ])
        URLProtocol.registerClass(TraceProtocol.self)
        return instance
    } catch {
        NSLog("CLIVM debug bridge could not start")
        return nil
    }
}()

@_cdecl("clivm_autoinject_init")
public func clivm_autoinject_init() {
    autoreleasepool { _ = bridge }
}
#endif
