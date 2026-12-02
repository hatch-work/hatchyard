# Contributing

Thanks for helping. Hatchyard is at the design stage, so the most useful contributions right now are to the design itself.

## Building

Go 1.27 or newer.

```sh
go build ./...
go test ./...
go vet ./...
```

## How changes land

- **Design first.** A change to how Hatchyard works (the manifest format, the permission model, what the gateway exposes) goes through a spec in `docs/specs/` before code. Open an issue or a pull request with the spec and we talk there.
- **Small fixes** can go straight to a pull request. Add a test that fails without the fix.
- **Commits in plain words.** Say what changed and why, in a sentence someone outside the project can read.
- **Nothing private.** No hostnames, paths, keys or addresses from your own machines in code, docs or tests. Use `example.com`, `192.0.2.x` and placeholders.

## Security

Do not open a public issue for a security problem. See [SECURITY.md](SECURITY.md).

## Licence

By contributing you agree your work is released under the AGPL-3.0, like the rest of the project.
