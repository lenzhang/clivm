// Compresses guest pictures on the media engine of the Mac for one viewer.
//
// The daemon writes a request to stdin and reads the reply from stdout, one at
// a time. All numbers are little endian.
//
//   request: codec u8 (1 H.264, 2 JPEG), key u8, quality u16 (JPEG, 1-100),
//            width u32, height u32, bitrate u32 (H.264), width*height*4 bytes RGBA
//   reply:   status u8 (0 ok, 1 failed), key u8, reserved u16, length u32, data
//
// H.264 is an Annex B access unit with parameter sets before each key picture.
// It is empty if the encoder left the picture out to keep to the bit rate.
// A failed request gets a message as its data; the process stays usable.
import Accelerate
import CoreMedia
import CoreVideo
import Foundation
import VideoToolbox

struct Failure: Error { let message: String }

func check(_ status: OSStatus, _ what: String) throws {
    if status != noErr { throw Failure(message: "\(what): \(status)") }
}

func readFully(_ p: UnsafeMutableRawPointer, _ count: Int) -> Bool {
    var done = 0
    while done < count {
        let n = read(0, p + done, count - done)
        if n < 0 && errno == EINTR { continue }
        if n <= 0 { return false }
        done += n
    }
    return true
}

func writeFully(_ data: Data) -> Bool {
    data.withUnsafeBytes { p in
        var done = 0
        while done < p.count {
            let n = write(1, p.baseAddress! + done, p.count - done)
            if n < 0 && errno == EINTR { continue }
            if n <= 0 { return false }
            done += n
        }
        return true
    }
}

final class Encoder {
    let codec: CMVideoCodecType
    let width: Int, height: Int
    private var session: VTCompressionSession!
    private var bitrate = 0, quality = 0

    init(codec: CMVideoCodecType, width: Int, height: Int) throws {
        (self.codec, self.width, self.height) = (codec, width, height)
        // The software encoders are no faster than the daemon's own.
        var spec: [CFString: Any] = [kVTVideoEncoderSpecification_RequireHardwareAcceleratedVideoEncoder: true]
        if codec == kCMVideoCodecType_H264 {
            // One picture in, one picture out, and quick bit rate changes.
            spec[kVTVideoEncoderSpecification_EnableLowLatencyRateControl] = true
        }
        let source: [CFString: Any] = [
            kCVPixelBufferPixelFormatTypeKey: kCVPixelFormatType_32BGRA,
            kCVPixelBufferIOSurfacePropertiesKey: [:] as [CFString: Any],
        ]
        try check(VTCompressionSessionCreate(
            allocator: nil, width: Int32(width), height: Int32(height), codecType: codec,
            encoderSpecification: spec as CFDictionary, imageBufferAttributes: source as CFDictionary,
            compressedDataAllocator: nil, outputCallback: nil, refcon: nil, compressionSessionOut: &session), "create session")
        try set(kVTCompressionPropertyKey_RealTime, kCFBooleanTrue)
        if codec == kCMVideoCodecType_H264 {
            try set(kVTCompressionPropertyKey_ProfileLevel, kVTProfileLevel_H264_High_AutoLevel)
            try set(kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse)
            try set(kVTCompressionPropertyKey_ExpectedFrameRate, 30 as CFNumber)
            // The connection loses nothing, so only a new decoder needs a key picture.
            try set(kVTCompressionPropertyKey_MaxKeyFrameInterval, 1_000_000 as CFNumber)
            try set(kVTCompressionPropertyKey_ColorPrimaries, kCMFormatDescriptionColorPrimaries_ITU_R_709_2)
            try set(kVTCompressionPropertyKey_TransferFunction, kCMFormatDescriptionTransferFunction_ITU_R_709_2)
            try set(kVTCompressionPropertyKey_YCbCrMatrix, kCMFormatDescriptionYCbCrMatrix_ITU_R_709_2)
        }
        try check(VTCompressionSessionPrepareToEncodeFrames(session), "prepare")
    }

    deinit { if let session { VTCompressionSessionInvalidate(session) } }

    private func set(_ key: CFString, _ value: CFTypeRef) throws {
        try check(VTSessionSetProperty(session, key: key, value: value), key as String)
    }

    func buffer() throws -> CVPixelBuffer {
        var out: CVPixelBuffer?
        guard let pool = VTCompressionSessionGetPixelBufferPool(session) else { throw Failure(message: "no buffer pool") }
        try check(CVPixelBufferPoolCreatePixelBuffer(nil, pool, &out), "buffer")
        if codec == kCMVideoCodecType_JPEG {
            // JPEG decoders assume BT.601. The JPEG encoder takes the matrix
            // from the picture and ignores the session property.
            CVBufferSetAttachment(out!, kCVImageBufferYCbCrMatrixKey, kCVImageBufferYCbCrMatrix_ITU_R_601_4, .shouldPropagate)
        }
        return out!
    }

    // fill reads one picture from stdin. false means the daemon is gone.
    func fill(_ pixels: CVPixelBuffer) -> Bool {
        CVPixelBufferLockBaseAddress(pixels, [])
        defer { CVPixelBufferUnlockBaseAddress(pixels, []) }
        let base = CVPixelBufferGetBaseAddress(pixels)!, stride = CVPixelBufferGetBytesPerRow(pixels)
        if stride == width * 4 {
            if !readFully(base, stride * height) { return false }
        } else {
            for y in 0..<height where !readFully(base + y * stride, width * 4) { return false }
        }
        var image = vImage_Buffer(data: base, height: vImagePixelCount(height), width: vImagePixelCount(width), rowBytes: stride)
        vImagePermuteChannels_ARGB8888(&image, &image, [2, 1, 0, 3], vImage_Flags(kvImageNoFlags))
        return true
    }

    func encode(_ pixels: CVPixelBuffer, key: Bool, quality: Int, bitrate: Int) throws -> (Data, Bool) {
        if codec == kCMVideoCodecType_H264, bitrate != self.bitrate {
            try set(kVTCompressionPropertyKey_AverageBitRate, bitrate as CFNumber)
            self.bitrate = bitrate
        }
        if codec == kCMVideoCodecType_JPEG, quality != self.quality {
            try set(kVTCompressionPropertyKey_Quality, Double(quality) / 100 as CFNumber)
            self.quality = quality
        }
        let options = key ? [kVTEncodeFrameOptionKey_ForceKeyFrame: true] as CFDictionary : nil
        var result: CMSampleBuffer?, status = noErr
        let done = DispatchSemaphore(value: 0)
        try check(VTCompressionSessionEncodeFrame(
            session, imageBuffer: pixels, presentationTimeStamp: CMClockGetTime(CMClockGetHostTimeClock()),
            duration: .invalid, frameProperties: options, infoFlagsOut: nil) { code, _, sample in
                (status, result) = (code, sample)
                done.signal()
            }, "encode")
        done.wait()
        try check(status, "encode")
        guard let result, let block = CMSampleBufferGetDataBuffer(result) else { return (Data(), false) }
        var data = Data(count: CMBlockBufferGetDataLength(block))
        try data.withUnsafeMutableBytes {
            try check(CMBlockBufferCopyDataBytes(block, atOffset: 0, dataLength: $0.count, destination: $0.baseAddress!), "copy")
        }
        if codec != kCMVideoCodecType_H264 { return (data, true) }
        let notes = CMSampleBufferGetSampleAttachmentsArray(result, createIfNecessary: false) as? [[CFString: Any]]
        let isKey = notes?.first?[kCMSampleAttachmentKey_NotSync] as? Bool != true
        return (try annexB(data, isKey ? CMSampleBufferGetFormatDescription(result) : nil), isKey)
    }

    // annexB replaces the length before each unit with a start code.
    private func annexB(_ data: Data, _ format: CMFormatDescription?) throws -> Data {
        let start: [UInt8] = [0, 0, 0, 1]
        var out = Data()
        if let format {
            var count = 0
            try check(CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                format, parameterSetIndex: 0, parameterSetPointerOut: nil, parameterSetSizeOut: nil,
                parameterSetCountOut: &count, nalUnitHeaderLengthOut: nil), "parameter sets")
            for i in 0..<count {
                var p: UnsafePointer<UInt8>?, size = 0
                try check(CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                    format, parameterSetIndex: i, parameterSetPointerOut: &p, parameterSetSizeOut: &size,
                    parameterSetCountOut: nil, nalUnitHeaderLengthOut: nil), "parameter sets")
                out.append(contentsOf: start)
                out.append(p!, count: size)
            }
        }
        var at = 0
        while at + 4 <= data.count {
            let size = data[at..<at + 4].reduce(0) { $0 << 8 | Int($1) }
            guard size <= data.count - at - 4 else { throw Failure(message: "bad unit length") }
            out.append(contentsOf: start)
            out.append(data[at + 4..<at + 4 + size])
            at += 4 + size
        }
        return out
    }
}

func reply(_ status: UInt8, _ key: Bool, _ data: Data) -> Bool {
    var head = Data([status, key ? 1 : 0, 0, 0])
    withUnsafeBytes(of: UInt32(data.count).littleEndian) { head.append(contentsOf: $0) }
    return writeFully(head + data)
}

func skip(_ count: Int) -> Bool {
    let scratch = UnsafeMutableRawPointer.allocate(byteCount: 1 << 16, alignment: 16)
    defer { scratch.deallocate() }
    var left = count
    while left > 0 {
        let n = min(left, 1 << 16)
        if !readFully(scratch, n) { return false }
        left -= n
    }
    return true
}

signal(SIGPIPE, SIG_IGN)
// Someone is watching, so builds on the same Mac should not delay pictures.
pthread_set_qos_class_self_np(QOS_CLASS_USER_INTERACTIVE, 0)
var video: Encoder?, still: Encoder?
var head = [UInt8](repeating: 0, count: 16)
while head.withUnsafeMutableBytes({ readFully($0.baseAddress!, 16) }) {
    let word = { (at: Int) in Int(head[at]) | Int(head[at + 1]) << 8 | Int(head[at + 2]) << 16 | Int(head[at + 3]) << 24 }
    let width = word(4), height = word(8), h264 = head[0] == 1
    guard (1...2).contains(head[0]), (1...16384).contains(width), (1...16384).contains(height) else { exit(2) }
    let ok = autoreleasepool { () -> Bool in
        var unread = width * height * 4
        do {
            let current = h264 ? video : still
            let encoder: Encoder
            if let current, current.width == width, current.height == height {
                encoder = current
            } else {
                encoder = try Encoder(codec: h264 ? kCMVideoCodecType_H264 : kCMVideoCodecType_JPEG, width: width, height: height)
                if h264 { video = encoder } else { still = encoder }
            }
            let pixels = try encoder.buffer()
            unread = 0
            guard encoder.fill(pixels) else { return false }
            let (data, key) = try encoder.encode(pixels, key: head[1] != 0, quality: Int(head[2]) | Int(head[3]) << 8, bitrate: word(12))
            return reply(0, key, data)
        } catch {
            if h264 { video = nil } else { still = nil }
            return skip(unread) && reply(1, false, Data(((error as? Failure)?.message ?? "\(error)").utf8))
        }
    }
    if !ok { break }
}
