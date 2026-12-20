import ApplicationServices
import Foundation

/// A point in global display coordinates, in points, origin top left: the
/// space of accessibility frames and CGEvent locations.
struct Point: Decodable {
    var x: Double
    var y: Double

    init(x: Double, y: Double) {
        self.x = x
        self.y = y
    }

    enum CodingKeys: String, CodingKey { case x, y, w, h }

    /// A protocol Rect names a point by its origin; a width and height
    /// make it a box whose center is meant.
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        x = try c.decodeIfPresent(Double.self, forKey: .x) ?? 0
        y = try c.decodeIfPresent(Double.self, forKey: .y) ?? 0
        x += (try c.decodeIfPresent(Double.self, forKey: .w) ?? 0) / 2
        y += (try c.decodeIfPresent(Double.self, forKey: .h) ?? 0) / 2
    }

    var cg: CGPoint { CGPoint(x: x, y: y) }
}

struct Action: Decodable {
    var kind: String
    var text: String?
    var key: String?
    var from: Point?
    var to: Point?
}

struct Remote: Decodable {
    var kind: String
    var x: Double?
    var y: Double?
    var button: Int?
    var delta_x: Double?
    var delta_y: Double?
    var key: String?
    var text: String?
}

struct InputRequest: Decodable {
    var action: Action?
    var remote: Remote?
}

let keyCodes: [String: CGKeyCode] = [
    "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11, "q": 12,
    "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21, "6": 22, "5": 23,
    "=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34,
    "p": 35, "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45, "m": 46,
    ".": 47, "`": 50,
    "enter": 36, "return": 36, "tab": 48, "space": 49, "backspace": 51, "delete": 51, "esc": 53, "escape": 53,
    "back": 53, "forwarddelete": 117, "del": 117, "home": 115, "end": 119, "pageup": 116, "pagedown": 121,
    "left": 123, "right": 124, "down": 125, "up": 126,
    "f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100, "f9": 101,
    "f10": 109, "f11": 103, "f12": 111,
]

let modifierFlags: [String: CGEventFlags] = [
    "cmd": .maskCommand, "command": .maskCommand, "meta": .maskCommand, "shift": .maskShift,
    "alt": .maskAlternate, "option": .maskAlternate, "opt": .maskAlternate,
    "ctrl": .maskControl, "control": .maskControl, "fn": .maskSecondaryFn,
]

/// Parse "Enter", "a" or a chord such as "cmd+shift+z".
func parseKey(_ spec: String) throws -> (CGKeyCode, CGEventFlags) {
    var parts = spec.lowercased().split(separator: "+", omittingEmptySubsequences: false).map(String.init)
    if spec.hasSuffix("++") || spec == "+" {
        parts.removeLast(2)
        parts.append("=")
    }
    guard let key = parts.popLast(), let code = keyCodes[key] else {
        throw HTTPError(400, "unsupported key \(spec). Use a letter, digit, Enter, Tab, Space, Backspace, Escape, arrows, Home, End, PageUp, PageDown, F1-F12, optionally with cmd+, shift+, alt+ or ctrl+")
    }
    var flags: CGEventFlags = []
    for name in parts {
        guard let flag = modifierFlags[name] else { throw HTTPError(400, "unsupported modifier \(name) in \(spec)") }
        flags.insert(flag)
    }
    return (code, flags)
}

let source = CGEventSource(stateID: .hidSystemState)

/// The share viewer's pointer button held between pointer_down and pointer_up,
/// so moves in between become drags.
final class Pressed {
    static let shared = Pressed()
    private let lock = NSLock()
    private var held: CGMouseButton?
    var button: CGMouseButton? {
        get { lock.lock(); defer { lock.unlock() }; return held }
        set { lock.lock(); held = newValue; lock.unlock() }
    }
}

func post(_ event: CGEvent?) throws {
    guard let event else { throw HTTPError(500, "cannot create input event") }
    event.post(tap: .cghidEventTap)
}

func requireInputPermission() throws {
    guard AXIsProcessTrusted() else {
        throw HTTPError(503, "Accessibility permission is missing for \(executablePath), so input cannot be posted")
    }
}

func mouse(_ type: CGEventType, _ point: CGPoint, button: CGMouseButton = .left, clicks: Int64 = 1) throws {
    let event = CGEvent(mouseEventSource: source, mouseType: type, mouseCursorPosition: point, mouseButton: button)
    event?.setIntegerValueField(.mouseEventClickState, value: clicks)
    try post(event)
    awaitPointer(at: point)
}

/// Wait up to 30 ms for the window server to move the pointer, so a frame
/// requested after the reply is measured from when the input took effect.
/// A busy guest can take longer than a display refresh. Points off every
/// display are clamped, so they return at the deadline.
func awaitPointer(at point: CGPoint) {
    let deadline = DispatchTime.now() + .milliseconds(30)
    while let location = CGEvent(source: nil)?.location,
          abs(location.x - point.x) > 0.5 || abs(location.y - point.y) > 0.5,
          DispatchTime.now() < deadline {
        usleep(1_000)
    }
}

func click(_ point: CGPoint) throws {
    try mouse(.mouseMoved, point)
    usleep(15_000)
    try mouse(.leftMouseDown, point)
    usleep(40_000)
    try mouse(.leftMouseUp, point)
}

func drag(from: CGPoint, to: CGPoint) throws {
    try mouse(.mouseMoved, from)
    try mouse(.leftMouseDown, from)
    let steps = 16
    for i in 1...steps {
        usleep(12_000)
        let t = Double(i) / Double(steps)
        try mouse(.leftMouseDragged, CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t))
    }
    usleep(30_000)
    try mouse(.leftMouseUp, to)
}

func scroll(at point: CGPoint, dx: Double, dy: Double) throws {
    try mouse(.mouseMoved, point)
    // Pixel units, positive values move content down and right like a
    // wheel turned towards the user's hand.
    let event = CGEvent(scrollWheelEvent2Source: source, units: .pixel, wheelCount: 2,
                        wheel1: Int32(dy.rounded()), wheel2: Int32(dx.rounded()), wheel3: 0)
    try post(event)
}

func press(_ spec: String) throws {
    let (code, flags) = try parseKey(spec)
    for down in [true, false] {
        let event = CGEvent(keyboardEventSource: source, virtualKey: code, keyDown: down)
        event?.flags = flags
        try post(event)
        usleep(8_000)
    }
}

func type(_ text: String) throws {
    for line in text.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
        if line.offset > 0 { try press("enter") }
        var units = Array(String(line.element).utf16)
        while !units.isEmpty {
            let chunk = Array(units.prefix(16))
            units.removeFirst(chunk.count)
            for down in [true, false] {
                let event = CGEvent(keyboardEventSource: source, virtualKey: 0, keyDown: down)
                chunk.withUnsafeBufferPointer { event?.keyboardSetUnicodeString(stringLength: chunk.count, unicodeString: $0.baseAddress) }
                try post(event)
            }
            usleep(10_000)
        }
    }
}

func perform(_ request: InputRequest) throws {
    try requireInputPermission()
    if let a = request.action {
        switch a.kind {
        case "tap":
            guard let from = a.from else { throw HTTPError(400, "tap needs a point") }
            try click(from.cg)
        case "type":
            if let from = a.from {
                try click(from.cg)
                usleep(80_000)
            }
            try type(a.text ?? "")
        case "key":
            try press(a.key ?? "")
        case "swipe":
            guard let from = a.from, let to = a.to else { throw HTTPError(400, "swipe needs two points") }
            try drag(from: from.cg, to: to.cg)
        case "scroll":
            guard let from = a.from, let to = a.to else { throw HTTPError(400, "scroll needs two points") }
            // Content follows the finger, as on the other platforms.
            try scroll(at: from.cg, dx: to.x - from.x, dy: to.y - from.y)
        default:
            throw HTTPError(501, "unsupported action \(a.kind)")
        }
        return
    }
    guard let r = request.remote else { throw HTTPError(400, "expected action or remote") }
    let point = CGPoint(x: r.x ?? 0, y: r.y ?? 0)
    let right = r.button == 2
    switch r.kind {
    case "pointer_move":
        switch Pressed.shared.button {
        case .left?: try mouse(.leftMouseDragged, point)
        case .right?: try mouse(.rightMouseDragged, point, button: .right)
        default: try mouse(.mouseMoved, point)
        }
    case "pointer_down":
        Pressed.shared.button = right ? .right : .left
        try mouse(right ? .rightMouseDown : .leftMouseDown, point, button: right ? .right : .left)
    case "pointer_up":
        Pressed.shared.button = nil
        try mouse(right ? .rightMouseUp : .leftMouseUp, point, button: right ? .right : .left)
    case "tap": try click(point)
    case "wheel": try scroll(at: point, dx: -(r.delta_x ?? 0), dy: -(r.delta_y ?? 0))
    case "key": try press(r.key ?? "")
    case "text": try type(r.text ?? "")
    default: throw HTTPError(501, "unsupported remote input \(r.kind)")
    }
}
