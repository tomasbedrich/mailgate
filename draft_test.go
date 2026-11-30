package main

import (
	"bytes"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var replyOrig = "From: =?utf-8?q?Jan_Nov=C3=A1k?= <jan@x.cz>\r\n" +
	"To: Me <ME@icloud.com>, other@y.cz\r\nCc: c@z.cz, me@icloud.com\r\n" +
	"Subject: =?utf-8?q?Sch=C5=AFze?=\r\nMessage-ID: <a@x>\r\nReferences: <r@x>\r\n" +
	"Date: Mon, 16 Nov 2026 08:34:00 +0100\r\n" + testMessage[len("Subject: =?utf-8?q?Sch=C5=AFze?=\r\n"):]

func TestReplyDraft(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Prague")
	defer func(l *time.Location) { time.Local = l }(time.Local)
	time.Local = loc

	orig, err := mail.ReadMessage(strings.NewReader(replyOrig))
	if err != nil {
		t.Fatal(err)
	}
	acct := mailAccount{"iCloud", "Tomáš Bedřich", []string{"other@icloud.com", "me@icloud.com"}}
	d := replyDraft(orig, acct, true)
	if *d.From != (mail.Address{Name: "Tomáš Bedřich", Address: "ME@icloud.com"}) ||
		len(d.To) != 2 || d.To[0].Name != "Jan Novák" || d.To[1].Address != "other@y.cz" || addrList(d.Cc) != "<c@z.cz>" ||
		d.Subject != "Re: Schůze" || d.InReplyTo != "<a@x>" || d.References != "<r@x> <a@x>" {
		t.Errorf("reply all: %+v from %s to %s cc %s", d, d.From, addrList(d.To), addrList(d.Cc))
	}
	if d := replyDraft(orig, acct, false); len(d.To) != 1 || d.To[0].Address != "jan@x.cz" || d.Cc != nil {
		t.Errorf("reply: to %s cc %s", addrList(d.To), addrList(d.Cc))
	}

	d.Attribution, d.QuoteText, d.QuoteHTML = quoteOf(orig)
	if d.Attribution != "On 16. 11. 2026, at 08:34, Jan Novák <jan@x.cz> wrote:" || d.QuoteText != "Sídlo soudu" ||
		!strings.Contains(d.QuoteHTML, "Krajský soud") {
		t.Errorf("quote: %q %q %q", d.Attribution, d.QuoteText, d.QuoteHTML)
	}
	d.Date, d.Signature, d.HTML = time.Now(), "Tomáš Bedřich", "<p>Ahoj,</p><p>díky<br>J.</p>"

	plain, htm, ct := built(t, d)
	if want := "Ahoj,\n\ndíky\nJ.\n\nTomáš Bedřich\n\n\n> On 16. 11. 2026, at 08:34, Jan Novák <jan@x.cz> wrote:\n> \n> Sídlo soudu"; plain != want || htm != "" || !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("plain draft: %q, html %q, %s", plain, htm, ct)
	}

	f := filepath.Join(t.TempDir(), "příloha.csv")
	os.WriteFile(f, []byte("a,b"), 0o600)
	d.HTML, d.Rich, d.Attachments, d.Font, d.FontSize = "<p>je to <b>hotové</b></p>", true, []string{f}, "Helvetica", 13
	plain, htm, ct = built(t, d)
	if !strings.HasPrefix(ct, "multipart/mixed") || !strings.HasPrefix(plain, "je to hotové") ||
		!strings.Contains(htm, `<div style="font-family: 'Helvetica'; font-size: 13px"><p>je to <b>hotové</b></p><div><br></div><div>Tomáš Bedřich</div></div>`) ||
		!strings.Contains(htm, `<blockquote type="cite"><div>On 16. 11. 2026, at 08:34, Jan Novák &lt;jan@x.cz&gt; wrote:</div><br><p>Krajský soud &amp; spol.</p></blockquote>`) {
		t.Errorf("rich draft: %s\n%q\n%s", ct, plain, htm)
	}
	msg, _ := d.build()
	m, _ := mail.ReadMessage(bytes.NewReader(msg))
	var as []attachment
	collectAttachments(textproto.MIMEHeader(m.Header), m.Body, "", &as, 0)
	if len(as) != 1 || as[0].Name != "příloha.csv" || string(as[0].Data) != "a,b" {
		t.Errorf("attachments: %+v", as)
	}
}

func built(t *testing.T, d *draft) (plain, htm, ct string) {
	t.Helper()
	msg, err := d.build()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bytes.ReplaceAll(msg, []byte("\r\n"), nil), []byte("\n")) {
		t.Error("bare LF in message")
	}
	m, err := mail.ReadMessage(bytes.NewReader(msg))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("X-Uniform-Type-Identifier") != "com.apple.mail-draft" || m.Header.Get("In-Reply-To") != "<a@x>" {
		t.Errorf("headers: %v", m.Header)
	}
	textParts(textproto.MIMEHeader(m.Header), m.Body, &plain, &htm, 0)
	return strings.ReplaceAll(plain, "\r\n", "\n"), htm, m.Header.Get("Content-Type")
}

func TestDecodeHeader(t *testing.T) {
	for in, want := range map[string]string{
		"=?iso-8859-2?q?Sch=F9ze?=": "Schůze",
		"=?utf-8?q?Sch=C5=AFze?= x": "Schůze x",
		"=?x-unknown?q?abc?=":       "=?x-unknown?q?abc?=",
	} {
		if got := decodeHeader(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
