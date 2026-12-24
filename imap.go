package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxMessage  = 60 << 20         // largest message fetched whole
	scanNewest  = 500              // messages of a mailbox compared here when the server finds nothing
	keepConn    = time.Minute      // an older idle connection may be dead, a new one is opened
	loginPause  = time.Minute      // after a refused login, so that retries do not lock the account
	imapTimeout = 60 * time.Second // for one command
)

func init() { imap.CharsetReader = wordDecoder.CharsetReader }

// connect opens the connection to an IMAP server; tests replace it.
var connect = func(addr string) (*client.Client, error) {
	return client.DialWithDialerTLS(&net.Dialer{Timeout: 30 * time.Second}, addr, nil)
}

type loginError struct{ err error }

func (e loginError) Error() string {
	return "login refused: " + e.err.Error() + " (most providers need an app password, not the account password)"
}

func dialIMAP(ia *imapAccount) (*client.Client, error) {
	addr := ia.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "993")
	}
	c, err := connect(addr)
	if err != nil {
		return nil, err
	}
	c.Timeout = imapTimeout
	c.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // errors are returned as well
	if err := c.Login(ia.User, ia.pass); err != nil {
		c.Terminate()
		return nil, loginError{err}
	}
	return c, nil
}

func listIMAP(c *client.Client) ([]*imap.MailboxInfo, error) {
	ch := make(chan *imap.MailboxInfo, 20)
	done := make(chan error, 1)
	go func() { done <- c.List("", "*", ch) }()
	var out []*imap.MailboxInfo
	for b := range ch {
		if !slices.Contains(b.Attributes, imap.NoSelectAttr) && !slices.Contains(b.Attributes, "\\NonExistent") {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b *imap.MailboxInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out, <-done
}

// special returns the mailbox with a special-use attribute, or else one with a usual name: iCloud
// and Seznam do not report the attribute.
func special(boxes []*imap.MailboxInfo, attribute string, names ...string) string {
	for _, b := range boxes {
		if slices.Contains(b.Attributes, attribute) {
			return b.Name
		}
	}
	for _, name := range names {
		for _, b := range boxes {
			if strings.EqualFold(b.Name, name) || (b.Delimiter != "" && strings.EqualFold(b.Name, "INBOX"+b.Delimiter+name)) {
				return b.Name
			}
		}
	}
	return ""
}

func draftsOf(boxes []*imap.MailboxInfo) string {
	return special(boxes, imap.DraftsAttr, "Drafts", "Koncepty", "Rozepsané")
}

func saveDraft(c *client.Client, ia *imapAccount, msg []byte) error {
	drafts := ia.Drafts
	if drafts == "" {
		boxes, err := listIMAP(c)
		if err != nil {
			return err
		}
		if drafts = draftsOf(boxes); drafts == "" {
			return errors.New(`Drafts mailbox not found, set "drafts" of the account in the config`)
		}
	}
	return c.Append(drafts, []string{imap.DraftFlag, imap.SeenFlag}, time.Now(), bytes.NewReader(msg))
}

// IMAP reads mail directly from the servers of the accounts in the config, without Apple Mail.
type IMAP struct {
	Config   string
	Password func(account string) (string, error)
	Log      *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
}

// session is the connection of one account; calls to it wait for each other.
type session struct {
	mu        sync.Mutex
	c         *client.Client
	used      time.Time
	refused   error
	refusedAt time.Time
	lastID    string // the last message fetched, usually read again for its attachment or a reply
	lastRaw   []byte
}

func NewIMAP(config string, log *slog.Logger) *IMAP {
	return &IMAP{Config: config, Password: keychainPassword, Log: log}
}

func (s *IMAP) accounts() (config, error) {
	cfg, err := loadConfig(s.Config)
	if err == nil && len(cfg.IMAP) == 0 {
		err = errors.New("no mail account is set up, run: mailgate setup")
	}
	return cfg, err
}

// do runs f on the account's connection.
func (s *IMAP) do(ctx context.Context, name string, ia imapAccount, f func(*session, *client.Client) error) error {
	s.mu.Lock()
	if s.sessions == nil {
		s.sessions = map[string]*session{}
	}
	key := name + "\n" + ia.Host + "\n" + ia.User
	ses := s.sessions[key]
	if ses == nil {
		ses = &session{}
		s.sessions[key] = ses
	}
	s.mu.Unlock()

	ses.mu.Lock()
	defer ses.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if ses.c != nil && time.Since(ses.used) > keepConn {
		ses.c.Terminate()
		ses.c = nil
	}
	if ses.c == nil {
		if ses.refused != nil && time.Since(ses.refusedAt) < loginPause {
			return fmt.Errorf("%w; not tried again for a minute", ses.refused)
		}
		var err error
		if ia.pass, err = s.Password(name); err != nil {
			return err
		}
		c, err := dialIMAP(&ia)
		ses.refused = nil
		if errors.As(err, &loginError{}) {
			ses.refused, ses.refusedAt = err, time.Now()
		}
		if err != nil {
			return err
		}
		ses.c = c
	}
	c := ses.c
	stop := context.AfterFunc(ctx, func() { c.Terminate() })
	err := f(ses, c)
	if !stop() || err != nil || c.State() == imap.LogoutState {
		c.Terminate()
		ses.c = nil
	}
	ses.used = time.Now()
	return cmp.Or(ctx.Err(), err)
}

// each runs f for every account at once and returns what failed, one line per account.
func (s *IMAP) each(accts map[string]imapAccount, f func(name string, ia imapAccount) error) []string {
	names := slices.Sorted(maps.Keys(accts))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() { errs[i] = f(name, accts[name]) })
	}
	wg.Wait()
	var out []string
	for i, err := range errs {
		if err != nil {
			s.Log.Error("account failed", "account", names[i], "err", err)
			out = append(out, fmt.Sprintf("Account %s failed: %s", names[i], oneLine(err.Error())))
		}
	}
	return out
}

func (s *IMAP) ListMailboxes(ctx context.Context) (string, error) {
	cfg, err := s.accounts()
	if err != nil {
		return "", err
	}
	var mu sync.Mutex
	var out []string
	failed := s.each(cfg.IMAP, func(name string, ia imapAccount) error {
		return s.do(ctx, name, ia, func(_ *session, c *client.Client) error {
			boxes, err := listIMAP(c)
			if err != nil {
				return err
			}
			for i, b := range boxes {
				counts := "?\t?"
				if i < 100 {
					if st, err := c.Status(b.Name, []imap.StatusItem{imap.StatusMessages, imap.StatusUnseen}); err == nil {
						counts = fmt.Sprintf("%d\t%d", st.Messages, st.Unseen)
					} else if c.State() == imap.LogoutState {
						return err
					}
				}
				mu.Lock()
				out = append(out, name+"\t"+b.Name+"\t"+counts)
				mu.Unlock()
			}
			return nil
		})
	})
	if len(out) == 0 && len(failed) > 0 {
		return "", errors.New(strings.Join(failed, "\n"))
	}
	slices.Sort(out)
	return strings.Join(append(out, failed...), "\n"), nil
}

// criteria turns the conditions into an IMAP search. The texts are left out when text is false.
func (in FindIn) criteria(text bool) (*imap.SearchCriteria, error) {
	since, before, err := in.days()
	c := imap.NewSearchCriteria()
	c.Since, c.Before = since, before
	if in.UnreadOnly {
		c.WithoutFlags = append(c.WithoutFlags, imap.SeenFlag)
	}
	if in.FlaggedOnly {
		c.WithFlags = append(c.WithFlags, imap.FlaggedFlag)
	}
	if text {
		c.Text = strings.Fields(in.Query)
		for k, v := range map[string]string{"From": in.From, "Subject": in.Subject} {
			if v != "" {
				c.Header.Add(k, v)
			}
		}
		if in.To != "" {
			to, cc := imap.NewSearchCriteria(), imap.NewSearchCriteria()
			to.Header.Add("To", in.To)
			cc.Header.Add("Cc", in.To)
			c.Or = append(c.Or, [2]*imap.SearchCriteria{to, cc})
		}
	}
	return c, err
}

func people(as ...*imap.Address) string {
	var out []string
	for _, a := range as {
		if a.PersonalName != "" {
			out = append(out, a.PersonalName+" <"+a.Address()+">")
		} else {
			out = append(out, a.Address())
		}
	}
	return strings.Join(out, ", ")
}

// matches compares the texts with the envelope, ignoring case and diacritics.
func (in FindIn) matches(e *imap.Envelope) bool {
	from, to, subject := fold(people(e.From...)), fold(people(slices.Concat(e.To, e.Cc)...)), fold(e.Subject)
	for _, w := range strings.Fields(fold(in.Query)) {
		if !strings.Contains(from+"\n"+to+"\n"+subject, w) {
			return false
		}
	}
	return strings.Contains(from, fold(in.From)) && strings.Contains(to, fold(in.To)) && strings.Contains(subject, fold(in.Subject))
}

func (s *IMAP) Find(ctx context.Context, in FindIn) (string, error) {
	cfg, err := s.accounts()
	if err != nil {
		return "", err
	}
	if in.Account != "" {
		maps.DeleteFunc(cfg.IMAP, func(name string, _ imapAccount) bool { return fold(name) != fold(in.Account) })
		if len(cfg.IMAP) == 0 {
			return "", fmt.Errorf("unknown account %q, see list_mailboxes", in.Account)
		}
	}
	crit, err := in.criteria(true)
	if err != nil {
		return "", err
	}
	limit, offset := in.page()
	want := offset + limit + 1
	var mu sync.Mutex
	var rows []row
	var notes []string
	failed := s.each(cfg.IMAP, func(name string, ia imapAccount) error {
		return s.do(ctx, name, ia, func(_ *session, c *client.Client) error {
			boxes, err := s.searched(c, in.Mailbox)
			if err != nil {
				return err
			}
			found, err := s.search(c, name, boxes, crit, want, nil)
			if err != nil {
				return err
			}
			note := ""
			if len(found) == 0 && in.Query+in.From+in.To+in.Subject != "" {
				rest, err := in.criteria(false)
				if err != nil {
					return err
				}
				if found, err = s.search(c, name, boxes, rest, scanNewest, in.matches); err != nil {
					return err
				}
				note = fmt.Sprintf("%s: the server found nothing. Subjects and people of the newest %d messages in each mailbox "+
					"were also compared without diacritics; bodies were not. Try the words with their exact diacritics.", name, scanNewest)
			}
			mu.Lock()
			defer mu.Unlock()
			rows = append(rows, found...)
			if note != "" {
				notes = append(notes, note)
			}
			return nil
		})
	})
	if len(failed) == len(cfg.IMAP) {
		return "", errors.New(strings.Join(failed, "\n"))
	}
	newest(rows)
	rows = rows[min(offset, len(rows)):]
	slices.Sort(notes)
	return strings.Join(slices.Concat([]string{listing(rows, limit, offset)}, notes, failed), "\n"), nil
}

// searched returns the mailboxes to search: those whose name contains filter; without a filter the
// one with all mail, as Gmail has, or else all.
func (s *IMAP) searched(c *client.Client, filter string) ([]string, error) {
	boxes, err := listIMAP(c)
	if err != nil {
		return nil, err
	}
	if all := special(boxes, imap.AllAttr); all != "" && filter == "" {
		return []string{all}, nil
	}
	var out []string
	for _, b := range boxes {
		if strings.Contains(fold(b.Name), fold(filter)) {
			out = append(out, b.Name)
		}
	}
	return out, nil
}

// search returns the newest matching messages of the mailboxes, up to n of each.
func (s *IMAP) search(c *client.Client, acct string, boxes []string, crit *imap.SearchCriteria, n int, keep func(*imap.Envelope) bool) ([]row, error) {
	var out []row
	for _, box := range boxes {
		st, err := c.Select(box, true)
		if err != nil {
			if c.State() == imap.LogoutState {
				return nil, err
			}
			s.Log.Warn("cannot open mailbox", "account", acct, "mailbox", box, "err", err)
			continue
		}
		if st.Messages == 0 {
			continue
		}
		uids, err := c.UidSearch(crit)
		if err != nil {
			return nil, fmt.Errorf("search in %s: %w", box, err)
		}
		if len(uids) == 0 {
			continue
		}
		slices.Sort(uids)
		set := new(imap.SeqSet)
		set.AddNum(uids[max(0, len(uids)-n):]...)
		err = fetchIMAP(c, set, []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchFlags, imap.FetchInternalDate}, func(m *imap.Message) error {
			if m.Envelope == nil || (keep != nil && !keep(m.Envelope)) {
				return nil
			}
			out = append(out, row{messageKey(acct, st.UidValidity, m.Uid, box), m.InternalDate, people(m.Envelope.From...),
				m.Envelope.Subject, acct, box, slices.Contains(m.Flags, imap.SeenFlag)})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func fetchIMAP(c *client.Client, set *imap.SeqSet, items []imap.FetchItem, f func(*imap.Message) error) error {
	ch := make(chan *imap.Message, 20)
	done := make(chan error, 1)
	go func() { done <- c.UidFetch(set, items, ch) }()
	var ferr error
	for m := range ch {
		if ferr == nil {
			ferr = f(m)
		}
	}
	return cmp.Or(<-done, ferr)
}

// messageKey is the message id the tools use. The mailbox is last, it may contain any character.
func messageKey(acct string, validity, uid uint32, box string) string {
	return fmt.Sprintf("%s:%d:%d:%s", acct, validity, uid, box)
}

type imapMessage struct {
	acct, box     string
	validity, uid uint32
	cfg           config
	ia            imapAccount
}

func (s *IMAP) parseKey(id string) (k imapMessage, err error) {
	if k.cfg, err = s.accounts(); err != nil {
		return k, err
	}
	bad := fmt.Errorf("%q is not a message id from find_messages", id)
	f := strings.SplitN(id, ":", 4)
	if len(f) != 4 {
		return k, bad
	}
	validity, err1 := strconv.ParseUint(f[1], 10, 32)
	uid, err2 := strconv.ParseUint(f[2], 10, 32)
	ia, ok := k.cfg.IMAP[f[0]]
	if err1 != nil || err2 != nil || !ok || uid == 0 {
		return k, bad
	}
	k.acct, k.validity, k.uid, k.box, k.ia = f[0], uint32(validity), uint32(uid), f[3], ia
	return k, nil
}

// fetch returns the whole message without marking it as read.
func (k imapMessage) fetch(ses *session, c *client.Client) ([]byte, error) {
	id := messageKey(k.acct, k.validity, k.uid, k.box)
	if ses.lastID == id {
		return ses.lastRaw, nil
	}
	st, err := c.Select(k.box, true)
	if err != nil {
		return nil, err
	}
	if st.UidValidity != k.validity {
		return nil, errors.New("the server renumbered the mailbox, search for the message again")
	}
	set := new(imap.SeqSet)
	set.AddNum(k.uid)
	size := uint32(0)
	err = fetchIMAP(c, set, []imap.FetchItem{imap.FetchUid, imap.FetchRFC822Size}, func(m *imap.Message) error {
		size = m.Size
		return nil
	})
	if err != nil {
		return nil, err
	}
	if size > maxMessage {
		return nil, fmt.Errorf("the message has %d MB, more than mailgate reads", size>>20)
	}
	var raw []byte
	section := &imap.BodySectionName{Peek: true}
	err = fetchIMAP(c, set, []imap.FetchItem{imap.FetchUid, section.FetchItem()}, func(m *imap.Message) (err error) {
		if r := m.GetBody(section); r != nil {
			raw, err = io.ReadAll(r)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("the message is not in the mailbox any more, search for it again")
	}
	ses.lastID, ses.lastRaw = id, raw
	return raw, nil
}

func (s *IMAP) Get(ctx context.Context, in GetIn) (string, error) {
	k, err := s.parseKey(in.ID)
	if err != nil {
		return "", err
	}
	v := messageView{Offset: in.Offset, AuthServer: k.ia.authServer()}
	err = s.do(ctx, k.acct, k.ia, func(ses *session, c *client.Client) (err error) {
		if v.Raw, err = k.fetch(ses, c); err != nil || in.Offset > 0 {
			return err
		}
		if v.Thread, err = s.thread(c, k, v.Raw); err != nil {
			s.Log.Warn("cannot list the conversation", "id", in.ID, "err", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	v.Attachments, _ = attachmentsOf(v.Raw) // fails only as render does
	out, err := v.render()
	if err != nil {
		s.Log.Warn("cannot parse the message, returning its source", "id", in.ID, "err", err)
		return "The message is malformed, this is its source.\n" + fencePage("", sanitize(string(v.Raw)), in.Offset), nil
	}
	return out, nil
}

// thread finds the messages of a conversation by its first message id, in the message's mailbox,
// the inbox and the sent mail.
func (s *IMAP) thread(c *client.Client, k imapMessage, raw []byte) ([]row, error) {
	msg, err := parseMessage(raw)
	if err != nil {
		return nil, err
	}
	refs := strings.Fields(msg.Header.Get("References") + " " + msg.Header.Get("In-Reply-To") + " " + msg.Header.Get("Message-ID"))
	if len(refs) == 0 {
		return nil, nil
	}
	boxes, err := listIMAP(c)
	if err != nil {
		return nil, err
	}
	in := []string{special(boxes, imap.AllAttr)}
	if in[0] == "" {
		in = []string{k.box, "INBOX", special(boxes, imap.SentAttr, "Sent", "Sent Messages", "Odeslané", "Odeslaná pošta")}
		slices.Sort(in)
		in = slices.DeleteFunc(slices.Compact(in), func(b string) bool { return b == "" })
	}
	crit, first, reply := imap.NewSearchCriteria(), imap.NewSearchCriteria(), imap.NewSearchCriteria()
	first.Header = textproto.MIMEHeader{"Message-Id": {refs[0]}}
	reply.Header = textproto.MIMEHeader{"References": {refs[0]}}
	crit.Or = [][2]*imap.SearchCriteria{{first, reply}}
	rows, err := s.search(c, k.acct, in, crit, maxThread, nil)
	newest(rows)
	return rows[:min(len(rows), maxThread)], err
}

func (s *IMAP) Attachment(ctx context.Context, in AttachmentIn) (*mcp.EmbeddedResource, error) {
	raw, _, err := s.raw(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	as, err := attachmentsOf(raw)
	if err != nil {
		return nil, err
	}
	return pickAttachment(as, in.ID, in.N)
}

func (s *IMAP) raw(ctx context.Context, id string) (raw []byte, k imapMessage, err error) {
	if k, err = s.parseKey(id); err != nil {
		return nil, k, err
	}
	err = s.do(ctx, k.acct, k.ia, func(ses *session, c *client.Client) (err error) {
		raw, err = k.fetch(ses, c)
		return err
	})
	return raw, k, err
}

// identity is the account as replyDraft needs it.
func (a imapAccount) identity(name string) mailAccount {
	addrs := a.Addresses
	if len(addrs) == 0 {
		addrs = []string{a.User}
	}
	return mailAccount{name, a.Name, addrs}
}

func (s *IMAP) Reply(ctx context.Context, in ReplyIn) (string, error) {
	if err := in.check(); err != nil {
		return "", err
	}
	raw, k, err := s.raw(ctx, in.ID)
	if err != nil {
		return "", err
	}
	orig, err := parseMessage(raw)
	if err != nil {
		return "", err
	}
	d := replyDraft(orig, k.ia.identity(k.acct), in.ReplyAll)
	d.Attribution, d.QuoteText, d.QuoteHTML = quoteOf(orig)
	d.HTML, d.Attachments = in.HTML, in.Attachments
	return s.store(ctx, k.acct, k.ia, k.cfg, d)
}

func (s *IMAP) Compose(ctx context.Context, in ComposeIn) (string, error) {
	if err := in.check(); err != nil {
		return "", err
	}
	cfg, err := s.accounts()
	if err != nil {
		return "", err
	}
	from := &mail.Address{}
	if in.From != "" {
		if from, err = mail.ParseAddress(in.From); err != nil {
			return "", fmt.Errorf("from: %w", err)
		}
	}
	var addrs []string
	for _, name := range slices.Sorted(maps.Keys(cfg.IMAP)) {
		ia := cfg.IMAP[name]
		id := ia.identity(name)
		if id.owns(from.Address) || (in.From == "" && len(cfg.IMAP) == 1) {
			from = &mail.Address{Name: cmp.Or(from.Name, ia.Name), Address: cmp.Or(from.Address, id.Addresses[0])}
			return s.store(ctx, name, ia, cfg, &draft{From: from, To: parseAddrs(in.To), Cc: parseAddrs(in.Cc), Bcc: parseAddrs(in.Bcc),
				Subject: in.Subject, HTML: in.HTML, Attachments: in.Attachments})
		}
		addrs = append(addrs, id.Addresses...)
	}
	return "", fmt.Errorf("from must be one of the user's addresses: %s", strings.Join(addrs, ", "))
}

func (s *IMAP) store(ctx context.Context, name string, ia imapAccount, cfg config, d *draft) (string, error) {
	d.Signature = cfg.Signature
	msg, err := d.build()
	if err != nil {
		return "", err
	}
	s.Log.Info("imap append", "account", name, "rich", d.Rich, "attachments", len(d.Attachments), "bytes", len(msg))
	err = s.do(ctx, name, ia, func(_ *session, c *client.Client) error { return saveDraft(c, &ia, msg) })
	if err != nil {
		return "", fmt.Errorf("draft not saved: %w", err)
	}
	return d.saved(name), nil
}
