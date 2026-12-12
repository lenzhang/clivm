import UIKit

@main
final class AppDelegate: UIResponder, UIApplicationDelegate {
    weak var lab: VerifyLabViewController?
    #if DEBUG
    private var server: Loopback?
    #endif

    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions options: [UIApplication.LaunchOptionsKey: Any]?
    ) -> Bool {
        #if DEBUG
        do {
            server = try Loopback(variable: "CLIVM_WDA_PORT", defaultPort: 8100) { [weak self] request in
                guard let lab = self?.lab, lab.view.window != nil else { throw BridgeError.unavailable }
                return try await lab.handle(request)
            }
        } catch {
            NSLog("Cannot start WDA: %@", String(describing: error))
            return false
        }
        #endif
        return true
    }

    func application(
        _ application: UIApplication, configurationForConnecting session: UISceneSession,
        options: UIScene.ConnectionOptions
    ) -> UISceneConfiguration {
        let configuration = UISceneConfiguration(name: nil, sessionRole: session.role)
        configuration.delegateClass = SceneDelegate.self
        return configuration
    }
}

final class SceneDelegate: UIResponder, UIWindowSceneDelegate {
    var window: UIWindow?

    func scene(_ scene: UIScene, willConnectTo session: UISceneSession, options: UIScene.ConnectionOptions) {
        guard let scene = scene as? UIWindowScene else { return }
        let window = LabWindow(windowScene: scene)
        let lab = VerifyLabViewController()
        window.rootViewController = lab
        window.addSubview(window.overlay)
        self.window = window
        (UIApplication.shared.delegate as? AppDelegate)?.lab = lab
        window.makeKeyAndVisible()
        window.bringSubviewToFront(window.overlay)
    }
}

final class LabWindow: UIWindow {
    let overlay = TouchOverlayView()

    override func layoutSubviews() {
        super.layoutSubviews()
        overlay.frame = bounds
    }

    override func sendEvent(_ event: UIEvent) {
        if let touch = event.allTouches?.first {
            let point = touch.location(in: self)
            switch touch.phase {
            case .began: overlay.trace(point)
            case .moved: overlay.trace(point, from: touch.previousLocation(in: self))
            default: break
            }
        }
        super.sendEvent(event)
    }
}

final class TouchOverlayView: UIView {
    init() {
        super.init(frame: .zero)
        isUserInteractionEnabled = false
        accessibilityElementsHidden = true
    }

    required init?(coder: NSCoder) { nil }

    func trace(_ point: CGPoint, from start: CGPoint? = nil) {
        let mark = UIView(frame: bounds)
        let stroke = CAShapeLayer()
        let path = UIBezierPath()
        if let start {
            path.move(to: start)
            path.addQuadCurve(
                to: point, controlPoint: CGPoint(x: (start.x + point.x) / 2 + 2, y: (start.y + point.y) / 2))
        }
        path.append(UIBezierPath(ovalIn: CGRect(x: point.x - 11, y: point.y - 11, width: 22, height: 22)))
        stroke.path = path.cgPath
        stroke.strokeColor = UIColor.cyan.cgColor
        stroke.fillColor = UIColor.systemPink.withAlphaComponent(0.65).cgColor
        stroke.lineWidth = 4
        stroke.lineCap = .round
        stroke.shadowColor = UIColor.cyan.cgColor
        stroke.shadowOpacity = 1
        stroke.shadowRadius = 7
        stroke.shadowOffset = .zero
        mark.layer.addSublayer(stroke)
        addSubview(mark)
        UIView.animate(withDuration: 0.45, delay: 0, options: .curveEaseIn) {
            mark.alpha = 0
        } completion: { _ in
            mark.removeFromSuperview()
        }
    }
}
