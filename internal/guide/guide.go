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
  rig sim probe meta-graph GET /v25.0/me/accounts   # <1s in-process pack probe
  rig sim --listen 127.0.0.1:18080                  # start stateful HTTP/SSE/webhook simulator
  rig up                                            # start simulator + optional pg-proxy
  rig run --flow <id> --actor <actor>               # run parallel actor x flow matrix

Topics:
  rig guide overview | packs | flows | pg-proxy | sim
  rig schema config  | pack  | flow`,

	"packs": `# rig packs — Pure-JSONC Declarative API Simulators

Built-in embedded packs (available offline, overridable via ./rig/packs/*.jsonc):
  - stripe              Customers, subscriptions CRUD/cancel, checkout, portal, Stripe-Signature signer, fail-next-cancel fault
  - resend              POST /emails stored in SQLite table & ledger, rate-limit fault
  - meta-graph          FB Pages <-> IG Business Accounts, OAuth, subscribed_apps, menus/ice breakers, media/stories, messages, X-Hub-Signature-256 signer, expire-token/rate-limit/invalid-attachment faults
  - cf-analytics-engine POST /client/v4/accounts/:accountId/analytics_engine/sql returning seeded rows

5 Generic Primitives:
  1. tables   SQLite DDL + seed rows (TEXT, INTEGER, REAL, BOOLEAN, JSON)
  2. routes   select | insert | update | delete | static | sse
              Templates: {{params.*}}, {{query.*}}, {{body.*}}, {{headers.*}}, {{row.*}}, {{rows}}, {{uuid}}, {{now}}, {{unix}}
  3. signers  hmac-sha256 | stripe (t=<ts>,v1=<hex>) | meta (sha256=<hex>)
  4. faults   Named stateful/transient fault recipes (once / count / persistent)
  5. schema   Run 'rig schema pack' for the full JSON Schema

Next:
  rig sim probe stripe GET /v1/customers
  rig sim probe meta-graph GET /v25.0/me/accounts
  rig schema pack`,

	"flows": `# rig flows — Parallel Actor x Flow Matrix Runner

Flows live in rig/flows/*.jsonc (configurable via flows_dir in rig.jsonc).
Each (flow, actor) pair executes in parallel with <1ms isolated simulator snapshot/restore.

Step Kinds:
  - sim.seed           Insert/replace rows in a pack table
  - sim.fault          Activate or clear a named pack fault
  - sim.webhook        Sign & POST a local loopback webhook payload
  - sim.assert_ledger  Assert outbound simulator call counts (min_count / exact_count)
  - http               Call an HTTP surface with status/header/JSON/contains assertions
  - mcp                Call a JSON-RPC 2.0 MCP tools/call surface with allow/deny assertions
  - parity             Assert two surfaces (e.g. api & mcp) return matching allow/deny outcomes

Actor Templates:
  {{actor.name}}, {{actor.plan}}, {{actor.role}}, {{actor.tenant}}, {{actor.token}}, {{actor.vars.<key>}}

Next:
  rig schema flow
  rig validate
  rig run --json`,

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

Next:
  rig schema config
  rig up`,

	"sim": `# rig sim — Stateful Simulator & /_sim/* Control Plane

Start standalone:
  rig sim --listen 127.0.0.1:18080 --packs-dir rig/packs

Routing:
  /<pack>/<route>    e.g. http://127.0.0.1:18080/stripe/v1/customers
  /<route>           direct match (or with X-Rig-Pack: <pack>)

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
