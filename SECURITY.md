# Security

## Report a problem

Please report it privately with [this form](https://github.com/tomasbedrich/mailgate/security/advisories/new), not in a public
issue. This is a project of one person, so expect an answer in days, not hours. Fixes go to the latest release only.

Examples of what to report: a tool that sends or changes mail, a message whose text escapes the fence, a web page that reaches
`mailgate serve`, or a draft with a file from a private directory.

## Threat model

**What mailgate enforces**

- It has no tool that sends, moves, deletes or flags mail. The only change it makes to a mailbox is a new draft.
- `mailgate serve` listens on `127.0.0.1` only. It rejects cross-origin browser requests and foreign `Host` headers (DNS rebinding).
- `mailgate stdio` talks only to the IMAP servers in the config, over TLS. Passwords are in the login keychain.
- Attachments that are programs are blocked, by extension and by content.
- Drafts refuse images and other remote content, because opening the draft would load them and a URL can carry data out.
- Drafts refuse files from the usual places of keys, passwords and app data (`~/.ssh`, `~/.config`,
  `~/Library/Application Support`, `.env`, ...). Other files that your user can read are allowed.

**What only lowers the risk**

- Fencing messages as untrusted, removing hidden text and warning about likely prompt injection. A model can still follow an
  instruction from a message.
- The SPF, DKIM and DMARC results. They are marked as unverified unless the header comes from a server known for the account.

**What it does not protect from**

- **Other tools of the agent.** An agent with a browser, a shell or another MCP server can send out what it read in your mail.
- **Other programs of your user.** They can call `mailgate serve`, which has no login.
- **The AI provider.** It gets everything the agent reads.
- **A draft you send without reading it.**
