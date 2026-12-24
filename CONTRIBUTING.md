# Contributing

Bug reports, fixes and reports that it works with your mail provider are welcome. For a larger change open an issue first, so you
do not work on something that will not be merged.

Some things are left out on purpose: sending, moving, deleting and flagging mail, and anything that needs a server on the internet.

## Development

You need a Mac, Go 1.26 or newer and the Xcode command line tools. Go downloads the exact version from `go.mod` itself.

```sh
make test    # vet and unit tests
make build   # bin/mailgate, for this Mac
make dist    # bin/mailgate-macos.zip, as in a release
```

- The tests need no mail account. They use an in-memory IMAP server and a made-up Mail database.
- `MAILGATE_TEST_PDF=1 go test ./...` also tests PDF reading, which runs `osascript`.
- CI also runs the race detector, `gofmt`, `go mod tidy -diff` and `govulncheck`.
- Changes to the AppleScripts cannot be tested in CI. Go through the [smoke test](docs/apple-mail.md#smoke-test) and say so in the
  pull request.
- **Never put real addresses, names or message texts into tests, issues or logs.**

## Release

1. In `CHANGELOG.md` move `Unreleased` to a section `## [X.Y.Z] - date`, update the links at the end, and merge it.
2. Tag it and push the tag: `git tag vX.Y.Z && git push origin vX.Y.Z`.

The release workflow runs CI, builds the universal program, attests it and publishes the release with notes from the changelog.
