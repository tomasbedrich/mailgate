package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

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
	secret func() (string, error)
	check  func(*imapAccount) (drafts string, boxes []string, err error) // logs in and finds the Drafts mailbox
	store  func(acct, pass string) error
	mx     func(string) ([]*net.MX, error)
}

func (w *wizard) ask(question, def string) (string, error) {
	if def != "" {
		question += " [" + def + "]"
	}
	fmt.Fprint(w.out, question+": ")
	s, err := w.in.ReadString('\n')
	if err != nil {
		return "", errors.New("setup was not finished")
	}
	if s = strings.TrimSpace(s); s == "" {
		s = def
	}
	return s, nil
}

// addAccount asks for one account and saves it once its login works. It returns false when the user
// gave no address.
func (w *wizard) addAccount(cfg *config) (bool, error) {
	question := "E-mail address"
	if len(cfg.IMAP) > 0 {
		question += " (one you already added to change it, empty = continue)"
	}
	var addr string
	for addr == "" {
		s, err := w.ask(question, "")
		if err != nil {
			return false, err
		}
		if s == "" && len(cfg.IMAP) > 0 {
			return false, nil
		}
		if a, err := mail.ParseAddress(s); err == nil {
			addr = a.Address
		} else {
			fmt.Fprintln(w.out, "This is not an e-mail address.")
		}
	}
	_, domain, _ := strings.Cut(addr, "@")
	p := providerOf(domain, w.mx)
	if p.no != "" {
		fmt.Fprintf(w.out, "%s cannot be added: %s.\n", addr, p.no)
		return true, nil
	}

	name, ia := "", imapAccount{User: addr, Host: p.host}
	for n, old := range cfg.IMAP {
		if strings.EqualFold(old.User, addr) {
			name, ia = n, old
		}
	}
	var err error
	if name == "" {
		def := domain
		if _, taken := cfg.IMAP[def]; taken {
			def = addr
		}
		for name == "" {
			if name, err = w.ask("Name of the account for Claude", def); err != nil {
				return false, err
			}
			if _, taken := cfg.IMAP[name]; taken || strings.ContainsAny(name, ":\t") {
				fmt.Fprintln(w.out, "This name is taken or has a colon, choose another.")
				name = ""
			}
		}
	}
	if ia.Name, err = w.ask("Your name, shown to recipients", ia.Name); err != nil {
		return false, err
	}
	if ia.Host, err = w.ask("IMAP server", ia.Host); err != nil {
		return false, err
	}
	fmt.Fprintln(w.out, p.hint)
	for {
		fmt.Fprint(w.out, "Password (not shown, empty = skip this account): ")
		if ia.pass, err = w.secret(); err != nil {
			return false, err
		}
		fmt.Fprintln(w.out)
		if ia.pass == "" {
			return true, nil
		}
		if strings.HasPrefix(ia.Host, google.host) {
			ia.pass = strings.ReplaceAll(ia.pass, " ", "") // Google shows it in groups of four
		}
		drafts, boxes, err := w.check(&ia)
		if err != nil {
			fmt.Fprintln(w.out, "It does not work:", err)
			if !errors.As(err, &loginError{}) {
				if ia.Host, err = w.ask("IMAP server", ia.Host); err != nil {
					return false, err
				}
			}
			continue
		}
		for drafts == "" {
			fmt.Fprintf(w.out, "The mailbox for drafts was not found. The account has: %s\n", strings.Join(boxes, ", "))
			if drafts, err = w.ask("Which one is for drafts (empty = skip this account)", ""); err != nil || drafts == "" {
				return true, err
			}
			if !slices.Contains(boxes, drafts) {
				drafts = ""
			}
			ia.Drafts = drafts
		}
		if err := w.store(name, ia.pass); err != nil {
			fmt.Fprintln(w.out, err)
			continue
		}
		if cfg.IMAP == nil {
			cfg.IMAP = map[string]imapAccount{}
		}
		cfg.IMAP[name] = ia
		fmt.Fprintf(w.out, "Connected. Drafts will be saved to %q.\n", drafts)
		return true, nil
	}
}

// run asks for accounts. It calls save after each, so an interrupted setup leaves working accounts.
func (w *wizard) run(cfg *config, save func() error) error {
	for more := true; more; {
		added, err := w.addAccount(cfg)
		if err != nil {
			return err
		}
		if len(cfg.IMAP) > 0 {
			if err := save(); err != nil {
				return err
			}
		}
		if !added {
			break
		}
		answer, err := w.ask("Add another account? y/n", "n")
		if err != nil {
			return err
		}
		answer = strings.ToLower(answer)
		more = strings.HasPrefix(answer, "y") || strings.HasPrefix(answer, "a") // also "ano"
	}
	if len(cfg.IMAP) == 0 {
		return errors.New("no account was added")
	}
	sig, err := w.ask("Signature below drafts, one line, - = none", cfg.Signature)
	if err != nil {
		return err
	}
	if cfg.Signature = sig; sig == "-" {
		cfg.Signature = ""
	}
	return save()
}

// setup adds IMAP accounts, installs this program for the user and connects Claude Desktop to it.
func setup(data, claude string) error {
	path := filepath.Join(data, "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	w := &wizard{in: bufio.NewReader(os.Stdin), out: os.Stdout, check: checkIMAP, store: storePassword, mx: net.LookupMX,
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
	fmt.Printf("Done. Open Claude Desktop and ask it: list my mailboxes.\nTo change the accounts, run in Terminal:\n  %q setup\n", bin)
	return nil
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
