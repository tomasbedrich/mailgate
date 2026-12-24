# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). Before 1.0 a minor version can break compatibility.

## [Unreleased]

### Added

- `mailgate view` shows the accounts, the signature, whether each password is in the keychain and whether Claude Desktop is
  connected.

### Changed

- `mailgate setup` explains what it does, and on a later run shows the accounts in a menu to add, change or remove one or
  change the signature. A changed account can keep its saved password.

## [0.1.0] - 2026-12-24

First public release.

### Added

- `mailgate stdio` and `mailgate setup`: IMAP accounts for Claude Desktop, with passwords in the macOS keychain.
- `mailgate serve`: Apple Mail over HTTP on `127.0.0.1`, for agents in a sandbox. It is built from source.
- Tools to list mailboxes, search all accounts, read messages, conversations and attachments, and save replies and new
  messages to Drafts. No tool sends mail.
- Protection against hostile messages: content fenced as untrusted, hidden text removed, warnings about likely prompt
  injection, SPF, DKIM and DMARC results, and blocked program attachments.

### Known limits

- The program is not notarized by Apple. The guide shows how to install it.
- Outlook, Hotmail and Microsoft 365 do not work over IMAP, because Microsoft allows only OAuth there.

[Unreleased]: https://github.com/tomasbedrich/mailgate/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/tomasbedrich/mailgate/releases/tag/v0.1.0
