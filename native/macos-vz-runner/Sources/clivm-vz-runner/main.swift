import Foundation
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
}

func json(_ value: [String: Any]) -> Data {
    var data = (try? JSONSerialization.data(withJSONObject: value, options: .sortedKeys)) ?? Data("{}".utf8)
    data.append(10)
    return data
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
        "fetch_latest_supported": false
    ]
    if supported {
        // This queries Apple's catalog only. Never download the restore payload.
        let result: Result<(String, String?), Error> = await withCheckedContinuation { continuation in
            VZMacOSRestoreImage.fetchLatestSupported { result in
                continuation.resume(returning: result.map { image in
                    let model = image.mostFeaturefulSupportedConfiguration?.hardwareModel
                    return (image.buildVersion, model?.dataRepresentation.base64EncodedString())
                })
            }
        }
        switch result {
        case .success(let (build, model)):
            report["fetch_latest_supported"] = true
            report["latest_build"] = build
            report["hardware_model_base64"] = model
        case .failure(let error):
            report["catalog_error"] = error.localizedDescription
        }
    }
    FileHandle.standardOutput.write(json(report))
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

@MainActor
func machine(_ args: Arguments) throws -> VZVirtualMachine {
    let hardware = try Data(contentsOf: args.url("--hw-model"))
    let identity = try Data(contentsOf: args.url("--machine-id"))
    guard let model = VZMacHardwareModel(dataRepresentation: hardware), model.isSupported,
          let identifier = VZMacMachineIdentifier(dataRepresentation: identity),
          let cpus = Int(try args.require("--cpus")), cpus > 0,
          let mib = UInt64(try args.require("--memory-mib")), mib > 0, mib <= UInt64.max >> 20
    else { throw Failure("Invalid hardware model, machine ID, CPU count or memory size") }
    let platform = VZMacPlatformConfiguration()
    platform.hardwareModel = model
    platform.machineIdentifier = identifier
    platform.auxiliaryStorage = VZMacAuxiliaryStorage(url: try args.url("--aux"))
    let config = VZVirtualMachineConfiguration()
    config.platform = platform
    config.cpuCount = cpus
    config.memorySize = mib << 20
    config.bootLoader = VZMacOSBootLoader()
    let disk = try VZDiskImageStorageDeviceAttachment(url: args.url("--disk"), readOnly: false)
    config.storageDevices = [VZVirtioBlockDeviceConfiguration(attachment: disk)]
    let net = VZVirtioNetworkDeviceConfiguration()
    net.attachment = VZNATNetworkDeviceAttachment()
    config.networkDevices = [net]
    let graphics = VZMacGraphicsDeviceConfiguration()
    graphics.displays = [VZMacGraphicsDisplayConfiguration(widthInPixels: 1920, heightInPixels: 1200, pixelsPerInch: 144)]
    config.graphicsDevices = [graphics]
    config.socketDevices = [VZVirtioSocketDeviceConfiguration()]
    config.keyboards = [VZUSBKeyboardConfiguration()]
    config.pointingDevices = [VZUSBScreenCoordinatePointingDeviceConfiguration()]
    try config.validate()
    return VZVirtualMachine(configuration: config)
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
    guard listen(fd, 8) == 0 else {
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

struct Request: Decodable {
    let command: String
    let path: String?
}

@MainActor
final class Controller {
    let vm: VZVirtualMachine
    var busy = false
    var stopping = false
    init(_ machine: VZVirtualMachine) { vm = machine }

    func execute(_ line: Data) async -> Data {
        do {
            let request = try JSONDecoder().decode(Request.self, from: line)
            guard !busy || request.command == "status" else { throw Failure("VM busy") }
            let mutating = request.command != "status"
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
            case "stop":
                stopping = true
                do { try await vm.stop() } catch { stopping = false; throw error }
            default: throw Failure("Unknown command")
            }
            return json(["ok": true, "state": state])
        } catch {
            return json(["ok": false, "state": state, "error": error.localizedDescription])
        }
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
}

@MainActor
func run(_ args: Arguments) async throws {
    let path = try args.require("--control-sock")
    // Keep two runners from starting the same instance concurrently.
    let identity = try FileHandle(forReadingFrom: args.url("--machine-id"))
    defer { try? identity.close() }
    guard flock(identity.fileDescriptor, LOCK_EX | LOCK_NB) == 0 else {
        throw Failure("Machine identifier already in use")
    }
    let controller = try Controller(machine(args))
    let fd = try listener(path)
    defer { close(fd); unlink(path) }
    if let path = args.flags["--restore-state"] {
        try await controller.vm.restoreMachineStateFrom(url: URL(fileURLWithPath: path))
        try await controller.vm.resume()
    } else {
        try await controller.vm.start()
    }
    let source = DispatchSource.makeReadSource(fileDescriptor: fd, queue: .main)
    source.setEventHandler {
        let client = accept(fd, nil, nil)
        if client >= 0 { Task { @MainActor in await controller.serve(client) } }
    }
    source.resume()
    defer { source.cancel() }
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
    case "inspect-host": await inspectHost()
    case "init-aux": try initAux(args)
    case "run": try await run(args)
    default: throw Failure("Expected inspect-host, init-aux or run")
    }
} catch {
    FileHandle.standardError.write(json(["error": error.localizedDescription]))
    exit(1)
}
