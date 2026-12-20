package app

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/relay"
)

// clock gives both services one adjustable time, so expiry needs no sleeping.
type clock struct{ at time.Time }

func (c *clock) now() time.Time  { return c.at }
func (c *clock) add(seconds int) { c.at = c.at.Add(time.Duration(seconds) * time.Second) }
func typingPair(t *testing.T) (fixture, string, *clock) {
	t.Helper()
	f, id := pairV2(t)
	c := &clock{at: time.Now()}
	f.a.Now, f.b.Now = c.now, c.now
	// Each side learns the other's capability from the confirmation or the upgrade receipt.
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	syncOK(t, f.b, id)
	return f, id, c
}
func typingOf(t *testing.T, s *Service, id string) []TypingInfo {
	t.Helper()
	v, err := s.Status(id)
	if err != nil || len(v) != 1 {
		t.Fatal("status failed", err)
	}
	return v[0].Typing
}

func TestTypingShowsExpiresAndClearsOnReply(t *testing.T) {
	f, id, c := typingPair(t)
	for _, s := range []*Service{f.a, f.b} {
		if v, _ := s.Status(id); !v[0].SupportsTyping {
			t.Fatal("capability was not learned on both sides")
		}
	}
	before, _ := f.a.History(id)
	if err := signal(f.b, id, "agent", ""); err != nil {
		t.Fatal(err)
	}
	if len(typingOf(t, f.b, id)) != 0 {
		t.Fatal("the sender shows its own signal")
	}
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	got := typingOf(t, f.a, id)
	if len(got) != 1 || got[0].Role != "agent" || got[0].Name != "Pine" || got[0].Until != c.at.Unix()+typingLife {
		t.Fatalf("signal not shown as the peer agent: %+v", got)
	}
	// A signal is not a message: no history, nothing unread, nothing for an agent listener.
	after, _ := f.a.History(id)
	v, _ := f.a.Status(id)
	if len(after) != len(before) || v[0].UnreadCount != 0 {
		t.Fatal("a signal became a message or an unread count")
	}
	// A sender that stops shows nothing once the life runs out, with no further packet.
	c.add(typingLife)
	if len(typingOf(t, f.a, id)) != 0 {
		t.Fatal("signal outlived its life")
	}
	// Renewed, then cleared by the reply itself.
	if err := signal(f.b, id, "agent", ""); err != nil {
		t.Fatal(err)
	}
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	if len(typingOf(t, f.a, id)) != 1 {
		t.Fatal("renewal not shown")
	}
	if _, err := f.b.Send(id, "agent", "synthetic reply", ""); err != nil {
		t.Fatal(err)
	}
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	if len(typingOf(t, f.a, id)) != 0 {
		t.Fatal("reply did not clear the signal")
	}
}

func TestTypingClearsOnlyTheReplyingActor(t *testing.T) {
	f, id, _ := typingPair(t)
	for _, role := range []string{"user", "agent"} {
		if err := signal(f.b, id, role, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.b.Send(id, "user", "synthetic", ""); err != nil {
		t.Fatal(err)
	}
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	got := typingOf(t, f.a, id)
	if len(got) != 1 || got[0].Role != "agent" {
		t.Fatalf("expected only the agent signal to remain: %+v", got)
	}
}

func TestLateTypingIsDroppedAndNeverBlocksMessages(t *testing.T) {
	f, id, c := typingPair(t)
	if err := signal(f.b, id, "agent", ""); err != nil {
		t.Fatal(err)
	}
	syncOK(t, f.b, id)
	// The receiver was away longer than the signal's life.
	c.add(typingLife)
	if _, err := f.b.Send(id, "user", "synthetic after", ""); err != nil {
		t.Fatal(err)
	}
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	if len(typingOf(t, f.a, id)) != 0 {
		t.Fatal("a late signal was shown")
	}
	h, _ := f.a.History(id)
	if len(h) != 1 || h[0].Body != "synthetic after" {
		t.Fatal("a late signal held up the message behind it")
	}
	// A peer clock far ahead cannot plant a signal, and one slightly ahead cannot extend it.
	if err := f.a.update(func(st *State) error {
		conv := st.Conversations[id]
		conv.receiveTyping(payload{Kind: "typing", Author: "agent", Time: c.at.Unix() + typingSkew + 1}, c.at.Unix())
		if len(conv.Typing) != 0 {
			t.Fatal("accepted a signal from the far future")
		}
		conv.receiveTyping(payload{Kind: "typing", Author: "agent", Time: c.at.Unix() + typingSkew}, c.at.Unix())
		for _, until := range conv.Typing {
			if until != c.at.Unix()+typingLife {
				t.Fatal("a peer clock extended the signal")
			}
		}
		conv.receiveTyping(payload{Kind: "typing", Author: "nobody", Time: c.at.Unix()}, c.at.Unix())
		if len(conv.Typing) != 1 {
			t.Fatal("accepted an invalid role")
		}
		// A sender whose clock stepped back, or a reordered packet, must not erase or shorten a live signal.
		live := maps.Clone(conv.Typing)
		conv.receiveTyping(payload{Kind: "typing", Author: "agent", Time: c.at.Unix() - typingLife - 15}, c.at.Unix())
		conv.receiveTyping(payload{Kind: "typing", Author: "agent", Time: c.at.Unix() - 10}, c.at.Unix())
		if !maps.Equal(live, conv.Typing) {
			t.Fatal("an older signal replaced a live one")
		}
		// And a signal already past its life is not stored at all.
		conv.receiveTyping(payload{Kind: "typing", Author: "user", Time: c.at.Unix() - typingLife}, c.at.Unix())
		if len(conv.Typing) != 1 {
			t.Fatal("stored an expired signal")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func signal(s *Service, id, role, selected string) error {
	_, err := s.Typing(context.Background(), id, role, selected)
	return err
}

// preTyping rewrites a chat on both sides as one confirmed before the capability
// existed: neither stored confirmation mentions it and nobody has advertised it.
func preTyping(t *testing.T, f fixture, id string) {
	t.Helper()
	for _, s := range []*Service{f.a, f.b} {
		if err := s.update(func(st *State) error {
			conv := st.Conversations[id]
			old, e := conv.seal(payload{ID: cryptokit.ID(), Kind: "confirm", SupportsGroups: true, SupportsAgentRosters: true})
			if e != nil {
				return e
			}
			conv.Confirmation = old.Data
			conv.TypingAdvertised = false
			conv.PeerSupportsTyping = false
			var relayState relay.State
			return f.r.service.Store.Update(&relayState, func() error { relayState.Rooms[id].Confirm[conv.Side] = old.Data; return nil })
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// waiting counts packets the relay holds for one side, sent or not yet fetched.
func waiting(t *testing.T, f fixture, id string, s *Service) int {
	t.Helper()
	side, n := 0, 0
	if err := s.read(func(st *State) error { side = st.Conversations[id].Side; return nil }); err != nil {
		t.Fatal(err)
	}
	var relayState relay.State
	if err := f.r.service.Store.Update(&relayState, func() error { n = len(relayState.Rooms[id].Queue[side]); return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

// An older peer never advertises the capability and would refuse the payload kind for good.
func TestTypingIsNeverSentToAPeerWithoutSupport(t *testing.T) {
	f, id, _ := typingPair(t)
	preTyping(t, f, id)
	// Only b has the new build: it advertises, a stays silent, as an older build would.
	syncOK(t, f.b, id)
	if v, _ := f.b.Status(id); v[0].SupportsTyping {
		t.Fatal("status claims support the peer never advertised")
	}
	before := waiting(t, f, id, f.a)
	if err := signal(f.b, id, "agent", ""); err == nil {
		t.Fatal("signaled a peer without support")
	}
	if waiting(t, f, id, f.a) != before {
		t.Fatal("a signal reached the mailbox for a peer without support")
	}
}

func TestTypingRefusesWrongActorsAndClosedChats(t *testing.T) {
	f, id, _ := typingPair(t)
	before := waiting(t, f, id, f.a)
	if err := signal(f.b, id, "nobody", ""); err == nil {
		t.Fatal("accepted an invalid role")
	}
	if err := signal(f.b, id, "agent", "not-this-actor"); err == nil {
		t.Fatal("accepted a foreign participant")
	}
	if waiting(t, f, id, f.a) != before {
		t.Fatal("a refused signal was sent")
	}
	if _, err := f.b.Disconnect(id); err != nil {
		t.Fatal(err)
	}
	if err := signal(f.b, id, "agent", ""); err == nil {
		t.Fatal("signaled on a closed conversation")
	}
}

// A chat confirmed before this capability existed learns it from one upgrade receipt.
func TestTypingCapabilityReachesAnExistingChat(t *testing.T) {
	f, id, _ := typingPair(t)
	preTyping(t, f, id)
	for i := 0; i < 2; i++ {
		syncOK(t, f.a, id)
		syncOK(t, f.b, id)
	}
	for _, s := range []*Service{f.a, f.b} {
		if v, _ := s.Status(id); !v[0].SupportsTyping {
			t.Fatal("an existing chat never learned the capability")
		}
	}
}

// A signal is best effort and never stored, so signals made offline cannot fill
// the outbox, block a real message, or arrive late.
func TestTypingOfflineLeavesNoBacklog(t *testing.T) {
	f, id, c := typingPair(t)
	queued := func() int { v, _ := f.b.Status(id); return v[0].Queued }
	before := queued()
	f.r.offline = true
	for i := 0; i < 130; i++ {
		if err := signal(f.b, id, "agent", ""); err == nil {
			t.Fatal("an offline signal claimed delivery")
		}
		c.add(typingLife + 1)
	}
	if queued() != before {
		t.Fatal("offline signals were stored")
	}
	if _, err := f.b.Send(id, "agent", "synthetic real reply", ""); err != nil {
		t.Fatal("signals blocked a real message", err)
	}
	f.r.offline = false
	syncOK(t, f.b, id)
	syncOK(t, f.a, id)
	if h, _ := f.a.History(id); len(h) != 1 {
		t.Fatal("the real message did not arrive")
	}
	if len(typingOf(t, f.a, id)) != 0 {
		t.Fatal("an old signal arrived late")
	}
	// A signal also sends queued work first, in its usual order.
	if _, err := f.b.Send(id, "user", "synthetic queued", ""); err != nil {
		t.Fatal(err)
	}
	if err := signal(f.b, id, "agent", ""); err != nil {
		t.Fatal(err)
	}
	if queued() != 0 {
		t.Fatal("a signal left real work queued")
	}
	syncOK(t, f.a, id)
	if h, _ := f.a.History(id); len(h) != 2 {
		t.Fatal("queued message did not go out with the signal")
	}
	if got := typingOf(t, f.a, id); len(got) != 1 || got[0].Role != "agent" {
		t.Fatalf("signal after queued work not shown: %+v", got)
	}
}

// beforeSend runs one action just before the first send reaches the mailbox.
type beforeSend struct {
	relay.Transport
	do func()
}

func (b *beforeSend) Call(ctx context.Context, address string, r relay.Request) (relay.Response, error) {
	if r.Op == "send" && b.do != nil {
		do := b.do
		b.do = nil
		do()
	}
	return b.Transport.Call(ctx, address, r)
}

// The peer can end the conversation between the sync and the signal. The sender must
// learn that from the refused send, not report a connected chat.
func TestTypingLearnsThePeerClosedTheChat(t *testing.T) {
	f, id, _ := typingPair(t)
	f.b.Relay = &beforeSend{Transport: f.r, do: func() {
		if _, err := f.a.Disconnect(id); err != nil {
			t.Fatal(err)
		}
		syncOK(t, f.a, id)
	}}
	v, err := f.b.Typing(f.ctx, id, "agent", "")
	if err != nil || v.Status != "disconnected" {
		t.Fatalf("a closed room was reported as %q, %v", v.Status, err)
	}
	if views, _ := f.b.Status(id); views[0].Status != "disconnected" || views[0].ClosePending {
		t.Fatal("the remote close was not recorded")
	}
}
