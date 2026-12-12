import ApplicationServices
import Foundation

func emit(_ object: [String: Any]) throws {
    let data = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
    FileHandle.standardOutput.write(data)
    FileHandle.standardOutput.write(Data([10]))
}

func attribute(_ element: AXUIElement, _ name: String) -> CFTypeRef? {
    var result: CFTypeRef?
    guard AXUIElementCopyAttributeValue(element, name as CFString, &result) == .success else {
        return nil
    }
    return result
}

func geometry(_ element: AXUIElement, _ name: String) -> Any {
    guard let raw = attribute(element, name), CFGetTypeID(raw) == AXValueGetTypeID() else {
        return NSNull()
    }
    let value = raw as! AXValue
    var point = CGPoint.zero
    var size = CGSize.zero
    switch AXValueGetType(value) {
    case .cgPoint where AXValueGetValue(value, .cgPoint, &point):
        return ["x": point.x, "y": point.y]
    case .cgSize where AXValueGetValue(value, .cgSize, &size):
        return ["width": size.width, "height": size.height]
    default:
        return NSNull()
    }
}

func tree(_ element: AXUIElement, depth: Int, remaining: inout Int) -> [String: Any] {
    remaining -= 1
    var node: [String: Any] = [
        "position": geometry(element, kAXPositionAttribute),
        "size": geometry(element, kAXSizeAttribute)
    ]
    for (key, name) in [
        ("role", kAXRoleAttribute), ("title", kAXTitleAttribute), ("value", kAXValueAttribute),
        ("enabled", kAXEnabledAttribute), ("focused", kAXFocusedAttribute)
    ] {
        if let value = attribute(element, name), value is String || value is NSNumber {
            node[key] = value
        } else {
            node[key] = NSNull()
        }
    }
    var children: [[String: Any]] = []
    for child in attribute(element, kAXChildrenAttribute) as? [AXUIElement] ?? [] {
        guard depth < 48, remaining > 0 else {
            node["truncated"] = true
            break
        }
        children.append(tree(child, depth: depth + 1, remaining: &remaining))
    }
    node["children"] = children
    return node
}

let args = Array(CommandLine.arguments.dropFirst())
if args == ["--version"] {
    print("clivm-macos-helper 0.2.0")
} else if args == ["--check-permissions"] {
    try emit(["trusted": AXIsProcessTrusted()])
} else if args.count == 3, args[0] == "--tree", args[1] == "--pid",
          let pid = pid_t(args[2]), pid > 0 {
    guard AXIsProcessTrusted() else {
        try emit(["error": "Accessibility permission required", "trusted": false])
        exit(77)
    }
    let app = AXUIElementCreateApplication(pid)
    AXUIElementSetMessagingTimeout(app, 1)
    guard attribute(app, kAXRoleAttribute) != nil else {
        try emit(["error": "Application unavailable", "pid": pid])
        exit(1)
    }
    var remaining = 4096
    var root = tree(app, depth: 0, remaining: &remaining)
    root["pid"] = pid
    try emit(root)
} else {
    try emit(["error": "Usage: clivm-macos-helper --version | --check-permissions | --tree --pid PID"])
    exit(64)
}
