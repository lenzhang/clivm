import ApplicationServices
import Foundation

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

let textAttributes: [(String, String)] = [
    ("role", kAXRoleAttribute), ("subrole", kAXSubroleAttribute), ("title", kAXTitleAttribute),
    ("description", kAXDescriptionAttribute), ("identifier", "AXIdentifier"),
    ("placeholder", kAXPlaceholderValueAttribute), ("value", kAXValueAttribute),
    ("enabled", kAXEnabledAttribute), ("focused", kAXFocusedAttribute),
]

/// Walk an accessibility subtree. Closed menus are left out: every menu bar
/// item has one, and they would dominate the tree while not on screen.
func tree(_ element: AXUIElement, depth: Int, remaining: inout Int) -> [String: Any] {
    remaining -= 1
    var node: [String: Any] = [
        "position": geometry(element, kAXPositionAttribute),
        "size": geometry(element, kAXSizeAttribute),
    ]
    for (key, name) in textAttributes {
        if let value = attribute(element, name), value is String || value is NSNumber {
            node[key] = value
        } else {
            node[key] = NSNull()
        }
    }
    let role = node["role"] as? String
    if role == "AXMenuBarItem" || role == "AXMenuItem", (attribute(element, kAXSelectedAttribute) as? Bool) != true {
        node["children"] = [[String: Any]]()
        return node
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

/// The accessibility tree of one application, capped at 4,096 nodes.
func applicationTree(pid: pid_t) throws -> [String: Any] {
    guard AXIsProcessTrusted() else {
        throw HTTPError(503, "Accessibility permission is missing for \(executablePath). Run clivm template prepare --target macos again")
    }
    let app = AXUIElementCreateApplication(pid)
    AXUIElementSetMessagingTimeout(app, 2)
    guard attribute(app, kAXRoleAttribute) != nil else {
        throw HTTPError(404, "application \(pid) is not running or exposes no accessibility tree")
    }
    var remaining = 4096
    var root = tree(app, depth: 0, remaining: &remaining)
    root["pid"] = pid
    if let focused = attribute(app, kAXFocusedWindowAttribute), CFGetTypeID(focused) == AXUIElementGetTypeID(),
       let title = attribute(focused as! AXUIElement, kAXTitleAttribute) as? String {
        root["focused_window"] = title
    }
    return root
}

var executablePath: String {
    Bundle.main.executablePath ?? CommandLine.arguments[0]
}
