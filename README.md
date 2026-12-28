<p align="left">
  <img src="assets/icon.svg" alt="rig icon" width="72" height="72" />
</p>

# rig

[![Release](https://img.shields.io/github/v/release/butttons/rig?style=flat-square)](https://github.com/butttons/rig/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/license-MIT-blue?style=flat-square)](LICENSE)

Local-first, zero-network verification harness, Hyperdrive-mimicking Postgres caching proxy, SQLite CoW simulator with pure-JSONC API packs, raw Go CDP browser pool with visual diff filmstrip, and generic `mote` mobile driver.

Everything runs offline over loopback (`127.0.0.1` / `localhost` / `::1`) with zero Node/Playwright overhead and zero external API calls.

## Why rig

- **Catch stale-read-after-write bugs locally:** The wire-level `pgproto3/v2` Postgres proxy mimics Cloudflare Hyperdrive's TTL read cache (and intentionally never invalidates on writes), surfacing stale reads before they hit production.
- **Zero-network third-party API simulation:** Pure declarative `.jsonc` packs backed by SQLite copy-on-write snapshots give you `<1ms` reset/snapshot/restore isolation across parallel test runs, plus HMAC/Stripe/Meta webhook signing and named fault injection.
- **Fast browser & mobile visual verification:** Raw Go CDP over RFC 6455 WebSocket runs parallel incognito `BrowserContext`s with automatic layout/runtime invariants and generates a self-contained HTML filmstrip showing only changed or failing frames. Switch `"driver": "mote"` to reuse the same flows (`cdp.*`, `ui.*`, and `mote.*` verbs including `swipe`, `scroll`, `wait_for`, `dismiss_alert`, `button`, and `status_bar`) against iOS and Android simulators, with optional `mask_regions` on screenshot steps to mask live maps, video players, or WebGL canvases during pixel diffing.
- **Built for coding agents:** Compact piped output when `!isatty(stdout)`, `--json` everywhere, embedded offline `rig guide [topic]`, JSON Schemas via `rig schema`, self-teaching errors with HATEOAS next-command footers, and head+tail bounded stdout (`--full` override).

## Install

### Pre-built binaries (GitHub Releases)

```sh
os=$(uname -s | tr 'A-Z' 'a-z')                          # darwin or linux
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
curl -fsSLO "https://github.com/butttons/rig/releases/latest/download/rig_${os}_${arch}.tar.gz"

mkdir -p ~/.local/bin
tar -xzf "rig_${os}_${arch}.tar.gz" rig
install -m 0755 rig ~/.local/bin/rig
export PATH="$HOME/.local/bin:$PATH"          # add to ~/.zshrc or ~/.bashrc
rig version
```

### `go install`

Requires Go `1.27+`:

```sh
go install github.com/butttons/rig/cmd/rig@latest
```

### Build from source

```sh
git clone https://github.com/butttons/rig.git
cd rig
go build -o ./bin/rig ./cmd/rig
install -m 0755 ./bin/rig ~/.local/bin/rig
rig version
```

## Quickstart

Create a minimal `rig.jsonc` in your project root:

```jsonc
{
  "$schema": "https://raw.githubusercontent.com/butttons/rig/main/schemas/config.schema.json",
  "project": "my-app",
  "sim": {
    "listen": "127.0.0.1:18080",
    "packs": ["stripe", "resend"]
  },
  "pg_proxy": {
    "enabled": true,
    "listen": "127.0.0.1:15432",
    "upstream": "127.0.0.1:5432",
    "read_cache_ttl": "60s",
    "fresh_marker": "now() is not null"
  },
  "flows_dir": "rig/flows"
}
```

Then validate, start the local stack, run flows, and inspect/bless visual diffs:

```sh
rig doctor                                        # <1s environment & config check
rig validate                                      # validate rig.jsonc, packs, and flows
rig up                                            # start simulator + optional pg-proxy
rig run                                           # run parallel actors x flows matrix
rig diff --open                                   # inspect visual diffs & filmstrip HTML
rig bless                                         # promote .rig/out/actual -> rig/baselines
```

## Built-in Packs

Embedded offline via `//go:embed` and overridable with local files in `./rig/packs/*.jsonc`:

| Pack | What it simulates |
| --- | --- |
| `stripe` | Customers, subscriptions CRUD/cancel, checkout, portal, `Stripe-Signature` signer, `fail-next-cancel` fault |
| `resend` | `POST /emails` stored in SQLite table & outbound call ledger, rate-limit fault |
| `meta-graph` | FB Pages / IG Business Accounts, OAuth, `subscribed_apps`, menus/ice breakers, media/stories, messages, `X-Hub-Signature-256` signer, `expire-token`/`rate-limit`/`invalid-attachment` faults |
| `cf-analytics-engine` | `POST /client/v4/accounts/:accountId/analytics_engine/sql` returning seeded rows |

Probe any pack in-process in under a second without starting a server:

```sh
rig sim probe meta-graph GET /v25.0/me/accounts
rig sim probe stripe POST /v1/customers --body '{"email":"alice@example.com"}'
```

Every pack is composed from 5 generic primitives: `tables`, `routes` (`select`, `insert`, `update`, `delete`, `static`, `sse`), `signers` (`hmac-sha256`, `stripe`, `meta`), `faults` (once / count / persistent), and JSON Schema validation (`rig schema pack`).

## CLI Command Reference

```text
rig doctor [flags]                  Fast <1s environment & config preflight
rig validate [flags]                Validate rig.jsonc, packs, and flows
rig probe [--offline|--live] [flags] Detect structural or live upstream API drift (read-only)
rig up [flags]                      Start simulator + optional pg-proxy
rig sim [flags]                     Start standalone stateful HTTP/SSE/webhook simulator
rig sim probe <pack> <METHOD> <p>   In-process pack probe (no server required)
rig run [flags]                     Run parallel actors x flows matrix
rig diff [flags]                    Summarize visual diffs (--open for diff.html filmstrip)
rig bless [filter] [flags]          Promote .rig/out/actual/*.png -> rig/baselines/
rig guide [topic]                   Offline embedded cheat sheets
rig schema <config|pack|flow>       Print embedded JSON Schema
rig version [--json]                Print version, Go version, OS, and arch
```

Common flags:

- `--config <path>` — Path to `rig.jsonc` (default: `rig.jsonc`)
- `--listen <addr>` — Simulator listen address (for `rig sim`)
- `--packs-dir <dir>` — Local override packs directory (for `rig sim`)
- `--flow <id>` / `--actor <name>` / `--concurrency <n>` — Filter or tune `rig run`
- `--record <auto|mp4|gif>` — Record browser flows (`cdp.*` / `ui.*`) via async screencast into a single stitched `.rig/out/videos/suite.<ext>` reel (bare `--record` = `auto`; env `RIG_RECORD`; zero overhead when unset)
- `--per-flow-videos` — Also encode individual `.rig/out/videos/<flow>--<actor>.<ext>` clips when stitching (default: `false`)
- `--no-stitch` — Disable automatic stitched `suite.<ext>` reel when `--record` is enabled (emits per-flow clips instead)
- `--slowmo <ms>` — Optional per-step delay for UI/CDP steps during `rig run` (default: `0`)
- `--dir <dir>` / `--open` — Visual output directory (default `.rig/out`) and open `diff.html` (`rig diff`)
- `--out <dir>` / `--baselines <dir>` — Source and destination directories (`rig bless`)
- `--json` — Full structured JSON output
- `--full` — Disable head+tail stdout bounding

### Simulator Control Plane (`/_sim/*`)

| Endpoint | Purpose |
| --- | --- |
| `POST /_sim/reset` | Reset all tables to initial seeds, clear faults & ledger |
| `POST /_sim/snapshot` | Capture in-memory snapshot (`{"snapshot_id": "snap_1"}`) |
| `POST /_sim/restore` | Restore snapshot in `<1ms` |
| `POST /_sim/seed` | Insert or replace rows in a pack table |
| `POST /_sim/fault` | Activate or clear a named fault |
| `POST /_sim/webhook` | Sign and POST a local loopback webhook payload |
| `GET /_sim/ledger` | Inspect outbound calls (`?pack=&method=&path=`) |
| `GET /_sim/packs` | List loaded packs and faults |

Use `X-Rig-Namespace: <ns>` to isolate simulator state, faults, and ledger per namespace.

## Agent Ergonomics

`rig` is designed for both humans and autonomous coding agents:

- **Offline guides:** `rig guide [overview|packs|flows|cdp|mote|pg-proxy|sim]` prints embedded documentation with no network access.
- **Embedded schemas:** `rig schema <config|pack|flow>` emits full JSON Schemas for editor completion and strict validation.
- **Compact piped output + `--json`:** Automatically switches to terse output when stdout is not a TTY; pass `--json` for machine-readable reports.
- **Bounded stdout:** Head+tail line truncation protects agent context windows by default; pass `--full` to disable.
- **Self-teaching errors:** Failures print exact runnable fix commands (`fix: ...`) to stderr.
- **Universal browser invariants:** `cdp.visit` and `cdp.check_invariants` automatically check `no-console-error`, `no-5xx`, `no-external-request`, `no-network-error`, `no-horizontal-overflow`, `popovers-in-viewport`, and `no-blank-screen` (opt out per step via `ignore_invariants`).
- **Race-free network synchronization:** `cdp.wait_for_response` matches buffered and in-flight `Network.responseReceived` + `Network.loadingFinished` events by `url_pattern` (glob or substring), optional `method`, and `status` so assertions run strictly post-hydration.

## Architecture

| Package | Responsibility |
| --- | --- |
| `cmd/rig` | CLI entrypoint (`up`, `run`, `sim`, `validate`, `doctor`, `diff`, `bless`, `guide`, `schema`, `version`) and output bounding |
| `internal/jsonc` | Comment & trailing-comma stripping JSONC parser with line/col diagnostics |
| `internal/config` | Typed structs and strict JSON-pointer validation for `rig.jsonc`, packs, and flows |
| `schemas/` | Embedded JSON Schemas (`config.schema.json`, `pack.schema.json`, `flow.schema.json`) |
| `internal/pgproxy` | Wire-level `pgproto3/v2` Postgres proxy (Simple + Extended Query), TTL read cache with no write invalidation, `fresh_marker` bypass, `/_pg/stats` |
| `internal/sim` | SQLite-backed HTTP/SSE/Webhook simulator, CoW snapshots, HMAC/Stripe/Meta signers, and `/_sim/*` control plane |
| `packs/` | Embedded declarative `.jsonc` packs (`stripe`, `resend`, `meta-graph`, `cf-analytics-engine`) |
| `internal/runner` | Parallel `actors x flows` matrix runner with `<1ms` snapshot/restore isolation, `http`/`mcp`/`parity`/`cdp`/`sim.*` steps, and root-cause clustering |
| `internal/cdp` | Raw Go CDP client over RFC 6455 WebSocket with incognito `BrowserContext` isolation, async screencast recording, and Chrome discovery (`RIG_CHROME_BIN`) |
| `internal/video` | Zero-temp-file MJPEG-to-MP4 (`ffmpeg` stdin pipe, `h264_videotoolbox` on macOS with `libx264 -preset ultrafast` fallback), pure-Go animated GIF encoder, parallel frame prep, cached title slates, and mixed-viewport suite reel stitching |
| `internal/driver` | Shared `UIDriver` interface implemented by `internal/cdp` and `internal/mote` |
| `internal/mote` | Optional mobile simulator driver shelling out to `mote` (`RIG_MOTE_BIN`, `MOTE_SESSION`, `RIG_MOTE_DEVICE`) for iOS & Android |
| `internal/visual` | PNG diffing, baseline store, and self-contained `.rig/out/diff.html` filmstrip generator |
| `internal/guide` | Offline embedded documentation for `rig guide [topic]` |

## Development

```sh
go vet ./...
go test -race ./...
go build -o ./bin/rig ./cmd/rig
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) for contributor guidelines and repository conventions.

## License

[MIT](LICENSE)
