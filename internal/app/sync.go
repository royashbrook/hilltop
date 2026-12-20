package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/relay"
)

func (s *Service) call(ctx context.Context, c *Conversation, op string, custom func(*relay.Request)) (relay.Response, error) {
	r := relay.Request{Version: c.Invitation.Version, Op: op, ID: c.ID, Side: c.Side, Auth: c.Auth}
	if custom != nil {
		custom(&r)
	}
	return s.Relay.Call(ctx, c.Relay, r)
}
func (s *Service) absorb(c *Conversation, r relay.Response) error {
	if r.Closed {
		closeConversation(c)
		c.ClosePending = false
		return nil
	}
	if len(r.Public) > 0 {
		if len(r.Public) != 32 {
			return errors.New("invalid peer key")
		}
		if len(c.Public[1-c.Side]) > 0 && hex.EncodeToString(c.Public[1-c.Side]) != hex.EncodeToString(r.Public) {
			return errors.New("peer key changed; disconnect this conversation")
		}
		c.Public[1-c.Side] = r.Public
		if c.Side == 0 && c.Peer.Owner == "" {
			key, e := c.baseKey()
			if e != nil {
				return e
			}
			b, e := cryptokit.Open(key, r.Handshake, c.ID+"/handshake")
			if e != nil {
				return e
			}
			if json.Unmarshal(b, &c.Peer) != nil || !validIdentity(c.Peer) {
				return errors.New("invalid peer identity")
			}
		}
	}
	if len(r.Confirm) > 0 {
		p, e := c.open(r.Confirm)
		if e != nil {
			return e
		}
		if p.Kind != "confirm" {
			return errors.New("invalid peer confirmation")
		}
		c.PeerConfirmed = true
		if p.SupportsAgentRosters && c.Invitation.Version == 2 {
			c.PeerSupportsAgentRosters = true
		}
		if p.SupportsGroups && c.Invitation.Version == 2 {
			c.PeerSupportsGroups = true
		}
		if p.SupportsTyping && c.Invitation.Version == 2 {
			c.PeerSupportsTyping = true
		}
	}
	return nil
}
func (s *Service) flush(ctx context.Context, c *Conversation) error {
	for len(c.Outbox) > 0 {
		packet := c.Outbox[0]
		r, e := s.call(ctx, c, "send", func(r *relay.Request) { r.Packet = packet })
		if e != nil {
			return e
		}
		if r.Closed {
			closeConversation(c)
			c.ClosePending = false
			return nil
		}
		for j := range c.Messages {
			if c.Messages[j].ID == packet.ID {
				c.Messages[j].Sent = true
			}
		}
		c.Outbox = c.Outbox[1:]
	}
	return nil
}
func (s *Service) Sync(ctx context.Context, id string) (View, error) {
	isGroup := false
	if err := s.read(func(st *State) error {
		c, e := lookup(st, id)
		if e == nil {
			isGroup = c.Group != nil
		}
		return e
	}); err != nil {
		return View{}, err
	}
	if isGroup {
		return s.syncGroup(ctx, id)
	}
	var out View
	var ack []string
	var address string
	var auth string
	var side, version int
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		address = c.Relay
		auth = c.Auth
		side = c.Side
		version = c.Invitation.Version
		if c.Closed {
			if c.ClosePending {
				_, e := s.call(ctx, c, "close", nil)
				if e != nil {
					return e
				}
				c.ClosePending = false
			}
			out = s.view(c)
			return nil
		}
		if !c.Admitted {
			op := "create"
			if c.Side == 1 {
				op = "accept"
			}
			r, e := s.call(ctx, c, op, func(r *relay.Request) {
				if c.Side == 0 && c.Invitation.Version == 2 && c.Relay == relay.ApprovedOrigin {
					if st.Mailbox == nil || st.Mailbox.Relay != c.Relay {
						return
					}
					r.Grant = st.Mailbox.Token
				}
				r.InviteHash = cryptokit.Hash(c.Invitation.Token)
				r.Public = c.Public[c.Side]
				r.Expires = c.Expires
				if c.Side == 1 {
					key, err := c.baseKey()
					if err == nil {
						b, _ := json.Marshal(c.Local)
						r.Handshake, _ = cryptokit.Seal(key, b, c.ID+"/handshake")
					}
				}
			})
			if e != nil {
				return e
			}
			c.Admitted = true
			if e = s.absorb(c, r); e != nil {
				return e
			}
		}
		if c.Closed {
			out = s.view(c)
			return nil
		}
		r, e := s.call(ctx, c, "poll", nil)
		if e != nil {
			return e
		}
		if e = s.absorb(c, r); e != nil {
			return e
		}
		if c.Closed {
			out = s.view(c)
			return nil
		}
		// Commit and acknowledge the inbox even when the outbound queue is full.
		// A repeated confirmation must not replace the packet snapshot from poll.
		packets := r.Packets
		if len(packets) > 256 {
			return errors.New("relay inbox exceeds limit")
		}
		if c.Confirmed {
			r, e = s.call(ctx, c, "confirm", func(r *relay.Request) { r.Packet.Data = c.Confirmation })
			if e != nil {
				return e
			}
			if e = s.absorb(c, r); e != nil {
				return e
			}
		}
		if c.Closed {
			out = s.view(c)
			return nil
		}
		if c.Confirmed && c.PeerConfirmed {
			// Existing v2 clients accept receipt packets and ignore additive fields.
			// Advertise once when upgrading an already-confirmed introduction.
			if c.Invitation.Version == 2 && (!c.GroupsAdvertised || !c.AgentRostersAdvertised || !c.TypingAdvertised) && len(c.Outbox) < 128 {
				packet, e := c.seal(payload{ID: cryptokit.ID(), Kind: "receipt", SupportsGroups: true, SupportsAgentRosters: true, SupportsTyping: true})
				if e != nil {
					return e
				}
				c.Outbox = append(c.Outbox, packet)
				c.GroupsAdvertised = true
				c.AgentRostersAdvertised = true
				c.TypingAdvertised = true
			}
			for _, packet := range packets {
				idBytes, idErr := hex.DecodeString(packet.ID)
				if idErr != nil || len(idBytes) != 16 || len(packet.Data) == 0 || len(packet.Data) > relay.MaxPacket {
					return errors.New("invalid relay envelope")
				}
				if c.Seen[packet.ID] {
					ack = append(ack, packet.ID)
					continue
				}
				p, e := c.open(packet.Data)
				if e != nil {
					return e
				}
				if p.ID != packet.ID {
					return errors.New("envelope identity mismatch")
				}
				if p.SupportsGroups && c.Invitation.Version == 2 {
					c.PeerSupportsGroups = true
				}
				if p.SupportsAgentRosters && c.Invitation.Version == 2 {
					c.PeerSupportsAgentRosters = true
				}
				if p.SupportsTyping && c.Invitation.Version == 2 {
					c.PeerSupportsTyping = true
				}
				switch p.Kind {
				case "typing":
					// Sent only to a peer that advertised support. A hint never blocks messages.
					c.receiveTyping(p, s.now().Unix())
				case "group":
					// Invalid or obsolete group changes must never block unrelated direct messages.
					if c.Invitation.Version == 2 {
						s.receiveGroupControl(st, c, p.Group)
					}
				case "message":
					if (c.Invitation.Version == 2 && !validTime(p.Time)) || !validBody(p.Body) || (p.Author != "user" && p.Author != "agent") || len(c.Messages) >= 4000 {
						return errors.New("invalid peer message or pilot history limit reached")
					}
					name := c.Peer.Owner
					if p.Author == "agent" {
						name = c.Peer.Agent
					}
					c.Messages = append(c.Messages, Message{MessageMetadata: c.metadata(p.wireMetadata, p.Author), Participant: c.actor(1-c.Side, p.Author, p.Time).Participant, ID: p.ID, Author: p.Author, Owner: c.Peer.Owner, Name: name, Body: p.Body, ReplyTo: p.Ref, Time: p.Time, Arrived: true, Sent: true})
					c.clearTyping(c.actor(1-c.Side, p.Author, 0).Participant, s.now().Unix())
					receipt, e := c.seal(payload{ID: cryptokit.ID(), Kind: "receipt", Ref: p.ID})
					if e != nil {
						return e
					}
					c.Outbox = append(c.Outbox, receipt)
				case "read":
					if e := s.receiveReads(c, p); e != nil {
						return e
					}
				case "receipt":
					for j := range c.Messages {
						if c.Messages[j].ID == p.Ref && len(p.Check) > 0 {
							c.receiveCheck(&c.Messages[j], p.Check, p.Author, p.Time, "", 1-c.Side)
						} else if c.Messages[j].Outgoing && c.Messages[j].ID == p.Ref {
							c.Messages[j].Arrived = true
						}
					}
				default:
					return errors.New("unexpected peer payload")
				}
				c.Seen[packet.ID] = true
				ack = append(ack, packet.ID)
			}
		}
		out = s.view(c)
		return nil
	})
	if e != nil {
		return View{}, e
	}
	// Arrival has been committed before the relay may discard its copy.
	if len(ack) > 0 {
		r, e := s.Relay.Call(ctx, address, relay.Request{Version: version, Op: "ack", ID: id, Side: side, Auth: auth, IDs: ack})
		if e != nil {
			return out, e
		}
		if r.Closed {
			return s.markRemoteClosed(id)
		}
	}
	// Newly persisted receipts can now be sent safely. A crash resends the same packet ID.
	e = s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		if !c.Closed && c.Confirmed && c.PeerConfirmed {
			if e = s.flush(ctx, c); e != nil {
				return e
			}
		}
		out = s.view(c)
		return nil
	})
	return out, e
}
func (s *Service) markRemoteClosed(id string) (View, error) {
	var out View
	e := s.update(func(st *State) error {
		c, e := lookup(st, id)
		if e != nil {
			return e
		}
		closeConversation(c)
		c.ClosePending = false
		out = s.view(c)
		return nil
	})
	return out, e
}
