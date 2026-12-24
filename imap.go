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
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-imap/responses"
)

const (
	maxMessage  = 60 << 20         // largest message fetched whole
	dateWindow  = 2000             // hits of a mailbox put in order by date; older ones are in the server's order
	scanNewest  = 500              // messages of a mailbox compared here when the server finds nothing
	keepConn    = time.Minute      // an older idle connection may be dead, a new one is opened
	loginPause  = time.Minute      // after a refused login, so that retries do not lock the account
	imapTimeout = 60 * time.Second // for one command
	moveTimeout = 10 * time.Minute // for one that moves a whole message
)

func init() { imap.CharsetReader = wordDecoder.CharsetReader }

// Tests replace these.
var (
	dialTimeout = 30 * time.Second
	connect     = func(d client.Dialer, addr string) (*client.Client, error) {
		return client.DialWithDialerTLS(d, addr, nil)
	}
)

// limitedDialer closes the connection unless stopped in time: the library's own limit does not
// cover the command it sends to a server whose greeting lists no capabilities.
type limitedDialer struct{ timer *time.Timer }

func (d *limitedDialer) Dial(network, addr string) (net.Conn, error) {
	c, err := net.DialTimeout(network, addr, dialTimeout)
	if err == nil {
		d.timer = time.AfterFunc(dialTimeout, func() { c.Close() })
	}
	return c, err
}

type loginError struct{ err error }

func (e loginError) Error() string {
	return "login refused: " + e.err.Error() + " (check that the provider allows IMAP for the account; many need an app password)"
}

func dialIMAP(ia *imapAccount) (*client.Client, error) {
	addr := ia.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "993")
	}
	d := &limitedDialer{}
	c, err := connect(d, addr)
	if d.timer != nil {
		d.timer.Stop()
	}
	if err != nil {
		return nil, err
	}
	c.Timeout = imapTimeout
	c.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // errors are returned as well
	if _, err = wait(c, func() (any, error) { return nil, c.Login(ia.User, ia.pass) }); err != nil {
		if !closed(c) {
			err = loginError{err}
		}
		c.Terminate()
		return nil, err
	}
	return c, nil
}

func closed(c *client.Client) bool {
	select {
	case <-c.LoggedOut():
		return true
	default:
		return c.State() == imap.LogoutState
	}
}

// wait runs a command that may send a literal. The library waits for the server's go-ahead before
// it sends one and does not notice when the connection ends meanwhile.
func wait[T any](c *client.Client, f func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := f()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-c.LoggedOut():
	}
	select { // the answer may have come right before the end
	case r := <-done:
		return r.v, r.err
	case <-time.After(time.Second):
		return *new(T), errors.New("the connection to the server was lost")
	}
}

func listIMAP(c *client.Client) ([]*imap.MailboxInfo, error) {
	var out []*imap.MailboxInfo
	// The library's List gives up on the first name it cannot decode, this skips it.
	status, err := c.Execute(&commands.List{Mailbox: "*"}, responses.HandlerFunc(func(resp imap.Resp) error {
		name, fields, ok := imap.ParseNamedResp(resp)
		if !ok || name != "LIST" {
			return responses.ErrUnhandled
		}
		b := &imap.MailboxInfo{}
		if b.Parse(fields) == nil && !slices.Contains(b.Attributes, imap.NoSelectAttr) && !slices.Contains(b.Attributes, "\\NonExistent") {
			out = append(out, b)
		}
		return nil
	}))
	if err == nil {
		err = status.Err()
	}
	slices.SortFunc(out, func(a, b *imap.MailboxInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out, err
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
	c.Timeout = moveTimeout
	defer func() { c.Timeout = imapTimeout }()
	_, err := wait(c, func() (any, error) {
		return nil, c.Append(drafts, []string{imap.DraftFlag, imap.SeenFlag}, time.Now(), bytes.NewReader(msg))
	})
	if err != nil {
		return fmt.Errorf("the server did not store it, check that the mailbox %q exists: %w", drafts, err)
	}
	return nil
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
		self, _ := os.Executable()
		err = fmt.Errorf("no mail account is set up, the user has to run in Terminal: %q setup", self)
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
	if ses.c != nil && (closed(ses.c) || time.Since(ses.used) > keepConn) {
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
	if err != nil && closed(c) {
		err = fmt.Errorf("the connection was lost or the server did not answer in time: %w", err)
	}
	if !stop() || err != nil || closed(c) {
		c.Terminate()
		ses.c = nil
	}
	ses.used = time.Now().Round(0) // the wall clock, the other one stops while the Mac sleeps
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
					} else if closed(c) {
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
// The server compares days in a time zone of its own, so a day is added on both sides.
func (in FindIn) criteria(text bool) *imap.SearchCriteria {
	since, before, _ := in.days()
	c := imap.NewSearchCriteria()
	if !since.IsZero() {
		c.Since = since.AddDate(0, 0, -1)
	}
	if !before.IsZero() {
		c.Before = before.AddDate(0, 0, 1)
	}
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
	return c
}

func people(as ...*imap.Address) string {
	var out []string
	for _, a := range as {
		out = append(out, person(a.PersonalName, a.Address()))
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
	if _, _, err := in.days(); err != nil {
		return "", err
	}
	limit, offset := in.page()
	var mu sync.Mutex
	var rows []row
	var notes []string
	opened := false
	collect := func(crit *imap.SearchCriteria, n int, keep func(*imap.Envelope) bool) []string {
		return s.each(cfg.IMAP, func(name string, ia imapAccount) error {
			return s.do(ctx, name, ia, func(_ *session, c *client.Client) error {
				boxes, err := s.searched(c, in.Mailbox)
				if err != nil {
					return err
				}
				mu.Lock()
				opened = opened || len(boxes) > 0
				mu.Unlock()
				found, skipped, err := s.search(c, name, boxes, search{crit, in, n, keep})
				mu.Lock()
				rows = append(rows, found...)
				notes = append(notes, skipped...)
				mu.Unlock()
				return err
			})
		})
	}
	failed := collect(in.criteria(true), offset+limit+1, nil)
	if !opened {
		if len(failed) < len(cfg.IMAP) {
			failed = append(failed, fmt.Sprintf("no mailbox contains %q in its name, see list_mailboxes", in.Mailbox))
		}
		return "", errors.New(strings.Join(failed, "\n"))
	}
	last := failed
	if len(rows) == 0 && in.Query+in.From+in.To+in.Subject != "" {
		last = collect(in.criteria(false), scanNewest, in.matches)
		for _, f := range last {
			if !slices.Contains(failed, f) {
				failed = append(failed, f)
			}
		}
		notes = append(notes, fmt.Sprintf("The servers' search gave nothing, so the subjects and people of the newest %d messages in each mailbox "+
			"were compared without diacritics. Bodies were not: try the words with their exact diacritics.", scanNewest))
	}
	if len(rows) == 0 && len(last) == len(cfg.IMAP) {
		return "", errors.New(strings.Join(failed, "\n"))
	}
	newest(rows)
	slices.Sort(notes)
	notes = slices.Compact(notes)
	rows = rows[min(offset, len(rows)):]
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

// search is what to look for in a mailbox: up to n newest messages, and only those keep accepts.
type search struct {
	crit *imap.SearchCriteria
	in   FindIn // for its days
	n    int
	keep func(*imap.Envelope) bool
}

// search returns the newest matching messages of each mailbox, with an error also those it found,
// and a line for each mailbox that cannot be opened.
func (s *IMAP) search(c *client.Client, acct string, boxes []string, q search) (out []row, skipped []string, err error) {
	since, before, _ := q.in.days()
	for _, box := range boxes {
		st, err := c.Select(box, true)
		if err != nil {
			if closed(c) {
				return out, skipped, err
			}
			skipped = append(skipped, fmt.Sprintf("Mailbox %s of account %s cannot be opened: %s", box, acct, oneLine(err.Error())))
			continue
		}
		if st.Messages == 0 {
			continue
		}
		uids, err := wait(c, func() ([]uint32, error) { return c.UidSearch(q.crit) })
		if err != nil {
			return out, skipped, fmt.Errorf("search in %s: %w", box, err)
		}
		slices.Sort(uids)
		uids = uids[max(0, len(uids)-max(dateWindow, q.n)):]
		// The numbers grow in the order messages were added to the mailbox, which after an import or
		// a move is not the order of their dates.
		dates := map[uint32]time.Time{}
		err = fetchIMAP(c, uids, []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate}, func(m *imap.Message) error {
			if d := m.InternalDate; !d.Before(since) && (before.IsZero() || d.Before(before)) {
				dates[m.Uid] = d
			}
			return nil
		})
		if err != nil {
			return out, skipped, err
		}
		uids = slices.SortedFunc(maps.Keys(dates), func(a, b uint32) int { return cmp.Or(dates[b].Compare(dates[a]), cmp.Compare(b, a)) })
		err = fetchIMAP(c, uids[:min(len(uids), q.n)], []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchFlags}, func(m *imap.Message) error {
			if m.Envelope != nil && (q.keep == nil || q.keep(m.Envelope)) {
				out = append(out, row{messageKey(acct, st.UidValidity, m.Uid, box), dates[m.Uid], people(m.Envelope.From...),
					m.Envelope.Subject, acct, box, slices.Contains(m.Flags, imap.SeenFlag)})
			}
			return nil
		})
		if err != nil {
			return out, skipped, err
		}
	}
	if len(boxes) > 0 && len(skipped) == len(boxes) {
		return nil, nil, errors.New(strings.Join(skipped, "; "))
	}
	return out, skipped, nil
}

func fetchIMAP(c *client.Client, uids []uint32, items []imap.FetchItem, f func(*imap.Message) error) error {
	for part := range slices.Chunk(uids, 500) { // servers limit the length of a command
		set := new(imap.SeqSet)
		set.AddNum(part...)
		ch := make(chan *imap.Message, 20)
		done := make(chan error, 1)
		go func() { done <- c.UidFetch(set, items, ch) }()
		var ferr error
		for m := range ch {
			if ferr == nil {
				ferr = f(m)
			}
		}
		if err := cmp.Or(<-done, ferr); err != nil {
			return err
		}
	}
	return nil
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
	uid := []uint32{k.uid}
	size := uint32(0)
	err = fetchIMAP(c, uid, []imap.FetchItem{imap.FetchUid, imap.FetchRFC822Size}, func(m *imap.Message) error {
		size = m.Size
		return nil
	})
	if err != nil {
		return nil, err
	}
	if size > maxMessage {
		return nil, fmt.Errorf("the message has %d MB, more than mailgate reads", size>>20)
	}
	c.Timeout = moveTimeout
	defer func() { c.Timeout = imapTimeout }()
	var raw []byte
	section := &imap.BodySectionName{Peek: true}
	err = fetchIMAP(c, uid, []imap.FetchItem{imap.FetchUid, section.FetchItem()}, func(m *imap.Message) (err error) {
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
	raw, k, err := s.raw(ctx, in.ID)
	if err != nil {
		return "", err
	}
	v := messageView{Raw: raw, Offset: in.Offset, AuthServer: k.ia.authServer()}
	if in.Offset == 0 {
		err := s.do(ctx, k.acct, k.ia, func(_ *session, c *client.Client) (err error) {
			v.Thread, err = s.thread(c, k, raw)
			return err
		})
		if err != nil {
			s.Log.Warn("cannot list the conversation", "id", in.ID, "err", err)
		}
	}
	v.Attachments, _ = attachmentsOf(raw) // fails only as render does
	out, err := v.render()
	if err != nil {
		s.Log.Warn("returning the message source", "id", in.ID, "reason", err)
		return "The message is malformed, this is its source.\n" + fencePage("", sanitize(string(raw)), in.Offset), nil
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
	rows, _, err := s.search(c, k.acct, in, search{crit: crit, n: maxThread})
	newest(rows)
	return rows[:min(len(rows), maxThread)], err
}

func (s *IMAP) Attachment(ctx context.Context, in AttachmentIn) (attachment, error) {
	raw, _, err := s.raw(ctx, in.ID)
	if err != nil {
		return attachment{}, err
	}
	as, err := attachmentsOf(raw)
	if err != nil {
		return attachment{}, err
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
	return s.store(ctx, k.acct, k.ia, k.cfg, in.draft(orig, k.ia.identity(k.acct)))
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
			return s.store(ctx, name, ia, cfg, in.draft(from))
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
