package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

const (
	usage = "usage: mailgate serve | mailgate version"
	addr  = "127.0.0.1:8788"
)

type IDIn struct {
	ID int64 `json:"id" jsonschema:"message id from find_messages"`
}

type AttachmentIn struct {
	ID int64 `json:"id" jsonschema:"message id from find_messages"`
	N  int   `json:"n" jsonschema:"attachment number from the list at the end of get_message"`
}

type ReplyIn struct {
	ID          int64    `json:"id" jsonschema:"message id from find_messages"`
	HTML        string   `json:"html" jsonschema:"reply text as an HTML fragment. Only <p> and <br> keep a plain-text message plain; <b>, <i>, <ul>/<ol> with <li> or <a> switch it to rich text"`
	ReplyAll    bool     `json:"reply_all,omitempty" jsonschema:"reply to all recipients"`
	Attachments []string `json:"attachments,omitempty" jsonschema:"absolute paths of files to attach"`
}

type ComposeIn struct {
	To          []string `json:"to" jsonschema:"recipient addresses"`
	Cc          []string `json:"cc,omitempty" jsonschema:"cc addresses"`
	Bcc         []string `json:"bcc,omitempty" jsonschema:"bcc addresses"`
	Subject     string   `json:"subject"`
	HTML        string   `json:"html" jsonschema:"message text as an HTML fragment. Only <p> and <br> keep a plain-text message plain; <b>, <i>, <ul>/<ol> with <li> or <a> switch it to rich text"`
	From        string   `json:"from,omitempty" jsonschema:"sender address of one of the Mail accounts, e.g. Name <me@example.com>; empty = Mail's default account"`
	Attachments []string `json:"attachments,omitempty" jsonschema:"absolute paths of files to attach"`
}

func ptr[T any](v T) *T { return &v }

func result(log *slog.Logger, tool string) func(string, error) (*mcp.CallToolResult, any, error) {
	return func(text string, err error) (*mcp.CallToolResult, any, error) {
		if err != nil {
			log.Error("tool failed", "tool", tool, "err", err)
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "mailgate: " + err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	}
}

func newServer(m *Mail, log *slog.Logger) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "mailgate", Version: version}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}

	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_mailboxes",
		Description: "List all Apple Mail accounts and their mailboxes, one 'account<TAB>mailbox' per line.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return result(log, "list_mailboxes")(m.ListMailboxes(ctx))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "find_messages",
		Description: "Search Apple Mail messages in all accounts and mailboxes, newest first. A message matches when " +
			"every query word occurs in its subject, sender or recipients, or every word starts a word in its body. " +
			"One message per line, tab-separated: id, date received, sender, subject, account, mailbox (Gmail: labels), read/unread.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in FindIn) (*mcp.CallToolResult, any, error) {
		return result(log, "find_messages")(m.Find(ctx, in))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_message",
		Description: "Get headers, plain-text body and a numbered list of attachments of one Apple Mail message.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in IDIn) (*mcp.CallToolResult, any, error) {
		return result(log, "get_message")(m.Get(ctx, in.ID))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "get_attachment",
		Description: "Get one attachment of a message as the original file: an embedded resource with its MIME type, " +
			"the file name at the end of its URI.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AttachmentIn) (*mcp.CallToolResult, any, error) {
		r, err := m.Attachment(ctx, in.ID, in.N)
		if err != nil {
			return result(log, "get_attachment")("", err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{r}}, nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "reply_to_message",
		Description: "Draft a reply in the message's thread, from the account that received it, with Mail's own quote " +
			"of the original. A signature is added below the text, so do not write a sign-off or signature. " +
			"The draft is saved to Drafts for the user to edit and send; the result says whether it is also open in Mail. Never sends.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ReplyIn) (*mcp.CallToolResult, any, error) {
		return result(log, "reply_to_message")(m.Reply(ctx, in))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "compose_message",
		Description: "Draft a new message. A signature is added below the text, so do not write a sign-off " +
			"or signature. The draft is saved to Drafts for the user to edit and send; the result says whether it is also open in Mail. Never sends.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ComposeIn) (*mcp.CallToolResult, any, error) {
		return result(log, "compose_message")(m.Compose(ctx, in))
	})
	return s
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "mailgate:", err)
			os.Exit(1)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		idx := &Index{Path: home + "/Library/Application Support/mailgate/bodies.db", Root: home + "/Library/Mail", Log: log}
		go idx.Run(ctx, 5*time.Minute)
		srv := newServer(NewMail(idx.Root, idx.Path, home+"/Library/Application Support/mailgate/config.json", log), log)
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
			&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: log})
		// The SDK rejects non-localhost Host headers (DNS rebinding); this blocks browser cross-origin requests.
		hs := &http.Server{Addr: addr, Handler: http.NewCrossOriginProtection().Handler(h)}
		go func() {
			<-ctx.Done()
			hs.Shutdown(context.Background())
		}()
		log.Info("listening", "addr", addr, "version", version)
		if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve failed", "err", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
}
