import UIKit

final class VerifyLabViewController: UIViewController, UITextFieldDelegate {
    private var store: LabStore!
    private let header = UIView()
    private let counter = UIView()
    private let form = UIView()
    private let settings = UIView()
    private let hud = UILabel()
    private let count = UILabel()
    private let summary = UILabel()
    private let selected = UILabel()
    let input = UITextField()
    let list = UIScrollView()
    let modal = UIView()
    private let sheet = UIView()
    private let details = UILabel()
    private let dark = UISwitch()
    private let sync = UISwitch()
    private var rows = [UIButton]()
    private var message = "Ready"

    private func label(
        _ parent: UIView, _ id: String, _ text: String, size: CGFloat = 16,
        weight: UIFont.Weight = .semibold, using label: UILabel = UILabel()
    ) -> UILabel {
        label.text = text
        label.accessibilityIdentifier = id
        label.font = .systemFont(ofSize: size, weight: weight)
        label.adjustsFontSizeToFitWidth = true
        label.minimumScaleFactor = 0.7
        parent.addSubview(label)
        return label
    }

    private func button(
        _ parent: UIView, _ id: String, _ text: String, primary: Bool = false,
        action: @escaping () -> Void
    ) -> UIButton {
        var config: UIButton.Configuration = primary ? .filled() : .tinted()
        config.title = text
        config.cornerStyle = .medium
        config.contentInsets = .init(top: 4, leading: 6, bottom: 4, trailing: 6)
        let button = UIButton(configuration: config)
        button.addAction(UIAction { _ in action() }, for: .primaryActionTriggered)
        button.accessibilityIdentifier = id
        button.accessibilityLabel = text
        button.titleLabel?.adjustsFontSizeToFitWidth = true
        parent.addSubview(button)
        return button
    }

    override func viewDidLoad() {
        super.viewDidLoad()
        do {
            store = try LabStore(directory: URL.documentsDirectory)
        } catch {
            fatalError("Cannot initialize Verify Lab database: \(error)")
        }
        view.backgroundColor = .systemGroupedBackground
        view.tintColor = .systemIndigo
        for card in [header, counter, form, settings, sheet] {
            card.backgroundColor = .secondarySystemGroupedBackground
            card.layer.cornerRadius = 18
            card.layer.cornerCurve = .continuous
            if card !== sheet { view.addSubview(card) }
        }
        header.backgroundColor = .systemIndigo
        _ = label(header, "tv_title", "CLIVM Verify Lab • iOS", size: 23, weight: .bold)
        _ = label(header, "tv_last_action", "", size: 14, using: hud)
        for case let title as UILabel in header.subviews { title.textColor = .white }
        hud.textColor = UIColor.white.withAlphaComponent(0.88)
        _ = label(counter, "tv_counter", "", size: 19, weight: .bold, using: count)
        _ = button(counter, "btn_inc1", "+1", primary: true) { [weak self] in self?.change("+1") { $0.counter += 1 } }
        _ = button(counter, "btn_inc5", "+5") { [weak self] in self?.change("+5") { $0.counter += 5 } }
        _ = button(counter, "btn_zero", "Zero") { [weak self] in self?.change("Zero") { $0.counter = 0 } }

        _ = label(form, "tv_tasks_summary", "", using: summary)
        input.placeholder = "Type task name..."
        input.accessibilityLabel = "Task name"
        input.accessibilityIdentifier = "input_task"
        input.borderStyle = .roundedRect
        input.returnKeyType = .done
        input.delegate = self
        input.autocorrectionType = .no
        form.addSubview(input)
        _ = button(form, "btn_submit", "Add Task", primary: true) { [weak self] in self?.submit() }

        for (toggle, id, title) in [(dark, "switch_dark", "Dark Theme"), (sync, "switch_sync", "Auto Sync")] {
            // The adjacent switch already exposes this label to WDA.
            label(settings, "", title, size: 14).isAccessibilityElement = false
            toggle.accessibilityIdentifier = id
            toggle.accessibilityLabel = title
            toggle.sizeToFit()
            toggle.onTintColor = .systemTeal
            toggle.addTarget(self, action: #selector(toggled(_:)), for: .valueChanged)
            settings.addSubview(toggle)
        }
        _ = button(settings, "btn_inspector", "Open Inspector") { [weak self] in self?.inspect(true) }
        _ = label(view, "tv_selected", "", using: selected)
        list.accessibilityIdentifier = "scroll_list"
        list.accessibilityLabel = "Items"
        list.contentInsetAdjustmentBehavior = .never
        list.layer.cornerRadius = 14
        view.addSubview(list)
        for number in 1...16 {
            let row = button(list, String(format: "item_%02d", number), "Item #\(number)") { [weak self] in
                self?.change("Selected Item #\(number)") { $0.selected = number }
            }
            row.contentHorizontalAlignment = .leading
            row.configuration?.contentInsets.leading = 18
            rows.append(row)
        }

        modal.accessibilityIdentifier = "inspector_modal"
        modal.accessibilityLabel = "Inspector"
        modal.accessibilityViewIsModal = true
        modal.backgroundColor = UIColor.black.withAlphaComponent(0.42)
        modal.isHidden = true
        view.addSubview(modal)
        modal.addSubview(sheet)
        _ = label(sheet, "tv_inspector_title", "Inspector", size: 24, weight: .bold)
        _ = label(sheet, "tv_inspector_details", "", weight: .medium, using: details)
        details.numberOfLines = 0
        _ = button(sheet, "btn_close_inspector", "Close Inspector", primary: true) { [weak self] in self?.inspect(false)
        }
        refresh()
    }

    override func viewDidLayoutSubviews() {
        super.viewDidLayoutSubviews()
        let safe = view.bounds.inset(by: view.safeAreaInsets)
        let w = safe.width - 28
        var y = safe.minY + 6
        func place(_ card: UIView, _ h: CGFloat) {
            card.frame = CGRect(x: safe.minX + 14, y: y, width: w, height: h)
            y += h + 10
        }
        place(header, 76)
        header.subviews[0].frame = CGRect(x: 16, y: 10, width: w - 32, height: 30)
        hud.frame = CGRect(x: 16, y: 42, width: w - 32, height: 22)
        place(counter, 66)
        let buttonWidth = min(70, (w - 132) / 3)
        count.frame = CGRect(x: 14, y: 9, width: w - 3 * buttonWidth - 36, height: 48)
        for (index, button) in counter.subviews.dropFirst().enumerated() {
            button.frame = CGRect(
                x: w - 10 - CGFloat(3 - index) * buttonWidth, y: 12, width: buttonWidth - 5, height: 42)
        }
        place(form, 98)
        summary.frame = CGRect(x: 14, y: 8, width: w - 28, height: 26)
        input.frame = CGRect(x: 12, y: 42, width: w - 135, height: 42)
        form.subviews.last?.frame = CGRect(x: w - 115, y: 42, width: 103, height: 42)
        place(settings, 104)
        for index in 0...1 {
            let x = CGFloat(index) * w / 2
            settings.subviews[index * 2].frame = CGRect(x: x + 12, y: 10, width: w / 2 - 78, height: 32)
            settings.subviews[index * 2 + 1].frame.origin = CGPoint(x: x + w / 2 - 62, y: 10)
        }
        settings.subviews.last?.frame = CGRect(x: 12, y: 52, width: w - 24, height: 40)
        place(selected, 22)
        place(list, max(64, safe.maxY - y - 5))
        for (index, row) in rows.enumerated() {
            row.frame = CGRect(x: 0, y: index * 66, width: Int(w), height: 60)
        }
        list.contentSize = CGSize(width: w, height: CGFloat(rows.count * 66))
        modal.frame = view.bounds
        sheet.bounds = CGRect(x: 0, y: 0, width: w - 12, height: 230)
        sheet.center = CGPoint(x: view.bounds.midX, y: view.bounds.midY)
        sheet.subviews[0].frame = CGRect(x: 20, y: 18, width: w - 52, height: 34)
        details.frame = CGRect(x: 20, y: 54, width: w - 52, height: 96)
        sheet.subviews.last?.frame = CGRect(x: 20, y: 162, width: w - 52, height: 48)
    }

    private func change(_ action: String, _ mutate: (inout LabState) -> Void) {
        do {
            try store.update(mutate)
            message = action
        } catch { message = "Could not save state" }
        refresh()
    }

    private func refresh() {
        let state = store.state
        overrideUserInterfaceStyle = state.dark ? .dark : .light
        hud.text = "Last: \(message)"
        count.text = "Counter: \(state.counter)"
        summary.text = "Tasks: \(state.tasks)"
        selected.text = "Selected: \(state.selection)"
        details.text = state.summary
        dark.isOn = state.dark
        sync.isOn = state.sync
        for (index, row) in rows.enumerated() {
            let active = state.selected == index + 1
            row.configuration?.baseBackgroundColor = active ? .systemTeal : .secondarySystemGroupedBackground
            row.configuration?.background.backgroundColor = active ? .systemTeal : .secondarySystemGroupedBackground
            row.configuration?.baseForegroundColor = active ? .white : .label
            row.configuration?.image = UIImage(systemName: active ? "checkmark.circle.fill" : "circle")
            row.configuration?.imagePadding = 12
            row.accessibilityValue = active ? "Selected" : ""
        }
    }

    @objc private func toggled(_ toggle: UISwitch) {
        let title = toggle === dark ? "Dark Theme" : "Auto Sync"
        let on = toggle.isOn
        let action = title + (on ? " on" : " off")
        if toggle === dark {
            UIView.transition(with: view, duration: 0.32, options: [.transitionCrossDissolve, .allowUserInteraction]) {
                self.change(action) { $0.dark = on }
            }
        } else {
            change(action) { $0.sync = on }
        }
    }

    func textFieldShouldReturn(_ textField: UITextField) -> Bool {
        submit()
        return false
    }

    func submit() {
        let title = (input.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if title.isEmpty {
            message = "Enter a task name"
        } else {
            do {
                try store.add(title)
                input.text = ""
                input.resignFirstResponder()
                message = "Added \(title)"
            } catch { message = "Could not save task" }
        }
        refresh()
    }

    func inspect(_ show: Bool) {
        view.endEditing(true)
        modal.isHidden = !show
        message = show ? "Inspector opened" : "Inspector closed"
        refresh()
        if show {
            modal.alpha = 0
            sheet.transform = CGAffineTransform(translationX: 0, y: 40)
            UIView.animate(withDuration: 0.25) {
                self.modal.alpha = 1
                self.sheet.transform = .identity
            }
        }
    }

    override var keyCommands: [UIKeyCommand]? {
        [UIKeyCommand(input: UIKeyCommand.inputEscape, modifierFlags: [], action: #selector(back))]
    }

    @objc func back() {
        if !modal.isHidden { inspect(false) } else { view.endEditing(true) }
    }
}
