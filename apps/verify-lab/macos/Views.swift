import AppKit

// The bridge and layout both use top-left logical coordinates.
class Panel: NSView {
    override var isFlipped: Bool { true }
    var fill: NSColor = .clear
    var radius: CGFloat = 0

    override func draw(_ dirtyRect: NSRect) {
        fill.setFill()
        NSBezierPath(roundedRect: bounds, xRadius: radius, yRadius: radius).fill()
    }
}

// Borderless AppKit buttons draw their own fill so the offscreen window
// preserves the accent color even when the application is inactive.
final class LabButton: NSButton {
    var accent = false
    var selected = false

    override func draw(_ dirtyRect: NSRect) {
        let item = identifier?.rawValue.hasPrefix("item_") == true
        let color: NSColor = selected ? .systemTeal : .systemIndigo
        let fill =
            accent ? color : (selected ? color.withAlphaComponent(0.17) : NSColor.labelColor.withAlphaComponent(0.055))
        fill.setFill()
        NSBezierPath(roundedRect: bounds, xRadius: 10, yRadius: 10).fill()
        if item {
            let symbol = selected ? "checkmark.circle.fill" : "circle"
            let image = NSImage(systemSymbolName: symbol, accessibilityDescription: nil)?
                .withSymbolConfiguration(.init(paletteColors: [selected ? color : .labelColor]))
            let frame = CGRect(x: 16, y: bounds.midY - 10, width: 20, height: 20)
            image?.draw(
                in: frame, from: .zero, operation: .sourceOver, fraction: selected ? 1 : 0.55, respectFlipped: true,
                hints: nil)
        }
        let style: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: 16, weight: .semibold),
            .foregroundColor: accent ? NSColor.white : (selected ? color : NSColor.labelColor),
        ]
        let size = title.size(withAttributes: style)
        let x = item ? 48 : bounds.midX - size.width / 2
        title.draw(at: CGPoint(x: x, y: bounds.midY - size.height / 2), withAttributes: style)
    }
}

final class Pointer: Panel {
    private var position = CGPoint(x: 929, y: 40)
    private var origin: CGPoint?
    private var began: TimeInterval = 0
    private var animation: Timer?

    func glide(to point: CGPoint) async {
        guard animateInput else { return }
        let start = position
        for step in 1...7 {
            let t = (1 - cos(.pi * CGFloat(step) / 7)) / 2
            move(CGPoint(x: start.x + (point.x - start.x) * t, y: start.y + (point.y - start.y) * t))
            try? await Task.sleep(for: .milliseconds(32))
        }
    }

    func move(_ point: CGPoint, click: Bool = false, from: CGPoint? = nil) {
        position = point
        needsDisplay = true
        guard click else { return }
        began = ProcessInfo.processInfo.systemUptime
        origin = from
        animation?.invalidate()
        animation = Timer.scheduledTimer(withTimeInterval: 1 / 30, repeats: true) { [weak self] _ in
            MainActor.assumeIsolated {
                guard let self else { return }
                self.needsDisplay = true
                if ProcessInfo.processInfo.systemUptime - self.began > 0.5 {
                    self.animation?.invalidate()
                }
            }
        }
    }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    override func draw(_ dirtyRect: NSRect) {
        let t = (ProcessInfo.processInfo.systemUptime - began) / 0.5
        if t < 1 {
            if let origin {
                NSColor.systemTeal.withAlphaComponent(1 - t).setStroke()
                let drag = NSBezierPath()
                drag.move(to: origin)
                drag.line(to: position)
                drag.lineWidth = 5
                drag.stroke()
            }
            let r = 10 + 24 * t
            let ripple = NSBezierPath(ovalIn: NSRect(x: position.x - r, y: position.y - r, width: 2 * r, height: 2 * r))
            NSColor.systemPink.withAlphaComponent(0.24 * (1 - t)).setFill()
            ripple.fill()
            NSColor.systemTeal.withAlphaComponent(1 - t).setStroke()
            ripple.lineWidth = 3
            ripple.stroke()
        }
        let cursor = NSBezierPath()
        cursor.move(to: position)
        for (x, y) in [(0, 22), (6, 16), (11, 25), (15, 23), (10, 14), (19, 14)] {
            cursor.line(to: CGPoint(x: position.x + CGFloat(x), y: position.y + CGFloat(y)))
        }
        cursor.close()
        NSColor.black.setFill()
        cursor.fill()
        cursor.lineWidth = 1.6
        NSColor.white.setStroke()
        cursor.stroke()
    }
}

@MainActor
final class Lab: NSObject, FrameSource {
    let window: NSWindow
    let content = Panel(frame: NSRect(x: 0, y: 0, width: 960, height: 620))
    let pointer = Pointer()
    let store: LabStore
    let input = NSTextField()
    let list = Panel()
    let modal = Panel()
    private let scrollbar = Panel()
    private var rows = [LabButton]()
    private var offset: CGFloat = 0
    private var cards = [Panel]()
    private var message = "Ready"
    private var labels = [String: NSTextField]()
    private var dark = NSButton()
    private var sync = NSButton()
    var focused = false
    var running = true
    var pressed: CGPoint?
    var nextFrame: UInt64 = 0

    init(directory: URL, readOnly: Bool = false, windowed: Bool = false) throws {
        store = try LabStore(directory: directory, readOnly: readOnly)
        window = NSWindow(
            contentRect: content.bounds, styleMask: windowed ? [.titled, .closable, .miniaturizable] : [.borderless],
            backing: .buffered, defer: false)
        super.init()
        window.contentView = content
        window.isReleasedWhenClosed = false
        content.identifier = .init("CLIVM Verify Lab • macOS AppKit")
        build()
        refresh()
    }

    private func card(_ parent: Panel, _ frame: NSRect) -> Panel {
        let panel = Panel(frame: frame)
        panel.radius = 16
        cards.append(panel)
        parent.addSubview(panel)
        return panel
    }

    private func label(
        _ parent: NSView, _ id: String, _ text: String, _ frame: NSRect,
        size: CGFloat = 15, weight: NSFont.Weight = .medium
    ) {
        let label = NSTextField(labelWithString: text)
        label.font = .systemFont(ofSize: size, weight: weight)
        label.frame = frame
        label.lineBreakMode = .byTruncatingTail
        if !id.isEmpty {
            label.identifier = .init(id)
            labels[id] = label
        }
        parent.addSubview(label)
    }

    @discardableResult
    private func button(
        _ parent: NSView, _ id: String, _ title: String, _ frame: NSRect,
        toggle: Bool = false, accent: Bool = false
    ) -> NSButton {
        let button: NSButton
        if toggle {
            button = NSButton(checkboxWithTitle: title, target: self, action: #selector(command(_:)))
        } else {
            let styled = LabButton(title: title, target: self, action: #selector(command(_:)))
            styled.isBordered = false
            styled.accent = accent
            button = styled
        }
        button.frame = frame
        button.identifier = .init(id)
        button.font = .systemFont(ofSize: 15, weight: .semibold)
        parent.addSubview(button)
        return button
    }

    private func build() {
        for (i, color) in [NSColor.systemRed, .systemYellow, .systemGreen].enumerated() {
            let dot = Panel(frame: NSRect(x: 24 + i * 21, y: 22, width: 13, height: 13))
            dot.radius = 6.5
            dot.fill = color
            content.addSubview(dot)
        }
        label(
            content, "tv_title", "CLIVM Verify Lab • macOS AppKit", NSRect(x: 297, y: 17, width: 400, height: 26),
            size: 18, weight: .bold)
        let hud = Panel(frame: NSRect(x: 24, y: 58, width: 912, height: 50))
        hud.radius = 13
        hud.fill = .systemIndigo
        content.addSubview(hud)
        label(hud, "tv_last_action", "", NSRect(x: 18, y: 14, width: 870, height: 24), size: 16, weight: .semibold)
        labels["tv_last_action"]?.textColor = .white

        let counter = card(content, NSRect(x: 24, y: 126, width: 414, height: 132))
        label(counter, "tv_counter", "", NSRect(x: 20, y: 17, width: 370, height: 38), size: 26, weight: .bold)
        for (i, pair) in [("btn_inc1", "+1"), ("btn_inc5", "+5"), ("btn_zero", "Zero")].enumerated() {
            button(counter, pair.0, pair.1, NSRect(x: 17 + 128 * i, y: 64, width: 120, height: 48), accent: i == 0)
        }

        let form = card(content, NSRect(x: 24, y: 274, width: 414, height: 130))
        label(form, "tv_tasks_summary", "", NSRect(x: 20, y: 17, width: 360, height: 30), size: 21, weight: .bold)
        input.identifier = .init("input_task")
        input.placeholderString = "Type task name..."
        input.frame = NSRect(x: 20, y: 62, width: 247, height: 35)
        input.font = .systemFont(ofSize: 17)
        input.bezelStyle = .roundedBezel
        input.action = #selector(submit)
        input.target = self
        form.addSubview(input)
        button(form, "btn_submit", "Add Task", NSRect(x: 276, y: 57, width: 121, height: 47), accent: true)

        let settings = card(content, NSRect(x: 24, y: 420, width: 414, height: 176))
        label(settings, "", "Settings", NSRect(x: 20, y: 15, width: 370, height: 28), size: 21, weight: .bold)
        dark = button(settings, "switch_dark", "Dark Theme", NSRect(x: 20, y: 54, width: 178, height: 29), toggle: true)
        sync = button(settings, "switch_sync", "Auto Sync", NSRect(x: 217, y: 54, width: 175, height: 29), toggle: true)
        button(settings, "btn_inspector", "Open Inspector", NSRect(x: 17, y: 105, width: 380, height: 48))

        let items = card(content, NSRect(x: 456, y: 126, width: 480, height: 470))
        label(items, "tv_selected", "", NSRect(x: 20, y: 17, width: 440, height: 34), size: 21, weight: .bold)
        list.identifier = .init("scroll_list")
        list.frame = NSRect(x: 15, y: 61, width: 450, height: 384)
        list.clipsToBounds = true
        items.addSubview(list)
        for i in 1...16 {
            let row = button(list, String(format: "item_%02d", i), "Item #\(i)", .zero)
            if let row = row as? LabButton { rows.append(row) }
        }
        scrollbar.radius = 3
        scrollbar.fill = .tertiaryLabelColor
        list.addSubview(scrollbar)
        scroll(to: 0)

        modal.frame = content.bounds
        modal.fill = .black.withAlphaComponent(0.43)
        modal.identifier = .init("inspector_modal")
        modal.isHidden = true
        content.addSubview(modal)
        let sheet = card(modal, NSRect(x: 270, y: 175, width: 420, height: 270))
        label(
            sheet, "tv_inspector_title", "Inspector", NSRect(x: 26, y: 22, width: 360, height: 38), size: 25,
            weight: .bold)
        label(sheet, "tv_inspector_details", "", NSRect(x: 26, y: 77, width: 370, height: 106), size: 18)
        labels["tv_inspector_details"]?.maximumNumberOfLines = 4
        labels["tv_inspector_details"]?.lineBreakMode = .byWordWrapping
        button(
            sheet, "btn_close_inspector", "Close Inspector", NSRect(x: 22, y: 193, width: 376, height: 52), accent: true
        )
        pointer.frame = content.bounds
        content.addSubview(pointer)
    }

    func scroll(to value: CGFloat) {
        let height = CGFloat(rows.count * 64)
        let range = list.bounds.height
        offset = min(max(0, value), height - range)
        for (i, row) in rows.enumerated() {
            row.frame = NSRect(x: 0, y: CGFloat(64 * i) - offset, width: 432, height: 56)
        }
        scrollbar.frame = NSRect(x: 441, y: offset * range / height, width: 6, height: range * range / height)
        list.needsDisplay = true
    }

    func drag(from: CGPoint, to: CGPoint) async {
        let initial = offset
        let frames = animateInput ? 14 : 8
        for frame in 1...frames {
            let t = (1 - cos(.pi * CGFloat(frame) / CGFloat(frames))) / 2
            pointer.move(
                CGPoint(x: from.x + (to.x - from.x) * t, y: from.y + (to.y - from.y) * t), click: true, from: from)
            scroll(to: initial + (from.y - to.y) * t)
            try? await Task.sleep(for: .milliseconds(35))
        }
    }

    private func refresh() {
        let state = store.state
        window.appearance = NSAppearance(named: state.dark ? .darkAqua : .aqua)
        content.fill =
            state.dark
            ? NSColor(calibratedWhite: 0.10, alpha: 1)
            : NSColor(calibratedRed: 0.925, green: 0.935, blue: 0.96, alpha: 1)
        for card in cards {
            card.fill = state.dark ? NSColor(calibratedWhite: 0.16, alpha: 1) : .white
            card.needsDisplay = true
        }
        labels["tv_counter"]?.stringValue = "Counter: \(state.counter)"
        labels["tv_tasks_summary"]?.stringValue = "Tasks: \(state.tasks)"
        labels["tv_last_action"]?.stringValue = "Last: \(message)"
        labels["tv_selected"]?.stringValue = "Selected: \(state.selection)"
        labels["tv_inspector_details"]?.stringValue = state.summary
        dark.state = state.dark ? .on : .off
        sync.state = state.sync ? .on : .off
        for (i, row) in rows.enumerated() {
            let active = state.selected == i + 1
            row.selected = active
            row.needsDisplay = true
        }
        content.needsDisplay = true
    }

    func resetSession() {
        modal.isHidden = true
        input.stringValue = ""
        focused = false
        pressed = nil
        scroll(to: 0)
        message = "Ready"
        refresh()
    }

    @objc func submit() {
        let text = input.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        if text.isEmpty {
            message = "Enter a task name"
        } else {
            do {
                try store.add(text)
                input.stringValue = ""
                focused = false
                message = "Added \(text)"
            } catch { message = "Could not save task" }
        }
        refresh()
    }

    @objc private func command(_ sender: NSButton) {
        guard let id = sender.identifier?.rawValue else { return }
        message = sender.title
        do {
            switch id {
            case "btn_inc1": try store.update { $0.counter += 1 }
            case "btn_inc5": try store.update { $0.counter += 5 }
            case "btn_zero": try store.update { $0.counter = 0 }
            case "switch_dark": try store.update { $0.dark.toggle() }
            case "switch_sync": try store.update { $0.sync.toggle() }
            case "btn_submit":
                submit()
                return
            case "btn_inspector": modal.isHidden = false
            case "btn_close_inspector": modal.isHidden = true
            default:
                if let index = rows.firstIndex(where: { $0 === sender }) {
                    try store.update { $0.selected = index + 1 }
                }
            }
        } catch { message = "Could not save state" }
        refresh()
    }

    func png() throws -> Data {
        try renderPNG(content)
    }
}
