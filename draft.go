package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

// Drafts for accounts listed in the config are built here and stored with IMAP APPEND, so Mail
// does not have to be driven through its UI. The password comes from the login keychain:
// security add-generic-password -s mailgate -a <account name> -w

type config struct {
	Signature string                 `json:"signature"`
	IMAP      map[string]imapAccount `json:"imap"`
}

type imapAccount struct {
	Host string `json:"host"`
	User string `json:"user"`
	// The fields below have defaults that fit most servers.
	Name       string   `json:"name,omitempty"`        // the user's name in From, without Apple Mail only
	Addresses  []string `json:"addresses,omitempty"`   // the user's addresses, without Apple Mail only; default is User
	Drafts     string   `json:"drafts,omitempty"`      // the Drafts mailbox when it is not found by itself
	AuthServer string   `json:"auth_server,omitempty"` // the server id to trust in Authentication-Results
	pass       string
}

// authServer returns the id the account's server writes in Authentication-Results. Gmail puts its
// own header on top of every message it receives.
func (a imapAccount) authServer() string {
	if a.AuthServer == "" && strings.HasPrefix(a.Host, "imap.gmail.com") {
		return "mx.google.com"
	}
	return a.AuthServer
}

func loadConfig(path string) (config, error) {
	var c config
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// imapDest returns the IMAP account for a Mail account, or why the draft goes through Mail's UI.
func imapDest(c config, acct string) (*imapAccount, string) {
	ia, ok := c.IMAP[acct]
	if !ok {
		return nil, ""
	}
	var err error
	if ia.pass, err = keychainPassword(acct); err != nil {
		return nil, err.Error()
	}
	return &ia, ""
}

func keychainPassword(acct string) (string, error) {
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", "mailgate", "-a", acct, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("no IMAP password for %q in the keychain", acct)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

func appendDraft(ia *imapAccount, msg []byte) error {
	c, err := dialIMAP(ia)
	if err != nil {
		return err
	}
	defer c.Logout()
	return saveDraft(c, ia, msg)
}

const accountInfoScript = `
on run argv
  tell application "Mail"
    set out to {(message font) & tab & ((message font size) as integer)}
    repeat with a in accounts
      set AppleScript's text item delimiters to ","
      set fn to ""
      try
        set fn to full name of a
      end try
      set end of out to (name of a) & tab & fn & tab & ((email addresses of a) as text)
    end repeat
  end tell
  set AppleScript's text item delimiters to linefeed
  return out as text
end run
`

const checkMailScript = `
on run argv
  set {_x, acctName} to argv
  tell application "Mail" to check for new mail for account acctName
end run
`

type mailAccount struct {
	Name, FullName string
	Addresses      []string
}

func (a mailAccount) owns(addr string) bool {
	return slices.ContainsFunc(a.Addresses, func(s string) bool { return strings.EqualFold(s, addr) })
}

func (m *Mail) accountInfo(ctx context.Context) (font string, size int, accts []mailAccount, err error) {
	out, err := m.OSA(ctx, accountInfoScript)
	if err != nil {
		return "", 0, nil, err
	}
	lines := strings.Split(out, "\n")
	font, sz, _ := strings.Cut(lines[0], "\t")
	size, _ = strconv.Atoi(sz)
	for _, l := range lines[1:] {
		f := strings.SplitN(l, "\t", 3)
		if len(f) == 3 {
			accts = append(accts, mailAccount{f[0], f[1], strings.Split(f[2], ",")})
		}
	}
	return font, size, accts, nil
}

type draft struct {
	Date                  time.Time
	From                  *mail.Address
	To, Cc, Bcc           []*mail.Address
	Subject               string
	InReplyTo, References string
	HTML                  string // the text as an HTML fragment
	Rich                  bool
	Signature             string
	Font                  string
	FontSize              int
	Attribution           string // "On ..., X wrote:" above the quote; empty = no quote
	QuoteText, QuoteHTML  string
	Attachments           []string
}

type part struct {
	h    textproto.MIMEHeader
	body []byte
}

func textPart(mt, s string) part {
	var b bytes.Buffer
	w := quotedprintable.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return part{textproto.MIMEHeader{"Content-Type": {mt + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}, b.Bytes()}
}

func multipartOf(sub string, parts ...part) part {
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		w, _ := mw.CreatePart(p.h)
		w.Write(p.body)
	}
	mw.Close()
	return part{textproto.MIMEHeader{"Content-Type": {"multipart/" + sub + "; boundary=" + mw.Boundary()}}, b.Bytes()}
}

func filePart(path string) (part, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return part{}, err
	}
	name := filepath.Base(path)
	mt, params, err := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(name)))
	if err != nil {
		mt, params = "application/octet-stream", map[string]string{}
	}
	params["name"] = name
	enc := base64.StdEncoding.EncodeToString(data)
	var b bytes.Buffer
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return part{textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(mt, params)},
		"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
		"Content-Transfer-Encoding": {"base64"},
	}, b.Bytes()}, nil
}

func addrList(as []*mail.Address) string {
	var s []string
	for _, a := range as {
		s = append(s, a.String())
	}
	return strings.Join(s, ", ")
}

// build renders the draft as Mail writes its own: plain text, or plain text and HTML when the
// text has formatting, with the signature below the text and the quote below the signature.
func (d *draft) build() ([]byte, error) {
	d.Date, d.Rich = time.Now(), reFormatting.MatchString(d.HTML)
	text, _ := htmlToText(d.HTML, true)
	if d.Signature != "" {
		text += "\n\n" + d.Signature
	}
	if d.Attribution != "" {
		text += "\n\n\n" + quoteLines(d.Attribution+"\n\n"+d.QuoteText)
	}
	body := textPart("text/plain", text)
	if d.Rich {
		style := ""
		if d.Font != "" {
			style = fmt.Sprintf(` style="font-family: '%s'; font-size: %dpx"`, html.EscapeString(d.Font), d.FontSize)
		}
		h := `<html><head><meta http-equiv="content-type" content="text/html; charset=utf-8"></head>` +
			`<body style="overflow-wrap: break-word; -webkit-nbsp-mode: space; line-break: after-white-space;">` +
			"<div" + style + ">" + d.HTML
		if d.Signature != "" {
			h += "<div><br></div><div>" + strings.ReplaceAll(html.EscapeString(d.Signature), "\n", "<br>") + "</div>"
		}
		h += "</div>"
		if d.Attribution != "" {
			h += `<div><br><blockquote type="cite"><div>` + html.EscapeString(d.Attribution) + "</div><br>" + d.QuoteHTML + "</blockquote></div>"
		}
		body = multipartOf("alternative", body, textPart("text/html", h+"</body></html>"))
	}
	if len(d.Attachments) > 0 {
		parts := []part{body}
		for _, p := range d.Attachments {
			fp, err := filePart(p)
			if err != nil {
				return nil, err
			}
			parts = append(parts, fp)
		}
		body = multipartOf("mixed", parts...)
	}

	var b bytes.Buffer
	hdr := func(k, v string) {
		if v != "" {
			b.WriteString(k + ": " + v + "\r\n")
		}
	}
	_, domain, _ := strings.Cut(d.From.Address, "@")
	hdr("Date", d.Date.Format(time.RFC1123Z))
	hdr("From", d.From.String())
	hdr("To", addrList(d.To))
	hdr("Cc", addrList(d.Cc))
	hdr("Bcc", addrList(d.Bcc))
	hdr("Subject", mime.QEncoding.Encode("utf-8", d.Subject))
	hdr("Message-ID", "<"+rand.Text()+"@"+domain+">")
	hdr("In-Reply-To", d.InReplyTo)
	hdr("References", d.References)
	hdr("MIME-Version", "1.0")
	hdr("X-Uniform-Type-Identifier", "com.apple.mail-draft")
	for _, k := range []string{"Content-Type", "Content-Disposition", "Content-Transfer-Encoding"} {
		hdr(k, body.h.Get(k))
	}
	b.WriteString("\r\n")
	b.Write(body.body)
	return b.Bytes(), nil
}

func quoteLines(s string) string {
	lines := strings.Split(strings.TrimRight(lineEnds.Replace(s), "\n"), "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

// textParts finds the first text/plain and text/html body of a message, skipping attachments.
func textParts(h textproto.MIMEHeader, body io.Reader, plain, htm *string, depth int) {
	if depth > maxDepth {
		return
	}
	if d, _, _ := mime.ParseMediaType(h.Get("Content-Disposition")); d == "attachment" {
		return
	}
	mt, params := mediaType(h, "text/plain")
	body = decodeTransfer(h, body)
	switch {
	case strings.HasPrefix(mt, "multipart/"):
		mr := multipart.NewReader(body, params["boundary"])
		for range maxParts {
			p, err := mr.NextRawPart()
			if err != nil {
				return
			}
			textParts(p.Header, p, plain, htm, depth+1)
		}
		return
	case mt == "text/plain" && *plain == "", mt == "text/html" && *htm == "":
		if s := decodeText(mt, params, body, maxReadBody); mt == "text/plain" {
			*plain = s
		} else {
			*htm = s
		}
	}
}

// quoteOf returns Mail's attribution line and the original's text and HTML to quote.
// Images of the original are not carried into the quote.
func quoteOf(orig *mail.Message) (attribution, text, htm string) {
	var plain, rich string
	textParts(textproto.MIMEHeader(orig.Header), orig.Body, &plain, &rich, 0)
	text = plain
	if text == "" {
		text, _ = htmlToText(rich, false)
	}
	text = lineEnds.Replace(text)
	htm, err := cleanQuote(rich)
	if err != nil || strings.TrimSpace(htm) == "" {
		htm = strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")
	}
	sender := orig.Header.Get("From")
	if as := parseList(sender); len(as) > 0 {
		sender = person(as[0].Name, as[0].Address)
	}
	attribution = sender + " wrote:"
	if t, err := orig.Header.Date(); err == nil {
		t = t.Local()
		attribution = "On " + t.Format("2. 1. 2006") + ", at " + t.Format("15:04") + ", " + attribution
	}
	return attribution, text, htm
}

// wordDecoder decodes RFC 2047 words in any charset, not only UTF-8 and ISO-8859-1.
var wordDecoder = &mime.WordDecoder{CharsetReader: func(charset string, r io.Reader) (io.Reader, error) {
	e, err := htmlindex.Get(charset)
	if err != nil {
		return nil, err
	}
	return e.NewDecoder().Reader(r), nil
}}

// decodeHeader returns the header decoded, or unchanged when it cannot be decoded.
func decodeHeader(s string) string {
	if d, err := wordDecoder.DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// parseList parses a From, To or similar header, nil when it is empty or malformed.
func parseList(h string) []*mail.Address {
	as, _ := (&mail.AddressParser{WordDecoder: wordDecoder}).ParseList(h)
	return as
}

func parseAddrs(ss []string) []*mail.Address {
	var out []*mail.Address
	for _, s := range ss {
		if a, err := mail.ParseAddress(s); err == nil {
			out = append(out, a)
		} else {
			out = append(out, &mail.Address{Address: strings.TrimSpace(s)})
		}
	}
	return out
}

// replyDraft addresses a reply like Mail: to Reply-To or From, with reply all also to the original
// To and Cc, never to the account's own addresses, from the address the message was sent to.
func replyDraft(orig *mail.Message, acct mailAccount, all bool) *draft {
	hl := func(k string) []*mail.Address { return parseList(orig.Header.Get(k)) }
	d := &draft{From: &mail.Address{Name: acct.FullName}}
	for _, a := range slices.Concat(hl("To"), hl("Cc"), hl("Delivered-To")) {
		if acct.owns(a.Address) {
			d.From.Address = a.Address
			break
		}
	}
	if d.From.Address == "" && len(acct.Addresses) > 0 {
		d.From.Address = acct.Addresses[0]
	}
	seen := map[string]bool{}
	add := func(dst *[]*mail.Address, as []*mail.Address) {
		for _, a := range as {
			k := strings.ToLower(a.Address)
			if !seen[k] && !acct.owns(a.Address) {
				seen[k] = true
				*dst = append(*dst, a)
			}
		}
	}
	to := hl("Reply-To")
	if len(to) == 0 {
		to = hl("From")
	}
	add(&d.To, to)
	if all {
		add(&d.To, hl("To"))
		add(&d.Cc, hl("Cc"))
	}
	d.Subject = decodeHeader(orig.Header.Get("Subject"))
	if !strings.HasPrefix(strings.ToLower(d.Subject), "re:") {
		d.Subject = "Re: " + d.Subject
	}
	d.InReplyTo = strings.Join(strings.Fields(orig.Header.Get("Message-ID")), " ")
	d.References = strings.Join(strings.Fields(orig.Header.Get("References")+" "+d.InReplyTo), " ")
	return d
}

// draft builds the reply to orig from the account that received it.
func (in ReplyIn) draft(orig *mail.Message, acct mailAccount) *draft {
	d := replyDraft(orig, acct, in.ReplyAll)
	d.Attribution, d.QuoteText, d.QuoteHTML = quoteOf(orig)
	d.HTML, d.Attachments = in.HTML, in.Attachments
	return d
}

func (in ComposeIn) draft(from *mail.Address) *draft {
	return &draft{From: from, To: parseAddrs(in.To), Cc: parseAddrs(in.Cc), Bcc: parseAddrs(in.Bcc),
		Subject: in.Subject, HTML: in.HTML, Attachments: in.Attachments}
}

// imapReply stores a reply via IMAP. When it returns no output the draft goes through Mail's UI,
// and why says why, if there is a reason to report.
func (m *Mail) imapReply(ctx context.Context, in ReplyIn, id int64, acct string) (out, why string) {
	cfg, err := loadConfig(m.Config)
	if err != nil {
		return "", err.Error()
	}
	ia, why := imapDest(cfg, acct)
	if ia == nil {
		return "", why
	}
	p, err := m.emlxPath(ctx, id)
	if err != nil {
		return "", err.Error()
	}
	raw, err := readEmlx(p)
	if err != nil {
		return "", err.Error()
	}
	orig, err := parseMessage(raw)
	if err != nil {
		return "", err.Error()
	}
	font, size, accts, err := m.accountInfo(ctx)
	if err != nil {
		return "", err.Error()
	}
	i := slices.IndexFunc(accts, func(a mailAccount) bool { return a.Name == acct })
	if i < 0 {
		return "", fmt.Sprintf("account %q not found in Mail", acct)
	}
	return m.storeDraft(ctx, acct, ia, cfg, in.draft(orig, accts[i]), font, size)
}

// imapCompose is imapReply for a new message; the account is the one owning the from address.
func (m *Mail) imapCompose(ctx context.Context, in ComposeIn) (out, why string) {
	if in.From == "" {
		return "", ""
	}
	cfg, err := loadConfig(m.Config)
	if err != nil {
		return "", err.Error()
	}
	if len(cfg.IMAP) == 0 {
		return "", ""
	}
	from, err := mail.ParseAddress(in.From)
	if err != nil {
		return "", "from: " + err.Error()
	}
	font, size, accts, err := m.accountInfo(ctx)
	if err != nil {
		return "", err.Error()
	}
	i := slices.IndexFunc(accts, func(a mailAccount) bool { return a.owns(from.Address) })
	if i < 0 {
		return "", ""
	}
	ia, why := imapDest(cfg, accts[i].Name)
	if ia == nil {
		return "", why
	}
	if from.Name == "" {
		from.Name = accts[i].FullName
	}
	return m.storeDraft(ctx, accts[i].Name, ia, cfg, in.draft(from), font, size)
}

func (m *Mail) storeDraft(ctx context.Context, acct string, ia *imapAccount, cfg config, d *draft, font string, size int) (out, why string) {
	d.Signature, d.Font, d.FontSize = cfg.Signature, font, size
	msg, err := d.build()
	if err != nil {
		return "", err.Error()
	}
	m.Log.Info("imap append", "account", acct, "rich", d.Rich, "attachments", len(d.Attachments), "bytes", len(msg))
	if err := appendDraft(ia, msg); err != nil {
		return "", "IMAP " + ia.Host + ": " + err.Error()
	}
	if _, err := m.OSA(ctx, checkMailScript, acct); err != nil {
		m.Log.Warn("cannot make Mail check for new mail", "account", acct, "err", err)
	}
	return d.saved(acct) + "; not opened in Mail", ""
}

// saved describes the stored draft. It names the recipients, because the original's Reply-To may
// send a reply somewhere else than to its sender.
func (d *draft) saved(acct string) string {
	var to []string
	all := slices.Concat(d.To, d.Cc, d.Bcc)
	for i, a := range all {
		if i == 20 {
			to = append(to, fmt.Sprintf("and %d more", len(all)-i))
			break
		}
		addr := oneLine(a.Address)
		if strings.ContainsAny(addr, " \"") || len(addr) > 100 { // may be prose of the sender
			addr = fmt.Sprintf("%q", cut(addr, 100))
		}
		to = append(to, addr)
	}
	// The subject of a reply is the sender's text, so it is quoted and short.
	out := fmt.Sprintf("Draft saved to Drafts of %s: subject %q; to %s", acct, cut(oneLine(d.Subject), 80), strings.Join(to, ", "))
	if d.Rich {
		out += "; rich text"
	}
	if len(d.Attachments) > 0 {
		out += "; attached " + strings.Join(d.Attachments, ", ")
	}
	if d.Signature == "" {
		out += "; no signature is configured"
	}
	return out
}
