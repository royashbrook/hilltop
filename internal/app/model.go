package app

import (
	"encoding/json"
	"time"

	"github.com/marcus/hilltop/internal/relay"
	"github.com/marcus/hilltop/internal/storage"
)

type Identity struct {
	Owner string `json:"owner"`
	Agent string `json:"agent"`
}
type Invite struct {
	Version int      `json:"version"`
	ID      string   `json:"id"`
	Relay   string   `json:"relay"`
	Public  []byte   `json:"public"`
	Person  Identity `json:"person"`
	Expires int64    `json:"expires"`
	Token   string   `json:"token"`
}
type Message struct {
	MessageMetadata
	Checks      []ReadRecord `json:"checks,omitempty"`
	ID          string       `json:"id"`
	Participant string       `json:"participant,omitempty"`
	DeliveredTo []string     `json:"deliveredTo,omitempty"`
	Author      string       `json:"author"`
	Owner       string       `json:"owner"`
	Name        string       `json:"name"`
	Body        string       `json:"body"`
	ReplyTo     string       `json:"reply_to,omitempty"`
	Time        int64        `json:"time"`
	Outgoing    bool         `json:"outgoing"`
	Sent        bool         `json:"sent"`
	Arrived     bool         `json:"arrived"`
	Reads       []ReadRecord `json:"reads,omitempty"`
	Canceled    bool         `json:"canceled"`
}
type payload struct {
	wireMetadata
	Check                json.RawMessage `json:"check,omitempty"`
	ID                   string
	Kind                 string
	Body                 string
	Author               string
	Ref                  string
	Time                 int64
	Refs                 []string      `json:",omitempty"`
	SupportsAgentRosters bool          `json:",omitempty"`
	SupportsGroups       bool          `json:",omitempty"`
	SupportsTyping       bool          `json:",omitempty"`
	Group                *groupControl `json:",omitempty"`
}
type Conversation struct {
	AgentChecks              map[string]int64 `json:",omitempty"`
	ID                       string
	LocalTitle               string           `json:",omitempty"`
	InvitationFor            string           `json:",omitempty"`
	AgentRostersAdvertised   bool             `json:",omitempty"`
	PeerSupportsAgentRosters bool             `json:",omitempty"`
	TypingAdvertised         bool             `json:",omitempty"`
	PeerSupportsTyping       bool             `json:",omitempty"`
	Typing                   map[string]int64 `json:",omitempty"`
	Wake                     *WakeState       `json:",omitempty"`
	Group                    *GroupState      `json:",omitempty"`
	Relay                    string
	Side                     int
	Private                  []byte
	Public                   [2][]byte
	Auth                     string
	Invitation               Invite
	Local                    Identity
	Peer                     Identity
	Expires                  int64
	Admitted                 bool
	Confirmed                bool
	GroupsAdvertised         bool `json:",omitempty"`
	PeerSupportsGroups       bool `json:",omitempty"`
	PeerConfirmed            bool
	Confirmation             []byte
	Closed                   bool
	ClosePending             bool
	Messages                 []Message
	Outbox                   []relay.Packet
	Seen                     map[string]bool
}
type State struct {
	Mailbox       *SenderGrant `json:",omitempty"`
	Profile       Identity
	Conversations map[string]*Conversation
}
type View struct {
	LocalAgentParticipant string       `json:"localAgentParticipant,omitempty"`
	LocalTitle            string       `json:"localTitle,omitempty"`
	InvitationFor         string       `json:"invitationFor,omitempty"`
	LastActivity          int64        `json:"lastActivity"`
	UnreadCount           int          `json:"unreadCount"`
	SupportsAgentRosters  bool         `json:"supportsAgentRosters,omitempty"`
	CanCopyLink           bool         `json:"canCopyLink,omitempty"`
	Expires               int64        `json:"expires,omitempty"`
	SupportsGroups        bool         `json:"supportsGroups,omitempty"`
	Group                 *GroupView   `json:"group,omitempty"`
	SupportsReads         bool         `json:"supportsReads"`
	SupportsTyping        bool         `json:"supportsTyping,omitempty"`
	Typing                []TypingInfo `json:"typing,omitempty"`
	ID                    string       `json:"id"`
	Status                string       `json:"status"`
	Local                 Identity     `json:"local"`
	Peer                  Identity     `json:"peer"`
	Queued                int          `json:"queued"`
	Messages              int          `json:"messages"`
	Next                  string       `json:"next"`
	ClosePending          bool         `json:"closePending,omitempty"`
}
type Service struct {
	Store storage.Store
	Relay relay.Transport
	Now   func() time.Time
}
