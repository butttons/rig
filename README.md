# rig

Local-first, offline-only verification harness, Hyperdrive-mimicking Postgres caching proxy, and declarative JSONC API/Webhook simulator (`github.com/butttons/rig`).

## Core Laws

1. **100% Generic Engine:** Zero app-specific Go code. Third-party API simulators live purely as declarative `.jsonc` packs under `packs/` (embedded offline via `//go:embed` and overridable via `./rig/packs/*.jsonc`).
2. **Zero External Network Calls:** Everything executes locally over loopback (`127.0.0.1` / `localhost` / `::1`).
3. **JSONC + JSON Schema Everywhere:** `rig.jsonc`, `packs/*.jsonc`, and `rig/flows/*.jsonc` with embedded schemas via `rig schema <config|pack|flow>`.
4. **Agent-Ergonomic CLI:** Compact piped output when `!isatty(stdout)`, `--json` everywhere, embedded `rig guide [topic]`, self-teaching errors with HATEOAS next-command footers, head+tail bounded stdout (`--full` override), and `<1s` `validate` / `doctor` / `sim probe`.

## Quick Start

```bash
go build -o ./bin/rig ./cmd/rig

./bin/rig guide
./bin/rig doctor
./bin/rig validate
./bin/rig schema pack
./bin/rig sim probe meta-graph GET /v25.0/me/accounts
./bin/rig sim --listen 127.0.0.1:18080
./bin/rig up
./bin/rig run
```

## Architecture

| Package | Purpose |
| --- | --- |
| `internal/jsonc` | Comment & trailing-comma stripping JSONC parser with line/col diagnostics |
| `internal/config` | Typed structs & strict JSON-pointer validation for `rig.jsonc`, packs, and flows |
| `schemas/` | Embedded JSON Schemas (`config.schema.json`, `pack.schema.json`, `flow.schema.json`) |
| `internal/pgproxy` | Wire-level `pgproto3/v2` Postgres proxy (Simple + Extended Query), TTL read cache with no write invalidation, `fresh_marker` bypass, `/_pg/stats` |
| `internal/sim` | Generic SQLite-backed HTTP/SSE/Webhook simulator + `/_sim/*` control plane (`reset`, `snapshot`, `restore`, `seed`, `fault`, `webhook`, `ledger`) |
| `packs/` | Embedded declarative packs: `stripe`, `resend`, `meta-graph`, `cf-analytics-engine` |
| `internal/runner` | Parallel `actors × flows` matrix runner with `<1ms` snapshot/restore isolation, `http`/`mcp`/`parity` steps, root-cause clustering, and 1-line repros |
| `internal/guide` | Offline embedded `rig guide [overview\|packs\|flows\|pg-proxy\|sim]` documentation |
| `cmd/rig` | CLI entrypoint (`up`, `run`, `sim`, `sim probe`, `validate`, `doctor`, `guide`, `schema`, `version`) |
