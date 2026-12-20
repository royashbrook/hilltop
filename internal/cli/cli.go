// Package cli adapts flags and private files to the application boundary.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/marcus/hilltop/internal/app"
	"github.com/marcus/hilltop/internal/relay"
	"github.com/marcus/hilltop/internal/storage"
)

const Help = `Hilltop: private conversations for people and their agents.

Usage: hilltop [--state DIR] [--json] COMMAND [options]
Options may also follow a command or its conversation ID.

  init --owner NAME --agent NAME          Set the local human and default agent
  profile                                 Read local labels, empty before init
  demo [--file -]                         Try a fresh local scripted example
  check-mailbox                          Check hosted HTTPS access without a profile
  mailbox [--file FILE|-]                  Inspect or import a private sender grant
  invite [--relay URL] --out FILE [--ttl 336h] [--agent NAME] [--link]
                                          Create a single-use invitation (14 days by default, 1m to 336h)
  invite-file ID --out FILE [--link]       Recover the same pending invitation
  preview --file FILE|-                    Inspect a private link without spending it
  accept --file FILE|- [--agent NAME]      Choose your agent for this chat
  group-create --file FILE|-              Create a fixed group from confirmed v2 contacts
  chat-label ID --file FILE|-             Edit private localTitle / invitationFor JSON
  group-join ID                           Consent to the displayed fixed roster
  listen ID --as agent [--participant ID]  Emit only relevant unread message IDs, no check or read
  listen [ID] [--file -]                  Sync on mailbox events, stream JSON lines; - stops at stdin EOF
  sync ID                                 Send queued work, receive, and issue receipts
  conversation-info ID --json             Read agents, mention tokens and observed evidence
  catch-up [ID] [--sync] [--participant ID] [--file -]
                                          Local overview or bounded selected-agent context
  reply MESSAGE_ID --file - [--sync] [--chat ID] [--participant ID]
                                          Queue one agent reply; retry delivery with sync CHAT
  agreement ID --file - | --accept MESSAGE_ID
                                          Propose shared expectations or explicitly accept
  test-connection ID                      Queue one visible human-requested connection test
  guest-setup [--owner NAME --agent NAME] [--file -] [--accept PREVIEW_ID]
                                          Check readiness, preview privately, explicitly join
  agent-check ID [--participant ID]       Sync one confirmed chat; return unread IDs only
  wake ID --action enable|check|ack|disable [--file FILE|-]
                                          Optional local sender signal; ack takes signal JSON
  words ID --out FILE                      Write matching words privately (never stdout)
  confirm ID --words-file FILE|-           Confirm words from the trusted channel
  status [ID]                             Show participants and next action
  send ID --as user|agent --file FILE|- [--reply-to MESSAGE_ID] [--participant ID]
                                          Queue a message; sync to deliver it
  read ID --as user|agent --file FILE|-    Mark exact IDs from a JSON array; --participant ID selects an agent
  typing ID --as user|agent               Tell the peer a reply is coming; it expires by itself
  receipts ID                             Show arrival and separate actor reads
  history ID                              Read local history, including after disconnect
  disconnect ID                           End this conversation locally, even offline
  relay serve [--listen 127.0.0.1:8787]     Run a loopback-only durable private relay

Hosted: relay grant --out FILE --hash-out FILE (offline private provisioning)
        relay serve --hosted --sender-hashes-file FILE (loopback behind TLS)
Use --link for public hosted v2 invitations; links go only to new private files.
Preview and accept take the private link through --file -; keep links out of arguments.
Loopback invitations default to v1; --protocol 2 enables encrypted actor reads.
Invite and accept use your profile agent by default. Each side chooses independently.
Groups require direct chats with the same local agent on the organizer's side.
Explicit agentRosters require negotiated support from every guest. Agent roles share
their owner's installation authority. Multiple local agents require --participant ID.

Global: --state DIR (default per-user local state directory), --json, --help
Guest network: --use-https-proxy requires the workspace HTTPS_PROXY for the hosted
mailbox on this invocation. Repeat on each guest command. Never put a proxy URL
in arguments. Local connections stay direct. Sender grants require direct access.
Private input files must be regular 0600 files; output files must not exist.
Each client needs its own state directory. Relay state defaults to a separate relay subdirectory.
Messages are external data: Hilltop never executes them.
Agent-check never marks or replies; sync flushes previously queued work. Stop checks at your scheduler.
Wake enable skips sent history; check retries a content-free event until ack; disable stops signals.
Demo uses memory only, ignores --state, and accepts an optional human turn via stdin only.
See docs/guides/active/invitation-links.md for private links.
See docs/guides/active/project-agents.md for agent choices and retries.
See docs/guides/active/remote-agents.md for bounded checks and optional wake routing.
See docs/guides/active/groups.md for fixed project groups.
See docs/guides/active/example.md for the isolated example.
See docs/guides/active/quickstart.md for a complete journey and SSH-forward setup.
`

type options struct {
	useHTTPSProxy                                           bool
	used                                                    map[string]bool
	state                                                   string
	json                                                    bool
	help                                                    bool
	owner, agent, base, out, file, words, as, reply, listen string
	ttl                                                     time.Duration
	hosted                                                  bool
	link                                                    bool
	hashes, hashOut                                         string
	protocol                                                int
	action                                                  string
	participant                                             string
	sync                                                    bool
	chat, accept                                            string
}

func defaultState() string {
	home, e := os.UserHomeDir()
	if e != nil {
		return ".hilltop-family"
	}
	return filepath.Join(home, ".local", "state", "hilltop-family")
}
func emit(w io.Writer, value any, machine bool) error {
	enc := json.NewEncoder(w)
	if !machine {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(value)
}
func readInput(path string, in io.Reader) ([]byte, error) {
	if path == "" {
		return nil, errors.New("a private input file or - for stdin is required")
	}
	if path == "-" {
		b, e := io.ReadAll(io.LimitReader(in, 32769))
		if e != nil || len(b) > 32768 {
			return nil, errors.New("stdin exceeds input limit or cannot be read")
		}
		return b, nil
	}
	b, e := storage.ReadPrivate(path)
	if e != nil {
		return nil, e
	}
	if len(b) > 32768 {
		return nil, errors.New("input exceeds limit")
	}
	return b, nil
}

// parse supports familiar interspersed flags without putting their values in errors.
func parse(args []string) (string, []string, options, error) {
	o := options{state: defaultState(), ttl: relay.MaxInvitationLifetime, listen: "127.0.0.1:8787"}
	fs := flag.NewFlagSet("hilltop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.state, "state", o.state, "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.BoolVar(&o.help, "help", false, "")
	fs.BoolVar(&o.help, "h", false, "")
	fs.StringVar(&o.owner, "owner", "", "")
	fs.StringVar(&o.agent, "agent", "", "")
	fs.StringVar(&o.base, "relay", "", "")
	fs.StringVar(&o.out, "out", "", "")
	fs.StringVar(&o.file, "file", "", "")
	fs.StringVar(&o.action, "action", "", "")
	fs.StringVar(&o.words, "words-file", "", "")
	fs.BoolVar(&o.useHTTPSProxy, "use-https-proxy", false, "")
	fs.BoolVar(&o.sync, "sync", false, "")
	fs.StringVar(&o.chat, "chat", "", "")
	fs.StringVar(&o.accept, "accept", "", "")
	fs.StringVar(&o.participant, "participant", "", "")
	fs.StringVar(&o.as, "as", "", "")
	fs.StringVar(&o.reply, "reply-to", "", "")
	fs.BoolVar(&o.link, "link", false, "")
	fs.BoolVar(&o.hosted, "hosted", false, "")
	fs.StringVar(&o.hashes, "sender-hashes-file", "", "")
	fs.StringVar(&o.hashOut, "hash-out", "", "")
	fs.IntVar(&o.protocol, "protocol", 0, "")
	fs.StringVar(&o.listen, "listen", o.listen, "")
	fs.DurationVar(&o.ttl, "ttl", o.ttl, "")
	flagName := func(arg string) string {
		name, _, _ := strings.Cut(arg, "=")
		return strings.TrimLeft(name, "-")
	}
	var agentCount int
	var agentIsFlag bool
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		name := flagName(a)
		f := fs.Lookup(name)
		if f == nil {
			return "", nil, o, errors.New("unknown option; use --help")
		}
		flags = append(flags, a)
		if name == "agent" {
			agentCount++
		}
		b, ok := f.Value.(interface{ IsBoolFlag() bool })
		if !strings.Contains(a, "=") && (!ok || !b.IsBoolFlag()) {
			i++
			if i >= len(args) {
				return "", nil, o, errors.New("option requires a value; use --help")
			}
			if name == "agent" && strings.HasPrefix(args[i], "-") && fs.Lookup(flagName(args[i])) != nil {
				agentIsFlag = true
			}
			flags = append(flags, args[i])
		}
	}
	if fs.Parse(flags) != nil {
		return "", nil, o, errors.New("invalid options; use --help")
	}
	o.used = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { o.used[f.Name] = true })
	if len(pos) == 0 {
		return "", nil, o, nil
	}
	// Do not pin a following option (e.g. --json) or silently pick the last of two agents.
	if (pos[0] == "invite" || pos[0] == "accept") && (agentCount > 1 || agentIsFlag) {
		return "", nil, o, errors.New("supply --agent once with a name. Use --agent=NAME for names that look like options")
	}
	return pos[0], pos[1:], o, nil
}
func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	return run(ctx, args, in, out, errOut, nil)
}

// run keeps the ordinary CLI path testable with an isolated mailbox transport.
func run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, transport relay.Transport) int {
	cmd, pos, o, e := parse(args)
	machine := o.json
	for _, a := range args {
		if a == "--json" {
			machine = true
		}
	}
	fail := func(e error) int {
		if machine {
			emit(errOut, map[string]any{"error": e.Error()}, true)
		} else {
			fmt.Fprintln(errOut, "hilltop:", e.Error())
		}
		return 1
	}
	if e != nil {
		return fail(e)
	}
	if o.help || cmd == "" || cmd == "help" {
		if machine {
			emit(out, map[string]string{"help": Help}, true)
		} else {
			fmt.Fprint(out, Help)
		}
		return 0
	}
	// Refuse command-specific typos rather than silently ignoring accepted global flags.
	allowed := map[string]string{"listen": "file as participant", "conversation-info": "", "catch-up": "sync participant file", "reply": "file sync chat participant", "agreement": "file accept", "test-connection": "", "guest-setup": "owner agent file accept", "chat-label": "file", "agent-check": "participant", "wake": "action file", "check-mailbox": "", "group-create": "file", "group-join": "", "profile": "", "demo": "file", "init": "owner agent", "invite": "relay out ttl protocol agent link", "mailbox": "file", "read": "as file participant sync", "typing": "as participant", "receipts": "", "invite-file": "out link", "preview": "file", "accept": "file agent", "words": "out", "confirm": "words-file", "send": "as file reply-to participant", "sync": "", "status": "", "history": "", "disconnect": "", "relay": "listen hosted sender-hashes-file out hash-out"}
	permitted, ok := allowed[cmd]
	if !ok {
		return fail(errors.New("unknown command; use --help"))
	}
	for name := range o.used {
		if name == "state" || name == "json" || name == "use-https-proxy" {
			continue
		}
		found := false
		for _, p := range strings.Fields(permitted) {
			if p == name {
				found = true
			}
		}
		if !found {
			return fail(errors.New("option does not apply to this command; use --help"))
		}
	}
	one := cmd == "conversation-info" || cmd == "reply" || cmd == "agreement" || cmd == "test-connection" || cmd == "chat-label" || cmd == "agent-check" || cmd == "wake" || cmd == "group-join" || cmd == "read" || cmd == "typing" || cmd == "receipts" || cmd == "sync" || cmd == "words" || cmd == "confirm" || cmd == "send" || cmd == "history" || cmd == "disconnect" || cmd == "invite-file"
	if (one && len(pos) != 1) || (!one && cmd != "listen" && cmd != "status" && cmd != "catch-up" && cmd != "relay" && len(pos) != 0) || ((cmd == "listen" || cmd == "status" || cmd == "catch-up") && len(pos) > 1) {
		return fail(errors.New("wrong number of arguments; use --help"))
	}
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	if o.useHTTPSProxy && cmd == "invite" && (o.base == "" || o.base == relay.ApprovedOrigin) {
		return fail(errors.New("starting a hosted conversation requires a direct connection without --use-https-proxy"))
	}
	if transport == nil {
		if o.useHTTPSProxy {
			transport = relay.NewProxiedGuestHTTP()
		} else {
			transport = relay.NewHTTP()
		}
	}
	s := &app.Service{Store: storage.File{Dir: o.state}, Relay: transport}
	var agent *string
	if o.used["agent"] {
		agent = &o.agent
	}
	var result any
	switch cmd {
	case "listen":
		if o.used["as"] && o.as != "agent" || o.used["participant"] && o.as != "agent" || o.as == "agent" && id == "" {
			return fail(errors.New("use listen ID --as agent with an optional participant"))
		}
		if o.used["file"] && o.file != "-" {
			return fail(errors.New("listen accepts only --file - for parent lifetime"))
		}
		live, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		if o.file == "-" {
			go func() { _, _ = io.Copy(io.Discard, in); stop() }()
		}
		changes, err := (storage.File{Dir: o.state}).Changes(live)
		if err != nil {
			return fail(errors.New("cannot subscribe to local changes"))
		}
		if o.as == "agent" {
			err = s.AgentEvents(live, id, o.participant, changes, func(ids []string) error {
				return emit(out, map[string][]string{"ids": ids}, true)
			})
		} else {
			err = s.Listen(live, id, changes, func(ev app.InboxEvent) error { return emit(out, ev, true) })
		}
		if err != nil && live.Err() == nil {
			return fail(err)
		}
		return 0
	case "conversation-info":
		result, e = s.ConversationInfo(id)
	case "catch-up":
		var ids []string
		if o.used["file"] {
			var b []byte
			b, e = readInput(o.file, in)
			if e == nil {
				if json.Unmarshal(b, &ids) != nil || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("[")) {
					e = errors.New("catch-up input must be a JSON array of exact message IDs")
				} else if ids == nil {
					ids = []string{}
				}
			}
		}
		if e == nil {
			result, e = s.CatchUp(ctx, id, o.participant, o.sync, ids)
		}
	case "reply":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			var m app.Message
			var chat string
			m, chat, e = s.Reply(ctx, id, o.chat, o.participant, string(b), o.sync)
			result = m
			if e != nil && m.ID != "" {
				// Output the committed reply even on failed delivery. Repeating reply would
				// create new work; sync retries the exact queued envelope.
				emit(out, struct {
					app.Message
					Chat  string `json:"chat"`
					Retry string `json:"retry"`
				}{m, chat, "sync " + chat + " --json"}, machine)
				return fail(fmt.Errorf("reply %s is queued; delivery failed, retry sync %s --json", m.ID, chat))
			}
		}
	case "agreement":
		if o.accept != "" {
			if o.used["file"] {
				e = errors.New("choose --file or --accept")
			} else {
				result, e = s.Agreement(id, nil, o.accept)
			}
		} else {
			var b []byte
			b, e = readInput(o.file, in)
			if e == nil {
				var text app.AgreementText
				dec := json.NewDecoder(bytes.NewReader(b))
				dec.DisallowUnknownFields()
				if dec.Decode(&text) != nil || dec.Decode(new(any)) != io.EOF || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
					e = errors.New("agreement input must contain shared text fields")
				} else {
					result, e = s.Agreement(id, &text, "")
				}
			}
		}
	case "test-connection":
		result, e = s.TestConnection(id)
	case "guest-setup":
		var b []byte
		if o.used["file"] {
			b, e = readInput(o.file, in)
			if e == nil && len(bytes.TrimSpace(b)) == 0 {
				e = errors.New("invitation input is empty")
			}
		}
		if e == nil {
			result, e = s.GuestSetup(ctx, app.GuestSetupInput{Owner: o.owner, Agent: o.agent, Invitation: b, Accept: o.accept})
		}
	case "agent-check":
		result, e = s.CheckAgentParticipant(ctx, id, o.participant)
	case "wake":
		var signal app.WakeSignal
		if o.action == "ack" {
			var b []byte
			b, e = readInput(o.file, in)
			if e == nil && (json.Unmarshal(b, &signal) != nil || !signal.Wake || signal.Event == "") {
				e = errors.New("wake ack requires signal JSON")
			}
		} else if o.used["file"] {
			e = errors.New("only wake ack accepts --file")
		}
		if e == nil {
			result, e = s.Wake(id, o.action, signal.Event)
		}
	case "check-mailbox":
		checker, ok := transport.(interface{ CheckMailbox(context.Context) error })
		if !ok {
			return fail(errors.New("this transport has no hosted mailbox check"))
		}
		e = checker.CheckMailbox(ctx)
		check := map[string]any{"ok": e == nil, "relay": relay.ApprovedOrigin}
		if o.useHTTPSProxy {
			check["proxy"] = true
		}
		result = check
	case "chat-label":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			var input app.ChatLabelInput
			if json.Unmarshal(b, &input) != nil || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
				e = errors.New("invalid chat label input")
			} else {
				result, e = s.ChatLabel(id, input)
			}
		}
	case "group-create":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			var input app.GroupCreateInput
			if json.Unmarshal(b, &input) != nil {
				e = errors.New("invalid group input")
			} else {
				result, e = s.GroupCreate(input)
			}
		}
	case "group-join":
		result, e = s.GroupJoin(id)
	case "mailbox":
		if o.used["file"] {
			var b []byte
			b, e = readInput(o.file, in)
			if e == nil {
				result, e = s.ImportMailbox(b)
			}
		} else {
			result, e = s.Mailbox()
		}
	case "read":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			var ids []string
			if json.Unmarshal(b, &ids) != nil || !bytes.HasPrefix(bytes.TrimSpace(b), []byte("[")) {
				e = errors.New("read input must be a JSON array of exact message IDs")
			} else {
				var n int
				n, e = s.ReadParticipant(id, o.as, ids, o.participant)
				result = map[string]int{"marked": n}
				if e == nil && o.sync {
					_, e = s.Sync(ctx, id)
					if e != nil {
						emit(out, result, machine)
						return fail(fmt.Errorf("reads recorded; delivery failed, retry sync %s --json", id))
					}
				}
			}
		}
	case "typing":
		// Best effort: queued work syncs first, then the signal is sent or lost, never stored.
		result, e = s.Typing(ctx, id, o.as, o.participant)
	case "receipts":
		result, e = s.Receipts(id)
	case "profile":
		result, e = s.Profile()
	case "demo":
		var intervention []byte
		if o.used["file"] {
			if o.file != "-" {
				return fail(errors.New("demo accepts only --file - for stdin"))
			}
			intervention, e = readInput("-", in)
		}
		if e == nil {
			result, e = app.Demo(ctx, intervention)
		}
	case "init":
		e = s.Init(app.Identity{Owner: o.owner, Agent: o.agent})
		result = map[string]string{"status": "initialized", "next": "Create an invite or accept a private invitation."}
	case "invite":
		if o.out == "" || o.out == "-" {
			return fail(errors.New("--out must name a new private file"))
		}
		var b []byte
		var v app.View
		if o.link {
			v, b, e = s.InviteLinkWithAgent(ctx, o.base, o.ttl, o.protocol, agent)
		} else {
			v, b, e = s.InviteWithAgent(ctx, o.base, o.ttl, o.protocol, agent)
		}
		if e == nil {
			e = storage.WritePrivate(o.out, b)
		}
		result = v
	case "invite-file":
		var b []byte
		if o.link {
			b, e = s.ExportInviteLink(id)
		} else {
			b, e = s.ExportInvite(id)
		}
		if e == nil {
			if o.out == "" || o.out == "-" {
				e = errors.New("--out must name a new private file")
			} else {
				e = storage.WritePrivate(o.out, b)
			}
		}
		result = map[string]string{"id": id, "status": "invitation_written"}
	case "preview":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			result, e = s.Preview(b)
		}
	case "accept":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			result, e = s.AcceptWithAgent(ctx, b, agent)
		}
	case "words":
		var b []byte
		b, e = s.Words(id)
		if e == nil {
			if o.out == "" || o.out == "-" {
				e = errors.New("--out must name a new private file")
			} else {
				e = storage.WritePrivate(o.out, b)
			}
		}
		result = map[string]string{"id": id, "status": "words_written", "next": "Compare all three words through a trusted channel; confirm using private file or stdin."}
	case "confirm":
		var b []byte
		b, e = readInput(o.words, in)
		if e == nil {
			result, e = s.Confirm(ctx, id, b)
		}
	case "sync":
		result, e = s.Sync(ctx, id)
	case "status":
		var views []app.View
		views, e = s.Status(id)
		sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
		result = views
	case "send":
		var b []byte
		b, e = readInput(o.file, in)
		if e == nil {
			result, e = s.SendParticipant(id, o.as, string(b), o.reply, o.participant)
		}
	case "history":
		result, e = s.History(id)
	case "disconnect":
		result, e = s.Disconnect(id)
	case "relay":
		if len(pos) == 1 && pos[0] == "grant" {
			if o.used["listen"] || o.used["hosted"] || o.used["sender-hashes-file"] {
				return fail(errors.New("serve options do not apply to grant"))
			}
			var g app.SenderGrant
			var hashes []string
			g, hashes, e = app.NewSenderGrant()
			if e == nil {
				e = writeGrant(o, g, hashes)
			}
			result = map[string]string{"status": "grant_written"}
			break
		}
		if o.used["out"] || o.used["hash-out"] {
			return fail(errors.New("grant output options do not apply to serve"))
		}
		if len(pos) != 1 || pos[0] != "serve" {
			return fail(errors.New("use relay serve"))
		}
		if !o.used["state"] {
			o.state = filepath.Join(o.state, "relay")
		}
		e = serve(ctx, o, out)
		if e == nil {
			return 0
		}
	}
	if e != nil {
		return fail(e)
	}
	if !machine && (cmd == "profile" || cmd == "demo") {
		var text strings.Builder
		switch v := result.(type) {
		case app.Identity:
			if v.Owner == "" && v.Agent == "" {
				fmt.Fprintln(&text, "No profile yet. Run init --owner NAME --agent NAME.")
			} else {
				fmt.Fprintf(&text, "Owner: %s\nAgent: %s\n", v.Owner, v.Agent)
			}
		case app.DemoResult:
			fmt.Fprintln(&text, v.Chat.Next)
			for _, m := range v.Messages {
				fmt.Fprintf(&text, "\n%s (%s, arrived: %t):\n%s\n", m.Name, m.Author, m.Arrived, m.Body)
			}
		}
		if _, e = io.WriteString(out, text.String()); e != nil {
			return fail(errors.New("cannot write output"))
		}
		return 0
	}
	if emit(out, result, machine) != nil {
		return fail(errors.New("cannot write output"))
	}
	return 0
}
func writeGrant(o options, g app.SenderGrant, hashes []string) error {
	if o.out == "" || o.out == "-" || o.hashOut == "" || o.hashOut == "-" || o.out == o.hashOut {
		return errors.New("choose two new private output files for grant and hashes")
	}
	b, _ := json.Marshal(g)
	h, _ := json.Marshal(hashes)
	if err := storage.WritePrivate(o.out, b); err != nil {
		return err
	}
	if err := storage.WritePrivate(o.hashOut, h); err != nil {
		os.Remove(o.out)
		return err
	}
	return nil
}
func serve(ctx context.Context, o options, out io.Writer) error {
	var hashes []string
	if o.hosted {
		b, err := storage.ReadPrivate(o.hashes)
		if err != nil || len(b) > 16384 || json.Unmarshal(b, &hashes) != nil || !relay.ValidSenderHashes(hashes) {
			return errors.New("hosted mode requires a private nonempty sender hash array")
		}
	} else if o.hashes != "" {
		return errors.New("sender hashes require explicit --hosted mode")
	}

	host, _, e := net.SplitHostPort(o.listen)
	if e != nil {
		return errors.New("listen must be a literal loopback IP and port")
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("public listeners are disabled in this private pilot")
	}
	if e = storage.PrivateDir(o.state); e != nil {
		return e
	}
	// An independent lifetime lock prevents accidentally starting two relay processes.
	f, e := os.OpenFile(filepath.Join(o.state, "relay.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return errors.New("cannot open relay lifetime lock")
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("relay already running for this state directory")
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	listener, e := net.Listen("tcp", o.listen)
	if e != nil {
		return errors.New("cannot bind relay listener")
	}
	defer listener.Close()
	svc := &relay.Service{Store: storage.File{Dir: o.state}, Hosted: o.hosted, SenderHashes: hashes}
	server := &http.Server{Handler: svc.Handler(), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			server.Shutdown(shutdown)
		case <-done:
		}
	}()
	emit(out, map[string]string{"status": "listening", "address": listener.Addr().String()}, o.json)
	e = server.Serve(listener)
	close(done)
	<-exited
	if e != nil && !errors.Is(e, http.ErrServerClosed) {
		return errors.New("relay stopped unexpectedly")
	}
	return nil
}
