# Contributing to rig

Thank you for contributing to `rig`.

## Development Setup

Requires Go `1.27+` (see [`go.mod`](go.mod)). Optional tools for end-to-end verification:

- Chrome or Chromium on `PATH` (or `RIG_CHROME_BIN`) for `cdp.*` browser steps
- `mote` on `PATH` (or `RIG_MOTE_BIN`) for mobile simulator steps

```sh
git clone https://github.com/butttons/rig.git
cd rig
go build -o ./bin/rig ./cmd/rig
./bin/rig version
```

## Running Tests

Always run vet and race-enabled tests before opening a pull request:

```sh
go vet ./...
go test -race ./...
```

All tests must run completely offline using loopback listeners or in-memory SQLite databases.

## Adding a New JSONC Pack

Third-party API simulators live purely as declarative `.jsonc` files under `packs/` — no app-specific Go code is required:

1. Create `packs/<name>.jsonc` using the 5 generic primitives:
   - `tables`: SQLite DDL and initial seed rows
   - `routes`: `select`, `insert`, `update`, `delete`, `static`, or `sse` handlers using templates (`{{params.*}}`, `{{query.*}}`, `{{body.*}}`, `{{headers.*}}`, `{{row.*}}`, `{{rows}}`, `{{uuid}}`, `{{now}}`, `{{unix}}`)
   - `signers`: optional `hmac-sha256`, `stripe`, or `meta` webhook signers
   - `faults`: named transient/persistent fault recipes
2. Ensure the pack validates against `schemas/pack.schema.json`:
   ```sh
   ./bin/rig schema pack
   ./bin/rig sim probe <name> GET /path/to/route
   ```
3. Add tests in `internal/sim/sim_test.go` covering key routes, signers, and faults.
4. Update the **Built-in Packs** table in `README.md` and `internal/guide/guide.go`.

## Pull Request Expectations

- Keep changes focused and minimal; reuse existing helpers before adding new abstractions.
- Zero personal data, company names, private domains, absolute home paths, or secrets anywhere in code, fixtures, packs, or docs.
- Update `schemas/*.schema.json`, `internal/config/types.go`, and `internal/config/validate.go` together when changing JSONC formats.
- Update `README.md` and `internal/guide/guide.go` when adding or changing CLI commands, flags, or built-in packs.
- `go vet ./...` and `go test -race ./...` pass cleanly.

## Reporting Issues

When opening an issue, include:

- `rig version` output (version, Go version, OS/arch)
- Minimal redacted `rig.jsonc`, pack, or flow snippet that reproduces the problem
- Command invoked (with `--json` output if relevant) and expected vs. actual behavior
