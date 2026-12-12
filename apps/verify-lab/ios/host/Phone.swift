import AppKit

// One layout drives hit testing, the clipped WDA tree and the bitmap.
struct Element {
    let id: String
    let label: String
    let rect: CGRect
    var role = "Button"
    var value = ""
    var focused = false

    func xml(children: String = "") -> String {
        wdaElement(role, id, label, value, rect, enabled: role != "StaticText", focused: focused, children: children)
    }
}

final class Phone: NSView, WDASurface, FrameSource {
    override var isFlipped: Bool { true }
    let store: LabStore
    let list = CGRect(x: 16, y: 508, width: 398, height: 386)
    let rowHeight: CGFloat = 66
    private(set) var offset: CGFloat = 0
    private(set) var input = ""
    private(set) var focused = false
    private(set) var message = "Ready"
    private(set) var modal = false
    private(set) var sheetTime: TimeInterval = -.infinity
    private(set) var touchTime: TimeInterval = -.infinity
    private(set) var trail = [CGPoint]()
    private(set) var lastTap = ""
    var now: TimeInterval { ProcessInfo.processInfo.systemUptime }

    init(directory: URL) throws {
        store = try LabStore(directory: directory)
        super.init(frame: CGRect(x: 0, y: 0, width: 430, height: 932))
    }

    required init?(coder: NSCoder) { nil }

    var controls: [Element] {
        let s = store.state
        func text(_ id: String, _ label: String, _ rect: CGRect) -> Element {
            Element(id: id, label: label, rect: rect, role: "StaticText", value: label)
        }
        return [
            text("tv_title", "CLIVM Verify Lab • iOS", CGRect(x: 34, y: 72, width: 360, height: 32)),
            text("tv_last_action", "Last: \(message)", CGRect(x: 34, y: 105, width: 360, height: 23)),
            text("tv_counter", "Counter: \(s.counter)", CGRect(x: 32, y: 163, width: 144, height: 46)),
            Element(id: "btn_inc1", label: "+1", rect: CGRect(x: 184, y: 164, width: 64, height: 44)),
            Element(id: "btn_inc5", label: "+5", rect: CGRect(x: 256, y: 164, width: 64, height: 44)),
            Element(id: "btn_zero", label: "Zero", rect: CGRect(x: 328, y: 164, width: 72, height: 44)),
            text("tv_tasks_summary", "Tasks: \(s.tasks)", CGRect(x: 32, y: 241, width: 360, height: 28)),
            Element(id: "input_task", label: "Task name", rect: CGRect(x: 30, y: 277, width: 250, height: 44),
                    role: "TextField", value: input, focused: focused),
            Element(id: "btn_submit", label: "Add Task", rect: CGRect(x: 290, y: 277, width: 110, height: 44)),
            Element(id: "switch_dark", label: "Dark Theme", rect: CGRect(x: 151, y: 363, width: 51, height: 31),
                    role: "Switch", value: s.dark ? "1" : "0"),
            Element(id: "switch_sync", label: "Auto Sync", rect: CGRect(x: 349, y: 363, width: 51, height: 31),
                    role: "Switch", value: s.sync ? "1" : "0"),
            Element(id: "btn_inspector", label: "Open Inspector", rect: CGRect(x: 30, y: 407, width: 370, height: 42)),
            text("tv_selected", "Selected: \(s.selection)", CGRect(x: 26, y: 470, width: 370, height: 32)),
        ]
    }

    var rows: [Element] {
        (1...16).map { i in
            let y = list.minY + CGFloat(i - 1) * rowHeight - offset
            return Element(id: String(format: "item_%02d", i), label: "Item #\(i)",
                rect: CGRect(x: list.minX, y: y, width: list.width, height: rowHeight),
                value: i == store.state.selected ? "Selected" : "")
        }
    }

    var sheet: [Element] {
        let info = store.state.summary
        return [
            Element(id: "tv_inspector_title", label: "Inspector", rect: CGRect(x: 28, y: 641, width: 370, height: 42),
                    role: "StaticText", value: "Inspector"),
            Element(id: "tv_inspector_details", label: info, rect: CGRect(x: 28, y: 699, width: 370, height: 104),
                    role: "StaticText", value: info),
            Element(id: "btn_close_inspector", label: "Close Inspector", rect: CGRect(x: 24, y: 828, width: 382, height: 54)),
        ]
    }

    var visibleRows: [Element] { rows.filter { list.contains(CGPoint(x: $0.rect.midX, y: $0.rect.midY)) } }

    func source() -> String {
        let children: String
        if modal {
            children = wdaElement("Other", "inspector_modal", "Inspector", "", bounds,
                                  children: sheet.map { $0.xml() }.joined())
        } else {
            children = controls.map { $0.xml() }.joined()
                + wdaElement("ScrollView", "scroll_list", "Items", "", list,
                             children: visibleRows.map { $0.xml() }.joined())
        }
        return wdaElement("Application", "com.clivm.verifylab", "CLIVM Verify Lab", "", bounds, children: children)
    }

    private func submit() throws {
        let title = input.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !title.isEmpty else {
            message = "Enter a task name"
            return
        }
        try store.add(title)
        message = "Added \(title)"
        input = ""
        focused = false
    }

    private func inspect(_ show: Bool) {
        modal = show
        sheetTime = now
        message = show ? "Inspector opened" : "Inspector closed"
    }

    func tap(_ point: CGPoint) throws {
        trail = [point]
        touchTime = now
        focused = false
        let targets = modal ? sheet : (list.contains(point) ? visibleRows : controls)
        guard let target = targets.first(where: { $0.rect.contains(point) }) else { return }
        lastTap = target.id
        message = target.label
        switch target.id {
        case "btn_inc1": try store.update { $0.counter += 1 }
        case "btn_inc5": try store.update { $0.counter += 5 }
        case "btn_zero": try store.update { $0.counter = 0 }
        case "input_task": focused = true
        case "btn_submit": try submit()
        case "switch_dark": try store.update { $0.dark.toggle() }
        case "switch_sync": try store.update { $0.sync.toggle() }
        case "btn_inspector": inspect(true)
        case "btn_close_inspector": inspect(false)
        default:
            if target.id.hasPrefix("item_"), let i = Int(target.id.dropFirst(5)) {
                try store.update { $0.selected = i }
                message = "Selected \(target.label)"
            }
        }
    }

    func key(_ token: String) throws {
        switch token.lowercased() {
        case "escape", "back", "esc", "\u{1b}":
            if modal { inspect(false) }
            focused = false
        case "enter", "return", "\n", "\r":
            if !modal { try submit() }
        case "backspace", "\u{8}": input = String(input.dropLast())
        default:
            guard focused && !modal else { throw BridgeError.missingTarget }
            input += token
        }
    }

    func drag(_ from: CGPoint, _ to: CGPoint, duration: Double) async throws {
        guard !modal && list.contains(from) else { throw BridgeError.missingTarget }
        let start = offset
        let end = min(16 * rowHeight - list.height, max(0, start + from.y - to.y))
        lastTap = ""
        trail = [from]
        for i in 1...12 {
            let t = (1 - cos(.pi * CGFloat(i) / 12)) / 2
            offset = start + t * (end - start)
            trail.append(CGPoint(x: from.x + t * (to.x - from.x) + 30 * sin(.pi * t), y: from.y + t * (to.y - from.y)))
            touchTime = now
            try await Task.sleep(for: .seconds(min(0.8, max(0.15, duration)) / 12))
        }
    }

    func png() throws -> Data {
        needsDisplay = true
        return try renderPNG(self)
    }
}

@main
enum HostRunner {
    @MainActor static func main() throws {
        requireHeadlessApp()
        guard CommandLine.arguments.count == 3 else { throw BridgeError.malformed }
        let phone = try Phone(directory: URL(fileURLWithPath: CommandLine.arguments[1]))
        let window = NSWindow(contentRect: phone.bounds, styleMask: .borderless, backing: .buffered, defer: false)
        window.contentView = phone
        let recorder = Recorder(directory: URL(fileURLWithPath: CommandLine.arguments[2]))
        try recorder.start(phone)
        let server = try Loopback(variable: "CLIVM_WDA_PORT", defaultPort: 8100) { request in
            try await phone.handle(request)
        }
        // Finish any in-flight PNG before exiting and surface disk errors to the caller.
        signal(SIGTERM, SIG_IGN)
        let stop = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
        stop.setEventHandler {
            do {
                try recorder.stop()
                exit(0)
            } catch {
                NSLog("Cannot finish portrait recording: %@", String(describing: error))
                exit(1)
            }
        }
        stop.resume()
        withExtendedLifetime((window, server, recorder, stop)) { RunLoop.main.run() }
    }
}
