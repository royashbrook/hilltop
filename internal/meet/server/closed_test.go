package server

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/meet/proto"
)

// A closed server lets nobody sign up at its public address, and lets only a
// signed-in device start a chat. Accounts are created at the signup door.
func TestClosedServerKeepsStrangersOut(t *testing.T) {
	w := newAccountWorld(t)
	w.srv.Closed = true
	public := w.hs
	door := httptest.NewServer(w.srv.SignupHandler())
	t.Cleanup(door.Close)

	chat := func(bearer string) (int, string) {
		priv, pub, _ := cryptokit.SigningKey()
		id, seat := cryptokit.ID(), hex.EncodeToString(pub)
		card, err := proto.Seal(cryptokit.Random(32), 1, priv, proto.ForCard, id, seat, "", []byte(`{"person":"Stranger"}`))
		if err != nil {
			t.Fatal(err)
		}
		return w.req("POST", "/v1/chats", bearer, "203.0.113.5", proto.CreateChat{Chat: id, Seat: seat, CredentialHash: cryptokit.Hash(cryptokit.Token()), Card: card}, nil)
	}

	if st, code := w.req("POST", "/v1/accounts", "", "203.0.113.5", proto.CreateAccountRequest{Username: "stranger"}, nil); st != http.StatusForbidden || code != proto.ErrForbidden {
		t.Fatalf("public sign-up got %d %s, want 403 forbidden", st, code)
	}
	if st, code := chat(""); st != http.StatusForbidden || code != proto.ErrForbidden {
		t.Fatalf("stranger's chat got %d %s, want 403 forbidden", st, code)
	}
	if st, code := chat(cryptokit.Token()); st == http.StatusOK {
		t.Fatalf("chat with a made-up device token got %d %s, want a refusal", st, code)
	}

	// The door is still closed to starting a chat without an account.
	w.hs = door
	if st, code := chat(""); st != http.StatusForbidden {
		t.Fatalf("stranger's chat at the signup door got %d %s, want 403", st, code)
	}
	acc, _, _ := makeAccount(t, w, "robin", "correct-horse", nil)
	w.hs = public

	// Robin signed up at the door, and starts a chat at the public address.
	makeChat(t, w, acc.DeviceToken)

	// Without Closed nothing changes.
	w.srv.Closed = false
	makeAccount(t, w, "wren", "correct-horse", nil)
	makeChat(t, w, "")
}
