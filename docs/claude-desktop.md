# Mail in Claude Desktop

This guide connects your mailbox to Claude Desktop on a Mac. It takes about ten minutes, and you do not need to know how to
program. Claude will be able to read your mail and prepare drafts. It will not be able to send or delete anything.

What Claude reads for you is sent to Anthropic, as is everything else you write to Claude.

## 1. Get a password for mailgate

Most providers do not let programs use your normal password. You create a separate one, called an app password.

- **Gmail**: turn on 2-Step Verification, then create a password at https://myaccount.google.com/apppasswords.
- **iCloud**: open https://account.apple.com, then Sign-In and Security > App-Specific Passwords.
- **Seznam, also with your own domain**: allow IMAP in the settings of Email. With two-step verification, create an app password
  (Heslo pro aplikace) in the account settings.
- **Another provider**: look for "IMAP" and "app password" in its help.
- **Outlook, Hotmail, Microsoft 365**: these do not work, Microsoft does not allow it.

Keep the page with the password open, you need it in step 3.

## 2. Quit Claude Desktop

Click the Claude window and press Cmd-Q. Closing the window is not enough.

## 3. Install

Open the Terminal app: press Cmd-Space, type `Terminal` and press Enter. Copy these four lines, paste them into the window and
press Enter:

```sh
cd ~/Downloads
curl -fLO https://github.com/tomasbedrich/mailgate/releases/latest/download/mailgate-macos.zip
unzip -o mailgate-macos.zip
./mailgate-macos/mailgate setup
```

mailgate now asks a few questions. The value in square brackets is used when you only press Enter.

| Question | Answer |
|---|---|
| E-mail address | Your address |
| Short name of the account | Any name, such as `Home` |
| Your name, shown to recipients | Your name as it should appear in your mail |
| IMAP server | Press Enter, mailgate finds it for the common providers |
| Password | Paste the password from step 1. **Nothing appears while you type or paste, that is normal** |
| Signature | For example your name, or `-` for none |

Then mailgate shows your accounts and a menu: `a` adds another account, Enter finishes.

When it says `Done`, you can delete `mailgate-macos` and `mailgate-macos.zip` from Downloads.

## 4. Try it

Open Claude Desktop and write: *List my mailboxes.* Claude asks whether it may use mailgate, allow it. Then try:

- *What unread mail do I have from this week?*
- *Find the invoice from the electricity company and tell me when it is due.*
- *Draft a reply that I will come on Thursday.*

The draft is in the Drafts folder of your mailbox. Read it, check the recipients and send it yourself.

**Be careful with one thing:** a message can contain text written to trick Claude. If Claude suddenly wants to do something you
did not ask for, say no.

## Change, upgrade, remove

- **See the settings**: run this in Terminal. It shows the accounts, the signature, whether each password is saved and
  whether Claude Desktop is connected. It never shows a password.

  ```sh
  "$HOME/Library/Application Support/mailgate/bin/mailgate" view
  ```

- **Add, change or remove an account, or change a password or the signature**: quit Claude Desktop and run the command
  below. A menu lists your accounts: type `a` to add one, its number to change it, `r` to remove one, `s` for the signature.

  ```sh
  "$HOME/Library/Application Support/mailgate/bin/mailgate" setup
  ```

- **Upgrade**: do steps 2 and 3 again. When the menu appears, press Enter to keep your accounts.
- **Remove**:
  1. In `~/Library/Application Support/Claude/claude_desktop_config.json` delete `mailgate` from `mcpServers`.
  2. Delete the folder `~/Library/Application Support/mailgate`.
  3. In the Keychain Access app delete the passwords named `mailgate`.
  4. Revoke the app password on the page where you created it.

## When something does not work

| What you see | What to do |
|---|---|
| macOS says the file cannot be opened or verified | You downloaded it with a browser. See [below](#downloaded-with-a-browser) |
| `Claude Desktop is running` | Quit it with Cmd-Q and press Enter |
| `login refused` | Use an app password, not your normal one, and check that the provider allows IMAP |
| Claude does not know about mailgate | Quit Claude Desktop with Cmd-Q and open it again. Errors are in `~/Library/Logs/Claude/mcp-server-mailgate.log` |
| `Drafts mailbox not found` | In `~/Library/Application Support/mailgate/config.json` add `"drafts": "name"` to the account, with the name that Claude shows in the list of mailboxes |
| Search does not find a word | Write it with its accents (`Plzeň`, not `Plzen`). In Gmail write whole words |

If that does not help, [open an issue](https://github.com/tomasbedrich/mailgate/issues). Do not post passwords or private mail in it.

### Downloaded with a browser

mailgate is not notarized, which needs a paid Apple developer account. macOS therefore blocks it when a browser downloaded it.
The `curl` command above avoids that. To allow a copy you already have in Downloads, run:

```sh
xattr -dr com.apple.quarantine ~/Downloads/mailgate-macos
~/Downloads/mailgate-macos/mailgate setup
```

This skips a macOS check, so do it only with a file from the
[releases page](https://github.com/tomasbedrich/mailgate/releases). With the [GitHub CLI](https://cli.github.com) you can verify
that GitHub built the file from this repository:

```sh
gh attestation verify ~/Downloads/mailgate-macos.zip --repo tomasbedrich/mailgate
```
