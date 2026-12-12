import AppKit

@MainActor
protocol FrameSource: AnyObject, Sendable {
    func png() throws -> Data
}

@MainActor
final class Recorder {
    let directory: URL
    private var timer: Timer?
    private(set) var count = 0
    private var failure: Error?

    init(directory: URL) { self.directory = directory }

    private func capture(_ lab: FrameSource) throws {
        let path = directory.appendingPathComponent(String(format: "frame_%05d.png", count + 1))
        try lab.png().write(to: path, options: .withoutOverwriting)
        count += 1
    }

    func start(_ lab: FrameSource) throws {
        if timer != nil { return }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        failure = nil
        // Resume an existing sequence without replacing a previous run.
        for file in try FileManager.default.contentsOfDirectory(atPath: directory.path)
        where file.hasPrefix("frame_") && file.hasSuffix(".png") {
            if let index = Int(file.dropFirst(6).dropLast(4)), index < Int.max {
                count = max(count, index)
            }
        }
        try capture(lab)
        timer = Timer.scheduledTimer(withTimeInterval: 1 / 15, repeats: true) {
            [weak self, weak lab] _ in
            MainActor.assumeIsolated {
                guard let self, let lab else { return }
                do { try self.capture(lab) } catch {
                    self.failure = error
                    self.timer?.invalidate()
                    self.timer = nil
                }
            }
        }
    }

    func stop() throws {
        timer?.invalidate()
        timer = nil
        if let failure { throw failure }
    }
}

@MainActor
func requireHeadlessApp() {
    NSApplication.shared.setActivationPolicy(.prohibited)
    guard NSApplication.shared.activationPolicy() == .prohibited else {
        NSLog("Headless activation policy unavailable")
        exit(1)
    }
}

@MainActor
func renderPNG(_ content: NSView) throws -> Data {
    content.layoutSubtreeIfNeeded()
    guard
        let bitmap = NSBitmapImageRep(
            bitmapDataPlanes: nil, pixelsWide: Int(content.bounds.width),
            pixelsHigh: Int(content.bounds.height),
            bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
            colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)
    else { throw BridgeError.unavailable }
    bitmap.size = content.bounds.size
    content.cacheDisplay(in: content.bounds, to: bitmap)
    guard let png = bitmap.representation(using: .png, properties: [:]) else {
        throw BridgeError.unavailable
    }
    return png
}
