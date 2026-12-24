# Apple Mail

`mailgate serve` gives agents the accounts you have in Apple Mail. Sandboxed agents cannot control Mail, so mailgate runs as a
LaunchAgent outside the sandbox and serves MCP over HTTP on `127.0.0.1:8788`. The macOS privacy permissions belong to
`/usr/local/bin/mailgate`, not to the agent.

It is built from source, because the program has to be signed with a certificate of your own. macOS ties the permissions to it.

## Install

You need Go 1.26 or newer and the Xcode command line tools (`xcode-select --install`).

```sh
git clone https://github.com/tomasbedrich/mailgate.git
cd mailgate
make cert
make install
```

- **`make cert`** is needed only once. It creates a self-signed code signing certificate "mailgate" in the login keychain, so the
  permissions survive upgrades. Without it the program is signed ad hoc and you grant them again after every install.
- **`make install`** builds the program, installs it to `/usr/local/bin/mailgate` (asks for sudo) and starts the LaunchAgent
  `cz.tbedrich.mailgate`. The log is `~/Library/Logs/mailgate.log`.

Then in System Settings > Privacy & Security add `/usr/local/bin/mailgate` (Cmd+Shift+G in the file dialog) to **Full Disk
Access** and **Accessibility**, and restart it:

```sh
launchctl kickstart -k gui/$(id -u)/cz.tbedrich.mailgate
```

The first search asks to let mailgate control Mail, the first reply to control System Events. Allow both.

## Connect Claude Code

```sh
claude mcp add --scope user --transport http mailgate http://127.0.0.1:8788/mcp
```

If you use several `CLAUDE_CONFIG_DIR`, repeat it with each. Other agents need an MCP server of the type "streamable HTTP" with the
same address. A sandbox must allow connections to `127.0.0.1:8788`.

## Drafts over IMAP

By default mailgate drafts by controlling Mail's window, which takes the focus and overwrites the clipboard. For accounts in
`~/Library/Application Support/mailgate/config.json` it saves the draft straight to the server instead. The keys of `imap` are
account names from `list_mailboxes`:

```json
{
  "signature": "Jan Novák",
  "imap": {
    "iCloud": {"host": "imap.mail.me.com", "user": "jan.novak@icloud.com"},
    "Gmail": {"host": "imap.gmail.com", "user": "jan.novak@gmail.com"}
  }
}
```

Create an app password ([where](claude-desktop.md#1-get-a-password-for-mailgate)) and store it in the login keychain under the same
account name:

```sh
security add-generic-password -s mailgate -a iCloud -w
```

Optional keys of an account:

- `drafts`: the Drafts mailbox, when it is not found by itself.
- `auth_server`: the id your provider writes first in the `Authentication-Results` header, to mark the sender check as verified.
  It is known for Gmail.
- `name` and `addresses`: your name and addresses. Only `mailgate stdio` uses them.

The config is read on every call, no restart is needed. `compose_message` uses IMAP only when `from` is given and belongs to a
configured account.

## Smoke test

Ask the agent:

1. "List my mailboxes." Every Mail account appears.
2. "Find e-mails from <name without diacritics>." It finds senders written with diacritics.
3. "Find e-mails mentioning <a word only in a message body>." It is found through the body index.
4. "Read the newest one." You get headers, the sender check, the body and the other messages of the conversation.
5. "Draft a reply with a bold word and two bullets." The draft is in Drafts, in the thread, with formatting and the quote below.
   Nothing is sent. Without IMAP drafts a reply window also opens.
6. "Get the attachment of <a message with a PDF>." You get the PDF file.
7. "Show starred messages from November." It uses the date and flag filters.
8. "Write a new e-mail to me with <a file> attached." The draft is in Drafts with the attachment. Nothing is sent.

## Troubleshooting

| Symptom | Fix |
|---------|-----|
| `Mail database not readable` | Grant Full Disk Access to `/usr/local/bin/mailgate`, then restart it with the `launchctl` command above |
| `Not authorized to send Apple events` | Privacy & Security > Automation > mailgate: enable Mail and System Events |
| Reply window opens but stays empty | Grant Accessibility to `/usr/local/bin/mailgate` |
| Result says `not saved via IMAP: ...` | The reason follows: missing keychain password, wrong host or user, or a Google Workspace that disallows app passwords |
| New or renamed account missing | Restart it with the `launchctl` command above, account names are cached |
| Body search finds nothing | The first indexing is still running, check `index updated` in the log |

## Upgrade

```sh
git pull && make install
```

With the `make cert` certificate the permissions stay. With an ad hoc signature remove mailgate from Full Disk Access and
Accessibility and add it again. Restart running agent sessions, they keep the old tool definitions.

## Uninstall

`make uninstall`, then follow the printed manual cleanup.
