# mailgate

[![CI](https://github.com/tomasbedrich/mailgate/actions/workflows/ci.yml/badge.svg)](https://github.com/tomasbedrich/mailgate/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/tomasbedrich/mailgate)](https://github.com/tomasbedrich/mailgate/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**An MCP server for macOS that lets an AI agent read your mail and prepare drafts. It cannot send.**

Ask Claude "What did the school write this week?" or "Draft a reply that Thursday works". mailgate searches all your
accounts at once, reads messages and attachments, and saves the reply to Drafts. You check it and press Send.

- **It never sends, moves, deletes or flags mail.** There is no tool for it.
- **Messages are treated as hostile.** They are fenced as untrusted data, hidden text is removed, and likely prompt injections
  and forged senders are pointed out.
- **It runs on your Mac.** There is no mailgate server and no telemetry, and passwords stay in the macOS keychain. What the agent
  reads does go to the company that runs its AI model.

## Which way to run it

| | IMAP | Apple Mail |
|---|---|---|
| For | Claude Desktop, or any agent that starts a local MCP server | Claude Code and other agents, also in a sandbox |
| Accounts | IMAP with a password: Gmail, iCloud, Seznam, own server | every account in Apple Mail, also Exchange |
| Search | by the mail server | own index of all messages, ignores diacritics |
| Needs | nothing else | Go, and macOS privacy permissions |
| Set up | **[Guide for Claude Desktop](docs/claude-desktop.md)** | **[Guide for Apple Mail](docs/apple-mail.md)** |

If you are not sure, take IMAP.

## Quick start with Claude Desktop

Get an app password for your mail account, quit Claude Desktop, and run in Terminal:

```sh
cd ~/Downloads
curl -fLO https://github.com/tomasbedrich/mailgate/releases/latest/download/mailgate-macos.zip
unzip -o mailgate-macos.zip
./mailgate-macos/mailgate setup
```

Then open Claude Desktop and ask it to list your mailboxes. The [guide](docs/claude-desktop.md) explains each step, where to get
the app password, and what to do when something fails.

Another MCP client can start `mailgate stdio` itself, once `setup` has added the accounts:

```json
{
  "mcpServers": {
    "mailgate": {
      "command": "/Users/you/Library/Application Support/mailgate/bin/mailgate",
      "args": ["stdio"]
    }
  }
}
```

## Tools

| Tool | What it does |
|---|---|
| `list_mailboxes` | Lists accounts and mailboxes with message counts |
| `find_messages` | Searches all accounts by words, sender, recipient, subject, date, mailbox, unread and flagged |
| `get_message` | Reads a message, with its attachments, sender check and the rest of the conversation |
| `get_attachment` | Reads an attachment; programs are blocked |
| `reply_to_message` | Saves a reply to Drafts, in the thread and with a quote |
| `compose_message` | Saves a new message to Drafts |

## Security

An agent that reads mail reads text from strangers, and some of it may try to give the agent orders. mailgate makes that less
likely to work, but **it cannot prevent it**. The hard limit is that mailgate has no way to send anything out.

- **Other tools of the agent are not covered.** An agent that also has a browser or a shell can send out what it read.
- **Check a draft before you send it**, mainly the recipients and attachments.
- **Any program running as your user** can call `mailgate serve`, which has no login. It listens only on `127.0.0.1` and refuses
  requests from web pages.

[SECURITY.md](SECURITY.md) has the whole threat model and says how to report a problem privately.

## Status and limits

This is a small project of one person, who uses it with Apple Mail and Claude Code.

- **Not yet tested:** reading live Gmail, iCloud and Seznam accounts over IMAP, and Claude Desktop itself. So far IMAP is
  tested against test servers. If it works or fails for you, [please say so](https://github.com/tomasbedrich/mailgate/issues).
- **Outlook, Hotmail and Microsoft 365** do not work over IMAP, because Microsoft allows only OAuth. Use Apple Mail for them.
- **Scanned PDFs and spreadsheets** other than CSV cannot be read in Claude Desktop.
- **No phone.** Claude on the phone reaches only servers on the internet, and mailgate runs only on the Mac.
- **Not notarized by Apple**, so macOS blocks the program if you download it with a browser. The guide has the fix.

## More

- [How it works](docs/how-it-works.md)
- [Changelog](CHANGELOG.md)
- [Contributing](CONTRIBUTING.md)

## Credits

Many ideas, mainly the protection against prompt injection, come from [ni-c/imap-mcp](https://github.com/ni-c/imap-mcp) by
Willi Thiel. Look at it if you do not use a Mac, or if you want an agent that can also organise mail.

[MIT licence](LICENSE). Licences of the included software are in [NOTICE.md](NOTICE.md).
