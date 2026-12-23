// swift-tools-version:5.9
import PackageDescription

let package = Package(
  name: "FirebaseAppleSmoke",
  platforms: [.macOS(.v13)],
  dependencies: [
    .package(url: "https://github.com/firebase/firebase-ios-sdk", exact: "13.3.0")
  ],
  targets: [
    .testTarget(
      name: "SmokeTests",
      dependencies: [.product(name: "FirebaseFirestore", package: "firebase-ios-sdk")])
  ]
)
