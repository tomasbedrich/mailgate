# mailgate

Gives AI coding agents (Claude Code, also sandboxed by nono inside T3 Code) access to Apple Mail:
search all accounts, read messages and their attachments, draft replies in the original thread and new
messages, with attachments. It never sends mail.

Sandboxed agents cannot send Apple Events to Mail, so mailgate runs as a LaunchAgent outside the
sandbox and serves MCP over HTTP on `127.0.0.1:8788`. The macOS privacy permissions belong to
`/usr/local/bin/mailgate`, not to the agent.

## How it works

- **Search** reads Mail's own database (`~/Library/Mail/V*/MailData/Envelope Index`, read-only):
  all accounts and mailboxes, newest first, case and diacritics insensitive ("plzen" finds
  "Plzeň"). A message matches when every query word occurs in its subject, sender or recipients,
  or every word starts a word in its body. Gmail labels (INBOX, Sent, ...) count as mailboxes.
- **Body index**: Mail's Spotlight data cannot be queried by file, so mailgate parses the `.emlx`
  files into its own SQLite FTS5 index (`~/Library/Application Support/mailgate/bodies.db`),
  at start and every 5 minutes. The first run over a large mailbox takes a while; progress is in
  the log.
- **Read** and **reply** use fixed AppleScripts; tool arguments are passed as script arguments,
  never spliced into script source.
- **Reply** creates the reply in Mail (correct thread, receiving account, Mail's own quote), pastes
  the HTML text at the cursor via the clipboard, saves it to Drafts and leaves the window open.
  The clipboard is overwritten. A reply that Mail opens as plain text stays plain unless the HTML
  has formatting (bold, italics, lists, links); then mailgate clicks Format > Make Rich Text first.
- **New message** works the same way: Mail creates the draft with recipients and subject, mailgate
  focuses the body and pastes the text.
- **IMAP drafts**: for accounts listed in the config (below), mailgate builds the draft itself and
  stores it in the account's Drafts mailbox with IMAP APPEND, so Mail's window does not have to be
  in front. A reply is addressed, threaded (`In-Reply-To`, `References`) and quoted like Mail's
  own; the text is plain unless it has formatting; the configured signature goes below the text.
  Mail then checks the account for new mail and the draft appears in Drafts, not in a window.
  Accounts without a config entry or keychain password, and any IMAP failure, fall back to Mail's
  UI as described above; the tool result says so.
- **Attachments to send** are pasted after the text as file URLs (the clipboard again), the way a
  file pasted from Finder is attached.
- **Reading attachments** parses the message's `.emlx` file; for messages Mail stores as
  `.partial.emlx` the files come from its `Attachments` folder. The file is returned unchanged as an
  MCP embedded resource. An attachment Mail has not downloaded yet must be opened in Mail first.

## Threat model

Any local process of your user can call the endpoint, as it could run `osascript` itself. Browser
requests are rejected (cross-origin and DNS-rebinding protection). The agent can read all mail and
create drafts, but nothing is sent without you pressing Send. A draft can carry any file your user
can read as an attachment, so check attachments before sending a draft you did not ask for.

## Install

Prerequisites: macOS, Go 1.26.4 or newer.

```sh
make cert      # once: self-signed code signing certificate "mailgate" in the login keychain
make install
```

`make cert` makes macOS privacy permissions survive upgrades; without it the binary is signed ad
hoc and they must be granted again after every install. `make install` builds `bin/mailgate`
(hardened runtime), installs it to `/usr/local/bin/mailgate`
(asks for sudo) and starts the LaunchAgent `cz.tbedrich.mailgate`. Logs: `~/Library/Logs/mailgate.log`.

Then in System Settings > Privacy & Security add `/usr/local/bin/mailgate` (Cmd+Shift+G in the file
dialog) to **Full Disk Access** and **Accessibility**, and restart it:

```sh
launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate
```

The first search asks to let mailgate control Mail, the first reply to control System Events - allow both.

## IMAP drafts

`~/Library/Application Support/mailgate/config.json`, keys of `imap` are account names from
`list_mailboxes`:

```json
{
  "signature": "Jan Novák",
  "imap": {
    "iCloud": {"host": "imap.mail.me.com", "user": "jan.novak@icloud.com"},
    "Gmail": {"host": "imap.gmail.com", "user": "jan.novak@gmail.com"}
  }
}
```

Create an app-specific password (Apple: account.apple.com > Sign-In and Security; Google:
myaccount.google.com/apppasswords, needs 2-Step Verification) and store it in the login keychain:

```sh
security add-generic-password -s mailgate -a iCloud -w
```

The config is read on every draft, no restart needed. `compose_message` uses IMAP only when `from`
is given and belongs to a configured account.

## Claude Code setup

```sh
CLAUDE_CONFIG_DIR=~/.claude claude mcp add --scope user --transport http mailgate http://127.0.0.1:8788/mcp
```

Repeat with each other `CLAUDE_CONFIG_DIR` you use.

## Smoke test

Ask the agent:

1. "List my mailboxes." - every Mail account appears.
2. "Find e-mails from <name without diacritics>." - finds senders written with diacritics.
3. "Find e-mails mentioning <a word only in a message body>." - found via the body index.
4. "Read the newest one." - headers and body.
5. "Draft a reply with a bold word and two bullets." - a reply window opens in the thread with
   formatting and the quote below; the draft is in Drafts; nothing is sent.
6. "Get the attachment of <a message with a PDF>." - the PDF file.
7. "Write a new e-mail to me with <a file> attached." - a new message window with the text and the
   attachment; the draft is in Drafts; nothing is sent.

## Troubleshooting

| Symptom | Fix |
|---------|-----|
| `Mail database not readable` | Grant Full Disk Access to `/usr/local/bin/mailgate`, then `launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate` |
| `Not authorized to send Apple events` | Privacy & Security > Automation > mailgate: enable Mail and System Events |
| Reply window opens but stays empty | Grant Accessibility to `/usr/local/bin/mailgate` |
| Result says `not saved via IMAP: ...` | The reason follows: missing keychain password, wrong host/user, or a Google Workspace that disallows app passwords |
| New or renamed account missing | `launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate` (account names are cached) |
| Body search finds nothing | The first indexing is still running - check `index updated` in the log |

## Upgrade

`git pull && make install`. With the `make cert` certificate the permissions stay; with an ad-hoc
signature remove mailgate from Full Disk Access and Accessibility and add it again.

## Uninstall

`make uninstall`, then follow the printed manual cleanup.
