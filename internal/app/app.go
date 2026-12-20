// Package app owns Hilltop's conversation behavior independently of the CLI.
package app

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/relay"
)

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
func (s *Service) read(fn func(*State) error) error {
	var st State
	if err := s.Store.Read(&st); err != nil {
		return err
	}
	return fn(&st)
}

func (s *Service) update(fn func(*State) error) error {
	var st State
	return s.Store.Update(&st, func() error {
		if st.Conversations == nil {
			st.Conversations = map[string]*Conversation{}
		}
		return fn(&st)
	})
}
func validName(v string) bool {
	if !utf8.ValidString(v) || strings.TrimSpace(v) != v || len(v) == 0 || len(v) > 64 {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func validIdentity(i Identity) bool { return validName(i.Owner) && validName(i.Agent) }

// introductionIdentity copies the profile so the choice stays with this chat.
func introductionIdentity(profile Identity, agent *string) (Identity, error) {
	if !validIdentity(profile) {
		return Identity{}, errors.New("run init first")
	}
	if agent != nil {
		if !validName(*agent) {
			return Identity{}, errors.New("agent name must be 1–64 bytes of UTF-8 without control characters or surrounding whitespace")
		}
		profile.Agent = *agent
	}
	return profile, nil
}

// Profile reads labels only. An uninitialized store returns two empty strings.
func (s *Service) Profile() (Identity, error) {
	var profile Identity
	err := s.read(func(st *State) error {
		profile = st.Profile
		return nil
	})
	return profile, err
}

func (s *Service) Init(i Identity) error {
	return s.update(func(st *State) error {
		if !validIdentity(i) {
			return errors.New("owner and agent names must be 1–64 bytes with no control characters")
		}
		if st.Profile.Owner != "" {
			return errors.New("already initialized; use a separate state directory for another person")
		}
		st.Profile = i
		return nil
	})
}
func lookup(st *State, id string) (*Conversation, error) {
	c := st.Conversations[id]
	if c == nil {
		return nil, errors.New("conversation not found; use status to list local conversations")
	}
	return c, nil
}
func (s *Service) view(c *Conversation) View {
	if c.Group != nil {
		v := inboxView(c, groupView(c))
		v.LocalAgentParticipant = c.pinnedAgent()
		return v
	}
	v := View{LocalAgentParticipant: c.pinnedAgent(), SupportsAgentRosters: c.Invitation.Version == 2 && c.Confirmed && c.PeerConfirmed && !c.Closed && c.AgentRostersAdvertised && c.PeerSupportsAgentRosters, CanCopyLink: s.canCopyLink(c), SupportsGroups: c.Invitation.Version == 2 && c.PeerSupportsGroups, SupportsReads: c.Invitation.Version == 2, ID: c.ID, Status: "waiting_for_peer", Local: c.Local, Peer: c.Peer, Queued: len(c.Outbox), Messages: len(c.Messages), Next: "Hand off the private invitation, then sync."}
	if !c.Closed && !(c.Confirmed && c.PeerConfirmed) {
		v.Expires = c.Expires
	}
	if c.Peer.Owner != "" {
		v.Status = "awaiting_confirmation"
		v.Next = "Write matching words to a private file, compare through your trusted channel, then confirm."
	}
	if c.Confirmed {
		v.Status = "waiting_for_confirmation"
		v.Next = "Ask your peer to confirm, then sync."
	}
	if c.Confirmed && c.PeerConfirmed {
		v.Status = "connected"
		v.Next = "Send as user or agent; sync to receive messages and arrival receipts."
		v.SupportsTyping = c.Invitation.Version == 2 && !c.Closed && c.PeerSupportsTyping
		if live := c.typing(s.now().Unix()); len(live) > 0 {
			v.Typing = live
		}
	}
	if c.Closed {
		v.Status = "disconnected"
		v.ClosePending = c.ClosePending
		v.Next = "History remains readable."
		if c.ClosePending {
			v.Next += " Sync to notify the relay when reachable."
		}
	}
	return inboxView(c, v)
}
func (s *Service) Status(id string) ([]View, error) {
	out := []View{}
	e := s.read(func(st *State) error {
		if id != "" {
			c, e := lookup(st, id)
			if e != nil {
				return e
			}
			out = append(out, s.view(c))
			return nil
		}
		for _, c := range st.Conversations {
			out = append(out, s.view(c))
		}
		return nil
	})
	return out, e
}
func (s *Service) Invite(ctx context.Context, base string, ttl time.Duration) (View, []byte, error) {
	return s.InviteVersion(ctx, base, ttl, 0)
}

// InviteVersion keeps explicit loopback v1 compatible; hosted defaults to v2.
func (s *Service) InviteVersion(ctx context.Context, base string, ttl time.Duration, version int) (View, []byte, error) {
	return s.InviteWithAgent(ctx, base, ttl, version, nil)
}

// InviteWithAgent selects the inviter's agent for a new chat. A nil agent uses the profile default.
func (s *Service) InviteWithAgent(ctx context.Context, base string, ttl time.Duration, version int, agent *string) (View, []byte, error) {
	return s.inviteWithAgent(ctx, base, ttl, version, agent, false)
}

func (s *Service) inviteWithAgent(ctx context.Context, base string, ttl time.Duration, version int, agent *string, link bool) (View, []byte, error) {
	var c *Conversation
	if base == "" {
		if err := s.read(func(st *State) error {
			if st.Mailbox == nil {
				return errors.New("configure mailbox or pass a loopback --relay")
			}
			base = st.Mailbox.Relay
			return nil
		}); err != nil {
			return View{}, nil, err
		}
	}
	if version == 0 {
		version = 1
		if strings.HasPrefix(base, "https:") {
			version = 2
		}
	}
	if link && !supportsInvitationLink(version, base) {
		return View{}, nil, unsupportedInvitationLink()
	}
	if (version != 1 && version != 2) || (strings.HasPrefix(base, "https:") && version != 2) {
		return View{}, nil, errors.New("unsupported invitation protocol")
	}
	if e := relay.ValidateURL(base); e != nil {
		return View{}, nil, e
	}
	if !validTime(s.now().Unix()) {
		return View{}, nil, errors.New("check the system clock before creating an invitation")
	}
	if ttl < time.Minute || ttl > relay.MaxInvitationLifetime {
		return View{}, nil, errors.New("invitation lifetime must be between 1m and 336h (14 days)")
	}
	e := s.update(func(st *State) error {
		if strings.HasPrefix(base, "https:") && (st.Mailbox == nil || st.Mailbox.Relay != base) {
			return errors.New("import a private sender grant before creating hosted invitations")
		}
		local, e := introductionIdentity(st.Profile, agent)
		if e != nil {
			return e
		}
		if len(st.Conversations) >= 128 {
			return errors.New("pilot conversation limit reached; use a fresh state directory")
		}
		private, public, e := cryptokit.Keypair()
		if e != nil {
			return e
		}
		inv := Invite{Version: version, ID: cryptokit.ID(), Relay: strings.TrimRight(base, "/"), Public: public, Person: local, Expires: s.now().Add(ttl).Unix(), Token: cryptokit.Token()}
		c = &Conversation{ID: inv.ID, Relay: inv.Relay, Private: private, Public: [2][]byte{public, nil}, Auth: cryptokit.Token(), Invitation: inv, Local: local, Expires: inv.Expires, Seen: map[string]bool{}}
		st.Conversations[c.ID] = c
		return nil
	})
	if e != nil {
		return View{}, nil, e
	}
	if _, e = s.Sync(ctx, c.ID); e != nil {
		return s.view(c), nil, e
	}
	var b []byte
	if link {
		b, e = s.ExportInviteLink(c.ID)
	} else {
		b, e = s.ExportInvite(c.ID)
	}
	return s.view(c), b, e
}
func ParseInvite(b []byte, now time.Time) (Invite, error) {
	// Links and old files converge before any ordinary validation or acceptance.
	if len(b) > maxInvitationLink+2 {
		return Invite{}, errors.New("invitation exceeds input limit")
	}
	trimmed := bytes.TrimSpace(b)
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		decoded, err := decodeInvitationLink(trimmed)
		if err != nil {
			return Invite{}, err
		}
		i, err := parseInviteJSON(decoded, now)
		if err == nil && !supportsInvitationLink(i.Version, i.Relay) {
			return Invite{}, unsupportedInvitationLink()
		}
		return i, err
	}
	return parseInviteJSON(b, now)
}

func parseInviteJSON(b []byte, now time.Time) (Invite, error) {
	var i Invite
	if len(b) > maxInvitationJSON || json.Unmarshal(b, &i) != nil || (i.Version != 1 && i.Version != 2) || len(i.ID) != 32 || len(i.Token) != 64 || len(i.Public) != 32 || !validIdentity(i.Person) {
		return i, errors.New("invalid invitation")
	}
	if x, e := hex.DecodeString(i.ID); e != nil || len(x) != 16 {
		return i, errors.New("invalid invitation")
	}
	if x, e := hex.DecodeString(i.Token); e != nil || len(x) != 32 {
		return i, errors.New("invalid invitation")
	}
	if e := relay.ValidateURL(i.Relay); e != nil {
		return i, e
	}
	if i.Version == 1 && strings.HasPrefix(i.Relay, "https:") {
		return i, errors.New("HTTPS requires protocol v2")
	}
	if relay.InvitationTooFar(i.Expires, now) {
		return i, errors.New("invitation lifetime exceeds limit")
	}
	if now.Unix() >= i.Expires {
		return i, errors.New("invitation expired")
	}
	return i, nil
}

// Preview is deliberately local and never spends an invitation or reveals its capability.
func (s *Service) Preview(b []byte) (map[string]any, error) {
	i, e := ParseInvite(b, s.now())
	if e != nil {
		return nil, e
	}
	return map[string]any{"id": i.ID, "inviter": i.Person, "expires": i.Expires, "relay": i.Relay, "next": "Choose your agent when accepting. Compare words before confirming."}, nil
}
func (s *Service) ExportInvite(id string) ([]byte, error) {
	var out []byte
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		if c.Side != 0 || c.Closed || c.Peer.Owner != "" || s.now().Unix() >= c.Expires {
			return errors.New("invitation no longer exportable")
		}
		out, e = json.Marshal(c.Invitation)
		return e
	})
	return out, e
}
func (s *Service) Accept(ctx context.Context, b []byte) (View, error) {
	return s.AcceptWithAgent(ctx, b, nil)
}

// AcceptWithAgent selects the guest's agent. A nil agent uses the profile default
// for a new chat and resumes the saved identity on retry.
func (s *Service) AcceptWithAgent(ctx context.Context, b []byte, agent *string) (View, error) {
	inv, e := ParseInvite(b, s.now())
	if e != nil {
		return View{}, e
	}
	e = s.update(func(st *State) error {
		local, e := introductionIdentity(st.Profile, agent)
		if e != nil {
			return e
		}
		if existing := st.Conversations[inv.ID]; existing != nil {
			if existing.Side == 1 && existing.Invitation.Token == inv.Token {
				if agent != nil && local != existing.Local {
					return errors.New("this invitation already has a different local agent. Use a new invitation to change agents")
				}
				return nil
			}
			return errors.New("conversation already exists locally")
		}
		if len(st.Conversations) >= 128 {
			return errors.New("pilot conversation limit reached")
		}
		private, public, e := cryptokit.Keypair()
		if e != nil {
			return e
		}
		st.Conversations[inv.ID] = &Conversation{ID: inv.ID, Relay: inv.Relay, Side: 1, Private: private, Public: [2][]byte{inv.Public, public}, Auth: cryptokit.Token(), Invitation: inv, Local: local, Peer: inv.Person, Expires: inv.Expires, Seen: map[string]bool{}}
		return nil
	})
	if e != nil {
		return View{}, e
	}
	return s.Sync(ctx, inv.ID)
}
func (s *Service) Words(id string) ([]byte, error) {
	var out []byte
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		if c.Closed || c.Peer.Owner == "" {
			return errors.New("sync with the accepting peer before comparing words")
		}
		key, e := c.key()
		if e != nil {
			return e
		}
		out = []byte(cryptokit.Words(key) + "\n")
		return nil
	})
	return out, e
}

// Confirm records a local decision first. Wrong words close the introduction durably.
func (s *Service) Confirm(ctx context.Context, id string, words []byte) (View, error) {
	mismatch := false
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		if c.Closed {
			return errors.New("conversation disconnected")
		}
		if c.Peer.Owner == "" {
			return errors.New("sync before confirming")
		}
		if c.Confirmed {
			return nil
		}
		key, e := c.key()
		if e != nil {
			return e
		}
		expected := cryptokit.Words(key)
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(string(words))), []byte(expected)) != 1 {
			closeConversation(c)
			mismatch = true
			return nil
		}
		p, e := c.seal(payload{ID: cryptokit.ID(), Kind: "confirm", SupportsAgentRosters: c.Invitation.Version == 2, SupportsGroups: c.Invitation.Version == 2, SupportsTyping: c.Invitation.Version == 2})
		if e != nil {
			return e
		}
		c.GroupsAdvertised = c.Invitation.Version == 2
		c.TypingAdvertised = c.Invitation.Version == 2
		c.AgentRostersAdvertised = c.Invitation.Version == 2
		c.Confirmation = p.Data
		c.Confirmed = true
		return nil
	})
	if e != nil {
		return View{}, e
	}
	if mismatch {
		return View{}, errors.New("words did not match; introduction disconnected locally, sync to cancel at relay")
	}
	return s.Sync(ctx, id)
}
func closeConversation(c *Conversation) {
	c.Closed = true
	c.ClosePending = true
	c.Outbox = nil
	for j := range c.Messages {
		m := &c.Messages[j]
		if m.Outgoing && !m.Arrived {
			m.Canceled = true
		}
	}
}
func (s *Service) Disconnect(id string) (View, error) {
	var out View
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		if c.Group != nil {
			closeGroup(c)
		} else {
			closeConversation(c)
		}
		out = s.view(c)
		return nil
	})
	return out, e
}
func (s *Service) History(id string) ([]Message, error) {
	out := []Message{}
	e := s.read(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		out = append(out, c.Messages...)
		return nil
	})
	return out, e
}
func validBody(body string) bool {
	if !utf8.ValidString(body) || strings.TrimSpace(body) == "" || len(body) > 8192 {
		return false
	}
	for _, r := range body {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

// Send commits the encrypted outbox and local history; sync handles transport separately.
func (s *Service) Send(id, author, body, reply string) (Message, error) {
	return s.SendParticipant(id, author, body, reply, "")
}

func (s *Service) SendParticipant(id, author, body, reply, selected string) (Message, error) {
	var m Message
	err := s.update(func(st *State) error {
		c, err := lookup(st, id)
		if err != nil {
			return err
		}
		m, err = s.queueMessage(c, author, body, reply, selected, MessageMetadata{})
		return err
	})
	return m, err
}
