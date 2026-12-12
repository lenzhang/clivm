// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "clivm-vz-runner",
    platforms: [.macOS(.v14)],
    targets: [.executableTarget(name: "clivm-vz-runner")]
)
