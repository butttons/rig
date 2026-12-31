package guide

import (
	"fmt"
	"sort"
	"strings"
)

var topics = map[string]string{
	"overview": `# rig — Local-First Verification & API Simulation Harness

Core Laws:
  1. 100% Generic Engine: third-party APIs are pure declarative .jsonc packs.
  2. Zero External Network Calls: every simulator, proxy, and webhook is loopback-only.
  3. JSONC + JSON Schema Everywhere: rig.jsonc, packs/*.jsonc, rig/flows/*.jsonc.

Quick Start:
  rig doctor                                        # <1s local environment & config check
  rig validate                                      # validate rig.jsonc, packs, and flows
  rig probe [--offline | --spec | --live] [--json]  # detect simulator pack, OpenAPI spec, or live API drift
  rig pack sync --from-openapi <spec.json> --name <pack> --out <path.jsonc> # generate pack from OpenAPI 3.0/3.1
  rig sim probe meta-graph GET /v25.0/me/accounts   # <1s in-process pack probe
  rig sim --listen 127.0.0.1:18080                  # start stateful HTTP/SSE/webhook simulator
  rig up                                            # start simulator + optional pg-proxy
  rig run --flow <id> --actor <actor>               # run parallel actor x flow matrix
  rig run --record auto [--no-stitch] [--slowmo 150] # record CDP flows + stitched suite reel
  rig report [--in .rig/out] [--format html|playwright] [--out <path>] [--open] # visual diff HTML or trace.zip
  rig diff [--open]                                 # inspect visual diffs & filmstrip HTML
  rig bless [filter]                                # promote .rig/out/actual -> rig/baselines

Extensions (rig-ext-*):
  Declare optional external extension plugins under "extensions" in rig.jsonc.
  Reference extension: rig-ext-pgproxy (wraps internal/pgproxy via stdio + loopback control).
  Flows can invoke extension verbs with step kind "ext.<name>.<verb>".

Topics:
  rig guide overview | packs | flows | cdp | mote | pg-proxy | sim | probe
  rig schema config  | pack  | flow`,

	"packs": `# rig packs — Pure-JSONC Declarative API Simulators

Built-in embedded packs (available offline, overridable via ./rig/packs/*.jsonc):
  - stripe              hosts: [api.stripe.com] — Customers, subscriptions CRUD/cancel, checkout, portal, Stripe-Signature signer, fail-next-cancel fault
  - resend              hosts: [api.resend.com] — POST /emails stored in SQLite table & ledger, rate-limit fault
  - meta-graph          hosts: [graph.facebook.com, graph.instagram.com] — FB Pages <-> IG Business Accounts, OAuth, subscribed_apps, menus/ice breakers, media/stories, messages, X-Hub-Signature-256 signer, expire-token/rate-limit/invalid-attachment faults
  - cf-analytics-engine hosts: [api.cloudflare.com] — POST /client/v4/accounts/:accountId/analytics_engine/sql returning seeded rows

Upstream Hostnames (MITM Proxy Interception):
  - Optional "hosts": ["api.example.com"] declares which upstream hostnames a pack intercepts
    when running rig sim --proxy or rig up --proxy.
  - Hostnames must be lowercase bare hostnames (no scheme, port, path, or whitespace).
  - Duplicate hostname claims across packs are rejected by rig validate and proxy startup.

5 Generic Primitives:
  1. tables   SQLite DDL + seed rows (TEXT, INTEGER, REAL, BOOLEAN, JSON)
  2. routes   select | insert | update | delete | static | sse
              Templates: {{params.*}}, {{query.*}}, {{body.*}}, {{headers.*}}, {{row.*}}, {{rows}}, {{uuid}}, {{now}}, {{unix}}
              Date/time: {{today}}, {{now_iso}}, {{now_unix}}, {{now_ms}} (offsets: ms/s/m/h/d/w, optional @<IANA_TZ>)
  3. signers  hmac-sha256 | stripe (t=<ts>,v1=<hex>) | meta (sha256=<hex>)
  4. faults   Named stateful/transient fault recipes (once / count / persistent)
  5. schema   Run 'rig schema pack' for the full JSON Schema

OpenAPI Spec Contract & Strict Request Validation:
  - "spec": { "source": "openapi.json", "sha256": "<optional-64-hex>" }
  - Route "request_schema": strictly validated in rig sim (returns 422 rig_request_schema_violation on mismatch)
  - Route "response_schema": validated during rig probe --offline / --spec / --live
  - "record_ledger": defaults to true and records all matching requests, including 422 schema rejections

Generate a pack from OpenAPI 3.0 / 3.1 JSON (zero drift):
  rig pack sync --from-openapi openapi.json --name my-api --out rig/packs/my-api.jsonc
  (alias: rig pack generate)

Next:
  rig sim probe stripe GET /v1/customers
  rig sim probe meta-graph GET /v25.0/me/accounts
  rig probe --spec
  rig schema pack`,

	"probe": `# rig probe — Deterministic Simulator Drift Detection

Usage:
  rig probe [--config rig.jsonc] [--offline | --spec | --live] [--json] [--full]

Modes:
  --offline (default)  Zero-network structural validation of all configured packs:
                       JSONC/schema checks, duplicate route detection, response/fault
                       JSON serializability, in-memory SQLite DDL/seed compilation,
                       route response_schema validation, and automatic OpenAPI spec
                       verification for packs with a local spec.source.
  --spec               Offline OpenAPI 3.0 / 3.1 contract verification for packs
                       declaring spec.source: verifies optional spec.sha256, matches
                       all routes (:param/{param}), validates simulated responses for
                       GET/POST/PUT/PATCH/DELETE against 2xx application/json schemas,
                       and checks request_schema compatibility.
                       Drift kinds: spec_hash_mismatch, missing_in_spec, missing_key,
                       type_mismatch, schema_violation.
  --live               Executes configured read-only GET probes (from rig.jsonc
                       probes[] or pack route probe blocks) against live upstream
                       endpoints and compares HTTP status class, Content-Type, and
                       recursive JSON key-shape/types against simulated pack responses.

Safety & Privacy Guarantees:
  - Read-only enforcement: only GET probes are permitted (non-GET is rejected).
  - Secret expansion: headers and URLs support ${ENV_VAR} expansion at runtime.
  - Zero PII / zero secret leakage: reports ONLY JSON paths (e.g. $.data[].id),
    JSON types (string/number/boolean/array/object/null), status classes (2xx),
    and media types — never raw response values or secret header values.

Example rig.jsonc probe entry:
  "probes": [
    {
      "name": "stripe-customers",
      "method": "GET",
      "url": "https://api.stripe.com/v1/customers?limit=1",
      "headers": { "Authorization": "Bearer ${STRIPE_SECRET_KEY}" },
      "pack": "stripe",
      "route": "/v1/customers"
    }
  ]

Next:
  rig probe --offline --json
  rig probe --live --json
  rig schema config`,

	"flows": `# rig flows — Parallel Actor x Flow Matrix Runner

Flows live in rig/flows/*.jsonc (configurable via flows_dir in rig.jsonc).
Each (flow, actor) pair executes in parallel with <1ms isolated simulator snapshot/restore.
Set "serial": true on a flow to run its actors serially (concurrency=1 for that flow, using the default shared simulator namespace) while other flows continue fanning out in parallel.

Step Kinds:
  - sim.seed           Insert/replace rows in a pack table
  - sim.fault          Activate or clear a named pack fault
  - sim.webhook        Sign & POST a local loopback webhook payload
  - sim.assert_ledger  Assert outbound simulator call counts (min_count / exact_count)
  - http               Call an HTTP surface with status/header/JSON/contains assertions
  - mcp                Call a JSON-RPC 2.0 MCP tools/call surface with allow/deny assertions
  - parity             Assert two surfaces (e.g. api & mcp) return matching allow/deny outcomes
  - cdp.visit          Navigate in isolated incognito BrowserContext + check universal invariants
  - cdp.click          Click element matching CSS selector
  - cdp.fill           Fill input/textarea value and fire input/change events
  - cdp.press_key      Dispatch rawKeyDown + keyUp (optional selector focus + modifiers)
  - cdp.upload_file    Set files on <input type="file"> (resolved relative to flow/config dir)
  - cdp.emulate_media  Emulate reduced_motion, color_scheme, and/or media (screen|print)
  - cdp.hover          Move mouse to element center via getBoundingClientRect()
  - cdp.drag           Drag element center by (dx, dy) across interpolated steps & duration_ms
  - cdp.select_option  Select <select> option by value or text and fire input+change
  - cdp.wait_for       Poll until selector/text is visible, hidden, or attached
  - cdp.wait_for_response Wait for matching network response (buffered + in-flight) to finish
  - cdp.assert_text    Assert element textContent (contains and/or equals)
  - cdp.assert_url     Assert window.location.href (contains and/or equals)
  - cdp.eval           Evaluate JS (awaitPromise + returnByValue) with optional equals/contains
  - cdp.set_storage    Seed local_storage, session_storage, and cookies via CDP
  - cdp.expect_visible Assert CSS selector is rendered and visible
  - cdp.check_invariants Run layout & runtime invariants on current page
  - cdp.screenshot     Capture PNG, diff against rig/baselines/<flow>/<state>.png (supports masks / mask_regions)
  - mote.* / ui.*      Mobile & driver-agnostic aliases: visit, click, fill, expect_visible,
                       check_invariants, screenshot, swipe, scroll, wait_for, dismiss_alert, button, status_bar

Actor Templates:
  {{actor.name}}, {{actor.plan}}, {{actor.role}}, {{actor.tenant}}, {{actor.token}}, {{actor.vars.<key>}}

Relative Date/Time Templates (packs, seeds, webhooks, flows, expectations):
  {{today}} / {{today+7d}} / {{today-1d}}           YYYY-MM-DD (also supports h, m, s, w offsets)
  {{now_iso}} / {{now_iso+2h}} / {{now_iso-30m}}    RFC3339 timestamp (UTC or @TZ offset)
  {{now_unix}} / {{now_unix+3600s}}                 Unix epoch seconds (integer string)
  {{now_ms}} / {{now_ms+5000ms}}                    Unix epoch milliseconds (integer string)
  Optional @<IANA_TZ> suffix (e.g. {{today@UTC}}, {{today@Asia/Kolkata}}).
  Compound offsets supported (e.g. {{now_iso+1d2h}}). Unknown {{...}} tokens stay untouched.
  Env vars: RIG_NOW (RFC3339 deterministic clock pin), RIG_TZ (default IANA timezone, fallback UTC).

Next:
  rig guide cdp
  rig schema flow
  rig validate
  rig run --json
  rig report --open`,

	"pg-proxy": `# rig pg-proxy — Hyperdrive-Mimicking Wire-Level Postgres Proxy

Purpose:
  Catches stale-read-after-write bugs locally before deploying to Cloudflare Hyperdrive.

Behavior:
  - Wire-level pgproto3/v2 proxy supporting Simple Query AND Extended Query (Parse/Bind/Describe/Execute/Sync)
  - Caches read-only SELECT responses for read_cache_ttl (default: 60s)
  - Intentionally NEVER invalidates cache on INSERT/UPDATE/DELETE writes
  - Bypasses cache when SQL contains fresh_marker (default: "now() is not null", case-insensitive)
  - Tracks hits, misses, bypasses, writes, and stale_after_write at GET /_pg/stats

rig.jsonc snippet:
  "pg_proxy": {
    "enabled": true,
    "listen": "127.0.0.1:15432",
    "upstream": "127.0.0.1:5432",
    "read_cache_ttl": "60s",
    "fresh_marker": "now() is not null"
  }

Extension form (rig-ext-pgproxy):
  "extensions": {
    "pgproxy": {
      "command": "rig-ext-pgproxy",
      "config": {
        "listen": "127.0.0.1:0",
        "upstream": "127.0.0.1:5432",
        "read_cache_ttl": "60s",
        "fresh_marker": "now() is not null"
      }
    }
  }

Next:
  rig schema config
  rig up`,

	"sim": `# rig sim — Stateful Simulator & /_sim/* Control Plane

Start standalone:
  rig sim --listen 127.0.0.1:18080 --packs-dir rig/packs
  rig sim --proxy [--proxy-listen 127.0.0.1:18081] [--ca-cert .rig/ca.pem]
  rig up  --proxy [--proxy-listen 127.0.0.1:18081] [--ca-cert .rig/ca.pem]

Local HTTPS MITM Proxy (--proxy):
  - Generates an ephemeral ECDSA P-256 Root CA strictly in memory (private key is NEVER written to disk).
  - Writes ONLY the public CA certificate PEM (0644) to --ca-cert (default sim.ca_cert or .rig/ca.pem).
  - Mints per-host leaf TLS certificates on demand (cached in memory).
  - Intercepts HTTPS (CONNECT) and plain HTTP proxy requests for hosts listed in pack "hosts" arrays.
  - Unknown hosts return HTTP 403 JSON (rig_proxy_blocked_host) and NEVER dial out to the network.

  Zero-code-change environment variables:
    export HTTPS_PROXY=http://127.0.0.1:18081
    export NODE_EXTRA_CA_CERTS=.rig/ca.pem   # Node.js
    export NODE_USE_ENV_PROXY=1              # Node.js fetch/undici env proxy support
    export SSL_CERT_FILE=.rig/ca.pem         # Go, Rust (rustls/openssl), Python (requests/httpx)

  Caveat — Cloudflare workerd:
    workerd ignores HTTPS_PROXY, so Cloudflare Workers should continue using *_BASE_URL overrides
    pointing at http://127.0.0.1:18080/<pack>.

Routing:
  /<pack>/<route>    e.g. http://127.0.0.1:18080/stripe/v1/customers
  /<route>           direct match (or with X-Rig-Pack: <pack>)
  X-Rig-Namespace    optional header isolating state/faults/ledger per namespace (defaults to "default")

Ledger Behavior:
  record_ledger defaults to true and records all matching requests, including 422 request_schema rejections.

Universal Control Plane:
  POST /_sim/reset      Reset all tables to initial seeds, clear faults & ledger
  POST /_sim/snapshot   Capture in-memory snapshot -> {"snapshot_id": "snap_1"}
  POST /_sim/restore    Restore snapshot in <1ms   -> {"snapshot_id": "snap_1"}
  POST /_sim/seed       Insert/replace rows        -> {"pack","table","rows"}
  POST /_sim/fault      Activate/clear fault       -> {"pack","fault","clear","count"}
  POST /_sim/webhook    Sign & POST local webhook  -> {"pack","signer","target","payload"}
  GET  /_sim/ledger     Inspect outbound calls     (?pack=&method=&path=)
  GET  /_sim/packs      List loaded packs & faults

In-Process Probe (<1s, no server needed):
  rig sim probe meta-graph GET /v25.0/me/accounts
  rig sim probe stripe POST /v1/customers --body '{"email":"a@b.local"}'`,

	"cdp": `# rig cdp — Headless Chromium CDP & Visual Diff Filmstrip

Engine:
  - Raw Go CDP over RFC 6455 WebSocket (zero Node/Playwright runtime overhead)
  - Auto-discovers Chrome/Chromium (override with RIG_CHROME_BIN=/path/to/chrome)
  - Single browser process with parallel isolated incognito BrowserContext per actor/flow
  - Emulates viewport (e.g. 1280x800, 390x844), color_scheme (light|dark|no-preference), reduced_motion, and media (screen|print)

Browser Verbs (BrowserDriver):
  - cdp.visit          Navigate + run universal invariants
  - cdp.click          Click selector (with actionability auto-wait)
  - cdp.fill           Fill input/textarea + fire input/change (with actionability auto-wait)
  - cdp.press_key      Key event (Escape, Enter, Arrow*, Tab, Backspace, char) + modifiers
  - cdp.upload_file    Attach local files to <input type="file">
  - cdp.emulate_media  Emulate reduced_motion, color_scheme, and/or screen|print media
  - cdp.hover          Dispatch mouseMoved to element center
  - cdp.drag           Wait until actionable, then drag element center by (dx, dy)
  - cdp.select_option  Choose <select> option by value or label text
  - cdp.wait_for       Poll selector/text until visible (default), hidden, or attached
  - cdp.wait_for_response Wait for matching Network.responseReceived + loadingFinished (url_pattern, optional method/status/allow_error_status/since/timeout_ms)
  - cdp.assert_text    Assert element textContent (contains/equals)
  - cdp.assert_url     Assert window.location.href (contains/equals)
  - cdp.eval           Evaluate JS expression/IIFE (awaitPromise=true, returnByValue=true)
  - cdp.set_storage    Seed localStorage, sessionStorage, and cookies without UI login
  - cdp.expect_visible Assert selector is rendered & visible
  - cdp.check_invariants Run layout & runtime invariants
  - cdp.screenshot     Capture PNG & diff against rig/baselines/<flow>/<state>.png (supports masks / mask_regions)

Semantic Locators (all selector-accepting cdp.* verbs):
  - role=<ariaRole>                    e.g. role=button, role=dialog, role=heading
  - role=<ariaRole>[name="..."]        accessible name filter (double/single quotes or unquoted);
                                       optional exact=true flag for case-sensitive exact trimmed match
  - text=... / text="..."              visible leaf/smallest match (unquoted: case-insensitive substring;
                                       quoted: exact trimmed match)
  - label=... / label="..."            associated control via <label for>, wrapping <label>, aria-label,
                                       aria-labelledby, or placeholder
  - testid=...                         [data-testid="..."] (properly escaped)
  - css=... or raw CSS selector        100% backwards-compatible standard document.querySelector(...)

Actionability Auto-Wait (cdp.click, cdp.fill, cdp.drag):
  Polls until context deadline (default 5s) for the element to be:
    1. Attached & visible (non-zero rect, display != none, visibility != hidden, opacity != 0)
    2. Enabled (not :disabled and aria-disabled != "true")
    3. Stable (bounding rect unchanged across ~50ms)
    4. Unobstructed at its center point (after scrollIntoView)
  On timeout, returns the specific failure reason (element not found, element hidden,
  element disabled, element still animating/unstable, or element obscured by <tag#id.class>).

Universal Invariants (checked automatically on cdp.visit & cdp.check_invariants; opt out per step via ignore_invariants):
  - no-console-error      zero Runtime.exceptionThrown / console.error
  - no-5xx                zero HTTP >= 500 responses
  - no-external-request   flags any non-loopback request (Law #1; opt out with allow_external: true)
  - no-network-error      zero failed network requests (DNS, CORS, TLS, timeout, connection refused; ignores benign canceled aborts & ERR_BLOCKED_BY_CLIENT)
  - no-horizontal-overflow document.documentElement.scrollWidth <= clientWidth
  - popovers-in-viewport  visible dialogs/menus/listboxes/radix poppers stay inside viewport
  - no-blank-screen       non-empty rendered text or visible media, body height >= 40px, and non-empty #app/#root mount

Visual Diffing & Recording:
  - Baselines: rig/baselines/<flow>/<state>.png
  - Outputs:   .rig/out/actual/*.png, .rig/out/diff/*.png, .rig/out/videos/*, .rig/out/report.json
  - Filmstrip: .rig/out/diff.html (self-contained HTML showing Full Suite Reel, per-flow videos, and changed/failing frames)
  - Recording: --record <auto|mp4|gif> (or bare --record, env RIG_RECORD). Zero overhead when unset.
               Only flows that actually run browser steps (cdp.* / ui.*) are recorded.
               Uses async CDP Page.startScreencast (JPEG quality 75, everyNthFrame 2) with frame deduplication.
               auto selects mp4 when ffmpeg is on PATH (piped via stdin, h264_videotoolbox on macOS with
               automatic libx264 ultrafast fallback, no temp files), otherwise pure-Go GIF (downscaled <=640px).
  - Stitching: Enabled by default with --record (single suite.<ext> encode, no N+1 per-flow encodes).
               Pass --per-flow-videos to also emit individual .rig/out/videos/<flow>--<actor>.<ext> clips,
               or --no-stitch to emit per-flow clips without stitching.
               Combines all recorded flows in deterministic sorted order (flow, then actor) into
               .rig/out/videos/suite.<ext> on a uniform dark-slate canvas (1280x800 MP4 / 640x400 GIF)
               with centered aspect-preserving letterboxing and a ~500ms pure-Go title slate per flow.
  - Slow-mo:   --slowmo <ms> (default 0) adds an optional delay after each UI/CDP step.

Commands:
  rig run [--record auto|mp4|gif] [--no-stitch] [--per-flow-videos] [--slowmo <ms>]
  rig diff [--open]        # summarize diffs (or open .rig/out/diff.html)
  rig bless [filter]       # copy .rig/out/actual/*.png -> rig/baselines/

Next:
  rig doctor
  rig diff --open
  rig bless`,

	"mote": `# rig mote — Mobile Simulator Driver (iOS & Android)

Engine:
  - Optional UIDriver plugin enabled via "driver": "mote" in rig.jsonc
  - Shells out cleanly to the mote binary (override with RIG_MOTE_BIN=/path/to/mote)
  - Reuses the exact same rig flows (cdp.*, ui.*, and mote.*) and visual diff filmstrip (.rig/out/diff.html)

UIDriver & MobileDriver Mapping:
  - Visit(url)         -> mote open <session> <url> --json
  - Click(selector)    -> mote tap <session> <selector> --settle --json
  - Fill(sel, value)   -> mote fill <session> <selector> <value> --settle --json
  - AssertVisible(txt) -> mote snapshot <session> --full --json (matches text/label/id/ref)
  - CheckInvariants()  -> non-empty-screen & no-error-banner checks on snapshot
  - Screenshot()       -> mote screenshot <session> --out <tmp.png> --json (supports mask_regions)
  - Swipe(opts)        -> mote swipe <session> <x1> <y1> <x2> <y2> [durationMs] --settle --json
  - Scroll(opts)       -> mote scroll <session> <dir> [amount] --settle --json (optional scroll-to-selector)
  - WaitFor(opts)      -> mote wait <session> <text|absent|selector> --timeout <ms> --json
  - DismissAlert()     -> mote dismiss-alert <session> --json
  - Button(name)       -> mote button <session> <home|back|app_switcher|rotate> --settle --json
                          (lock/unlock -> mote device lock|unlock <session> --settle --json)
  - StatusBar(opts)    -> mote device status-bar <session> override|clear|list [--time 9:41 ...] --json
  - Close()            -> mote stop <session> --json (only if leased by rig)

Flow Steps (mote.* or driver-agnostic ui.*):
  - mote.swipe / ui.swipe            direction (up|down|left|right) or x1,y1,x2,y2, optional duration_ms
  - mote.scroll / ui.scroll          direction (up|down|left|right|top|bottom|refresh), optional amount, selector
  - mote.wait_for / ui.wait_for      selector or text, state (visible|hidden|attached), timeout_ms
  - mote.dismiss_alert               dismiss blocking native system/permission alert
  - mote.button / ui.button          button (home|back|app_switcher|rotate|lock|unlock)
  - mote.status_bar / ui.status_bar  action (override|clear|list), time, battery_level, wifi_bars, cellular_bars
  - mote.screenshot / ui.screenshot  state, tolerance, mask_regions / masks ([{x,y,width,height}])

rig.jsonc snippet:
  {
    "driver": "mote",
    "mote": {
      "platform": "ios",
      "device": "iPhone 16",
      "auto_dismiss_alerts": true
    }
  }

Environment:
  RIG_MOTE_BIN     Path to mote executable (default: mote on PATH)
  MOTE_SESSION     Fallback existing session ID when mote.session_id is empty (not stopped on Close)
  RIG_MOTE_DEVICE  Optional device override without editing rig.jsonc

Next:
  rig doctor
  rig validate
  rig diff --open`,
}

// Get returns the embedded guide text for a topic (defaults to "overview").
func Get(topic string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(topic))
	if t == "" {
		t = "overview"
	}
	content, ok := topics[t]
	if !ok {
		return "", fmt.Errorf("unknown guide topic %q (valid: %s)", topic, strings.Join(Topics(), ", "))
	}
	return content, nil
}

// Topics returns the sorted list of guide topics.
func Topics() []string {
	out := make([]string, 0, len(topics))
	for k := range topics {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
