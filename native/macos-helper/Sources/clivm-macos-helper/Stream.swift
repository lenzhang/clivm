import AppKit
import CoreMedia
import CoreVideo
import Foundation
import ScreenCaptureKit

/// A PNG of the main display and how it was made.
struct ScreenFrame {
    var data: Data
    var format = "png"
    var width: Int
    var height: Int
    var scale: Double
    var captured: Date
    /// Milliseconds the request waited for a frame newer than itself.
    var waitMS = 0.0
    /// Milliseconds spent turning the pixels into data.
    var encodeMS = 0.0
    var source = "stream"
}

/// ScreenStream keeps a ScreenCaptureKit stream of the main display while
/// the host asks for frames, so a frame costs no capture setup. The stream
/// sends a frame only when the screen changes, and while the host polls, a
/// new frame is encoded as it arrives, so a request finds it ready.
final class ScreenStream: NSObject, SCStreamOutput, SCStreamDelegate {
    static let shared = ScreenStream()

    /// Stop the stream after this long without requests.
    static let idleStop: TimeInterval = 30
    /// Encode frames as they arrive while requests come this often.
    static let polling: TimeInterval = 0.5
    /// After input, a frame waits this long at most for the screen to
    /// answer it. The stream delivers a change within about 30 ms.
    static let inputWait: TimeInterval = 0.1
    /// Input older than this has already reached the stream.
    static let inputSettled: UInt64 = 150_000_000
    /// The display may show a frame composed before the input after it: one
    /// in 20 frames shown 5 ms after the input, and one in 100 shown 17 ms
    /// after it, missed the input. Allow two refreshes at 60 Hz.
    static let inputShown: UInt64 = 33_000_000

    private let state = NSCondition()
    private let control = NSLock()
    private let queue = DispatchQueue(label: "clivm.screen-stream", qos: .userInteractive)
    private let encoder = DispatchQueue(label: "clivm.screen-encode", qos: .userInteractive)
    private var stream: SCStream?
    private var filter: SCContentFilter?
    private var config: SCStreamConfiguration?
    /// Complete frames from the current stream. It sends one only when the
    /// screen changes, so on a still screen it may send none for minutes.
    /// Until it does, a request takes a screenshot instead.
    private var streamed = 0
    private var scale = 1.0
    private var profile: Data?
    private var latest: CVPixelBuffer?
    private var latestAt = Date.distantPast
    private var latestSource = "stream"
    /// Counts complete frames across streams, so it orders them all.
    private var sequence = 0
    /// Uptime when the display showed the newest frame.
    private var shown: UInt64 = 0
    private var callbacks = 0
    private var encoded: (sequence: Int, frame: ScreenFrame)?
    private var failed: (sequence: Int, error: Error)?
    private var encoding = false
    private var lastUse = Date()
    /// Uptime when the helper last changed the screen on the host's behalf.
    private var lastInput: UInt64 = 0
    private var reaper: DispatchSourceTimer?
    /// Invalidates a start attempt that timed out or was stopped while
    /// ScreenCaptureKit was still preparing its stream.
    private var startSeq = 0

    /// Record that the screen may change: input, a launch, a canary.
    func noteInput() {
        state.lock()
        lastInput = DispatchTime.now().uptimeNanoseconds
        state.unlock()
    }

    /// Diagnostics for GET /frame.
    var callbackCount: Int {
        state.lock()
        defer { state.unlock() }
        return callbacks
    }

    /// The newest frame as PNG. Right after input it waits briefly for a
    /// frame the display showed after the input. fresh instead waits that
    /// long for one shown after the request.
    func frame(fresh: TimeInterval? = nil) throws -> ScreenFrame {
        guard CGPreflightScreenCaptureAccess() else {
            throw HTTPError(503, "Screen Recording permission is missing for \(executablePath)")
        }
        let requested = DispatchTime.now().uptimeNanoseconds
        try ensureRunning()
        state.lock()
        lastUse = Date()
        // A frame delivered after the input may have been composed before
        // it, so compare the time the display showed it.
        let recentInput = lastInput > 0 && requested &- lastInput < Self.inputSettled
        let since = fresh == nil ? (recentInput ? lastInput + Self.inputShown : nil) : requested
        let wait = fresh ?? Self.inputWait
        let silent = streamed == 0
        state.unlock()
        if silent { try screenshot(after: since) }
        state.lock()
        defer { state.unlock() }
        var deadline = Date().addingTimeInterval(wait)
        while !silent, let since, wait > 0, shown <= since, stream != nil, state.wait(until: deadline) {}
        let waitMS = Double(DispatchTime.now().uptimeNanoseconds - requested) / 1e6
        guard stream != nil, latest != nil else { throw HTTPError(503, "the screen stream stopped") }

        let number = sequence
        encodeLatest()
        deadline = Date().addingTimeInterval(5)
        while (encoded?.sequence ?? -1) < number, (failed?.sequence ?? -1) < number, stream != nil,
              state.wait(until: deadline) {}
        if let encoded, encoded.sequence >= number {
            var frame = encoded.frame
            frame.waitMS = waitMS
            return frame
        }
        if let failed, failed.sequence >= number { throw failed.error }
        throw HTTPError(503, stream == nil ? "the screen stream stopped" : "the frame was not encoded within 5 s")
    }

    /// Take the newest frame with a screenshot of the stream's
    /// configuration, shown after since, while the stream has sent none.
    private func screenshot(after since: UInt64?) throws {
        state.lock()
        let stream = self.stream, filter = self.filter, config = self.config
        state.unlock()
        guard let stream, let filter, let config else { throw HTTPError(503, "the screen stream stopped") }
        if let since {
            let now = DispatchTime.now().uptimeNanoseconds
            if since > now { Thread.sleep(forTimeInterval: Double(since - now) / 1e9) }
        }
        let sample = try wait(10) {
            try await SCScreenshotManager.captureSampleBuffer(contentFilter: filter, configuration: config)
        }
        guard let buffer = sample.imageBuffer else { throw HTTPError(500, "the screenshot has no pixels") }
        let taken = DispatchTime.now().uptimeNanoseconds
        state.lock()
        defer { state.unlock() }
        guard self.stream === stream, streamed == 0 else { return }
        if profile == nil { profile = iccProfile(buffer) ?? displayProfile() }
        latest = buffer
        latestAt = Date()
        latestSource = "screenshot"
        shown = taken
        sequence += 1
        state.broadcast()
    }

    /// Start encoding the newest frame unless it is encoded or being
    /// encoded. Hold state.
    private func encodeLatest() {
        guard !encoding, latest != nil, (encoded?.sequence ?? -1) < sequence else { return }
        encoding = true
        encoder.async { self.encodeLoop() }
    }

    /// Encode the newest frame until the encoded frame is the newest.
    private func encodeLoop() {
        state.lock()
        defer {
            encoding = false
            state.unlock()
        }
        while let buffer = latest, stream != nil, (encoded?.sequence ?? -1) < sequence {
            let number = sequence, captured = latestAt, source = latestSource, scale = self.scale, profile = self.profile
            state.unlock()
            let began = DispatchTime.now().uptimeNanoseconds
            let result = Result { try fastPNG(buffer, profile: profile) }
            let encodeMS = Double(DispatchTime.now().uptimeNanoseconds - began) / 1e6
            state.lock()
            defer { state.broadcast() }
            switch result {
            case .success(let data):
                encoded = (number, ScreenFrame(data: data, width: CVPixelBufferGetWidth(buffer),
                                               height: CVPixelBufferGetHeight(buffer), scale: scale,
                                               captured: captured, encodeMS: encodeMS, source: source))
            case .failure(let error):
                failed = (number, error)
                return
            }
        }
    }

    private func ensureRunning() throws {
        control.lock()
        defer { control.unlock() }
        state.lock()
        let running = stream != nil
        state.unlock()
        if running {
            startReaper()
            return
        }
        stopLocked()
        state.lock()
        startSeq += 1
        let seq = startSeq
        state.unlock()

        // Always arm the idle reaper, including when a start times out after
        // ScreenCaptureKit already adopted a stream.
        defer { startReaper() }
        let scale = onMain { NSScreen.main?.backingScaleFactor ?? 1 }
        let stream: SCStream = try wait(10) {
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
            config.pixelFormat = kCVPixelFormatType_32BGRA
            config.minimumFrameInterval = CMTime(value: 1, timescale: 60)
            config.queueDepth = 4
            let stream = SCStream(filter: filter, configuration: config, delegate: self)
            try stream.addStreamOutput(self, type: .screen, sampleHandlerQueue: self.queue)
            // Frames may arrive before startCapture returns. The callback
            // keeps only the current stream's, so make it current first.
            guard self.adopt(stream, filter: filter, config: config, scale: scale, seq: seq) else {
                try? stream.removeStreamOutput(self, type: .screen)
                throw HTTPError(504, "screen stream start was abandoned")
            }
            do {
                try await stream.startCapture()
            } catch {
                self.forget(stream)
                if error is CancellationError { throw HTTPError(504, "screen stream start was abandoned") }
                throw error
            }
            if !self.isCurrent(seq, stream) {
                try? stream.removeStreamOutput(self, type: .screen)
                _ = try? await stream.stopCapture()
                self.forget(stream)
                throw HTTPError(504, "screen stream start was abandoned")
            }
            return stream
        }
        // The stream usually sends a frame as it starts. If the screen is
        // still, requests take screenshots until it sends one.
        state.lock()
        let deadline = Date().addingTimeInterval(0.5)
        while streamed == 0, self.stream === stream, state.wait(until: deadline) {}
        let started = streamed > 0
        state.unlock()
        log("screen stream started at \(scale)x" + (started ? "" : ", without a frame yet"))
    }

    private func isCurrent(_ seq: Int, _ stream: SCStream) -> Bool {
        state.lock()
        defer { state.unlock() }
        return seq == startSeq && self.stream === stream
    }

    @discardableResult
    private func adopt(_ stream: SCStream, filter: SCContentFilter, config: SCStreamConfiguration, scale: Double, seq: Int) -> Bool {
        state.lock()
        defer { state.unlock() }
        guard seq == startSeq else { return false }
        self.stream = stream
        self.filter = filter
        self.config = config
        self.scale = scale
        streamed = 0
        return true
    }

    private func forget(_ stream: SCStream) {
        state.lock()
        defer { state.unlock() }
        if self.stream === stream { self.stream = nil }
        state.broadcast()
    }

    /// Stop the stream. Hold control.
    private func stopLocked() {
        state.lock()
        let old = stream
        stream = nil
        startSeq += 1
        latest = nil
        encoded = nil
        state.broadcast()
        state.unlock()
        guard let old else { return }
        try? old.removeStreamOutput(self, type: .screen)
        _ = try? wait(5) { try await old.stopCapture() }
    }

    private func startReaper() {
        guard reaper == nil else { return }
        let timer = DispatchSource.makeTimerSource(queue: DispatchQueue.global(qos: .utility))
        timer.schedule(deadline: .now() + 10, repeating: 10)
        timer.setEventHandler { [weak self] in
            guard let self else { return }
            self.state.lock()
            let idle = self.stream != nil && Date().timeIntervalSince(self.lastUse) > Self.idleStop
            self.state.unlock()
            if idle, self.control.try() {
                self.stopLocked()
                self.control.unlock()
                log("screen stream stopped after \(Int(Self.idleStop)) s without requests")
            }
        }
        reaper = timer
        timer.resume()
    }

    func stream(_ stream: SCStream, didOutputSampleBuffer sampleBuffer: CMSampleBuffer, of type: SCStreamOutputType) {
        guard type == .screen, sampleBuffer.isValid,
              let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: false)
                as? [[SCStreamFrameInfo: Any]],
              let raw = attachments.first?[.status] as? Int,
              let status = SCFrameStatus(rawValue: raw) else { return }
        state.lock()
        defer { state.unlock() }
        guard self.stream === stream else { return }
        callbacks += 1
        // Idle callbacks repeat the last frame and say nothing of input.
        guard status == .complete, let buffer = CMSampleBufferGetImageBuffer(sampleBuffer) else { return }
        if profile == nil { profile = iccProfile(buffer) ?? displayProfile() }
        streamed += 1
        let now = DispatchTime.now().uptimeNanoseconds
        shown = displayTime(attachments.first) ?? now
        latest = buffer
        latestAt = Date().addingTimeInterval(-Double(now &- min(shown, now)) / 1e9)
        latestSource = "stream"
        sequence += 1
        if Date().timeIntervalSince(lastUse) < Self.polling { encodeLatest() }
        state.broadcast()
    }

    /// The uptime in nanoseconds when the display showed a frame.
    private func displayTime(_ info: [SCStreamFrameInfo: Any]?) -> UInt64? {
        guard let ticks = info?[.displayTime] as? UInt64, ticks > 0 else { return nil }
        return ticks * UInt64(Self.timebase.numer) / UInt64(Self.timebase.denom)
    }

    private static let timebase: mach_timebase_info_data_t = {
        var info = mach_timebase_info_data_t()
        mach_timebase_info(&info)
        return info
    }()

    /// The main display's profile, which a screenshot embeds, for frames
    /// that carry none.
    private func displayProfile() -> Data? {
        CGDisplayCopyColorSpace(CGMainDisplayID()).copyICCData() as Data?
    }

    func stream(_ stream: SCStream, didStopWithError error: Error) {
        log("screen stream stopped: \(error.localizedDescription)")
        state.lock()
        if self.stream === stream {
            self.stream = nil
            latest = nil
            encoded = nil
        }
        state.broadcast()
        state.unlock()
    }
}

extension ISO8601DateFormatter {
    /// RFC 3339 with milliseconds, as Go's time.Time reads it.
    static let withFractions: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter
    }()
}
