package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Index is a full-text index of message bodies. Mail's Spotlight data cannot be queried by file,
// so mailgate parses the .emlx files itself; they are named after the message id.
type Index struct {
	Path string // index database
	Root string // ~/Library/Mail
	Log  *slog.Logger
}

const maxBody = 1 << 20

func sqliteURI(path, query string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String()
}

func (x *Index) open() (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(x.Path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteURI(x.Path, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"))
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS bodies USING fts5(body, tokenize='unicode61 remove_diacritics 2')`); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Run indexes new messages now and then every interval until ctx is done.
func (x *Index) Run(ctx context.Context, interval time.Duration) {
	for {
		if err := x.Update(ctx); err != nil && ctx.Err() == nil {
			x.Log.Error("index update failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// ponytail: messages are indexed once; a message whose body is downloaded later keeps the partial text.
func (x *Index) Update(ctx context.Context) error {
	start := time.Now()
	db, err := x.open()
	if err != nil {
		return err
	}
	defer db.Close()
	have := map[int64]bool{}
	rows, err := db.QueryContext(ctx, "SELECT rowid FROM bodies")
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		have[id] = true
	}
	rows.Close()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { tx.Rollback() }()
	added := 0
	err = filepath.WalkDir(x.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".emlx") {
			return ctx.Err()
		}
		stem, _, _ := strings.Cut(d.Name(), ".")
		id, err := strconv.ParseInt(stem, 10, 64)
		if err != nil || have[id] {
			return nil
		}
		have[id] = true
		body, err := emlxText(p)
		if err != nil {
			x.Log.Warn("cannot parse message, indexed empty", "path", p, "err", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO bodies(rowid, body) VALUES (?, ?)", id, body); err != nil {
			return err
		}
		if added++; added%1000 == 0 {
			if err := tx.Commit(); err != nil {
				return err
			}
			x.Log.Info("indexing", "added", added)
			tx, err = db.BeginTx(ctx, nil)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if added > 0 {
		x.Log.Info("index updated", "added", added, "total", len(have), "took", time.Since(start).Round(time.Second))
	}
	return nil
}

// readEmlx returns the RFC 822 message of an .emlx file: a byte count line, the message, a plist.
func readEmlx(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(f)
	line, err := r.ReadString('\n')
	if err != nil {
		f.Close()
		return nil, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if err != nil {
		f.Close()
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r, n))
	f.Close()
	return b, err
}

// emlxText returns the searchable text of an .emlx file.
func emlxText(path string) (string, error) {
	raw, err := readEmlx(path)
	if err != nil {
		return "", err
	}
	msg, err := parseMessage(raw)
	if err != nil {
		return "", err
	}
	return partText(textproto.MIMEHeader(msg.Header), msg.Body, 0), nil
}

func decodeTransfer(h textproto.MIMEHeader, body io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "quoted-printable":
		return &decoder{body: body, decode: decodeQuoted}
	case "base64":
		return &decoder{body: body, decode: decodeBase64}
	}
	return body
}

// decoder decodes the whole body on the first read.
type decoder struct {
	body   io.Reader
	decode func([]byte) []byte
	out    *bytes.Reader
}

func (d *decoder) Read(p []byte) (int, error) {
	if d.out == nil {
		b, _ := io.ReadAll(d.body)
		d.out = bytes.NewReader(d.decode(b))
	}
	return d.out.Read(p)
}

// decodeQuoted decodes quoted-printable. Unlike the standard library it keeps what is malformed,
// where that one would drop the rest of the text.
func decodeQuoted(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for line := range bytes.Lines(b) {
		text := bytes.TrimRight(line, " \t\r\n")
		end := []byte("\n")
		if len(line) == 0 || line[len(line)-1] != '\n' {
			text, end = line, nil
		} else if bytes.HasSuffix(line, []byte("\r\n")) {
			end = []byte("\r\n")
		}
		if t, soft := bytes.CutSuffix(text, []byte("=")); soft {
			text, end = t, nil
		}
		for len(text) > 0 {
			if text[0] == '=' && len(text) > 2 {
				if n, err := hex.DecodeString(string(text[1:3])); err == nil {
					out, text = append(out, n[0]), text[3:]
					continue
				}
			}
			out, text = append(out, text[0]), text[1:]
		}
		out = append(out, end...)
	}
	return out
}

var base64Values = func() (t [256]int8) {
	for i := range t {
		t[i] = -1
	}
	for i, c := range []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/") {
		t[c] = int8(i)
	}
	return t
}()

var reBase64Line = regexp.MustCompile(`^[=\s]*([A-Za-z0-9+/]{4})*([A-Za-z0-9+/]{4}|[A-Za-z0-9+/]{2}[A-Za-z0-9+/=]=)\s*(\n|$)`)

// decodeBase64 skips foreign characters. It goes on after padding when more base64 follows, as
// some senders join encoded pieces, and not when a mailing list added a plain footer.
func decodeBase64(b []byte) []byte {
	out := make([]byte, 0, len(b)/4*3)
	var acc uint32
	bits := 0
	for i, c := range b {
		if c == '=' && bits > 0 {
			acc, bits = 0, 0
			if !reBase64Line.Match(b[i:]) {
				break
			}
		}
		v := base64Values[c]
		if v < 0 {
			continue
		}
		acc, bits = acc<<6|uint32(v), bits+6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits))
		}
	}
	return out
}

var (
	reScript = regexp.MustCompile(`(?is)<(style|script)\b.*?</(style|script)>`)
	reTag    = regexp.MustCompile(`(?s)<[^>]*>`)
)

// partText extracts the text of a MIME part: text/plain and text/html, recursing into multiparts
// and attached messages, skipping everything else.
func partText(h textproto.MIMEHeader, body io.Reader, depth int) string {
	if depth > 10 {
		return ""
	}
	mt, params := mediaType(h, "text/plain")
	body = decodeTransfer(h, body)
	switch {
	case strings.HasPrefix(mt, "multipart/"):
		mr := multipart.NewReader(body, params["boundary"])
		var parts []string
		for {
			p, err := mr.NextRawPart()
			if err != nil {
				break
			}
			if t := partText(p.Header, p, depth+1); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	case mt == "message/rfc822":
		msg, err := mail.ReadMessage(body)
		if err != nil {
			return ""
		}
		return msg.Header.Get("Subject") + "\n" + partText(textproto.MIMEHeader(msg.Header), msg.Body, depth+1)
	case mt == "text/plain" || mt == "text/html":
		s := decodeText(mt, params, body, maxBody)
		if mt == "text/html" {
			s = html.UnescapeString(reTag.ReplaceAllString(reScript.ReplaceAllString(s, " "), " "))
		}
		return s
	}
	return ""
}

// ftsQuery turns folded words into an FTS5 query: every word as a prefix, all required.
func ftsQuery(words []string) string {
	var q []string
	for _, w := range words {
		if w = strings.ReplaceAll(w, `"`, ""); w != "" {
			q = append(q, `"`+w+`"*`)
		}
	}
	return strings.Join(q, " ")
}
