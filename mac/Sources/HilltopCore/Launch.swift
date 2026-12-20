import Foundation

/// Command-line options for the app itself.
///
/// - `--state DIR`: use DIR as the CLI state directory (exactly as `hilltop --state DIR`) and keep
///   the app's drafts and preferences in `DIR/mac-app`. Nothing else on the Mac is read or written.
/// - `--example`: open the labeled example on launch.
/// - `--helper PATH`: development override for the helper, honoured only outside an app bundle.
///   `HILLTOP_HELPER` in the environment works the same way.
public struct LaunchOptions: Equatable, Sendable {
    /// The website may request the same empty sheet as File > Open Invitation.
    /// There are no parameters, embedded files, remote URLs or automatic joins.
    public static func requestsInvitationPicker(_ url: URL) -> Bool {
        url.absoluteString == "hilltop://open-invitation"
    }

    public var state: URL?
    public var helperOverride: URL?
    public var openExample = false

    public init(state: URL? = nil, helperOverride: URL? = nil, openExample: Bool = false) {
        self.state = state
        self.helperOverride = helperOverride
        self.openExample = openExample
    }

    /// Parses `arguments` (without the executable). Unknown arguments, such as the ones AppKit
    /// and Xcode add, are ignored.
    public static func parse(_ arguments: [String], environment: [String: String] = [:]) -> LaunchOptions {
        var options = LaunchOptions()
        var i = 0
        func value(_ arg: String, _ name: String) -> String? {
            if arg.hasPrefix(name + "=") { return String(arg.dropFirst(name.count + 1)) }
            if arg == name, i + 1 < arguments.count { i += 1; return arguments[i] }
            return nil
        }
        while i < arguments.count {
            let arg = arguments[i]
            if let v = value(arg, "--state"), !v.isEmpty {
                options.state = URL(fileURLWithPath: v, isDirectory: true).standardizedFileURL
            } else if let v = value(arg, "--helper"), !v.isEmpty {
                options.helperOverride = URL(fileURLWithPath: v).standardizedFileURL
            } else if arg == "--example" {
                options.openExample = true
            }
            i += 1
        }
        if options.helperOverride == nil, let v = environment["HILLTOP_HELPER"], !v.isEmpty {
            options.helperOverride = URL(fileURLWithPath: v).standardizedFileURL
        }
        return options
    }

    /// The helper to run: `Contents/Helpers/hilltop` inside a bundle, the override otherwise,
    /// and finally a `hilltop` next to the executable (for `swift run`).
    public func helperURL(bundleURL: URL, executableURL: URL?) -> URL {
        if bundleURL.pathExtension == "app" {
            return bundleURL.appendingPathComponent("Contents/Helpers/hilltop")
        }
        if let helperOverride { return helperOverride }
        let dir = executableURL?.deletingLastPathComponent() ?? bundleURL
        return dir.appendingPathComponent("hilltop")
    }

    /// Where drafts and view preferences live. Separate from the service's own files.
    public func uiStateDirectory(applicationSupport: URL) -> URL {
        if let state { return state.appendingPathComponent("mac-app", isDirectory: true) }
        return applicationSupport.appendingPathComponent("Hilltop Family", isDirectory: true)
    }
}
