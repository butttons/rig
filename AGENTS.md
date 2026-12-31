# AGENTS.md

Repository guide for AI coding agents and contributors working in `rig` (`v0.11.0`).

## Overview

`rig` is a local-first, zero-network verification harness written in Go (`github.com/butttons/rig`). It combines a Hyperdrive-mimicking Postgres caching proxy, a SQLite CoW API/webhook simulator driven by pure-JSONC packs, a raw Go CDP browser pool with semantic locators and visual diffs, an optional `mote` mobile driver, OpenAPI drift checking, and offline HTML / Playwright `trace.zip` reporting.

## Package Map

| Path | Responsibility |
| --- | --- |
| `cmd/rig` | CLI entrypoint (`main.go`), subcommand dispatch (`doctor`, `validate`, `probe`, `pack sync`, `up`, `sim`, `run`, `report`, `diff`, `bless`, `guide`, `schema`, `version`), compact/JSON/bounded stdout & HATEOAS error formatting (`output.go`), and CLI tests (`main_test.go`). |
| `internal/jsonc` | Comment & trailing-comma stripping JSONC parser with line/col diagnostics. |
| `internal/config` | Typed config/pack/flow structs (`types.go`) and strict JSON-pointer validation (`validate.go`). |
| `schemas/` | Embedded JSON Schemas (`config.schema.json`, `pack.schema.json`, `flow.schema.json`) exposed via `rig schema`. |
| `internal/pgproxy` | Wire-level `pgproto3/v2` Postgres proxy (Simple + Extended Query), query classifier, TTL read cache with no write invalidation, `fresh_marker` bypass, `/_pg/stats`. |
| `internal/probe` | Deterministic simulator drift detection: `--offline` structural/schema checks, `--spec` OpenAPI 3.0/3.1 contract verification & `rig pack sync --from-openapi`, and `--live` read-only JSON key-shape/type comparison with zero PII/secret leakage. |
| `internal/sim` | Generic SQLite-backed HTTP/SSE/Webhook simulator (`engine.go`), template interpolation (`template.go`), JSON & `application/x-www-form-urlencoded` `request_schema` validation, HMAC/Stripe/Meta signers (`signer.go`), and `/_sim/*` control plane. |
| `internal/timeexpr` | Built-in relative date/time expression evaluator (`{{today}}`, `{{now_iso+2h}}`, `{{now_unix}}`, `@TZ` overrides, `RIG_NOW`, `RIG_TZ`). |
| `packs/` | Embedded declarative `.jsonc` packs (`stripe`, `resend`, `meta-graph`, `cf-analytics-engine`) loaded via `//go:embed`. |
| `internal/runner` | Parallel `actors x flows` matrix runner with `<1ms` snapshot/restore isolation, `serial` flow support, `http`/`mcp`/`parity`/`cdp`/`sim.*` steps, and root-cause clustering. |
| `internal/cdp` | Raw Go CDP client over RFC 6455 WebSocket, Chrome/Chromium discovery (`RIG_CHROME_BIN`), incognito `BrowserContext` pool, semantic/accessible locators (`role=`, `text=`, `label=`, `testid=`) with actionability auto-wait, `cdp.drag`, async screencast capture, and universal invariants (`no-console-error`, `no-5xx`, `no-external-request`, `no-network-error`, `no-horizontal-overflow`, `popovers-in-viewport`, `no-blank-screen`). |
| `internal/video` | Zero-overhead video/GIF encoding and suite stitching: parallel frame prep, cached title slates, `ffmpeg` stdin MJPEG-to-MP4 pipe (`h264_videotoolbox` on macOS with `libx264 -preset ultrafast` fallback, `+faststart`), pure-Go `image/gif` encoder, and mixed-viewport letterboxing. Default `--record` writes suite reel only (`--per-flow-videos` for individual clips). |
| `internal/driver` | Shared `UIDriver`, `BrowserDriver`, and `MobileDriver` interfaces decoupling `internal/runner` from browser and mobile backends. |
| `internal/mote` | Optional iOS/Android `MobileDriver` wrapping the `mote` CLI (`RIG_MOTE_BIN`) with `swipe`, `scroll`, `wait_for`, `dismiss_alert`, `button`, and `status_bar`. |
| `internal/visual` | Row-accelerated PNG diffing with `mask_regions`, baseline store, and self-contained `.rig/out/diff.html` filmstrip builder. |
| `internal/report` | Lean offline HTML visual diff report (`Side-by-Side`, `Swipe`, `Diff`, `Onion-Skin` + `rig bless` hint) and Playwright Trace Viewer `trace.zip` export (`--format playwright`). |
| `internal/guide` | Embedded offline guides served by `rig guide [topic]`. |

## Conventions for `v0.10.0` (Writing Packs & Flows)

When authoring or updating packs and flows (in this repo or in projects that use `rig`):

1. **Use relative date/time expressions — never hardcode dates.** Use `{{today}}`, `{{now_iso}}`, `{{now_iso+2h}}`, `{{now_unix}}`, and `@TZ` overrides (e.g., `{{today@UTC}}`). Pin the clock in deterministic tests with `RIG_NOW` (RFC3339) and `RIG_TZ` (IANA timezone, default UTC).
2. **Use semantic/accessible CDP locators — never brittle CSS classes.** Prefer `role=`, `text=`, `label=`, and `testid=` over utility classes or deep structural selectors. Rely on built-in actionability auto-wait on `cdp.click`, `cdp.fill`, and `cdp.drag` instead of fixed sleeps.
3. **Add strict `request_schema` on write routes.** Every mutating route (`POST`, `PUT`, `PATCH`) in a pack should declare `request_schema` so outbound request drift returns `422` immediately. Both `application/json` and `application/x-www-form-urlencoded` bodies are validated against `request_schema`.
4. **Verify against OpenAPI specs when available.** Run `rig probe --spec` in CI/local checks to catch pack-to-spec drift, and use `rig pack sync --from-openapi <spec.json> --name <pack> --out <path.jsonc>` when bootstrapping packs from `ts-rest` (`@ts-rest/open-api`), FastAPI, Hono, `utoipa`, or Zod-to-OpenAPI.
5. **Use `rig report` for human review and Playwright Trace Viewer for deep dives.** Run `rig report --open` for the lean offline visual diff viewer (`Side-by-Side`, `Swipe`, `Diff`, `Onion-Skin` + `rig bless` hint). Run `rig report --format playwright` to export `trace.zip` when you need full Playwright Trace Viewer inspection instead of building custom trace UIs.

## Hard Rules

1. **100% generic engine / zero PII:** Never commit personal domains, emails, usernames, company/org names, absolute home paths, hostnames, private repo names, or secrets in Go code, packs, schemas, tests, or docs. Third-party API behaviors belong exclusively in declarative `.jsonc` packs under `packs/`. Use generic examples only (`stripe`, `checkout`, `orders`, `example.com`).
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
./bin/rig probe --offline
./bin/rig sim probe stripe POST /v1/customers --body '{"email":"alice@example.com"}'
```

## Release Conventions

- Semantic version tags (`vX.Y.Z`) matching `const version = "..."` in `cmd/rig/main.go`.
- Release archives follow `rig_<os>_<arch>.tar.gz` containing the `rig` binary for `darwin`/`linux` and `amd64`/`arm64`.
- Keep `README.md`, `internal/guide/guide.go`, and `schemas/*.schema.json` synchronized before tagging a release.
