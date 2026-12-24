package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
)

// view prints the config, whether the passwords are in the keychain and whether Claude Desktop
// starts mailgate. It never prints a password.
func view(out io.Writer, color bool, data, claude string, hasPassword func(acct string) bool) error {
	path := filepath.Join(data, "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	bin := filepath.Join(data, "bin", "mailgate")
	connected, err := claudeCommand(claude)
	switch {
	case err != nil:
		connected = "cannot read " + claude + ": " + err.Error()
	case connected == "":
		connected = "not connected, run mailgate setup"
	case connected == bin+" stdio":
		connected = "connected"
	default:
		connected = "starts " + connected
	}
	sig := cfg.Signature
	if sig == "" {
		sig = "none"
	}
	head := func(s string) string { return paint(color, bold, s) }

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "%s\t%s\n", head("Config"), path)
	fmt.Fprintf(tw, "%s\t%s\n", head("Claude Desktop"), connected)
	fmt.Fprintf(tw, "%s\t%s\n", head("Signature"), sig)
	tw.Flush()
	if len(cfg.IMAP) == 0 {
		fmt.Fprintln(out, "\nNo accounts. Add one with: mailgate setup")
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.IMAP)) {
		ia := cfg.IMAP[name]
		fmt.Fprintln(out, "\n"+head(name))
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		row := func(k, v string) {
			if v != "" {
				fmt.Fprintf(tw, "  %s\t%s\n", k, v)
			}
		}
		row("Address", ia.User)
		row("Also from", strings.Join(ia.Addresses, ", "))
		row("Your name", ia.Name)
		row("IMAP server", ia.Host)
		drafts := ia.Drafts
		if drafts == "" {
			drafts = "found automatically"
		}
		row("Drafts", drafts)
		row("Trusted checks by", ia.AuthServer)
		pass := "saved in the keychain"
		if !hasPassword(name) {
			pass = paint(color, red, "missing, run mailgate setup and change the account")
		}
		row("Password", pass)
		tw.Flush()
	}
	return nil
}

// claudeCommand returns the command Claude Desktop runs for mailgate, or "" when it has none.
func claudeCommand(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var cfg struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", err
	}
	s, ok := cfg.Servers["mailgate"]
	if !ok {
		return "", nil
	}
	return strings.Join(append([]string{s.Command}, s.Args...), " "), nil
}

// hasPassword tells whether the keychain has a password for the account, without reading it.
func hasPassword(acct string) bool {
	return exec.Command("/usr/bin/security", "find-generic-password", "-s", "mailgate", "-a", acct).Run() == nil
}
