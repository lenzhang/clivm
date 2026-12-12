import AppKit

// AX titles are stable selector names. Values carry changing text or button
// labels, so the Go adapter can also search the visible copy with --find.
@MainActor
final class Node {
    let view: NSView
    let ref: String
    let name: String
    let role: String
    let value: String
    let rect: CGRect
    let focused: Bool
    weak var parent: Node?
    var children = [Node]()

    init(_ view: NSView, lab: Lab, index: Int, parent: Node?) {
        self.view = view
        self.parent = parent
        ref = "@e\(index)"
        name = view.identifier?.rawValue ?? ""
        rect = lab.content.convert(view.bounds, from: view)
        focused = view === lab.input && lab.focused
        if let button = view as? NSButton {
            let toggle = name.hasPrefix("switch_")
            role = toggle ? "AXCheckBox" : "AXButton"
            value = toggle ? "\(button.title) \(button.state == .on ? "On" : "Off")" : button.title
        } else if let field = view as? NSTextField {
            role = field === lab.input ? "AXTextField" : "AXStaticText"
            value = field.stringValue
        } else {
            role = view === lab.content ? "AXWindow" : (view === lab.list ? "AXScrollArea" : "AXSheet")
            value = ""
        }
    }

    var enabled: Bool {
        role == "AXScrollArea" || role == "AXTextField" || view is NSButton
    }

    var center: CGPoint { CGPoint(x: rect.midX, y: rect.midY) }

    var json: JSON {
        [
            "title": name, "value": value, "role": role, "enabled": enabled, "focused": focused,
            "position": ["X": rect.minX, "Y": rect.minY], "size": ["Width": rect.width, "Height": rect.height],
            "children": children.map { $0.json },
        ]
    }

    func matches(_ target: JSON) -> Bool {
        if let id = target["test_id"] as? String, id != name { return false }
        if let label = target["name"] as? String, label != name && label != value { return false }
        if let handle = target["ref"] as? String, handle != ref { return false }
        if let type = target["role"] as? String, type != role { return false }
        if let fp = target["fingerprint"] as? JSON {
            if let label = fp["label"] as? String, label != name { return false }
            if let id = fp["test_id"] as? String, id != name { return false }
            if let type = fp["role"] as? String, !type.isEmpty && type != role { return false }
            if let item = fp["parent_item"] as? String, item != parent?.name { return false }
        }
        if let within = target["within"] as? JSON {
            var node = parent
            while let ancestor = node {
                if ancestor.matches(within) { return true }
                node = ancestor.parent
            }
            return false
        }
        return true
    }
}

extension Lab {
    func nodes() -> [Node] {
        content.layoutSubtreeIfNeeded()
        var result = [Node]()
        func visit(_ view: NSView, parent: Node?) {
            if view.isHidden || view === pointer { return }
            var current = parent
            if view.identifier != nil {
                let node = Node(view, lab: self, index: result.count + 1, parent: parent)
                if parent?.view === list, parent?.rect.contains(node.center) != true { return }
                result.append(node)
                parent?.children.append(node)
                current = node
            }
            if view is NSControl { return }
            if view === content && !modal.isHidden {
                visit(modal, parent: current)
            } else {
                for child in view.subviews { visit(child, parent: current) }
            }
        }
        visit(content, parent: nil)
        return result
    }

    private func tap(_ point: CGPoint, nodes: [Node]) -> String {
        pointer.move(point, click: true)
        guard let node = nodes.last(where: { $0.enabled && $0.rect.contains(point) }) else {
            focused = false
            return "blocked"
        }
        focused = node.view === input
        if let button = node.view as? NSButton, let action = button.action {
            button.sendAction(action, to: button.target)
        }
        return "applied"
    }

    private func key(_ key: String) -> String {
        switch key.lowercased() {
        case "back", "escape", "esc", "\u{1b}":
            focused = false
            if !modal.isHidden, let close = nodes().first(where: { $0.name == "btn_close_inspector" }) {
                return tap(close.center, nodes: [close])
            }
        case "enter", "return", "\n", "\r":
            guard modal.isHidden else { return "blocked" }
            submit()
        case "backspace", "delete":
            guard focused else { return "blocked" }
            input.stringValue = String(input.stringValue.dropLast())
        default:
            guard focused, key.count == 1 else { return "blocked" }
            input.stringValue += key
        }
        return "applied"
    }

    private func point(_ value: Any?) -> CGPoint? {
        guard let coords = value as? JSON else { return nil }
        return CGPoint(
            x: (coords["x"] as? NSNumber)?.doubleValue ?? 0,
            y: (coords["y"] as? NSNumber)?.doubleValue ?? 0)
    }

    func act(_ request: JSON, epoch: UInt64) async throws -> String {
        guard let kind = request["kind"] as? String else { throw BridgeError.malformed }
        if let given = request["epoch"] as? NSNumber, given.uint64Value != 0 && given.uint64Value != epoch {
            return "stale_ref"
        }
        if kind == "launch" {
            running = true
            return "applied"
        }
        guard running else { return "blocked" }
        let tree = nodes()
        var from = point(request["from"])
        var target: Node?
        if let selector = request["target"] as? JSON, !selector.isEmpty {
            let matches = tree.filter { $0.matches(selector) }
            guard let node = matches.first else { return "stale_ref" }
            guard matches.count == 1 else { return "ambiguous_target" }
            guard node.enabled else { return "blocked" }
            target = node
            if from == nil || kind == "tap" || kind == "type" { from = node.center }
        }
        switch kind {
        case "tap":
            guard let from else { return "failed" }
            await pointer.glide(to: from)
            return tap(from, nodes: tree)
        case "type":
            guard modal.isHidden, target == nil || target?.view === input,
                let text = request["text"] as? String
            else { return "blocked" }
            if let from {
                guard content.convert(input.bounds, from: input).contains(from) else { return "blocked" }
                await pointer.glide(to: from)
                _ = tap(from, nodes: tree)
            }
            guard focused else { return "blocked" }
            let paced = animateInput && text.count <= 64
            for char in text {
                if paced { try await Task.sleep(for: .milliseconds(44)) }
                if char.isNewline { submit() } else { input.stringValue.append(char) }
            }
        case "key":
            guard let token = request["key"] as? String else { return "failed" }
            return key(token)
        case "swipe", "scroll":
            guard modal.isHidden, let from, let to = point(request["to"]),
                content.convert(list.bounds, from: list).contains(from)
            else { return "blocked" }
            await pointer.glide(to: from)
            await drag(from: from, to: to)
        default: return "failed"
        }
        return "applied"
    }

    func remote(_ event: JSON) async throws -> String {
        guard running, let location = point(event) else { return "blocked" }
        switch event["kind"] as? String {
        case "pointer_down":
            pressed = location
            pointer.move(location, click: true)
        case "pointer_move": pointer.move(location, click: pressed != nil, from: pressed)
        case "pointer_up", "tap":
            let start = pressed
            pressed = nil
            if let start, abs(location.y - start.y) > 5, modal.isHidden,
                content.convert(list.bounds, from: list).contains(start)
            {
                await drag(from: start, to: location)
            } else {
                return tap(location, nodes: nodes())
            }
        case "wheel":
            guard modal.isHidden, content.convert(list.bounds, from: list).contains(location) else { return "blocked" }
            let delta = (event["delta_y"] as? NSNumber)?.doubleValue ?? 0
            await drag(from: location, to: CGPoint(x: location.x, y: location.y - delta))
        case "key": return key(event["key"] as? String ?? "")
        case "text": return try await act(["kind": "type", "text": event["text"] as? String ?? ""], epoch: 0)
        default: return "failed"
        }
        return "applied"
    }
}
