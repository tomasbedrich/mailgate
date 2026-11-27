package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite"
)

const listAccountsScript = `
on run argv
  set out to {}
  tell application "Mail"
    repeat with a in accounts
      set end of out to (id of a) & tab & (name of a)
    end repeat
  end tell
  set AppleScript's text item delimiters to linefeed
  return out as text
end run
`

const findMessageHandler = `
on findMessage(acctName, boxPath, msgId)
  tell application "Mail"
    if acctName is "" then
      set mb to mailbox boxPath
    else
      try
        set mb to mailbox boxPath of account acctName
      on error
        set mb to account acctName
        set AppleScript's text item delimiters to "/"
        repeat with c in text items of boxPath
          set mb to mailbox (c as text) of mb
        end repeat
      end try
    end if
    return first message of mb whose id is (msgId as integer)
  end tell
end findMessage
`

const getMessageScript = `
on run argv
  set {_x, acctName, boxPath, msgId} to argv
  set m to my findMessage(acctName, boxPath, msgId)
  tell application "Mail"
    set AppleScript's text item delimiters to ", "
    set tos to (address of every to recipient of m) as text
    set ccs to (address of every cc recipient of m) as text
    return "From: " & (sender of m) & linefeed & "To: " & tos & linefeed & "Cc: " & ccs & linefeed & "Date: " & ((date received of m) as text) & linefeed & "Subject: " & (subject of m) & linefeed & linefeed & (content of m)
  end tell
end run
` + findMessageHandler

// Mail has no scripting API for rich text, so the HTML goes through the clipboard and is pasted at
// the cursor, which Mail puts above its own quote of the original. A plain-text reply is switched to
// rich text first when the HTML has formatting, via the Shift-Cmd-T toggle when it reads "Make Rich Text".
const replyScript = `
use AppleScript version "2.4"
use scripting additions
use framework "AppKit"

on run argv
  set {_x, acctName, boxPath, msgId, htmlText, replyAll, richTitles, plainText} to argv
  set m to my findMessage(acctName, boxPath, msgId)
  tell application "Mail"
    activate
    -- Without a font the pasted HTML renders in the HTML default, unlike text typed in Mail.
    set htmlText to "<div style=\"font-family: '" & message font & "'; font-size: " & (message font size as integer) & "px\">" & htmlText & "</div>"
    set r to reply m opening window yes reply to all (replyAll is "true")
    set subj to subject of r
    repeat 20 times
      if name of front window is subj then exit repeat
      delay 0.5
    end repeat
    if name of front window is not subj then error "Reply window did not come to front, nothing was pasted."
    -- The text already signs off with the account signature's first line: drop Mail's copy.
    set sigState to ""
    try
      set sig to message signature of r
      if sig is not missing value then
        set sigFirst to first paragraph of (content of sig as text)
        if sigFirst is not "" and plainText contains sigFirst then
          set message signature of r to missing value
          set sigState to "; Mail signature removed, the text already contains it"
        end if
      end if
    end try
  end tell
  delay 0.5
  set richState to ""
  if richTitles is not "" then
    set richTitles to paragraphs of richTitles
    set richState to "; rich text: Shift-Cmd-T menu item not found"
    tell application "System Events" to tell process "Mail"
      repeat with mbi in menu bar items of menu bar 1
        try
          set chars to value of attribute "AXMenuItemCmdChar" of menu items of menu 1 of mbi
          set mods to value of attribute "AXMenuItemCmdModifiers" of menu items of menu 1 of mbi
        on error
          set chars to {}
        end try
        repeat with i from 1 to count of chars
          if item i of chars is "T" and item i of mods is 1 then
            -- Mail updates the item's title (make rich / make plain) only when the menu opens.
            click mbi
            delay 0.3
            set t to name of menu item i of menu 1 of mbi
            if t is in richTitles then
              click menu item i of menu 1 of mbi
              set richState to "; switched to rich text"
            else
              key code 53
              set richState to "; already rich text (" & t & ")"
            end if
            exit repeat
          end if
        end repeat
        if richState does not contain "not found" then exit repeat
      end repeat
    end tell
    delay 0.5
  end if
  set pb to current application's NSPasteboard's generalPasteboard()
  pb's clearContents()
  pb's setString:htmlText forType:"public.html"
  tell application "System Events"
    if not (frontmost of process "Mail") then error "Mail is not frontmost, nothing was pasted."
    keystroke "v" using command down
    delay 0.5
    keystroke "s" using command down
  end tell
  return "Draft saved in the thread and left open in Mail: " & subj & richState & sigState
end run
` + findMessageHandler

// Gmail keeps each message once in All Mail; INBOX, Sent and other folders are labels.
const searchSQL = `SELECT m.ROWID, m.date_received, a.comment, a.address, s.subject, mb.url, m.read,
(SELECT group_concat(lb.url, char(10)) FROM labels l JOIN mailboxes lb ON lb.ROWID = l.mailbox_id WHERE l.message_id = m.ROWID)
FROM messages m JOIN subjects s ON s.ROWID = m.subject JOIN addresses a ON a.ROWID = m.sender
JOIN mailboxes mb ON mb.ROWID = m.mailbox WHERE m.deleted = 0`

const wordSQL = `(fold(s.subject) LIKE ? ESCAPE '\' OR fold(a.address) LIKE ? ESCAPE '\' OR fold(a.comment) LIKE ? ESCAPE '\'
OR EXISTS (SELECT 1 FROM recipients r JOIN addresses ra ON ra.ROWID = r.address
WHERE r.message = m.ROWID AND (fold(ra.address) LIKE ? ESCAPE '\' OR fold(ra.comment) LIKE ? ESCAPE '\')))`

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("fold", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, _ := a[0].(string)
		return fold(s), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("box_host", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, _ := a[0].(string)
		h, _ := splitURL(s)
		return h, nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("box_path", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, _ := a[0].(string)
		_, p := splitURL(s)
		return p, nil
	})
}

// fold lowercases and strips diacritics, so "Plzeň" and "plzen" compare equal.
func fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func likePattern(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

// splitURL turns a mailbox URL like imap://<account-uuid>/%5BGmail%5D/All%20Mail into its account id and path.
func splitURL(raw string) (host, path string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", raw
	}
	return u.Host, strings.TrimPrefix(u.Path, "/")
}

type Mail struct {
	Root  string // ~/Library/Mail
	Index string // body index database, see Index
	OSA   func(ctx context.Context, script string, args ...string) (string, error)
	Log   *slog.Logger

	mu       sync.Mutex
	accounts map[string]string // account UUID -> name
}

func NewMail(root, index string, log *slog.Logger) *Mail {
	return &Mail{Root: root, Index: index, OSA: osa, Log: log}
}

func osa(ctx context.Context, script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// The leading "x" argument stops osascript option parsing, so text starting with "-" stays an argument.
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", append([]string{"-e", script, "x"}, args...)...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("osascript: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// ponytail: cached for the life of the process; restart the agent after adding or renaming an account.
func (m *Mail) accountNames(ctx context.Context) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts == nil {
		out, err := m.OSA(ctx, listAccountsScript)
		if err != nil {
			return nil, err
		}
		acc := map[string]string{}
		for _, line := range strings.Split(out, "\n") {
			if id, name, ok := strings.Cut(line, "\t"); ok {
				acc[id] = name
			}
		}
		m.accounts = acc
	}
	return m.accounts, nil
}

// db opens Mail's database read-only; with withIndex the body index is attached as idx if it exists.
func (m *Mail) db(ctx context.Context, withIndex bool) (*sql.DB, bool, error) {
	paths, _ := filepath.Glob(m.Root + "/V*/MailData/Envelope Index")
	if len(paths) == 0 {
		return nil, false, errors.New("Mail database not readable - grant Full Disk Access to /usr/local/bin/mailgate and restart it")
	}
	sort.Slice(paths, func(i, j int) bool { return modTime(paths[i]).After(modTime(paths[j])) })
	db, err := sql.Open("sqlite", sqliteURI(paths[0], "mode=ro&_pragma=busy_timeout(5000)"))
	if err != nil {
		return nil, false, err
	}
	db.SetMaxOpenConns(1) // ATTACH is per connection
	if !withIndex || modTime(m.Index).IsZero() {
		return db, false, nil
	}
	if _, err := db.ExecContext(ctx, "ATTACH DATABASE ? AS idx", sqliteURI(m.Index, "mode=ro")); err != nil {
		db.Close()
		return nil, false, err
	}
	return db, true, nil
}

func modTime(p string) time.Time {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func (m *Mail) ListMailboxes(ctx context.Context) (string, error) {
	accts, err := m.accountNames(ctx)
	if err != nil {
		return "", err
	}
	db, _, err := m.db(ctx, false)
	if err != nil {
		return "", err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "SELECT url FROM mailboxes ORDER BY url")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return "", err
		}
		h, p := splitURL(u)
		out = append(out, accts[h]+"\t"+p)
	}
	return strings.Join(out, "\n"), rows.Err()
}

type FindIn struct {
	Query      string `json:"query,omitempty" jsonschema:"words to search for, all must match (subject, sender, recipients or body); case and diacritics are ignored; empty = all messages"`
	Account    string `json:"account,omitempty" jsonschema:"account name from list_mailboxes; empty = all accounts"`
	Mailbox    string `json:"mailbox,omitempty" jsonschema:"text the mailbox path or Gmail label must contain, e.g. INBOX or Odeslan; empty = all mailboxes"`
	UnreadOnly bool   `json:"unread_only,omitempty" jsonschema:"only unread messages"`
	Limit      int    `json:"limit,omitempty" jsonschema:"maximum number of messages (default 20, max 200)"`
}

func (m *Mail) Find(ctx context.Context, in FindIn) (string, error) {
	accts, err := m.accountNames(ctx)
	if err != nil {
		return "", err
	}
	q, args := []string{searchSQL}, []any{}
	if in.Account != "" {
		var ids []string
		for id, name := range accts {
			if fold(name) == fold(in.Account) {
				ids = append(ids, "?")
				args = append(args, id)
			}
		}
		if len(ids) == 0 {
			return "", fmt.Errorf("unknown account %q, see list_mailboxes", in.Account)
		}
		q = append(q, "AND box_host(mb.url) IN ("+strings.Join(ids, ",")+")")
	}
	if in.Mailbox != "" {
		q = append(q, `AND (fold(box_path(mb.url)) LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM labels l
JOIN mailboxes lb ON lb.ROWID = l.mailbox_id WHERE l.message_id = m.ROWID AND fold(box_path(lb.url)) LIKE ? ESCAPE '\'))`)
		args = append(args, likePattern(fold(in.Mailbox)), likePattern(fold(in.Mailbox)))
	}
	if in.UnreadOnly {
		q = append(q, "AND m.read = 0")
	}
	db, hasIndex, err := m.db(ctx, true)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if words := strings.Fields(fold(in.Query)); len(words) > 0 {
		var all []string
		for _, w := range words {
			all = append(all, wordSQL)
			for range 5 {
				args = append(args, likePattern(w))
			}
		}
		match := "(" + strings.Join(all, " AND ") + ")"
		if fq := ftsQuery(words); hasIndex && fq != "" {
			match += " OR m.ROWID IN (SELECT rowid FROM idx.bodies WHERE bodies MATCH ?)"
			args = append(args, fq)
		}
		q = append(q, "AND ("+match+")")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	q = append(q, "ORDER BY m.date_received DESC LIMIT ?")
	args = append(args, min(limit, 200))

	rows, err := db.QueryContext(ctx, strings.Join(q, "\n"), args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	clean := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ")
	var out []string
	for rows.Next() {
		var id, date, read int64
		var name, addr, subject, labels sql.NullString
		var box string
		if err := rows.Scan(&id, &date, &name, &addr, &subject, &box, &read, &labels); err != nil {
			return "", err
		}
		from := addr.String
		if name.String != "" {
			from = name.String + " <" + addr.String + ">"
		}
		h, p := splitURL(box)
		if labels.String != "" {
			var ls []string
			for _, u := range strings.Split(labels.String, "\n") {
				_, lp := splitURL(u)
				ls = append(ls, lp)
			}
			p = strings.Join(ls, ", ")
		}
		state := "unread"
		if read != 0 {
			state = "read"
		}
		out = append(out, strings.Join([]string{
			strconv.FormatInt(id, 10), time.Unix(date, 0).Format("2006-01-02 15:04"),
			clean.Replace(from), clean.Replace(subject.String), accts[h], p, state,
		}, "\t"))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "No messages found.", nil
	}
	return strings.Join(out, "\n"), nil
}

// locate returns the account name and mailbox path AppleScript needs to address a message.
func (m *Mail) locate(ctx context.Context, id int64) (string, string, error) {
	accts, err := m.accountNames(ctx)
	if err != nil {
		return "", "", err
	}
	db, _, err := m.db(ctx, false)
	if err != nil {
		return "", "", err
	}
	defer db.Close()
	var box string
	err = db.QueryRowContext(ctx, "SELECT mb.url FROM messages m JOIN mailboxes mb ON mb.ROWID = m.mailbox WHERE m.ROWID = ?", id).Scan(&box)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("no message with id %d", id)
	}
	if err != nil {
		return "", "", err
	}
	h, p := splitURL(box)
	return accts[h], p, nil
}

func (m *Mail) Get(ctx context.Context, id int64) (string, error) {
	acct, box, err := m.locate(ctx, id)
	if err != nil {
		return "", err
	}
	out, err := m.OSA(ctx, getMessageScript, acct, box, strconv.FormatInt(id, 10))
	if len(out) > 200000 {
		out = out[:200000] + "\n[truncated]"
	}
	return out, err
}

var reFormatting = regexp.MustCompile(`(?i)<(b|strong|i|em|u|s|ul|ol|li|a|h[1-6]|blockquote|table|font|span\s[^>]*style)\b`)

func (m *Mail) Reply(ctx context.Context, id int64, body string, replyAll bool) (string, error) {
	acct, box, err := m.locate(ctx, id)
	if err != nil {
		return "", err
	}
	rich := reFormatting.MatchString(body)
	titles := ""
	if rich {
		titles = strings.Join(richTextTitles(), "\n")
	}
	m.Log.Info("draft reply", "id", id, "reply_all", replyAll, "rich", rich)
	plain := html.UnescapeString(reTag.ReplaceAllString(body, " "))
	return m.OSA(ctx, replyScript, acct, box, strconv.FormatInt(id, 10), body, strconv.FormatBool(replyAll), titles, plain)
}

// richTextTitles returns the "Make Rich Text" menu title in every language Mail is localized to.
var richTextTitles = sync.OnceValue(func() []string {
	titles := []string{"Make Rich Text"}
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-",
		"/System/Applications/Mail.app/Contents/Resources/Compose.loctable").Output()
	var table map[string]map[string]any
	if err != nil || json.Unmarshal(out, &table) != nil {
		return titles
	}
	for _, strs := range table {
		if t, ok := strs["MakeTextRich"].(string); ok && !slices.Contains(titles, t) {
			titles = append(titles, t)
		}
	}
	return titles
})
