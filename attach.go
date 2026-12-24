package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxAttachment = 60 << 20
	maxListed     = 50     // attachments named in a message
	maxFileText   = 200000 // characters of a file returned as text
)

type attachment struct {
	Name, Type, Part string
	Data             []byte
	params           map[string]string // of the Content-Type
}

// emlxAttachments lists the attachments of an .emlx file. In a .partial.emlx the attachment parts
// are empty and Mail keeps each file in Attachments/<id>/<MIME part number>/ next to Messages/.
func emlxAttachments(path string) ([]attachment, error) {
	raw, err := readEmlx(path)
	if err != nil {
		return nil, err
	}
	out, err := attachmentsOf(raw)
	if err != nil {
		return nil, err
	}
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
		} else if f := storedFile(dir, a.Name); filepath.Base(f) == a.Name {
			out[i].Data, _ = os.ReadFile(f)
		}
	}
	return out, nil
}

func attachmentsOf(raw []byte) ([]attachment, error) {
	msg, err := parseMessage(raw)
	if err != nil {
		return nil, err
	}
	var out []attachment
	collectAttachments(textproto.MIMEHeader(msg.Header), msg.Body, "", &out, 0)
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
	if depth > maxDepth {
		return
	}
	mt, params := mediaType(h, "")
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for i := 1; i <= maxParts; i++ {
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
		return
	}
	part = cmp.Or(part, "1")
	disp, name := disposition(h, params)
	if mt == "" { // undeclared
		mt = "text/plain"
		if name != "" || disp == "attachment" {
			mt = "application/octet-stream"
		}
	}
	if name == "" {
		inline := mt == "text/plain" || mt == "text/html" || (strings.HasPrefix(mt, "image/") && h.Get("Content-Id") != "")
		switch _, sub, _ := strings.Cut(mt, "/"); {
		case mt == "message/rfc822":
			name = "message.eml"
		case mt == "text/calendar":
			name = "invite.ics"
		case inline && disp != "attachment":
			return
		case len(sub) <= 4: // pdf, png, ...
			name = "part " + part + "." + sub
		default:
			name = "part " + part
		}
	}
	data, _ := io.ReadAll(io.LimitReader(decodeTransfer(h, body), maxAttachment+1))
	*out = append(*out, attachment{Name: filepath.Base(name), Type: mt, Part: part, Data: data, params: params})
	if mt == "message/rfc822" {
		if msg, err := parseMessage(data); err == nil {
			collectAttachments(textproto.MIMEHeader(msg.Header), msg.Body, part, out, depth+1)
		}
	}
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

func attachmentList(as []attachment) string {
	if len(as) == 0 {
		return ""
	}
	lines := []string{"Attachments (read with get_attachment):"}
	for i, a := range as {
		if i == maxListed {
			lines = append(lines, fmt.Sprintf("and %d more", len(as)-i))
			break
		}
		size := "not downloaded"
		if len(a.Data) > 0 {
			size = fmt.Sprintf("%d KB", (len(a.Data)+1023)/1024)
		}
		if why := runnable(a.Name, a.Data); why != "" {
			size += ", blocked: " + why
		}
		lines = append(lines, fmt.Sprintf("%d. %s (%s, %s)", i+1, oneLine(a.Name), oneLine(a.Type), size))
	}
	return strings.Join(lines, "\n")
}

// pickAttachment returns attachment n (1-based) unless it is a program.
func pickAttachment(as []attachment, id string, n int) (attachment, error) {
	if n < 1 || n > len(as) {
		return attachment{}, fmt.Errorf("message %s has %d attachments, see get_message", id, len(as))
	}
	a := as[n-1]
	if why := runnable(a.Name, a.Data); why != "" {
		return a, fmt.Errorf("attachment %d is blocked: %s", n, why)
	}
	if len(a.Data) == 0 {
		return a, fmt.Errorf("attachment %d is empty, or Apple Mail has not downloaded it yet", n)
	}
	if len(a.Data) > maxAttachment {
		return a, fmt.Errorf("attachment %d is larger than %d MB", n, maxAttachment>>20)
	}
	a.Name = strings.NewReplacer("/", "_", `\`, "_", ":", "_").Replace(oneLine(a.Name))
	a.Type = realType(a.Type, a.Data)
	return a, nil
}

// original returns the file unchanged, as an embedded resource with its MIME type. Claude Code saves it.
func (a attachment) original(id string, n int) mcp.Content {
	u := &url.URL{Scheme: "mailgate", Host: "attachment", Path: fmt.Sprintf("/%s/%d/%s", id, n, a.Name)}
	return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: u.String(), MIMEType: a.Type, Blob: a.Data}}
}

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

// readable returns the file as text or as an image, for Claude Desktop, which does not pass other
// files to the model. macOS tools do the parsing, in a process of their own with a time limit.
func (a attachment) readable(ctx context.Context) (mcp.Content, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ext := strings.ToLower(filepath.Ext(a.Name))
	text := ""
	err := errors.New("only text, images, PDF, Word, RTF and ODT files can be read; ask the user to open it")
	switch {
	case strings.HasPrefix(a.Type, "image/"):
		// Images over about 1 MB do not fit into a result in Claude Desktop.
		data, mt := a.Data, a.Type
		if len(data) > 600<<10 || !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, mt) {
			mt = "image/jpeg"
			data, err = convert(a.Data, ext, func(p string) ([]byte, error) {
				if out, err := exec.CommandContext(ctx, "/usr/bin/sips", "-s", "format", "jpeg", "-s", "formatOptions", "70", "-Z", "1600", p, "--out", p+".jpg").CombinedOutput(); err != nil {
					return nil, fmt.Errorf("%w: %s", err, oneLine(string(out)))
				}
				return os.ReadFile(p + ".jpg")
			})
			if err != nil {
				return nil, errors.New("the image cannot be converted")
			}
		}
		return &mcp.ImageContent{Data: data, MIMEType: mt}, nil
	case a.Type == "application/pdf" || ext == ".pdf":
		var out []byte
		out, err = convert(a.Data, ".pdf", func(p string) ([]byte, error) {
			s, err := osa(ctx, pdfTextScript, p)
			return []byte(s), err
		})
		if text = string(out); err == nil && strings.TrimSpace(text) == "" {
			err = errors.New("the PDF has no text, it is probably a scan; ask the user to open it")
		}
	case slices.Contains([]string{".doc", ".docx", ".rtf", ".odt"}, ext):
		var out []byte
		out, err = convert(a.Data, ext, func(p string) ([]byte, error) {
			return exec.CommandContext(ctx, "/usr/bin/textutil", "-convert", "txt", "-stdout", p).Output()
		})
		text = string(out)
	case a.Type == "text/html" || ext == ".html" || ext == ".htm":
		text, _ = htmlToText(decodeText("text/html", a.params, bytes.NewReader(a.Data), maxReadBody), true)
		err = nil
	case a.Type == "message/rfc822" || ext == ".eml":
		var msg *mail.Message
		if msg, err = parseMessage(a.Data); err == nil {
			text = readBody(textproto.MIMEHeader(msg.Header), msg.Body, 0).text
		}
	case strings.HasPrefix(a.Type, "text/") || strings.HasSuffix(a.Type, "json") || strings.HasSuffix(a.Type, "/xml") ||
		slices.Contains([]string{".txt", ".csv", ".json", ".xml", ".md", ".ics", ".log"}, ext):
		text, err = decodeText("text/plain", a.params, bytes.NewReader(a.Data), maxReadBody), nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the attachment: %w", err)
	}
	if len(text) > maxReadBody {
		text = strings.ToValidUTF8(text[:maxReadBody], "")
	}
	text = sanitize(text)
	note := ""
	if r := []rune(text); len(r) > maxFileText {
		text = string(r[:maxFileText])
		note = fmt.Sprintf("\nThe file is longer, these are the first %d of %d characters.", maxFileText, len(r))
	}
	return &mcp.TextContent{Text: warning(suspicions(text)) + fence(text) + note}, nil
}

// convert runs f on a temporary file with data.
func convert(data []byte, ext string, f func(path string) ([]byte, error)) ([]byte, error) {
	dir, err := os.MkdirTemp("", "mailgate")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "attachment"+ext)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return nil, err
	}
	return f(p)
}
