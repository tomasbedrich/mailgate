package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"
)

type provider struct {
	host string
	hint string // how to get a password
	no   string // why the provider does not work
}

var (
	seznam = provider{host: "imap.seznam.cz", hint: "Seznam: allow IMAP in the settings of Email. With two-step verification you also need an app password\n" +
		"(Heslo pro aplikace) from the account settings."}
	google = provider{host: "imap.gmail.com", hint: "Google: create an app password at https://myaccount.google.com/apppasswords (needs 2-Step Verification)."}
	icloud = provider{host: "imap.mail.me.com", hint: "Apple: create an app-specific password at https://account.apple.com > Sign-In and Security."}
	azure  = provider{no: "Microsoft allows IMAP only with OAuth, which mailgate does not support"}
	other  = provider{hint: "If the provider has app passwords, create one for mailgate instead of using the main password."}
)

// providerOf finds the provider by the servers that receive the domain's mail, which also works
// for a company's own domain.
func providerOf(domain string, lookupMX func(string) ([]*net.MX, error)) provider {
	hosts := []string{domain}
	if mxs, err := lookupMX(domain); err == nil {
		for _, mx := range mxs {
			hosts = append(hosts, mx.Host)
		}
	}
	for _, h := range hosts {
		h = "." + strings.ToLower(strings.TrimSuffix(h, "."))
		for suffix, p := range map[string]provider{
			".seznam.cz": seznam, ".google.com": google, ".gmail.com": google, ".googlemail.com": google,
			".icloud.com": icloud, ".me.com": icloud, ".outlook.com": azure, ".hotmail.com": azure, ".live.com": azure,
		} {
			if strings.HasSuffix(h, suffix) {
				return p
			}
		}
	}
	p := other
	p.host = "imap." + domain
	return p
}

type wizard struct {
	in     *bufio.Reader
	out    io.Writer
	color  bool
	secret func() (string, error)
	check  func(*imapAccount) (drafts string, boxes []string, err error) // logs in and finds the Drafts mailbox
	store  func(acct, pass string) error
	stored func(acct string) (string, error) // the password saved for an account
	forget func(acct string) error
	mx     func(string) ([]*net.MX, error)
}

const (
	bold  = "1"
	faint = "2"
	red   = "31"
	green = "32"
)

// paint wraps s in a terminal color, when the output is a terminal.
func paint(on bool, code, s string) string {
	if !on {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (w *wizard) say(code, s string) { fmt.Fprintln(w.out, paint(w.color, code, s)) }

func (w *wizard) ask(question, def string) (string, error) {
	if def != "" {
		question += " [" + def + "]"
	}
	fmt.Fprint(w.out, paint(w.color, bold, question+": "))
	s, err := w.in.ReadString('\n')
	if err != nil {
		return "", errors.New("setup was not finished")
	}
	if s = strings.TrimSpace(s); s == "" {
		s = def
	}
	return s, nil
}

func (w *wizard) yes(question string) (bool, error) {
	answer, err := w.ask(question+" y/n", "n")
	answer = strings.ToLower(answer)
	return strings.HasPrefix(answer, "y") || strings.HasPrefix(answer, "a"), err // also "ano"
}

const intro = `mailgate lets Claude Desktop read your mail and save drafts. It never sends or deletes mail.

You need a password for each account, usually an app password; mailgate says where to get it.
Press Enter to accept the value in [brackets]. Ctrl-C quits, accounts added so far are kept.
`

// run sets up the first account when there is none, then offers changes until the user is done. It
// calls save after each change, so an interrupted setup leaves working accounts.
func (w *wizard) run(cfg *config, save func() error) error {
	if len(cfg.IMAP) == 0 {
		fmt.Fprint(w.out, intro+"\n")
		for len(cfg.IMAP) == 0 {
			if err := w.addAccount(cfg, false); err != nil {
				return err
			}
		}
		if err := save(); err != nil {
			return err
		}
		if err := w.signature(cfg); err != nil {
			return err
		}
		if err := save(); err != nil {
			return err
		}
	}
	for {
		names := slices.Sorted(maps.Keys(cfg.IMAP))
		fmt.Fprintln(w.out)
		w.summary(cfg, names)
		fmt.Fprintln(w.out)
		w.say(bold, "What do you want to do?")
		tw := tabwriter.NewWriter(w.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  a\tadd an account")
		switch len(names) {
		case 0:
		case 1:
			fmt.Fprintln(tw, "  1\tchange the account or its password")
		default:
			fmt.Fprintf(tw, "  1-%d\tchange an account or its password\n", len(names))
		}
		if len(names) > 0 {
			fmt.Fprintln(tw, "  r\tremove an account")
		}
		fmt.Fprintln(tw, "  s\tchange the signature")
		fmt.Fprintln(tw, "  Enter\tfinish")
		tw.Flush()
		choice, err := w.ask("Choice", "")
		if err != nil {
			return err
		}
		choice = strings.ToLower(choice)
		n, numErr := strconv.Atoi(choice)
		switch {
		case choice == "":
			return nil
		case choice == "a":
			err = w.addAccount(cfg, true)
		case choice == "s":
			err = w.signature(cfg)
		case choice == "r" && len(names) > 0:
			err = w.removeAccount(cfg, names)
		case numErr == nil && n >= 1 && n <= len(names):
			err = w.changeAccount(cfg, names[n-1])
		default:
			w.say(red, "Type one of the letters or numbers above.")
			continue
		}
		if err != nil {
			return err
		}
		if err := save(); err != nil {
			return err
		}
	}
}

func (w *wizard) summary(cfg *config, names []string) {
	if len(names) == 0 {
		w.say(bold, "No accounts yet.")
	} else {
		w.say(bold, "Accounts")
		tw := tabwriter.NewWriter(w.out, 0, 0, 2, ' ', 0)
		for i, n := range names {
			ia := cfg.IMAP[n]
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\n", i+1, n, ia.User, paint(w.color, faint, ia.Host))
		}
		tw.Flush()
	}
	sig := cfg.Signature
	if sig == "" {
		sig = "none"
	}
	fmt.Fprintf(w.out, "%s %s\n", paint(w.color, bold, "Signature below drafts:"), sig)
}

// addAccount asks for an address and sets up its account. A known address changes its account.
// With back, an empty answer returns to the menu.
func (w *wizard) addAccount(cfg *config, back bool) error {
	question := "E-mail address"
	if back {
		question += " (Enter = back)"
	}
	var addr string
	for addr == "" {
		s, err := w.ask(question, "")
		if err != nil || (s == "" && back) {
			return err
		}
		if a, err := mail.ParseAddress(s); err == nil {
			addr = a.Address
		} else {
			w.say(red, "This is not an e-mail address.")
		}
	}
	for n, old := range cfg.IMAP {
		if strings.EqualFold(old.User, addr) {
			w.say("", "This address is already set up as "+n+".")
			return w.changeAccount(cfg, n)
		}
	}
	_, domain, _ := strings.Cut(addr, "@")
	p := providerOf(domain, w.mx)
	if p.no != "" {
		w.say(red, fmt.Sprintf("%s cannot be added: %s.", addr, p.no))
		return nil
	}
	def := domain
	if _, taken := cfg.IMAP[def]; taken {
		def = addr
	}
	var name string
	for name == "" {
		var err error
		if name, err = w.ask("Short name of the account, Claude shows it with each message", def); err != nil {
			return err
		}
		if _, taken := cfg.IMAP[name]; taken || strings.ContainsAny(name, ":\t") {
			w.say(red, "This name is taken or has a colon, choose another.")
			name = ""
		}
	}
	return w.editAccount(cfg, name, imapAccount{User: addr, Host: p.host}, p, false)
}

func (w *wizard) changeAccount(cfg *config, name string) error {
	ia := cfg.IMAP[name]
	_, domain, _ := strings.Cut(ia.User, "@")
	w.say(bold, fmt.Sprintf("Changing %s (%s). Press Enter to keep a value.", name, ia.User))
	return w.editAccount(cfg, name, ia, providerOf(domain, w.mx), true)
}

// editAccount asks for the rest of an account and saves it once its login works.
func (w *wizard) editAccount(cfg *config, name string, ia imapAccount, p provider, saved bool) error {
	var err error
	if ia.Name, err = w.ask("Your name, shown to recipients", ia.Name); err != nil {
		return err
	}
	if ia.Host, err = w.ask("IMAP server", ia.Host); err != nil {
		return err
	}
	w.say(faint, p.hint)
	empty := "skip this account"
	if saved {
		empty = "keep the saved one"
	}
	for {
		fmt.Fprint(w.out, paint(w.color, bold, "Password (not shown, Enter = "+empty+"): "))
		pass, err := w.secret()
		if err != nil {
			return err
		}
		fmt.Fprintln(w.out)
		kept := pass == "" && saved
		switch {
		case pass == "" && !saved:
			w.say("", "Skipped, nothing was saved.")
			return nil
		case kept:
			if pass, err = w.stored(name); err != nil {
				w.say(red, "No password is saved for this account, enter one.")
				continue
			}
		case strings.HasPrefix(ia.Host, google.host):
			pass = strings.ReplaceAll(pass, " ", "") // Google shows it in groups of four
		}
		ia.pass = pass
		w.say(faint, "Logging in to "+ia.Host+"...")
		drafts, boxes, err := w.check(&ia)
		if err != nil {
			w.say(red, "It does not work: "+err.Error())
			if !errors.As(err, &loginError{}) {
				if ia.Host, err = w.ask("IMAP server", ia.Host); err != nil {
					return err
				}
			}
			continue
		}
		if drafts == "" {
			w.say("", "The mailbox for drafts was not found. The account has:")
			for _, b := range boxes {
				fmt.Fprintln(w.out, "  "+b)
			}
		}
		for drafts == "" {
			if drafts, err = w.ask("Which one is for drafts (Enter = skip this account)", ""); err != nil || drafts == "" {
				return err
			}
			if !slices.Contains(boxes, drafts) {
				w.say(red, "There is no such mailbox, copy a name from the list.")
				drafts = ""
			}
			ia.Drafts = drafts
		}
		if !kept {
			if err := w.store(name, pass); err != nil {
				w.say(red, err.Error())
				continue
			}
		}
		if cfg.IMAP == nil {
			cfg.IMAP = map[string]imapAccount{}
		}
		cfg.IMAP[name] = ia
		w.say(green, fmt.Sprintf("Connected. Drafts will be saved to %q.", drafts))
		return nil
	}
}

func (w *wizard) removeAccount(cfg *config, names []string) error {
	s, err := w.ask(fmt.Sprintf("Number of the account to remove, 1-%d (Enter = back)", len(names)), "")
	if err != nil || s == "" {
		return err
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > len(names) {
		w.say(red, "There is no such account.")
		return nil
	}
	name := names[n-1]
	if ok, err := w.yes(fmt.Sprintf("Remove %s (%s) and its saved password?", name, cfg.IMAP[name].User)); !ok || err != nil {
		return err
	}
	delete(cfg.IMAP, name)
	if err := w.forget(name); err != nil {
		w.say(red, "The password stays in the keychain, delete it in Keychain Access: "+err.Error())
	}
	w.say(green, "Removed "+name+".")
	return nil
}

func (w *wizard) signature(cfg *config) error {
	w.say(faint, "The signature is added below each draft, for example your name. One line, - = none.")
	sig, err := w.ask("Signature", cfg.Signature)
	if err != nil {
		return err
	}
	if cfg.Signature = sig; sig == "-" {
		cfg.Signature = ""
	}
	return nil
}

// setup adds IMAP accounts, installs this program for the user and connects Claude Desktop to it.
func setup(data, claude string) error {
	path := filepath.Join(data, "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	w := &wizard{in: bufio.NewReader(os.Stdin), out: os.Stdout, color: colorful(os.Stdout), check: checkIMAP,
		store: storePassword, stored: keychainPassword, forget: deletePassword, mx: net.LookupMX,
		secret: func() (string, error) {
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			return strings.TrimSpace(string(b)), err
		}}
	// Claude Desktop writes its config too and could drop the new entry.
	for exec.Command("/usr/bin/pgrep", "-x", "Claude").Run() == nil {
		if _, err := w.ask("Claude Desktop is running. Quit it with Cmd-Q and press Enter", ""); err != nil {
			return err
		}
	}
	bin := filepath.Join(data, "bin", "mailgate")
	err = w.run(&cfg, func() error {
		if err := writeJSON(path, cfg); err != nil {
			return err
		}
		if err := installSelf(bin); err != nil {
			return err
		}
		return connectClaude(claude, bin)
	})
	if err != nil {
		return err
	}
	if len(cfg.IMAP) == 0 {
		fmt.Println("No account is set up, Claude Desktop will not see any mail.")
	} else {
		w.say(green, "Done. Open Claude Desktop and ask it: list my mailboxes.")
	}
	fmt.Printf("To see the settings or change them later, run in Terminal:\n  %q view\n  %q setup\n", bin, bin)
	return nil
}

// colorful tells whether f is a terminal that should get colors.
func colorful(f *os.File) bool {
	return term.IsTerminal(int(f.Fd())) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func checkIMAP(ia *imapAccount) (drafts string, names []string, err error) {
	c, err := dialIMAP(ia)
	if err != nil {
		return "", nil, err
	}
	defer c.Logout()
	boxes, err := listIMAP(c)
	if err != nil {
		return "", nil, err
	}
	for _, b := range boxes {
		names = append(names, b.Name)
	}
	if slices.Contains(names, ia.Drafts) {
		return ia.Drafts, names, nil
	}
	ia.Drafts = ""
	return draftsOf(boxes), names, nil
}

// storePassword saves the password to the login keychain. It goes through standard input, because
// any process can read the arguments of another.
func storePassword(acct, pass string) error {
	quote := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	cmd := exec.Command("/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader("add-generic-password -U -s mailgate -a " + quote(acct) + " -w " + quote(pass) + "\n")
	cmd.Run()
	// security -i reports success also for a command that failed.
	if got, err := keychainPassword(acct); err != nil || got != pass {
		return errors.New("The password could not be saved to the keychain. Use one without diacritics, such as an app password.")
	}
	return nil
}

// deletePassword removes the account's password from the login keychain. A missing one is not an error.
func deletePassword(acct string) error {
	out, err := exec.Command("/usr/bin/security", "delete-generic-password", "-s", "mailgate", "-a", acct).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 44 { // errSecItemNotFound
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return replaceFile(path, append(b, '\n'), 0o600)
}

// replaceFile writes a file so that a reader finds the old or the new content, never a part.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// installSelf copies the running program to dst, so that the downloaded file can be deleted.
func installSelf(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return replaceFile(dst, data, 0o755)
}

// connectClaude adds mailgate to Claude Desktop's config and keeps everything else in it.
func connectClaude(path, bin string) error {
	cfg := map[string]any{}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(strings.TrimSpace(string(old))) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(old)))
		dec.UseNumber()
		if err := dec.Decode(&cfg); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		// Keep the first backup, a later one would already have mailgate in it.
		if _, err := os.Stat(path + ".bak"); errors.Is(err, os.ErrNotExist) {
			if err := replaceFile(path+".bak", old, 0o600); err != nil {
				return err
			}
		}
		if cfg == nil { // the file says null
			cfg = map[string]any{}
		}
	}
	servers, ok := cfg["mcpServers"].(map[string]any)
	if !ok {
		servers = map[string]any{}
	}
	servers["mailgate"] = map[string]any{"command": bin, "args": []string{"stdio"}}
	cfg["mcpServers"] = servers
	return writeJSON(path, cfg)
}
