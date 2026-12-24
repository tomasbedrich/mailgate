package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	for name, s := range map[string]string{"accounts": listAccountsScript, "get": getMessageScript, "reply": replyScript, "compose": composeScript, "accountInfo": accountInfoScript, "checkMail": checkMailScript} {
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
CREATE TABLE messages(ROWID INTEGER PRIMARY KEY, subject, sender, mailbox, date_received, read, deleted, flagged, conversation_id);
CREATE TABLE subjects(ROWID INTEGER PRIMARY KEY, subject);
CREATE TABLE addresses(ROWID INTEGER PRIMARY KEY, address, comment);
CREATE TABLE mailboxes(ROWID INTEGER PRIMARY KEY, url);
CREATE TABLE recipients(ROWID INTEGER PRIMARY KEY, message, address, type);
CREATE TABLE labels(message_id, mailbox_id);
INSERT INTO subjects VALUES (1, 'Schůze rodičů'), (2, 'Faktura 100% hotovo'), (3, 'Smazaná');
INSERT INTO addresses VALUES (1, 'ucitel@pg.cz', 'Jan Učitel'), (2, 'shop@x.cz', NULL), (3, 'me@x.cz', 'Tomáš');
INSERT INTO mailboxes VALUES (1, 'imap://AAA/INBOX'), (2, 'imap://BBB/%5BGmail%5D/All%20Mail'), (3, 'imap://BBB/INBOX'), (4, 'imap://BBB/%5BGmail%5D/D%C5%AFle%C5%BEit%C3%A9');
INSERT INTO messages VALUES (10, 1, 1, 1, 1764000000, 0, 0, 0, 7), (11, 2, 2, 2, 1764100000, 1, 0, 1, 7), (12, 3, 2, 2, 1764200000, 1, 1, 0, 7);
INSERT INTO recipients VALUES (1, 11, 3, 0);
INSERT INTO labels VALUES (11, 3), (11, 4);`)
	if err != nil {
		t.Fatal(err)
	}
	msgs := filepath.Join(root, "V10", "AAA", "INBOX.mbox", "Data", "Messages")
	if err := os.MkdirAll(msgs, 0o700); err != nil {
		t.Fatal(err)
	}
	writeEmlx(t, filepath.Join(msgs, "10.emlx"), testMessage)
	writeEmlx(t, filepath.Join(msgs, "12.partial.emlx"), "Subject: x\r\n\r\nkrajsky soud smazano\r\n")
	idx := &Index{Path: filepath.Join(root, "idx dir", "bodies.db"), Root: root, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for range 2 { // the second run must skip indexed messages
		if err := idx.Update(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	return &Mail{
		Root:  root,
		Index: idx.Path,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		OSA: func(context.Context, string, ...string) (string, error) {
			return "AAA\tPG Plzeň\nBBB\tOsobní", nil
		},
	}
}

func ids(out string) string {
	var r []string
	for _, line := range strings.Split(out, "\n") {
		if id, _, ok := strings.Cut(line, "\t"); ok {
			r = append(r, id)
		}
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
		{FindIn{Query: "faktura tomas"}, "11"}, // recipient name
		{FindIn{Query: "100%"}, "11"},
		{FindIn{Query: "1_0"}, ""},
		{FindIn{Query: "Krajský soud"}, "10"}, // body, HTML part in ISO-8859-2
		{FindIn{Query: "kraj"}, "10"},         // body word prefix
		{FindIn{Query: "soud sídlo"}, "10"},   // body, base64 plain part
		{FindIn{Query: "soud rodicu"}, ""},    // one word in body, the other in subject
		{FindIn{Query: "smazana"}, ""},
		{FindIn{Account: "pg plzen"}, "10"},
		{FindIn{Mailbox: "all mail"}, "11"},
		{FindIn{Mailbox: "inbox"}, "11,10"}, // Gmail label
		{FindIn{Mailbox: "dulezite"}, "11"},
		{FindIn{UnreadOnly: true}, "10"},
		{FindIn{Limit: 1}, "11"},
		{FindIn{Limit: 1, Offset: 1}, "10"},
		{FindIn{FlaggedOnly: true}, "11"},
		{FindIn{From: "ucitel"}, "10"},
		{FindIn{From: "tomas"}, ""}, // only a recipient
		{FindIn{To: "tomas"}, "11"},
		{FindIn{Subject: "krajsky"}, ""}, // only in the body
		{FindIn{Subject: "SCHUZE", From: "pg.cz", Query: "soud"}, "10"},
		{FindIn{Since: "2025-11-25"}, "11"},
		{FindIn{Before: "2025-11-25"}, "10"},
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
	if _, err := m.Find(context.Background(), FindIn{Since: "yesterday"}); err == nil {
		t.Error("bad day: want error")
	}
	if out, _ := m.Find(context.Background(), FindIn{Limit: 1}); !strings.Contains(out, "continue with offset 1") {
		t.Errorf("no hint about the next page: %s", out)
	}
}

func TestLocateAndList(t *testing.T) {
	m := fakeMail(t)
	acct, box, err := m.locate(context.Background(), 11)
	if err != nil || acct != "Osobní" || box != "[Gmail]/All Mail" {
		t.Errorf("locate = %q, %q, %v", acct, box, err)
	}
	out, err := m.ListMailboxes(context.Background())
	if err != nil || out != "PG Plzeň\tINBOX\t1\t1\nOsobní\t[Gmail]/All Mail\t1\t0\nOsobní\t[Gmail]/Důležité\t1\t0\nOsobní\tINBOX\t1\t0" {
		t.Errorf("list = %q, %v", out, err)
	}
}

// Plain part: "Sídlo soudu" in base64; HTML part: "Krajský soud" in quoted-printable ISO-8859-2.
const testMessage = "Subject: =?utf-8?q?Sch=C5=AFze?=\r\n" +
	"Content-Type: multipart/alternative; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
	"U8OtZGxvIHNvdWR1\r\n" +
	"--b\r\nContent-Type: text/html; charset=iso-8859-2\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
	"<style>p{color:red}</style><p>Krajsk=FD soud &amp; spol.</p>\r\n" +
	"--b--\r\n"

func writeEmlx(t *testing.T, path, msg string) {
	t.Helper()
	data := fmt.Sprintf("%d\n%s<?xml version=\"1.0\"?><plist/>", len(msg), msg)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestEmlxText(t *testing.T) {
	p := filepath.Join(t.TempDir(), "1.emlx")
	writeEmlx(t, p, testMessage)
	got, err := emlxText(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Sídlo soudu") || !strings.Contains(got, "Krajský soud & spol.") || strings.Contains(got, "color") {
		t.Errorf("emlxText = %q", got)
	}
}

func TestRichTextTitles(t *testing.T) {
	got := richTextTitles()
	if !slices.Contains(got, "Make Rich Text") || !slices.Contains(got, "Převést na formát RTF") {
		t.Errorf("richTextTitles = %q", got)
	}
}

func TestFormattingDetection(t *testing.T) {
	for html, want := range map[string]bool{
		"<p>Ahoj</p><p>díky</p>":     false,
		"<p>a<br>b</p>":              false,
		"<p>je to <b>hotové</b></p>": true,
		"<UL><li>x</li></UL>":        true,
		`<a href="x">odkaz</a>`:      true,
	} {
		if got := reFormatting.MatchString(html); got != want {
			t.Errorf("%q: got %v", html, got)
		}
	}
}

// Part 2 is a base64 text file with an RFC 2231 name, part 3 a stub whose file Mail stored separately.
const attachMessage = "Subject: x\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
	"--b\r\nContent-Type: text/csv; charset=iso-8859-2\r\nContent-Disposition: attachment; filename*=UTF-8''p%C5%99%C3%ADloha.csv\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\nYSzoCg==\r\n" +
	"--b\r\nContent-Type: application/pdf; name=\"=?utf-8?q?smlouva=2Epdf?=\"\r\nContent-Disposition: attachment\r\n\r\n" +
	"--b--\r\n"

func TestEmlxAttachments(t *testing.T) {
	data := filepath.Join(t.TempDir(), "Data")
	msgs := filepath.Join(data, "Messages")
	stored := filepath.Join(data, "Attachments", "7", "3")
	for _, d := range []string{msgs, stored} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stored, "smlouva.pdf"), []byte("%PDF"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(msgs, "7.partial.emlx")
	writeEmlx(t, p, attachMessage)
	as, err := emlxAttachments(p)
	if err != nil {
		t.Fatal(err)
	}
	got := attachmentList(as)
	want := "Attachments (read with get_attachment):\n1. příloha.csv (text/csv, 1 KB)\n2. smlouva.pdf (application/pdf, 1 KB)"
	if got != want || string(as[1].Data) != "%PDF" || as[1].Part != "3" {
		t.Errorf("got %q, part %q, data %q", got, as[1].Part, as[1].Data)
	}
}

func TestAttachment(t *testing.T) {
	m := fakeMail(t)
	msgs := filepath.Join(m.Root, "V10", "BBB", "[Gmail].mbox", "All Mail.mbox", "Data", "Messages")
	if err := os.MkdirAll(msgs, 0o700); err != nil {
		t.Fatal(err)
	}
	writeEmlx(t, filepath.Join(msgs, "11.emlx"), attachMessage)
	r, err := m.Attachment(context.Background(), AttachmentIn{"11", 1})
	if err != nil {
		t.Fatal(err)
	}
	if c := r.Resource; string(c.Blob) != "a,\xe8\n" || c.MIMEType != "text/csv" || c.URI != "mailgate://attachment/11/1/p%C5%99%C3%ADloha.csv" {
		t.Errorf("got %q %q %q", c.URI, c.MIMEType, c.Blob)
	}
	if _, err := m.Attachment(context.Background(), AttachmentIn{"11", 3}); err == nil {
		t.Error("attachment 3 of 2: want error")
	}
	if _, err := m.Attachment(context.Background(), AttachmentIn{"10", 1}); err == nil {
		t.Error("message without attachments: want error")
	}
}

func TestCheckFiles(t *testing.T) {
	f := filepath.Join(t.TempDir(), "a.pdf")
	os.WriteFile(f, nil, 0o600)
	if err := checkFiles([]string{f}); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"a.pdf", filepath.Dir(f), f + "x"} {
		if checkFiles([]string{bad}) == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}
