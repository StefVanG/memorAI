# Contributing

Thank you for considering it. memorAI is a small, single-maintainer project; issues and pull requests are welcome.

## Before a pull request

```sh
gofmt -l .            # must print nothing
go vet ./...
go build ./...
go test ./... -race
```

- **Tests first.** A bug fix comes with a test that fails before the fix. New behaviour comes with tests for it.
- **Synthetic data only.** Tests use `t.TempDir()` and made-up content. Never commit real transcripts, paths, hostnames or names from your own machine, and never a real secret, not even an expired one: build test secrets at runtime from fragments.
- **No new dependencies** without discussing it in an issue first. The core depends on the Go standard library, the MCP Go SDK and a pure-Go SQLite.
- **Read-only over the world.** memorAI must never write outside its data home (the backup file a user names and restore's staging folder are the only exceptions). A change that would add another is a design change: open an issue first and point at [`docs/design.md`](docs/design.md).
- Install the publishing guard as your pre-push hook: `cp scripts/pre-push .git/hooks/pre-push && chmod +x .git/hooks/pre-push`.

## License

By contributing you agree that your contribution is licensed under the AGPL-3.0-or-later, like the rest of the project.
