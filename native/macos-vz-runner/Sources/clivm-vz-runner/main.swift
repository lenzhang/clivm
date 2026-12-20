import AppKit
import CoreImage
import Foundation
import Security
import ImageIO
import UniformTypeIdentifiers
import Virtualization

struct Failure: LocalizedError {
    let errorDescription: String?
    init(_ message: String) { errorDescription = message }
}

struct Arguments {
    var flags = [String: String]()
    init(_ args: ArraySlice<String>) throws {
        var it = args.makeIterator()
        while let key = it.next() {
            guard key.hasPrefix("--"), flags[key] == nil,
                  let value = it.next(), !value.isEmpty, !value.hasPrefix("--")
            else { throw Failure("Invalid or duplicate option \(key)") }
            flags[key] = value
        }
    }

    func require(_ key: String) throws -> String {
        guard let value = flags[key] else { throw Failure("Missing \(key)") }
        return value
    }

    func url(_ key: String) throws -> URL { URL(fileURLWithPath: try require(key)) }

    func bool(_ key: String) throws -> Bool {
        switch flags[key] {
        case nil, "false", "no", "0": return false
        case "true", "yes", "1": return true
        default: throw Failure("\(key) expects true or false")
        }
    }

    /// A file of the VM bundle: the explicit flag, or its name in --bundle.
    func file(_ key: String, _ name: String) throws -> URL {
        if let value = flags[key] { return URL(fileURLWithPath: value) }
        guard let bundle = flags["--bundle"] else { throw Failure("Missing \(key) or --bundle") }
        return URL(fileURLWithPath: bundle).appendingPathComponent(name)
    }
}

/// The files of a VM bundle, as clivm template prepare writes them.
enum BundleFile {
    static let disk = "Disk.img"
    static let aux = "Aux.img"
    static let model = "HardwareModel.bin"
    static let identity = "MachineIdentifier.bin"
}

let output = NSLock()

/// Carries a framework object across a completion handler's queue hop.
struct Unchecked<T>: @unchecked Sendable { let value: T }

func json(_ value: [String: Any]) -> Data {
    var data = (try? JSONSerialization.data(withJSONObject: value, options: .sortedKeys)) ?? Data("{}".utf8)
    data.append(10)
    return data
}

func emit(_ value: [String: Any]) {
    output.lock()
    FileHandle.standardOutput.write(json(value))
    output.unlock()
}

@MainActor
func latestRestoreImage() async -> Result<VZMacOSRestoreImage, Error> {
    let result = await withCheckedContinuation { (continuation: CheckedContinuation<Unchecked<Result<VZMacOSRestoreImage, Error>>, Never>) in
        VZMacOSRestoreImage.fetchLatestSupported { continuation.resume(returning: Unchecked(value: $0)) }
    }
    return result.value
}

@MainActor
func inspectHost() async {
    let supported = VZVirtualMachine.isSupported
    var report: [String: Any] = [
        "virtualization_supported": supported,
        "min_cpus": VZVirtualMachineConfiguration.minimumAllowedCPUCount,
        "max_cpus": VZVirtualMachineConfiguration.maximumAllowedCPUCount,
        "min_memory_mib": VZVirtualMachineConfiguration.minimumAllowedMemorySize >> 20,
        "max_memory_mib": VZVirtualMachineConfiguration.maximumAllowedMemorySize >> 20,
        "fetch_latest_supported": false,
        "guest_provisioning": provisioningSupported,
        "screenshot": screenshotSupported,
    ]
    if supported {
        // This queries Apple's catalog only. Never download the restore payload.
        switch await latestRestoreImage() {
        case .success(let image):
            let version = image.operatingSystemVersion
            report["fetch_latest_supported"] = true
            report["latest_build"] = image.buildVersion
            report["latest_version"] = "\(version.majorVersion).\(version.minorVersion).\(version.patchVersion)"
            report["latest_url"] = image.url.absoluteString
            report["hardware_model_base64"] = image.mostFeaturefulSupportedConfiguration?.hardwareModel.dataRepresentation.base64EncodedString()
        case .failure(let error):
            report["catalog_error"] = error.localizedDescription
        }
    }
    FileHandle.standardOutput.write(json(report))
}

var provisioningSupported: Bool {
    if #available(macOS 27, *) { return true }
    return false
}

var screenshotSupported: Bool {
    VZGraphicsDisplay.instancesRespond(to: screenshotSelector)
}

@MainActor
func initAux(_ args: Arguments) throws {
    guard let bytes = Data(base64Encoded: try args.require("--hw-model")),
          let model = VZMacHardwareModel(dataRepresentation: bytes), model.isSupported
    else { throw Failure("Invalid or unsupported hardware model") }
    let aux = try args.url("--aux")
    let id = try args.url("--machine-id")
    try VZMacMachineIdentifier().dataRepresentation.write(to: id, options: .withoutOverwriting)
    do {
        _ = try VZMacAuxiliaryStorage(creatingStorageAt: aux, hardwareModel: model, options: [])
    } catch {
        try? FileManager.default.removeItem(at: id)
        throw error
    }
}

/// Give a cloned bundle its own machine identity, so two clones of one
/// template never share it.
func newMachineID(_ args: Arguments) throws {
    try VZMacMachineIdentifier().dataRepresentation.write(to: try args.url("--out"), options: .atomic)
}

struct Display {
    var width = 1440, height = 900, ppi = 80

    init(_ text: String?) throws {
        guard let text else { return }
        let parts = text.split(separator: "@", maxSplits: 1)
        let size = parts[0].split(separator: "x")
        guard size.count == 2, let w = Int(size[0]), let h = Int(size[1]), w >= 640, h >= 480, w <= 6016, h <= 3384
        else { throw Failure("--display expects WIDTHxHEIGHT[@PPI], for example 1440x900@80") }
        width = w
        height = h
        if parts.count == 2 {
            guard let p = Int(parts[1]), p >= 72, p <= 300 else { throw Failure("--display PPI must be 72 to 300") }
            ppi = p
        }
    }
}

struct Machine {
    var disk, aux, model, identity: URL
    var cpus: Int
    var memory: UInt64
    var display: Display
    var mac: String?

    init(_ args: Arguments) throws {
        disk = try args.file("--disk", BundleFile.disk)
        aux = try args.file("--aux", BundleFile.aux)
        model = try args.file("--hw-model", BundleFile.model)
        identity = try args.file("--machine-id", BundleFile.identity)
        guard let cpus = Int(try args.require("--cpus")), cpus > 0,
              let mib = UInt64(try args.require("--memory-mib")), mib > 0, mib <= UInt64.max >> 20
        else { throw Failure("Invalid CPU count or memory size") }
        self.cpus = cpus
        memory = mib << 20
        display = try Display(args.flags["--display"])
        mac = args.flags["--mac"]
    }

    @MainActor
    func configuration() throws -> VZVirtualMachineConfiguration {
        let hardware = try Data(contentsOf: model)
        let id = try Data(contentsOf: identity)
        guard let model = VZMacHardwareModel(dataRepresentation: hardware), model.isSupported,
              let identifier = VZMacMachineIdentifier(dataRepresentation: id)
        else { throw Failure("Invalid hardware model or machine ID") }
        let platform = VZMacPlatformConfiguration()
        platform.hardwareModel = model
        platform.machineIdentifier = identifier
        platform.auxiliaryStorage = VZMacAuxiliaryStorage(url: aux)
        let config = VZVirtualMachineConfiguration()
        config.platform = platform
        config.cpuCount = cpus
        config.memorySize = memory
        config.bootLoader = VZMacOSBootLoader()
        let attachment = try VZDiskImageStorageDeviceAttachment(url: disk, readOnly: false)
        config.storageDevices = [VZVirtioBlockDeviceConfiguration(attachment: attachment)]
        let net = VZVirtioNetworkDeviceConfiguration()
        net.attachment = VZNATNetworkDeviceAttachment()
        if let mac {
            guard let address = VZMACAddress(string: mac) else { throw Failure("Invalid --mac \(mac)") }
            net.macAddress = address
        }
        config.networkDevices = [net]
        let graphics = VZMacGraphicsDeviceConfiguration()
        graphics.displays = [VZMacGraphicsDisplayConfiguration(
            widthInPixels: display.width, heightInPixels: display.height, pixelsPerInch: display.ppi)]
        config.graphicsDevices = [graphics]
        config.socketDevices = [VZVirtioSocketDeviceConfiguration()]
        config.entropyDevices = [VZVirtioEntropyDeviceConfiguration()]
        config.memoryBalloonDevices = [VZVirtioTraditionalMemoryBalloonDeviceConfiguration()]
        config.keyboards = [VZUSBKeyboardConfiguration()]
        config.pointingDevices = [VZUSBScreenCoordinatePointingDeviceConfiguration()]
        try config.validate()
        return config
    }
}

/// Reports each whole percent of install progress once.
final class Percent: @unchecked Sendable {
    private let lock = NSLock()
    private var last = -1
    func update(_ percent: Int) -> Int? {
        lock.lock()
        defer { lock.unlock() }
        guard percent != last else { return nil }
        last = percent
        return percent
    }
}

/// Create a bundle and install macOS from a local restore image into it.
@MainActor
func install(_ args: Arguments) async throws {
    let ipsw = try args.url("--ipsw")
    let dir = try args.url("--bundle")
    guard let gib = UInt64(args.flags["--disk-gib"] ?? "64"), gib >= 32, gib <= 4096 else {
        throw Failure("--disk-gib must be 32 to 4096")
    }
    let loaded = await withCheckedContinuation { (continuation: CheckedContinuation<Unchecked<Result<VZMacOSRestoreImage, Error>>, Never>) in
        VZMacOSRestoreImage.load(from: ipsw) { continuation.resume(returning: Unchecked(value: $0)) }
    }
    let image = try loaded.value.get()
    guard let requirements = image.mostFeaturefulSupportedConfiguration, requirements.hardwareModel.isSupported else {
        throw Failure("This Mac cannot run macOS \(image.buildVersion) from \(ipsw.path)")
    }
    let files = FileManager.default
    guard !files.fileExists(atPath: dir.path) else { throw Failure("\(dir.path) already exists") }
    try files.createDirectory(at: dir, withIntermediateDirectories: true)
    var installed = false
    defer { if !installed { try? files.removeItem(at: dir) } }
    let model = requirements.hardwareModel
    try model.dataRepresentation.write(to: dir.appendingPathComponent(BundleFile.model))
    try VZMacMachineIdentifier().dataRepresentation.write(to: dir.appendingPathComponent(BundleFile.identity))
    _ = try VZMacAuxiliaryStorage(creatingStorageAt: dir.appendingPathComponent(BundleFile.aux), hardwareModel: model, options: [])
    let disk = dir.appendingPathComponent(BundleFile.disk)
    guard files.createFile(atPath: disk.path, contents: nil) else { throw Failure("Cannot create \(disk.path)") }
    let handle = try FileHandle(forWritingTo: disk)
    try handle.truncate(atOffset: gib << 30)
    try handle.close()

    var flags = args.flags
    flags["--bundle"] = dir.path
    flags["--cpus"] = String(max(requirements.minimumSupportedCPUCount, 4))
    flags["--memory-mib"] = String(max(requirements.minimumSupportedMemorySize, 8 << 30) >> 20)
    var machineArgs = try Arguments([])
    machineArgs.flags = flags
    let vm = VZVirtualMachine(configuration: try Machine(machineArgs).configuration())
    let installer = VZMacOSInstaller(virtualMachine: vm, restoringFromImageAt: ipsw)
    let version = image.operatingSystemVersion
    emit(["event": "install", "build": image.buildVersion,
          "version": "\(version.majorVersion).\(version.minorVersion).\(version.patchVersion)"])
    let last = Percent()
    let observation = installer.progress.observe(\.fractionCompleted, options: [.new]) { progress, _ in
        if let percent = last.update(Int(progress.fractionCompleted * 100)) {
            emit(["event": "progress", "percent": percent])
        }
    }
    defer { observation.invalidate() }
    try await installer.install()
    installed = true
    emit(["event": "installed", "build": image.buildVersion])
}

func listener(_ path: String) throws -> Int32 {
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    address.sun_len = UInt8(MemoryLayout<sockaddr_un>.size)
    let bytes = Array(path.utf8) + [0]
    guard bytes.count <= MemoryLayout.size(ofValue: address.sun_path) else {
        throw Failure("Unix socket path too long")
    }
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
    let fd = socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else { throw Failure("socket failed") }
    let rc = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            bind(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
        }
    }
    guard rc == 0 else {
        close(fd)
        throw Failure("Cannot bind \(path)")
    }
    guard listen(fd, 16) == 0 else {
        close(fd)
        unlink(path)
        throw Failure("listen failed")
    }
    return fd
}

// Keep blocking socket operations off the VM's main queue.
func blocking<T: Sendable>(_ operation: @escaping @Sendable () -> T) async -> T {
    await withCheckedContinuation { continuation in
        DispatchQueue.global().async { continuation.resume(returning: operation()) }
    }
}

/// Copy bytes from one socket to another until EOF, then half-close the
/// destination so the peer sees the end of the stream.
func pump(_ from: Int32, _ to: Int32) {
    var buffer = [UInt8](repeating: 0, count: 1 << 16)
    copy: while true {
        let n = buffer.withUnsafeMutableBytes { read(from, $0.baseAddress, $0.count) }
        if n <= 0 { break }
        var offset = 0
        while offset < n {
            let written = buffer.withUnsafeBytes { write(to, $0.baseAddress! + offset, n - offset) }
            if written <= 0 { break copy }
            offset += written
        }
    }
    shutdown(to, SHUT_WR)
}

let screenshotSelector = NSSelectorFromString("_takeScreenshotWithCompletionHandler:")

func cgImage(_ object: AnyObject) throws -> CGImage {
    if let image = object as? NSImage, let cg = image.cgImage(forProposedRect: nil, context: nil, hints: nil) {
        return cg
    }
    if let image = object as? CIImage, let cg = CIContext().createCGImage(image, from: image.extent) {
        return cg
    }
    let type = CFGetTypeID(object)
    if type == CGImage.typeID { return object as! CGImage }
    if type == IOSurfaceGetTypeID() {
        let image = CIImage(ioSurface: object as! IOSurfaceRef)
        if let cg = CIContext().createCGImage(image, from: image.extent) { return cg }
    }
    throw Failure("Unexpected screenshot object \(String(describing: Swift.type(of: object)))")
}

/// Read the guest display through the framework's own screenshot call. It
/// is not public API, so callers treat a failure as "unsupported".
@MainActor
func screenshot(_ vm: VZVirtualMachine, to path: String) async throws -> (Int, Int) {
    guard let display = vm.graphicsDevices.first?.displays.first else { throw Failure("VM has no display") }
    guard display.responds(to: screenshotSelector) else { throw Failure("unsupported: no VZ screenshot call on this macOS") }
    let object = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Unchecked<AnyObject>, Error>) in
        let done: @convention(block) (AnyObject?, AnyObject?) -> Void = { first, second in
            if let error = first as? NSError ?? second as? NSError {
                continuation.resume(throwing: error)
            } else if let image = first ?? second {
                continuation.resume(returning: Unchecked(value: image))
            } else {
                continuation.resume(throwing: Failure("Screenshot returned nothing"))
            }
        }
        _ = display.perform(screenshotSelector, with: done)
    }
    let image = try cgImage(object.value)
    let url = URL(fileURLWithPath: path) as CFURL
    guard let destination = CGImageDestinationCreateWithURL(url, UTType.png.identifier as CFString, 1, nil) else {
        throw Failure("Cannot write \(path)")
    }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination) else { throw Failure("Cannot encode \(path)") }
    return (image.width, image.height)
}

struct Request: Decodable {
    let command: String
    let path: String?
}

@MainActor
final class Controller {
    let vm: VZVirtualMachine
    let guestPort: UInt32
    var busy = false
    var stopping = false
    init(_ machine: VZVirtualMachine, guestPort: UInt32) {
        vm = machine
        self.guestPort = guestPort
    }

    var macAddress = ""

    func execute(_ line: Data) async -> Data {
        var reply: [String: Any] = [:]
        do {
            let request = try JSONDecoder().decode(Request.self, from: line)
            let mutating = request.command != "status" && request.command != "screenshot"
            guard !busy || !mutating else { throw Failure("VM busy") }
            if mutating { busy = true }
            defer { if mutating { busy = false } }
            switch request.command {
            case "status": break
            case "pause": try await vm.pause()
            case "resume": try await vm.resume()
            case "save-state":
                guard let path = request.path, !path.isEmpty else { throw Failure("Missing state path") }
                if vm.state == .running { try await vm.pause() }
                guard vm.state == .paused else { throw Failure("VM must be paused") }
                try await vm.saveMachineStateTo(url: URL(fileURLWithPath: path))
            case "request-stop":
                try vm.requestStop()
            case "screenshot":
                guard let path = request.path, !path.isEmpty else { throw Failure("Missing screenshot path") }
                let (width, height) = try await screenshot(vm, to: path)
                reply["width"] = width
                reply["height"] = height
            case "stop":
                stopping = true
                do { try await vm.stop() } catch { stopping = false; throw error }
            default: throw Failure("Unknown command")
            }
            reply["ok"] = true
        } catch {
            reply["ok"] = false
            reply["error"] = error.localizedDescription
        }
        reply["state"] = state
        reply["mac"] = macAddress
        return json(reply)
    }

    var state: String {
        switch vm.state {
        case .running: return "running"
        case .paused: return "paused"
        case .stopped: return "stopped"
        case .error: return "error"
        default: return "transitioning"
        }
    }

    func serve(_ fd: Int32) async {
        let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
        var buffer = Data()
        while let chunk = await blocking({ try? file.read(upToCount: 4096) }), !chunk.isEmpty {
            buffer.append(chunk)
            while let end = buffer.firstIndex(of: 10) {
                let response = await execute(buffer.prefix(upTo: end))
                buffer.removeSubrange(...end)
                let sent = await blocking { (try? file.write(contentsOf: response)) != nil }
                if vm.state == .stopped { stopping = false; return }
                if !sent { return }
            }
            if buffer.count > 65536 { return }
        }
    }

    /// Connect a host client to the guest helper's vsock port.
    func forward(_ client: Int32) {
        guard vm.state == .running, let device = vm.socketDevices.first as? VZVirtioSocketDevice else {
            close(client)
            return
        }
        device.connect(toPort: guestPort) { result in
            guard case .success(let connection) = result else {
                close(client)
                return
            }
            let guest = connection.fileDescriptor
            let group = DispatchGroup()
            for (from, to) in [(client, guest), (guest, client)] {
                group.enter()
                DispatchQueue.global().async {
                    pump(from, to)
                    group.leave()
                }
            }
            group.notify(queue: .global()) {
                connection.close()
                close(client)
            }
        }
    }
}

func accepting(_ fd: Int32, _ handle: @escaping @MainActor (Int32) -> Void) -> DispatchSourceRead {
    let source = DispatchSource.makeReadSource(fileDescriptor: fd, queue: .main)
    source.setEventHandler {
        let client = accept(fd, nil, nil)
        if client >= 0 { MainActor.assumeIsolated { handle(client) } }
    }
    source.resume()
    return source
}

@MainActor
func startOptions(_ args: Arguments) throws -> VZMacOSVirtualMachineStartOptions {
    let options = VZMacOSVirtualMachineStartOptions()
    guard let user = args.flags["--provision-user"] else { return options }
    guard #available(macOS 27, *) else {
        throw Failure("Guest provisioning requires a macOS 27 host")
    }
    let password = try String(contentsOf: try args.url("--provision-password-file"), encoding: .utf8)
        .trimmingCharacters(in: .newlines)
    let provisioning = VZMacGuestProvisioningOptions()
    provisioning.username = user
    provisioning.fullName = args.flags["--provision-full-name"] ?? user
    provisioning.password = password
    provisioning.logsInAutomatically = try args.bool("--provision-autologin")
    provisioning.enablesRemoteLogin = try args.bool("--provision-ssh")
    try options.setGuestProvisioning(provisioning)
    return options
}

@MainActor
func run(_ args: Arguments) async throws {
    let path = try args.require("--control-sock")
    let machine = try Machine(args)
    // Keep two runners from starting the same instance concurrently.
    let identity = try FileHandle(forReadingFrom: machine.identity)
    defer { try? identity.close() }
    guard flock(identity.fileDescriptor, LOCK_EX | LOCK_NB) == 0 else {
        throw Failure("Machine identifier already in use")
    }
    guard let port = UInt32(args.flags["--guest-port"] ?? "7733"), port > 0 else { throw Failure("Invalid --guest-port") }
    let config = try machine.configuration()
    let controller = Controller(VZVirtualMachine(configuration: config), guestPort: port)
    controller.macAddress = (config.networkDevices.first?.macAddress.string) ?? ""
    let options = try startOptions(args)
    let fd = try listener(path)
    defer { close(fd); unlink(path) }
    var guestFD: Int32 = -1
    if let guest = args.flags["--guest-sock"] {
        guestFD = try listener(guest)
    }
    defer {
        if guestFD >= 0, let guest = args.flags["--guest-sock"] { close(guestFD); unlink(guest) }
    }
    if let path = args.flags["--restore-state"] {
        try await controller.vm.restoreMachineStateFrom(url: URL(fileURLWithPath: path))
        try await controller.vm.resume()
    } else {
        try await controller.vm.start(options: options)
    }
    emit(["event": "running", "mac": controller.macAddress])
    let control = accepting(fd) { client in Task { await controller.serve(client) } }
    defer { control.cancel() }
    let guest = guestFD >= 0 ? accepting(guestFD) { controller.forward($0) } : nil
    defer { guest?.cancel() }
    while controller.stopping || (controller.vm.state != .stopped && controller.vm.state != .error) {
        try await Task.sleep(for: .milliseconds(200))
    }
    if controller.vm.state == .error { throw Failure("Guest VM failed") }
}

umask(0o077)
signal(SIGPIPE, SIG_IGN)
do {
    let args = try Arguments(CommandLine.arguments.dropFirst(2))
    switch CommandLine.arguments.dropFirst().first {
    case "version":
        // clivmd and clivm doctor compare the protocol with their own.
        var entitled = false
        if let task = SecTaskCreateFromSelf(nil),
           let value = SecTaskCopyValueForEntitlement(task, "com.apple.security.virtualization" as CFString, nil) {
            entitled = (value as? Bool) ?? false
        }
        print(String(decoding: json(["version": "0.3.0", "protocol": 2, "virtualization_entitlement": entitled]), as: UTF8.self), terminator: "")
    case "inspect-host": await inspectHost()
    case "init-aux": try initAux(args)
    case "machine-id": try newMachineID(args)
    case "install": try await install(args)
    case "run": try await run(args)
    default: throw Failure("Expected version, inspect-host, init-aux, machine-id, install or run")
    }
} catch {
    FileHandle.standardError.write(json(["error": error.localizedDescription]))
    exit(1)
}
