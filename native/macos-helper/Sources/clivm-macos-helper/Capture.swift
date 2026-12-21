import AppKit
import Foundation
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers

/// Run async work from a server thread and wait for it.
func wait<T>(_ timeout: TimeInterval = 10, _ work: @escaping () async throws -> T) throws -> T {
    let done = DispatchSemaphore(value: 0)
    var result: Result<T, Error> = .failure(HTTPError(504, "timed out"))
    let task = Task {
        do { result = .success(try await work()) } catch { result = .failure(error) }
        done.signal()
    }
    guard done.wait(timeout: .now() + timeout) == .success else {
        task.cancel()
        throw HTTPError(504, "timed out after \(Int(timeout)) s")
    }
    return try result.get()
}

func onMain<T>(_ work: () throws -> T) rethrows -> T {
    if Thread.isMainThread { return try work() }
    return try DispatchQueue.main.sync(execute: work)
}

func png(_ image: CGImage) throws -> Data {
    let data = NSMutableData()
    guard let destination = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil) else {
        throw HTTPError(500, "cannot create a PNG encoder")
    }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination) else { throw HTTPError(500, "cannot encode PNG") }
    return data as Data
}

/// Capture the main display, in pixels, with ScreenCaptureKit.
func captureScreen() throws -> (CGImage, Double) {
    guard CGPreflightScreenCaptureAccess() else {
        throw HTTPError(503, "Screen Recording permission is missing for \(executablePath)")
    }
    let scale = onMain { NSScreen.main?.backingScaleFactor ?? 1 }
    let image = try wait {
        let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
        let id = CGMainDisplayID()
        guard let display = content.displays.first(where: { $0.displayID == id }) ?? content.displays.first else {
            throw HTTPError(503, "no display to capture")
        }
        let filter = SCContentFilter(display: display, excludingWindows: [])
        let config = SCStreamConfiguration()
        config.width = Int(Double(display.width) * scale)
        config.height = Int(Double(display.height) * scale)
        config.showsCursor = true
        return try await SCScreenshotManager.captureImage(contentFilter: filter, configuration: config)
    }
    return (image, scale)
}

/// A small window of one exact color, drawn above everything else, that
/// proves frames reach the display.
final class Canary {
    static let shared = Canary()
    private var window: NSWindow?

    /// Show the color and return the window's frame in global top-left
    /// points, with the display's backing scale.
    func show(red: Double, green: Double, blue: Double) -> [String: Any] {
        onMain {
            let screen = NSScreen.main ?? NSScreen.screens[0]
            let size = 64.0
            let frame = NSRect(x: screen.frame.minX + 16, y: screen.frame.midY - size / 2, width: size, height: size)
            let window = self.window ?? {
                let w = NSWindow(contentRect: frame, styleMask: .borderless, backing: .buffered, defer: false)
                w.level = .screenSaver
                w.ignoresMouseEvents = true
                w.isOpaque = true
                w.hasShadow = false
                w.collectionBehavior = [.canJoinAllSpaces, .stationary, .ignoresCycle, .fullScreenAuxiliary]
                w.isReleasedWhenClosed = false
                return w
            }()
            self.window = window
            window.setFrame(frame, display: false)
            window.backgroundColor = NSColor(deviceRed: red, green: green, blue: blue, alpha: 1)
            window.orderFrontRegardless()
            window.display()
            let top = (NSScreen.screens.first?.frame.maxY ?? screen.frame.maxY) - frame.maxY
            // Doubles, not CGFloats: a CGFloat in Any does not cast to Double.
            return ["x": Double(frame.minX), "y": Double(top), "w": Double(frame.width), "h": Double(frame.height),
                    "scale": Double(screen.backingScaleFactor)]
        }
    }

    func hide() {
        onMain { self.window?.orderOut(nil) }
    }
}

/// Check the canary in the guest's own capture: both colors must appear in
/// turn at the canary's place.
func guestCanary() throws -> Bool {
    defer { Canary.shared.hide() }
    for (r, g, b) in [(1.0, 0.0, 1.0), (0.0, 1.0, 1.0)] {
        let rect = Canary.shared.show(red: r, green: g, blue: b)
        var matched = false
        for _ in 0..<10 {
            usleep(100_000)
            let (image, scale) = try captureScreen()
            let x = Int(((rect["x"] as? Double ?? 0) + (rect["w"] as? Double ?? 0) / 2) * scale)
            let y = Int(((rect["y"] as? Double ?? 0) + (rect["h"] as? Double ?? 0) / 2) * scale)
            if let pixel = sample(image, x: x, y: y),
               abs(pixel.0 - r * 255) < 48, abs(pixel.1 - g * 255) < 48, abs(pixel.2 - b * 255) < 48 {
                matched = true
                break
            }
        }
        if !matched { return false }
    }
    return true
}

func sample(_ image: CGImage, x: Int, y: Int) -> (Double, Double, Double)? {
    guard x >= 0, y >= 0, x < image.width, y < image.height,
          let cropped = image.cropping(to: CGRect(x: x, y: y, width: 1, height: 1)) else { return nil }
    var pixel = [UInt8](repeating: 0, count: 4)
    guard let context = CGContext(data: &pixel, width: 1, height: 1, bitsPerComponent: 8, bytesPerRow: 4,
                                  space: CGColorSpaceCreateDeviceRGB(),
                                  bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue) else { return nil }
    context.draw(cropped, in: CGRect(x: 0, y: 0, width: 1, height: 1))
    return (Double(pixel[0]), Double(pixel[1]), Double(pixel[2]))
}
