package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/butttons/rig/internal/jsonc"
)

// Config represents rig.jsonc.
type Config struct {
	Schema      string                   `json:"$schema,omitempty"`
	Name        string                   `json:"name,omitempty"`
	Version     string                   `json:"version,omitempty"`
	FlowsDir    string                   `json:"flows_dir,omitempty"`
	Concurrency int                      `json:"concurrency,omitempty"`
	Driver      string                   `json:"driver,omitempty"` // "", "cdp" (default), or "mote"
	Mote        *MoteConfig              `json:"mote,omitempty"`
	PgProxy     *PgProxyConfig           `json:"pg_proxy,omitempty"`
	Sim         *SimConfig               `json:"sim,omitempty"`
	Surfaces    map[string]SurfaceConfig   `json:"surfaces,omitempty"`
	Actors      map[string]ActorConfig     `json:"actors,omitempty"`
	Probes      []ProbeSpec                `json:"probes,omitempty"`
	Extensions  map[string]ExtensionConfig `json:"extensions,omitempty"`
}

// ExtensionConfig configures a rig-ext-* external extension plugin.
type ExtensionConfig struct {
	Command string         `json:"command"`
	Args    []string       `json:"args,omitempty"`
	Config  map[string]any `json:"config,omitempty"`
}

// ProbeSpec defines a read-only live drift-detection probe against an upstream endpoint.
type ProbeSpec struct {
	Name              string            `json:"name,omitempty"`
	Method            string            `json:"method,omitempty"` // must be "GET" (defaults to "GET")
	URL               string            `json:"url"`
	Headers           map[string]string `json:"headers,omitempty"` // supports ${ENV_VAR} expansion
	Pack              string            `json:"pack,omitempty"`
	Route             string            `json:"route,omitempty"`
	ExpectShape       any               `json:"expect_shape,omitempty"`
	ExpectStatusClass string            `json:"expect_status_class,omitempty"` // e.g. "2xx"
	TimeoutMS         int               `json:"timeout_ms,omitempty"`
}

// MoteConfig configures the optional mote mobile simulator driver (driver: "mote").
type MoteConfig struct {
	Bin         string `json:"bin,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	Platform    string `json:"platform,omitempty"` // "ios" or "android"
	Device      string `json:"device,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
	Host        string `json:"host,omitempty"`
	Name        string `json:"name,omitempty"`
	Idle        string `json:"idle,omitempty"`
	App         string `json:"app,omitempty"`
	AutoDismiss bool   `json:"auto_dismiss_alerts,omitempty"`
	Record      bool   `json:"record,omitempty"`
}

// PgProxyConfig configures the wire-level Postgres caching proxy.
type PgProxyConfig struct {
	Enabled      bool   `json:"enabled,omitempty"`
	Listen       string `json:"listen,omitempty"`
	Upstream     string `json:"upstream,omitempty"`
	ReadCacheTTL string `json:"read_cache_ttl,omitempty"`
	FreshMarker  string `json:"fresh_marker,omitempty"`
	StatsAddr    string `json:"stats_addr,omitempty"`
}

// ParsedTTL parses ReadCacheTTL, defaulting to 60s when empty.
func (p *PgProxyConfig) ParsedTTL() (time.Duration, error) {
	if p == nil || strings.TrimSpace(p.ReadCacheTTL) == "" {
		return 60 * time.Second, nil
	}
	return time.ParseDuration(p.ReadCacheTTL)
}

// SimConfig configures the local API/Webhook simulator.
type SimConfig struct {
	Listen       string            `json:"listen,omitempty"`
	Proxy        string            `json:"proxy,omitempty"`
	CACert       string            `json:"ca_cert,omitempty"`
	PacksDir     string            `json:"packs_dir,omitempty"`
	EnabledPacks []string          `json:"enabled_packs,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
}

// SurfaceConfig describes a local target surface (HTTP API or MCP JSON-RPC endpoint).
type SurfaceConfig struct {
	Kind       string            `json:"kind,omitempty"`
	BaseURL    string            `json:"base_url"`
	Headers    map[string]string `json:"headers,omitempty"`
	HealthPath string            `json:"health_path,omitempty"`
}

// ActorConfig describes a matrix actor (plan x role x tenant).
type ActorConfig struct {
	Plan    string            `json:"plan,omitempty"`
	Role    string            `json:"role,omitempty"`
	Tenant  string            `json:"tenant,omitempty"`
	Token   string            `json:"token,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Vars    map[string]string `json:"vars,omitempty"`
}

// PackSpec declares an OpenAPI contract associated with a simulator pack.
type PackSpec struct {
	Source string `json:"source"`
	SHA256 string `json:"sha256,omitempty"`
}

// Pack represents a declarative *.jsonc simulator pack.
type Pack struct {
	Schema      string                `json:"$schema,omitempty"`
	Name        string                `json:"name"`
	Description string                `json:"description,omitempty"`
	BasePath    string                `json:"base_path,omitempty"`
	Hosts       []string              `json:"hosts,omitempty"`
	Spec        *PackSpec             `json:"spec,omitempty"`
	Tables      []TableSpec           `json:"tables,omitempty"`
	Routes      []RouteSpec           `json:"routes"`
	Signers     map[string]SignerSpec `json:"signers,omitempty"`
	Faults      map[string]FaultSpec  `json:"faults,omitempty"`
}

// TableSpec defines an in-memory SQLite table for a pack.
type TableSpec struct {
	Name    string           `json:"name"`
	Columns []ColumnSpec     `json:"columns"`
	Seed    []map[string]any `json:"seed,omitempty"`
}

// ColumnSpec defines a column in a pack table.
type ColumnSpec struct {
	Name       string `json:"name"`
	Type       string `json:"type,omitempty"`
	PrimaryKey bool   `json:"primary_key,omitempty"`
	Default    any    `json:"default,omitempty"`
}

// RouteSpec defines one simulated HTTP/SSE route.
type RouteSpec struct {
	Method         string            `json:"method"`
	Path           string            `json:"path"`
	Op             string            `json:"op"`
	Table          string            `json:"table,omitempty"`
	Where          map[string]string `json:"where,omitempty"`
	Values         map[string]any    `json:"values,omitempty"`
	Set            map[string]any    `json:"set,omitempty"`
	OrderBy        string            `json:"order_by,omitempty"`
	Limit          int               `json:"limit,omitempty"`
	Single         bool              `json:"single,omitempty"`
	NotFoundStatus int               `json:"not_found_status,omitempty"`
	NotFoundBody   any               `json:"not_found_body,omitempty"`
	Status         int               `json:"status,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Response       any               `json:"response,omitempty"`
	Events         []SSEEventSpec    `json:"events,omitempty"`
	RequiredFields []string          `json:"required_fields,omitempty"`
	RecordLedger   *bool             `json:"record_ledger,omitempty"`
	RequestSchema  map[string]any    `json:"request_schema,omitempty"`
	ResponseSchema map[string]any    `json:"response_schema,omitempty"`
	Probe          *ProbeSpec        `json:"probe,omitempty"`
}

// SSEEventSpec defines a single Server-Sent Event emitted by an sse route.
type SSEEventSpec struct {
	Event string `json:"event,omitempty"`
	ID    string `json:"id,omitempty"`
	Data  any    `json:"data,omitempty"`
}

// SignerSpec defines a webhook signature format.
type SignerSpec struct {
	Format        string `json:"format"`
	Header        string `json:"header"`
	SecretEnv     string `json:"secret_env,omitempty"`
	DefaultSecret string `json:"default_secret,omitempty"`
}

// FaultSpec defines a named fault injection recipe.
type FaultSpec struct {
	Description string            `json:"description,omitempty"`
	Match       FaultMatch        `json:"match,omitempty"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        any               `json:"body,omitempty"`
	Once        bool              `json:"once,omitempty"`
	Count       int               `json:"count,omitempty"`
}

// FaultMatch scopes a fault to a specific method and/or path pattern.
type FaultMatch struct {
	Method string `json:"method,omitempty"`
	Path   string `json:"path,omitempty"`
}

// Flow represents a verification flow (*.jsonc).
type Flow struct {
	Schema      string     `json:"$schema,omitempty"`
	ID          string     `json:"id"`
	Name        string     `json:"name,omitempty"`
	Description string     `json:"description,omitempty"`
	Actors      []string   `json:"actors,omitempty"`
	Tags        []string   `json:"tags,omitempty"`
	Serial      bool       `json:"serial,omitempty"`
	Steps       []StepSpec `json:"steps"`
	SourceDir   string     `json:"-"`
}

// CookieSpec describes a browser cookie for cdp.set_storage steps.
type CookieSpec struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	URL      string `json:"url,omitempty"`
	Domain   string `json:"domain,omitempty"`
	Path     string `json:"path,omitempty"`
	HTTPOnly bool   `json:"http_only,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
}

// StepSpec defines one step in a flow.
type StepSpec struct {
	Name           string            `json:"name,omitempty"`
	Kind           string            `json:"kind"`
	Pack           string            `json:"pack,omitempty"`
	Table          string            `json:"table,omitempty"`
	Rows           []map[string]any  `json:"rows,omitempty"`
	Fault          string            `json:"fault,omitempty"`
	Clear          bool              `json:"clear,omitempty"`
	Signer         string            `json:"signer,omitempty"`
	Target         string            `json:"target,omitempty"`
	Payload        any               `json:"payload,omitempty"`
	Surface        string            `json:"surface,omitempty"`
	Method         string            `json:"method,omitempty"`
	Path           string            `json:"path,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Body           any               `json:"body,omitempty"`
	Tool           string            `json:"tool,omitempty"`
	Arguments      map[string]any    `json:"arguments,omitempty"`
	Left           *ParitySide       `json:"left,omitempty"`
	Right          *ParitySide       `json:"right,omitempty"`
	URL            string            `json:"url,omitempty"`
	Selector       string            `json:"selector,omitempty"`
	Value          string            `json:"value,omitempty"`
	Key            string            `json:"key,omitempty"`
	Modifiers      []string          `json:"modifiers,omitempty"`
	Files          []string          `json:"files,omitempty"`
	ReducedMotion  string            `json:"reduced_motion,omitempty"`
	Media          string            `json:"media,omitempty"`
	Text             string            `json:"text,omitempty"`
	URLPattern       string            `json:"url_pattern,omitempty"`
	Status           int               `json:"status,omitempty"`
	AllowErrorStatus bool              `json:"allow_error_status,omitempty"`
	Since            string            `json:"since,omitempty"`
	TimeoutMS        int               `json:"timeout_ms,omitempty"`
	Contains       string            `json:"contains,omitempty"`
	Equals         string            `json:"equals,omitempty"`
	Script         string            `json:"script,omitempty"`
	LocalStorage   map[string]string `json:"local_storage,omitempty"`
	SessionStorage map[string]string `json:"session_storage,omitempty"`
	Cookies        []CookieSpec      `json:"cookies,omitempty"`
	Viewport         *ViewportSpec     `json:"viewport,omitempty"`
	ColorScheme      string            `json:"color_scheme,omitempty"`
	AllowExternal    bool              `json:"allow_external,omitempty"`
	IgnoreInvariants []string          `json:"ignore_invariants,omitempty"`
	State            string            `json:"state,omitempty"`
	FullPage       bool              `json:"full_page,omitempty"`
	Tolerance      *uint8            `json:"tolerance,omitempty"`
	Masks          []MaskSpec        `json:"masks,omitempty"`
	MaskRegions    []MaskSpec        `json:"mask_regions,omitempty"`
	Direction      string            `json:"direction,omitempty"`
	Amount         float64           `json:"amount,omitempty"`
	DurationMS     int               `json:"duration_ms,omitempty"`
	DX             float64           `json:"dx,omitempty"`
	DY             float64           `json:"dy,omitempty"`
	Steps          int               `json:"steps,omitempty"`
	X1             *float64          `json:"x1,omitempty"`
	Y1             *float64          `json:"y1,omitempty"`
	X2             *float64          `json:"x2,omitempty"`
	Y2             *float64          `json:"y2,omitempty"`
	Button         string            `json:"button,omitempty"`
	Action         string            `json:"action,omitempty"`
	Time           string            `json:"time,omitempty"`
	BatteryLevel   *int              `json:"battery_level,omitempty"`
	WifiBars       *int              `json:"wifi_bars,omitempty"`
	CellularBars   *int              `json:"cellular_bars,omitempty"`
	Expect         *ExpectSpec       `json:"expect,omitempty"`
}

// ViewportSpec specifies browser viewport dimensions for cdp.visit steps.
type ViewportSpec struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
}

// MaskSpec specifies a masked pixel rectangle for cdp.screenshot diffing.
type MaskSpec struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ParitySide defines one side of a parity check (HTTP or MCP).
type ParitySide struct {
	Surface   string            `json:"surface"`
	Kind      string            `json:"kind,omitempty"` // http or mcp (defaults to surface kind)
	Method    string            `json:"method,omitempty"`
	Path      string            `json:"path,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      any               `json:"body,omitempty"`
	Tool      string            `json:"tool,omitempty"`
	Arguments map[string]any    `json:"arguments,omitempty"`
}

// ExpectSpec defines assertions for a step.
type ExpectSpec struct {
	Status     *int              `json:"status,omitempty"`
	StatusIn   []int             `json:"status_in,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	JSON       map[string]any    `json:"json,omitempty"`
	Contains   string            `json:"contains,omitempty"`
	MinCount   *int              `json:"min_count,omitempty"`
	ExactCount *int              `json:"exact_count,omitempty"`
	Allow      *bool             `json:"allow,omitempty"`
}

// DefaultConfig returns a sensible default configuration when no rig.jsonc exists.
func DefaultConfig() *Config {
	return &Config{
		Name:        "rig",
		FlowsDir:    "rig/flows",
		Concurrency: 8,
		PgProxy: &PgProxyConfig{
			Enabled:      false,
			Listen:       "127.0.0.1:15432",
			ReadCacheTTL: "60s",
			FreshMarker:  "now() is not null",
		},
		Sim: &SimConfig{
			Listen:   "127.0.0.1:18080",
			PacksDir: "rig/packs",
		},
		Surfaces: map[string]SurfaceConfig{},
		Actors:   map[string]ActorConfig{},
	}
}

// ApplyDefaults fills empty fields on Config.
func (c *Config) ApplyDefaults() {
	if c.FlowsDir == "" {
		c.FlowsDir = "rig/flows"
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 8
	}
	if c.PgProxy == nil {
		c.PgProxy = &PgProxyConfig{}
	}
	if c.PgProxy.Listen == "" {
		c.PgProxy.Listen = "127.0.0.1:15432"
	}
	if c.PgProxy.ReadCacheTTL == "" {
		c.PgProxy.ReadCacheTTL = "60s"
	}
	if c.PgProxy.FreshMarker == "" {
		c.PgProxy.FreshMarker = "now() is not null"
	}
	if c.Sim == nil {
		c.Sim = &SimConfig{}
	}
	if c.Sim.Listen == "" {
		c.Sim.Listen = "127.0.0.1:18080"
	}
	if c.Sim.PacksDir == "" {
		c.Sim.PacksDir = "rig/packs"
	}
	if c.Surfaces == nil {
		c.Surfaces = map[string]SurfaceConfig{}
	}
	for k, s := range c.Surfaces {
		if s.Kind == "" {
			s.Kind = "http"
			c.Surfaces[k] = s
		}
	}
	if c.Actors == nil {
		c.Actors = map[string]ActorConfig{}
	}
}

// LoadConfig reads and parses a rig.jsonc file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := jsonc.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	cfg.ApplyDefaults()
	return &cfg, nil
}

// LoadPack reads and parses a pack *.jsonc file.
func LoadPack(path string) (*Pack, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePack(b, path)
}

// ParsePack parses raw JSONC bytes into a Pack.
func ParsePack(data []byte, source string) (*Pack, error) {
	var p Pack
	if err := jsonc.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return &p, nil
}

// LoadFlow reads and parses a flow *.jsonc file.
func LoadFlow(path string) (*Flow, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := ParseFlow(b, path)
	if err != nil {
		return nil, err
	}
	if abs, err := filepath.Abs(path); err == nil {
		f.SourceDir = filepath.Dir(abs)
	} else {
		f.SourceDir = filepath.Dir(path)
	}
	return f, nil
}

// ParseFlow parses raw JSONC bytes into a Flow.
func ParseFlow(data []byte, source string) (*Flow, error) {
	var f Flow
	if err := jsonc.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	return &f, nil
}

// DiscoverJSONC returns sorted *.jsonc and *.json files under dir (non-recursive).
func DiscoverJSONC(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".jsonc") || strings.HasSuffix(name, ".json") {
			out = append(out, filepath.Join(dir, name))
		}
	}
	sort.Strings(out)
	return out, nil
}
