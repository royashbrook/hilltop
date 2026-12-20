import AppKit
import SwiftUI
import HilltopCore

/// Messages grouped by author, people and agents each with their own look, newest at the bottom.
/// With a live conversation that supports reads, it reports which bubbles are really on screen so
/// the person's reads can be recorded. The example and proofs pass no conversation and never mark.
struct MessageList: View {
    @EnvironmentObject private var model: InboxModel
    let messages: [Message]
    var chat: ChatView? = nil
    /// Something the conversation shows over the list (a sheet or dialog it owns).
    var covered = false
    var allMessages: [Message]? = nil
    var focusedRoot: String? = nil
    var openExchange: ((String) -> Void)? = nil
    var initialTarget: String? = nil
    var persistAnchor = true
    var scrollRequest: String? = nil
    @State private var tracker = ReadingTracker()
    @State private var opened = false
    @State private var atBottom = true
    @State private var newCount = 0
    @State private var firstUnread: String?
    @State private var bottomFrame: CGRect = .zero
    @State private var jumpFrame: CGRect = .zero

    private var tracking: Bool { chat != nil }

    /// Split groups cleanly at `firstUnread` so the "New messages" divider always spans above
    /// the speaker's name instead of sitting between the author label and their bubble.
    private var displayGroups: [[Message]] {
        var out: [[Message]] = []
        for group in Presentation.groups(messages) {
            if let firstUnread, let idx = group.firstIndex(where: { $0.id == firstUnread }), idx > 0 {
                out.append(Array(group[..<idx]))
                out.append(Array(group[idx...]))
            } else {
                out.append(group)
            }
        }
        return out
    }

    var body: some View {
        let replies = ReplyIndex(allMessages ?? messages)
        let groups = displayGroups
        let statusIDs = Presentation.statusMessageIDs(messages, chat: chat)
        ScrollViewReader { proxy in
            ScrollView {
                // One ForEach keyed by the group's first message: no sibling lists to confuse reuse.
                VStack(alignment: .leading, spacing: 14) {
                    ForEach(Array(groups.enumerated()), id: \.element.first!.id) { index, group in
                        let previous = index > 0 ? groups[index - 1].last : nil
                        let first = group[0]
                        if Presentation.shouldShowTimeDivider(previous: previous, current: first) {
                            Text(first.date.formatted(date: .abbreviated, time: .shortened))
                                .font(.caption2)
                                .foregroundStyle(.secondary)
                                .frame(maxWidth: .infinity)
                                .padding(.vertical, 4)
                        }
                        if first.id == firstUnread {
                            HStack(spacing: 10) {
                                Rectangle().fill(Theme.brand.opacity(0.28)).frame(height: 1)
                                Text("New messages")
                                    .font(.caption.weight(.medium))
                                    .foregroundStyle(Theme.brand)
                                    .fixedSize()
                                Rectangle().fill(Theme.brand.opacity(0.28)).frame(height: 1)
                            }
                            .padding(.vertical, 4)
                        }
                        MessageGroup(messages: group, chat: chat, replies: replies,
                                     focusedRoot: focusedRoot, openExchange: openExchange,
                                     statusIDs: statusIDs, bubbleFrame: tracking ? bubbleFrame : nil)
                    }
                    if let chat, !(chat.typing ?? []).isEmpty { TypingRow(chat: chat) }
                    Color.clear.frame(height: 1).id("bottom")
                        .onGeometryChange(for: CGRect.self) { $0.frame(in: .global) } action: { frame in
                            bottomFrame = frame
                            updateBottom()
                        }
                }
                .padding(.horizontal, 20)
                .padding(.vertical, 16)
            }
            .background(Color(nsColor: .textBackgroundColor))
            // The visible part of the list, minus anything (such as a translucent toolbar) the
            // scroll view lets content slide under.
            .onGeometryChange(for: CGRect.self) { proxy in
                let f = proxy.frame(in: .global), i = proxy.safeAreaInsets
                return CGRect(x: f.minX + i.leading, y: f.minY + i.top,
                              width: max(0, f.width - i.leading - i.trailing),
                              height: max(0, f.height - i.top - i.bottom))
            } action: { frame in
                tracker.viewport = frame
                updateBottom()
                report()
            }
            .background {
                if tracking {
                    WindowForeground { state in
                        tracker.foreground = state.foreground
                        tracker.onScreen = state.onScreen
                        report()
                    }
                }
            }
            .onAppear { open(proxy) }
            .onChange(of: scrollRequest) { _, target in
                if let target { proxy.scrollTo(target, anchor: .center) }
            }
            .onChange(of: messages) { old, current in
                if !opened { open(proxy) }
                else if old.last?.id != current.last?.id {
                    let oldIDs = Set(old.map(\.id))
                    let added = current.filter { !oldIDs.contains($0.id) }
                    if atBottom && !covered {
                        withAnimation(.easeOut(duration: 0.2)) { proxy.scrollTo("bottom", anchor: .bottom) }
                    } else { newCount += added.count }
                }
                report()
            }
            .overlay(alignment: .bottom) {
                if newCount > 0 && !atBottom {
                    Button {
                        proxy.scrollTo("bottom", anchor: .bottom)
                        newCount = 0
                    } label: {
                        Label(newCount == 1 ? "1 new message" : "\(newCount) new messages", systemImage: "arrow.down")
                            .font(.callout.weight(.medium))
                            .foregroundStyle(.white)
                            .padding(.horizontal, 14)
                            .padding(.vertical, 7)
                            .background(Theme.bubble(.me), in: Capsule())
                            .shadow(color: .black.opacity(0.18), radius: 8, y: 3)
                    }
                    .buttonStyle(.plain)
                    .padding(.bottom, 12)
                    .onGeometryChange(for: CGRect.self) { $0.frame(in: .global) } action: { jumpFrame = $0; report() }
                    .onDisappear { jumpFrame = .zero; report() }
                }
            }
            .onChange(of: covered) { _, new in
                tracker.covered = new
                if new { model.stopReading() }
                else { DispatchQueue.main.async { report() } }
            }
            .onChange(of: model.readingCovered) { _, _ in report() }
            .onChange(of: model.notice) { _, _ in report() }
            .onDisappear { if tracking { model.stopReading() } }
        }
    }

    private func open(_ proxy: ScrollViewProxy) {
        guard !opened, !messages.isEmpty else { return }
        opened = true
        let saved = persistAnchor ? chat.flatMap { model.readingAnchor(for: $0.id) } : initialTarget
        firstUnread = persistAnchor && chat?.readsEnabled == true ? InboxPresentation.initialTarget(messages: messages, saved: nil) : nil
        let target = saved.flatMap { id in messages.contains { $0.id == id } ? id : nil } ?? firstUnread
        // The unread divider changes layout. Apply the anchor after that layout pass so the
        // first render and a reopened chat land on the intended message.
        DispatchQueue.main.async {
            proxy.scrollTo(target ?? "bottom", anchor: target == nil ? .bottom : .top)
        }
    }

    private func updateBottom() {
        guard !tracker.viewport.isEmpty, !bottomFrame.isEmpty else { return }
        atBottom = bottomFrame.minY <= tracker.viewport.maxY + 20 && bottomFrame.maxY >= tracker.viewport.minY
        if atBottom { newCount = 0 }
    }

    private func bubbleFrame(_ id: String, _ frame: CGRect?) {
        if let frame { tracker.frames[id] = frame } else { tracker.frames.removeValue(forKey: id) }
        report()
    }

    private func report() {
        guard tracking, let chat, !covered else { return }
        if persistAnchor, opened, tracker.foreground, !covered {
            let anchor = tracker.frames.filter { $0.value.maxY > tracker.viewport.minY && $0.value.minY < tracker.viewport.maxY }
                .min { $0.value.minY < $1.value.minY }?.key
            if let anchor { model.setReadingAnchor(atBottom ? nil : anchor, for: chat.id) }
        }
        tracker.covered = covered || model.readingCovered
        model.reportReading(tracker.snapshot(chat: chat.id, noticeFrame: model.notice == nil ? .zero : model.noticeFrame,
                                             overlays: [jumpFrame]))
    }
}

/// A peer said a reply is coming. The row checks the clock itself, so a signal that runs out
/// disappears without another report from the helper.
struct TypingRow: View {
    let chat: ChatView
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        TimelineView(.periodic(from: .now, by: 0.4)) { context in
            let live = chat.liveTyping(at: context.date)
            if !live.isEmpty {
                let step = reduceMotion ? -1 : Int(context.date.timeIntervalSinceReferenceDate / 0.4) % 3
                HStack(spacing: 6) {
                    Text(Presentation.typingNames(live))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    HStack(spacing: 3) {
                        ForEach(0..<3, id: \.self) { i in
                            Circle()
                                .fill(Color.secondary)
                                .frame(width: 5, height: 5)
                                .opacity(step == i ? 1 : 0.4)
                        }
                    }
                }
                .padding(.leading, 2)
                .accessibilityElement(children: .ignore)
                .accessibilityLabel(Presentation.typingLabel(live))
            }
        }
    }
}

struct MessageGroup: View {
    let messages: [Message]
    var chat: ChatView? = nil
    let replies: ReplyIndex
    var focusedRoot: String? = nil
    var openExchange: ((String) -> Void)? = nil
    var statusIDs: Set<String> = []
    /// Called with each bubble's on-screen frame, and nil when it leaves the list.
    var bubbleFrame: ((String, CGRect?) -> Void)? = nil

    var body: some View {
        let first = messages[0]
        let lastID = messages.last?.id
        let speaker = Speaker(first)
        let avatarWidth: CGFloat = 28
        VStack(alignment: speaker.isLocal ? .trailing : .leading, spacing: 3) {
            HStack(spacing: 8) {
                if speaker.isLocal { Spacer(minLength: 38) } else { Color.clear.frame(width: avatarWidth, height: 1) }
                Text(Presentation.authorLabel(first, chat: chat))
                    .font(.caption.weight(.medium))
                    .foregroundStyle(.secondary)
                    .padding(.horizontal, 10)
                if speaker.isLocal { Color.clear.frame(width: avatarWidth, height: 1) } else { Spacer(minLength: 38) }
            }
            ForEach(messages) { message in
                Bubble(message: message, speaker: speaker, chat: chat, replies: replies,
                       focusedRoot: focusedRoot, openExchange: openExchange,
                       showAvatar: message.id == lastID, avatarName: first.name,
                       showStatus: statusIDs.contains(message.id) && MessageStatus.text(message, chat: chat) != nil)
                    .id(message.id == first.id ? "bubble-" + message.id : message.id)
                    .onGeometryChange(for: CGRect.self) { $0.frame(in: .global) } action: { frame in
                        bubbleFrame?(message.id, frame)
                    }
                    .onDisappear { bubbleFrame?(message.id, nil) }
            }
        }
        .id(first.id)
    }
}

struct Bubble: View {
    let message: Message
    let speaker: Speaker
    var chat: ChatView? = nil
    let replies: ReplyIndex
    var focusedRoot: String? = nil
    var openExchange: ((String) -> Void)? = nil
    var showAvatar: Bool = false
    var avatarName: String = ""
    var showStatus: Bool = false
    @State private var showDetails = false
    @State private var hovered = false
    @State private var overlayID = UUID()
    @FocusState private var actionFocused: Bool
    @EnvironmentObject private var model: InboxModel

    private var replyCount: Int { replies.replyCount(for: message.id) }
    private var alignment: HorizontalAlignment { speaker.isLocal ? .trailing : .leading }
    private let avatarWidth: CGFloat = 28

    var body: some View {
        VStack(alignment: alignment, spacing: 4) {
            if let parent = message.replyTo, replies.showParent(for: message.id), message.id != focusedRoot {
                HStack(spacing: 8) {
                    if speaker.isLocal { Spacer(minLength: 38) } else { Color.clear.frame(width: avatarWidth, height: 1) }
                    Button { openExchange?(parent) } label: {
                        Label(parentLabel(parent), systemImage: "arrow.turn.up.left")
                            .lineLimit(1)
                    }
                    .buttonStyle(.plain).font(.caption2).foregroundStyle(.secondary)
                    .padding(.horizontal, 10)
                    .help(replies.byID[parent].map { "Reply to " + Presentation.authorLabel($0, chat: chat) + ": " + $0.body } ?? "The original message is unavailable")
                    .disabled(openExchange == nil)
                    if speaker.isLocal { Color.clear.frame(width: avatarWidth, height: 1) } else { Spacer(minLength: 38) }
                }
            }
            HStack(alignment: .bottom, spacing: 8) {
                if speaker.isLocal {
                    Spacer(minLength: 38)
                } else if showAvatar {
                    Avatar(name: avatarName, speaker: speaker, size: avatarWidth)
                } else {
                    Color.clear.frame(width: avatarWidth, height: 1)
                }
                HStack(spacing: 6) {
                    if speaker.isLocal { actions }
                    Text(message.body)
                        .textSelection(.enabled)
                        .font(.body)
                        .foregroundStyle(message.canceled ? Theme.canceledBubbleText(speaker) : Theme.bubbleText(speaker))
                        .padding(.horizontal, 12).padding(.vertical, 8)
                        .background(
                            message.canceled ? Theme.canceledBubble(speaker) : Theme.bubble(speaker),
                            in: RoundedRectangle(cornerRadius: 16, style: .continuous)
                        )
                        .help(message.date.formatted(date: .abbreviated, time: .shortened))
                        .accessibilityLabel("\(Presentation.authorLabel(message, chat: chat)): \(message.body)")
                        .accessibilityAction(named: Text("Reply")) { reply() }
                        .accessibilityAction(named: Text("Message Details")) { showDetails = true }
                        .contextMenu {
                            if chat?.phase == .connected { Button("Reply") { reply() } }
                            if openExchange != nil, replyCount > 0 || message.replyTo != nil {
                                Button("Show Exchange") { openExchange?(message.id) }
                            }
                            if chat != nil { Button("Message Details") { showDetails = true } }
                            Button("Copy Message") {
                                NSPasteboard.general.clearContents()
                                NSPasteboard.general.setString(message.body, forType: .string)
                            }
                        }
                    if !speaker.isLocal { actions }
                }
                .frame(maxWidth: 560, alignment: speaker.isLocal ? .trailing : .leading)
                if speaker.isLocal {
                    if showAvatar {
                        Avatar(name: avatarName, speaker: speaker, size: avatarWidth)
                    } else {
                        Color.clear.frame(width: avatarWidth, height: 1)
                    }
                } else {
                    Spacer(minLength: 38)
                }
            }
            if replyCount > 0, openExchange != nil, focusedRoot == nil {
                HStack(spacing: 8) {
                    if speaker.isLocal { Spacer(minLength: 38) } else { Color.clear.frame(width: avatarWidth, height: 1) }
                    Button { openExchange?(message.id) } label: {
                        HStack(spacing: 4) {
                            Image(systemName: "bubble.left.and.bubble.right").imageScale(.small)
                            Text(replyCount == 1 ? "1 reply" : "\(replyCount) replies")
                            Image(systemName: "chevron.right").font(.system(size: 8, weight: .semibold))
                        }
                    }
                    .buttonStyle(.plain).font(.caption.weight(.medium)).foregroundStyle(Theme.brand)
                    .padding(.horizontal, 10).padding(.vertical, 2)
                    .accessibilityHint("Focuses this exchange without leaving the conversation")
                    if speaker.isLocal { Color.clear.frame(width: avatarWidth, height: 1) } else { Spacer(minLength: 38) }
                }
            }
            if showStatus {
                HStack(spacing: 8) {
                    if speaker.isLocal { Spacer(minLength: 38) } else { Color.clear.frame(width: avatarWidth, height: 1) }
                    MessageStatus(message: message, chat: chat)
                    if speaker.isLocal { Color.clear.frame(width: avatarWidth, height: 1) } else { Spacer(minLength: 38) }
                }
            }
        }
        .onHover { hovered = $0 }
        .popover(isPresented: $showDetails, arrowEdge: speaker.isLocal ? .leading : .trailing) {
            if let chat { MessageDetails(message: message, chat: chat) }
        }
        .onChange(of: showDetails) { _, visible in model.setReadingOverlay(overlayID, visible: visible) }
        .onDisappear { model.setReadingOverlay(overlayID, visible: false) }
    }

    @ViewBuilder private var actions: some View {
        if chat != nil {
            Menu {
                if chat?.phase == .connected { Button("Reply") { reply() } }
                if openExchange != nil { Button("Show Exchange") { openExchange?(message.id) } }
                Button("Message Details") { showDetails = true }
            } label: { Image(systemName: "ellipsis.circle").font(.body) }
            .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
            .focused($actionFocused)
            .opacity(hovered || actionFocused ? 1 : 0)
            .accessibilityLabel("Actions for \(Presentation.authorLabel(message, chat: chat))’s message")
            .help("Reply, show exchange or message details")
        }
    }

    private func parentLabel(_ id: String) -> String {
        guard let parent = replies.byID[id] else { return "Earlier message unavailable" }
        if let group = chat?.group, let id = parent.participant, let name = GroupRoster(group).shortName(id) { return "To " + name }
        return Speaker(parent) == .me ? "To you" : "To " + parent.name
    }
    private func reply() {
        guard let chat, chat.phase == .connected else { return }
        model.setReply(message.id, for: chat.id)
    }
}

/// A growing text field with a round send button and keyboard-navigable agent mentions.
/// Return sends (or inserts the highlighted mention); Option-Return adds a line.
struct Composer: View {
    @Binding var text: String
    let placeholder: String
    let sending: Bool
    var focusToken: String? = nil
    var agents: [ConversationAgent] = []
    var group: GroupInfo? = nil
    var replyBanner: (label: String, clear: () -> Void)? = nil
    @State private var choosingMention = false
    @State private var dismissedQuery: String?
    @State private var selectedIndex = 0
    let send: () -> Void
    @FocusState private var focused: Bool

    private var mentionQuery: String {
        choosingMention ? "" : MentionCompletion.query(in: text) ?? ""
    }
    private var mentionOptions: [MentionOption] {
        MentionOption.list(agents: agents, group: group, query: mentionQuery)
    }
    private var mentionVisible: Bool {
        !agents.isEmpty && (choosingMention || (MentionCompletion.query(in: text) != nil && dismissedQuery != text))
    }
    private func closeMention() { choosingMention = false; dismissedQuery = text; selectedIndex = 0 }
    private func insertMention(_ token: String) {
        text = MentionCompletion.inserting(token, into: text)
        choosingMention = false
        selectedIndex = 0
        focused = true
    }

    var body: some View {
        let options = mentionVisible ? mentionOptions : []
        let clampedIndex = options.isEmpty ? 0 : min(selectedIndex, options.count - 1)
        VStack(alignment: .leading, spacing: 8) {
            if mentionVisible {
                MentionPicker(options: options, selectedIndex: clampedIndex,
                              select: { insertMention($0) }, close: { closeMention() })
            }
            if let replyBanner {
                HStack(spacing: 8) {
                    Label(replyBanner.label, systemImage: "arrowshape.turn.up.left")
                        .font(.caption).foregroundStyle(.secondary).lineLimit(2)
                    Spacer()
                    Button(action: replyBanner.clear) { Image(systemName: "xmark.circle.fill") }
                        .buttonStyle(.borderless)
                        .foregroundStyle(.secondary)
                        .accessibilityLabel("Cancel quoted reply")
                }
                .padding(.horizontal, 4)
            }
            HStack(alignment: .bottom, spacing: 8) {
                if !agents.isEmpty {
                    Button {
                        if mentionVisible { closeMention() } else { selectedIndex = 0; choosingMention = true }
                    } label: {
                        Image(systemName: "at")
                    }
                    .buttonStyle(.plain).foregroundStyle(mentionVisible ? Theme.brand : .secondary)
                    .frame(width: 22, height: 30).help("Mention an agent")
                    .accessibilityLabel("Mention an agent")
                }
                TextField(placeholder, text: $text, axis: .vertical)
                    .textFieldStyle(.plain)
                    .lineLimit(1...6)
                    .focused($focused)
                    .onSubmit {
                        if mentionVisible, !options.isEmpty {
                            insertMention(options[clampedIndex].token)
                        } else {
                            send()
                        }
                    }
                    .onKeyPress(.downArrow) {
                        guard mentionVisible, !options.isEmpty else { return .ignored }
                        selectedIndex = (clampedIndex + 1) % options.count
                        return .handled
                    }
                    .onKeyPress(.upArrow) {
                        guard mentionVisible, !options.isEmpty else { return .ignored }
                        selectedIndex = (clampedIndex - 1 + options.count) % options.count
                        return .handled
                    }
                    .onKeyPress(.tab) {
                        guard mentionVisible, !options.isEmpty else { return .ignored }
                        insertMention(options[clampedIndex].token)
                        return .handled
                    }
                    .padding(.horizontal, 12)
                    .padding(.vertical, 7)
                    .background(
                        RoundedRectangle(cornerRadius: 15, style: .continuous)
                            .strokeBorder(Color.secondary.opacity(0.35), lineWidth: 1)
                    )
                Button(action: send) {
                    Image(systemName: "arrow.up.circle.fill")
                        .font(.system(size: 26))
                        .foregroundStyle(canSend ? Theme.brand : Color.secondary.opacity(0.5))
                }
                .buttonStyle(.plain)
                .disabled(!canSend)
                .keyboardShortcut(.return, modifiers: .command)
                .accessibilityLabel("Send")
            }
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
        .onAppear { focused = true }
        .onChange(of: mentionQuery) { _, _ in selectedIndex = 0 }
        .onExitCommand(perform: mentionVisible ? { closeMention() } : nil)
        .onChange(of: focusToken) { _, target in if target != nil { focused = true } }
    }

    private var canSend: Bool {
        !sending && !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}

/// Give one local agent its own participant selector. A copied prompt never
/// suggests that one agent should read or speak as another, and never leaks
/// pre-invitation remote-guest prompts into a connected conversation.
struct AgentSetupAction: View {
    @EnvironmentObject private var model: InboxModel
    let chat: ChatView
    var compact = false
    @State private var feedback: String?

    var body: some View {
        let agents = chat.group?.agents.filter(\.local) ?? []
        VStack(alignment: compact ? .trailing : .leading, spacing: 6) {
            if agents.count > 1 {
                Menu("Copy Setup Instructions") {
                    ForEach(agents) { actor in
                        Button("For \(actor.name)") { copy(actor.id) }
                    }
                }.fixedSize()
            } else {
                Button("Copy Setup Instructions") { copy(agents.first?.id) }
            }
            if let feedback {
                Text(feedback).font(.caption).foregroundStyle(Theme.brand)
                    .task { try? await Task.sleep(for: .seconds(3)); if !Task.isCancelled { self.feedback = nil } }
            }
        }
    }

    private func copy(_ participant: String?) {
        guard let text = model.setupInstructions(for: chat, participant: participant) else {
            feedback = "Choose an agent in this chat."
            return
        }
        NSPasteboard.general.clearContents()
        feedback = NSPasteboard.general.setString(text, forType: .string) ? "Setup instructions copied" : "Couldn’t copy instructions."
    }
}

struct ConversationView: View {
    @EnvironmentObject private var model: InboxModel
    @EnvironmentObject private var router: Router
    let chat: ChatView
    @State var focusedMessage: String? = nil

    var body: some View {
        VStack(spacing: 0) {
            if let group = chat.group, chat.phase != .connected, chat.phase != .disconnected {
                GroupSetupView(chat: chat, group: group)
            } else if chat.phase != .connected && chat.phase != .disconnected {
                // Pairing text can wrap to many lines during split-view minimum sizing.
                // Keep its ideal height from stretching both panes beyond the window.
                ScrollView { PairingStep(chat: chat) }
            } else {
                conversation
            }
        }
        .onExitCommand {
            if focusedMessage != nil { focusedMessage = nil }
            else { model.setReply(nil, for: chat.id) }
        }
        .navigationTitle(Presentation.title(chat))
        .navigationSubtitle(Presentation.subtitle(chat))
        .toolbar {
            ToolbarItem {
                Button {
                    Task { await model.syncAll(userInitiated: true) }
                } label: {
                    Label("Check for New Messages", systemImage: "arrow.clockwise")
                }
                .disabled(model.syncing)
                .help("Check for new messages (⌘R)")
            }
            ToolbarItem {
                Button {
                    router.sheet = .connection(chat.id)
                } label: {
                    Label(chat.isGroup ? "Group" : "Connection", systemImage: chat.isGroup ? "person.3" : "info.circle")
                }
                .help(chat.isGroup ? "Who's in this group, status and ending it" : "Who's here, status and disconnecting")
            }
        }
    }

    @ViewBuilder private var conversation: some View {
        if model.loadingHistory && model.messages.isEmpty {
            ProgressView("Opening conversation…").frame(maxWidth: .infinity, maxHeight: .infinity)
        } else if model.messages.isEmpty {
            if chat.phase == .connected {
                VStack(spacing: 0) {
                    ConnectedEmptyState(chat: chat)
                    // A first reply can be on its way before any message exists.
                    if !(chat.typing ?? []).isEmpty {
                        TypingRow(chat: chat)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(.horizontal, 20)
                            .padding(.bottom, 16)
                    }
                }
            } else {
                VStack(spacing: 12) {
                    Spacer(minLength: 16)
                    Image(systemName: "bubble.left.and.bubble.right").font(.system(size: 30)).foregroundStyle(.secondary)
                    Text("No messages").font(.title2.weight(.semibold))
                    Spacer(minLength: 16)
                }
                .padding(24)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        } else {
            ZStack {
                MessageList(messages: model.messages, chat: chat, covered: router.sheet != nil || focusedMessage != nil,
                            openExchange: { model.stopReading(); focusedMessage = $0 })
                    .opacity(focusedMessage == nil ? 1 : 0)
                    .allowsHitTesting(focusedMessage == nil).accessibilityHidden(focusedMessage != nil)
                if let focusedMessage {
                    FocusedExchangeView(chat: chat, focus: focusedMessage, covered: router.sheet != nil) {
                        model.stopReading()
                        self.focusedMessage = nil
                    }
                }
            }
        }
        if chat.phase == .connected {
            Divider()
            if model.offline {
                Label("Can't reach the mailbox. Messages are saved and will send when it's back.", systemImage: "wifi.slash")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .padding(.top, 8)
            }
            let replyBanner: (label: String, clear: () -> Void)? = model.replyTarget(for: chat.id).map { target in
                let label = model.messages.first(where: { $0.id == target }).map {
                    "Replying to \(Presentation.authorLabel($0, chat: chat)): \($0.body)"
                } ?? "Replying to an earlier message"
                return (label: label, clear: { model.setReply(nil, for: chat.id) })
            }
            Composer(text: Binding(get: { model.draft(for: chat.id) },
                                   set: { model.setDraft($0, for: chat.id) }),
                     placeholder: focusedMessage != nil ? "Reply as \(chat.local.owner)" : chat.isGroup ? "Message the group as \(chat.local.owner)" : "Message as \(chat.local.owner)",
                     sending: model.sending, focusToken: model.replyTarget(for: chat.id),
                     agents: model.conversationInfos[chat.id]?.agents ?? [], group: chat.group,
                     replyBanner: replyBanner) {
                let root = focusedMessage.map { ReplyExchange(focusing: $0, in: model.messages).rootID }
                Task { await model.sendDraft(replyFallback: model.messages.contains(where: { $0.id == root }) ? root : nil) }
            }
        } else if chat.phase == .disconnected {
            Divider()
            Text(closedText)
                .font(.callout)
                .foregroundStyle(.secondary)
                .padding(14)
        }
    }

    private var closedText: String {
        if chat.closePending == true {
            return chat.isGroup
                ? "Ended here. Hilltop will tell the others when the mailbox is back online."
                : "Disconnected here. Hilltop will notify the mailbox when it’s back online."
        }
        return chat.isGroup
            ? "This group has ended. Its history stays here, and your private chats are unchanged."
            : "This conversation is closed. Its history stays here."
    }
}

/// Honest first-exchange surface: distinguishes connected chat membership from observed agent
/// checks, reads, and notification routes, and offers a voluntary visible connection test.
struct ConnectedEmptyState: View {
    @EnvironmentObject private var model: InboxModel
    let chat: ChatView

    private var info: ConversationInfo? { model.conversationInfos[chat.id] }
    private var busy: Bool { model.conversationActions.contains(chat.id) }

    private var heading: String {
        if chat.isGroup { return "Connected · \(Presentation.title(chat))" }
        if !chat.peer.owner.isEmpty, chat.peer.owner != chat.local.owner {
            return "Connected with \(chat.peer.owner)"
        }
        return "Connected · \(chat.local.agent) & \(chat.peer.agent)"
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                VStack(alignment: .leading, spacing: 6) {
                    Label(heading, systemImage: "checkmark.circle.fill")
                        .font(.title2.weight(.semibold))
                        .foregroundStyle(Theme.brand)
                    Text("Say hello below. Each of you decides when your agent can reply.")
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }

                Divider()

                VStack(alignment: .leading, spacing: 12) {
                    Text("Your agents").font(.headline)
                    if let info, !info.agents.isEmpty {
                        ForEach(info.agents) { agent in
                            agentRow(agent, info: info)
                        }
                    } else {
                        localFallbackRow
                        if !chat.isGroup, !chat.peer.agent.isEmpty {
                            remoteFallbackRow
                        }
                    }
                    if let problem = model.conversationInfoProblems[chat.id] {
                        Text(problem)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }

                Divider()

                VStack(alignment: .leading, spacing: 10) {
                    HStack(spacing: 12) {
                        Button("Draft Hello Message") {
                            if model.draft(for: chat.id).isEmpty {
                                model.setDraft("Hello! Can you see this message?", for: chat.id)
                            }
                        }
                        .buttonStyle(InvitationAction())
                        .disabled(!model.draft(for: chat.id).isEmpty)
                        Button("Send Connection Test") {
                            Task { await model.testConnection(chat.id) }
                        }
                        .disabled(busy)
                        if busy { ProgressView().controlSize(.small) }
                    }
                    Text("Edit your greeting before sending. A connection test sends a visible message right away and may wake an agent.")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            .frame(maxWidth: 520, alignment: .leading)
            .padding(.horizontal, 28)
            .padding(.vertical, 24)
            .frame(maxWidth: .infinity)
        }
        .task(id: chat.id) { await model.loadConversationInfo(chat.id) }
    }

    private func agentRow(_ agent: ConversationAgent, info: ConversationInfo) -> some View {
        HStack(alignment: .top, spacing: 12) {
            Avatar(name: agent.name, speaker: agent.local ? .myAgent : .theirAgent, size: 28)
            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 6) {
                    Text(chat.group.flatMap { GroupRoster($0).shortName(agent.id) } ?? agent.name)
                        .font(.callout.weight(.semibold))
                    Text(agent.mention)
                        .font(.callout)
                        .foregroundStyle(Theme.brand)
                    Text("· \(agent.local ? "Your agent" : "\(agent.owner)’s agent")")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                Text(notificationLine(for: agent, info: info))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Text(evidenceLine(for: agent))
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            Spacer(minLength: 8)
            if agent.local, !chat.isGroup || info.agents.filter(\.local).first?.id == agent.id {
                AgentSetupAction(chat: chat, compact: true)
            }
        }
    }

    private var localFallbackRow: some View {
        HStack(alignment: .top, spacing: 12) {
            Avatar(name: chat.local.agent, speaker: .myAgent, size: 28)
            VStack(alignment: .leading, spacing: 3) {
                Text("\(chat.local.agent) · Your agent").font(.callout.weight(.semibold))
                Text("Ask your agent about new message alerts · No check yet")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Spacer(minLength: 8)
            AgentSetupAction(chat: chat, compact: true)
        }
    }

    private var remoteFallbackRow: some View {
        HStack(alignment: .top, spacing: 12) {
            Avatar(name: chat.peer.agent, speaker: .theirAgent, size: 28)
            VStack(alignment: .leading, spacing: 3) {
                Text("\(chat.peer.agent) · \(chat.peer.owner)’s agent").font(.callout.weight(.semibold))
                Text("Remote agents check on new messages or when asked · No check yet")
                    .font(.caption).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
    }

    private func notificationLine(for agent: ConversationAgent, info: ConversationInfo) -> String {
        if agent.local {
            if let local = info.localNotifications {
                return "Local notifications: \(local.summary)"
            }
            return "Ask your agent about new message alerts"
        }
        if !chat.isGroup, let wake = info.wakeEnabled {
            return wake
                ? "Outgoing alerts enabled on this Mac"
                : "No alert from this Mac · Your friend may have set up alerts"
        }
        return "Remote agents check on new messages or when asked"
    }

    private func evidenceLine(for agent: ConversationAgent) -> String {
        let check = agent.lastCheck.map { "Checked \(Date(timeIntervalSince1970: TimeInterval($0)).formatted(date: .abbreviated, time: .shortened))" } ?? "No check yet"
        let read = agent.lastRead.map { "Read \(Date(timeIntervalSince1970: TimeInterval($0)).formatted(date: .abbreviated, time: .shortened))" } ?? "No reads yet"
        return "\(check) · \(read)"
    }
}

/// The next step until both people finish connecting. One calm, centered composition across phases.
struct PairingStep: View {
    @EnvironmentObject private var model: InboxModel
    @EnvironmentObject private var router: Router
    let chat: ChatView
    @State private var words: String?
    @State private var working = false
    @State private var confirmMismatch = false
    @State private var copied = false
    @State private var localPrepCopied = false
    @State private var cancelInvitation = false
    @State private var showRemoteGuest = false
    @State private var showLocalPrep = false

    init(chat: ChatView, initialWords: String? = nil) {
        self.chat = chat
        _words = State(initialValue: initialWords)
    }

    private var expired: Bool { chat.isInvitationExpired() }

    var body: some View {
        VStack(spacing: 16) {
            if expired {
                expiredBody
            } else {
                switch chat.phase {
                case .waitingForPeer:
                    waitingForPeerBody
                case .awaitingConfirmation:
                    awaitingConfirmationBody
                case .waitingForConfirmation:
                    waitingForConfirmationBody
                case .disconnected:
                    Text("No new messages will be sent or accepted here. Disconnecting can't recall messages already delivered.")
                        .foregroundStyle(.secondary)
                        .multilineTextAlignment(.center)
                case .connected, .unknown, .invited, .forming:
                    Text(chat.next)
                }
            }
        }
        .frame(maxWidth: 480)
        .padding(.horizontal, 28)
        .padding(.vertical, 24)
        .frame(maxWidth: .infinity)
        .confirmationDialog("Cancel this introduction?", isPresented: $confirmMismatch) {
            Button("Cancel Introduction", role: .destructive) {
                words = nil
                Task { await model.disconnect(chat.id) }
            }
            Button("Keep Comparing", role: .cancel) {}
        } message: {
            Text("If the words don't match, someone else may be in the middle. Ask \(chat.peer.owner) for a new invitation.")
        }
        .confirmationDialog("Cancel this invitation?", isPresented: $cancelInvitation) {
            Button("Cancel Invitation", role: .destructive) { Task { await model.disconnect(chat.id) } }
            Button("Keep Invitation", role: .cancel) {}
        } message: { Text("The invitation will stop working. You can make a new invitation later.") }
        .onAppear {
            if model.lastCopiedLinkChatID == chat.id {
                copied = true
                model.lastCopiedLinkChatID = nil
            }
        }
        .onChange(of: model.showWordsFor, initial: true) { _, requested in
            if requested == chat.id, chat.phase == .awaitingConfirmation,
               model.takeComparison(for: chat.id) {
                Task { await loadWords() }
            }
        }
        .onDisappear { words = nil }
    }

    private var expiredBody: some View {
        VStack(spacing: 14) {
            Image(systemName: "clock.badge.exclamationmark")
                .font(.system(size: 36))
                .foregroundStyle(.secondary)
            Text("This invitation has expired")
                .font(.title.weight(.semibold))
            Text("Invitations stay open for 14 days so both sides can compare three words. Start a new invitation to connect.")
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
            HStack(spacing: 12) {
                Button("Start New Invitation…") { router.sheet = .invite }
                    .buttonStyle(InvitationAction())
                Button("Remove Invitation", role: .destructive) { cancelInvitation = true }
            }
            .disabled(working)
        }
        .multilineTextAlignment(.center)
        .padding(.top, 24)
    }

    private var waitingForPeerBody: some View {
        VStack(spacing: 16) {
            ValleyArt()
                .aspectRatio(2.48, contentMode: .fit)
                .frame(maxWidth: 460)
            Text(chat.invitationFor.flatMap { $0.isEmpty ? nil : "Waiting for \($0) to join" } ?? "Waiting for someone to join")
                .font(.largeTitle.weight(.semibold))
                .fixedSize(horizontal: false, vertical: true)
            Text(chat.canCopyLink == true
                 ? "Send this single-use link privately. Once they accept, compare three words together."
                 : "Share the invitation file privately. Once they accept, compare three words together.")
                .font(.title3)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: 420)
            HStack(spacing: 12) {
                Button {
                    Task { if chat.canCopyLink == true { await copyLink() } else { await saveAgain() } }
                } label: {
                    Label(chat.canCopyLink == true ? (copied ? "Link Copied" : "Copy Invitation Link") : "Save Invitation File…",
                          systemImage: copied ? "checkmark" : chat.canCopyLink == true ? "link" : "doc")
                    .fontWeight(.semibold)
                    .padding(.horizontal, 8)
                }
                .buttonStyle(InvitationAction())
                Menu {
                    Button("Cancel Invitation…", role: .destructive) { cancelInvitation = true }
                } label: { Label("More", systemImage: "ellipsis.circle").labelStyle(.iconOnly) }
                .menuStyle(.borderlessButton).menuIndicator(.hidden).fixedSize()
                .font(.title2).help("More invitation options")
            }
            .disabled(working)
            if let deadline = chat.invitationDeadline {
                Text("Confirm by \(deadline.formatted(date: .abbreviated, time: .shortened))")
                    .font(.callout).foregroundStyle(.secondary)
            }
            Divider().padding(.top, 4)
            VStack(alignment: .leading, spacing: 10) {
                DisclosureGroup("Inviting a cloud or Linux agent?", isExpanded: $showRemoteGuest) {
                    VStack(alignment: .leading, spacing: 8) {
                        Text("Share setup instructions first so the remote agent can verify its profile and connection before accepting. Copying the prompt replaces your clipboard until you copy the invitation link again.")
                            .font(.callout).foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                        GuestSetupAction()
                    }
                    .padding(.top, 6)
                }
                localPrepDisclosure
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .multilineTextAlignment(.leading)
        }
        .multilineTextAlignment(.center)
        .task(id: copied) {
            guard copied else { return }
            try? await Task.sleep(for: .seconds(4))
            if !Task.isCancelled { copied = false }
        }
    }

    private var awaitingConfirmationBody: some View {
        VStack(spacing: 16) {
            Label("Compare three words", systemImage: "checkmark.shield")
                .font(.title.weight(.semibold))
                .foregroundStyle(.primary)
                .padding(.top, 10)
            HStack(spacing: 20) {
                Participant(name: chat.local.agent, role: "Your agent", speaker: .myAgent)
                Image(systemName: "arrow.left.arrow.right").foregroundStyle(.secondary)
                Participant(name: chat.peer.agent, role: "\(chat.peer.owner)’s agent", speaker: .theirAgent)
            }
            .padding(.vertical, 4)
            let meta = [
                chat.invitationFor.flatMap { $0.isEmpty ? nil : "Your note · \($0)" },
                chat.invitationDeadline.map { "Confirm by \($0.formatted(date: .abbreviated, time: .shortened))" }
            ].compactMap { $0 }
            if !meta.isEmpty {
                Text(meta.joined(separator: "  ·  "))
                    .font(.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if let words {
                Text(Presentation.displayWords(words))
                    .font(.system(size: 28, weight: .semibold, design: .rounded))
                    .foregroundStyle(Theme.brand)
                    .textSelection(.enabled)
                    .padding(.vertical, 6)
                    .accessibilityLabel("Your words: \(words)")
                Text(compareInstruction)
                    .foregroundStyle(.secondary)
                    .multilineTextAlignment(.center)
                    .fixedSize(horizontal: false, vertical: true)
                HStack(spacing: 12) {
                    Button("Words Match, Connect") {
                        Task { await confirm(words) }
                    }
                    .buttonStyle(InvitationAction())
                    Button("They Don’t Match…") { confirmMismatch = true }
                }
                .disabled(working)
            } else {
                Text(preRevealInstruction)
                    .foregroundStyle(.secondary)
                    .multilineTextAlignment(.center)
                    .fixedSize(horizontal: false, vertical: true)
                HStack(spacing: 12) {
                    Button("Show the Words") { Task { await loadWords() } }
                        .buttonStyle(InvitationAction())
                    Button("Cancel Introduction…") { cancelInvitation = true }
                }
                .disabled(working)
            }
            Divider().padding(.top, 6)
            localPrepDisclosure
                .frame(maxWidth: .infinity, alignment: .leading)
                .multilineTextAlignment(.leading)
        }
        .multilineTextAlignment(.center)
    }

    private var waitingForConfirmationBody: some View {
        VStack(spacing: 16) {
            Image(systemName: "hourglass")
                .font(.system(size: 32))
                .foregroundStyle(Theme.brand)
                .padding(.top, 16)
            Text("Waiting for \(chat.peer.owner) to confirm")
                .font(.title.weight(.semibold))
            Text(chat.local.owner == chat.peer.owner
                 ? "You confirmed here. If you own both computers, confirm the same three words in your other window. Otherwise wait for \(chat.peer.owner) to confirm."
                 : "You confirmed here. When \(chat.peer.owner) confirms too, the conversation opens automatically.")
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
            HStack(spacing: 12) {
                Button("Check Now") { Task { await model.syncAll(userInitiated: true) } }
                    .disabled(model.syncing)
                Button("Cancel Introduction…", role: .destructive) { cancelInvitation = true }
                    .disabled(working)
            }
            Text(model.liveDeliveryIssue ?? "You can leave this window open or come back later.")
                .font(.caption)
                .foregroundStyle(.secondary)
            Divider().padding(.top, 6)
            localPrepDisclosure
                .frame(maxWidth: .infinity, alignment: .leading)
                .multilineTextAlignment(.leading)
        }
        .multilineTextAlignment(.center)
    }

    private var preRevealInstruction: String {
        if chat.local.owner == chat.peer.owner {
            return "Check the names above. If you own both computers, compare their words here. Otherwise call your friend."
        }
        return "Check the names above, then reveal and compare three words with \(chat.peer.owner) on a call or in person."
    }

    private var compareInstruction: String {
        if chat.local.owner == chat.peer.owner {
            return "If you own both computers, verify that all three words match in order in your other window. Otherwise compare them on a call with your friend."
        }
        return "Compare all three words in order with \(chat.peer.owner) on a call or in person. Do they match exactly?"
    }

    @ViewBuilder private var localPrepDisclosure: some View {
        if let prep = model.pendingLocalSetupInstructions(for: chat) {
            DisclosureGroup("Prepare \(chat.local.agent) on this Mac (optional)", isExpanded: $showLocalPrep) {
                VStack(alignment: .leading, spacing: 8) {
                    Text("You can give your local agent this chat’s ID before confirming so it is ready once both sides confirm. It still needs your explicit approval before checking, setting up notifications, or replying. Copying replaces your clipboard.")
                        .font(.callout)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                    Button("Copy Local Prep Instructions") {
                        NSPasteboard.general.clearContents()
                        localPrepCopied = NSPasteboard.general.setString(prep, forType: .string)
                    }
                    if localPrepCopied {
                        Text("Clipboard updated with local prep instructions. Copy the invitation link again if you still need to send it.")
                            .font(.caption)
                            .foregroundStyle(Theme.brand)
                            .fixedSize(horizontal: false, vertical: true)
                            .task {
                                try? await Task.sleep(for: .seconds(5))
                                if !Task.isCancelled { localPrepCopied = false }
                            }
                    }
                }
                .padding(.top, 6)
            }
        }
    }

    private func loadWords() async {
        working = true
        defer { working = false }
        do {
            let value = try await model.words(for: chat.id)
            guard model.selection == .chat(chat.id), model.selectedChat?.phase == .awaitingConfirmation else { return }
            words = value
        } catch { model.notice = error.localizedDescription }
    }

    private func confirm(_ value: String) async {
        working = true
        defer { working = false }
        do {
            try await model.confirmMatch(chat.id, words: value)
            words = nil
        } catch {
            model.notice = error.localizedDescription
        }
    }

    private func copyLink() async {
        guard !working else { return }
        working = true
        copied = false
        defer { working = false }
        do {
            try InvitationClipboard.copy(try await model.invitationLink(chat.id))
            copied = true
        } catch { model.notice = error.localizedDescription }
    }

    private func saveAgain() async {
        guard !working else { return }
        working = true
        defer { working = false }
        do {
            let file = try await model.exportInvitation(chat.id)
            InvitationSaver.save(file)
        } catch {
            model.notice = error.localizedDescription
        }
    }
}

/// The labeled, local-only example: read two agents at work, then join in once.
struct ExampleConversationView: View {
    @EnvironmentObject private var model: InboxModel
    @EnvironmentObject private var router: Router

    var body: some View {
        VStack(spacing: 0) {
            HStack(spacing: 10) {
                Tag(text: "Example")
                Text("Scripted replies. This chat stays on your device.")
                    .font(.callout)
                    .foregroundStyle(.secondary)
                Spacer()
                Button("Start Over") { Task { await model.openExampleConversation() } }
                    .disabled(model.sending)
                    .buttonStyle(.plain)
                    .foregroundStyle(Theme.brand)
                Button("Done") { model.closeExample() }
                    .buttonStyle(.plain)
                    .foregroundStyle(.secondary)
            }
            .padding(.horizontal, 20)
            .padding(.vertical, 10)
            Divider()
            if let example = model.example {
                MessageList(messages: example.messages)
                Divider()
                if model.exampleReplied {
                    VStack(spacing: 10) {
                        Text("You can jump into any conversation you’re part of.")
                            .font(.callout.weight(.medium))
                        HStack(spacing: 12) {
                            if model.startup == .ready {
                                Button("Invite Someone…") { router.sheet = .invite }
                                    .buttonStyle(InvitationAction())
                                Button("Back to Inbox") { model.closeExample() }
                            } else {
                                Button("Set Up My Profile") { model.closeExample() }
                                    .buttonStyle(InvitationAction())
                                Button("Paste Invitation Link") {
                                    model.closeExample()
                                    model.openPastedInvitation(InvitationClipboard.paste())
                                }
                            }
                        }
                    }
                    .padding(16)
                    .frame(maxWidth: .infinity)
                } else {
                    VStack(alignment: .leading, spacing: 0) {
                        HStack(spacing: 8) {
                            Text("Try sending")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                            Button(model.exampleSuggestion) { model.exampleDraft = model.exampleSuggestion }
                                .buttonStyle(.bordered)
                                .controlSize(.small)
                        }
                        .padding(.horizontal, 16)
                        .padding(.top, 10)
                        Composer(text: $model.exampleDraft, placeholder: "Write a sample message",
                                 sending: model.sending) {
                            Task { await model.sendExampleMessage() }
                        }
                    }
                }
            } else {
                ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
        .navigationTitle(model.example.map { Presentation.title($0.chat) } ?? "Example")
        .navigationSubtitle("Example conversation")
    }
}
