# How it works

## Reading, in both ways

- **Messages are fenced as untrusted**: every line the sender wrote is prefixed with a random marker, invisible
  characters and image markup are neutralised, HTML hidden in the common ways is left out, and links show where they lead.
- **Findings come before the fence**: the SPF, DKIM and DMARC result, and warnings about text that looks like
  prompt injection or look-alike letters, and a note about links whose text names another site. They are hints, not a filter.
- **Programs are blocked** as attachments, by extension and by content.
- **Conversation**: `get_message` also lists the other messages of the thread.
- **Drafts take only simple HTML**: text formatting, lists, tables and links. Images and other remote content are
  refused, because opening the draft would load them and a URL can carry data out. Styles that could hide text (color,
  font size, position) are dropped. The quote in drafts saved over IMAP loses scripts, images and hidden parts.

## With Apple Mail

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
- **IMAP drafts**: for accounts listed in the [config](apple-mail.md#drafts-over-imap), mailgate builds the draft itself and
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

## With IMAP

- Every call asks the servers, nothing is stored on the Mac. All accounts are searched at once; an account that
  fails is reported and the others still answer.
- **Search** covers the mailbox with all mail (Gmail) or every mailbox. When the server finds nothing, subjects and
  people of the newest 500 messages in each mailbox are compared without diacritics.
- **Reading** does not mark messages as read. **Drafts** go to the account's Drafts mailbox and show up on the web.
- A refused login is not repeated for a minute, so that retries do not lock the account.
