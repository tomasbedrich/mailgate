package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/text/encoding/htmlindex"
)

const (
	maxAttachment = 25 << 20
	maxImage      = 5 << 20 // larger images are rejected by the model API
)

const pdfTextScript = `
use framework "Quartz"
on run argv
  set d to current application's PDFDocument's alloc()'s initWithURL:(current application's NSURL's fileURLWithPath:(item 2 of argv))
  if d is missing value then error "not a readable PDF"
  set t to d's |string|()
  if t is missing value then return ""
  return t as text
end run
`

type attachment struct {
	Name, Type, Charset, Part string
	Data                      []byte
}

// emlxAttachments lists the attachments of an .emlx file. In a .partial.emlx the attachment parts
// are empty and Mail keeps each file in Attachments/<id>/<MIME part number>/ next to Messages/.
func emlxAttachments(path string) ([]attachment, error) {
	msg, err := readEmlx(path)
	if err != nil {
		return nil, err
	}
	var out []attachment
	collectAttachments(textproto.MIMEHeader(msg.Header), msg.Body, "", &out, 0)
	id, partial := strings.CutSuffix(filepath.Base(path), ".partial.emlx")
	if !partial {
		return out, nil
	}
	dir := filepath.Join(filepath.Dir(path), "..", "Attachments", id)
	for i, a := range out {
		if len(a.Data) > 0 {
			continue
		}
		if f := storedFile(filepath.Join(dir, a.Part), a.Name); f != "" {
			out[i].Data, _ = os.ReadFile(f)
		} else if f := storedFile(dir, a.Name); f != "" {
			out[i].Data, _ = os.ReadFile(f)
		}
	}
	return out, nil
}

// storedFile finds the file Mail saved for an attachment: the only file in dir, or one named name below it.
func storedFile(dir, name string) string {
	var files []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	if len(files) == 1 {
		return files[0]
	}
	for _, f := range files {
		if filepath.Base(f) == name {
			return f
		}
	}
	return ""
}

// collectAttachments walks the MIME tree numbering parts like IMAP: 1, 2, 2.1, ...
func collectAttachments(h textproto.MIMEHeader, body io.Reader, part string, out *[]attachment, depth int) {
	if depth > 10 {
		return
	}
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		mt, params = "application/octet-stream", nil
	}
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for i := 1; ; i++ {
			p, err := mr.NextRawPart()
			if err != nil {
				return
			}
			sub := strconv.Itoa(i)
			if part != "" {
				sub = part + "." + sub
			}
			collectAttachments(p.Header, p, sub, out, depth+1)
		}
	}
	part = cmp.Or(part, "1")
	disp, dparams, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	name := cmp.Or(dparams["filename"], params["name"])
	if dec, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
		name = dec
	}
	if name == "" && disp == "attachment" {
		name = "part " + part
	}
	if name == "" {
		return
	}
	data, _ := io.ReadAll(io.LimitReader(decodeTransfer(h, body), maxAttachment))
	*out = append(*out, attachment{Name: filepath.Base(name), Type: mt, Charset: params["charset"], Part: part, Data: data})
}

// emlxPath finds the message file under its account's directory.
// ponytail: walks the account's mail directory on every call; store paths in the body index if it gets slow.
func (m *Mail) emlxPath(ctx context.Context, id int64) (string, error) {
	box, err := m.mailboxURL(ctx, id)
	if err != nil {
		return "", err
	}
	host, _ := splitURL(box)
	dirs, _ := filepath.Glob(filepath.Join(m.Root, "V*", host))
	names := []string{fmt.Sprintf("%d.emlx", id), fmt.Sprintf("%d.partial.emlx", id)}
	found := ""
	for _, dir := range dirs {
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && slices.Contains(names, d.Name()) {
				found = p
				return fs.SkipAll
			}
			return ctx.Err()
		})
		if found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("message %d is not downloaded, open it in Mail first", id)
}

func (m *Mail) attachments(ctx context.Context, id int64) ([]attachment, error) {
	p, err := m.emlxPath(ctx, id)
	if err != nil {
		return nil, err
	}
	return emlxAttachments(p)
}

func attachmentList(as []attachment) string {
	if len(as) == 0 {
		return ""
	}
	lines := []string{"Attachments (read with get_attachment):"}
	for i, a := range as {
		size := "not downloaded"
		if len(a.Data) > 0 {
			size = fmt.Sprintf("%d KB", (len(a.Data)+1023)/1024)
		}
		lines = append(lines, fmt.Sprintf("%d. %s (%s, %s)", i+1, a.Name, a.Type, size))
	}
	return strings.Join(lines, "\n")
}

// Attachment returns attachment n (1-based) as text, or as an image the model can see.
func (m *Mail) Attachment(ctx context.Context, id int64, n int) ([]mcp.Content, error) {
	as, err := m.attachments(ctx, id)
	if err != nil {
		return nil, err
	}
	if n < 1 || n > len(as) {
		return nil, fmt.Errorf("message %d has %d attachments, see get_message", id, len(as))
	}
	a := as[n-1]
	if len(a.Data) == 0 {
		return nil, fmt.Errorf("%s is not downloaded, open the message in Mail first", a.Name)
	}
	m.Log.Info("read attachment", "id", id, "n", n, "type", a.Type, "bytes", len(a.Data))
	return m.render(ctx, a)
}

func (m *Mail) render(ctx context.Context, a attachment) ([]mcp.Content, error) {
	var err error
	ext := strings.ToLower(filepath.Ext(a.Name))
	var text string
	switch {
	case slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, a.Type):
		if len(a.Data) > maxImage {
			return nil, fmt.Errorf("%s is %d MB, images over 5 MB are not supported", a.Name, len(a.Data)>>20)
		}
		return []mcp.Content{&mcp.ImageContent{Data: a.Data, MIMEType: a.Type}}, nil
	case a.Type == "application/pdf" || ext == ".pdf":
		text, err = withTempFile(a.Data, ".pdf", func(p string) (string, error) { return m.OSA(ctx, pdfTextScript, p) })
		if err == nil && strings.TrimSpace(text) == "" {
			err = errors.New(a.Name + " has no text layer (scanned PDF?)")
		}
	case slices.Contains([]string{".doc", ".docx", ".rtf", ".odt", ".wordml", ".webarchive"}, ext):
		text, err = withTempFile(a.Data, ext, func(p string) (string, error) {
			out, err := exec.CommandContext(ctx, "/usr/bin/textutil", "-convert", "txt", "-stdout", p).Output()
			return string(out), err
		})
	case strings.HasPrefix(a.Type, "text/") || strings.HasPrefix(a.Type, "message/") ||
		strings.HasSuffix(a.Type, "json") || strings.HasSuffix(a.Type, "xml") ||
		slices.Contains([]string{".txt", ".csv", ".json", ".xml", ".md", ".ics", ".log", ".eml", ".html"}, ext):
		text = string(a.Data)
		if e, err := htmlindex.Get(a.Charset); err == nil && a.Charset != "" {
			if b, err := e.NewDecoder().Bytes(a.Data); err == nil {
				text = string(b)
			}
		}
	default:
		err = fmt.Errorf("cannot read %s (%s): supported are text, images, PDF and Word/RTF/ODT", a.Name, a.Type)
	}
	if err != nil {
		return nil, err
	}
	if len(text) > 200000 {
		text = text[:200000] + "\n[truncated]"
	}
	return []mcp.Content{&mcp.TextContent{Text: text}}, nil
}

func withTempFile(data []byte, ext string, f func(path string) (string, error)) (string, error) {
	dir, err := os.MkdirTemp("", "mailgate")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "attachment"+ext)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return "", err
	}
	return f(p)
}
