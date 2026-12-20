import XCTest
@testable import HilltopCore

final class ModelTests: XCTestCase {
    func testDecodesServiceShapes() throws {
        let view = #"{"id":"abc","status":"connected","local":{"owner":"Robin","agent":"Wren"},"peer":{"owner":"Sam","agent":"Finch"},"queued":2,"messages":5,"next":"Send"}"#
        let chat = try JSONDecoder().decode(ChatView.self, from: Data(view.utf8))
        XCTAssertEqual(chat.phase, .connected)
        XCTAssertEqual(chat.peer.agent, "Finch")
        XCTAssertEqual(chat.queued, 2)

        let message = #"{"id":"m1","author":"agent","owner":"Sam","name":"Finch","body":"Hi","reply_to":"m0","time":1700000000,"outgoing":false,"sent":false,"arrived":false,"canceled":false}"#
        let m = try JSONDecoder().decode(Message.self, from: Data(message.utf8))
        XCTAssertEqual(m.replyTo, "m0")
        XCTAssertTrue(m.isAgent)

        // reply_to is omitted when empty; tolerate it.
        let bare = #"{"id":"m2","author":"user","body":"Yo","time":1}"#
        XCTAssertNil(try JSONDecoder().decode(Message.self, from: Data(bare.utf8)).replyTo)

        let demo = "{\"chat\":\(view),\"messages\":[\(message)]}"
        XCTAssertEqual(try JSONDecoder().decode(DemoResult.self, from: Data(demo.utf8)).messages.count, 1)

        let preview = #"{"id":"abc","inviter":{"owner":"Sam","agent":"Finch"},"expires":1700000000,"next":"Accept"}"#
        XCTAssertEqual(try JSONDecoder().decode(InvitationPreview.self, from: Data(preview.utf8)).inviter.owner, "Sam")
    }

    func testUnknownStatusIsTolerated() throws {
        let chat = ChatView(id: "x", status: "something_new", local: .init(owner: "a", agent: "b"), peer: .init(owner: "", agent: ""))
        XCTAssertEqual(chat.phase, .unknown)
        XCTAssertTrue(chat.phase.isLive)
    }
}

final class PresentationTests: XCTestCase {
    func message(outgoing: Bool, agent: Bool, sent: Bool = false, arrived: Bool = false, canceled: Bool = false) -> Message {
        Message(id: UUID().uuidString, author: agent ? "agent" : "user", owner: outgoing ? "Robin" : "Sam",
                name: agent ? (outgoing ? "Wren" : "Finch") : (outgoing ? "Robin" : "Sam"),
                body: "x", time: 0, outgoing: outgoing, sent: sent, arrived: arrived, canceled: canceled)
    }

    func testFourDistinctSpeakers() {
        XCTAssertEqual(Speaker(message(outgoing: true, agent: false)), .me)
        XCTAssertEqual(Speaker(message(outgoing: true, agent: true)), .myAgent)
        XCTAssertEqual(Speaker(message(outgoing: false, agent: false)), .them)
        XCTAssertEqual(Speaker(message(outgoing: false, agent: true)), .theirAgent)
        XCTAssertEqual(Presentation.authorLabel(message(outgoing: true, agent: false)), "You")
        XCTAssertEqual(Presentation.authorLabel(message(outgoing: true, agent: true)), "Wren · Your agent")
        XCTAssertEqual(Presentation.authorLabel(message(outgoing: false, agent: true)), "Finch · Sam’s agent")
        XCTAssertEqual(Presentation.authorLabel(message(outgoing: false, agent: false)), "Sam")
    }

    func testReceiptsNeverClaimRead() {
        XCTAssertNil(Presentation.receipt(message(outgoing: false, agent: false)))
        XCTAssertEqual(Presentation.receipt(message(outgoing: true, agent: false)), "Waiting to send")
        XCTAssertEqual(Presentation.receipt(message(outgoing: true, agent: false, sent: true)), "Sent")
        XCTAssertEqual(Presentation.receipt(message(outgoing: true, agent: false, sent: true, arrived: true)), "Delivered")
        XCTAssertEqual(Presentation.receipt(message(outgoing: true, agent: false, canceled: true)), "Not sent")
        XCTAssertEqual(Presentation.receipt(message(outgoing: true, agent: false, sent: true, canceled: true)), "Delivery unknown")
        for state in [(false, false), (true, false), (true, true)] {
            let m = message(outgoing: true, agent: false, sent: state.0, arrived: state.1)
            XCTAssertFalse((Presentation.receipt(m) ?? "").lowercased().contains("read"))
        }
        XCTAssertTrue(Presentation.receiptHelp(message(outgoing: true, agent: false, arrived: true))!.contains("doesn't mean"))
    }

    func testGroupingAndWords() {
        var a = message(outgoing: false, agent: true); a.time = 0
        var b = message(outgoing: false, agent: true); b.time = 60
        var c = message(outgoing: true, agent: false); c.time = 70
        var d = message(outgoing: true, agent: false); d.time = 1000
        XCTAssertEqual(Presentation.groups([a, b, c, d]).map(\.count), [2, 1, 1])
        XCTAssertEqual(Presentation.displayWords("amber brook\ncedar"), "amber · brook · cedar")
        XCTAssertEqual(Presentation.initials("robin hill"), "RH")
        XCTAssertEqual(Presentation.initials(""), "?")
    }

    func testTitles() {
        let pending = ChatView(id: "1", status: "waiting_for_peer", local: .init(owner: "Robin", agent: "Wren"), peer: .init(owner: "", agent: ""))
        XCTAssertEqual(Presentation.title(pending), "Invitation from Wren")
        let live = ChatView(id: "1", status: "connected", local: .init(owner: "Robin", agent: "Wren"), peer: .init(owner: "Sam", agent: "Finch"))
        XCTAssertEqual(Presentation.title(live), "Wren & Finch")
        XCTAssertEqual(Presentation.subtitle(live), "You and Sam are here too")
    }
}

final class LaunchOptionsTests: XCTestCase {
    func testWebsiteOnlyOpensAnEmptyInvitationSheet() throws {
        let url = try XCTUnwrap(URL(string: "hilltop://open-invitation"))
        XCTAssertTrue(LaunchOptions.requestsInvitationPicker(url))
        let fragment = try XCTUnwrap(URL(string: url.absoluteString + "#" + UUID().uuidString))
        XCTAssertFalse(LaunchOptions.requestsInvitationPicker(fragment))
        for other in ["hilltop://accept", "hilltop://open-invitation?file=test",
                      "hilltop://open-invitation/other", "https://hilltop.opentangle.com/invite/"] {
            XCTAssertFalse(LaunchOptions.requestsInvitationPicker(try XCTUnwrap(URL(string: other))))
        }
    }

    func testParsesOptionsAndIgnoresUnknown() {
        let o = LaunchOptions.parse(["-NSDocumentRevisionsDebugMode", "YES", "--state", "/tmp/a", "--example", "--helper=/tmp/h"])
        XCTAssertEqual(o.state?.path, "/tmp/a")
        XCTAssertEqual(o.helperOverride?.path, "/tmp/h")
        XCTAssertTrue(o.openExample)
        XCTAssertEqual(LaunchOptions.parse([]), LaunchOptions())
        XCTAssertEqual(LaunchOptions.parse([], environment: ["HILLTOP_HELPER": "/x/hilltop"]).helperOverride?.path, "/x/hilltop")
    }

    func testHelperLocation() {
        let o = LaunchOptions(helperOverride: URL(fileURLWithPath: "/dev/hilltop"))
        // Inside a bundle the override is ignored: the app always runs its own matching helper.
        XCTAssertEqual(o.helperURL(bundleURL: URL(fileURLWithPath: "/Applications/Hilltop.app"), executableURL: nil).path,
                       "/Applications/Hilltop.app/Contents/Helpers/hilltop")
        XCTAssertEqual(o.helperURL(bundleURL: URL(fileURLWithPath: "/build"), executableURL: nil).path, "/dev/hilltop")
        XCTAssertEqual(LaunchOptions().helperURL(bundleURL: URL(fileURLWithPath: "/build"),
                                                 executableURL: URL(fileURLWithPath: "/build/debug/Hilltop")).path,
                       "/build/debug/hilltop")
    }

    func testUIStateFollowsStateDirectory() {
        let support = URL(fileURLWithPath: "/Users/x/Library/Application Support")
        XCTAssertEqual(LaunchOptions().uiStateDirectory(applicationSupport: support).lastPathComponent, "Hilltop Family")
        XCTAssertEqual(LaunchOptions(state: URL(fileURLWithPath: "/tmp/s")).uiStateDirectory(applicationSupport: support).path,
                       "/tmp/s/mac-app")
    }
}

final class UIStateStoreTests: XCTestCase {
    func testRoundTripIsPrivate() throws {
        let root = try makeTempDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let store = UIStateStore(directory: root.appendingPathComponent("fresh/mac-app"))
        XCTAssertEqual(store.load(), UIState())
        try store.save(UIState(drafts: ["c1": "half a thought"], selected: "c1"))
        XCTAssertEqual(store.load().drafts["c1"], "half a thought")
        XCTAssertEqual(store.load().selected, "c1")
        let fm = FileManager.default
        XCTAssertEqual((try fm.attributesOfItem(atPath: store.file.path)[.posixPermissions] as? NSNumber)?.intValue, 0o600)
        XCTAssertEqual((try fm.attributesOfItem(atPath: store.directory.path)[.posixPermissions] as? NSNumber)?.intValue, 0o700)
        // A fresh --state parent is private too, so the helper accepts it.
        XCTAssertEqual((try fm.attributesOfItem(atPath: root.appendingPathComponent("fresh").path)[.posixPermissions] as? NSNumber)?.intValue, 0o700)
        // No temporary files left behind.
        XCTAssertEqual(try fm.contentsOfDirectory(atPath: store.directory.path), ["ui.json"])
    }

    func testCorruptFileFallsBackToEmpty() throws {
        let root = try makeTempDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let store = UIStateStore(directory: root)
        try Data("not json".utf8).write(to: store.file)
        XCTAssertEqual(store.load(), UIState())
    }

    func testFailedExportPreservesDestination() throws {
        let root = try makeTempDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let destination = root.appendingPathComponent("saved")
        try Data("old".utf8).write(to: destination)
        XCTAssertThrowsError(try PrivateFileExport.move(root.appendingPathComponent("missing"), to: destination))
        XCTAssertEqual(try String(contentsOf: destination, encoding: .utf8), "old")
    }

    func testPrivateExportReplacesAndRestrictsMode() throws {
        let root = try makeTempDirectory()
        defer { try? FileManager.default.removeItem(at: root) }
        let source = root.appendingPathComponent("a")
        let dest = root.appendingPathComponent("b")
        FileManager.default.createFile(atPath: source.path, contents: Data("x".utf8), attributes: [.posixPermissions: 0o644])
        FileManager.default.createFile(atPath: dest.path, contents: Data("old".utf8))
        try PrivateFileExport.move(source, to: dest)
        XCTAssertEqual(try String(contentsOf: dest, encoding: .utf8), "x")
        XCTAssertFalse(FileManager.default.fileExists(atPath: source.path))
        XCTAssertEqual((try FileManager.default.attributesOfItem(atPath: dest.path)[.posixPermissions] as? NSNumber)?.intValue, 0o600)
    }
}
