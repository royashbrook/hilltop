// Package server is the Hilltop meeting place server: an ordered, encrypted
// log for each chat, its seats and its open links. It never holds a chat key.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/marcus/hilltop/internal/cryptokit"
	"github.com/marcus/hilltop/internal/meet/proto"
)

type Server struct {
	Store Store
	// TrustProxy takes the caller's address from the last X-Forwarded-For
	// entry. Set it only behind a reverse proxy that writes that header.
	TrustProxy bool
	Now        func() time.Time
	// StreamsPerAddress and BodyTime default to the limits of the same name.
	StreamsPerAddress int
	BodyTime          time.Duration
	// Blobs holds the files. FilesSpace is the room for all of them, and 0
	// takes none. DiskReserve and PieceTime default to their limits.
	Blobs                   Blobs
	FilesSpace, DiskReserve int64
	PieceTime               time.Duration
	// Mailer sends optional verification and password-reset emails. Nil disables
	// email recovery cleanly.
	Mailer Mailer
	// Push tells phones that something happened. Nil, which is what a server
	// without Apple keys has, sends nothing. EnablePush sets it.
	Push *PushDispatcher
	// Closed keeps strangers from starting anything here. Only a signed-in
	// device may start a chat, and an account can be created only through
	// SignupHandler. Joining with a link is unchanged.
	Closed bool

	epoch      string
	hub        hub
	transfers  transfers
	pieces     gate
	mailMu     sync.Mutex
	mailClosed bool
	mailWG     sync.WaitGroup
	mailSem    chan struct{}
	mailCtx    context.Context
	mailCancel context.CancelFunc
	mu         sync.Mutex
	rates      map[string]*rate
}

func New(store Store) (*Server, error) {
	epoch, _, err := store.Epoch()
	if err != nil {
		return nil, err
	}
	mailCtx, mailCancel := context.WithCancel(context.Background())
	s := &Server{Store: store, Now: time.Now, epoch: epoch, rates: map[string]*rate{}, StreamsPerAddress: StreamsPerAddress, BodyTime: BodyTime,
		Blobs: store.Blobs(), FilesSpace: FilesSpace, DiskReserve: DiskReserve, PieceTime: PieceTime,
		mailSem: make(chan struct{}, MaxConcurrentResetEmails), mailCtx: mailCtx, mailCancel: mailCancel}
	s.hub.chats, s.hub.accounts, s.hub.addresses = map[string]map[*listener]chatSub{}, map[string]map[*listener]string{}, map[string]int{}
	return s, nil
}

func (s *Server) now() int64 { return s.Now().UnixMilli() }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		h := proto.Health{Hilltop: "meeting-place", Protocol: 1, Accounts: 1, Email: s.Mailer != nil, Push: s.Push.Environments()}
		if s.FilesSpace > 0 {
			h.Files = FileBytes
		}
		s.reply(w, h, nil)
	})
	mux.HandleFunc("POST /v1/accounts", s.createAccount)
	mux.HandleFunc("GET /v1/accounts/login-params", s.loginParams)
	mux.HandleFunc("POST /v1/accounts/login", s.login)
	mux.HandleFunc("DELETE /v1/accounts/current", s.deleteAccount)
	mux.HandleFunc("PUT /v1/accounts/password", s.changePassword)
	mux.HandleFunc("GET /v1/accounts/email", s.getEmail)
	mux.HandleFunc("POST /v1/accounts/email/start", s.startAddEmail)
	mux.HandleFunc("POST /v1/accounts/email/confirm", s.confirmAddEmail)
	mux.HandleFunc("DELETE /v1/accounts/email", s.removeEmail)
	mux.HandleFunc("POST /v1/accounts/reset/start", s.startPasswordReset)
	mux.HandleFunc("POST /v1/accounts/reset/verify", s.verifyPasswordReset)
	mux.HandleFunc("POST /v1/accounts/reset/finish", s.finishPasswordReset)
	mux.HandleFunc("GET /v1/devices", s.listDevices)
	mux.HandleFunc("DELETE /v1/devices/current", s.signOutDevice)
	mux.HandleFunc("PUT /v1/devices/current/push", s.putDevicePush)
	mux.HandleFunc("DELETE /v1/devices/current/push", s.deleteDevicePush)
	mux.HandleFunc("PUT /v1/devices/current/read-mark", s.putReadMark)
	mux.HandleFunc("GET /v1/accounts/read-marks", s.readMarks)
	mux.HandleFunc("DELETE /v1/devices/{id}", s.removeDevice)
	mux.HandleFunc("GET /v1/vault", s.getVault)
	mux.HandleFunc("PUT /v1/vault", s.putVault)
	mux.HandleFunc("POST /v1/pairings", s.createPairing)
	mux.HandleFunc("POST /v1/pairings/{id}/request", s.requestPairing)
	mux.HandleFunc("GET /v1/pairings/{id}", s.pairingStatus)
	mux.HandleFunc("POST /v1/pairings/{id}/approve", s.approvePairing)
	mux.HandleFunc("POST /v1/pairings/{id}/finish", s.finishPairing)
	mux.HandleFunc("POST /v1/chats", s.createChat)
	mux.HandleFunc("POST /v1/links/{link}/look", s.look)
	mux.HandleFunc("POST /v1/links/{link}/join", s.join)
	mux.HandleFunc("GET /v1/chats/{chat}/state", s.state)
	mux.HandleFunc("GET /v1/chats/{chat}/log", s.log)
	mux.HandleFunc("POST /v1/chats/{chat}/log", s.post)
	mux.HandleFunc("PUT /v1/chats/{chat}/seat", s.putSeat)
	mux.HandleFunc("PUT /v1/chats/{chat}/push", s.putChatPush)
	mux.HandleFunc("DELETE /v1/chats/{chat}/push", s.deleteChatPush)
	mux.HandleFunc("PUT /v1/chats/{chat}/seats/{seat}/claim", s.claimSeat)
	mux.HandleFunc("PUT /v1/chats/{chat}/seat-credential", s.rotateSeatCredential)
	mux.HandleFunc("POST /v1/chats/{chat}/seats/{seat}/end", s.endSeat)
	mux.HandleFunc("POST /v1/chats/{chat}/links", s.addLink)
	mux.HandleFunc("DELETE /v1/chats/{chat}/links/{link}", s.revokeLink)
	mux.HandleFunc("POST /v1/chats/{chat}/replay", s.replay)
	mux.HandleFunc("POST /v1/chats/{chat}/files", s.beginFile)
	mux.HandleFunc("PUT /v1/chats/{chat}/files/{file}/{n}", s.putPiece)
	mux.HandleFunc("GET /v1/chats/{chat}/files/{file}/{n}", s.getPiece)
	mux.HandleFunc("POST /v1/stream", s.stream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(proto.EpochHeader, s.epoch)
		w.Header().Set("Cache-Control", "no-store")
		// A client that last spoke to this server before a restore must
		// give back what was forgotten before it reads or writes anything.
		if e := r.Header.Get(proto.EpochHeader); e != "" && e != s.epoch {
			s.reply(w, nil, refuse(proto.ErrRestored))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Serve runs until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	h := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	serveCtx, stopServe := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.sweepFiles()
		sweep := time.NewTicker(time.Minute)
		defer sweep.Stop()
		filesTick := 0
		for {
			select {
			case <-serveCtx.Done():
				sc, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				s.hub.closeAll()
				h.Shutdown(sc)
				return
			case <-sweep.C:
				s.Store.Sweep(s.now())
				filesTick++
				if filesTick >= 60 {
					filesTick = 0
					s.sweepFiles()
				}
			}
		}
	}()
	serveErr := h.Serve(l)
	stopServe()
	<-done
	s.stopMail(2 * time.Second)
	s.Push.Stop(3 * time.Second)
	if !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func status(code string) int {
	switch code {
	case proto.ErrNoMatch:
		return http.StatusUnauthorized
	case proto.ErrNotFound:
		return http.StatusNotFound
	case proto.ErrRemoved, proto.ErrLeft, proto.ErrForbidden, proto.ErrDeviceRemoved:
		return http.StatusForbidden
	case proto.ErrLinkUsed, proto.ErrLinkRevoked, proto.ErrLinkExpired, proto.ErrFileGone, proto.ErrPairingExpired, proto.ErrPairingUsed:
		return http.StatusGone
	case proto.ErrConflict, proto.ErrRestored, proto.ErrUsernameTaken, proto.ErrStale, proto.ErrDevicesFull, proto.ErrEmailTaken:
		return http.StatusConflict
	case proto.ErrTooLarge, proto.ErrFull, proto.ErrFilesFull, proto.ErrChatFilesFull:
		return http.StatusRequestEntityTooLarge
	case proto.ErrLimited:
		return http.StatusTooManyRequests
	case proto.ErrBadRequest, proto.ErrInvalidCode:
		return http.StatusBadRequest
	case proto.ErrEmailUnavailable:
		return http.StatusServiceUnavailable
	case proto.ErrEmailFailed:
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}

func (s *Server) reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		var pe *proto.Error
		if !errors.As(err, &pe) {
			pe = &proto.Error{Code: "server_error"}
		}
		w.WriteHeader(status(pe.Code))
		v = pe
	}
	json.NewEncoder(w).Encode(v)
}

// read takes a request's JSON body, within a size and a time. The time
// limit ends with the body, so it never cuts a stream that follows.
func (s *Server) read(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(s.BodyTime))
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var big *http.MaxBytesError
		if !errors.As(err, &big) {
			// Too slow, or cut short. The time limit stays in force so the
			// connection closes now and does not wait for the rest.
			w.Header().Set("Connection", "close")
			return refuse(proto.ErrBadRequest)
		}
		rc.SetReadDeadline(time.Time{})
		return refuse(proto.ErrTooLarge)
	}
	rc.SetReadDeadline(time.Time{})
	if json.Unmarshal(b, v) != nil {
		return refuse(proto.ErrBadRequest)
	}
	return nil
}

// credential reads "Authorization: Bearer <credential>". A missing or
// malformed one fails later as not_found, like any stranger.
func credential(r *http.Request) string {
	c, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return c
}

type rate struct {
	start time.Time
	n     int
}

// address is what limits count by: an IPv4 address, or the /64 network an IPv6
// address is in, since that is the least one caller is given.
func (s *Server) address(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if s.TrustProxy {
		if parts := strings.Split(r.Header.Get("X-Forwarded-For"), ","); parts[len(parts)-1] != "" {
			host = strings.TrimSpace(parts[len(parts)-1])
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if ip = ip.Unmap().WithZone(""); ip.Is6() {
		network, _ := ip.Prefix(64)
		return network.String()
	}
	return ip.String()
}

// over reports whether this address has used up a limit. With add it also
// counts one more use.
func (s *Server) over(r *http.Request, what string, limit int, window time.Duration, add bool) bool {
	return s.overKey(what+" "+s.address(r), limit, window, add)
}

func (s *Server) overKey(key string, limit int, window time.Duration, add bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.rate(key, window)
	if add {
		x.n++
		return x.n > limit
	}
	return x.n >= limit
}

func isCode(err error, code string) bool {
	var pe *proto.Error
	return errors.As(err, &pe) && pe.Code == code
}

// rate finds a running count, or starts one when its window is over. Called
// with the server locked.
func (s *Server) rate(key string, window time.Duration) *rate {
	now := s.Now()
	if len(s.rates) > 100000 {
		for k, v := range s.rates {
			if now.Sub(v.start) > time.Hour {
				delete(s.rates, k)
			}
		}
	}
	x := s.rates[key]
	if x == nil || now.Sub(x.start) > window {
		x = &rate{start: now}
		s.rates[key] = x
	}
	return x
}

func (s *Server) createChat(w http.ResponseWriter, r *http.Request) {
	if s.Closed && credential(r) == "" {
		s.reply(w, nil, refuse(proto.ErrForbidden))
		return
	}
	var req proto.CreateChat
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "chats", NewChatsPerHour, time.Hour, true) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	var c Change
	var err error
	if bearer := credential(r); bearer != "" {
		c, err = s.Store.CreateChatAs(req, bearer, s.now())
	} else {
		c, err = s.Store.CreateChat(req, s.now())
	}
	s.reply(w, struct{}{}, err)
	s.hub.notify(c)
}

func (s *Server) look(w http.ResponseWriter, r *http.Request) {
	var req proto.LookRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "links", FailedLinksPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	res, err := s.Store.Look(r.PathValue("link"), cryptokit.Hash(req.Proof), s.now())
	s.failedLink(r, err)
	s.reply(w, res, err)
}

func (s *Server) failedLink(r *http.Request, err error) {
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.ErrNotFound {
		s.over(r, "links", FailedLinksPerTenMinutes, 10*time.Minute, true)
	}
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var req proto.JoinRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if s.over(r, "links", FailedLinksPerTenMinutes, 10*time.Minute, false) {
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	var res proto.JoinResponse
	var c Change
	var err error
	if bearer := credential(r); bearer != "" {
		res, c, err = s.Store.JoinAs(r.PathValue("link"), req, bearer, s.now())
	} else {
		res, c, err = s.Store.Join(r.PathValue("link"), req, s.now())
	}
	s.failedLink(r, err)
	s.reply(w, res, err)
	s.hub.notify(c)
	if err == nil {
		s.Push.Send(c.Push)
	}
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	res, err := s.Store.State(r.PathValue("chat"), credential(r), s.now())
	s.reply(w, res, err)
}

func (s *Server) log(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	res, err := s.Store.Log(r.PathValue("chat"), credential(r), after)
	s.reply(w, res, err)
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	var req proto.PostRequest
	if err := s.read(w, r, EntryBytes*2, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	pos, c, err := s.Store.Post(r.PathValue("chat"), credential(r), req, s.now())
	s.reply(w, proto.PostResponse{Pos: pos}, err)
	s.hub.notify(c)
	if err == nil {
		s.Push.Send(c.Push)
	}
}

func (s *Server) putSeat(w http.ResponseWriter, r *http.Request) {
	var req proto.PutSeat
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	ver, c, err := s.Store.PutSeat(r.PathValue("chat"), credential(r), req)
	s.reply(w, proto.PutSeatResponse{Ver: ver}, err)
	s.hub.notify(c)
}

func (s *Server) endSeat(w http.ResponseWriter, r *http.Request) {
	var req proto.EndRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	c, err := s.Store.EndSeat(r.PathValue("chat"), credential(r), r.PathValue("seat"), req.Sig, s.now())
	// Close the seat's stream before answering, so "removed" means removed.
	s.hub.notify(c)
	s.reply(w, struct{}{}, err)
}

func (s *Server) addLink(w http.ResponseWriter, r *http.Request) {
	var req proto.CreateLink
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	c, err := s.Store.AddLink(r.PathValue("chat"), credential(r), req, s.now())
	s.reply(w, struct{}{}, err)
	s.hub.notify(c)
}

func (s *Server) revokeLink(w http.ResponseWriter, r *http.Request) {
	c, err := s.Store.RevokeLink(r.PathValue("chat"), credential(r), r.PathValue("link"))
	s.reply(w, struct{}{}, err)
	s.hub.notify(c)
}

func (s *Server) replay(w http.ResponseWriter, r *http.Request) {
	var req proto.ReplayRequest
	if err := s.read(w, r, ReplayBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	c, err := s.Store.Replay(r.PathValue("chat"), credential(r), req.Entries, s.now())
	s.hub.notify(c)
	s.reply(w, struct{}{}, err)
}

// A stream says which chats or account fields moved and never what was said.
// The client subscribes first and then catches up through the log or vault, so
// nothing falls between the two. A subscriber too slow to keep up is
// disconnected and catches up when it reconnects.
type chatSub struct {
	seat     string
	deviceID string
	credHash string
}

type listener struct {
	events          chan proto.StreamEvent
	closed          bool
	address         string
	watching        int // chats this stream still reports on
	accountID       string
	deviceID        string
	accountWatching bool
}

type hub struct {
	mu        sync.Mutex
	chats     map[string]map[*listener]chatSub // chat -> listener -> subscription
	accounts  map[string]map[*listener]string  // account -> listener -> deviceID
	addresses map[string]int                   // open streams by caller's address
	open      int
}

// The helpers below are called with the hub locked.

func (h *hub) add(chat string, l *listener, sub chatSub) {
	if l.closed {
		return
	}
	if h.chats[chat] == nil {
		h.chats[chat] = map[*listener]chatSub{}
	}
	if _, already := h.chats[chat][l]; !already {
		l.watching++
	}
	h.chats[chat][l] = sub
}

func (h *hub) remove(chat string, l *listener) {
	if _, there := h.chats[chat][l]; there {
		delete(h.chats[chat], l)
		l.watching--
		if len(h.chats[chat]) == 0 {
			delete(h.chats, chat)
		}
	}
}

func (h *hub) addAccount(accountID string, l *listener, deviceID string) {
	if l.closed {
		return
	}
	if h.accounts[accountID] == nil {
		h.accounts[accountID] = map[*listener]string{}
	}
	h.accounts[accountID][l] = deviceID
	l.accountID = accountID
	l.deviceID = deviceID
	l.accountWatching = true
}

func (h *hub) removeAccount(l *listener) {
	if l.accountID == "" {
		return
	}
	if ls := h.accounts[l.accountID]; ls != nil {
		delete(ls, l)
		if len(ls) == 0 {
			delete(h.accounts, l.accountID)
		}
	}
	l.accountID = ""
	l.accountWatching = false
}

func (h *hub) drop(l *listener) {
	for chat := range h.chats {
		h.remove(chat, l)
	}
	h.removeAccount(l)
	if !l.closed {
		l.closed = true
		close(l.events)
		h.open--
		if h.addresses[l.address]--; h.addresses[l.address] <= 0 {
			delete(h.addresses, l.address)
		}
	}
}

func (h *hub) push(l *listener, ev proto.StreamEvent) {
	if l.closed {
		return
	}
	select {
	case l.events <- ev:
	default:
		h.drop(l)
	}
}

func (h *hub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ls := range h.chats {
		for l := range ls {
			h.drop(l)
		}
	}
	for _, ls := range h.accounts {
		for l := range ls {
			h.drop(l)
		}
	}
}

func (h *hub) notify(c Change) {
	if c.Chat == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for l, sub := range h.chats[c.Chat] {
		if c.RotatedCred != "" {
			// Credential rotation cuts off listeners using the old single-device
			// credential, without dropping a listener on the rotating device.
			if sub.seat == c.RotatedSeat && sub.credHash == c.RotatedCred && (c.RotatedByDevice == "" || sub.deviceID != c.RotatedByDevice) {
				h.remove(c.Chat, l)
				h.push(l, proto.StreamEvent{Chats: []proto.ChatChange{{Chat: c.Chat, Gone: proto.ErrNotFound}}})
			}
			continue
		}
		ev := proto.ChatChange{Chat: c.Chat, Head: c.Head, Rev: c.Rev}
		gone := c.Deleted
		for _, id := range c.Ended {
			gone = gone || id == sub.seat
		}
		if gone {
			ev = proto.ChatChange{Chat: c.Chat, Gone: c.Reason}
			h.remove(c.Chat, l)
		}
		h.push(l, proto.StreamEvent{Chats: []proto.ChatChange{ev}})
	}
}

func (h *hub) notifyAccount(accountID string, ev proto.AccountChange) {
	if accountID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for l := range h.accounts[accountID] {
		copyEv := ev
		h.push(l, proto.StreamEvent{Account: &copyEv})
	}
}

// revokeDevice tells every open stream belonging to deviceID that it has been
// removed and unsubscribes it from the account and every chat immediately.
func (h *hub) revokeDevice(accountID, deviceID string) {
	if deviceID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for l, dev := range h.accounts[accountID] {
		if dev == deviceID {
			h.removeAccount(l)
			h.push(l, proto.StreamEvent{Account: &proto.AccountChange{Gone: proto.ErrDeviceRemoved}})
		}
	}
	for chat, ls := range h.chats {
		for l, sub := range ls {
			if sub.deviceID == deviceID {
				h.remove(chat, l)
				h.push(l, proto.StreamEvent{Chats: []proto.ChatChange{{Chat: chat, Gone: proto.ErrDeviceRemoved}}})
			}
		}
	}
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	var req proto.StreamRequest
	if err := s.read(w, r, RequestBytes, &req); err != nil {
		s.reply(w, nil, err)
		return
	}
	if (len(req.Chats) == 0 && req.AccountDevice == "") || len(req.Chats) > ChatsPerStream {
		s.reply(w, nil, refuse(proto.ErrBadRequest))
		return
	}
	l := &listener{events: make(chan proto.StreamEvent, 256), address: s.address(r)}
	s.hub.mu.Lock()
	if s.hub.open >= Streams || s.hub.addresses[l.address] >= s.StreamsPerAddress {
		s.hub.mu.Unlock()
		s.reply(w, nil, refuse(proto.ErrLimited))
		return
	}
	s.hub.open++
	s.hub.addresses[l.address]++
	s.hub.mu.Unlock()
	defer func() { s.hub.mu.Lock(); s.hub.drop(l); s.hub.mu.Unlock() }()

	ready := proto.StreamEvent{Ready: true, Epoch: s.epoch}
	if req.AccountDevice != "" {
		accGone := func(err error) {
			code := proto.ErrNotFound
			var pe *proto.Error
			if errors.As(err, &pe) {
				code = pe.Code
			}
			ready.Account = &proto.AccountChange{Gone: code}
		}
		accountID, devID, _, _, err := s.Store.WatchAccount(req.AccountDevice)
		if err != nil {
			accGone(err)
		} else {
			s.hub.mu.Lock()
			s.hub.addAccount(accountID, l, devID)
			s.hub.mu.Unlock()
			// Check again after subscribing so a concurrent revocation is never missed.
			_, _, vaultVer, devicesRev, err := s.Store.WatchAccount(req.AccountDevice)
			if err != nil {
				s.hub.mu.Lock()
				s.hub.removeAccount(l)
				s.hub.mu.Unlock()
				accGone(err)
			} else {
				ready.Account = &proto.AccountChange{VaultVer: vaultVer, DevicesRev: devicesRev}
			}
		}
	}
	for _, c := range req.Chats {
		gone := func(err error) {
			var pe *proto.Error
			code := proto.ErrNotFound
			if errors.As(err, &pe) {
				code = pe.Code
			}
			ready.Chats = append(ready.Chats, proto.ChatChange{Chat: c.Chat, Gone: code})
		}
		seat, _, err := s.Store.Watch(c.Chat, c.Credential)
		if err != nil {
			gone(err)
			continue
		}
		seatCred, devID, _, _ := proto.ParseBearer(c.Credential)
		sub := chatSub{seat: seat, deviceID: devID}
		if seatCred != "" {
			sub.credHash = cryptokit.Hash(seatCred)
		}
		s.hub.mu.Lock()
		s.hub.add(c.Chat, l, sub)
		s.hub.mu.Unlock()
		// Look again now that changes reach this listener. A seat or device that
		// ended in between is caught here. One that ends later is told on the stream.
		_, ch, err := s.Store.Watch(c.Chat, c.Credential)
		if err != nil {
			s.hub.mu.Lock()
			s.hub.remove(c.Chat, l)
			s.hub.mu.Unlock()
			gone(err)
			continue
		}
		ready.Chats = append(ready.Chats, proto.ChatChange{Chat: c.Chat, Head: ch.Head, Rev: ch.Rev})
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(ev *proto.StreamEvent) bool {
		rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if ev == nil {
			// A blank line keeps intermediaries from dropping an idle connection.
			if _, err := io.WriteString(w, "\n"); err != nil {
				return false
			}
		} else if json.NewEncoder(w).Encode(ev) != nil {
			return false
		}
		return rc.Flush() == nil
	}
	// A stream with nothing left to report on has nothing more to say. It is
	// closed, so that only active seats or devices can hold streams open.
	idle := func() bool {
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		return l.watching == 0 && !l.accountWatching && len(l.events) == 0
	}
	if !send(&ready) || idle() {
		return
	}
	keep := time.NewTicker(streamKeepAlive)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keep.C:
			if !send(nil) {
				return
			}
		case ev, ok := <-l.events:
			if !ok {
				return
			}
			out := ev
			for range len(l.events) {
				more, ok := <-l.events
				if !ok {
					break
				}
				out.Chats = append(out.Chats, more.Chats...)
				if more.Account != nil {
					if out.Account == nil {
						out.Account = more.Account
					} else if out.Account.Gone == "" {
						if more.Account.VaultVer > out.Account.VaultVer {
							out.Account.VaultVer = more.Account.VaultVer
						}
						if more.Account.DevicesRev > out.Account.DevicesRev {
							out.Account.DevicesRev = more.Account.DevicesRev
						}
						if more.Account.Pairing != "" {
							out.Account.Pairing = more.Account.Pairing
						}
						if more.Account.Gone != "" {
							out.Account.Gone = more.Account.Gone
						}
					}
				}
			}
			if !send(&out) || idle() {
				return
			}
		}
	}
}
