<p align="left">
  <img src="assets/icon.svg" alt="rig icon" width="72" height="72" />
</p>

# rig

[![Release](https://img.shields.io/github/v/release/butttons/rig?style=flat-square)](https://github.com/butttons/rig/releases/latest)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/license-MIT-blue?style=flat-square)](LICENSE)

A local-first, zero-network verification harness for coding agents and the humans reviewing their work.

Everything runs offline over loopback (`127.0.0.1` / `localhost` / `::1`): no Node runtime required for tests, no flaky live sandboxes, and no external API calls.

## Why `rig` exists

Agents already write the code, so with the right tooling they can write and maintain black-box mocks for any dependency too.
`rig` runs those tests offline and gives humans quick visual proof (`rig report`) — or a Playwright `trace.zip` when you want to dig deeper.

## How it works

`rig` is four small pieces sharing one config (`rig.jsonc`):

1. **`rig sim` — Stateful black-box API simulator.** Pure declarative `.jsonc` packs backed by SQLite copy-on-write snapshots (`<1ms` reset/snapshot/restore). Supports JSON and `application/x-www-form-urlencoded` `request_schema` validation (returning `422` on outbound drift), HMAC/Stripe/Meta webhook signing, named fault injection, and a `/_sim/*` control plane.
2. **`rig run` — Declarative JSONC flow runner.** Runs parallel `actors x flows` across HTTP, MCP, parity checks, raw Go CDP browser automation, native mobile via [`mote`](https://github.com/butttons/mote), and visual baseline diffs — plus an optional Postgres caching proxy (`pg_proxy`) that mimics Hyperdrive's TTL read cache without write invalidation.
3. **`rig probe` — Drift detection.** Three modes: `--offline` (structural/schema checks), `--spec` (OpenAPI 3.0/3.1 contract verification), and `--live` (read-only JSON key-shape/type comparison against a real sandbox with no PII/secret leakage).
4. **`rig report` — Visual proof & trace export.** Generates a lean offline HTML visual diff viewer (`Side-by-Side`, `Swipe`, `Diff`, `Onion-Skin`, with a copyable `rig bless` hint), and exports `trace.zip` via `--format playwright` so you can open runs directly in Playwright Trace Viewer.

## What's new in `v0.11.0`

- **Zero-code-change HTTPS MITM proxy (`rig sim --proxy`):** Declare upstream `"hosts": ["api.stripe.com"]` on any pack and run `rig sim --proxy` (or `rig up --proxy`). `rig` generates an ephemeral in-memory ECDSA P-256 CA (writing only the public `.rig/ca.pem` cert to disk), terminates TLS locally for declared pack hosts, and rejects all unknown hosts with `403` (zero external network). Boot Node 24+, Go, Rust, or Python with `HTTPS_PROXY`, `NODE_USE_ENV_PROXY=1`, `NODE_EXTRA_CA_CERTS=.rig/ca.pem`, and `SSL_CERT_FILE=.rig/ca.pem` — no `*_BASE_URL` product-code overrides needed. *(Caveat: Cloudflare Workers `workerd` isolates ignore `HTTPS_PROXY`, so CF Workers keep `*_BASE_URL`.)*
- **Built-in relative date/time expressions:** Use `{{today}}`, `{{now_iso+2h}}`, `{{now_unix}}`, `@TZ` timezone overrides (e.g., `{{today@UTC}}`), and `RIG_NOW` to pin the clock deterministically instead of hardcoding dates that rot.
- **Semantic/accessible CDP locators + `cdp.drag`:** Target elements with `role=`, `text=`, `label=`, and `testid=` instead of brittle CSS classes. `cdp.click`, `cdp.fill`, and `cdp.drag` wait automatically for actionability before interacting.
- **`rig report` & Playwright Trace Viewer export:** Lean offline visual diff viewer (`Side-by-Side`, `Swipe`, `Diff`, `Onion-Skin` modes + `rig bless` hint) and `rig report --format playwright` to emit `trace.zip` for full Playwright Trace Viewer inspection.
- **OpenAPI contract sync:** `rig probe --spec` verifies packs against OpenAPI 3.0/3.1 specs, and `rig pack sync --from-openapi` scaffolds packs directly from OpenAPI output — works cleanly with `ts-rest` (`@ts-rest/open-api`), FastAPI, Hono, `utoipa`, or Zod-to-OpenAPI.
- **Form-urlencoded `request_schema` validation:** Routes that accept `application/x-www-form-urlencoded` bodies (like `stripe`) validate parsed key/value pairs (single string or multi-value array) against `request_schema` instead of rejecting non-JSON payloads.

## Honest comparison

| Capability | `rig` | Playwright | MSW / WireMock + Jest / Vitest |
| --- | --- | --- | --- |
| **Agent experience (AX)** | Built for agents: compact piped output, `--json`, offline `rig guide`, JSON Schemas, bounded stdout, `fix:` error hints | Requires writing/maintaining TypeScript/Python imperative specs; verbose failure logs unless heavily customized | General-purpose test runners; agents must wire fixtures, mock lifecycles, and assertions by hand |
| **Developer experience (DX)** | Single Go binary, fast offline validation, zero Node dependency for HTTP/sim flows | Best-in-class interactive debugging (`--ui`, codegen, Trace Viewer) and IDE tooling | Familiar ecosystems and rich assertion libraries |
| **3rd-party simulation** | Stateful SQLite CoW packs (`<1ms` snapshot/restore), webhook signing, faults, strict `request_schema` 422s, `rig probe --spec`/`--live` | Route interception only (stateless mocks unless you build your own store) | WireMock is stateful-ish/heavy; MSW is stateless JS handlers unless you maintain custom in-memory state |
| **Visual diffs** | Built-in baselines, `mask_regions`, lean offline `rig report` (Side-by-Side, Swipe, Diff, Onion-Skin), `rig bless` | Built-in `toHaveScreenshot` (good, coupled to browser test runner) | Requires extra plugins or external SaaS |
| **Browser debugging** | Raw Go CDP + automatic runtime/layout invariants; exports `trace.zip` for Playwright Trace Viewer | Native `--ui`, step-through debugger, Trace Viewer, full Shadow DOM / iframe / download ergonomics | Not a browser runner |
| **Dynamic test logic** | Declarative JSONC only (intentionally limited) | Full Turing-complete TypeScript/Python/Java/.NET | Full Turing-complete JS/TS |

## Caveats & when NOT to use `rig`

1. **Black-box mocks can drift from real APIs.** A passing simulator only proves your app agrees with your pack. Guard against drift with strict `request_schema` on write routes, `rig probe --spec` when an OpenAPI spec exists, and scheduled `rig probe --live` checks against a real sandbox.
2. **Playwright is still better for complex browser work.** If you need intricate imperative browser logic, deep shadow DOM or cross-origin iframe gymnastics, or interactive human `--ui` debugging, use Playwright directly. `rig` intentionally exports `trace.zip` so it can reuse Playwright's Trace Viewer instead of reinventing it.
3. **Declarative JSONC is a trade-off.** It intentionally gives up Turing-complete test code in exchange for agent reliability, schema validation, and instant offline checks. If a test needs complex branching, loops, or computation, put it in your unit/integration test runner.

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

## Adopt with a coding agent

Copy-paste this prompt into your coding agent (Claude Code, Codex, Gemini, etc.) to adopt `rig` or migrate an existing Playwright suite:

```text
Adopt `rig` (https://github.com/butttons/rig) in this repo for local-first, zero-network E2E and visual verification — migrating existing Playwright specs where `rig` fits and keeping Playwright only where imperative browser logic is genuinely needed.

1. Check `rig version` (install from GitHub Releases if missing), then read `rig guide` and `rig schema config|pack|flow` before writing any files.
2. Audit external API dependencies and existing Playwright tests in this repo.
3. Create `rig.jsonc`, declarative simulator packs (`rig/packs/*.jsonc`) with `"hosts"` and strict `request_schema` on write routes (or `rig pack sync --from-openapi` if an OpenAPI/ts-rest spec exists), and flows (`rig/flows/*.jsonc`) using relative dates (`{{today}}`, `{{now_iso}}`) and semantic CDP locators (`role=`, `text=`, `label=`, `testid=`). For Node/Go/Rust/Python services, prefer `rig sim --proxy` (`HTTPS_PROXY` + `NODE_USE_ENV_PROXY=1` + `NODE_EXTRA_CA_CERTS=.rig/ca.pem` + `SSL_CERT_FILE=.rig/ca.pem`) for zero product-code changes; for runtimes that ignore `HTTPS_PROXY` (e.g. Cloudflare `workerd`), use minimal optional `*_BASE_URL` env overrides only (no `if (test)` branches).
4. Wire a single local/CI verification script that boots the real local app stack + ephemeral DB/auth fixtures against `rig sim` (do NOT silently fall back to simulator-only flows), runs `rig validate && rig probe --offline && rig run`, generates `rig report` + `rig report --format playwright`, and cleans up all child processes/ports on exit.
5. Run the full suite end-to-end (including migrated browser/CDP flows) until 100% green, then summarize what migrated cleanly vs. any Playwright specs left behind and why.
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
rig report --open                                 # lean offline visual diff report
rig report --format playwright                    # export trace.zip for Playwright Trace Viewer
rig bless                                         # promote .rig/out/actual -> rig/baselines
```

## Built-in packs

Embedded offline via `//go:embed` and overridable with local files in `./rig/packs/*.jsonc`:

| Pack | What it simulates |
| --- | --- |
| `stripe` | Customers, subscriptions CRUD/cancel, checkout, portal, `Stripe-Signature` signer, `fail-next-cancel` fault |
| `resend` | `POST /emails` stored in SQLite table & outbound call ledger, rate-limit fault |
| `meta-graph` | Pages / IG accounts, OAuth, `subscribed_apps`, menus/ice breakers, media/stories, messages, `X-Hub-Signature-256` signer, `expire-token`/`rate-limit`/`invalid-attachment` faults |
| `cf-analytics-engine` | `POST /client/v4/accounts/:accountId/analytics_engine/sql` returning seeded rows |

Probe a pack in-process without starting a server:

```sh
rig sim probe stripe POST /v1/customers --body '{"email":"alice@example.com"}'
rig sim probe orders POST /v1/orders --body '{"customer_id":"cus_1","amount":500}'
```

Or generate a pack directly from an OpenAPI 3.0/3.1 spec:

```sh
rig pack sync --from-openapi openapi.json --name orders --out rig/packs/orders.jsonc
rig probe --spec
```

Every pack is built from 5 primitives: `tables`, `routes` (`select`, `insert`, `update`, `delete`, `static`, `sse`), `signers` (`hmac-sha256`, `stripe`, `meta`), `faults` (once / count / persistent), and JSON Schema validation (`rig schema pack`).

## CLI reference

```text
rig doctor [flags]                              Fast <1s environment & config preflight
rig validate [flags]                            Validate rig.jsonc, packs, and flows
rig probe [--offline | --spec | --live] [flags] Detect structural, OpenAPI, or live API drift
rig pack sync --from-openapi <spec> ...         Generate a pack from OpenAPI 3.0/3.1
rig up [flags]                                  Start simulator + optional pg-proxy
rig sim [flags]                                 Start standalone stateful HTTP/SSE/webhook simulator
rig sim probe <pack> <METHOD> <path>            In-process pack probe (no server required)
rig run [flags]                                 Run parallel actors x flows matrix
rig report [--in ...] [--format playwright]     Generate offline HTML report or trace.zip
rig diff [flags]                                Summarize visual diffs (--open for diff.html filmstrip)
rig bless [filter] [flags]                      Promote .rig/out/actual/*.png -> rig/baselines/
rig guide [topic]                               Offline embedded cheat sheets
rig schema <config|pack|flow>                   Print embedded JSON Schema
rig version [--json]                            Print version, Go version, OS, and arch
```

Common flags:

- `--config <path>` — Path to `rig.jsonc` (default: `rig.jsonc`)
- `--listen <addr>` / `--packs-dir <dir>` — Simulator listen address and local override directory (`rig sim`)
- `--flow <id>` / `--actor <name>` / `--concurrency <n>` — Filter or tune `rig run`
- `--record <auto|mp4|gif>` — Record browser flows (`cdp.*` / `ui.*`) into a stitched `.rig/out/videos/suite.<ext>` reel (env `RIG_RECORD`; zero overhead when unset)
- `--per-flow-videos` / `--no-stitch` — Emit individual flow clips instead of (or alongside) the suite reel
- `--slowmo <ms>` — Per-step delay for UI/CDP steps during `rig run`
- `--json` / `--full` — Machine-readable JSON output; disable head+tail stdout bounding

### Simulator control plane (`/_sim/*`)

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

Pass `X-Rig-Namespace: <ns>` to isolate simulator state, faults, and ledger per namespace.

## Architecture

| Package | Responsibility |
| --- | --- |
| `cmd/rig` | CLI entrypoint, subcommands, compact/JSON/bounded stdout, and `fix:` error formatting |
| `internal/jsonc` | Comment & trailing-comma stripping JSONC parser with line/col diagnostics |
| `internal/config` | Typed structs and strict JSON-pointer validation for `rig.jsonc`, packs, and flows |
| `schemas/` | Embedded JSON Schemas (`config.schema.json`, `pack.schema.json`, `flow.schema.json`) |
| `internal/pgproxy` | Wire-level `pgproto3/v2` Postgres proxy (Simple + Extended Query), TTL read cache without write invalidation, `fresh_marker` bypass, `/_pg/stats` |
| `internal/probe` | Drift detection (`--offline`, `--spec` OpenAPI contract sync/verify, `--live` read-only shape diff) |
| `internal/sim` | SQLite-backed HTTP/SSE/Webhook simulator, CoW snapshots, JSON & form-urlencoded `request_schema` checks, signers, and `/_sim/*` control plane |
| `internal/timeexpr` | Deterministic relative date/time expressions (`{{today}}`, `{{now_iso+2h}}`, `{{now_unix}}`, `@TZ`, `RIG_NOW`) |
| `packs/` | Embedded declarative `.jsonc` packs (`stripe`, `resend`, `meta-graph`, `cf-analytics-engine`) |
| `internal/runner` | Parallel `actors x flows` matrix runner with `<1ms` snapshot/restore isolation, `serial` flows, `http`/`mcp`/`parity`/`cdp`/`sim.*` steps, and root-cause clustering |
| `internal/cdp` | Raw Go CDP client over RFC 6455 WebSocket, semantic locators (`role=`, `text=`, `label=`, `testid=`), actionability auto-wait, `cdp.drag`, invariants, and screencast capture |
| `internal/driver` | Shared `UIDriver` / `BrowserDriver` / `MobileDriver` interfaces |
| `internal/mote` | Optional mobile simulator driver wrapping `mote` (`RIG_MOTE_BIN`, `MOTE_SESSION`, `RIG_MOTE_DEVICE`) |
| `internal/video` | MJPEG-to-MP4 (`ffmpeg` stdin pipe, `h264_videotoolbox` / `libx264`) and pure-Go GIF suite stitching |
| `internal/visual` | PNG diffing with `mask_regions`, baseline store, and `.rig/out/diff.html` filmstrip builder |
| `internal/report` | Lean offline HTML visual diff report and Playwright `trace.zip` exporter |
| `internal/guide` | Embedded offline documentation for `rig guide [topic]` |

## Development

```sh
go vet ./...
go test -race ./...
go build -o ./bin/rig ./cmd/rig
```

See [CONTRIBUTING.md](CONTRIBUTING.md) and [AGENTS.md](AGENTS.md) for contributor guidelines and repository conventions.

## License

[MIT](LICENSE)
