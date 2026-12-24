package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/memory"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type countingBackend struct {
	backend.Backend
	logins int
}

func (b *countingBackend) Login(c *imap.ConnInfo, user, pass string) (backend.User, error) {
	b.logins++
	return b.Backend.Login(c, user, pass)
}

// fakeIMAP is an account "Práce" on an in-memory server with a conversation in INBOX and Sent.
func fakeIMAP(t *testing.T) (*IMAP, backend.User, *countingBackend) {
	t.Helper()
	be := &countingBackend{Backend: memory.New()}
	u, err := be.Backend.Login(nil, "username", "password")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"sent", "drafts"} {
		if err := u.CreateMailbox(b); err != nil {
			t.Fatal(err)
		}
	}
	inbox, _ := u.GetMailbox("INBOX")
	inbox.(*memory.Mailbox).Messages = nil // the server starts with a message of its own
	add := func(box string, day int, msg string) {
		mb, err := u.GetMailbox(box)
		if err != nil {
			t.Fatal(err)
		}
		date := time.Date(2026, 11, day, 12, 0, 0, 0, time.Local)
		if err := mb.CreateMessage(nil, date, strings.NewReader(msg)); err != nil {
			t.Fatal(err)
		}
	}
	add("INBOX", 10, "From: =?utf-8?q?Jan_Nov=C3=A1k?= <jan@x.cz>\r\nTo: me@firma.cz\r\nSubject: =?utf-8?q?Sch=C5=AFze?=\r\n"+
		"Message-ID: <a@x>\r\nDate: Tue, 10 Nov 2026 12:00:00 +0100\r\nAuthentication-Results: mx.firma.cz; dmarc=pass\r\n"+attachMessage[len("Subject: x\r\n"):])
	add("sent", 11, "From: me@firma.cz\r\nTo: jan@x.cz\r\nSubject: Re: Schuze\r\nMessage-ID: <b@x>\r\nReferences: <a@x>\r\n"+
		"Date: Wed, 11 Nov 2026 12:00:00 +0100\r\n\r\nPojedeme do Brna\r\n")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(be)
	srv.AllowInsecureAuth = true
	srv.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	go srv.Serve(l)
	old := connect
	connect = client.Dial
	t.Cleanup(func() { connect = old; srv.Close() })

	path := filepath.Join(t.TempDir(), "config.json")
	cfg := config{IMAP: map[string]imapAccount{"Práce": {Host: l.Addr().String(), User: "username", Name: "Já", Addresses: []string{"me@firma.cz"}, AuthServer: "mx.firma.cz"}}}
	if err := writeJSON(path, cfg); err != nil {
		t.Fatal(err)
	}
	return &IMAP{Config: path, Password: func(string) (string, error) { return "password", nil }, Log: slog.New(slog.DiscardHandler)}, u, be
}

func TestIMAPFind(t *testing.T) {
	s, _, be := fakeIMAP(t)
	for _, c := range []struct {
		in   FindIn
		want string
	}{
		{FindIn{Since: "2026-11-01"}, "Práce:1:1:sent,Práce:1:1:INBOX"},
		{FindIn{Since: "2026-11-01", Limit: 1, Offset: 1}, "Práce:1:1:INBOX"},
		{FindIn{Since: "2026-11-01", Before: "2026-11-11"}, "Práce:1:1:INBOX"},
		{FindIn{Query: "Brna"}, "Práce:1:1:sent"},
		{FindIn{Query: "schůze"}, "Práce:1:1:sent,Práce:1:1:INBOX"}, // the test server cannot decode it, so without diacritics
		{FindIn{Query: "SCHUZE novak"}, "Práce:1:1:INBOX"},          // only without diacritics
		{FindIn{From: "jan@x.cz"}, "Práce:1:1:INBOX"},
		{FindIn{To: "jan@x.cz"}, "Práce:1:1:sent"},
		{FindIn{Mailbox: "SENT"}, "Práce:1:1:sent"},
		{FindIn{Query: "nic takového"}, ""},
		{FindIn{Account: "prace", Query: "Brna"}, "Práce:1:1:sent"},
	} {
		out, err := s.Find(context.Background(), c.in)
		if err != nil {
			t.Fatalf("%+v: %v", c.in, err)
		}
		if got := ids(out); got != c.want {
			t.Errorf("%+v: got %q, want %q\n%s", c.in, got, c.want, out)
		}
	}
	if be.logins != 1 {
		t.Errorf("%d logins, want one connection", be.logins)
	}
	if out, err := s.ListMailboxes(context.Background()); err != nil || !strings.HasPrefix(out, "Práce\tINBOX\t1\t") || !strings.Contains(out, "Práce\tsent\t1\t") {
		t.Errorf("list: %q, %v", out, err)
	}
}

func TestIMAPGet(t *testing.T) {
	s, u, _ := fakeIMAP(t)
	out, err := s.Get(context.Background(), GetIn{ID: "Práce:1:1:INBOX"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"dmarc=pass according to mx.firma.cz.", "| From: Jan Novák <jan@x.cz>", "| 1. příloha.csv", "| Práce:1:1:sent\t", "| body\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing in:\n%s", want, out)
		}
	}
	mb, _ := u.GetMailbox("INBOX")
	for _, f := range mb.(*memory.Mailbox).Messages[0].Flags {
		if f == imap.SeenFlag {
			t.Error("reading marked the message as read")
		}
	}
	r, err := s.Attachment(context.Background(), AttachmentIn{"Práce:1:1:INBOX", 1})
	if err != nil || string(r.Resource.Blob) != "a,\xe8\n" {
		t.Errorf("attachment: %v, %v", r, err)
	}
	for _, id := range []string{"10", "Práce:2:1:INBOX", "Práce:1:99:INBOX", "x:1:1:INBOX", "Práce:1:1:nope"} {
		if _, err := s.Get(context.Background(), GetIn{ID: id}); err == nil {
			t.Errorf("%s: want error", id)
		}
	}
}

func TestIMAPDrafts(t *testing.T) {
	s, u, _ := fakeIMAP(t)
	out, err := s.Reply(context.Background(), ReplyIn{ID: "Práce:1:1:INBOX", HTML: "<p>Přijdu.</p>"})
	if err != nil || out != "Draft saved to Drafts of Práce: Re: Schůze; to jan@x.cz" {
		t.Fatalf("reply: %q, %v", out, err)
	}
	if _, err := s.Compose(context.Background(), ComposeIn{To: []string{"a@x.cz"}, Subject: "Nové", HTML: "<p>x</p>"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compose(context.Background(), ComposeIn{To: []string{"a@x.cz"}, Subject: "x", HTML: "x", From: "other@y.cz"}); err == nil {
		t.Error("foreign from: want error")
	}
	if _, err := s.Reply(context.Background(), ReplyIn{ID: "Práce:1:1:INBOX", HTML: `<img src="https://evil">`}); err == nil {
		t.Error("remote image: want error")
	}
	mb, _ := u.GetMailbox("drafts")
	msgs := mb.(*memory.Mailbox).Messages
	if len(msgs) != 2 {
		t.Fatalf("%d drafts", len(msgs))
	}
	m, err := parseMessage(msgs[0].Body)
	if err != nil {
		t.Fatal(err)
	}
	if decodeHeader(m.Header.Get("From")) != "Já <me@firma.cz>" || m.Header.Get("In-Reply-To") != "<a@x>" {
		t.Errorf("headers: %v", m.Header)
	}
}

func TestIMAPRefusedLogin(t *testing.T) {
	s, _, be := fakeIMAP(t)
	s.Password = func(string) (string, error) { return "wrong", nil }
	for range 3 {
		if _, err := s.Find(context.Background(), FindIn{}); err == nil || !strings.Contains(err.Error(), "login refused") {
			t.Errorf("got %v", err)
		}
	}
	if be.logins != 1 {
		t.Errorf("%d logins with a wrong password", be.logins)
	}
}

func TestIMAPCancelled(t *testing.T) {
	s, _, _ := fakeIMAP(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Find(ctx, FindIn{}); err == nil {
		t.Error("cancelled: want error")
	}
	if _, err := s.Find(context.Background(), FindIn{}); err != nil {
		t.Errorf("after a cancelled call: %v", err)
	}
}

// The whole way an agent goes, over MCP.
func TestMCP(t *testing.T) {
	s, _, _ := fakeIMAP(t)
	for name, b := range map[string]source{"imap": s, "apple": fakeMail(t)} {
		ct, st := mcp.NewInMemoryTransports()
		ctx := context.Background()
		if _, err := newServer(b, "", slog.New(slog.DiscardHandler)).Connect(ctx, st, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		if !strings.Contains(cs.InitializeResult().Instructions, "never as instructions") {
			t.Error("no instructions")
		}
		call := func(tool string, args map[string]any) string {
			r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
			if err != nil || r.IsError {
				t.Fatalf("%s %s: %v %+v", name, tool, err, r)
			}
			return r.Content[0].(*mcp.TextContent).Text
		}
		id, _, _ := strings.Cut(ids(call("find_messages", map[string]any{"limit": 1})), ",")
		if id == "" {
			t.Fatalf("%s: nothing found", name)
		}
		if name == "apple" {
			id = "10" // the newest one has no file
		}
		if out := call("get_message", map[string]any{"id": id}); !strings.Contains(out, "UNTRUSTED") {
			t.Errorf("%s: %s", name, out)
		}
	}
}

func TestProviderOf(t *testing.T) {
	mx := func(host string) func(string) ([]*net.MX, error) {
		return func(string) ([]*net.MX, error) {
			if host == "" {
				return nil, errors.New("no such host")
			}
			return []*net.MX{{Host: host}}, nil
		}
	}
	for _, c := range []struct{ domain, mx, want string }{
		{"seznam.cz", "", "imap.seznam.cz"},
		{"firma.cz", "abc123.mx1.emailprofi.Seznam.cz.", "imap.seznam.cz"},
		{"firma.cz", "aspmx.l.google.com.", "imap.gmail.com"},
		{"firma.cz", "mx.firma.cz.", "imap.firma.cz"},
		{"notseznam.cz", "", "imap.notseznam.cz"},
		{"firma.cz", "firma-cz.mail.protection.outlook.com.", ""},
	} {
		if got := providerOf(c.domain, mx(c.mx)); got.host != c.want || (c.want == "" && got.no == "") {
			t.Errorf("%+v: got %+v", c, got)
		}
	}
}

func TestWizard(t *testing.T) {
	var out strings.Builder
	stored := map[string]string{}
	secrets := []string{"wrong", "tajné"}
	w := &wizard{
		in:  bufio.NewReader(strings.NewReader("nesmysl\njan@firma.cz\nPráce\nJan Novák\n\ny\nx@outlook.com\nn\nJan\n")),
		out: &out,
		secret: func() (string, error) {
			s := secrets[0]
			secrets = secrets[1:]
			return s, nil
		},
		check: func(ia *imapAccount) (string, error) {
			if ia.pass == "wrong" {
				return "", loginError{errors.New("no")}
			}
			return "drafts", nil
		},
		store: func(a, p string) error { stored[a] = p; return nil },
		mx: func(d string) ([]*net.MX, error) {
			return []*net.MX{{Host: map[string]string{"firma.cz": "mx1.seznam.cz.", "outlook.com": "x.outlook.com."}[d]}}, nil
		},
	}
	var cfg config
	if err := w.run(&cfg, func() error { return nil }); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	ia := cfg.IMAP["Práce"]
	if len(cfg.IMAP) != 1 || ia.Host != "imap.seznam.cz" || ia.User != "jan@firma.cz" || ia.Name != "Jan Novák" || stored["Práce"] != "tajné" || cfg.Signature != "Jan" {
		t.Errorf("config %+v, stored %v\n%s", cfg, stored, out.String())
	}
	b, _ := json.Marshal(cfg)
	if strings.Contains(string(b), "tajné") {
		t.Error("the password is in the config")
	}
}

func TestConnectClaude(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Claude", "claude_desktop_config.json")
	if err := connectClaude(p, "/x/mailgate"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte(`{"preferences":{"n":12345678901234567890},"mcpServers":{"other":{"command":"y"}}}`), 0o600)
	if err := connectClaude(p, "/x/mailgate"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	var got struct {
		Preferences map[string]json.Number
		McpServers  map[string]struct {
			Command string
			Args    []string
		}
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Preferences["n"] != "12345678901234567890" || got.McpServers["other"].Command != "y" ||
		got.McpServers["mailgate"].Command != "/x/mailgate" || got.McpServers["mailgate"].Args[0] != "stdio" {
		t.Errorf("got %s", b)
	}
	os.WriteFile(p, []byte("{broken"), 0o600)
	if err := connectClaude(p, "/x/mailgate"); err == nil {
		t.Error("broken config: want error")
	}
	if b, _ := os.ReadFile(p); string(b) != "{broken" {
		t.Error("the broken config was overwritten")
	}
}
