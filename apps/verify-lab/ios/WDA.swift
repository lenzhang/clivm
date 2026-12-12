#if DEBUG
import Foundation

private func xml(_ text: String) -> String {
    String(text.unicodeScalars.filter { $0.value >= 32 || [9, 10, 13].contains($0.value) })
        .replacingOccurrences(of: "&", with: "&amp;")
        .replacingOccurrences(of: "<", with: "&lt;")
        .replacingOccurrences(of: ">", with: "&gt;")
        .replacingOccurrences(of: "\"", with: "&quot;")
}

func wdaElement(
    _ role: String, _ name: String, _ label: String, _ value: String, _ rect: CGRect,
    enabled: Bool = true, visible: Bool = true, focused: Bool = false, children: String = ""
) -> String {
    let tag = "XCUIElementType" + role
    return """
        <\(tag) name="\(xml(name))" label="\(xml(label))" value="\(xml(value))" enabled="\(enabled)" visible="\(visible)" focused="\(focused)" x="\(Int(rect.minX.rounded()))" y="\(Int(rect.minY.rounded()))" width="\(Int(rect.width.rounded()))" height="\(Int(rect.height.rounded()))">\(children)</\(tag)>
        """
}

@MainActor
protocol WDASurface {
    func source() throws -> String
    func tap(_ point: CGPoint) throws
    func key(_ token: String) throws
    func drag(_ from: CGPoint, _ to: CGPoint, duration: Double) async throws
}

extension WDASurface {
    func handle(_ request: Request) async throws -> JSON {
        let body = request.body
        func point(_ x: String, _ y: String) throws -> CGPoint {
            guard let a = body[x] as? NSNumber, let b = body[y] as? NSNumber else { throw BridgeError.malformed }
            return CGPoint(x: a.doubleValue, y: b.doubleValue)
        }
        var value: Any = NSNull()
        switch request.route {
        case "GET /status": value = ["ready": true]
        case "GET /source": value = try source()
        case "POST /wda/tap/0": try tap(point("x", "y"))
        case "POST /wda/keys":
            guard let tokens = body["value"] as? [String] else { throw BridgeError.malformed }
            for token in tokens {
                try key(token)
                if animateInput && (2...64).contains(tokens.count) { try await Task.sleep(for: .milliseconds(44)) }
            }
        case "POST /wda/dragfromtoforduration":
            try await drag(
                point("fromX", "fromY"), point("toX", "toY"),
                duration: body["duration"] as? Double ?? 0.28)
        default: throw BridgeError.unknownRoute
        }
        return ["status": 0, "value": value]
    }
}

#if canImport(UIKit)
import UIKit

extension VerifyLabViewController: WDASurface {
    func source() throws -> String {
        guard let window = view.window else { throw BridgeError.unavailable }
        window.layoutIfNeeded()
        func walk(_ node: UIView, clip: CGRect) -> String {
            let rect = window.convert(node.bounds, from: node)
            let visible = !node.isHidden && node.alpha > 0 && clip.contains(CGPoint(x: rect.midX, y: rect.midY))
            let nextClip = node.isHidden ? CGRect.null : (node.clipsToBounds ? clip.intersection(rect) : clip)
            let id = node.accessibilityIdentifier ?? ""
            var role: String
            var value = node.accessibilityValue ?? ""
            var children = ""
            switch node {
            case let field as UITextField:
                role = "TextField"
                value = field.text ?? ""
            case let toggle as UISwitch:
                role = "Switch"
                value = toggle.isOn ? "1" : "0"
            case is UIButton: role = "Button"
            case let label as UILabel:
                role = "StaticText"
                value = label.text ?? ""
            default:
                if node === window {
                    role = "Application"
                    children = walk(modal.isHidden ? view : modal, clip: window.bounds)
                } else {
                    children = node.subviews.map { walk($0, clip: nextClip) }.joined()
                    if id.isEmpty { return children }
                    role = node === list ? "ScrollView" : "Other"
                }
            }
            guard node === window || !id.isEmpty else { return "" }
            let name = node === window ? "com.clivm.verifylab" : id
            let label = (node as? UILabel)?.text ?? node.accessibilityLabel ?? name
            let enabled = (node as? UIControl)?.isEnabled ?? node.isUserInteractionEnabled
            return wdaElement(
                role, name, label, value, rect, enabled: enabled,
                visible: visible, focused: node.isFirstResponder, children: children)
        }
        return walk(window, clip: window.bounds)
    }

    func tap(_ point: CGPoint) throws {
        guard let window = view.window as? LabWindow else { throw BridgeError.unavailable }
        window.overlay.trace(point)
        var hit = window.hitTest(point, with: nil)
        while let target = hit {
            // UIKit can hit an internal subview of a switch or text field.
            guard target.accessibilityIdentifier != nil else {
                hit = target.superview
                continue
            }
            if let button = target as? UIButton, button.isEnabled {
                button.sendActions(for: .primaryActionTriggered)
                return
            }
            if let toggle = target as? UISwitch, toggle.isEnabled {
                toggle.setOn(!toggle.isOn, animated: true)
                toggle.sendActions(for: .valueChanged)
                return
            }
            if let field = target as? UITextField {
                field.becomeFirstResponder()
                return
            }
            hit = target.superview
        }
        view.endEditing(true)
    }

    func key(_ key: String) throws {
        switch key.lowercased() {
        case "escape", "back", "esc", "\u{1b}": back()
        case "enter", "return", "\n", "\r":
            if modal.isHidden { submit() }
        case "backspace", "\u{8}": input.deleteBackward()
        default:
            guard input.isFirstResponder, modal.isHidden else { throw BridgeError.missingTarget }
            input.insertText(key)
        }
    }

    func drag(_ from: CGPoint, _ to: CGPoint, duration: Double) async throws {
        guard let window = view.window as? LabWindow else { throw BridgeError.unavailable }
        guard modal.isHidden, window.convert(list.bounds, from: list).contains(from) else {
            throw BridgeError.missingTarget
        }
        let offset = list.contentOffset.y
        let limit = max(0, list.contentSize.height - list.bounds.height)
        let end = min(limit, max(0, offset + from.y - to.y))
        var previous = from
        for index in 1...8 {
            let t = CGFloat(index) / 8
            let point = CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t)
            window.overlay.trace(point, from: previous)
            previous = point
            list.contentOffset.y = offset + (end - offset) * t
            try await Task.sleep(for: .seconds(min(0.28, max(0.08, duration)) / 8))
        }
    }
}
#endif
#endif
