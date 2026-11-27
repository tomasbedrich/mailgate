package main

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFold(t *testing.T) {
	for in, want := range map[string]string{"Plzeň": "plzen", "ŠKOLA Řeč": "skola rec", "abc": "abc"} {
		if got := fold(in); got != want {
			t.Errorf("fold(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScriptsCompile(t *testing.T) {
	for name, s := range map[string]string{"accounts": listAccountsScript, "get": getMessageScript, "reply": replyScript} {
		if out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(t.TempDir(), "s.scpt"), "-e", s).CombinedOutput(); err != nil {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
}

func fakeMail(t *testing.T) *Mail {
	t.Helper()
	root := filepath.Join(t.TempDir(), "Mail Root")
	dir := filepath.Join(root, "V10", "MailData")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "Envelope Index"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
CREATE TABLE messages(ROWID INTEGER PRIMARY KEY, subject, sender, mailbox, date_received, read, deleted);
CREATE TABLE subjects(ROWID INTEGER PRIMARY KEY, subject);
CREATE TABLE addresses(ROWID INTEGER PRIMARY KEY, address, comment);
CREATE TABLE mailboxes(ROWID INTEGER PRIMARY KEY, url);
CREATE TABLE recipients(ROWID INTEGER PRIMARY KEY, message, address, type);
INSERT INTO subjects VALUES (1, 'Schůze rodičů'), (2, 'Faktura 100% hotovo'), (3, 'Smazaná');
INSERT INTO addresses VALUES (1, 'ucitel@skola.example', 'Jan Učitel'), (2, 'shop@x.cz', NULL), (3, 'me@x.cz', 'Karel');
INSERT INTO mailboxes VALUES (1, 'imap://AAA/INBOX'), (2, 'imap://BBB/%5BGmail%5D/All%20Mail');
INSERT INTO messages VALUES (10, 1, 1, 1, 1764000000, 0, 0), (11, 2, 2, 2, 1764100000, 1, 0), (12, 3, 2, 2, 1764200000, 1, 1);
INSERT INTO recipients VALUES (1, 11, 3, 0);`)
	if err != nil {
		t.Fatal(err)
	}
	return &Mail{
		Root: root,
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		OSA: func(context.Context, string, ...string) (string, error) {
			return "AAA\tFirma Plzeň\nBBB\tOsobní", nil
		},
		Spotlight: func(_ context.Context, words []string) ([]int64, error) {
			if strings.Join(words, " ") == "telo" {
				return []int64{10}, nil
			}
			return nil, nil
		},
	}
}

func ids(out string) string {
	if out == "No messages found." {
		return ""
	}
	var r []string
	for _, line := range strings.Split(out, "\n") {
		id, _, _ := strings.Cut(line, "\t")
		r = append(r, id)
	}
	return strings.Join(r, ",")
}

func TestFind(t *testing.T) {
	m := fakeMail(t)
	for _, c := range []struct {
		in   FindIn
		want string
	}{
		{FindIn{}, "11,10"},
		{FindIn{Query: "schuze RODICU"}, "10"},
		{FindIn{Query: "Učitel"}, "10"},
		{FindIn{Query: "ucitel"}, "10"},
		{FindIn{Query: "faktura karel"}, "11"}, // recipient name
		{FindIn{Query: "100%"}, "11"},
		{FindIn{Query: "1_0"}, ""},
		{FindIn{Query: "Tělo"}, "10"}, // Spotlight body match
		{FindIn{Query: "smazana"}, ""},
		{FindIn{Account: "firma plzen"}, "10"},
		{FindIn{Mailbox: "all mail"}, "11"},
		{FindIn{UnreadOnly: true}, "10"},
		{FindIn{Limit: 1}, "11"},
	} {
		out, err := m.Find(context.Background(), c.in)
		if err != nil {
			t.Fatalf("%+v: %v", c.in, err)
		}
		if got := ids(out); got != c.want {
			t.Errorf("%+v: got %q, want %q\n%s", c.in, got, c.want, out)
		}
	}
	if _, err := m.Find(context.Background(), FindIn{Account: "nope"}); err == nil {
		t.Error("unknown account: want error")
	}
}

func TestLocateAndList(t *testing.T) {
	m := fakeMail(t)
	acct, box, err := m.locate(context.Background(), 11)
	if err != nil || acct != "Osobní" || box != "[Gmail]/All Mail" {
		t.Errorf("locate = %q, %q, %v", acct, box, err)
	}
	out, err := m.ListMailboxes(context.Background())
	if err != nil || out != "Firma Plzeň\tINBOX\nOsobní\t[Gmail]/All Mail" {
		t.Errorf("list = %q, %v", out, err)
	}
}
