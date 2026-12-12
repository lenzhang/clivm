import AppKit

extension Phone {
    private var night: Bool { store.state.dark }
    private var ink: NSColor { night ? .white : .black }
    private var card: NSColor { night ? NSColor(white: 0.12, alpha: 1) : .white }
    private var accent: NSColor { NSColor(srgbRed: 0.32, green: 0.30, blue: 0.86, alpha: 1) }
    private var tint: NSColor { night ? NSColor(srgbRed: 0.65, green: 0.64, blue: 1, alpha: 1) : accent }

    private func fill(_ r: CGRect, _ color: NSColor, radius: CGFloat = 0) {
        color.setFill()
        NSBezierPath(roundedRect: r, xRadius: radius, yRadius: radius).fill()
    }

    @discardableResult
    private func text(_ string: String, _ rect: CGRect, _ size: CGFloat, _ weight: NSFont.Weight = .semibold,
                      color: NSColor? = nil, center: Bool = false) -> CGFloat {
        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: size, weight: weight), .foregroundColor: color ?? ink,
        ]
        let extent = string.size(withAttributes: attrs)
        let x = center ? rect.midX - extent.width / 2 : rect.minX
        string.draw(at: CGPoint(x: x.rounded(), y: (rect.midY - extent.height / 2).rounded()), withAttributes: attrs)
        return extent.width
    }

    private func symbol(_ name: String, _ r: CGRect, color: NSColor) {
        let config = NSImage.SymbolConfiguration(paletteColors: [color])
        let image = NSImage(systemSymbolName: name, accessibilityDescription: nil)?.withSymbolConfiguration(config)
        image?.draw(in: r, from: .zero, operation: .sourceOver, fraction: 1, respectFlipped: true, hints: nil)
    }

    private func statusBar() {
        text("9:41", CGRect(x: 49, y: 16, width: 48, height: 28), 17, .bold)
        fill(CGRect(x: 152, y: 11, width: 126, height: 37), .black, radius: 19)
        for i in 0...3 {
            fill(CGRect(x: 299 + i * 5, y: 33 - i * 3, width: 4, height: 5 + i * 3), ink, radius: 1)
        }
        symbol("wifi", CGRect(x: 323, y: 22, width: 20, height: 16), color: ink)
        symbol("battery.100percent", CGRect(x: 348, y: 22, width: 30, height: 16), color: ink)
    }

    private func control(_ element: Element) {
        let r = element.rect
        let label = element.label
        switch element.id {
        case "tv_title": text(label, r, 23, .bold, color: .white)
        case "tv_last_action": text(label, r, 15, .medium, color: .white.withAlphaComponent(0.9))
        case "tv_counter", "tv_tasks_summary": text(label, r, 20, .bold)
        case "tv_selected": text(label, r, 17)
        case "input_task":
            fill(r, ink.withAlphaComponent(0.06), radius: 11)
            if focused {
                tint.setStroke()
                let outline = NSBezierPath(roundedRect: r, xRadius: 11, yRadius: 11)
                outline.lineWidth = 2
                outline.stroke()
            }
            let width = text(input.isEmpty ? "Type task name…" : input, r.insetBy(dx: 12, dy: 0), 16, .regular,
                             color: input.isEmpty ? ink.withAlphaComponent(0.48) : ink)
            if focused {
                fill(CGRect(x: r.minX + 12 + (input.isEmpty ? 0 : width), y: r.minY + 11, width: 2, height: 22), tint)
            }
        case "switch_dark", "switch_sync":
            let on = element.value == "1"
            text(label, r.offsetBy(dx: -119, dy: 0), 16, .medium)
            fill(r, on ? .systemGreen : ink.withAlphaComponent(0.16), radius: 16)
            let progress = lastTap == element.id ? min(1, (now - touchTime) / 0.22) : 1
            let x = r.minX + 3 + 20 * (on ? progress : 1 - progress)
            fill(CGRect(x: x, y: r.minY + 3, width: 25, height: 25), .white, radius: 13)
        case "tv_inspector_title": text(label, r, 28, .bold)
        case "tv_inspector_details":
            for (i, line) in label.split(separator: "\n").enumerated() {
                text(String(line), r.offsetBy(dx: 0, dy: CGFloat(i - 1) * 36), 19, .medium)
            }
        default:
            let primary = ["btn_inc1", "btn_submit", "btn_close_inspector"].contains(element.id)
            fill(r, primary ? accent : tint.withAlphaComponent(0.14), radius: 12)
            text(label, r, 17, color: primary ? .white : tint, center: true)
        }
    }

    private func drawList() {
        NSGraphicsContext.saveGraphicsState()
        NSBezierPath(roundedRect: list, xRadius: 18, yRadius: 18).addClip()
        for row in rows where list.intersects(row.rect) {
            let r = row.rect
            let active = !row.value.isEmpty
            fill(r, active ? NSColor(srgbRed: 0, green: 0.46, blue: 0.5, alpha: 1) : card)
            symbol(active ? "checkmark.circle" : "circle",
                   CGRect(x: r.minX + 18, y: r.midY - 12, width: 24, height: 24),
                   color: active ? .white : ink.withAlphaComponent(0.32))
            text(row.label, r.offsetBy(dx: 56, dy: 0), 18, .medium, color: active ? .white : ink)
            fill(CGRect(x: r.minX + 56, y: r.maxY - 1, width: r.width - 56, height: 1), ink.withAlphaComponent(0.10))
        }
        let ratio = list.height / (16 * rowHeight)
        fill(CGRect(x: list.maxX - 6, y: list.minY + offset * ratio, width: 4, height: list.height * ratio),
             ink.withAlphaComponent(0.22), radius: 2)
        NSGraphicsContext.restoreGraphicsState()
    }

    private func drawSheet() {
        let t = min(1, (now - sheetTime) / 0.36)
        let shown = modal ? 1 - pow(1 - t, 3) : pow(1 - t, 3)
        guard shown > 0 else { return }
        fill(bounds, .black.withAlphaComponent(0.52 * shown))
        NSGraphicsContext.saveGraphicsState()
        let transform = NSAffineTransform()
        transform.translateX(by: 0, yBy: 330 * (1 - shown))
        transform.concat()
        fill(CGRect(x: 0, y: 608, width: 430, height: 364), card, radius: 28)
        fill(CGRect(x: 190, y: 620, width: 50, height: 5), ink.withAlphaComponent(0.24), radius: 3)
        for element in sheet { control(element) }
        NSGraphicsContext.restoreGraphicsState()
    }

    private func drawTouch() {
        let t = (now - touchTime) / 0.48
        guard t < 1, let point = trail.last else { return }
        let path = NSBezierPath()
        path.move(to: trail[0])
        for p in trail.dropFirst() { path.line(to: p) }
        path.lineWidth = 6
        path.lineCapStyle = .round
        NSColor.systemTeal.withAlphaComponent(0.9 * (1 - t)).setStroke()
        path.stroke()
        let radius = 12 + t * 24
        let ring = NSBezierPath(ovalIn: CGRect(x: point.x - radius, y: point.y - radius,
                                               width: 2 * radius, height: 2 * radius))
        NSColor.systemPink.withAlphaComponent(0.48 * (1 - t)).setFill()
        ring.fill()
        ring.lineWidth = 3
        ring.stroke()
    }

    override func draw(_ dirtyRect: NSRect) {
        fill(bounds, night ? .black : NSColor(srgbRed: 0.94, green: 0.94, blue: 0.97, alpha: 1))
        statusBar()
        fill(CGRect(x: 16, y: 60, width: 398, height: 80), accent, radius: 20)
        for (y, height) in [(152, 68), (232, 104), (348, 114)] {
            fill(CGRect(x: 16, y: y, width: 398, height: height), card, radius: 18)
        }
        for element in controls { control(element) }
        drawList()
        drawSheet()
        fill(CGRect(x: 143, y: 916, width: 144, height: 5), ink, radius: 3)
        drawTouch()
    }
}
