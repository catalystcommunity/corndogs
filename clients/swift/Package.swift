// swift-tools-version:5.9
// Transport manifest. Keep the PeerTLS target when updating csilgen.
// SwiftPM derives a published version from the package's git tag, so the version
// above is informational only.
import PackageDescription
import Foundation

let buildTLS = ProcessInfo.processInfo.environment["CORNDOGS_BUILD_TLS"] == "1"

let package = Package(
  name: "corndogs",
  products: [
    .library(name: "corndogs", targets: ["Corndogs"])
  ],
  targets: [
    .target(name: "PeerTLS", linkerSettings: [.linkedLibrary("ssl"), .linkedLibrary("crypto")]),
    .target(name: "Corndogs", dependencies: buildTLS ? ["PeerTLS"] : [])
  ]
)
