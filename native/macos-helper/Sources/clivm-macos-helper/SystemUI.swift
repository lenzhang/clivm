import AppKit
import ApplicationServices
import Foundation

/// Clear the system prompts that cover a fresh guest's screen and would
/// otherwise wait for a person: macOS's confirmation that this helper may
/// capture the screen, which comes back every month, and notification
/// banners such as "App Background Activity". Returns what was cleared.
func clearSystemPrompts() -> [String] {
    var cleared: [String] = []
    let me = "“\(URL(fileURLWithPath: executablePath).lastPathComponent)”"
    for app in NSWorkspace.shared.runningApplications {
        let root = AXUIElementCreateApplication(app.processIdentifier)
        switch app.bundleIdentifier {
        case "com.apple.UserNotificationCenter":
            // Only a dialog that names this helper: the capture confirmation
            // or a permission request for it. Nothing else is answered.
            for window in attribute(root, kAXWindowsAttribute) as? [AXUIElement] ?? [] {
                let items = attribute(window, kAXChildrenAttribute) as? [AXUIElement] ?? []
                let text = items.compactMap { attribute($0, kAXValueAttribute) as? String }.joined(separator: "\n")
                guard text.contains(me),
                      let allow = items.first(where: { (attribute($0, kAXTitleAttribute) as? String) == "Allow" }),
                      AXUIElementPerformAction(allow, kAXPressAction as CFString) == .success else { continue }
                cleared.append("allowed: " + (text.split(separator: "\n").first.map(String.init) ?? text))
            }
        case "com.apple.notificationcenterui":
            // Closing one banner redraws the list, so look again each time.
            for _ in 0..<16 {
                guard let (banner, action) = closable(root, depth: 0) else { break }
                let label = attribute(banner, kAXDescriptionAttribute) as? String ?? "notification"
                guard AXUIElementPerformAction(banner, action as CFString) == .success else { break }
                cleared.append("closed: " + label)
                usleep(200_000)
            }
        default:
            continue
        }
    }
    return cleared
}

/// The first notification banner under element with a Close action.
private func closable(_ element: AXUIElement, depth: Int) -> (AXUIElement, String)? {
    var names: CFArray?
    if AXUIElementCopyActionNames(element, &names) == .success,
       let close = (names as? [String] ?? []).first(where: { $0.hasPrefix("Name:Close") }) {
        return (element, close)
    }
    guard depth < 8 else { return nil }
    let key = depth == 0 ? kAXWindowsAttribute : kAXChildrenAttribute
    for child in attribute(element, key) as? [AXUIElement] ?? [] {
        if let found = closable(child, depth: depth + 1) { return found }
    }
    return nil
}
