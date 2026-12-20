// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "clivm-macos-helper",
    platforms: [.macOS(.v14)],
    targets: [
        .executableTarget(
            name: "clivm-macos-helper",
            linkerSettings: [.linkedLibrary("sqlite3")]
        ),
    ],
    swiftLanguageModes: [.v5]
)
