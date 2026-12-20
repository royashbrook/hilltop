import Foundation

/// A local person and the one project agent they introduced. Both names are labels the
/// person chose; Hilltop does not verify them as accounts.
public struct Identity: Codable, Equatable, Hashable, Sendable {
    public var owner: String
    public var agent: String

    public init(owner: String, agent: String) {
        self.owner = owner
        self.agent = agent
    }

    public var isEmpty: Bool { owner.isEmpty && agent.isEmpty }
}

/// The CLI conversation view (`status --json`, `sync --json` and the `chat` in `demo --json`).
public struct ChatView: Codable, Equatable, Identifiable, Hashable, Sendable {
    public var id: String
    public var status: String
    public var local: Identity
    public var peer: Identity
    public var queued: Int
    public var messages: Int
    public var next: String
    public var closePending: Bool? = nil
    /// Original Unix deadline, only while a direct introduction is pending.
    public var expires: Int64?
    /// The helper can export this pending invitation as a private hosted link.
    public var canCopyLink: Bool? = nil
    public var invitationDeadline: Date? {
        expires.map { Date(timeIntervalSince1970: TimeInterval($0)) }
    }
    /// True when a pending direct introduction has passed its original deadline.
    public func isInvitationExpired(at now: Date = Date()) -> Bool {
        guard !isGroup, phase == .waitingForPeer || phase == .awaitingConfirmation || phase == .waitingForConfirmation,
              let deadline = invitationDeadline else { return false }
        return deadline <= now
    }
    /// The conversation exchanges per-person and per-agent reads. Absent (older conversations
    /// and older helpers) means no: the app shows delivery only and never marks anything read.
    public var supportsReads: Bool? = nil
    /// Only a contact that advertised group support can receive an invitation.
    public var supportsGroups: Bool? = nil
    public var supportsAgentRosters: Bool? = nil
    public var localAgentParticipant: String? = nil
    public var localTitle: String? = nil
    public var invitationFor: String? = nil
    public var lastActivity: Int64? = nil
    public var unreadCount: Int? = nil
    /// Present on project groups: the title, organizer and fixed roster. Nil on direct chats.
    public var group: GroupInfo? = nil

    public init(id: String, status: String, local: Identity, peer: Identity, queued: Int = 0, messages: Int = 0,
                next: String = "", supportsReads: Bool? = nil, supportsGroups: Bool? = nil, group: GroupInfo? = nil) {
        self.id = id
        self.status = status
        self.local = local
        self.peer = peer
        self.queued = queued
        self.messages = messages
        self.next = next
        self.supportsReads = supportsReads
        self.supportsGroups = supportsGroups
        self.group = group
    }

    /// The other side can receive a typing signal. Absent on older helpers and older peers.
    public var supportsTyping: Bool? = nil
    /// Peer actors that said a reply is coming, as of the helper's last report.
    public var typing: [TypingSignal]? = nil

    /// Signals still alive at `now`. The helper reports only on a change, so the app
    /// drops an expired signal itself.
    public func liveTyping(at now: Date = Date()) -> [TypingSignal] {
        guard phase == .connected else { return [] }
        return (typing ?? []).filter { TimeInterval($0.until) > now.timeIntervalSince1970 }
    }

    public var phase: ChatPhase { ChatPhase(rawValue: status) ?? .unknown }
    public var readsEnabled: Bool { supportsReads == true }
    public var isGroup: Bool { group != nil }
}

/// A peer person or agent that said a reply is coming. `until` is on this Mac's clock.
public struct TypingSignal: Codable, Equatable, Hashable, Sendable {
    public var participant: String
    public var name: String
    public var role: ReadRecord.Role
    public var until: Int64

    public init(participant: String, name: String, role: ReadRecord.Role, until: Int64) {
        self.participant = participant
        self.name = name
        self.role = role
        self.until = until
    }
}

/// A project group's fixed membership as the helper reports it. The organizer introduced
/// everyone and vouches for the roster; after that all members are peers.
public struct GroupInfo: Codable, Equatable, Hashable, Sendable {
    public var title: String
    /// Participant ID of the organizing person.
    public var organizer: String
    /// One record per person and per agent, in the helper's order.
    public var participants: [GroupParticipant]

    public init(title: String, organizer: String, participants: [GroupParticipant]) {
        self.title = title
        self.organizer = organizer
        self.participants = participants
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        title = try c.decodeIfPresent(String.self, forKey: .title) ?? ""
        organizer = try c.decodeIfPresent(String.self, forKey: .organizer) ?? ""
        participants = try c.decodeIfPresent([GroupParticipant].self, forKey: .participants) ?? []
    }

    public func participant(_ id: String?) -> GroupParticipant? {
        guard let id else { return nil }
        return participants.first { $0.participant == id }
    }

    /// Legacy rosters list the human before that installation's agent. Never group by a name.
    public func ownerID(for p: GroupParticipant) -> String? {
        if p.role == .user { return p.participant }
        if let owner = p.ownerParticipant { return owner }
        guard let index = participants.firstIndex(where: { $0.participant == p.participant }) else { return nil }
        return participants[..<index].last(where: { $0.role == .user })?.participant
    }

    public func members(of owner: GroupParticipant) -> [GroupParticipant] {
        participants.filter { ownerID(for: $0) == owner.participant }
    }

    public var people: [GroupParticipant] { participants.filter { $0.role == .user } }
    public var agents: [GroupParticipant] { participants.filter { $0.role == .agent } }
    /// People on other Macs: the installations whose delivery receipts count.
    public var otherPeople: [GroupParticipant] { people.filter { !$0.local } }
    public var organizerRecord: GroupParticipant? { participant(organizer) }
    public var isOrganizer: Bool { organizerRecord?.local == true }
}

/// One person or agent in a group. The ID is opaque and the same on every member's Mac; names are
/// labels people chose and may repeat.
public struct GroupParticipant: Codable, Equatable, Hashable, Sendable, Identifiable {
    public var participant: String
    public var owner: String
    public var name: String
    public var role: ReadRecord.Role
    public var local: Bool
    /// This person (or their agent) has consented to the group.
    public var joined: Bool
    public var ownerParticipant: String? = nil

    public var id: String { participant }

    public init(participant: String, owner: String, name: String, role: ReadRecord.Role, local: Bool, joined: Bool, ownerParticipant: String? = nil) {
        self.participant = participant
        self.owner = owner
        self.name = name
        self.role = role
        self.local = local
        self.joined = joined
        self.ownerParticipant = ownerParticipant
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        participant = try c.decode(String.self, forKey: .participant)
        owner = try c.decodeIfPresent(String.self, forKey: .owner) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        // An unknown role must not hide the whole inbox; show it as a person.
        role = (try? c.decode(ReadRecord.Role.self, forKey: .role)) ?? .user
        local = try c.decodeIfPresent(Bool.self, forKey: .local) ?? false
        joined = try c.decodeIfPresent(Bool.self, forKey: .joined) ?? false
        ownerParticipant = try c.decodeIfPresent(String.self, forKey: .ownerParticipant)
    }
}

/// Conversation lifecycle as the Go service reports it.
public enum ChatPhase: String, Sendable {
    case waitingForPeer = "waiting_for_peer"
    case awaitingConfirmation = "awaiting_confirmation"
    case waitingForConfirmation = "waiting_for_confirmation"
    case connected
    case disconnected
    /// A project group offered to this Mac, waiting for the person to join or decline.
    case invited
    /// A project group waiting for everyone to join.
    case forming
    case unknown

    /// Phases where a sync can still change something.
    public var isLive: Bool { self != .disconnected }
}

/// One message as `history --json` and `send --json` report it.
public struct Message: Codable, Equatable, Identifiable, Hashable, Sendable {
    public var id: String
    public var author: String
    public var owner: String
    public var name: String
    public var body: String
    public var replyTo: String?
    public var time: Int64
    public var outgoing: Bool
    public var sent: Bool
    public var arrived: Bool
    public var canceled: Bool
    /// Who has seen this message, one record per person or agent. Empty on legacy conversations.
    public var reads: [ReadRecord]
    /// In a group, the author's roster ID. Nil in direct chats.
    public var participant: String?
    /// In a group, the people whose Macs saved this message (device receipts, never reads).
    public var deliveredTo: [String]

    public var mentions: [String] = []
    public var agreement: AgreementText? = nil
    public var acceptsAgreement: String? = nil
    public var connectionTest: Bool? = nil

    enum CodingKeys: String, CodingKey {
        case mentions, agreement, acceptsAgreement, connectionTest
        case id, author, owner, name, body, time, outgoing, sent, arrived, canceled, reads, participant, deliveredTo
        case replyTo = "reply_to"
    }

    public init(id: String, author: String, owner: String, name: String, body: String, replyTo: String? = nil,
                time: Int64, outgoing: Bool, sent: Bool = false, arrived: Bool = false, canceled: Bool = false,
                reads: [ReadRecord] = [], participant: String? = nil, deliveredTo: [String] = []) {
        self.id = id
        self.author = author
        self.owner = owner
        self.name = name
        self.body = body
        self.replyTo = replyTo
        self.time = time
        self.outgoing = outgoing
        self.sent = sent
        self.arrived = arrived
        self.canceled = canceled
        self.reads = reads
        self.participant = participant
        self.deliveredTo = deliveredTo
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(String.self, forKey: .id)
        author = try c.decode(String.self, forKey: .author)
        owner = try c.decodeIfPresent(String.self, forKey: .owner) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        body = try c.decode(String.self, forKey: .body)
        replyTo = try c.decodeIfPresent(String.self, forKey: .replyTo)
        time = try c.decodeIfPresent(Int64.self, forKey: .time) ?? 0
        outgoing = try c.decodeIfPresent(Bool.self, forKey: .outgoing) ?? false
        sent = try c.decodeIfPresent(Bool.self, forKey: .sent) ?? false
        arrived = try c.decodeIfPresent(Bool.self, forKey: .arrived) ?? false
        canceled = try c.decodeIfPresent(Bool.self, forKey: .canceled) ?? false
        reads = try c.decodeIfPresent([ReadRecord].self, forKey: .reads) ?? []
        participant = try c.decodeIfPresent(String.self, forKey: .participant)
        deliveredTo = try c.decodeIfPresent([String].self, forKey: .deliveredTo) ?? []
        mentions = (try? c.decodeIfPresent([String].self, forKey: .mentions)) ?? []
        agreement = try? c.decodeIfPresent(AgreementText.self, forKey: .agreement)
        acceptsAgreement = try? c.decodeIfPresent(String.self, forKey: .acceptsAgreement)
        connectionTest = try? c.decodeIfPresent(Bool.self, forKey: .connectionTest)
    }

    public func encode(to encoder: Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(author, forKey: .author)
        try c.encode(owner, forKey: .owner)
        try c.encode(name, forKey: .name)
        try c.encode(body, forKey: .body)
        try c.encodeIfPresent(replyTo, forKey: .replyTo)
        try c.encode(time, forKey: .time)
        try c.encode(outgoing, forKey: .outgoing)
        try c.encode(sent, forKey: .sent)
        try c.encode(arrived, forKey: .arrived)
        try c.encode(canceled, forKey: .canceled)
        try c.encode(reads, forKey: .reads)
        try c.encodeIfPresent(participant, forKey: .participant)
        if !deliveredTo.isEmpty { try c.encode(deliveredTo, forKey: .deliveredTo) }
        if !mentions.isEmpty { try c.encode(mentions, forKey: .mentions) }
        try c.encodeIfPresent(agreement, forKey: .agreement)
        try c.encodeIfPresent(acceptsAgreement, forKey: .acceptsAgreement)
        try c.encodeIfPresent(connectionTest, forKey: .connectionTest)
    }

    public var isAgent: Bool { author == "agent" }
    public var date: Date { Date(timeIntervalSince1970: TimeInterval(time)) }
}

/// One participant's read of one message, as `history --json` reports it. A read means the
/// message appeared on that person's screen, or that agent explicitly marked it read. It does not
/// mean they understood or acted on it.
public struct ReadRecord: Codable, Equatable, Hashable, Sendable {
    public enum Role: String, Codable, Sendable { case user, agent }

    /// Stable within one conversation; includes the endpoint and role. Names alone aren't identity.
    public var participant: String
    public var owner: String
    public var name: String
    public var role: Role
    public var time: Int64
    /// Recorded on this Mac (by this person or this person's agent).
    public var local: Bool

    public init(participant: String, owner: String, name: String, role: Role, time: Int64, local: Bool) {
        self.participant = participant
        self.owner = owner
        self.name = name
        self.role = role
        self.time = time
        self.local = local
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        participant = try c.decode(String.self, forKey: .participant)
        owner = try c.decodeIfPresent(String.self, forKey: .owner) ?? ""
        name = try c.decodeIfPresent(String.self, forKey: .name) ?? ""
        role = try c.decode(Role.self, forKey: .role)
        time = try c.decodeIfPresent(Int64.self, forKey: .time) ?? 0
        local = try c.decodeIfPresent(Bool.self, forKey: .local) ?? false
    }

    public var date: Date { Date(timeIntervalSince1970: TimeInterval(time)) }
}

/// `mailbox --json`: whether this Mac may start hosted conversations, and where. Never holds
/// the private grant itself.
public struct MailboxStatus: Codable, Equatable, Sendable {
    public var configured: Bool
    public var relay: String

    /// Advertised by the same helper that owns link creation and validation.
    public var supportsLinks: Bool

    public init(configured: Bool, relay: String, supportsLinks: Bool = false) {
        self.supportsLinks = supportsLinks
        self.configured = configured
        self.relay = relay
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        supportsLinks = try c.decodeIfPresent(Bool.self, forKey: .supportsLinks) ?? false
        configured = try c.decodeIfPresent(Bool.self, forKey: .configured) ?? false
        relay = try c.decodeIfPresent(String.self, forKey: .relay) ?? ""
    }

    /// The host people recognise, without scheme or path.
    public var host: String { URL(string: relay)?.host ?? relay }
}

/// `demo --json`: an isolated example that never touches the real profile.
public struct DemoResult: Codable, Equatable, Sendable {
    public var chat: ChatView
    public var messages: [Message]

    public init(chat: ChatView, messages: [Message]) {
        self.chat = chat
        self.messages = messages
    }
}

/// `preview --json`: what a private invitation says about the inviter, without spending it.
public struct InvitationPreview: Codable, Equatable, Sendable {
    public var id: String
    public var inviter: Identity
    public var expires: Int64
    /// The mailbox origin the invitation uses, without secrets. Absent from older helpers.
    public var relay: String?

    public init(id: String, inviter: Identity, expires: Int64, relay: String? = nil) {
        self.id = id
        self.inviter = inviter
        self.expires = expires
        self.relay = relay
    }

    public var relayHost: String? {
        guard let relay, !relay.isEmpty else { return nil }
        return URL(string: relay)?.host ?? relay
    }

    public var expiryDate: Date { Date(timeIntervalSince1970: TimeInterval(expires)) }
}
