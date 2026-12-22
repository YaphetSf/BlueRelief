// swift-tools-version: 6.0
import PackageDescription

// BlueRelief's wire, once. Incandenza links it; nothing else speaks its /v1.
let package = Package(
    name: "BlueReliefClient",
    platforms: [.macOS("26.0"), .iOS("26.0")],
    products: [
        .library(name: "BlueReliefClient", targets: ["BlueReliefClient"]),
    ],
    targets: [
        .target(name: "BlueReliefClient"),
        .testTarget(name: "BlueReliefClientTests", dependencies: ["BlueReliefClient"]),
    ]
)
