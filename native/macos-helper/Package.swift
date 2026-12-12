// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "clivm-macos-helper",
    platforms: [.macOS(.v13)],
    targets: [.executableTarget(name: "clivm-macos-helper")]
)
