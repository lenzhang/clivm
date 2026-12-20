import AppKit
import ApplicationServices
import Foundation

/// Clear the system prompts that cover a fresh guest's screen and would
/// otherwise wait for a person: macOS's confirmation that this helper may
/// capture the screen, its monthly notice that the helper is capturing the
/// screen, and notification banners such as "App Background Activity".
/// Returns what was cleared.
func clearSystemPrompts() -> [String] {
    var cleared: [String] = []
    let me = "“\(URL(fileURLWithPath: executablePath).lastPathComponent)”"
    for app in NSWorkspace.shared.runningApplications {
        let root = AXUIElementCreateApplication(app.processIdentifier)
        switch app.bundleIdentifier {
        case "com.apple.controlcenter":
            cleared += closeCaptureNotices(app.processIdentifier, naming: me)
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

/// Dismiss Control Center's notices that name this helper. A month after
/// macOS last showed one, the next capture shows "“helper” Is Accessing
/// Your Screen" under the menu bar for about 20 s, and every session starts
/// with its template's dates. The notice is a popover in a window that is
/// not in Control Center's tree, so find it on screen.
private func closeCaptureNotices(_ pid: pid_t, naming me: String) -> [String] {
    var cleared: [String] = []
    for bounds in windowBounds(pid) {
        var hit: AXUIElement?
        guard AXUIElementCopyElementAtPosition(AXUIElementCreateSystemWide(), Float(bounds.midX), Float(bounds.midY), &hit) == .success
        else { continue }
        var element = hit
        for _ in 0..<8 {
            guard let current = element else { break }
            var names: CFArray?
            AXUIElementCopyActionNames(current, &names)
            if attribute(current, kAXRoleAttribute) as? String == "AXPopover",
               (names as? [String] ?? []).contains(kAXCancelAction) {
                let text = texts(current, depth: 0)
                if text.contains(where: { $0.contains(me) }),
                   AXUIElementPerformAction(current, kAXCancelAction as CFString) == .success {
                    cleared.append("dismissed: " + (text.first ?? "screen capture notice"))
                }
                break
            }
            element = attribute(current, kAXParentAttribute).map { $0 as! AXUIElement }
        }
    }
    return cleared
}

/// The on-screen windows of pid taller than the menu bar, in points.
private func windowBounds(_ pid: pid_t) -> [CGRect] {
    let windows = CGWindowListCopyWindowInfo([.optionOnScreenOnly], kCGNullWindowID) as? [[String: Any]] ?? []
    return windows.compactMap { window in
        guard window[kCGWindowOwnerPID as String] as? pid_t == pid,
              let raw = window[kCGWindowBounds as String] as? NSDictionary,
              let bounds = CGRect(dictionaryRepresentation: raw), bounds.height > 60 else { return nil }
        return bounds
    }
}

/// The text of element and its descendants.
private func texts(_ element: AXUIElement, depth: Int) -> [String] {
    var found: [String] = []
    for name in [kAXTitleAttribute, kAXValueAttribute, kAXDescriptionAttribute] {
        if let text = attribute(element, name) as? String, !text.isEmpty { found.append(text) }
    }
    guard depth < 6 else { return found }
    for child in attribute(element, kAXChildrenAttribute) as? [AXUIElement] ?? [] {
        found += texts(child, depth: depth + 1)
    }
    return found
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
