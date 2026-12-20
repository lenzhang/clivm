import Accelerate
import CoreVideo
import Foundation
import zlib

/// Encode a 32-bit BGRA pixel buffer as an 8-bit RGB PNG. ImageIO deflates
/// a 1440x900 screen in about 35 ms on one core. This filters and deflates
/// horizontal strips on all cores and joins them into one zlib stream, as
/// pigz does: every strip but the last ends with a full flush, so the next
/// strip's blocks may follow it.
///
/// Every row uses the Sub filter at zlib level 1. On a macOS desktop that
/// is about a quarter of ImageIO's time and 10% smaller. No filter is 30%
/// larger, Up is no smaller and slower, and level 3 saves 5% for twice the
/// time.
func fastPNG(_ buffer: CVPixelBuffer, profile: Data? = nil) throws -> Data {
    guard CVPixelBufferGetPixelFormatType(buffer) == kCVPixelFormatType_32BGRA else {
        throw HTTPError(500, "the screen stream sent a frame that is not 32-bit BGRA")
    }
    CVPixelBufferLockBaseAddress(buffer, .readOnly)
    defer { CVPixelBufferUnlockBaseAddress(buffer, .readOnly) }
    guard let address = CVPixelBufferGetBaseAddress(buffer) else { throw HTTPError(500, "the frame has no pixels") }
    // Strips read disjoint rows of the locked buffer.
    nonisolated(unsafe) let base = address
    let width = CVPixelBufferGetWidth(buffer), height = CVPixelBufferGetHeight(buffer)
    let stride = CVPixelBufferGetBytesPerRow(buffer)
    let rowBytes = width * 3

    let strips = min(height, max(1, ProcessInfo.processInfo.activeProcessorCount * 2))
    let rowsPerStrip = (height + strips - 1) / strips
    var outputs = [Data](repeating: Data(), count: strips)
    var checksums = [(adler: uLong, length: Int)](repeating: (1, 0), count: strips)
    var failure: Int32 = Z_OK
    let lock = NSLock()

    outputs.withUnsafeMutableBufferPointer { outputs in
        checksums.withUnsafeMutableBufferPointer { checksums in
            DispatchQueue.concurrentPerform(iterations: strips) { strip in
                let first = strip * rowsPerStrip, last = min(height, first + rowsPerStrip)
                guard first < last else { return }
                // Filtered rows: the filter byte, then RGB.
                let filtered = UnsafeMutablePointer<UInt8>.allocate(capacity: (last - first) * (rowBytes + 1))
                defer { filtered.deallocate() }
                let rgb = UnsafeMutablePointer<UInt8>.allocate(capacity: rowBytes)
                defer { rgb.deallocate() }
                for row in first..<last {
                    var source = vImage_Buffer(data: base + row * stride, height: 1, width: vImagePixelCount(width),
                                               rowBytes: stride)
                    var destination = vImage_Buffer(data: rgb, height: 1, width: vImagePixelCount(width), rowBytes: rowBytes)
                    vImageConvert_BGRA8888toRGB888(&source, &destination, vImage_Flags(kvImageNoFlags))
                    let out = filtered + (row - first) * (rowBytes + 1)
                    out[0] = 1 // Sub: each byte less the byte one pixel left
                    let line = out + 1
                    for i in 0..<min(3, rowBytes) { line[i] = rgb[i] }
                    for i in 3..<max(3, rowBytes) { line[i] = rgb[i] &- rgb[i - 3] }
                }
                let length = (last - first) * (rowBytes + 1)
                checksums[strip] = (adler32(1, filtered, uInt(length)), length)

                var stream = z_stream()
                var rc = deflateInit2_(&stream, 1, Z_DEFLATED, -15, 8, Z_DEFAULT_STRATEGY, ZLIB_VERSION, Int32(MemoryLayout<z_stream>.size))
                guard rc == Z_OK else {
                    lock.lock(); failure = rc; lock.unlock()
                    return
                }
                defer { deflateEnd(&stream) }
                let capacity = Int(deflateBound(&stream, uLong(length))) + 16
                var data = Data(count: capacity)
                data.withUnsafeMutableBytes { raw in
                    stream.next_in = filtered
                    stream.avail_in = uInt(length)
                    stream.next_out = raw.bindMemory(to: Bytef.self).baseAddress
                    stream.avail_out = uInt(capacity)
                    rc = deflate(&stream, strip == strips - 1 || last == height ? Z_FINISH : Z_FULL_FLUSH)
                }
                let done = strip == strips - 1 || last == height ? Z_STREAM_END : Z_OK
                guard rc == done, stream.avail_in == 0 else {
                    lock.lock(); failure = rc == Z_OK ? Z_BUF_ERROR : rc; lock.unlock()
                    return
                }
                data.count = capacity - Int(stream.avail_out)
                outputs[strip] = data
            }
        }
    }
    guard failure == Z_OK else { throw HTTPError(500, "deflate failed: \(failure)") }

    var adler: uLong = 1
    for (strip, checksum) in checksums.enumerated() where checksum.length > 0 {
        adler = strip == 0 ? checksum.adler : adler32_combine(adler, checksum.adler, checksum.length)
    }
    var idat = Data([0x78, 0x01])
    for output in outputs { idat.append(output) }
    idat.append(bigEndian: UInt32(adler))

    var png = Data([0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A])
    var header = Data()
    header.append(bigEndian: UInt32(width))
    header.append(bigEndian: UInt32(height))
    header.append(contentsOf: [8, 2, 0, 0, 0])
    png.appendChunk("IHDR", header)
    if let profile, let compressed = zlibCompress(profile) {
        png.appendChunk("iCCP", Data("ICC Profile".utf8) + Data([0, 0]) + compressed)
    }
    png.appendChunk("IDAT", idat)
    png.appendChunk("IEND", Data())
    return png
}

func zlibCompress(_ data: Data) -> Data? {
    var size = compressBound(uLong(data.count))
    var out = Data(count: Int(size))
    let rc = out.withUnsafeMutableBytes { out in
        data.withUnsafeBytes { input in
            compress2(out.bindMemory(to: Bytef.self).baseAddress, &size,
                      input.bindMemory(to: Bytef.self).baseAddress, uLong(data.count), 6)
        }
    }
    guard rc == Z_OK else { return nil }
    out.count = Int(size)
    return out
}

extension Data {
    mutating func append(bigEndian value: UInt32) {
        Swift.withUnsafeBytes(of: value.bigEndian) { append(contentsOf: $0) }
    }

    mutating func appendChunk(_ type: String, _ body: Data) {
        append(bigEndian: UInt32(body.count))
        let typed = Data(type.utf8) + body
        append(typed)
        let crc = typed.withUnsafeBytes { crc32(0, $0.bindMemory(to: Bytef.self).baseAddress, uInt(typed.count)) }
        append(bigEndian: UInt32(crc))
    }
}

/// The ICC profile of a frame's color space, which ImageIO also embeds.
func iccProfile(_ buffer: CVPixelBuffer) -> Data? {
    if let data = CVBufferCopyAttachment(buffer, kCVImageBufferICCProfileKey, nil) as? Data { return data }
    guard let attachments = CVBufferCopyAttachments(buffer, .shouldPropagate),
          let space = CVImageBufferCreateColorSpaceFromAttachments(attachments)?.takeRetainedValue() else { return nil }
    return space.copyICCData() as Data?
}
