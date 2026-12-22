// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "clivm-macos-encoder",
    platforms: [.macOS(.v14)],
    targets: [.executableTarget(name: "clivm-macos-encoder")],
    swiftLanguageModes: [.v5]
)
