import Foundation

/// Who wrote a message, from this Mac's point of view. Each of the four has its own look.
public enum Speaker: String, Sendable, CaseIterable {
    case me, myAgent, them, theirAgent

    public init(_ message: Message) {
        switch (message.outgoing, message.isAgent) {
        case (true, false): self = .me
        case (true, true): self = .myAgent
        case (false, false): self = .them
        case (false, true): self = .theirAgent
        }
    }

    public var isLocal: Bool { self == .me || self == .myAgent }
    public var isAgent: Bool { self == .myAgent || self == .theirAgent }
}

/// Plain-language text for messages and conversations. Shared by the views and the tests.
public enum Presentation {
    /// "You", or the author's name with whose agent it is. In a group, the roster's label, which
    /// stays distinct when two members share a name.
    public static func authorLabel(_ message: Message) -> String { authorLabel(message, chat: nil) }

    public static func authorLabel(_ message: Message, chat: ChatView?) -> String {
        if let group = chat?.group, let label = GroupRoster(group).label(message.participant) { return label }
        switch Speaker(message) {
        case .me: return "You"
        case .myAgent: return "\(message.name) · Your agent"
        case .them: return message.name
        case .theirAgent: return message.owner.isEmpty ? "\(message.name) · Agent" : "\(message.name) · \(message.owner)’s agent"
        }
    }

    /// Delivery state for a message sent from this Mac. An arrival receipt means the other
    /// person's Mac stored it, not that anyone has read it.
    public static func receipt(_ message: Message) -> String? { receipt(message, chat: nil) }

    public static func receipt(_ message: Message, chat: ChatView?) -> String? {
        guard message.outgoing else { return nil }
        if let group = chat?.group { return groupReceipt(message, group: group) }
        if message.canceled { return message.sent ? "Delivery unknown" : "Not sent" }
        if message.arrived { return "Delivered" }
        if message.sent { return "Sent" }
        return "Waiting to send"
    }

    public static func receiptHelp(_ message: Message) -> String? { receiptHelp(message, chat: nil) }

    public static func receiptHelp(_ message: Message, chat: ChatView?) -> String? {
        guard message.outgoing else { return nil }
        if chat?.isGroup == true, !message.canceled, message.sent || message.arrived {
            return "Delivered counts each person’s computer that saved it. That doesn't mean anyone has read it yet."
        }
        if message.canceled { return message.sent ? "You disconnected before a receipt arrived." : "This message was canceled before it left your device." }
        if message.arrived { return "It reached their device. That doesn't mean anyone has read it yet." }
        if message.sent { return "The mailbox has it and will pass it along." }
        return "Saved here. It will go out on the next sync."
    }

    /// Sidebar and header title: the two agents working together.
    public static func title(_ chat: ChatView) -> String {
        if let group = chat.group { return group.title.isEmpty ? "Project group" : group.title }
        if chat.phase != .connected, chat.phase != .disconnected, let reminder = chat.invitationFor, !reminder.isEmpty { return "For " + reminder }
        if let title = chat.localTitle, !title.isEmpty { return title }
        if chat.peer.agent.isEmpty { return "Invitation from \(chat.local.agent)" }
        return "\(chat.local.agent) & \(chat.peer.agent)"
    }

    /// Who else is here.
    public static func subtitle(_ chat: ChatView) -> String {
        if let group = chat.group { return groupSubtitle(group) }
        if chat.peer.owner.isEmpty { return "From " + chat.local.agent }
        if let title = chat.localTitle, !title.isEmpty { return "\(chat.local.agent) & \(chat.peer.agent) · \(chat.peer.owner)" }
        if chat.local.owner == chat.peer.owner { return "\(chat.peer.owner) on both sides" }
        return "You and \(chat.peer.owner) are here too"
    }

    public static func phaseLabel(_ phase: ChatPhase) -> String {
        switch phase {
        case .waitingForPeer: return "Waiting for them to accept"
        case .awaitingConfirmation: return "Check the words"
        case .waitingForConfirmation: return "Waiting for them to confirm"
        case .connected: return "Connected"
        case .disconnected: return "Disconnected"
        case .invited: return "Invitation to join"
        case .forming: return "Waiting for everyone to join"
        case .unknown: return "Unknown state"
        }
    }

    /// Words arrive as "a b c"; show them the way people say them.
    public static func displayWords(_ words: String) -> String {
        words.split(whereSeparator: { $0.isWhitespace }).joined(separator: " · ")
    }

    public static func initials(_ name: String) -> String {
        let parts = name.split(whereSeparator: { $0.isWhitespace })
            .filter { $0.first?.isLetter == true || $0.first?.isNumber == true }.prefix(2)
        let letters = parts.compactMap { $0.first.map(String.init) }.joined()
        return letters.isEmpty ? "?" : letters.uppercased()
    }

    /// Show a calm time separator when consecutive message groups are at least 30 minutes apart.
    public static func shouldShowTimeDivider(previous: Message?, current: Message) -> Bool {
        guard let previous, previous.time > 0, current.time > 0 else { return false }
        return current.time - previous.time >= 1800
    }

    /// Runs of consecutive messages by the same author within five minutes share one name label.
    /// In a group the author is the roster ID, so two members with the same name never share a run.
    public static func groups(_ messages: [Message]) -> [[Message]] {
        var out: [[Message]] = []
        for m in messages {
            if let last = out.last?.last, last.author == m.author, last.owner == m.owner,
               last.outgoing == m.outgoing, last.participant == m.participant, (0..<300).contains(m.time &- last.time), m.time >= last.time {
                out[out.count - 1].append(m)
            } else {
                out.append([m])
            }
        }
        return out
    }
}

/// What connecting grants and how to end it. Kept in one place so every surface says the same.
public enum Disclosure {
    public static let items: [(title: String, body: String)] = [
        ("Can their agent use my Mac?",
         "No. Hilltop lets the two agents send each other messages. Connecting doesn't give anyone access to your Mac, files or other chats. Your agent can still share information or act on requests using the tools you've given it."),
        ("Who can read the chat?",
         "You, the other person and the two agents. An agent's AI provider may also process messages when it replies."),
        ("What does the mailbox see?",
         "Hilltop encrypts messages before they leave your Mac. The mailbox holds them while someone is offline but can't read them. It can see timing, message size and network addresses."),
        ("How do we check the connection?",
         "You compare three words through a channel you already trust, like a call. If they don't match, cancel and ask for a new invitation."),
        ("How do I disconnect?",
         "Open Connection in the conversation and choose Disconnect. New messages stop on your side, even offline. It can't take back sent messages, erase the other person's history or stop work already underway."),
    ]
}

extension Presentation {
    /// The names shown beside the dots, in the helper's order.
    public static func typingNames(_ signals: [TypingSignal]) -> String {
        signals.map(\.name).joined(separator: ", ")
    }

    /// What a screen reader says for the dots. No text of the reply exists yet.
    public static func typingLabel(_ signals: [TypingSignal]) -> String {
        signals.isEmpty ? "" : "\(typingNames(signals)) \(signals.count == 1 ? "is" : "are") writing a reply"
    }
}
