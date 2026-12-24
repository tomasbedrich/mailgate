# mailgate

Gives AI agents access to e-mail: search all accounts at once, read messages and their attachments, draft
replies in the original thread and new messages, with attachments. It never sends mail.

There are two ways to run it, with the same tools:

| | Apple Mail (`mailgate serve`) | IMAP (`mailgate stdio`) |
|---|---|---|
| For | someone who uses Apple Mail | someone who reads mail on the web or elsewhere |
| Agent | Claude Code, also sandboxed (nono, T3 Code) | Claude Desktop, any agent that starts a local MCP server |
| Accounts | all accounts in Mail, also Exchange | IMAP with a password; not Microsoft 365 |
| Search | own index, ignores diacritics | the mail server's, diacritics matter |
| Needs | Full Disk Access, Accessibility, Go to build | nothing, one file |
| Install | [below](#install-with-apple-mail) | [below](#install-with-claude-desktop-no-apple-mail) |

Sandboxed agents cannot send Apple Events to Mail, so `mailgate serve` runs as a LaunchAgent outside the
sandbox and serves MCP over HTTP on `127.0.0.1:8788`. The macOS privacy permissions belong to
`/usr/local/bin/mailgate`, not to the agent.

## Install with Claude Desktop, no Apple Mail

On a Mac with Go, build `bin/mailgate-macos`, one file that runs on Intel and Apple silicon:

```sh
make dist
```

Before you start, get a password for each account:

- **Seznam, also with an own domain**: allow IMAP in the settings of Email; with two-step verification create an
  app password (Heslo pro aplikace) in the account settings.
- **Gmail**: https://myaccount.google.com/apppasswords, needs 2-Step Verification.
- **iCloud**: https://account.apple.com > Sign-In and Security > App-Specific Passwords.
- **Outlook, Hotmail, Microsoft 365**: do not work, Microsoft allows only OAuth.

Copy the file to the other Mac, quit Claude Desktop there and run in Terminal:

```sh
cd ~/Downloads
xattr -d com.apple.quarantine mailgate-macos
chmod +x mailgate-macos
./mailgate-macos setup
```

"No such xattr" is fine, it means macOS did not mark the file as downloaded.

It asks for each account, finds the IMAP server by the domain, tests the login, saves the password to the
keychain, copies itself to `~/Library/Application Support/mailgate/bin` and adds itself to Claude Desktop's config
(the original config is kept as `.bak`). Open Claude Desktop and ask it to list your mailboxes. Run `setup` again to
add an account, change a password (enter the same address) or upgrade. To remove an account, delete its entry from
`~/Library/Application Support/mailgate/config.json` and its `mailgate` password in Keychain Access.

Claude Desktop gets attachments as text or images, because it does not pass other files to the model: text files, PDF,
Word, RTF, ODT and pictures. Scanned PDFs and spreadsheets other than CSV cannot be read.

Not yet tested with a live Seznam account or in Claude Desktop itself, only against test IMAP servers.

Claude on the phone cannot use it: the phone app reaches only servers on the internet, and mailgate runs only on
the Mac.

## How it works

Reading, in both ways:

- **Messages are fenced as untrusted**: every line the sender wrote is prefixed with a random marker, invisible
  characters and image markup are neutralised, HTML hidden in the common ways is left out, and links show where they lead.
- **Findings come before the fence**: the SPF, DKIM and DMARC result, and warnings about text that looks like
  prompt injection or look-alike letters, and a note about links whose text names another site. They are hints, not a filter.
- **Programs are blocked** as attachments, by extension and by content.
- **Conversation**: `get_message` also lists the other messages of the thread.
- **Drafts take only simple HTML**: text formatting, lists, tables and links. Images and other remote content are
  refused, because opening the draft would load them and a URL can carry data out. Styles that could hide text (color,
  font size, position) are dropped. The quote in drafts saved over IMAP loses scripts, images and hidden parts.

With Apple Mail:

- **Search** reads Mail's own database (`~/Library/Mail/V*/MailData/Envelope Index`, read-only):
  all accounts and mailboxes, newest first, case and diacritics insensitive ("plzen" finds
  "Plzeň"). A message matches when every query word occurs in its subject, sender or recipients,
  or every word starts a word in its body. Gmail labels (INBOX, Sent, ...) count as mailboxes.
- **Body index**: Mail's Spotlight data cannot be queried by file, so mailgate parses the `.emlx`
  files into its own SQLite FTS5 index (`~/Library/Application Support/mailgate/bodies.db`),
  at start and every 5 minutes. The first run over a large mailbox takes a while; progress is in
  the log.
- **Read** parses the message's `.emlx` file; for a message Mail has not downloaded it asks Mail.
- AppleScripts are fixed; tool arguments are passed as script arguments, never spliced into script source.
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

With IMAP:

- Every call asks the servers, nothing is stored on the Mac. All accounts are searched at once; an account that
  fails is reported and the others still answer.
- **Search** covers the mailbox with all mail (Gmail) or every mailbox. When the server finds nothing, subjects and
  people of the newest 500 messages in each mailbox are compared without diacritics.
- **Reading** does not mark messages as read. **Drafts** go to the account's Drafts mailbox and show up on the web.
- A refused login is not repeated for a minute, so that retries do not lock the account.

## Threat model

Any local process of your user can call the endpoint of `mailgate serve`, as it could run `osascript` itself. Browser
requests are rejected (cross-origin and DNS-rebinding protection). The agent can read all mail and
create drafts, but nothing is sent without you pressing Send. A draft can carry any file your user
can read as an attachment, except from the usual places of keys, passwords and app data (`~/.ssh`, `~/.config`,
`~/Library/Application Support`, `.env`, ...), so check attachments before sending a draft you did not ask for.

A message can try to give the agent orders (prompt injection). The fence and the warnings make that less likely to
work, they do not prevent it. mailgate itself has no way to send data out, but an agent with a browser or a shell has.

## Install with Apple Mail

Prerequisites: macOS, Go 1.26.4 or newer.

```sh
make cert
make install
```

`make cert`, needed only once, creates a self-signed code signing certificate "mailgate" in the login keychain. It makes macOS privacy permissions survive upgrades; without it the binary is signed ad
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

Optional keys of an account: `drafts` (the Drafts mailbox, when it is not found by itself) and `auth_server` (the id
your provider writes first in the `Authentication-Results` header, to mark the sender check as verified; known for
Gmail). With `mailgate stdio` also `name` and `addresses`, the user's name and addresses.

The config is read on every call, no restart needed. `compose_message` uses IMAP only when `from`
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
4. "Read the newest one." - headers, sender check, body and the other messages of its conversation.
5. "Draft a reply with a bold word and two bullets." - a reply window opens in the thread with
   formatting and the quote below; the draft is in Drafts; nothing is sent.
6. "Get the attachment of <a message with a PDF>." - the PDF file.
7. "Show starred messages from November." - the date and flag filters.
8. "Write a new e-mail to me with <a file> attached." - a new message window with the text and the
   attachment; the draft is in Drafts; nothing is sent.

## Troubleshooting

| Symptom | Fix |
|---------|-----|
| `Mail database not readable` | Grant Full Disk Access to `/usr/local/bin/mailgate`, then `launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate` |
| `Not authorized to send Apple events` | Privacy & Security > Automation > mailgate: enable Mail and System Events |
| Reply window opens but stays empty | Grant Accessibility to `/usr/local/bin/mailgate` |
| Result says `not saved via IMAP: ...` | The reason follows: missing keychain password, wrong host/user, or a Google Workspace that disallows app passwords |
| New or renamed account missing | `launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate` (account names are cached) |
| Claude Desktop does not show mailgate | Quit it with Cmd-Q and open it again; errors are in `~/Library/Logs/Claude/mcp-server-mailgate.log` |
| `login refused` | Use an app password and check that the provider allows IMAP, then run `"$HOME/Library/Application Support/mailgate/bin/mailgate" setup` in Terminal |
| `Drafts mailbox not found` | Set `drafts` of the account in the config to its name from `list_mailboxes` |
| Body search finds nothing | The first indexing is still running - check `index updated` in the log |

## Upgrade

`git pull && make install`. With the `make cert` certificate the permissions stay; with an ad-hoc
signature remove mailgate from Full Disk Access and Accessibility and add it again. Restart running agent sessions,
they keep the old tool definitions.

## Uninstall

`make uninstall`, then follow the printed manual cleanup.

With Claude Desktop: remove `mailgate` from `mcpServers` in
`~/Library/Application Support/Claude/claude_desktop_config.json`, delete `~/Library/Application Support/mailgate` and the
`mailgate` passwords in Keychain Access.
