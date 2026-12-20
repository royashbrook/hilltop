package app

import (
	"context"
	"errors"
	"sort"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/relay"
)

// A typing signal says a reply is coming. It carries no text. An actor sets it
// on purpose; a read, a check or a fetch never implies it.
const (
	typingLife = 75  // seconds a signal stays visible without a renewal
	typingSkew = 300 // seconds a peer clock may run ahead before a signal is dropped
)

// TypingInfo names one peer actor with a live signal. Until is local time.
type TypingInfo struct {
	Participant string `json:"participant"`
	Name        string `json:"name"`
	Role        string `json:"role"`
	Until       int64  `json:"until"`
}

// Typing sends one signal to the peer, best effort. A signal is never stored:
// one that cannot be delivered now is lost. So signals cannot fill the outbox or
// hold up a real message, and an old one is never sent late. Queued work goes
// first, in its usual order. The peer must have advertised support, because an
// older client refuses a payload kind it does not know.
func (s *Service) Typing(ctx context.Context, id, role, selected string) (View, error) {
	prepare := func(send bool) (c Conversation, p relay.Packet, err error) {
		err = s.read(func(st *State) error {
			conv, e := lookup(st, id)
			if e != nil {
				return e
			}
			if conv.Group != nil {
				return errors.New("typing is not available in group chats")
			}
			at := s.now().Unix()
			if _, e = conv.selectActor(role, selected, at); e != nil {
				return e
			}
			if conv.Invitation.Version != 2 || conv.Closed || !conv.Confirmed || !conv.PeerConfirmed {
				return errors.New("conversation is not connected")
			}
			if !send {
				return nil
			}
			if !conv.PeerSupportsTyping {
				return errors.New("the other side does not support typing signals yet; sync after they update")
			}
			if !validTime(at) {
				return errors.New("check the system clock before signaling")
			}
			c = *conv
			p, e = conv.seal(payload{ID: cryptokit.ID(), Kind: "typing", Author: role, Time: at})
			return e
		})
		return
	}
	if _, _, err := prepare(false); err != nil {
		return View{}, err
	}
	// The sync also learns a capability the peer advertised since the last one.
	v, err := s.Sync(ctx, id)
	if err != nil {
		return View{}, err
	}
	c, p, err := prepare(true)
	if err != nil {
		return View{}, err
	}
	r, err := s.call(ctx, &c, "send", func(r *relay.Request) { r.Packet = p })
	if err != nil {
		return View{}, err
	}
	// The peer may have ended the conversation since the sync a moment ago.
	if r.Closed {
		return s.markRemoteClosed(id)
	}
	return v, nil
}

// receiveTyping never fails: a stale or invalid hint is dropped so it cannot
// hold up messages behind it. The peer's time can shorten the signal's life but
// never extend it past typingLife on the local clock.
func (c *Conversation) receiveTyping(p payload, now int64) {
	if c.Invitation.Version != 2 || !validRole(p.Author) || !validTime(p.Time) || p.Time > now+typingSkew {
		return
	}
	// A late or reordered hint must not shorten or erase a live one from the same actor.
	id, until := c.actor(1-c.Side, p.Author, 0).Participant, min(p.Time, now)+typingLife
	if until <= now || until <= c.Typing[id] {
		return
	}
	if c.Typing == nil {
		c.Typing = map[string]int64{}
	}
	c.Typing[id] = until
}

// clearTyping ends one actor's signal, and drops any that have expired.
func (c *Conversation) clearTyping(participant string, now int64) {
	delete(c.Typing, participant)
	for id, until := range c.Typing {
		if until <= now {
			delete(c.Typing, id)
		}
	}
	if len(c.Typing) == 0 {
		c.Typing = nil
	}
}

// typing lists live signals only, so a stopped sender shows nothing after its
// signal runs out, with no further packet.
func (c *Conversation) typing(now int64) []TypingInfo {
	out := []TypingInfo{}
	if c.Closed || !c.Confirmed || !c.PeerConfirmed {
		return out
	}
	for _, a := range c.actors() {
		if until := c.Typing[a.Participant]; until > now {
			out = append(out, TypingInfo{Participant: a.Participant, Name: a.Name, Role: a.Role, Until: until})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Participant < out[j].Participant })
	return out
}
