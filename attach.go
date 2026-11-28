package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxAttachment = 25 << 20

type attachment struct {
	Name, Type, Part string
	Data             []byte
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
	*out = append(*out, attachment{Name: filepath.Base(name), Type: mt, Part: part, Data: data})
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

// Attachment returns attachment n (1-based) unchanged, as an embedded resource with its MIME type.
func (m *Mail) Attachment(ctx context.Context, id int64, n int) (*mcp.EmbeddedResource, error) {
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
	u := &url.URL{Scheme: "mailgate", Host: "attachment", Path: fmt.Sprintf("/%d/%d/%s", id, n, a.Name)}
	return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: u.String(), MIMEType: a.Type, Blob: a.Data}}, nil
}
