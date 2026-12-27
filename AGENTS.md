# AGENTS.md

Repository guide for AI coding agents and contributors working in `rig`.

## Overview

`rig` is a local-first, zero-network verification harness written in Go (`github.com/butttons/rig`). It combines a Hyperdrive-mimicking Postgres caching proxy, a SQLite CoW API/webhook simulator driven by pure-JSONC packs, a raw Go CDP browser pool with visual diff filmstrips, and an optional `mote` mobile driver.

## Package Map

| Path | Responsibility |
| --- | --- |
| `cmd/rig` | CLI entrypoint (`main.go`), subcommand dispatch, compact/JSON/bounded stdout & HATEOAS error formatting (`output.go`), and CLI tests (`main_test.go`). |
| `internal/jsonc` | Comment & trailing-comma stripping JSONC parser with line/col diagnostics. |
| `internal/config` | Typed config/pack/flow structs (`types.go`) and strict JSON-pointer validation (`validate.go`). |
| `schemas/` | Embedded JSON Schemas (`config.schema.json`, `pack.schema.json`, `flow.schema.json`) exposed via `rig schema`. |
| `internal/pgproxy` | Wire-level `pgproto3/v2` Postgres proxy (Simple + Extended Query), query classifier, TTL read cache with no write invalidation, `fresh_marker` bypass, `/_pg/stats`. |
| `internal/probe` | Deterministic simulator drift detection (`rig probe --offline` structural/schema checks and `--live` read-only JSON key-shape/type comparison with zero PII/secret leakage). |
| `internal/sim` | Generic SQLite-backed HTTP/SSE/Webhook simulator (`engine.go`), template interpolation (`template.go`), HMAC/Stripe/Meta signers (`signer.go`), and `/_sim/*` control plane. |
| `packs/` | Embedded declarative `.jsonc` packs (`stripe`, `resend`, `meta-graph`, `cf-analytics-engine`) loaded via `//go:embed`. |
| `internal/runner` | Parallel `actors x flows` matrix runner with `<1ms` snapshot/restore isolation, `serial` flow support, `http`/`mcp`/`parity`/`cdp`/`sim.*` steps, and root-cause clustering. |
| `internal/cdp` | Raw Go CDP client over RFC 6455 WebSocket, Chrome/Chromium discovery (`RIG_CHROME_BIN`), incognito `BrowserContext` pool, async screencast capture, and universal invariants (`no-console-error`, `no-5xx`, `no-external-request`, `no-network-error`, `no-horizontal-overflow`, `popovers-in-viewport`, `no-blank-screen`). |
| `internal/video` | Zero-overhead video/GIF encoding and suite stitching: parallel frame prep, cached title slates, `ffmpeg` stdin MJPEG-to-MP4 pipe (`h264_videotoolbox` on macOS with `libx264 -preset ultrafast` fallback, `+faststart`), pure-Go `image/gif` encoder, and mixed-viewport letterboxing. Default `--record` writes suite reel only (`--per-flow-videos` for individual clips). |
| `internal/driver` | Shared `UIDriver`, `BrowserDriver`, and `MobileDriver` interfaces decoupling `internal/runner` from browser and mobile backends. |
| `internal/mote` | Optional iOS/Android `MobileDriver` wrapping the `mote` CLI (`RIG_MOTE_BIN`) with `swipe`, `scroll`, `wait_for`, `dismiss_alert`, `button`, and `status_bar`. |
| `internal/visual` | Row-accelerated PNG diffing with `mask_regions`, baseline store, and self-contained `.rig/out/diff.html` filmstrip builder. |
| `internal/guide` | Embedded offline guides served by `rig guide [topic]`. |

## Hard Rules

1. **100% generic engine / zero PII:** Never commit personal domains, emails, usernames, company/org names, absolute home paths, hostnames, private repo names, or secrets in Go code, packs, schemas, tests, or docs. Third-party API behaviors belong exclusively in declarative `.jsonc` packs under `packs/`.
2. **Zero external network calls:** All simulators, proxies, webhooks, and tests must operate strictly over loopback (`127.0.0.1` / `localhost` / `::1`) or in-memory.
3. **JSONC + JSON Schema parity:** Keep `internal/config/types.go`, `internal/config/validate.go`, and `schemas/*.schema.json` in sync whenever adding or changing config, pack, or flow fields.
4. **Agent-ergonomic CLI contract:** Preserve compact piped output when `!isatty(stdout)`, `--json` support, head+tail bounding with `--full`, embedded `rig guide [topic]`, and self-teaching errors with `fix:` lines.
5. **No unapproved git mutations:** Never commit, push, tag, or merge unless explicitly requested.

## Test, Vet & Build Commands

```sh
# Vet all packages
go vet ./...

# Run full test suite with race detector
go test -race ./...

# Build binary
go build -o ./bin/rig ./cmd/rig

# Smoke test CLI self-checks
./bin/rig doctor
./bin/rig validate
./bin/rig sim probe meta-graph GET /v25.0/me/accounts
```

## Release Conventions

- Semantic version tags (`vX.Y.Z`) matching `const version = "..."` in `cmd/rig/main.go`.
- Release archives follow `rig_<os>_<arch>.tar.gz` containing the `rig` binary for `darwin`/`linux` and `amd64`/`arm64`.
- Keep `README.md`, `internal/guide/guide.go`, and `schemas/*.schema.json` synchronized before tagging a release.
