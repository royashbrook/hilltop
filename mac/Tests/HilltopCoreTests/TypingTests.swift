import XCTest
@testable import HilltopCore

final class TypingTests: XCTestCase {
    private func chat(_ extra: String, status: String = "connected") throws -> ChatView {
        let json = #"{"id":"abc","status":"\#(status)","local":{"owner":"Robin","agent":"Wren"},"peer":{"owner":"Sam","agent":"Finch"},"queued":0,"messages":0,"next":""\#(extra)}"#
        return try JSONDecoder().decode(ChatView.self, from: Data(json.utf8))
    }

    func testOlderHelperOutputHasNoSignal() throws {
        let old = try chat("")
        XCTAssertNil(old.supportsTyping)
        XCTAssertTrue(old.liveTyping().isEmpty)
    }

    func testSignalIsLiveOnlyUntilItsEnd() throws {
        let c = try chat(#","supportsTyping":true,"typing":[{"participant":"p:agent","name":"Finch","role":"agent","until":1000}]"#)
        XCTAssertEqual(c.supportsTyping, true)
        XCTAssertEqual(c.liveTyping(at: Date(timeIntervalSince1970: 999)).map(\.name), ["Finch"])
        // The helper reports only on a change, so the app must let a signal run out by itself.
        XCTAssertTrue(c.liveTyping(at: Date(timeIntervalSince1970: 1000)).isEmpty)
        XCTAssertTrue(c.liveTyping(at: Date(timeIntervalSince1970: 5000)).isEmpty)
    }

    func testClosedChatShowsNoSignal() throws {
        let c = try chat(#","typing":[{"participant":"p:agent","name":"Finch","role":"agent","until":1000}]"#, status: "disconnected")
        XCTAssertTrue(c.liveTyping(at: Date(timeIntervalSince1970: 1)).isEmpty)
    }

    func testLabels() {
        let finch = TypingSignal(participant: "p:agent", name: "Finch", role: .agent, until: 1)
        let sam = TypingSignal(participant: "p:user", name: "Sam", role: .user, until: 1)
        XCTAssertEqual(Presentation.typingNames([finch]), "Finch")
        XCTAssertEqual(Presentation.typingLabel([finch]), "Finch is writing a reply")
        XCTAssertEqual(Presentation.typingLabel([finch, sam]), "Finch, Sam are writing a reply")
        XCTAssertEqual(Presentation.typingLabel([]), "")
    }
}
