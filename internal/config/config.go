package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"

	"github.com/Temikus/denkeeper/internal/approval"
	"github.com/Temikus/denkeeper/internal/kv"
	"github.com/Temikus/denkeeper/internal/netguard"
	"github.com/Temikus/denkeeper/internal/scope"
)

type Config struct {
	DataDir   string                  `toml:"data_dir"` // base directory for all data; defaults to ~/.denkeeper
	Telegram  TelegramConfig          `toml:"telegram"`
	Discord   DiscordConfig           `toml:"discord"`
	LLM       LLMConfig               `toml:"llm"`
	Memory    MemoryConfig            `toml:"memory"`
	Log       LogConfig               `toml:"log"`
	Agent     AgentConfig             `toml:"agent"`
	Session   SessionConfig           `toml:"session"`
	Agents    []AgentInstanceConfig   `toml:"agents"`
	Channels  []ChannelConfig         `toml:"channels"`
	Schedules []ScheduleConfig        `toml:"schedules"`
	Tools     map[string]ToolConfig   `toml:"tools"`
	MaxTools  int                     `toml:"max_tools"` // combined limit for tools + plugins; 0 = default (50)
	Plugins   map[string]PluginConfig `toml:"plugins"`
	Voice     VoiceConfig             `toml:"voice"`
	API       APIConfig               `toml:"api"`
	Security  SecurityConfig          `toml:"security"`
	KV        KVConfig                `toml:"kv"`
	Sandbox   SandboxConfig           `toml:"sandbox"`
	Web       WebConfig               `toml:"web"`
	Script    ScriptConfig            `toml:"script"`
	Decide    DecideConfig            `toml:"decide"`
	Tasks     TasksConfig             `toml:"tasks"`
	Skills    SkillsConfig            `toml:"skills"`
	Browser   BrowserConfig           `toml:"browser"`
	OTel      OTelConfig              `toml:"otel"`
	MCP       MCPConfig               `toml:"mcp"`
	Costs     CostsConfig             `toml:"costs"`
	Audit     AuditConfig             `toml:"audit"`
	Eval      EvalConfig              `toml:"eval"`
	Safety    SafetyConfig            `toml:"safety"`

	// ToolWarnings holds per-tool validation errors that were demoted to
	// warnings (the tool is auto-disabled instead of blocking startup).
	ToolWarnings map[string]string `toml:"-"`
}

// Reply-guard actions. Mirrored by the agent package, which owns the runtime
// side; kept as literals here so config does not import agent.
const (
	// ReplyGuardOff disables a signal.
	ReplyGuardOff = "off"
	// ReplyGuardWarn audits the trip and delivers the reply unchanged.
	ReplyGuardWarn = "warn"
	// ReplyGuardWithhold audits the trip and replaces the delivered text with
	// a one-line operator notice.
	ReplyGuardWithhold = "withhold"
)

// SafetyConfig groups runtime guardrails that hold back bad output rather than
// preventing bad input. Distinct from SecurityConfig, which is plugin signing.
type SafetyConfig struct {
	ReplyGuard ReplyGuardConfig `toml:"reply_guard"`
}

// ReplyGuardConfig controls the reply sanity guard: the check that holds an
// obviously broken reply on a schedule-driven turn instead of delivering it.
//
// It applies to scheduled turns only. A live user reads a broken reply and
// reacts; a scheduled turn fires unattended, so the only reader is whatever the
// adapter chunks out.
type ReplyGuardConfig struct {
	// Enabled is the master switch. Default: true. Pointer so an omitted key is
	// distinguishable from an explicit false.
	Enabled *bool `toml:"enabled"`
	// OnRoleMarkup fires when the reply carries role or tool-call scaffolding
	// as plain text (<rs_tool_calls>, <|im_start|>, "\n\nHuman:", ...) — the
	// model leaked its own framing instead of calling a tool.
	// One of "withhold", "warn", "off". Default: "withhold".
	OnRoleMarkup string `toml:"on_role_markup"`
	// OnOversized fires when the reply exceeds MaxReplyBytes or
	// MaxCompletionTokens. Default: "withhold".
	OnOversized string `toml:"on_oversized"`
	// OnNoToolCalls fires when a schedule named a skill and the turn made no
	// tool calls at all. Default: "warn", not "withhold": a skill that
	// legitimately ends without tools (a summariser, a reflection prompt) is
	// common, so this is a hint rather than proof. Set it to "withhold" when
	// every scheduled skill on this instance is known to use tools.
	OnNoToolCalls string `toml:"on_no_tool_calls"`
	// OnLeakedToolCall fires when the final reply carries a tool call rendered
	// as plain text (`functions.kv_get:0{...}`) — an upstream that failed to
	// parse the model's native call format. The router already retries such
	// a response once; this catches the retry also failing. Default:
	// "withhold": the text is never a usable answer.
	OnLeakedToolCall string `toml:"on_leaked_tool_call"`
	// MaxReplyBytes caps the final reply in bytes. Default: 16000, roughly four
	// Telegram chunks and under half that adapter's own render limit, so a trip
	// is a strong signal rather than a long-but-legitimate reply. Negative
	// disables the byte measure.
	MaxReplyBytes int `toml:"max_reply_bytes"`
	// MaxCompletionTokens caps provider-reported completion tokens. Default: 0
	// (off) — it measures the same thing as MaxReplyBytes and doubles the
	// false-positive surface. Set it for providers whose byte count understates
	// the generation.
	MaxCompletionTokens int `toml:"max_completion_tokens"`
	// ExcerptBytes is how much of the held reply reaches the audit detail.
	// Default: 200. Negative disables the excerpt.
	ExcerptBytes int `toml:"excerpt_bytes"`
}

// IsEnabled reports whether the reply guard runs. Default: true.
func (c *ReplyGuardConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// CostsConfig controls the pricing registry and cost calculation.
type CostsConfig struct {
	// DefaultRatePerKTokens is the fallback rate (USD per 1K tokens) used when
	// the model is not found in the bundled registry or operator overrides.
	// Set to 0 to record $0.00 and emit a warning. Default: 0.
	DefaultRatePerKTokens float64 `toml:"default_rate_per_1k_tokens"`
	// ModelPrices allows operators to override or add model pricing.
	// Keys are model name prefixes; values are [input, output, cached_input]
	// rates per million tokens.
	ModelPrices map[string]ModelPriceConfig `toml:"model_prices"`
}

// ModelPriceConfig holds per-million-token pricing for a model override.
type ModelPriceConfig struct {
	InputPerMTok       float64 `toml:"input"        json:"input"`
	OutputPerMTok      float64 `toml:"output"       json:"output"`
	CachedInputPerMTok float64 `toml:"cached_input" json:"cached_input"`
}

// OTelConfig controls OpenTelemetry observability instrumentation.
type OTelConfig struct {
	// Enabled activates OTel metric collection and Prometheus /metrics endpoint. Default: false.
	Enabled bool `toml:"enabled"`
	// TracesEndpoint is the OTLP HTTP endpoint for trace export (e.g. "localhost:4318").
	// When empty, tracing is disabled even if Enabled is true.
	TracesEndpoint string `toml:"traces_endpoint"`
	// ServiceName is the OTel service name. Default: "denkeeper".
	ServiceName string `toml:"service_name"`
}

// AuditConfig controls the audit log subsystem.
type AuditConfig struct {
	// Enabled controls whether audit logging is active. Default: true.
	Enabled *bool `toml:"enabled"`
	// RetentionDays is how long audit events are kept. 0 = unlimited. Default: 30.
	RetentionDays int `toml:"retention_days"`
	// CleanupInterval is how often retention is enforced (e.g. "1h"). Default: "1h".
	CleanupInterval string `toml:"cleanup_interval"`
	// BufferSize is the capacity of the in-memory event buffer. Default: 1000.
	BufferSize int `toml:"buffer_size"`
}

// AuditEnabled returns whether audit logging is enabled (default: true).
func (c *AuditConfig) AuditEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// Trace capture bounds. DefaultMaxTraceBytes matches agent.DefaultMaxTraceBytes;
// it is restated here so the config package does not depend on the agent
// package for a number an operator reads out of TOML. MinTraceBytes rejects a
// cap so small that every trace would arrive at the inspector empty — that is
// a typo, not a policy.
const (
	DefaultMaxTraceBytes = 256 * 1024
	MinTraceBytes        = 4 * 1024
)

// EvalConfig controls the eval subsystem and the dry-run execution policy it
// is built on.
type EvalConfig struct {
	// Audit selects how much of a dry-run or eval turn reaches the audit log.
	// "full" (default) gives live-turn semantics — the record genuinely
	// represents what happened, and the noise is handled by marking and
	// filtering rather than by emitting less. "summary" is the opt-down:
	// lifecycle events and errors only.
	Audit string `toml:"audit"`
	// MaxConcurrent bounds how many eval samples run at once, process-wide
	// across all runs. Default: 2. Half of the two cost bounds an eval run
	// carries (the other is MaxCostPerRun); both are always present, so a run
	// is bounded by spend and by rate.
	MaxConcurrent int `toml:"max_concurrent"`
	// MaxCostPerRun is the default USD ceiling for one run, overridable per
	// run by the operator API. There is deliberately no "uncapped" value: a
	// run that dispatches samples until the money runs out is the failure mode
	// this exists to prevent. Default: 2.0.
	MaxCostPerRun float64 `toml:"max_cost_per_run"`
	// DefaultK is how many samples each (task, variant) pair runs by default,
	// giving the objective metrics something to average over. Default: 3.
	DefaultK int `toml:"default_k"`
	// CompletenessFloor is the fraction of expected samples that must succeed
	// before a run's scorecard is called conclusive. A run that finishes below
	// it still reports its numbers — partial results are the point of the
	// capped/stopped statuses — but flags them as inconclusive. Default: 0.8.
	CompletenessFloor float64 `toml:"completeness_floor"`
	// WinThreshold is the blinded-pair win rate a candidate must reach before
	// it can be called an upgrade. The objective gates below can reject a
	// candidate on their own; only the judge can promote one. Default: 0.55.
	WinThreshold float64 `toml:"win_threshold"`
	// GateRejectedRatePP is the largest tolerated rise in the rejected
	// tool-call rate (healthy tool, bad arguments), in percentage points.
	// Default: 2.0.
	GateRejectedRatePP float64 `toml:"gate_rejected_rate_pp"`
	// GateRoundsPct is the largest tolerated relative rise in mean tool-call
	// rounds per task, in percent. Default: 20.
	GateRoundsPct float64 `toml:"gate_rounds_pct"`
	// GateCostPct is the largest tolerated relative rise in mean cost per task,
	// in percent. Default: 25.
	GateCostPct float64 `toml:"gate_cost_pct"`
	// JudgeModel names the model the internal judge grades blinded pairs with.
	// Empty (the default) means there is no internal judge and the only judge
	// path is Claude Code over MCP — the subsystem keeps its zero footprint
	// until an operator opts in, and opting in is what costs money.
	JudgeModel string `toml:"judge_model"`
	// JudgeProvider selects which registered provider instance serves the
	// judge, by [[llm.providers]] name, following the per-agent llm_provider
	// precedent. Empty uses the base agent's own provider, so a judge on the
	// same provider as the agent needs one key rather than two.
	JudgeProvider string `toml:"judge_provider"`
	// JudgeMaxCostPerRun is the USD ceiling for one judging pass over a run,
	// the judge's counterpart to MaxCostPerRun. It is a separate budget
	// because a judging pass is a separate decision to spend, taken after the
	// run's own cap has already been consumed. Defaults to MaxCostPerRun.
	JudgeMaxCostPerRun float64 `toml:"judge_max_cost_per_run"`
	// JudgeDecider names an [[llm.deciders]] entry that grades blinded pairs
	// before the judge model does: five choice questions in one call, for a
	// fraction of a completion's cost. A confident answer is recorded under
	// judge_ident "judge_decider"; anything else (low confidence, oversized
	// input, timeout, error) falls through to judge_model when set, or stays
	// pending for the MCP judge. Empty means no decider stage.
	JudgeDecider string `toml:"judge_decider"`
	// JudgeDeciderRecordAt is the probability the decider's winning option must
	// reach before a verdict is recorded. Must exceed 0.5, or two of the three
	// options could both qualify. Default: 0.9, which at three options is a
	// confidence of 0.85, the auto-act threshold in TypeSafe's confidence-gated
	// routing pattern.
	JudgeDeciderRecordAt float64 `toml:"judge_decider_record_at"`
	// JudgeDeciderTimeout is the per-item deadline for the judge decider,
	// separate from the decider's own timeout because a blinded pair is an
	// order of magnitude larger than a supervisor review. Default: "60s".
	JudgeDeciderTimeout string `toml:"judge_decider_timeout"`
	// Capture turns on L1 trace capture for *live* turns: the built system
	// prompt, the history window as sent, every tool call with its arguments
	// and result, and the final response are recorded to turn_traces and shown
	// in the turn inspector.
	//
	// Default false, deliberately. A trace holds everything the model saw,
	// which is the most sensitive data in the system, so recording it is an
	// operator decision rather than something an upgrade switches on. Eval
	// samples are captured either way — the judge reads their trace — and they
	// never touch a live conversation.
	Capture bool `toml:"capture"`
	// MaxTraceBytes caps one trace's stored payload. Over it, the oldest
	// tool-call rounds are dropped first, then the oldest history messages;
	// the trace records what went. Default: 262144 (256 KiB). There is no
	// "unbounded" value — one pathological turn would fill the table.
	MaxTraceBytes int `toml:"max_trace_bytes"`
	// RetentionDays is how long captured traces are kept, matching the audit
	// log's default of 30. Traces get their own knob rather than riding on
	// [memory] retention because they are the most sensitive rows in the
	// database. 0 takes the default; a negative value is rejected.
	RetentionDays int `toml:"retention_days"`
}

// TraceBytesCap returns the effective per-trace payload cap.
func (c *EvalConfig) TraceBytesCap() int {
	if c.MaxTraceBytes <= 0 {
		return DefaultMaxTraceBytes
	}
	return c.MaxTraceBytes
}

// AuditMode returns the configured eval audit mode, defaulting to "full".
func (c *EvalConfig) AuditMode() string {
	if c.Audit == "" {
		return "full"
	}
	return c.Audit
}

// ScriptConfig controls the in-process JavaScript execution tool (run_javascript).
type ScriptConfig struct {
	// Enabled controls whether run_javascript is available. Default: true.
	// Pointer so an omitted field is distinguishable from explicit false.
	Enabled *bool `toml:"enabled"`
	// Timeout is the per-call wall-clock limit (Go duration). Default: "2s".
	Timeout string `toml:"timeout"`
	// MaxOutputChars caps the returned result length. Default: 16000.
	MaxOutputChars int `toml:"max_output_chars"`
	// MaxInputBytes caps the accepted input payload. Default: 262144 (256 KiB).
	MaxInputBytes int `toml:"max_input_bytes"`
	// MaxConcurrent bounds simultaneous VM executions across all agents (the
	// goja heap is shared with the host process, so concurrent snippets multiply
	// allocation). 0 (or omitted) applies the default of 4; set negative for
	// unlimited.
	MaxConcurrent int `toml:"max_concurrent"`
	// MaxConcurrentPerAgent additionally bounds simultaneous VM executions for a
	// single agent, so no one agent can monopolize the global pool. Default: 0
	// (no per-agent limit; only the global cap applies).
	MaxConcurrentPerAgent int `toml:"max_concurrent_per_agent"`
}

// ScriptEnabled returns whether the run_javascript tool is enabled (default true).
func (c *ScriptConfig) ScriptEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// DecideConfig controls the in-process `decide` tool, which lets an agent put
// typed questions about a JSON state to a decision model instead of answering
// them with chat-model tokens. Off until a decider is named. The state an
// agent passes goes to the decider's provider, an additional data processor.
type DecideConfig struct {
	// Enabled switches the tool off without unnaming the decider. Default: true.
	Enabled *bool `toml:"enabled"`
	// Decider is the [[llm.deciders]] entry the tool calls. Empty = no tool.
	Decider string `toml:"decider"`
}

// TasksConfig controls the shared task board: the task REST endpoints, the
// task_* MCP tools on both servers, and the dashboard's Tasks page. Off by
// default while the feature settles. Changing it needs a restart.
type TasksConfig struct {
	Enabled bool `toml:"enabled"`
}

// DecideEnabled reports whether the decide tool is active: a decider must be
// named and enabled must not be false.
func (c *DecideConfig) DecideEnabled() bool {
	if c.Decider == "" {
		return false
	}
	return c.Enabled == nil || *c.Enabled
}

// SkillsConfig controls skill management (create/update via API, MCP, config
// MCP) and the skill index in each agent's system prompt.
type SkillsConfig struct {
	// MaxBytes caps the size of a single persisted skill file (frontmatter +
	// body). Skill content is written verbatim, so without a bound an authorized
	// caller could exhaust disk. Default: 1048576 (1 MiB). Set negative for no
	// limit.
	MaxBytes int `toml:"max_bytes"`

	// Index lists every skill (name, triggers, and the first description line
	// unless always on) in each agent's system prompt, capped at 8,000 bytes.
	// nil means on. [[agents]] skill_index overrides it per agent.
	Index *bool `toml:"index"`
}

// IndexEnabled reports whether the skill index is on instance-wide.
func (c SkillsConfig) IndexEnabled() bool {
	return c.Index == nil || *c.Index
}

// WebConfig controls built-in web search and URL fetching tools.
type WebConfig struct {
	// Enabled controls whether web tools are available to agents. Default: true.
	// Use a pointer so that an omitted field can be distinguished from an
	// explicit false, allowing applyDefaults to set the value to true when
	// unspecified.
	Enabled *bool           `toml:"enabled"`
	Search  WebSearchConfig `toml:"search"`
	Fetch   WebFetchConfig  `toml:"fetch"`
}

// WebEnabled returns whether the built-in web tools (web_search / web_fetch)
// are enabled. An omitted field defaults to true.
func (c *WebConfig) WebEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// WebSearchConfig configures the web search provider.
type WebSearchConfig struct {
	// Provider selects the search backend: "duckduckgo" (default) or "tavily".
	Provider string `toml:"provider"`
	// APIKey is required for providers that need authentication (e.g. Tavily).
	APIKey string `toml:"api_key"`
	// MaxResults is the default number of search results to return. Default: 5.
	MaxResults int `toml:"max_results"`
}

// WebFetchConfig configures URL fetching and content extraction.
type WebFetchConfig struct {
	// Timeout is the HTTP request timeout as a Go duration string. Default: "30s".
	Timeout string `toml:"timeout"`
	// MaxSizeBytes limits the response body size. Default: 5242880 (5MB).
	MaxSizeBytes int64 `toml:"max_size_bytes"`
	// MaxResponseChars caps the characters of converted-Markdown content returned
	// per web_fetch call; longer pages paginate via start_index. Each pagination
	// round costs a full LLM context re-read, so higher values (e.g. 24000-32000)
	// usually serve a whole article in one call and reduce rounds. Keep well under
	// the model's context window. Default: 8000. Max: 100000.
	MaxResponseChars int `toml:"max_response_chars"`
	// UserAgent is the HTTP User-Agent header. Default: "Denkeeper/1.0 (+https://denkeeper.io)".
	UserAgent string `toml:"user_agent"`
	// RespectRobotsTxt checks robots.txt before fetching. Default: false.
	RespectRobotsTxt bool `toml:"respect_robots_txt"`
	// RespectAgentsTxt checks agents.txt before fetching. Default: false.
	RespectAgentsTxt bool `toml:"respect_agents_txt"`
	// AllowPrivate opens RFC1918, CGNAT and ULA ranges. Default: false.
	AllowPrivate bool `toml:"allow_private"`
	// AllowLoopback opens 127.0.0.0/8, ::1 and localhost. Default: false.
	AllowLoopback bool `toml:"allow_loopback"`
	// AllowedPrivateHosts opens private addresses for these exact host
	// names, IPs or CIDRs only ("nas.lan", "10.0.0.20", "10.0.5.0/28").
	// Default: empty.
	AllowedPrivateHosts []string `toml:"allowed_private_hosts"`
	// AllowedDomains, when non-empty, limits fetches to matching hosts
	// ("example.com" or "*.example.com"). Default: empty.
	AllowedDomains []string `toml:"allowed_domains"`
	// BlockedDomains refuses matching hosts; wins over AllowedDomains.
	BlockedDomains []string `toml:"blocked_domains"`
	// Jina configures optional Jina Reader integration for JS-heavy pages.
	Jina JinaFetchConfig `toml:"jina"`
}

// JinaFetchConfig configures the optional Jina Reader enhanced fetcher.
type JinaFetchConfig struct {
	// Enabled activates Jina Reader as a fallback for JS-heavy pages. Default: false.
	Enabled bool `toml:"enabled"`
}

// BrowserConfig controls the Playwright-based browser automation Docker plugin.
type BrowserConfig struct {
	// Enabled controls whether browser automation is available. Default: false.
	Enabled bool `toml:"enabled"`
	// Image is the Docker/OCI image for the browser plugin. Default: "ghcr.io/temikus/denkeeper-browser:latest".
	Image string `toml:"image"`
	// MemoryLimit is the container memory limit. Default: "512m".
	MemoryLimit string `toml:"memory_limit"`
	// CPULimit is the container CPU limit. Default: "1".
	CPULimit string `toml:"cpu_limit"`
	// ProfileDir is the base directory for per-agent browser profiles, relative to the data directory.
	// Default: "data/browser-profiles".
	ProfileDir string `toml:"profile_dir"`
	// SessionTTL is the duration after which an idle browser session is closed. Default: "10m".
	SessionTTL string `toml:"session_ttl"`
	// MaxPages is the maximum number of concurrent pages per agent. Default: 5.
	MaxPages int `toml:"max_pages"`
	// URLAllowlist restricts which domains the browser can navigate to.
	// Empty list means unrestricted. Supports wildcards: "*.example.com".
	URLAllowlist BrowserURLAllowlist `toml:"url_allowlist"`
}

// BrowserURLAllowlist defines domain restrictions for browser navigation.
type BrowserURLAllowlist struct {
	// Domains is the list of allowed domains. Empty = unrestricted.
	// Supports wildcards: "*.example.com" matches all subdomains.
	Domains []string `toml:"domains"`
}

// SandboxConfig selects the runtime backend for sandboxed (Docker-type) plugins.
type SandboxConfig struct {
	// Runtime selects the sandbox backend: "docker" (default) or "kubernetes".
	Runtime string `toml:"runtime"`
	// Kubernetes holds Kubernetes-specific sandbox settings.
	Kubernetes KubernetesSandboxConfig `toml:"kubernetes"`
}

// KubernetesSandboxConfig configures the Kubernetes sandbox runtime backend.
type KubernetesSandboxConfig struct {
	// Namespace is the Kubernetes namespace for sandbox Pods. Default: "denkeeper-sandboxes".
	Namespace string `toml:"namespace"`
	// Kubeconfig is the path to a kubeconfig file. Empty uses in-cluster config.
	Kubeconfig string `toml:"kubeconfig"`
	// RuntimeClass is the Kubernetes RuntimeClassName for sandbox Pods (e.g. "gvisor", "kata").
	RuntimeClass string `toml:"runtime_class"`
}

// SecurityConfig controls plugin signature verification.
type SecurityConfig struct {
	// TrustedKeys is a list of file paths to PEM-encoded Ed25519 public keys.
	// Plugins signed by any of these keys are trusted.
	TrustedKeys []string `toml:"trusted_keys"`
	// AllowUnsigned controls whether unsigned plugins are allowed. Defaults
	// to true with no trusted_keys and to false when trusted_keys is set.
	AllowUnsigned *bool `toml:"allow_unsigned"`
}

// DiscordConfig configures the Discord bot adapter.
type DiscordConfig struct {
	// Token is the Discord bot token. Required to enable the Discord adapter.
	Token string `toml:"token"`
	// AllowedUsers is a list of Discord user snowflake IDs (as strings) that
	// may interact with the bot. Required when token is set.
	AllowedUsers []string `toml:"allowed_users"`
}

// APIConfig controls the external REST API server.
type APIConfig struct {
	// Enabled controls whether the API server starts. Default: true.
	// Use a pointer so that an omitted field can be distinguished from an
	// explicit false, allowing applyDefaults to set the value to true when
	// unspecified.
	Enabled *bool `toml:"enabled"`

	// Listen is the address to listen on (e.g. "0.0.0.0:8443", ":8080").
	Listen string `toml:"listen"`

	// TLS enables HTTPS. When true, CertFile and KeyFile are required.
	TLS      bool   `toml:"tls"`
	CertFile string `toml:"cert_file"`
	KeyFile  string `toml:"key_file"`

	// CORS configures allowed origins for cross-origin requests.
	// Empty means no CORS headers are sent.
	CORSOrigins []string `toml:"cors_origins"`

	// RateLimit is the maximum requests per second per API key. 0 = unlimited.
	RateLimit float64 `toml:"rate_limit"`

	// Keys defines API keys with scoped permissions.
	Keys []APIKeyConfig `toml:"keys"`

	// Auth configures optional password and OIDC authentication for the dashboard.
	Auth APIAuthConfig `toml:"auth"`

	// LoginRateLimit is the maximum number of password login attempts per IP
	// within LoginRateWindow before requests are rejected with 429.
	// Default: 5. Set to 0 to disable login rate limiting.
	LoginRateLimit *int `toml:"login_rate_limit"`

	// LoginRateWindow is the duration (Go duration string) of the login rate
	// limit window. Default: "15m".
	LoginRateWindow string `toml:"login_rate_window"`

	// WebSocketEnabled controls whether the WebSocket endpoint (GET /api/v1/ws)
	// is available. Default: true. Use a pointer so omitted = true.
	WebSocketEnabled *bool `toml:"websocket_enabled"`

	// WebSocketMaxConnections is the maximum number of concurrent WebSocket
	// connections. 0 = unlimited.
	WebSocketMaxConnections int `toml:"websocket_max_connections"`

	// WebSocketReplayBufferTTL is how long to buffer events for replay after
	// a client disconnects. Parsed as time.Duration. Default: "5m".
	WebSocketReplayBufferTTL string `toml:"websocket_replay_buffer_ttl"`

	// ExternalURL is the publicly-reachable base URL for this instance.
	// Used for constructing OAuth callback URLs for remote MCP tool authorization.
	// If empty, defaults to http(s)://<listen>.
	ExternalURL string `toml:"external_url"`

	// Timezone is the IANA timezone name used for evaluating cron schedule
	// expressions (e.g. "America/New_York", "Europe/London") and as the
	// default timezone for injected date metadata (system-prompt date line,
	// scheduled-message headers); agents may override the latter via their
	// own timezone field. Default: "UTC". Cron evaluation changes take
	// effect after restart; date-metadata changes apply on hot-reload.
	Timezone string `toml:"timezone"`

	// OnboardingDismissed hides the onboarding checklist on the Overview page.
	// Set automatically via POST /api/v1/onboarding/dismiss.
	OnboardingDismissed bool `toml:"onboarding_dismissed"`

	// WizardCompleted indicates the post-auth setup wizard has been completed
	// (or skipped). Set via POST /api/v1/onboarding/wizard-complete.
	WizardCompleted bool `toml:"wizard_completed"`

	// WizardSkipped records that the wizard was left with "Set up later"
	// rather than finished, so the dashboard keeps offering to resume it.
	// Set via POST /api/v1/onboarding/wizard-skip; wizard-complete clears it.
	WizardSkipped bool `toml:"wizard_skipped"`

	// MCPServer configures the MCP server endpoint that allows external MCP
	// clients (Claude Code, other AI tools) to interact with Denkeeper agents.
	MCPServer APIMCPServerConfig `toml:"mcp_server"`
}

// APIMCPServerConfig controls the MCP server endpoint exposed at /api/v1/mcp.
type APIMCPServerConfig struct {
	// Enabled controls whether the MCP server endpoint is active. Default: false (opt-in).
	Enabled *bool `toml:"enabled"`

	// SessionTimeout is the idle session cleanup duration (Go duration string). Default: "30m".
	SessionTimeout string `toml:"session_timeout"`

	// Transport selects the MCP transport: "streamable" (default) or "sse" (legacy).
	Transport string `toml:"transport"`

	// ChatTimeout is the maximum time for a single chat tool call (Go duration string). Default: "2m".
	ChatTimeout string `toml:"chat_timeout"`

	// Stateless disables session tracking when true. Default: false.
	Stateless bool `toml:"stateless"`
}

// IsEnabled returns whether the API server should start. After applyDefaults
// the pointer is always non-nil, but this method is safe to call at any stage.
func (a *APIConfig) IsEnabled() bool {
	return a.Enabled == nil || *a.Enabled
}

// IsWebSocketEnabled returns whether the WebSocket endpoint should be
// registered. After applyDefaults the pointer is always non-nil.
func (a *APIConfig) IsWebSocketEnabled() bool {
	return a.WebSocketEnabled == nil || *a.WebSocketEnabled
}

// IsMCPServerEnabled returns whether the MCP server endpoint should be active.
// Defaults to false (opt-in) when the pointer is nil.
func (a *APIConfig) IsMCPServerEnabled() bool {
	return a.MCPServer.Enabled != nil && *a.MCPServer.Enabled
}

// MCPServerSessionTimeout parses and returns the MCP session timeout duration.
// Returns 30m if the value is empty or unparseable.
func (a *APIConfig) MCPServerSessionTimeout() time.Duration {
	if a.MCPServer.SessionTimeout == "" {
		return 30 * time.Minute
	}
	d, err := time.ParseDuration(a.MCPServer.SessionTimeout)
	if err != nil {
		return 30 * time.Minute
	}
	return d
}

// MCPServerChatTimeout parses and returns the MCP chat tool idle timeout.
// This bounds the gap between progress events (tool rounds, streamed
// content), not the total turn duration — a turn that keeps making progress
// may run longer. Note that a pending tool approval emits no events, so a
// human approval wait longer than this timeout cancels the turn.
// Returns 2m if the value is empty or unparseable.
func (a *APIConfig) MCPServerChatTimeout() time.Duration {
	if a.MCPServer.ChatTimeout == "" {
		return 2 * time.Minute
	}
	d, err := time.ParseDuration(a.MCPServer.ChatTimeout)
	if err != nil {
		return 2 * time.Minute
	}
	return d
}

// GetLoginRateLimit returns the configured login rate limit, defaulting to 5.
// A value of 0 means unlimited (rate limiting disabled).
func (a *APIConfig) GetLoginRateLimit() int {
	if a.LoginRateLimit == nil {
		return 5
	}
	return *a.LoginRateLimit
}

// GetLoginRateWindow parses and returns the login rate limit window duration.
// Returns 15m if the value is empty or unparseable.
func (a *APIConfig) GetLoginRateWindow() time.Duration {
	if a.LoginRateWindow == "" {
		return 15 * time.Minute
	}
	d, err := time.ParseDuration(a.LoginRateWindow)
	if err != nil {
		return 15 * time.Minute
	}
	return d
}

// WebSocketReplayTTL parses and returns the replay buffer TTL duration.
// Returns 5m if the value is empty or unparseable.
func (a *APIConfig) WebSocketReplayTTL() time.Duration {
	if a.WebSocketReplayBufferTTL == "" {
		return 5 * time.Minute
	}
	d, err := time.ParseDuration(a.WebSocketReplayBufferTTL)
	if err != nil {
		return 5 * time.Minute
	}
	return d
}

// APIAuthConfig configures password and OIDC authentication.
type APIAuthConfig struct {
	// PasswordHash is a bcrypt hash of the dashboard password. Generated via `denkeeper passwd`.
	PasswordHash string `toml:"password_hash"`
	// SessionSecret is a hex-encoded AES key (≥32 bytes) for encrypting session cookies.
	// Required when either password or OIDC auth is configured.
	SessionSecret string `toml:"session_secret"`
	// SessionMaxAge is the session cookie lifetime as a Go duration string. Default: "24h".
	SessionMaxAge string `toml:"session_max_age"`
	// PreferredLoginMethod controls which login method is shown first on the login page.
	// Values: "auto" (default), "password", "apikey".
	PreferredLoginMethod string `toml:"preferred_login_method"`
	// SessionRecordRetention is how long to keep session records after expiry. Default: "720h" (30 days).
	SessionRecordRetention string `toml:"session_record_retention"`
	// OIDC configures optional OpenID Connect SSO.
	OIDC OIDCConfig `toml:"oidc"`
}

// OIDCConfig configures the OpenID Connect SSO provider.
type OIDCConfig struct {
	// Enabled activates OIDC login.
	Enabled bool `toml:"enabled"`
	// Issuer is the OIDC discovery URL (e.g. "https://accounts.google.com").
	Issuer string `toml:"issuer"`
	// ClientID is the OAuth2 client ID.
	ClientID string `toml:"client_id"`
	// ClientSecret is the OAuth2 client secret.
	ClientSecret string `toml:"client_secret"`
	// RedirectURL is the callback URL (e.g. "https://myserver/auth/callback").
	RedirectURL string `toml:"redirect_url"`
	// Scopes requested from the OIDC provider. Default: ["openid", "email", "profile"].
	Scopes []string `toml:"scopes"`
	// AllowedEmails restricts login to these email addresses (case-insensitive).
	// Required when OIDC is enabled.
	AllowedEmails []string `toml:"allowed_emails"`
}

// APIKeyConfig defines a single API key with named scopes.
type APIKeyConfig struct {
	// Name is a human-readable label for this key.
	Name string `toml:"name"`

	// Key is the secret API key value. Loaded from config or env.
	Key string `toml:"key"`

	// Scopes controls what this key can access. The valid values are the
	// keys of scope.Valid (internal/scope); "admin" implies all of them.
	Scopes []string `toml:"scopes"`
}

// AgentInstanceConfig defines a named agent with its own persona, skills,
// LLM model, permission tier, and adapter bindings. Multiple agents can
// run within a single denkeeper instance.
type AgentInstanceConfig struct {
	// Name is a unique identifier for this agent. One agent must be named "default".
	Name string `toml:"name"`

	// Description is a human-readable summary of the agent's purpose.
	Description string `toml:"description"`

	// PersonaDir is the path to the agent's persona directory (SOUL.md, USER.md, MEMORY.md).
	PersonaDir string `toml:"persona_dir"`

	// SkillsDir overrides the global skills directory for this agent. If empty,
	// the global skills directory is used. Agent-specific skills in
	// <persona_dir>/skills/ are always loaded and override global skills by name.
	SkillsDir string `toml:"skills_dir"`

	// Adapters lists the adapter bindings for this agent.
	// "telegram" — wildcard: all messages on that adapter go to this agent.
	// "telegram:12345" — specific: only messages from that chat ID.
	Adapters []string `toml:"adapters"`

	// LLMProvider overrides the global default_provider for this agent.
	// Must match a registered provider name (e.g. "anthropic", "openrouter", "openai", "ollama").
	LLMProvider string `toml:"llm_provider"`

	// LLMModel overrides the global default_model for this agent.
	LLMModel string `toml:"llm_model"`

	// MaxOutputTokens overrides llm.max_output_tokens for this agent.
	// 0 inherits the global value.
	MaxOutputTokens int `toml:"max_output_tokens"`

	// SessionTier overrides the global session.tier for this agent.
	SessionTier string `toml:"session_tier"`

	// Timezone overrides api.timezone for this agent's injected date metadata
	// (the system-prompt date line and scheduled-message headers). IANA name,
	// e.g. "Australia/Sydney". Precedence: agent > api.timezone > UTC.
	// Does not affect cron evaluation (that remains api.timezone, restart-only).
	Timezone string `toml:"timezone"`

	// SkillIndex overrides [skills] index for this agent. nil inherits it.
	SkillIndex *bool `toml:"skill_index"`

	// AlwaysOnSkills names skills whose full body goes into every turn. Other
	// skills get theirs on a command or scheduled turn, and otherwise when the
	// agent calls skill_load. Operator-only: agents cannot change this list.
	AlwaysOnSkills []string `toml:"always_on_skills"`

	// BrowserURLAllowlist overrides the global browser URL allowlist for this agent.
	// If set, only these domains are reachable. Supports wildcards: "*.example.com".
	BrowserURLAllowlist []string `toml:"browser_url_allowlist"`

	// AutoApproveTools lists MCP tool names this agent may call without any
	// approval — the whole chain (auto-approve → supervisor → human) is
	// skipped. These "config"-scoped rules are checked before session and
	// permanent rules, survive DB resets, and ship with the agent definition.
	// They are read-only at runtime: the REST API rejects scope "config" on
	// create and config rules carry no ID to delete, so changing the list
	// means editing this file and reloading.
	//
	// Only meaningful when session_tier = "supervised" (autonomous agents skip
	// approval entirely, restricted agents have no tool loop). Setting it on
	// another tier is allowed but inert, so the list need not be re-entered
	// when a tier is flipped via PATCH /api/v1/agents/{name}.
	//
	// persona_memory_manage and persona_update also take "tool:operation"
	// (e.g. "persona_memory_manage:append", "persona_update:user"), which
	// covers that one operation or section; the bare name covers all of them.
	AutoApproveTools []string `toml:"auto_approve_tools"`

	// CostLimitSoft overrides the global cost_limit_soft for this agent.
	// Nil means inherit global. 0 means disabled.
	CostLimitSoft *float64 `toml:"cost_limit_soft"`

	// CostLimitHard overrides the global cost_limit_hard for this agent.
	// Nil means inherit global. 0 means disabled.
	CostLimitHard *float64 `toml:"cost_limit_hard"`

	// MaxContextMessages limits the number of conversation messages included in
	// the LLM context window. When a conversation exceeds this limit, only the
	// most recent N messages are sent. 0 means use the default (50).
	MaxContextMessages int `toml:"max_context_messages"`

	// MaxToolRounds limits the number of tool-call rounds per message.
	// 0 means use the default (50). The REST API requires >= 1; the zero
	// default sentinel is only valid in TOML config (at startup).
	MaxToolRounds int `toml:"max_tool_rounds"`

	// Fallbacks overrides the global [[llm.fallback]] rules for this agent.
	// When non-empty, these rules replace (not merge with) the global fallbacks.
	Fallbacks []FallbackConfig `toml:"fallback"`

	// Supervisor names another agent that reviews tool calls before execution.
	// Only meaningful when session_tier = "supervised". The supervisor agent
	// must exist, must not itself require supervision (no cycles), and should
	// use session_tier = "autonomous".
	Supervisor string `toml:"supervisor"`

	// SupervisorTimeout overrides the default timeout (30s) for the
	// supervisor's LLM review call. On timeout, escalates to human.
	SupervisorTimeout string `toml:"supervisor_timeout"`

	// SupervisorContextMessages overrides the default number (5) of recent
	// conversation messages included in the supervisor's review prompt.
	SupervisorContextMessages int `toml:"supervisor_context_messages"`

	// SupervisorBodyExcerptLen overrides the max characters of skill body
	// included in the supervisor review prompt (default 500; 0 = use default).
	SupervisorBodyExcerptLen int `toml:"supervisor_body_excerpt_len"`

	// SupervisorToolDescLen overrides the max characters of the MCP tool
	// description included in the supervisor review prompt (default 1000;
	// 0 = use default).
	SupervisorToolDescLen int `toml:"supervisor_tool_desc_len"`

	// SupervisorMaxArgsBytes caps the tool-call arguments sent for supervisor
	// review (default 16384; 0 = use default). Larger calls skip the review
	// and go straight to human approval.
	SupervisorMaxArgsBytes int `toml:"supervisor_max_args_bytes"`

	// SupervisorDecider names an [[llm.deciders]] entry that scores each
	// supervised tool call before the LLM supervisor. Only meaningful when the
	// effective session tier is "supervised".
	SupervisorDecider string `toml:"supervisor_decider"`

	// SupervisorDeciderMode is "shadow" (default): the decider runs and is
	// audited but never changes the outcome. "enforce": a verdict past a
	// threshold approves or denies the call; anything else escalates.
	SupervisorDeciderMode string `toml:"supervisor_decider_mode"`

	// SupervisorDeciderApproveAt / DenyAt are the probability thresholds the
	// decider's verdict is computed against (defaults 0.95 / 0.05). Every
	// answer >= approve_at approves; any answer <= deny_at denies.
	SupervisorDeciderApproveAt float64 `toml:"supervisor_decider_approve_at"`
	SupervisorDeciderDenyAt    float64 `toml:"supervisor_decider_deny_at"`

	// ReviewerModel is the LLM model used for post-turn reviews. If empty,
	// post-turn review is disabled for this agent.
	ReviewerModel string `toml:"reviewer_model"`

	// ReviewerProvider is the LLM provider for the reviewer. If empty,
	// inherits the agent's own llm_provider.
	ReviewerProvider string `toml:"reviewer_provider"`

	// ReviewMaxIterations limits the reviewer's tool-call rounds. 0 means
	// use the default (6).
	ReviewMaxIterations int `toml:"review_max_iterations"`

	// ReviewTimeout is the maximum duration for a review pass (e.g. "2m").
	// 0 or empty means use the default (2m).
	ReviewTimeout string `toml:"review_timeout"`

	// NudgeMemoryInterval is the number of user turns between automatic
	// memory review nudges. 0 means disabled.
	NudgeMemoryInterval int `toml:"nudge_memory_interval"`

	// NudgeSkillInterval is the number of tool-call rounds between automatic
	// skill review nudges. 0 means disabled.
	NudgeSkillInterval int `toml:"nudge_skill_interval"`
}

// ChannelConfig defines a named routing endpoint that binds adapter chats to an
// agent with explicit session identity. Channels decouple conversations from the
// rigid 1:1 agent-adapter binding, enabling session switching and cross-adapter
// session sharing.
type ChannelConfig struct {
	// Name is a unique identifier for this channel.
	Name string `toml:"name"`

	// Agent is the name of the agent that handles messages on this channel.
	Agent string `toml:"agent"`

	// Adapters lists the adapter bindings for this channel, using the same
	// format as AgentInstanceConfig.Adapters: "telegram" (wildcard) or
	// "telegram:12345" (specific). Multiple bindings enable cross-adapter
	// session sharing. An empty list means the channel is reachable only via
	// /session command or the API.
	Adapters []string `toml:"adapters"`

	// Delivery controls how scheduled messages are delivered through this
	// channel's adapter bindings. "single" (default) picks the first specific
	// binding; "broadcast" delivers through all specific bindings.
	Delivery string `toml:"delivery"`

	// SessionMode controls conversation persistence: "persistent" (default)
	// maintains a single conversation per channel; "ephemeral" creates a
	// fresh conversation for each interaction.
	SessionMode string `toml:"session_mode"`

	// Implicit is true when the channel was auto-synthesized from an agent's
	// adapter bindings (backward compatibility). Not set via TOML — only
	// populated by synthesizeChannels(). Implicit channels are hidden from
	// /session listings.
	Implicit bool `toml:"-"`
}

// VoiceConfig controls speech-to-text and text-to-speech.
type VoiceConfig struct {
	STTProvider    string            `toml:"stt_provider"`     // "openai" or "" (disabled)
	TTSProvider    string            `toml:"tts_provider"`     // "openai" or "" (disabled)
	TTSVoice       string            `toml:"tts_voice"`        // e.g. "alloy"
	AutoVoiceReply bool              `toml:"auto_voice_reply"` // reply with voice when user sends voice
	OpenAI         VoiceOpenAIConfig `toml:"openai"`
}

type VoiceOpenAIConfig struct {
	APIKey string `toml:"api_key"`
}

// MCPConfig holds global MCP settings that apply to all tool servers.
type MCPConfig struct {
	// RequestTimeoutSecs is the default per-request timeout for individual MCP calls
	// (applied via context deadline, not http.Client.Timeout). Default: 30.
	RequestTimeoutSecs int `toml:"request_timeout_secs"`
	// SSEKeepAliveSecs is the TCP keepalive interval for SSE connections. Default: 15.
	SSEKeepAliveSecs int `toml:"sse_keep_alive_secs"`
	// AutoRestart enables automatic restart of crashed MCP servers. Default: true.
	AutoRestart *bool `toml:"auto_restart"`
	// MaxRestartAttempts is the number of quick consecutive restart attempts
	// (1s, 2s, 4s, ...) before retries slow down to max_restart_backoff pacing.
	// A server is never disabled for failing health checks. Default: 3.
	MaxRestartAttempts int `toml:"max_restart_attempts"`
	// MaxRestartBackoff caps the wait between restart attempts once
	// max_restart_attempts is used up. The wait starts at 30s and doubles.
	// Default: "5m".
	MaxRestartBackoff string `toml:"max_restart_backoff"`
	// RestartCooldown is the duration a server must stay connected before its
	// consecutive failure counter resets (e.g. "5m"). Default: "5m".
	RestartCooldown string `toml:"restart_cooldown"`
	// DrainTimeout is how long teardown (remove/disable/restart/reconfigure)
	// waits for a server's in-flight tool calls to finish before forcing the
	// transport closed. Defaults to "35s" — just above the engine's 30s
	// per-tool-call timeout, so a call that is going to complete gets to.
	// Expiry forces the close and emits a forced_close audit event.
	DrainTimeout string `toml:"drain_timeout"`
	// HealthFailThreshold is the number of consecutive health-probe failures
	// required before a health_fail audit event is emitted for remote
	// (sse/http) servers, so transient network drops don't pollute the audit
	// log. Local stdio servers always emit on the first failure. Default: 3.
	HealthFailThreshold int `toml:"health_fail_threshold"`
	// InitRetryAttempts is the number of times to retry the initial connection
	// to a remote MCP server at startup before giving up. Applies only to
	// sse/http transports. Default: 5. Set to 1 to disable retries.
	InitRetryAttempts int `toml:"init_retry_attempts"`
	// InitRetryBackoff is the base backoff between initial-connection retries
	// (e.g. "2s"). Each attempt doubles the delay up to 30s. Default: "2s".
	InitRetryBackoff string `toml:"init_retry_backoff"`
	// URLAllowlist restricts which hosts SSE tool servers may connect to.
	// Supports wildcards (e.g. "*.internal.corp"). Empty = all non-blocked hosts allowed.
	URLAllowlist []string `toml:"url_allowlist"`
	// EnvPassthrough names additional parent-process environment variables to
	// forward into every stdio MCP subprocess, on top of the built-in non-secret
	// allowlist. Secret-bearing names (DENKEEPER_* and the forbidden-pattern
	// denylist) are always filtered out even if listed here.
	EnvPassthrough []string `toml:"env_passthrough"`
	// AllowedCommands, when non-empty, is the exact list of stdio commands a
	// tool added or updated at runtime (config MCP tool_add, REST, external
	// MCP) may run, compared on the full string. Tools in this file are not
	// checked. Empty = no allowlist, except that a REST key without the admin
	// scope may then not add or update a stdio tool at all. Restart-only.
	AllowedCommands []string `toml:"allowed_commands"`
}

// ToolConfig defines an MCP tool server to spawn.
type ToolConfig struct {
	Enabled            *bool             `toml:"enabled"` // nil = true (default); explicit false = disabled
	Command            string            `toml:"command"`
	Args               []string          `toml:"args"`
	Env                map[string]string `toml:"env"`
	Transport          string            `toml:"transport"`            // "stdio" (default) or "sse"
	URL                string            `toml:"url"`                  // required for sse transport
	Headers            map[string]string `toml:"headers"`              // optional HTTP headers for sse
	RequestTimeoutSecs int               `toml:"request_timeout_secs"` // per-server override (0 = use global)
	SSEKeepAliveSecs   int               `toml:"sse_keep_alive_secs"`  // per-server override (0 = use global)

	// OAuth fields — only valid when Transport is "sse".
	Auth         string   `toml:"auth"`          // "" (none) or "oauth"
	ClientID     string   `toml:"client_id"`     // pre-registered OAuth client ID (optional)
	ClientSecret string   `toml:"client_secret"` // pre-registered OAuth client secret (optional)
	Scopes       []string `toml:"scopes"`        // OAuth scopes to request (optional)

	// Tool filtering — MCP tool names to exclude from the LLM tool payload.
	DisabledTools []string `toml:"disabled_tools"`

	// Idempotent marks every tool on this server as safe to memoize within one
	// turn (identical name+args returns the cached result instead of
	// re-executing). nil = false (default): external tools are assumed to have
	// side effects unless the operator says otherwise. Only set this on servers
	// whose tools are ALL read-only.
	Idempotent *bool `toml:"idempotent"`

	// IdempotentTools names specific tools on this server that are safe to
	// memoize, for servers that mix read and write tools. Union with Idempotent.
	IdempotentTools []string `toml:"idempotent_tools"`

	// TrustAnnotations extends memoization eligibility to tools this server
	// itself marks read-only via the MCP readOnlyHint annotation. Off by
	// default: the MCP spec treats annotations as untrusted hints, so trusting
	// them is an explicit per-server operator decision — "I trust this
	// server's self-description". Union with Idempotent/IdempotentTools.
	// Only readOnlyHint qualifies (idempotentHint still permits state-changing
	// first calls, which memoization must never skip).
	TrustAnnotations bool `toml:"trust_annotations"`

	// PinDescriptors controls what happens when a tool's description,
	// schemas or annotations differ from the pinned copy. nil or true (the
	// default) disables the tool until an operator re-pins it; false only
	// warns. A readOnlyHint flip to true is never trusted before a re-pin.
	PinDescriptors *bool `toml:"pin_descriptors"`

	// EnvPassthrough names additional parent-process environment variables to
	// forward into this stdio server's subprocess, on top of the built-in
	// non-secret allowlist and the global [mcp] env_passthrough. Secret-bearing
	// names (DENKEEPER_* and the forbidden-pattern denylist) are always filtered
	// out even if listed here.
	EnvPassthrough []string `toml:"env_passthrough"`

	// Guidance is operator-authored prose about this server's argument
	// conventions, injected into the system prompt of every agent that can call
	// its tools. Server-level facts only (ID provenance, forbidden grammar,
	// fields the API accepts but that must be omitted) — workflow belongs in
	// skills. Capped at MaxToolGuidanceBytes: rejected past the cap on the CRUD
	// path, truncated at load. Operator-authored only; agents must never gain a
	// writer for it (it lands in every agent's prompt, including supervised
	// ones, so an agent-writable field would be a self-directed injection
	// channel).
	Guidance string `toml:"guidance"`

	// Unsafe options.
	AllowLoopback bool `toml:"allow_loopback"` // bypass SSRF loopback block (localhost/127.x/::1)
}

// IsEnabled returns whether the tool server is enabled.
func (tc ToolConfig) IsEnabled() bool {
	return tc.Enabled == nil || *tc.Enabled
}

// PinsDescriptors reports whether descriptor drift disables a tool. Unset
// means true.
func (tc ToolConfig) PinsDescriptors() bool {
	return tc.PinDescriptors == nil || *tc.PinDescriptors
}

// IsIdempotentTool reports whether the named tool is declared idempotent,
// either via the server-wide Idempotent flag or the per-tool IdempotentTools list.
func (tc ToolConfig) IsIdempotentTool(name string) bool {
	if tc.Idempotent != nil && *tc.Idempotent {
		return true
	}
	for _, t := range tc.IdempotentTools {
		if t == name {
			return true
		}
	}
	return false
}

// PluginConfig defines a denkeeper plugin with explicit capability declarations.
// Unlike [tools.*] entries (raw MCP servers), plugins participate in permission
// checks and lifecycle management.
type PluginConfig struct {
	// Type is the execution strategy: "subprocess" or "docker".
	Type    string            `toml:"type"`
	Command string            `toml:"command"`
	Args    []string          `toml:"args"`
	Env     map[string]string `toml:"env"`
	// Capabilities declares contracts this plugin satisfies.
	// Currently only "tools" is meaningful — registers the plugin as an MCP server.
	Capabilities []string `toml:"capabilities"`

	// Docker-specific fields (only used when type = "docker").

	// Image is the Docker/OCI image to run (e.g. "myregistry/mcp-plugin:v1").
	// Required for docker plugins.
	Image string `toml:"image"`
	// MemoryLimit is the container memory limit (e.g. "256m", "1g").
	// Passed directly to --memory. Optional; no limit if empty.
	MemoryLimit string `toml:"memory_limit"`
	// CPULimit is the container CPU limit (e.g. "0.5", "2").
	// Passed directly to --cpus. Optional; no limit if empty.
	CPULimit string `toml:"cpu_limit"`
	// Network is the Docker network mode. Defaults to "none" (fully isolated).
	// Valid values: "none", "host", "bridge", or a named network.
	Network string `toml:"network"`
	// Volumes is a list of bind mounts in Docker format ("host:container[:ro]").
	Volumes []string `toml:"volumes"`
}

// SessionConfig controls the default permission tier for agent sessions.
type SessionConfig struct {
	Tier string `toml:"tier"` // "supervised" (default), "autonomous", "restricted"

	// ApprovalTimeout is how long to wait for operator approval before timing
	// out. Accepts Go duration strings (e.g. "5m", "30s"). Default: "5m".
	ApprovalTimeout string `toml:"approval_timeout"`

	// ApprovalRetries is the number of times to re-submit a timed-out approval
	// before reporting failure to the LLM. Default: 0 (no retries).
	ApprovalRetries int `toml:"approval_retries"`
}

type AgentConfig struct {
	PersonaDir string `toml:"persona_dir"`
	SkillsDir  string `toml:"skills_dir"` // defaults to ~/.denkeeper/skills
}

type TelegramConfig struct {
	Token        string  `toml:"token"`
	AllowedUsers []int64 `toml:"allowed_users"`
}

type LLMConfig struct {
	DefaultProvider       string                   `toml:"default_provider"`
	DefaultModel          string                   `toml:"default_model"`
	Providers             []ProviderInstanceConfig `toml:"providers"`
	OpenRouter            OpenRouterConfig         `toml:"openrouter"`
	Ollama                OllamaConfig             `toml:"ollama"`
	Anthropic             AnthropicConfig          `toml:"anthropic"`
	OpenAI                OpenAIConfig             `toml:"openai"`
	MaxCostPerSession     float64                  `toml:"max_cost_per_session"` // Deprecated: use CostLimitHard.
	CostLimitSoft         float64                  `toml:"cost_limit_soft"`
	CostLimitHard         float64                  `toml:"cost_limit_hard"`
	StreamIdleTimeoutSecs int                      `toml:"stream_idle_timeout_secs"`
	Fallbacks             []FallbackConfig         `toml:"fallback"`
	Deciders              []DeciderConfig          `toml:"deciders"`

	// MaxOutputTokens caps each completion. 0 = provider default (4096 for
	// Anthropic, unset elsewhere). Above the model's limit, the provider 400s.
	MaxOutputTokens int `toml:"max_output_tokens"`
}

// DeciderConfig names a non-generative decision model (e.g. typesafe/jev-1.13)
// served by a decision-capable provider instance. Deciders cannot chat, so
// they are never selectable as an agent model. Inputs sent to a decider (tool
// arguments, conversation excerpts) go to that provider's upstream.
type DeciderConfig struct {
	Name           string `toml:"name"`
	Provider       string `toml:"provider"`
	Model          string `toml:"model"`
	Timeout        string `toml:"timeout"`          // default "5s"
	MaxInputTokens int    `toml:"max_input_tokens"` // default 30000; oversize inputs are refused, never truncated
}

// Default decider knobs. Jev's context is 262,144 tokens, so 30k is a cost
// bound, not the model's. Supervisor reviews get a lower per-model budget
// (llm.Decider.WithinDefaultMode).
const (
	DefaultDeciderTimeout        = "5s"
	DefaultDeciderMaxInputTokens = 30000
)

// decisionProviderTypes are the provider types whose client implements
// llm.DecisionProvider.
var decisionProviderTypes = map[string]bool{"openrouter": true}

// ServesDecisions reports whether a provider type can back a decider.
func ServesDecisions(providerType string) bool { return decisionProviderTypes[providerType] }

// ApplyDeciderDefaults fills an omitted timeout and max_input_tokens.
func ApplyDeciderDefaults(d *DeciderConfig) {
	if d.Timeout == "" {
		d.Timeout = DefaultDeciderTimeout
	}
	if d.MaxInputTokens == 0 {
		d.MaxInputTokens = DefaultDeciderMaxInputTokens
	}
}

// ProviderInstanceConfig defines a named LLM provider instance.
// Multiple instances of the same type are allowed (e.g. two OpenAI-compatible endpoints).
type ProviderInstanceConfig struct {
	Name         string `toml:"name"         json:"name"`
	Type         string `toml:"type"         json:"type"` // "anthropic", "openai", "openrouter", "ollama"
	APIKey       string `toml:"api_key"      json:"-"`
	BaseURL      string `toml:"base_url"     json:"base_url,omitempty"`
	Organization string `toml:"organization" json:"organization,omitempty"` // openai-specific
	// AllowInsecureBaseURL lets a keyed provider use plain http to a non-loopback
	// host, such as a LAN vLLM or LiteLLM server. See InsecureBaseURL.
	AllowInsecureBaseURL bool `toml:"allow_insecure_base_url" json:"allow_insecure_base_url,omitempty"`

	CostLimitSoft         *float64                    `toml:"cost_limit_soft"            json:"cost_limit_soft,omitempty"`
	CostLimitHard         *float64                    `toml:"cost_limit_hard"            json:"cost_limit_hard,omitempty"`
	DefaultRatePerKTokens *float64                    `toml:"default_rate_per_1k_tokens" json:"default_rate_per_1k_tokens,omitempty"`
	ModelPrices           map[string]ModelPriceConfig `toml:"model_prices"               json:"model_prices,omitempty"`
}

// ProviderNames returns the names of all configured provider instances.
func (l *LLMConfig) ProviderNames() []string {
	names := make([]string, len(l.Providers))
	for i, p := range l.Providers {
		names[i] = p.Name
	}
	return names
}

// HasProvider returns true if a provider with the given name is configured.
func (l *LLMConfig) HasProvider(name string) bool {
	for _, p := range l.Providers {
		if p.Name == name {
			return true
		}
	}
	return false
}

// AnthropicConfig configures the Anthropic direct LLM provider.
type AnthropicConfig struct {
	// APIKey is the Anthropic API key (sk-ant-...). Required to enable the provider.
	APIKey string `toml:"api_key"`
	// BaseURL overrides the default API endpoint. Useful for Bedrock/Vertex proxies.
	BaseURL string `toml:"base_url"`
	// AllowInsecureBaseURL: see ProviderInstanceConfig.
	AllowInsecureBaseURL bool `toml:"allow_insecure_base_url"`
}

// OpenAIConfig configures the OpenAI-compatible LLM provider.
// Works with OpenAI, Azure OpenAI, vLLM, LiteLLM, and any OpenAI-format endpoint.
type OpenAIConfig struct {
	// APIKey is the OpenAI API key. Required to enable the provider.
	APIKey string `toml:"api_key"`
	// BaseURL overrides the default API endpoint. Useful for Azure, vLLM, etc.
	BaseURL string `toml:"base_url"`
	// Organization is the optional OpenAI organization ID.
	Organization string `toml:"organization"`
	// AllowInsecureBaseURL: see ProviderInstanceConfig.
	AllowInsecureBaseURL bool `toml:"allow_insecure_base_url"`
}

// FallbackConfig defines a single fallback rule for the LLM router.
// Rules are evaluated in declaration order; first match wins per trigger type.
type FallbackConfig struct {
	Trigger    string  `toml:"trigger"     json:"trigger"`               // "error" | "rate_limit" | "cost_limit"
	Action     string  `toml:"action"      json:"action"`                // "switch_provider" | "switch_model" | "wait_and_retry"
	Provider   string  `toml:"provider"    json:"provider,omitempty"`    // required for switch_provider
	Model      string  `toml:"model"       json:"model,omitempty"`       // required for switch_model; optional for switch_provider
	Scope      string  `toml:"scope"       json:"scope,omitempty"`       // "soft" | "hard" — required for cost_limit
	Threshold  float64 `toml:"threshold"   json:"threshold,omitempty"`   // Deprecated: legacy low_funds field, auto-migrated on load.
	MaxRetries int     `toml:"max_retries" json:"max_retries,omitempty"` // required for wait_and_retry
	Backoff    string  `toml:"backoff"     json:"backoff,omitempty"`     // "exponential" (default) | "constant"
}

type OpenRouterConfig struct {
	APIKey    string                 `toml:"api_key"`
	Reasoning OpenRouterReasoningCfg `toml:"reasoning"`

	// ProviderOrder is an explicit preference list of OpenRouter upstream
	// provider slugs/names (e.g. "moonshotai") that overrides sticky routing
	// when set. Usually unnecessary — sticky routing (below) discovers the
	// right provider automatically.
	// See https://openrouter.ai/docs/features/provider-routing
	ProviderOrder []string `toml:"provider_order" json:"provider_order,omitempty"`
	// ProviderAllowFallbacks, when non-nil, controls whether OpenRouter may fall
	// back to providers outside ProviderOrder. Leave unset (nil) to keep
	// OpenRouter's default (fallbacks allowed) — preferred for resilience.
	ProviderAllowFallbacks *bool `toml:"provider_allow_fallbacks" json:"provider_allow_fallbacks,omitempty"`
	// ProviderIgnore lists OpenRouter upstream slugs (e.g. "inceptron") never
	// to route to. Sent on every request, alongside order and sticky routing.
	// Use it to skip an upstream that mangles responses, such as one that
	// drops tool-call arguments.
	ProviderIgnore []string `toml:"provider_ignore" json:"provider_ignore,omitempty"`
	// ProviderSticky enables sticky provider routing (default ON). After a
	// successful response the served upstream provider is preferred for
	// ProviderStickyTTL, so the upstream's automatic prompt caching keeps
	// hitting instead of being scattered across providers. Upstream errors
	// (429/5xx/network) reset the preference; caller cancellation and 4xx
	// client errors leave it intact.
	ProviderSticky *bool `toml:"provider_sticky" json:"provider_sticky,omitempty"`
	// ProviderStickyTTL is how long to prefer the last-served provider, as a Go
	// duration string (e.g. "1h", "30m"). Defaults to "1h" when sticky is on.
	ProviderStickyTTL string `toml:"provider_sticky_ttl" json:"provider_sticky_ttl,omitempty"`
}

// ResolveStickyTTL returns the effective sticky-routing window: zero when
// sticky routing is disabled, otherwise ProviderStickyTTL (default 1h). The
// duration string is validated at config-load time, so parse errors here fall
// back to the default rather than failing.
func (o OpenRouterConfig) ResolveStickyTTL() time.Duration {
	if o.ProviderSticky != nil && !*o.ProviderSticky {
		return 0
	}
	if o.ProviderStickyTTL != "" {
		if d, err := time.ParseDuration(o.ProviderStickyTTL); err == nil && d > 0 {
			return d
		}
	}
	return time.Hour
}

// OpenRouterReasoningCfg controls the reasoning parameter sent to OpenRouter.
// See https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
type OpenRouterReasoningCfg struct {
	// Enabled activates reasoning with model defaults. Inferred true when
	// Effort or MaxTokens is set.
	Enabled *bool `toml:"enabled" json:"enabled,omitempty"`
	// Effort sets the reasoning effort level: "xhigh", "high", "medium",
	// "low", "minimal", "none". Mutually exclusive with MaxTokens.
	Effort string `toml:"effort" json:"effort,omitempty"`
	// MaxTokens sets the reasoning token budget. Mutually exclusive with Effort.
	MaxTokens int `toml:"max_tokens" json:"max_tokens,omitempty"`
	// Exclude omits reasoning from the response (tokens are still billed).
	Exclude *bool `toml:"exclude" json:"exclude,omitempty"`
}

// OllamaConfig configures the local Ollama LLM provider.
type OllamaConfig struct {
	// BaseURL is the Ollama server address. Defaults to http://localhost:11434.
	BaseURL string `toml:"base_url"`
}

// MemoryConfig configures conversation persistence and retention.
type MemoryConfig struct {
	DBPath string `toml:"db_path"`
	// RetentionDays is how long conversations are kept. 0 = unlimited. Default 90.
	RetentionDays int `toml:"retention_days"`
	// MaxConversations limits the total number of stored conversations. 0 = unlimited. Default 10000.
	MaxConversations int `toml:"max_conversations"`
	// CleanupInterval is how often retention policies are enforced (Go duration string). Default "1h".
	CleanupInterval string `toml:"cleanup_interval"`
	// PersonaMemoryCharLimit caps MEMORY.md size in characters. 0 = unlimited.
	PersonaMemoryCharLimit int `toml:"persona_memory_char_limit"`
	// PersonaUserCharLimit caps USER.md size in characters. 0 = unlimited.
	PersonaUserCharLimit int `toml:"persona_user_char_limit"`
}

// KVConfig configures the per-agent key-value store.
type KVConfig struct {
	// MaxKeysPerAgent limits the number of keys each agent can store (0 = unlimited).
	MaxKeysPerAgent int `toml:"max_keys_per_agent"`
	// MaxValueBytes limits the size of each value in bytes.
	MaxValueBytes int `toml:"max_value_bytes"`
	// ListMaxBytes caps the total serialised size of a kv_list response.
	// Sized for model context, not disk.
	ListMaxBytes int `toml:"list_max_bytes"`
	// ListValueHeadBytes caps each individual value in a kv_list response.
	ListValueHeadBytes int `toml:"list_value_head_bytes"`
	// CleanupInterval is how often expired keys are purged (Go duration string).
	CleanupInterval string `toml:"cleanup_interval"`
	// DefaultTTL maps a key prefix (must end in ":") to the expiry applied by
	// kv_set when the call passes no ttl. Longest matching prefix wins; an
	// explicit ttl always wins. Prose rules asking skills to remember a ttl
	// decay; this does not.
	DefaultTTL map[string]string `toml:"default_ttl"`
}

// DefaultTTLs returns the parsed prefix → duration map. Validation has already
// rejected unparsable entries, so parse errors are not reachable here.
func (k *KVConfig) DefaultTTLs() map[string]time.Duration {
	if len(k.DefaultTTL) == 0 {
		return nil
	}
	out := make(map[string]time.Duration, len(k.DefaultTTL))
	for prefix, raw := range k.DefaultTTL {
		if d, err := kv.ParseTTL(raw); err == nil && d > 0 {
			out[prefix] = d
		}
	}
	return out
}

type LogConfig struct {
	Level  string `toml:"level"`
	Format string `toml:"format"`
}

// ScheduleConfig defines a single scheduled task entry.
//
// Schedule expression formats (schedule field):
//
//	Named shortcuts:  @hourly, @daily, @midnight, @weekly, @monthly, @yearly, @annually
//	Interval syntax:  @every <duration>  (e.g. @every 5m, @every 1h30m)
//	5-field cron:     <min> <hour> <dom> <month> <dow>  (e.g. "0 8 * * 1-5")
//
// Schedule types (type field):
//
//	"system"  Core system tasks (heartbeats, maintenance). Isolated from
//	          agent-created schedules and run with elevated priority.
//	"agent"   User-configured scheduled agent skill runs.
type ScheduleConfig struct {
	// Name is a unique identifier for this schedule. Required.
	Name string `toml:"name"`

	// Type classifies the schedule. Must be "system" or "agent". Required.
	Type string `toml:"type"`

	// Schedule is the timing expression. Required.
	Schedule string `toml:"schedule"`

	// Skill is the name of the skill to invoke on each run. Optional for
	// system schedules; typically required for agent schedules.
	Skill string `toml:"skill"`

	// SessionTier is the permission tier for the session spawned on each run.
	// Allowed values: "supervised" (default), "autonomous", "restricted".
	SessionTier string `toml:"session_tier"`

	// Channel is the adapter channel to deliver results to (e.g. "telegram:123456").
	Channel string `toml:"channel"`

	// SessionMode controls which conversation context is used for the scheduled run.
	// "shared" (default): reuses the channel's existing conversation history.
	// "isolated": creates a fresh conversation for each run with no prior context.
	SessionMode string `toml:"session_mode"`

	// Agent is the name of the agent that handles this schedule. Defaults to "default".
	Agent string `toml:"agent"`

	// Tags are freeform labels for organizing and filtering schedules.
	Tags []string `toml:"tags"`

	// Headless runs the schedule with no chat: the turn runs and is stored,
	// and nothing is sent. Without it, a schedule with no channel does nothing.
	// Channel must be empty.
	Headless bool `toml:"headless"`

	// Enabled controls whether this schedule is active. Use a pointer so that
	// an omitted field can be distinguished from an explicit false, allowing
	// applyDefaults to set the value to true when unspecified.
	Enabled *bool `toml:"enabled"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- config file path from CLI flag / env var
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	cfg := &Config{}

	// First try a direct unmarshal. A failure may be a config generated by
	// Helm's toToml, which renders YAML integers as TOML floats (e.g.
	// allowed_users = [3.87e+08]) that won't decode into int fields. Rather
	// than match go-toml's internal, version-specific error wording (which
	// changed in v2.4.0), unconditionally try the normalisation fallback:
	// normaliseFloatsToInts only rewrites whole-number floats to ints and is a
	// no-op for everything else, so it cannot corrupt an otherwise-valid
	// config. If the failure was unrelated, normalisation either errors (e.g.
	// a syntax error) or the retry re-fails — either way we surface the
	// original error.
	if err := toml.Unmarshal(data, cfg); err != nil {
		normalised, nErr := normaliseFloatsToInts(data)
		if nErr != nil {
			return nil, fmt.Errorf("parsing config: %w", err)
		}
		if err2 := toml.Unmarshal(normalised, cfg); err2 != nil {
			return nil, fmt.Errorf("parsing config: %w", err)
		}
	}

	applyDefaults(cfg)

	if err := validate(cfg); err != nil {
		return nil, err
	}
	warnInsecureBaseURLs(cfg)

	return cfg, nil
}

// normaliseFloatsToInts round-trips through a generic map, converting float64
// values that are whole numbers to int64. This fixes TOML generated by Helm's
// toToml function, which renders YAML integers as TOML floats (e.g.
// allowed_users = [3.87956986e+08] instead of [387956986]).
func normaliseFloatsToInts(data []byte) ([]byte, error) {
	var generic map[string]any
	if err := toml.Unmarshal(data, &generic); err != nil {
		return nil, err
	}
	walkAndFixFloats(generic)
	return toml.Marshal(generic)
}

func walkAndFixFloats(m map[string]any) {
	for k, v := range m {
		switch val := v.(type) {
		case map[string]any:
			walkAndFixFloats(val)
		case float64:
			if val == math.Trunc(val) && !math.IsInf(val, 0) && !math.IsNaN(val) {
				m[k] = int64(val)
			}
		case []any:
			m[k] = fixSlice(val)
		}
	}
}

func fixSlice(s []any) []any {
	for i, v := range s {
		switch val := v.(type) {
		case map[string]any:
			walkAndFixFloats(val)
		case float64:
			if val == math.Trunc(val) && !math.IsInf(val, 0) && !math.IsNaN(val) {
				s[i] = int64(val)
			}
		case []any:
			s[i] = fixSlice(val)
		}
	}
	return s
}

func applyDefaults(cfg *Config) {
	resolveDataDir(cfg)
	applyScalarDefaults(cfg)

	userSetSoft := cfg.LLM.CostLimitSoft > 0
	userSetHard := cfg.LLM.CostLimitHard > 0 || cfg.LLM.MaxCostPerSession > 0
	userCostSoft := cfg.LLM.CostLimitSoft
	userCostHard := cfg.LLM.CostLimitHard
	if cfg.LLM.MaxCostPerSession > 0 && userCostHard == 0 {
		userCostHard = cfg.LLM.MaxCostPerSession
	}

	applyLLMDefaults(cfg)
	applyEnvOverrides(cfg)
	applyDefaultProvider(cfg)
	synthesizeLegacyProviders(cfg)
	migrateCostsToProviders(cfg, userSetSoft, userCostSoft, userSetHard, userCostHard)
	expandEnvVars(cfg)
	// synthesizeDefaultAgent must run before applyMiscDefaults: the latter
	// defaults api.enabled to true, which would erase the distinction between
	// "user explicitly enabled the API" and "API on by default". Env overrides
	// (applyEnvOverrides) have already run, so env-only api.enabled is honored.
	synthesizeDefaultAgent(cfg)
	applyMiscDefaults(cfg)
	applyAgentDefaults(cfg)
	synthesizeChannels(cfg)
	applyScheduleDefaults(cfg)
	applyToolDefaults(cfg)
}

// migrateCostsToProviders copies global cost limits onto providers that don't
// have their own overrides. Only runs when the user explicitly set values
// in the TOML (boolean flags distinguish "user set this" from "default applied").
func migrateCostsToProviders(cfg *Config, userSetSoft bool, softVal float64, userSetHard bool, hardVal float64) {
	if !userSetSoft && !userSetHard {
		return
	}
	for i := range cfg.LLM.Providers {
		p := &cfg.LLM.Providers[i]
		if userSetSoft && p.CostLimitSoft == nil {
			v := softVal
			p.CostLimitSoft = &v
		}
		if userSetHard && p.CostLimitHard == nil {
			v := hardVal
			p.CostLimitHard = &v
		}
	}
}

// synthesizeLegacyProviders converts the old-style [llm.openai], [llm.anthropic], etc.
// config sections into ProviderInstanceConfig entries. Legacy entries are only added
// if no [[llm.providers]] entry with the same name already exists. This allows users
// to migrate incrementally from the old single-slot syntax to the new array syntax.
func synthesizeLegacyProviders(cfg *Config) {
	add := func(name, typ, apiKey, baseURL, org string, allowInsecure bool) {
		if cfg.LLM.HasProvider(name) {
			return
		}
		cfg.LLM.Providers = append(cfg.LLM.Providers, ProviderInstanceConfig{
			Name:                 name,
			Type:                 typ,
			APIKey:               apiKey,
			BaseURL:              baseURL,
			Organization:         org,
			AllowInsecureBaseURL: allowInsecure,
		})
	}

	// Always synthesize entries for legacy provider sections. Even if the API key
	// is missing, we need the entry so validation can produce a clear "requires
	// api_key" error rather than "provider not found". The key check happens in
	// validateProviderAPIKeys.
	if cfg.LLM.Anthropic.APIKey != "" || IsProviderReferenced(cfg, "anthropic") {
		add("anthropic", "anthropic", cfg.LLM.Anthropic.APIKey, cfg.LLM.Anthropic.BaseURL, "", cfg.LLM.Anthropic.AllowInsecureBaseURL)
	}
	if cfg.LLM.OpenRouter.APIKey != "" || IsProviderReferenced(cfg, "openrouter") {
		add("openrouter", "openrouter", cfg.LLM.OpenRouter.APIKey, "", "", false)
	}
	if cfg.LLM.OpenAI.APIKey != "" || IsProviderReferenced(cfg, "openai") {
		add("openai", "openai", cfg.LLM.OpenAI.APIKey, cfg.LLM.OpenAI.BaseURL, cfg.LLM.OpenAI.Organization, cfg.LLM.OpenAI.AllowInsecureBaseURL)
	}
	if cfg.LLM.Ollama.BaseURL != "" || IsProviderReferenced(cfg, "ollama") {
		add("ollama", "ollama", "", cfg.LLM.Ollama.BaseURL, "", false)
	}
}

// IsProviderReferenced reports whether any config entry routes to the named
// provider instance. See ProviderReferrers.
func IsProviderReferenced(cfg *Config, name string) bool {
	return len(ProviderReferrers(cfg, name)) > 0
}

// ProviderReferrers lists what routes to the named provider instance:
// "llm.default_provider", "llm.fallback", "decider:<name>",
// "eval.judge_provider", and "agent:<name>.<field>". Add any new provider
// reference here, or the provider DELETE guard will not protect it.
func ProviderReferrers(cfg *Config, name string) []string {
	var refs []string
	if cfg.LLM.DefaultProvider == name {
		refs = append(refs, "llm.default_provider")
	}
	for _, f := range cfg.LLM.Fallbacks {
		if f.Provider == name {
			refs = append(refs, "llm.fallback")
			break
		}
	}
	for _, d := range cfg.LLM.Deciders {
		if d.Provider == name {
			refs = append(refs, "decider:"+d.Name)
		}
	}
	if cfg.Eval.JudgeProvider == name {
		refs = append(refs, "eval.judge_provider")
	}
	for _, a := range cfg.Agents {
		refs = append(refs, agentProviderRefs(a, name)...)
	}
	return refs
}

func agentProviderRefs(a AgentInstanceConfig, name string) []string {
	var refs []string
	if a.LLMProvider == name {
		refs = append(refs, "agent:"+a.Name+".llm_provider")
	}
	if a.ReviewerProvider == name {
		refs = append(refs, "agent:"+a.Name+".reviewer_provider")
	}
	for _, f := range a.Fallbacks {
		if f.Provider == name {
			refs = append(refs, "agent:"+a.Name+".fallback")
			break
		}
	}
	return refs
}

// validateDeciders checks [[llm.deciders]]: unique valid names, a provider
// instance whose type serves decisions, a model, a positive timeout and a
// positive max_input_tokens (defaults have already filled the omitted keys).
func validateDeciders(cfg *Config) error {
	seen := make(map[string]bool, len(cfg.LLM.Deciders))
	for i, d := range cfg.LLM.Deciders {
		if !ValidResourceName(d.Name) {
			return fmt.Errorf("config: llm.deciders[%d]: invalid name %q (lowercase alphanumeric with hyphens, 1-64 chars)", i, d.Name)
		}
		if seen[d.Name] {
			return fmt.Errorf("config: llm.deciders[%d]: duplicate decider name %q", i, d.Name)
		}
		seen[d.Name] = true
		if err := validateDecider(cfg, d); err != nil {
			return fmt.Errorf("config: llm.deciders %q: %w", d.Name, err)
		}
	}
	for _, a := range cfg.Agents {
		if err := ValidateSupervisorDecider(cfg, a); err != nil {
			return fmt.Errorf("config: agent %q: %w", a.Name, err)
		}
	}
	return nil
}

// ValidateSupervisorDecider checks an agent's supervisor_decider fields, with
// defaults already applied. The tier check resolves an empty session_tier to
// [session] tier, which is what the engine runs under.
func ValidateSupervisorDecider(cfg *Config, a AgentInstanceConfig) error {
	if a.SupervisorDecider == "" {
		return nil
	}
	known := slices.ContainsFunc(cfg.LLM.Deciders, func(d DeciderConfig) bool { return d.Name == a.SupervisorDecider })
	if !known {
		return fmt.Errorf("supervisor_decider %q does not match any [[llm.deciders]] entry", a.SupervisorDecider)
	}
	if tier := effectiveTier(a, cfg.Session.Tier); tier != "supervised" {
		return fmt.Errorf("supervisor_decider is only meaningful when the session tier is \"supervised\" (got %q)", tier)
	}
	if a.SupervisorDeciderMode != DeciderModeShadow && a.SupervisorDeciderMode != DeciderModeEnforce {
		return fmt.Errorf("supervisor_decider_mode must be \"shadow\" or \"enforce\", got %q", a.SupervisorDeciderMode)
	}
	lo, hi := a.SupervisorDeciderDenyAt, a.SupervisorDeciderApproveAt
	if math.IsNaN(lo) || math.IsNaN(hi) || lo <= 0 || hi >= 1 || lo >= hi {
		return fmt.Errorf("supervisor_decider thresholds need 0 < deny_at < approve_at < 1, got deny_at=%v approve_at=%v", lo, hi)
	}
	return nil
}

// ValidateDecider checks one decider entry against cfg's providers, the way
// Load would, with defaults applied to a copy. It also requires an API key on
// the provider, since a referenced key-less provider fails to load.
func ValidateDecider(cfg *Config, d DeciderConfig) error {
	ApplyDeciderDefaults(&d)
	if err := validateDecider(cfg, d); err != nil {
		return err
	}
	for _, p := range cfg.LLM.Providers {
		if p.Name == d.Provider && providerNeedsAPIKey(p.Type) && p.APIKey == "" {
			return fmt.Errorf("provider %q has no api_key", p.Name)
		}
	}
	return nil
}

// DeciderReferrers lists what uses the named decider: "agent:<name>" for a
// supervisor_decider, "eval.judge_decider" and "decide.decider". Removing a
// referenced decider would write a config that fails to load.
func DeciderReferrers(cfg *Config, name string) []string {
	var refs []string
	for _, a := range cfg.Agents {
		if a.SupervisorDecider == name {
			refs = append(refs, "agent:"+a.Name)
		}
	}
	if cfg.Eval.JudgeDecider == name {
		refs = append(refs, "eval.judge_decider")
	}
	if cfg.Decide.Decider == name {
		refs = append(refs, "decide.decider")
	}
	return refs
}

func validateDecider(cfg *Config, d DeciderConfig) error {
	var typ string
	for _, p := range cfg.LLM.Providers {
		if p.Name == d.Provider {
			typ = p.Type
		}
	}
	if typ == "" {
		return fmt.Errorf("provider %q does not match any configured provider instance", d.Provider)
	}
	if !decisionProviderTypes[typ] {
		return fmt.Errorf("provider %q has type %q, which does not serve decision models (supported: openrouter)", d.Provider, typ)
	}
	if strings.TrimSpace(d.Model) == "" {
		return errors.New("model is required")
	}
	if dur, err := time.ParseDuration(d.Timeout); err != nil || dur <= 0 {
		return fmt.Errorf("timeout %q must be a positive duration", d.Timeout)
	}
	if d.MaxInputTokens < 0 {
		return fmt.Errorf("max_input_tokens must not be negative, got %d", d.MaxInputTokens)
	}
	return nil
}

// resolveDataDir sets cfg.DataDir from DENKEEPER_DATA_DIR env var, the TOML
// data_dir field, or the default ~/.denkeeper. All other default paths are
// derived from this base directory.
func resolveDataDir(cfg *Config) {
	envOverride("DENKEEPER_DATA_DIR", &cfg.DataDir)
	if cfg.DataDir != "" {
		return
	}
	home, _ := os.UserHomeDir()
	cfg.DataDir = filepath.Join(home, ".denkeeper")
}

func applyScalarDefaults(cfg *Config) {
	if cfg.Memory.DBPath == "" {
		cfg.Memory.DBPath = filepath.Join(cfg.DataDir, "data", "memory.db")
	}
	if cfg.Memory.RetentionDays == 0 {
		cfg.Memory.RetentionDays = 90
	}
	if cfg.Memory.MaxConversations == 0 {
		cfg.Memory.MaxConversations = 10000
	}
	if cfg.Memory.CleanupInterval == "" {
		cfg.Memory.CleanupInterval = "1h"
	}
	if cfg.Memory.PersonaMemoryCharLimit == 0 {
		cfg.Memory.PersonaMemoryCharLimit = 2200
	}
	if cfg.Memory.PersonaUserCharLimit == 0 {
		cfg.Memory.PersonaUserCharLimit = 1375
	}
	if cfg.Agent.PersonaDir == "" {
		cfg.Agent.PersonaDir = filepath.Join(cfg.DataDir, "agents", "default")
	}
	if cfg.Agent.SkillsDir == "" {
		cfg.Agent.SkillsDir = filepath.Join(cfg.DataDir, "skills")
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Log.Format == "" {
		cfg.Log.Format = "text"
	}
	applySessionDefaults(&cfg.Session)
	if cfg.Sandbox.Runtime == "" {
		cfg.Sandbox.Runtime = "docker"
	}
	if cfg.Sandbox.Kubernetes.Namespace == "" {
		cfg.Sandbox.Kubernetes.Namespace = "denkeeper-sandboxes"
	}
	if cfg.OTel.ServiceName == "" {
		cfg.OTel.ServiceName = "denkeeper"
	}
	applyMCPDefaults(&cfg.MCP)
	applyMCPServerDefaults(&cfg.API.MCPServer)
	if cfg.API.Timezone == "" {
		cfg.API.Timezone = "UTC"
	}
	applyAuditDefaults(cfg)
	applyEvalDefaults(cfg)
	applyReplyGuardDefaults(cfg)
}

func applyMCPDefaults(mcp *MCPConfig) {
	if mcp.RequestTimeoutSecs == 0 {
		mcp.RequestTimeoutSecs = 30
	}
	if mcp.SSEKeepAliveSecs == 0 {
		mcp.SSEKeepAliveSecs = 15
	}
	if mcp.AutoRestart == nil {
		t := true
		mcp.AutoRestart = &t
	}
	if mcp.MaxRestartAttempts == 0 {
		mcp.MaxRestartAttempts = 3
	}
	if mcp.MaxRestartBackoff == "" {
		mcp.MaxRestartBackoff = "5m"
	}
	if mcp.RestartCooldown == "" {
		mcp.RestartCooldown = "5m"
	}
	if mcp.DrainTimeout == "" {
		mcp.DrainTimeout = "35s"
	}
	if mcp.HealthFailThreshold == 0 {
		mcp.HealthFailThreshold = 3
	}
	if mcp.InitRetryAttempts == 0 {
		mcp.InitRetryAttempts = 5
	}
	if mcp.InitRetryBackoff == "" {
		mcp.InitRetryBackoff = "2s"
	}
}

func applyMCPServerDefaults(m *APIMCPServerConfig) {
	if m.SessionTimeout == "" {
		m.SessionTimeout = "30m"
	}
	if m.Transport == "" {
		m.Transport = "streamable"
	}
	if m.ChatTimeout == "" {
		m.ChatTimeout = "2m"
	}
}

func applyAuditDefaults(cfg *Config) {
	if cfg.Audit.RetentionDays == 0 {
		cfg.Audit.RetentionDays = 30
	}
	if cfg.Audit.CleanupInterval == "" {
		cfg.Audit.CleanupInterval = "1h"
	}
	if cfg.Audit.BufferSize == 0 {
		cfg.Audit.BufferSize = 1000
	}
	if v := os.Getenv("DENKEEPER_AUDIT_ENABLED"); v == "true" || v == "1" {
		t := true
		cfg.Audit.Enabled = &t
	} else if v == "false" || v == "0" {
		f := false
		cfg.Audit.Enabled = &f
	}
}

func applyEvalDefaults(cfg *Config) {
	if cfg.Eval.Audit == "" {
		cfg.Eval.Audit = "full"
	}
	if cfg.Eval.MaxConcurrent == 0 {
		cfg.Eval.MaxConcurrent = 2
	}
	if cfg.Eval.MaxCostPerRun == 0 {
		cfg.Eval.MaxCostPerRun = 2.0
	}
	if cfg.Eval.DefaultK == 0 {
		cfg.Eval.DefaultK = 3
	}
	if cfg.Eval.CompletenessFloor == 0 {
		cfg.Eval.CompletenessFloor = 0.8
	}
	if cfg.Eval.WinThreshold == 0 {
		cfg.Eval.WinThreshold = 0.55
	}
	if cfg.Eval.GateRejectedRatePP == 0 {
		cfg.Eval.GateRejectedRatePP = 2.0
	}
	if cfg.Eval.GateRoundsPct == 0 {
		cfg.Eval.GateRoundsPct = 20
	}
	if cfg.Eval.MaxTraceBytes == 0 {
		cfg.Eval.MaxTraceBytes = DefaultMaxTraceBytes
	}
	if cfg.Eval.RetentionDays == 0 {
		cfg.Eval.RetentionDays = 30
	}
	if cfg.Eval.GateCostPct == 0 {
		cfg.Eval.GateCostPct = 25
	}
	applyEvalJudgeDefaults(&cfg.Eval)
}

// applyEvalJudgeDefaults fills the judge keys of [eval]. The decider knobs
// are only defaulted when a decider is named, so an unset stage advertises
// no thresholds.
func applyEvalJudgeDefaults(e *EvalConfig) {
	// The judge cap defaults to the run cap rather than to a literal, so an
	// operator who sets judge_model and nothing else still judges under a
	// bound they already chose.
	if e.JudgeMaxCostPerRun == 0 {
		e.JudgeMaxCostPerRun = e.MaxCostPerRun
	}
	if e.JudgeDecider == "" {
		return
	}
	if e.JudgeDeciderRecordAt == 0 {
		e.JudgeDeciderRecordAt = DefaultJudgeDeciderRecordAt
	}
	if e.JudgeDeciderTimeout == "" {
		e.JudgeDeciderTimeout = DefaultJudgeDeciderTimeout
	}
}

// Eval judge decider defaults. The threshold is on the winning option's
// probability over a three-way a/b/tie choice. Confidence is
// (p − 1/n)/(1 − 1/n), so 0.9 is a confidence of 0.85 at three options: the
// auto-act threshold in TypeSafe's confidence-gated routing pattern (its
// generic guide says 0.9, which would be p ≈ 0.93). Under TypeSafe's
// calibration claim it is a verdict right about nine times in ten. The timeout
// is sized for a blinded pair, roughly ten times a supervisor review.
const (
	DefaultJudgeDeciderRecordAt = 0.9
	DefaultJudgeDeciderTimeout  = "60s"
)

// applyReplyGuardDefaults fills the reply sanity guard settings.
//
// A written 0 is indistinguishable from an omitted key here, so the "off"
// sentinel for the two size measures is a negative value, matching
// [skills] max_bytes. MaxCompletionTokens is the exception: its default *is*
// off, so 0 needs no sentinel.
func applyReplyGuardDefaults(cfg *Config) {
	rg := &cfg.Safety.ReplyGuard
	if rg.Enabled == nil {
		t := true
		rg.Enabled = &t
	}
	if rg.OnRoleMarkup == "" {
		rg.OnRoleMarkup = ReplyGuardWithhold
	}
	if rg.OnOversized == "" {
		rg.OnOversized = ReplyGuardWithhold
	}
	if rg.OnNoToolCalls == "" {
		rg.OnNoToolCalls = ReplyGuardWarn
	}
	if rg.OnLeakedToolCall == "" {
		rg.OnLeakedToolCall = ReplyGuardWithhold
	}
	if rg.MaxReplyBytes == 0 {
		rg.MaxReplyBytes = 16000
	}
	if rg.ExcerptBytes == 0 {
		rg.ExcerptBytes = 200
	}
}

// applyDefaultProvider fills an unset llm.default_provider. A blank config
// stays without one, so it loads and the web setup wizard can add the first
// provider. Otherwise openrouter keeps its historical place as the default
// when it is configured (or nothing else is), and failing that the first
// [[llm.providers]] instance is used, so a config naming only, say, an
// anthropic instance does not fail for want of an openrouter key.
// Runs after applyEnvOverrides so env-supplied keys count as setup.
func applyDefaultProvider(cfg *Config) {
	if cfg.LLM.DefaultProvider != "" || isBlankSetup(cfg) {
		return
	}
	l := &cfg.LLM
	if l.OpenRouter.APIKey != "" || l.HasProvider("openrouter") || len(l.Providers) == 0 {
		l.DefaultProvider = "openrouter"
		return
	}
	l.DefaultProvider = l.Providers[0].Name
}

func isBlankSetup(cfg *Config) bool {
	l := &cfg.LLM
	return len(l.Providers) == 0 && len(l.Fallbacks) == 0 && len(l.Deciders) == 0 &&
		l.OpenRouter.APIKey == "" &&
		l.Anthropic.APIKey == "" && l.Anthropic.BaseURL == "" &&
		l.OpenAI.APIKey == "" && l.OpenAI.BaseURL == "" &&
		l.Ollama.BaseURL == "" &&
		len(cfg.Agents) == 0 && cfg.Telegram.Token == "" && cfg.Discord.Token == ""
}

func applyLLMDefaults(cfg *Config) {
	if cfg.LLM.DefaultModel == "" {
		cfg.LLM.DefaultModel = "anthropic/claude-sonnet-4-20250514"
	}

	// Migrate deprecated max_cost_per_session → cost_limit_hard.
	if cfg.LLM.MaxCostPerSession > 0 && cfg.LLM.CostLimitHard == 0 {
		cfg.LLM.CostLimitHard = cfg.LLM.MaxCostPerSession
	}
	// Default hard limit when nothing is configured.
	if cfg.LLM.CostLimitHard == 0 {
		cfg.LLM.CostLimitHard = 1.0
	}
	// Keep deprecated field in sync for backward compat.
	if cfg.LLM.MaxCostPerSession == 0 {
		cfg.LLM.MaxCostPerSession = cfg.LLM.CostLimitHard
	}

	// Default idle timeout for LLM SSE streams: 120s. This catches stalled
	// provider connections without affecting actively-streaming responses.
	if cfg.LLM.StreamIdleTimeoutSecs == 0 {
		cfg.LLM.StreamIdleTimeoutSecs = 120
	}

	migrateFallbacks("llm", cfg.LLM.Fallbacks)
	for i := range cfg.LLM.Fallbacks {
		if cfg.LLM.Fallbacks[i].Backoff == "" {
			cfg.LLM.Fallbacks[i].Backoff = "exponential"
		}
	}

	for i := range cfg.LLM.Deciders {
		ApplyDeciderDefaults(&cfg.LLM.Deciders[i])
	}
}

// MigrateFallbacks is the exported entry point for rewriting legacy
// low_funds rules into the modern cost_limit/soft form. Used by the REST
// API to normalise PATCH bodies before validation.
func MigrateFallbacks(scope string, rules []FallbackConfig) {
	migrateFallbacks(scope, rules)
}

// migrateFallbacks rewrites legacy fallback definitions into the currently
// supported shape and logs a warning per migrated rule. Mutates rules in place.
func migrateFallbacks(scope string, rules []FallbackConfig) {
	for i := range rules {
		if rules[i].Trigger == "low_funds" {
			slog.Warn("migrating deprecated fallback rule",
				"scope", scope, "index", i,
				"from", "low_funds", "to", "cost_limit",
				"threshold_dropped", rules[i].Threshold)
			rules[i].Trigger = "cost_limit"
			if rules[i].Scope == "" {
				rules[i].Scope = "soft"
			}
			rules[i].Threshold = 0
		}

		if rules[i].Action == "switch_model" && rules[i].Provider != "" {
			slog.Warn("normalizing fallback rule: dropping unsupported provider field for switch_model",
				"scope", scope, "index", i,
				"provider", rules[i].Provider,
				"hint", "use switch_provider action to swap providers")
			rules[i].Provider = ""
		}
	}
}

// applyEnvOverrides allows specific config fields to be set via environment
// variables. This enables the standard Kubernetes pattern of injecting secrets
// via env vars while keeping non-secret config in a ConfigMap-mounted file.
// Only the explicitly listed DENKEEPER_* variables are read (allowlist).
// envOverride sets *target to the value of the named environment variable, if set.
func envOverride(name string, target *string) {
	if v := os.Getenv(name); v != "" {
		*target = v
	}
}

func envOverrideInt(name string, target *int) {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*target = n
		}
	}
}

func envOverrideBoolPtr(name string, target **bool) {
	if v := os.Getenv(name); v == "true" || v == "1" {
		t := true
		*target = &t
	} else if v == "false" || v == "0" {
		f := false
		*target = &f
	}
}

func applyEnvOverrides(cfg *Config) {
	envOverride("DENKEEPER_TELEGRAM_TOKEN", &cfg.Telegram.Token)
	envOverride("DENKEEPER_DISCORD_TOKEN", &cfg.Discord.Token)
	envOverride("DENKEEPER_LLM_PROVIDER", &cfg.LLM.DefaultProvider)
	envOverride("DENKEEPER_LLM_MODEL", &cfg.LLM.DefaultModel)
	envOverrideInt("DENKEEPER_LLM_MAX_OUTPUT_TOKENS", &cfg.LLM.MaxOutputTokens)
	envOverride("DENKEEPER_LLM_OPENROUTER_API_KEY", &cfg.LLM.OpenRouter.APIKey)
	envOverrideBoolPtr("DENKEEPER_LLM_OPENROUTER_REASONING_ENABLED", &cfg.LLM.OpenRouter.Reasoning.Enabled)
	envOverride("DENKEEPER_LLM_OPENROUTER_REASONING_EFFORT", &cfg.LLM.OpenRouter.Reasoning.Effort)
	envOverrideInt("DENKEEPER_LLM_OPENROUTER_REASONING_MAX_TOKENS", &cfg.LLM.OpenRouter.Reasoning.MaxTokens)
	envOverride("DENKEEPER_LLM_ANTHROPIC_API_KEY", &cfg.LLM.Anthropic.APIKey)
	envOverride("DENKEEPER_LLM_ANTHROPIC_BASE_URL", &cfg.LLM.Anthropic.BaseURL)
	envOverride("DENKEEPER_LLM_OLLAMA_BASE_URL", &cfg.LLM.Ollama.BaseURL)
	envOverride("DENKEEPER_LLM_OPENAI_API_KEY", &cfg.LLM.OpenAI.APIKey)
	envOverride("DENKEEPER_LLM_OPENAI_BASE_URL", &cfg.LLM.OpenAI.BaseURL)
	envOverride("DENKEEPER_VOICE_OPENAI_API_KEY", &cfg.Voice.OpenAI.APIKey)
	envOverride("DENKEEPER_LOG_LEVEL", &cfg.Log.Level)
	envOverride("DENKEEPER_LOG_FORMAT", &cfg.Log.Format)
	envOverride("DENKEEPER_MEMORY_DB_PATH", &cfg.Memory.DBPath)
	envOverrideInt("DENKEEPER_MEMORY_RETENTION_DAYS", &cfg.Memory.RetentionDays)
	envOverrideInt("DENKEEPER_MEMORY_MAX_CONVERSATIONS", &cfg.Memory.MaxConversations)
	envOverride("DENKEEPER_API_LISTEN", &cfg.API.Listen)
	envOverride("DENKEEPER_SESSION_TIER", &cfg.Session.Tier)
	envOverride("DENKEEPER_APPROVAL_TIMEOUT", &cfg.Session.ApprovalTimeout)
	envOverrideInt("DENKEEPER_APPROVAL_RETRIES", &cfg.Session.ApprovalRetries)
	envOverride("DENKEEPER_SEARCH_API_KEY", &cfg.Web.Search.APIKey)
	envOverride("DENKEEPER_OTEL_TRACES_ENDPOINT", &cfg.OTel.TracesEndpoint)
	if v := os.Getenv("DENKEEPER_OTEL_ENABLED"); v == "true" || v == "1" {
		cfg.OTel.Enabled = true
	} else if v == "false" || v == "0" {
		cfg.OTel.Enabled = false
	}
	envOverride("DENKEEPER_API_AUTH_SESSION_SECRET", &cfg.API.Auth.SessionSecret)
	envOverride("DENKEEPER_OIDC_CLIENT_ID", &cfg.API.Auth.OIDC.ClientID)
	envOverride("DENKEEPER_OIDC_CLIENT_SECRET", &cfg.API.Auth.OIDC.ClientSecret)
	envOverride("DENKEEPER_API_EXTERNAL_URL", &cfg.API.ExternalURL)
	envOverride("DENKEEPER_TIMEZONE", &cfg.API.Timezone)

	if v := os.Getenv("DENKEEPER_API_ENABLED"); v == "true" || v == "1" {
		t := true
		cfg.API.Enabled = &t
	} else if v == "false" || v == "0" {
		f := false
		cfg.API.Enabled = &f
	}

	if v := os.Getenv("DENKEEPER_API_WEBSOCKET_ENABLED"); v == "true" || v == "1" {
		t := true
		cfg.API.WebSocketEnabled = &t
	} else if v == "false" || v == "0" {
		f := false
		cfg.API.WebSocketEnabled = &f
	}

}

func expandEnvVars(cfg *Config) {
	for name, tc := range cfg.Tools {
		for k, v := range tc.Env {
			tc.Env[k] = os.ExpandEnv(v)
		}
		cfg.Tools[name] = tc
	}
	for name, pc := range cfg.Plugins {
		for k, v := range pc.Env {
			pc.Env[k] = os.ExpandEnv(v)
		}
		cfg.Plugins[name] = pc
	}
}

func applyMiscDefaults(cfg *Config) {
	if cfg.Voice.TTSVoice == "" && cfg.Voice.TTSProvider != "" {
		cfg.Voice.TTSVoice = "alloy"
	}
	if cfg.Security.AllowUnsigned == nil {
		// Listing trusted keys says signatures matter, so an unset
		// allow_unsigned then requires them rather than waving unsigned
		// binaries through with a warning. Set it explicitly to keep either.
		allow := len(cfg.Security.TrustedKeys) == 0
		cfg.Security.AllowUnsigned = &allow
	}
	if cfg.KV.MaxKeysPerAgent == 0 {
		cfg.KV.MaxKeysPerAgent = 1000
	}
	if cfg.KV.MaxValueBytes == 0 {
		cfg.KV.MaxValueBytes = 65536
	}
	if cfg.KV.ListMaxBytes == 0 {
		cfg.KV.ListMaxBytes = 16384
	}
	if cfg.KV.ListValueHeadBytes == 0 {
		cfg.KV.ListValueHeadBytes = 1024
	}
	if cfg.KV.CleanupInterval == "" {
		cfg.KV.CleanupInterval = "1h"
	}
	if cfg.API.Enabled == nil {
		t := true
		cfg.API.Enabled = &t
	}
	if cfg.API.IsEnabled() && cfg.API.Listen == "" {
		cfg.API.Listen = ":8080"
	}
	if cfg.API.WebSocketEnabled == nil {
		t := true
		cfg.API.WebSocketEnabled = &t
	}
	if cfg.API.WebSocketReplayBufferTTL == "" {
		cfg.API.WebSocketReplayBufferTTL = "5m"
	}
	applyAuthDefaults(cfg)
	applyWebDefaults(cfg)
	applyScriptDefaults(cfg)
	applySkillsDefaults(cfg)
	applyBrowserDefaults(cfg)
}

func applyScriptDefaults(cfg *Config) {
	if cfg.Script.Enabled == nil {
		trueVal := true
		cfg.Script.Enabled = &trueVal
	}
	if cfg.Script.Timeout == "" {
		cfg.Script.Timeout = "2s"
	}
	if cfg.Script.MaxOutputChars == 0 {
		cfg.Script.MaxOutputChars = 16000
	}
	if cfg.Script.MaxInputBytes == 0 {
		cfg.Script.MaxInputBytes = 262144 // 256 KiB
	}
	if cfg.Script.MaxConcurrent == 0 {
		cfg.Script.MaxConcurrent = 4
	}
}

func applySkillsDefaults(cfg *Config) {
	if cfg.Skills.MaxBytes == 0 {
		cfg.Skills.MaxBytes = 1048576 // 1 MiB
	}
}

func applyAuthDefaults(cfg *Config) {
	if cfg.API.Auth.SessionMaxAge == "" {
		cfg.API.Auth.SessionMaxAge = "24h"
	}
	if cfg.API.Auth.PreferredLoginMethod == "" {
		cfg.API.Auth.PreferredLoginMethod = "auto"
	}
	if cfg.API.Auth.SessionRecordRetention == "" {
		cfg.API.Auth.SessionRecordRetention = "720h"
	}
	if cfg.API.Auth.OIDC.Enabled && len(cfg.API.Auth.OIDC.Scopes) == 0 {
		cfg.API.Auth.OIDC.Scopes = []string{"openid", "email", "profile"}
	}
}

func applyWebDefaults(cfg *Config) {
	if cfg.Web.Enabled == nil {
		trueVal := true
		cfg.Web.Enabled = &trueVal
	}
	if cfg.Web.Search.Provider == "" {
		cfg.Web.Search.Provider = "duckduckgo"
	}
	if cfg.Web.Search.MaxResults == 0 {
		cfg.Web.Search.MaxResults = 5
	}
	if cfg.Web.Fetch.Timeout == "" {
		cfg.Web.Fetch.Timeout = "30s"
	}
	if cfg.Web.Fetch.MaxSizeBytes == 0 {
		cfg.Web.Fetch.MaxSizeBytes = 5242880 // 5MB
	}
	if cfg.Web.Fetch.MaxResponseChars == 0 {
		cfg.Web.Fetch.MaxResponseChars = 8000
	}
	if cfg.Web.Fetch.UserAgent == "" {
		cfg.Web.Fetch.UserAgent = "Denkeeper/1.0 (+https://denkeeper.io)"
	}
}

func applyBrowserDefaults(cfg *Config) {
	if cfg.Browser.Image == "" {
		cfg.Browser.Image = "ghcr.io/temikus/denkeeper-browser:latest"
	}
	if cfg.Browser.MemoryLimit == "" {
		cfg.Browser.MemoryLimit = "512m"
	}
	if cfg.Browser.CPULimit == "" {
		cfg.Browser.CPULimit = "1"
	}
	if cfg.Browser.ProfileDir == "" {
		cfg.Browser.ProfileDir = "data/browser-profiles"
	}
	if cfg.Browser.SessionTTL == "" {
		cfg.Browser.SessionTTL = "10m"
	}
	if cfg.Browser.MaxPages == 0 {
		cfg.Browser.MaxPages = 5
	}
}

// synthesizeDefaultAgent provides backward-compatible multi-agent support:
// if no [[agents]] are defined, synthesize a single "default" agent when either
//   - at least one adapter token is configured (headless mode), or
//   - the API server is explicitly enabled (API-only / WebSocket mode), in which
//     case the agent has no adapter bindings — delivery flows over the REST/WS API.
//
// When nothing is configured (no adapter tokens and no explicit api.enabled) the
// user is expected to create agents via the web wizard, so nothing is synthesized.
// This relies on running before applyMiscDefaults defaults api.enabled to true;
// otherwise the "explicitly enabled" signal (a non-nil, true API.Enabled) would be
// indistinguishable from the default.
func synthesizeDefaultAgent(cfg *Config) {
	if len(cfg.Agents) != 0 {
		return
	}
	var defaultAdapters []string
	if cfg.Telegram.Token != "" {
		defaultAdapters = append(defaultAdapters, "telegram")
	}
	if cfg.Discord.Token != "" {
		defaultAdapters = append(defaultAdapters, "discord")
	}
	// apiExplicitlyEnabled is true only when the user (via TOML) or an env
	// override set api.enabled = true. A nil pointer means "not set" (the misc
	// defaults will turn it on later, but that must not trigger synthesis).
	apiExplicitlyEnabled := cfg.API.Enabled != nil && *cfg.API.Enabled
	if len(defaultAdapters) == 0 && !apiExplicitlyEnabled {
		return
	}
	cfg.Agents = []AgentInstanceConfig{{
		Name:        "default",
		Description: "Default agent",
		PersonaDir:  cfg.Agent.PersonaDir,
		SkillsDir:   cfg.Agent.SkillsDir,
		Adapters:    defaultAdapters,
		SessionTier: cfg.Session.Tier,
	}}
}

func applyAgentDefaults(cfg *Config) {
	for i := range cfg.Agents {
		a := &cfg.Agents[i]
		if a.PersonaDir == "" {
			a.PersonaDir = filepath.Join(cfg.DataDir, "agents", a.Name)
		}
		migrateFallbacks("agent:"+a.Name, a.Fallbacks)
		for j := range a.Fallbacks {
			if a.Fallbacks[j].Backoff == "" {
				a.Fallbacks[j].Backoff = "exponential"
			}
		}
		ApplySupervisorDeciderDefaults(a)
	}
}

// Supervisor decider defaults.
const (
	DeciderModeShadow       = "shadow"
	DeciderModeEnforce      = "enforce"
	DefaultDeciderApproveAt = 0.95
	DefaultDeciderDenyAt    = 0.05
)

// ApplySupervisorDeciderDefaults fills an omitted mode and zero thresholds
// when a decider is set.
func ApplySupervisorDeciderDefaults(a *AgentInstanceConfig) {
	if a.SupervisorDecider == "" {
		return
	}
	if a.SupervisorDeciderMode == "" {
		a.SupervisorDeciderMode = DeciderModeShadow
	}
	if a.SupervisorDeciderApproveAt == 0 {
		a.SupervisorDeciderApproveAt = DefaultDeciderApproveAt
	}
	if a.SupervisorDeciderDenyAt == 0 {
		a.SupervisorDeciderDenyAt = DefaultDeciderDenyAt
	}
}

// synthesizeChannels auto-generates channels from agent adapter bindings.
// When no explicit [[channels]] section exists, all agent bindings are
// synthesized. When explicit channels exist, any agent adapter bindings NOT
// already covered by an explicit channel are still synthesized as implicit
// channels, preventing silent loss of adapter routing.
func synthesizeChannels(cfg *Config) {
	// Collect adapter bindings and channel names already covered by explicit channels.
	covered := make(map[string]bool)
	usedNames := make(map[string]bool)
	for _, ch := range cfg.Channels {
		usedNames[ch.Name] = true
		for _, binding := range ch.Adapters {
			covered[binding] = true
		}
	}

	// Synthesize implicit channels for uncovered agent adapter bindings.
	for _, a := range cfg.Agents {
		for _, binding := range a.Adapters {
			if covered[binding] {
				continue
			}
			name := a.Name + ":" + binding
			if usedNames[name] {
				continue // avoid name collision with explicit channel
			}
			usedNames[name] = true
			cfg.Channels = append(cfg.Channels, ChannelConfig{
				Name:     name,
				Agent:    a.Name,
				Adapters: []string{binding},
				Implicit: true,
			})
		}
	}
}

func applyScheduleDefaults(cfg *Config) {
	trueVal := true
	for i := range cfg.Schedules {
		s := &cfg.Schedules[i]
		if s.Enabled == nil {
			s.Enabled = &trueVal
		}
		if s.SessionTier == "" {
			s.SessionTier = "supervised"
		}
		if s.SessionMode == "" {
			s.SessionMode = "shared"
		}
		if s.Agent == "" && len(cfg.Agents) > 0 {
			s.Agent = cfg.Agents[0].Name
		}
	}
}

func applyToolDefaults(cfg *Config) {
	for name, tc := range cfg.Tools {
		changed := false
		if tc.Enabled == nil {
			v := true
			tc.Enabled = &v
			changed = true
		}
		// Truncate, never reject: a startup or POST /server/reload must not take
		// a working MCP server offline over a cosmetic field. Deliberately NOT
		// routed through cfg.ToolWarnings — that path auto-disables the server.
		if len(tc.Guidance) > MaxToolGuidanceBytes {
			tc.Guidance = truncateRunes(tc.Guidance, MaxToolGuidanceBytes)
			changed = true
			slog.Warn("tools guidance truncated to the size cap",
				"tool", name,
				"max_bytes", MaxToolGuidanceBytes,
			)
		}
		if changed {
			cfg.Tools[name] = tc
		}
	}
}

// MaxToolGuidanceBytes caps a single [tools.*] guidance string (~500 tokens):
// dense enough for an argument-rules digest, small enough that several guided
// servers stay well inside the prompt budget.
const MaxToolGuidanceBytes = 2000

// ValidateToolGuidance checks operator-supplied guidance for interactive
// writes (REST POST/PUT, lifecycle add/update), where oversize input is
// rejected rather than silently truncated.
func ValidateToolGuidance(guidance string) error {
	if len(guidance) > MaxToolGuidanceBytes {
		return fmt.Errorf("config: guidance is %d bytes, over the %d-byte limit", len(guidance), MaxToolGuidanceBytes)
	}
	for _, r := range guidance {
		if unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' {
			return fmt.Errorf("config: guidance contains a control character (%U)", r)
		}
	}
	return nil
}

// truncateRunes cuts s to at most maxBytes on a rune boundary.
func truncateRunes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// validTiers is the set of recognised permission tier names.
var validTiers = map[string]bool{
	"supervised": true,
	"autonomous": true,
	"restricted": true,
}

func applySessionDefaults(s *SessionConfig) {
	if s.Tier == "" {
		s.Tier = "supervised"
	}
	if s.ApprovalTimeout == "" {
		s.ApprovalTimeout = "5m"
	}
}

func validateSessionConfig(s *SessionConfig) error {
	if err := validateTier(s.Tier, "session.tier"); err != nil {
		return fmt.Errorf("validate session tier: %w", err)
	}
	if _, err := time.ParseDuration(s.ApprovalTimeout); err != nil {
		return fmt.Errorf("config: session.approval_timeout: invalid duration %q: %w", s.ApprovalTimeout, err)
	}
	if s.ApprovalRetries < 0 {
		return fmt.Errorf("config: session.approval_retries must be >= 0, got %d", s.ApprovalRetries)
	}
	return nil
}

func validateTier(tier, context string) error {
	if !validTiers[tier] {
		return fmt.Errorf("config: %s: invalid tier %q — must be one of: supervised, autonomous, restricted", context, tier)
	}
	return nil
}

// validProviderTypes is the set of recognized LLM provider types.
var validProviderTypes = map[string]bool{
	"anthropic": true, "openai": true, "openrouter": true, "ollama": true,
}

// ValidProviderType reports whether typ is a recognized LLM provider type.
func ValidProviderType(typ string) bool {
	return validProviderTypes[typ]
}

// resourceNameRe is the shared pattern for agent, provider, and channel names:
// lowercase alphanumeric with hyphens, 1-64 chars.
var resourceNameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidResourceName reports whether name is a valid resource identifier
// (agent, provider, channel). Must be lowercase alphanumeric with hyphens,
// 1-64 characters.
func ValidResourceName(name string) bool {
	return len(name) > 0 && len(name) <= 64 && resourceNameRe.MatchString(name)
}

// providerNeedsAPIKey reports whether the given provider type requires an API key.
func providerNeedsAPIKey(typ string) bool {
	return typ != "ollama"
}

// InsecureBaseURL reports whether p sends its API key without TLS to a host
// other than exactly localhost, 127.0.0.0/8 or ::1, and has not opted out.
// Stricter than netguard: *.localhost and trailing-dot names do not count.
// A URL without a host is left to the API's shape check or the HTTP client.
func InsecureBaseURL(p ProviderInstanceConfig) bool {
	if p.APIKey == "" || p.BaseURL == "" || p.AllowInsecureBaseURL {
		return false
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil || u.Host == "" || strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return err != nil || !addr.IsLoopback()
}

// warnInsecureBaseURLs logs keyed providers that would send their key in
// cleartext. It warns rather than fails so an upgrade never stops a running
// install; the API rejects the same URLs on create, patch and test.
func warnInsecureBaseURLs(cfg *Config) {
	for _, p := range cfg.LLM.Providers {
		if InsecureBaseURL(p) {
			// Log the host only: userinfo or a query string may carry credentials.
			u, _ := url.Parse(p.BaseURL)
			slog.Warn("provider sends its API key over plain http; use https or set allow_insecure_base_url = true",
				"provider", p.Name, "host", u.Host)
		}
	}
}

// validateProviderInstances checks provider names, types, and required fields.
func validateProviderInstances(cfg *Config) error {
	seen := make(map[string]bool)
	for i, p := range cfg.LLM.Providers {
		if p.Name == "" {
			return fmt.Errorf("config: llm.providers[%d]: name is required", i)
		}
		if !validProviderTypes[p.Type] {
			return fmt.Errorf("config: llm.providers[%d] %q: invalid type %q — must be one of: anthropic, openai, openrouter, ollama", i, p.Name, p.Type)
		}
		if seen[p.Name] {
			return fmt.Errorf("config: llm.providers[%d]: duplicate provider name %q", i, p.Name)
		}
		seen[p.Name] = true
	}

	// Validate default_provider references an existing provider instance.
	if cfg.LLM.DefaultProvider != "" && !cfg.LLM.HasProvider(cfg.LLM.DefaultProvider) {
		return fmt.Errorf("config: llm.default_provider %q does not match any configured provider instance", cfg.LLM.DefaultProvider)
	}

	// Validate agent llm_provider references.
	for _, a := range cfg.Agents {
		if a.LLMProvider != "" && !cfg.LLM.HasProvider(a.LLMProvider) {
			return fmt.Errorf("config: agent %q: llm_provider %q does not match any configured provider instance", a.Name, a.LLMProvider)
		}
	}

	return nil
}

// validateProviderAPIKeys checks that referenced providers have required API keys.
func validateProviderAPIKeys(cfg *Config) error {
	// Collect all provider names that are actively referenced.
	referenced := make(map[string]bool)
	referenced[cfg.LLM.DefaultProvider] = true
	for _, f := range cfg.LLM.Fallbacks {
		if f.Provider != "" {
			referenced[f.Provider] = true
		}
	}
	for _, a := range cfg.Agents {
		if a.LLMProvider != "" {
			referenced[a.LLMProvider] = true
		}
	}
	for _, d := range cfg.LLM.Deciders {
		referenced[d.Provider] = true
	}

	for _, p := range cfg.LLM.Providers {
		if referenced[p.Name] && providerNeedsAPIKey(p.Type) && p.APIKey == "" {
			return fmt.Errorf("config: provider %q (type %s) requires an api_key", p.Name, p.Type)
		}
	}
	return nil
}

// validateAdaptersAndProviders checks adapter tokens, allowed-user lists, and LLM provider keys.
func validateAdaptersAndProviders(cfg *Config) error {
	if cfg.Telegram.Token != "" && len(cfg.Telegram.AllowedUsers) == 0 {
		return fmt.Errorf("config: telegram.allowed_users must not be empty when telegram.token is set (security requirement)")
	}
	if cfg.Telegram.Token == "" && cfg.Discord.Token == "" && !cfg.API.IsEnabled() {
		return fmt.Errorf("config: at least one adapter must be configured (telegram.token, discord.token, or api.enabled)")
	}
	if cfg.Discord.Token != "" && len(cfg.Discord.AllowedUsers) == 0 {
		return fmt.Errorf("config: discord.allowed_users must not be empty when discord.token is set (security requirement)")
	}
	if err := validateProviderInstances(cfg); err != nil {
		return err
	}
	if err := validateDeciders(cfg); err != nil {
		return err
	}
	if err := validateEvalJudgeDecider(cfg); err != nil {
		return fmt.Errorf("config: [eval]: %w", err)
	}
	if err := validateDecideTool(cfg); err != nil {
		return fmt.Errorf("config: [decide]: %w", err)
	}
	if err := validateProviderAPIKeys(cfg); err != nil {
		return err
	}
	return nil
}

func validate(cfg *Config) error {
	if err := validateAdaptersAndProviders(cfg); err != nil {
		return fmt.Errorf("validate adapters/providers: %w", err)
	}
	if err := validateSessionConfig(&cfg.Session); err != nil {
		return err
	}
	if err := validateFallbacks(cfg.LLM.Fallbacks); err != nil {
		return fmt.Errorf("validate fallbacks: %w", err)
	}
	if err := validateAgentRouting(cfg); err != nil {
		return err
	}
	if err := validateMCP(&cfg.MCP); err != nil {
		return fmt.Errorf("validate mcp: %w", err)
	}
	validateTools(cfg)
	if err := validatePlugins(cfg.Plugins, cfg.Tools); err != nil {
		return fmt.Errorf("validate plugins: %w", err)
	}
	if err := validateVoice(&cfg.Voice); err != nil {
		return fmt.Errorf("validate voice: %w", err)
	}
	if err := validateCostLimits(cfg); err != nil {
		return fmt.Errorf("validate cost limits: %w", err)
	}
	if err := validateAPI(&cfg.API); err != nil {
		return fmt.Errorf("validate api: %w", err)
	}
	return validateSubsystems(cfg)
}

// validateSubsystems checks the self-contained per-subsystem sections, split
// out of validate to keep it under the gocyclo threshold.
func validateSubsystems(cfg *Config) error {
	if err := validateWeb(&cfg.Web); err != nil {
		return fmt.Errorf("validate web: %w", err)
	}
	if err := validateSandbox(&cfg.Sandbox); err != nil {
		return fmt.Errorf("validate sandbox: %w", err)
	}
	if err := validateMemory(&cfg.Memory); err != nil {
		return fmt.Errorf("validate memory: %w", err)
	}
	if err := validateOpenRouter(&cfg.LLM.OpenRouter); err != nil {
		return fmt.Errorf("validate openrouter: %w", err)
	}
	if cfg.LLM.MaxOutputTokens < 0 {
		return fmt.Errorf("config: llm.max_output_tokens must be >= 0 (0 = provider default), got %d", cfg.LLM.MaxOutputTokens)
	}
	if err := validateEval(&cfg.Eval); err != nil {
		return fmt.Errorf("validate eval: %w", err)
	}
	if err := validateKV(&cfg.KV); err != nil {
		return fmt.Errorf("validate kv: %w", err)
	}
	if err := validateReplyGuard(&cfg.Safety.ReplyGuard); err != nil {
		return fmt.Errorf("validate safety.reply_guard: %w", err)
	}
	return nil
}

// validateKV checks the key-value store bounds. Defaults run first and turn a
// written zero into the default, so only negatives reach here.
func validateKV(k *KVConfig) error {
	if k.ListMaxBytes < 0 {
		return fmt.Errorf("config: kv.list_max_bytes must be positive, got %d", k.ListMaxBytes)
	}
	if k.ListValueHeadBytes < 0 {
		return fmt.Errorf("config: kv.list_value_head_bytes must be positive, got %d", k.ListValueHeadBytes)
	}
	if k.ListValueHeadBytes > k.ListMaxBytes {
		return fmt.Errorf("config: kv.list_value_head_bytes (%d) must not exceed kv.list_max_bytes (%d)", k.ListValueHeadBytes, k.ListMaxBytes)
	}
	for prefix, raw := range k.DefaultTTL {
		if prefix == "" || !strings.HasSuffix(prefix, ":") {
			return fmt.Errorf("config: kv.default_ttl key %q must be a namespace prefix ending in \":\"", prefix)
		}
		d, err := kv.ParseTTL(raw)
		if err != nil {
			return fmt.Errorf("config: kv.default_ttl[%q]: %w", prefix, err)
		}
		if d <= 0 {
			return fmt.Errorf("config: kv.default_ttl[%q] must be positive, got %s", prefix, raw)
		}
	}
	return nil
}

// validateReplyGuard checks the reply sanity guard settings. The size bounds
// are already defaulted and carry their own "off" sentinel, so only the action
// strings can be wrong — and a typo there must not silently read as "off".
func validateReplyGuard(rg *ReplyGuardConfig) error {
	actions := map[string]string{
		"on_role_markup":      rg.OnRoleMarkup,
		"on_oversized":        rg.OnOversized,
		"on_no_tool_calls":    rg.OnNoToolCalls,
		"on_leaked_tool_call": rg.OnLeakedToolCall,
	}
	for _, key := range []string{"on_role_markup", "on_oversized", "on_no_tool_calls", "on_leaked_tool_call"} {
		switch actions[key] {
		case "", ReplyGuardOff, ReplyGuardWarn, ReplyGuardWithhold:
		default:
			return fmt.Errorf("%s must be %q, %q or %q, got %q",
				key, ReplyGuardWithhold, ReplyGuardWarn, ReplyGuardOff, actions[key])
		}
	}
	return nil
}

// validateEval checks the eval subsystem settings.
//
// applyEvalDefaults runs first and cannot tell an explicit `= 0` from an
// omitted key, so a written zero is defaulted rather than rejected. These
// bounds therefore catch negatives and out-of-range floors — the cases a
// default can't paper over.
func validateEval(e *EvalConfig) error {
	switch e.Audit {
	case "", "full", "summary":
	default:
		return fmt.Errorf("audit must be \"full\" or \"summary\", got %q", e.Audit)
	}
	if e.MaxConcurrent < 1 {
		return fmt.Errorf("max_concurrent must be at least 1, got %d", e.MaxConcurrent)
	}
	if e.MaxCostPerRun <= 0 {
		return fmt.Errorf("max_cost_per_run must be greater than 0, got %v", e.MaxCostPerRun)
	}
	if e.DefaultK < 1 {
		return fmt.Errorf("default_k must be at least 1, got %d", e.DefaultK)
	}
	if e.CompletenessFloor <= 0 || e.CompletenessFloor > 1 {
		return fmt.Errorf("completeness_floor must be in (0, 1], got %v", e.CompletenessFloor)
	}
	if e.WinThreshold <= 0 || e.WinThreshold > 1 {
		return fmt.Errorf("win_threshold must be in (0, 1], got %v", e.WinThreshold)
	}
	// Gate thresholds are "how much worse the candidate may get before this
	// counts as a regression", so a negative one is meaningless. As with the
	// other keys here, a written 0 cannot be told from an omitted key and takes
	// the default.
	for _, g := range []struct {
		key string
		val float64
	}{
		{"gate_rejected_rate_pp", e.GateRejectedRatePP},
		{"gate_rounds_pct", e.GateRoundsPct},
		{"gate_cost_pct", e.GateCostPct},
	} {
		if g.val < 0 {
			return fmt.Errorf("%s must not be negative, got %v", g.key, g.val)
		}
	}
	if err := validateEvalJudge(e); err != nil {
		return err
	}
	return validateEvalTraces(e)
}

// validateEvalJudge validates the internal judge keys of [eval].
func validateEvalJudge(e *EvalConfig) error {
	// 0 is the omitted key, which defaults to max_cost_per_run; only a written
	// negative is wrong.
	if e.JudgeMaxCostPerRun < 0 {
		return fmt.Errorf("judge_max_cost_per_run must not be negative, got %v", e.JudgeMaxCostPerRun)
	}
	// A provider without a model selects nothing: the internal judge is off
	// unless judge_model is set, so the pairing is worth catching at load
	// rather than leaving an operator to wonder why their judge never ran.
	if e.JudgeProvider != "" && e.JudgeModel == "" {
		return errors.New("judge_provider is set but judge_model is not: the internal judge is off without a model")
	}
	return nil
}

// validateEvalJudgeDecider checks the judge_decider keys of [eval]. It needs
// the whole config, unlike validateEvalJudge, because the decider name is a
// cross-section reference into [[llm.deciders]].
func validateEvalJudgeDecider(cfg *Config) error {
	e := &cfg.Eval
	if e.JudgeDecider == "" {
		// Defaults are only applied when a decider is named, so a written
		// value here is an orphan the operator should hear about.
		if e.JudgeDeciderRecordAt != 0 || e.JudgeDeciderTimeout != "" {
			return errors.New("judge_decider_record_at or judge_decider_timeout is set but judge_decider is not: the decider stage is off without a decider")
		}
		return nil
	}
	known := slices.ContainsFunc(cfg.LLM.Deciders, func(d DeciderConfig) bool { return d.Name == e.JudgeDecider })
	if !known {
		return fmt.Errorf("judge_decider %q does not match any [[llm.deciders]] entry", e.JudgeDecider)
	}
	// Below 0.5 two of the three options can both clear the bar, and the
	// recorded winner would be whichever the provider listed first.
	if p := e.JudgeDeciderRecordAt; math.IsNaN(p) || p <= 0.5 || p > 1 {
		return fmt.Errorf("judge_decider_record_at must be in (0.5, 1], got %v", p)
	}
	if dur, err := time.ParseDuration(e.JudgeDeciderTimeout); err != nil || dur <= 0 {
		return fmt.Errorf("judge_decider_timeout %q must be a positive duration", e.JudgeDeciderTimeout)
	}
	return nil
}

// validateDecideTool checks [decide]: a named decider must exist, and an
// explicit enabled = true without one is an orphan the operator should hear
// about, since the tool stays off.
func validateDecideTool(cfg *Config) error {
	d := &cfg.Decide
	if d.Decider == "" {
		if d.Enabled != nil && *d.Enabled {
			return errors.New("enabled is true but decider is not set: the decide tool is off without a decider")
		}
		return nil
	}
	known := slices.ContainsFunc(cfg.LLM.Deciders, func(dc DeciderConfig) bool { return dc.Name == d.Decider })
	if !known {
		return fmt.Errorf("decider %q does not match any [[llm.deciders]] entry", d.Decider)
	}
	return nil
}

// validateEvalTraces validates the turn-trace keys of [eval]. Capture needs no
// validation — a bool has no wrong value, and its default is the safe one. The
// two bounds do: a negative cap or retention is meaningless, and a written 0
// takes the default like every other key here.
func validateEvalTraces(e *EvalConfig) error {
	if e.MaxTraceBytes < 0 {
		return fmt.Errorf("max_trace_bytes must not be negative, got %d", e.MaxTraceBytes)
	}
	if e.MaxTraceBytes > 0 && e.MaxTraceBytes < MinTraceBytes {
		return fmt.Errorf("max_trace_bytes must be at least %d, got %d", MinTraceBytes, e.MaxTraceBytes)
	}
	if e.RetentionDays < 0 {
		return fmt.Errorf("retention_days must not be negative, got %d", e.RetentionDays)
	}
	return nil
}

// validateOpenRouter validates the OpenRouter provider config (reasoning plus
// provider routing fields).
func validateOpenRouter(o *OpenRouterConfig) error {
	if err := ValidateOpenRouterReasoning(&o.Reasoning); err != nil {
		return fmt.Errorf("reasoning: %w", err)
	}
	if ttl := o.ProviderStickyTTL; ttl != "" {
		d, err := time.ParseDuration(ttl)
		if err != nil {
			return fmt.Errorf("provider_sticky_ttl %q is not a valid duration: %w", ttl, err)
		}
		if d < 0 {
			return fmt.Errorf("provider_sticky_ttl must not be negative")
		}
	}
	for i, slug := range o.ProviderIgnore {
		if strings.TrimSpace(slug) == "" {
			return fmt.Errorf("provider_ignore[%d] must not be blank", i)
		}
	}
	return nil
}

// ValidateOpenRouterReasoning validates the OpenRouter reasoning config fields.
func ValidateOpenRouterReasoning(r *OpenRouterReasoningCfg) error {
	if r.Effort != "" && r.MaxTokens > 0 {
		return fmt.Errorf("effort and max_tokens are mutually exclusive")
	}
	if r.Effort != "" {
		valid := map[string]bool{
			"xhigh": true, "high": true, "medium": true,
			"low": true, "minimal": true, "none": true,
		}
		if !valid[r.Effort] {
			return fmt.Errorf("invalid effort %q, must be one of: xhigh, high, medium, low, minimal, none", r.Effort)
		}
	}
	if r.MaxTokens < 0 {
		return fmt.Errorf("max_tokens must be >= 0, got %d", r.MaxTokens)
	}
	return nil
}

func validateMemory(cfg *MemoryConfig) error {
	if cfg.RetentionDays < 0 {
		return fmt.Errorf("memory.retention_days must be >= 0, got %d", cfg.RetentionDays)
	}
	if cfg.MaxConversations < 0 {
		return fmt.Errorf("memory.max_conversations must be >= 0, got %d", cfg.MaxConversations)
	}
	if cfg.CleanupInterval != "" {
		if _, err := time.ParseDuration(cfg.CleanupInterval); err != nil {
			return fmt.Errorf("memory.cleanup_interval: %w", err)
		}
	}
	return nil
}

// validWebSearchProviders is the set of supported web search provider names.
var validWebSearchProviders = map[string]bool{
	"duckduckgo": true,
	"tavily":     true,
}

func validateCostLimits(cfg *Config) error {
	if err := validateGlobalCostLimits(&cfg.LLM); err != nil {
		return err
	}
	for _, p := range cfg.LLM.Providers {
		if err := validateProviderCostLimits(p); err != nil {
			return err
		}
		if err := validateProviderModelPrices(p.Name, p.ModelPrices); err != nil {
			return err
		}
	}
	for _, a := range cfg.Agents {
		if err := validateAgentCostLimits(a, cfg.LLM.CostLimitSoft, cfg.LLM.CostLimitHard); err != nil {
			return err
		}
		if len(a.Fallbacks) > 0 {
			if err := validateFallbacks(a.Fallbacks); err != nil {
				return fmt.Errorf("config: agents[%s]: %w", a.Name, err)
			}
		}
	}
	return nil
}

func validateGlobalCostLimits(llm *LLMConfig) error {
	if llm.CostLimitSoft < 0 {
		return fmt.Errorf("config: llm.cost_limit_soft must be non-negative, got %.2f", llm.CostLimitSoft)
	}
	if llm.CostLimitHard < 0 {
		return fmt.Errorf("config: llm.cost_limit_hard must be non-negative, got %.2f", llm.CostLimitHard)
	}
	if llm.CostLimitSoft > 0 && llm.CostLimitHard > 0 && llm.CostLimitSoft > llm.CostLimitHard {
		return fmt.Errorf("config: llm.cost_limit_soft ($%.2f) must not exceed cost_limit_hard ($%.2f)", llm.CostLimitSoft, llm.CostLimitHard)
	}
	return nil
}

func validateAgentCostLimits(a AgentInstanceConfig, globalSoft, globalHard float64) error {
	if a.CostLimitSoft != nil && *a.CostLimitSoft < 0 {
		return fmt.Errorf("config: agent %q: cost_limit_soft must be non-negative", a.Name)
	}
	if a.CostLimitHard != nil && *a.CostLimitHard < 0 {
		return fmt.Errorf("config: agent %q: cost_limit_hard must be non-negative", a.Name)
	}
	soft, hard := globalSoft, globalHard
	if a.CostLimitSoft != nil {
		soft = *a.CostLimitSoft
	}
	if a.CostLimitHard != nil {
		hard = *a.CostLimitHard
	}
	if soft > 0 && hard > 0 && soft > hard {
		return fmt.Errorf("config: agent %q: cost_limit_soft ($%.2f) must not exceed cost_limit_hard ($%.2f)", a.Name, soft, hard)
	}
	return nil
}

func validateProviderCostLimits(p ProviderInstanceConfig) error {
	if p.CostLimitSoft != nil && *p.CostLimitSoft < 0 {
		return fmt.Errorf("config: provider %q: cost_limit_soft must be non-negative", p.Name)
	}
	if p.CostLimitHard != nil && *p.CostLimitHard < 0 {
		return fmt.Errorf("config: provider %q: cost_limit_hard must be non-negative", p.Name)
	}
	if p.CostLimitSoft != nil && p.CostLimitHard != nil &&
		*p.CostLimitSoft > 0 && *p.CostLimitHard > 0 &&
		*p.CostLimitSoft > *p.CostLimitHard {
		return fmt.Errorf("config: provider %q: cost_limit_soft ($%.2f) must not exceed cost_limit_hard ($%.2f)",
			p.Name, *p.CostLimitSoft, *p.CostLimitHard)
	}
	if p.DefaultRatePerKTokens != nil && *p.DefaultRatePerKTokens < 0 {
		return fmt.Errorf("config: provider %q: default_rate_per_1k_tokens must be non-negative", p.Name)
	}
	return nil
}

func validateProviderModelPrices(provider string, prices map[string]ModelPriceConfig) error {
	for model, mp := range prices {
		if mp.InputPerMTok < 0 || mp.OutputPerMTok < 0 || mp.CachedInputPerMTok < 0 {
			return fmt.Errorf("config: provider %q model %q: rates must be non-negative", provider, model)
		}
	}
	return nil
}

func validateWeb(w *WebConfig) error {
	if w.Enabled != nil && !*w.Enabled {
		return nil
	}
	if !validWebSearchProviders[w.Search.Provider] {
		return fmt.Errorf("config: web.search.provider: unsupported provider %q — must be one of: duckduckgo, tavily", w.Search.Provider)
	}
	if w.Search.Provider == "tavily" && w.Search.APIKey == "" {
		return fmt.Errorf("config: web.search.api_key is required when using tavily provider")
	}
	if w.Search.MaxResults < 1 || w.Search.MaxResults > 20 {
		return fmt.Errorf("config: web.search.max_results must be between 1 and 20, got %d", w.Search.MaxResults)
	}
	if w.Fetch.MaxResponseChars < 1 || w.Fetch.MaxResponseChars > 100000 {
		return fmt.Errorf("config: web.fetch.max_response_chars must be between 1 and 100000, got %d", w.Fetch.MaxResponseChars)
	}
	if err := validateFetchDomains("allowed_domains", w.Fetch.AllowedDomains); err != nil {
		return err
	}
	if err := validateFetchDomains("blocked_domains", w.Fetch.BlockedDomains); err != nil {
		return err
	}
	return validatePrivateHosts(w.Fetch.AllowedPrivateHosts)
}

// validatePrivateHosts applies netguard's rules, then the DNS label rules
// the domain lists use, so a typo fails at load instead of matching nothing.
func validatePrivateHosts(entries []string) error {
	names, _, err := netguard.ParsePrivateHosts(entries)
	if err != nil {
		return fmt.Errorf("config: web.fetch.allowed_private_hosts: %w", err)
	}
	for _, n := range names {
		for _, label := range strings.Split(n, ".") {
			if !validDNSLabel(label) {
				return fmt.Errorf("config: web.fetch.allowed_private_hosts: entry %q: not a host name (letters, digits and inner hyphens, separated by single dots)", n)
			}
		}
	}
	return nil
}

const fetchDomainHint = `use a bare host such as "example.com" or "*.example.com"`

// validateFetchDomains rejects entries that could never match a host, so a
// blocked_domains typo cannot fail open silently.
func validateFetchDomains(key string, entries []string) error {
	for _, e := range entries {
		if problem := fetchDomainProblem(e); problem != "" {
			return fmt.Errorf("config: web.fetch.%s: invalid entry %q: %s; %s", key, e, problem, fetchDomainHint)
		}
	}
	return nil
}

// fetchDomainProblem returns why e is not a valid pattern, or "". The part
// after "*." and before one trailing dot (the matcher trims one too) must map
// through IDNA the way net/http does, then be plain DNS labels. IP checks run
// on the mapped form, which is what net/http dials.
func fetchDomainProblem(e string) string {
	if strings.HasPrefix(e, ".") {
		return fmt.Sprintf("a leading dot matches nothing; for a domain and its subdomains use %q", "*"+e)
	}
	host, err := netguard.HostToASCII(strings.TrimSuffix(strings.TrimPrefix(e, "*."), "."))
	if err != nil {
		return err.Error()
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil || netguard.EndsInNumber(host) {
		return "IP literals aren't supported (the lists match host names; allow_private, allow_loopback and allowed_private_hosts control address ranges)"
	}
	for _, label := range strings.Split(host, ".") {
		if !validDNSLabel(label) {
			return "not a host name (letters, digits and inner hyphens, separated by single dots)"
		}
	}
	return ""
}

func validDNSLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func validateSandbox(s *SandboxConfig) error {
	switch s.Runtime {
	case "docker", "kubernetes":
		// valid
	default:
		return fmt.Errorf("config: sandbox.runtime: invalid value %q — must be \"docker\" or \"kubernetes\"", s.Runtime)
	}
	return nil
}

// validateAgents checks all agent instance entries. Returns the set of valid
// agent names for cross-referencing by other validators.
func validateAgents(agents []AgentInstanceConfig, sessionTier string) (map[string]bool, error) {
	if len(agents) == 0 {
		return map[string]bool{}, nil
	}

	names := make(map[string]bool, len(agents))
	wildcards := make(map[string]string) // adapter → agent name (for conflict detection)

	for i, a := range agents {
		if a.Name == "" {
			return nil, fmt.Errorf("config: agents[%d]: name is required", i)
		}
		if names[a.Name] {
			return nil, fmt.Errorf("config: agents[%d]: duplicate agent name %q", i, a.Name)
		}
		names[a.Name] = true

		if a.PersonaDir == "" {
			return nil, fmt.Errorf("config: agent %q: persona_dir is required", a.Name)
		}

		if a.SessionTier != "" {
			if err := validateTier(a.SessionTier, fmt.Sprintf("agent %q: session_tier", a.Name)); err != nil {
				return nil, err
			}
		}

		if err := validateAgentCounts(a); err != nil {
			return nil, err
		}

		if err := validateTimezone(a.Timezone, fmt.Sprintf("agent %q: timezone", a.Name)); err != nil {
			return nil, err
		}

		if err := validateAutoApproveTools(a); err != nil {
			return nil, err
		}

		if err := validateAlwaysOnSkills(a); err != nil {
			return nil, err
		}

		if err := validateAgentBindings(a, wildcards); err != nil {
			return nil, err
		}
	}

	if err := validateSupervisorRefs(agents, names, sessionTier); err != nil {
		return nil, err
	}

	return names, nil
}

// validateAgentCounts rejects negative count/size knobs, where 0 = default.
func validateAgentCounts(a AgentInstanceConfig) error {
	if a.MaxContextMessages < 0 {
		return fmt.Errorf("config: agent %q: max_context_messages must be >= 0 (0 = default)", a.Name)
	}
	if a.MaxToolRounds < 0 {
		return fmt.Errorf("config: agent %q: max_tool_rounds must be >= 0 (0 = default)", a.Name)
	}
	if a.MaxOutputTokens < 0 {
		return fmt.Errorf("config: agent %q: max_output_tokens must be >= 0 (0 = inherit llm.max_output_tokens)", a.Name)
	}
	if a.SupervisorMaxArgsBytes < 0 {
		return fmt.Errorf("config: agent %q: supervisor_max_args_bytes must be >= 0 (0 = default)", a.Name)
	}
	return nil
}

// validateAlwaysOnSkills checks syntax only. A name no loaded skill has is
// warned about when the agent is wired, since skills load after config.
func validateAlwaysOnSkills(a AgentInstanceConfig) error {
	seen := make(map[string]bool, len(a.AlwaysOnSkills))
	for i, name := range a.AlwaysOnSkills {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("config: agent %q: always_on_skills[%d]: skill name must not be empty", a.Name, i)
		}
		if strings.TrimSpace(name) != name {
			return fmt.Errorf("config: agent %q: always_on_skills[%d]: skill name %q must not start or end with whitespace", a.Name, i, name)
		}
		if seen[name] {
			return fmt.Errorf("config: agent %q: always_on_skills[%d]: duplicate skill name %q", a.Name, i, name)
		}
		seen[name] = true
	}
	return nil
}

// validateAutoApproveTools checks an agent's auto_approve_tools entries.
//
// Only syntax is checked: MCP tool names are known after servers connect, and
// a remote server may connect late or be temporarily down, so config load
// cannot verify that a name exists. Unknown names are reconciled against the
// advertised tool set at wiring time and logged as warnings there — never
// dropped from the rule set, never fatal. Note that ValidResourceName is
// deliberately not applied: MCP tool names legitimately contain hyphens
// (e.g. "find-completed-tasks").
func validateAutoApproveTools(a AgentInstanceConfig) error {
	if len(a.AutoApproveTools) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(a.AutoApproveTools))
	for i, name := range a.AutoApproveTools {
		if name == "" {
			return fmt.Errorf("config: agent %q: auto_approve_tools[%d]: tool name must not be empty", a.Name, i)
		}
		if strings.ContainsFunc(name, unicode.IsSpace) {
			return fmt.Errorf("config: agent %q: auto_approve_tools[%d]: tool name %q must not contain whitespace", a.Name, i, name)
		}
		if seen[name] {
			return fmt.Errorf("config: agent %q: auto_approve_tools[%d]: duplicate tool name %q", a.Name, i, name)
		}
		// A bare persona_memory_manage or persona_update covers every
		// operation; "tool:operation" covers one.
		if err := approval.ValidateRuleName(name, true); err != nil {
			return fmt.Errorf("config: agent %q: auto_approve_tools[%d]: %w", a.Name, i, err)
		}
		seen[name] = true
	}

	// Only flag an explicitly-set non-supervised tier: an empty session_tier
	// inherits the global [session] tier, which may well be "supervised".
	if a.SessionTier != "" && a.SessionTier != "supervised" {
		slog.Info("auto_approve_tools set on a non-supervised agent — the list is dormant until the tier is supervised",
			"agent", a.Name, "session_tier", a.SessionTier, "tools", len(a.AutoApproveTools))
	}

	return nil
}

// validateAgentBindings checks adapter bindings for a single agent.
func validateAgentBindings(a AgentInstanceConfig, wildcards map[string]string) error {
	for _, binding := range a.Adapters {
		if binding == "" {
			return fmt.Errorf("config: agent %q: empty adapter binding", a.Name)
		}
		if !strings.Contains(binding, ":") {
			if prev, ok := wildcards[binding]; ok {
				return fmt.Errorf("config: agent %q: wildcard binding %q conflicts with agent %q", a.Name, binding, prev)
			}
			wildcards[binding] = a.Name
		}
	}
	return nil
}

// EffectiveSkillIndex is the agent's skill_index when set, else global.
func (a AgentInstanceConfig) EffectiveSkillIndex(global bool) bool {
	if a.SkillIndex != nil {
		return *a.SkillIndex
	}
	return global
}

// EffectiveMaxOutputTokens is the agent's own max_output_tokens, else the
// global llm.max_output_tokens.
func (a AgentInstanceConfig) EffectiveMaxOutputTokens(global int) int {
	if a.MaxOutputTokens > 0 {
		return a.MaxOutputTokens
	}
	return global
}

// effectiveTier is the tier an agent's engine runs under: its own
// session_tier, else [session] tier.
func effectiveTier(a AgentInstanceConfig, sessionTier string) string {
	if a.SessionTier != "" {
		return a.SessionTier
	}
	return sessionTier
}

// validateSupervisorRefs checks supervisor field references across agents.
// sessionTier is the defaulted [session] tier that an empty session_tier
// inherits.
func validateSupervisorRefs(agents []AgentInstanceConfig, names map[string]bool, sessionTier string) error {
	agentByName := make(map[string]AgentInstanceConfig, len(agents))
	for _, a := range agents {
		agentByName[a.Name] = a
	}
	for _, a := range agents {
		if a.Supervisor == "" {
			continue
		}
		if tier := effectiveTier(a, sessionTier); tier != "supervised" {
			return fmt.Errorf("config: agent %q: supervisor is only meaningful when the session tier is \"supervised\" (got %q)", a.Name, tier)
		}
		if !names[a.Supervisor] {
			return fmt.Errorf("config: agent %q: supervisor %q not found", a.Name, a.Supervisor)
		}
		if a.Supervisor == a.Name {
			return fmt.Errorf("config: agent %q: cannot supervise itself", a.Name)
		}
		sup := agentByName[a.Supervisor]
		if sup.Supervisor != "" {
			return fmt.Errorf("config: agent %q: supervisor %q itself has a supervisor — chaining is not supported", a.Name, a.Supervisor)
		}
		if effectiveTier(sup, sessionTier) == "supervised" {
			return fmt.Errorf("config: agent %q: supervisor %q must not use the \"supervised\" tier (would deadlock); set its session_tier", a.Name, a.Supervisor)
		}
	}
	return nil
}

// validateAgentRouting validates agents, channels, and schedules together,
// since channels and schedules both reference agent names.
func validateAgentRouting(cfg *Config) error {
	agentNames, err := validateAgents(cfg.Agents, cfg.Session.Tier)
	if err != nil {
		return fmt.Errorf("validate agents: %w", err)
	}
	if err := validateChannels(cfg.Channels, agentNames); err != nil {
		return fmt.Errorf("validate channels: %w", err)
	}
	channelNames := make(map[string]bool, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		channelNames[ch.Name] = true
	}
	if err := validateSchedules(cfg.Schedules, agentNames, channelNames); err != nil {
		return fmt.Errorf("validate schedules: %w", err)
	}
	return nil
}

func validateChannels(channels []ChannelConfig, agentNames map[string]bool) error {
	names := make(map[string]bool, len(channels))
	specifics := make(map[string]string) // "adapter:externalID" → channel name
	wildcards := make(map[string]string) // "adapter" → channel name

	for i, ch := range channels {
		if ch.Name == "" {
			return fmt.Errorf("config: channels[%d]: name is required", i)
		}
		if names[ch.Name] {
			return fmt.Errorf("config: channels[%d]: duplicate channel name %q", i, ch.Name)
		}
		names[ch.Name] = true

		if ch.Agent == "" {
			return fmt.Errorf("config: channel %q: agent is required", ch.Name)
		}
		if !agentNames[ch.Agent] {
			return fmt.Errorf("config: channel %q: agent %q not found", ch.Name, ch.Agent)
		}

		if ch.Delivery != "" && ch.Delivery != "single" && ch.Delivery != "broadcast" {
			return fmt.Errorf("config: channel %q: delivery must be \"single\" or \"broadcast\"", ch.Name)
		}

		if ch.SessionMode != "" && ch.SessionMode != "persistent" && ch.SessionMode != "ephemeral" {
			return fmt.Errorf("config: channel %q: session_mode must be \"persistent\" or \"ephemeral\"", ch.Name)
		}

		if err := validateChannelBindings(ch, specifics, wildcards); err != nil {
			return err
		}
	}
	return nil
}

func validateChannelBindings(ch ChannelConfig, specifics, wildcards map[string]string) error {
	var specificCount int
	for _, binding := range ch.Adapters {
		if binding == "" {
			return fmt.Errorf("config: channel %q: empty adapter binding", ch.Name)
		}
		if strings.Contains(binding, ":") {
			specificCount++
			if prev, ok := specifics[binding]; ok {
				return fmt.Errorf("config: channel %q: adapter binding %q conflicts with channel %q", ch.Name, binding, prev)
			}
			specifics[binding] = ch.Name
		} else {
			if prev, ok := wildcards[binding]; ok {
				return fmt.Errorf("config: channel %q: wildcard binding %q conflicts with channel %q", ch.Name, binding, prev)
			}
			wildcards[binding] = ch.Name
		}
	}

	if ch.SessionMode == "ephemeral" && specificCount > 1 {
		return fmt.Errorf("config: channel %q: ephemeral channels cannot have multiple specific adapter bindings", ch.Name)
	}
	return nil
}

// validTTSVoices is the set of supported OpenAI TTS voice IDs.
var validTTSVoices = map[string]bool{
	"alloy": true, "echo": true, "fable": true,
	"onyx": true, "nova": true, "shimmer": true,
}

func validateVoice(v *VoiceConfig) error {
	if v.STTProvider != "" && v.STTProvider != "openai" {
		return fmt.Errorf("config: voice.stt_provider: unsupported provider %q — only \"openai\" is supported", v.STTProvider)
	}
	if v.TTSProvider != "" && v.TTSProvider != "openai" {
		return fmt.Errorf("config: voice.tts_provider: unsupported provider %q — only \"openai\" is supported", v.TTSProvider)
	}
	if (v.STTProvider == "openai" || v.TTSProvider == "openai") && v.OpenAI.APIKey == "" {
		return fmt.Errorf("config: voice.openai.api_key is required when using OpenAI voice providers")
	}
	if v.TTSProvider != "" && !validTTSVoices[v.TTSVoice] {
		return fmt.Errorf("config: voice.tts_voice: invalid voice %q — must be one of: alloy, echo, fable, onyx, nova, shimmer", v.TTSVoice)
	}
	return nil
}

// ValidateFallbacks checks that each fallback rule has valid trigger/action
// combinations and all required fields for its action type.
func ValidateFallbacks(fallbacks []FallbackConfig) error {
	return validateFallbacks(fallbacks)
}

func validateFallbacks(fallbacks []FallbackConfig) error {
	for i, f := range fallbacks {
		if err := validateFallback(i, f); err != nil {
			return err
		}
	}
	return nil
}

func validateFallback(i int, f FallbackConfig) error {
	switch f.Trigger {
	case "error", "rate_limit", "cost_limit":
	case "low_funds":
		// Tolerated at validation time — applyDefaults migrates these to
		// cost_limit before they ever reach the runtime. We accept the
		// legacy value so REST PATCH bodies posted by old clients still
		// pass validation.
	default:
		return fmt.Errorf("config: llm.fallback[%d]: invalid trigger %q", i, f.Trigger)
	}
	switch f.Action {
	case "switch_provider":
		if f.Provider == "" {
			return fmt.Errorf("config: llm.fallback[%d]: action \"switch_provider\" requires provider field", i)
		}
	case "switch_model":
		if f.Model == "" {
			return fmt.Errorf("config: llm.fallback[%d]: action \"switch_model\" requires model field", i)
		}
	case "wait_and_retry":
		if f.MaxRetries <= 0 {
			return fmt.Errorf("config: llm.fallback[%d]: action \"wait_and_retry\" requires max_retries > 0", i)
		}
	default:
		return fmt.Errorf("config: llm.fallback[%d]: invalid action %q", i, f.Action)
	}
	if f.Trigger == "cost_limit" {
		if err := validateFallbackScope(i, f.Scope); err != nil {
			return err
		}
	}
	if f.Backoff != "" && f.Backoff != "exponential" && f.Backoff != "constant" {
		return fmt.Errorf("config: llm.fallback[%d]: invalid backoff %q — must be \"exponential\" or \"constant\"", i, f.Backoff)
	}
	return nil
}

func validateFallbackScope(i int, scope string) error {
	switch scope {
	case "soft", "hard":
		return nil
	case "":
		return fmt.Errorf("config: llm.fallback[%d]: trigger \"cost_limit\" requires scope (\"soft\" or \"hard\")", i)
	default:
		return fmt.Errorf("config: llm.fallback[%d]: invalid scope %q — must be \"soft\" or \"hard\"", i, scope)
	}
}

// validateSchedules checks all schedule entries for structural correctness.
// Expression format validation (cron syntax, duration strings) is intentionally
// deferred to the scheduler at startup, keeping the config and scheduler packages
// independent.
func validateSchedules(schedules []ScheduleConfig, agentNames map[string]bool, channelNames map[string]bool) error {
	names := make(map[string]bool, len(schedules))
	for i, s := range schedules {
		if s.Name == "" {
			return fmt.Errorf("config: schedules[%d]: name is required", i)
		}
		if names[s.Name] {
			return fmt.Errorf("config: schedules[%d]: duplicate schedule name %q", i, s.Name)
		}
		names[s.Name] = true

		if s.Type == "" {
			return fmt.Errorf("config: schedule %q: type is required (must be \"system\" or \"agent\")", s.Name)
		}
		switch s.Type {
		case "system", "agent":
			// valid
		default:
			return fmt.Errorf("config: schedule %q: invalid type %q — must be \"system\" or \"agent\"", s.Name, s.Type)
		}

		if s.Schedule == "" {
			return fmt.Errorf("config: schedule %q: schedule expression is required", s.Name)
		}

		if s.SessionTier != "" {
			if err := validateTier(s.SessionTier, fmt.Sprintf("schedule %q: session_tier", s.Name)); err != nil {
				return err
			}
		}

		if s.SessionMode != "" {
			switch s.SessionMode {
			case "shared", "isolated":
				// valid
			default:
				return fmt.Errorf(
					"config: schedule %q: invalid session_mode %q — must be \"shared\" or \"isolated\"",
					s.Name, s.SessionMode,
				)
			}
		}

		if s.Agent != "" && !agentNames[s.Agent] {
			return fmt.Errorf("config: schedule %q: agent %q does not exist", s.Name, s.Agent)
		}

		if err := validateScheduleDelivery(s, channelNames); err != nil {
			return err
		}
	}
	return nil
}

// validateScheduleDelivery checks where a schedule's reply goes: a channel,
// or nowhere for a headless schedule, never both.
func validateScheduleDelivery(s ScheduleConfig, channelNames map[string]bool) error {
	if s.Headless && s.Channel != "" {
		return fmt.Errorf("config: schedule %q: a headless schedule answers in no chat, so leave channel empty", s.Name)
	}
	return validateScheduleChannel(s.Name, s.Channel, channelNames)
}

// ParseChannel splits a channel string like "telegram:123456" into adapter
// name and external ID. Returns false if the format is invalid.
func ParseChannel(channel string) (adapterName, externalID string, ok bool) {
	idx := strings.IndexByte(channel, ':')
	if idx <= 0 || idx == len(channel)-1 {
		return "", "", false
	}
	return channel[:idx], channel[idx+1:], true
}

// IsChannelRef returns true when the channel string uses the @-prefix
// named channel syntax (e.g. "@work").
func IsChannelRef(channel string) bool {
	return strings.HasPrefix(channel, "@")
}

// ParseChannelRef extracts the channel name from an @-prefixed reference.
// Returns the name and true, or ("", false) if the string is not a channel ref.
func ParseChannelRef(channel string) (name string, ok bool) {
	if !IsChannelRef(channel) {
		return "", false
	}
	name = channel[1:]
	if name == "" {
		return "", false
	}
	return name, true
}

// validateScheduleChannel validates the channel format and cross-validates
// @channelname references against configured channels.
func validateScheduleChannel(scheduleName, channel string, channelNames map[string]bool) error {
	if err := validateChannel(scheduleName, channel); err != nil {
		return err
	}
	if name, ok := ParseChannelRef(channel); ok {
		if !channelNames[name] {
			return fmt.Errorf(
				"config: schedule %q: channel reference @%s does not match any configured [[channels]]",
				scheduleName, name,
			)
		}
	}
	return nil
}

func validateChannel(scheduleName, channel string) error {
	if channel == "" {
		return nil
	}
	// Accept @channelname references — cross-validation happens in validateSchedules.
	if IsChannelRef(channel) {
		if _, ok := ParseChannelRef(channel); !ok {
			return fmt.Errorf(
				"config: schedule %q: channel %q is an invalid channel reference (use \"@channelname\")",
				scheduleName, channel,
			)
		}
		return nil
	}
	if _, _, ok := ParseChannel(channel); !ok {
		return fmt.Errorf(
			"config: schedule %q: channel %q is not in adapter:externalID or @channelname format",
			scheduleName, channel,
		)
	}
	return nil
}

// validAPIScopes delegates to the canonical scope list so that config
// validation and the API server can never drift apart.
var validAPIScopes = scope.Valid

func validateAPI(api *APIConfig) error {
	if !api.IsEnabled() {
		return nil
	}
	if api.TLS {
		if api.CertFile == "" {
			return fmt.Errorf("config: api.cert_file is required when api.tls is true")
		}
		if api.KeyFile == "" {
			return fmt.Errorf("config: api.key_file is required when api.tls is true")
		}
	}
	if err := validateAPIKeys(api.Keys); err != nil {
		return err
	}
	if api.WebSocketReplayBufferTTL != "" {
		if _, err := time.ParseDuration(api.WebSocketReplayBufferTTL); err != nil {
			return fmt.Errorf("config: api.websocket_replay_buffer_ttl: invalid duration %q: %w", api.WebSocketReplayBufferTTL, err)
		}
	}
	if err := validateTimezone(api.Timezone, "api.timezone"); err != nil {
		return err
	}
	if err := validateAuth(&api.Auth); err != nil {
		return err
	}
	if err := validateMCPServer(&api.MCPServer); err != nil {
		return err
	}
	return nil
}

func validateMCPServer(m *APIMCPServerConfig) error {
	switch m.Transport {
	case "", "streamable", "sse":
	default:
		return fmt.Errorf("config: api.mcp_server.transport: must be \"streamable\" or \"sse\", got %q", m.Transport)
	}
	if m.SessionTimeout != "" {
		if _, err := time.ParseDuration(m.SessionTimeout); err != nil {
			return fmt.Errorf("config: api.mcp_server.session_timeout: invalid duration %q: %w", m.SessionTimeout, err)
		}
	}
	if m.ChatTimeout != "" {
		if _, err := time.ParseDuration(m.ChatTimeout); err != nil {
			return fmt.Errorf("config: api.mcp_server.chat_timeout: invalid duration %q: %w", m.ChatTimeout, err)
		}
	}
	return nil
}

func validateAPIKeys(keys []APIKeyConfig) error {
	names := make(map[string]bool, len(keys))
	for i, k := range keys {
		if k.Name == "" {
			return fmt.Errorf("config: api.keys[%d]: name is required", i)
		}
		if names[k.Name] {
			return fmt.Errorf("config: api.keys[%d]: duplicate key name %q", i, k.Name)
		}
		names[k.Name] = true
		if k.Key == "" {
			return fmt.Errorf("config: api.keys[%d] (%s): key is required", i, k.Name)
		}
		if len(k.Scopes) == 0 {
			return fmt.Errorf("config: api.keys[%d] (%s): at least one scope is required", i, k.Name)
		}
		for _, s := range k.Scopes {
			if _, ok := validAPIScopes[s]; !ok {
				return fmt.Errorf("config: api.keys[%d] (%s): invalid scope %q", i, k.Name, s)
			}
		}
	}
	return nil
}

func validateTimezone(tz, field string) error {
	if tz == "" {
		return nil
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return fmt.Errorf("config: %s: invalid IANA timezone %q: %w", field, tz, err)
	}
	return nil
}

func validateAuth(auth *APIAuthConfig) error {
	hasPassword := auth.PasswordHash != ""
	hasOIDC := auth.OIDC.Enabled

	if !hasPassword && !hasOIDC {
		return nil // no auth configured — API key only
	}

	// Session secret required when either auth method is active.
	if auth.SessionSecret == "" {
		return fmt.Errorf("config: api.auth.session_secret is required when password or OIDC auth is configured")
	}

	if hasPassword {
		if !strings.HasPrefix(auth.PasswordHash, "$2a$") && !strings.HasPrefix(auth.PasswordHash, "$2b$") {
			return fmt.Errorf("config: api.auth.password_hash must be a bcrypt hash (starts with $2a$ or $2b$)")
		}
	}

	if hasOIDC {
		o := &auth.OIDC
		if o.Issuer == "" {
			return fmt.Errorf("config: api.auth.oidc.issuer is required when OIDC is enabled")
		}
		if o.ClientID == "" {
			return fmt.Errorf("config: api.auth.oidc.client_id is required when OIDC is enabled")
		}
		if o.ClientSecret == "" {
			return fmt.Errorf("config: api.auth.oidc.client_secret is required when OIDC is enabled")
		}
		if o.RedirectURL == "" {
			return fmt.Errorf("config: api.auth.oidc.redirect_url is required when OIDC is enabled")
		}
		if len(o.AllowedEmails) == 0 {
			return fmt.Errorf("config: api.auth.oidc.allowed_emails must not be empty when OIDC is enabled")
		}
	}

	if _, err := time.ParseDuration(auth.SessionMaxAge); err != nil {
		return fmt.Errorf("config: api.auth.session_max_age: invalid duration %q: %w", auth.SessionMaxAge, err)
	}

	return nil
}

func validateMCP(mcp *MCPConfig) error {
	if mcp.RequestTimeoutSecs < 0 {
		return fmt.Errorf("config: mcp.request_timeout_secs must be non-negative")
	}
	if mcp.SSEKeepAliveSecs < 0 {
		return fmt.Errorf("config: mcp.sse_keep_alive_secs must be non-negative")
	}
	if mcp.MaxRestartAttempts < 0 {
		return fmt.Errorf("config: mcp.max_restart_attempts must be non-negative")
	}
	if mcp.MaxRestartBackoff != "" {
		d, err := time.ParseDuration(mcp.MaxRestartBackoff)
		if err != nil {
			return fmt.Errorf("config: mcp.max_restart_backoff: invalid duration %q: %w", mcp.MaxRestartBackoff, err)
		}
		if d <= 0 {
			return fmt.Errorf("config: mcp.max_restart_backoff must be positive")
		}
	}
	if mcp.RestartCooldown != "" {
		if _, err := time.ParseDuration(mcp.RestartCooldown); err != nil {
			return fmt.Errorf("config: mcp.restart_cooldown: invalid duration %q: %w", mcp.RestartCooldown, err)
		}
	}
	if mcp.DrainTimeout != "" {
		if _, err := time.ParseDuration(mcp.DrainTimeout); err != nil {
			return fmt.Errorf("config: mcp.drain_timeout: invalid duration %q: %w", mcp.DrainTimeout, err)
		}
	}
	if mcp.InitRetryAttempts < 1 {
		return fmt.Errorf("config: mcp.init_retry_attempts must be at least 1 (set to 1 to disable retries)")
	}
	if mcp.InitRetryBackoff != "" {
		if _, err := time.ParseDuration(mcp.InitRetryBackoff); err != nil {
			return fmt.Errorf("config: mcp.init_retry_backoff: invalid duration %q: %w", mcp.InitRetryBackoff, err)
		}
	}
	return nil
}

func validateTools(cfg *Config) {
	for name, tc := range cfg.Tools {
		if !tc.IsEnabled() {
			continue
		}
		if err := validateToolConfig(name, tc); err != nil {
			if cfg.ToolWarnings == nil {
				cfg.ToolWarnings = make(map[string]string)
			}
			cfg.ToolWarnings[name] = err.Error()
			v := false
			tc.Enabled = &v
			cfg.Tools[name] = tc
		}
	}
}

func validateToolConfig(name string, tc ToolConfig) error {
	if err := validateToolTransport(name, tc); err != nil {
		return err
	}
	return validateToolAuth(name, tc)
}

func validateToolTransport(name string, tc ToolConfig) error {
	transport := tc.Transport
	if transport == "" {
		transport = "stdio"
	}
	switch transport {
	case "stdio":
		if tc.Command == "" {
			return fmt.Errorf("config: tools.%s: command is required for stdio transport", name)
		}
		if tc.URL != "" {
			return fmt.Errorf("config: tools.%s: url must be empty for stdio transport", name)
		}
		if len(tc.Headers) > 0 {
			return fmt.Errorf("config: tools.%s: headers are not supported for stdio transport", name)
		}
		if tc.Auth != "" {
			return fmt.Errorf("config: tools.%s: auth is only supported for sse transport", name)
		}
	case "sse":
		if tc.URL == "" {
			return fmt.Errorf("config: tools.%s: url is required for sse transport", name)
		}
		if tc.Command != "" {
			return fmt.Errorf("config: tools.%s: command must be empty for sse transport", name)
		}
		if len(tc.Args) > 0 {
			return fmt.Errorf("config: tools.%s: args must be empty for sse transport", name)
		}
	default:
		return fmt.Errorf("config: tools.%s: unsupported transport %q (must be \"stdio\" or \"sse\")", name, transport)
	}
	return nil
}

func validateToolAuth(name string, tc ToolConfig) error {
	switch tc.Auth {
	case "", "oauth":
	default:
		return fmt.Errorf("config: tools.%s: unsupported auth %q (must be \"\" or \"oauth\")", name, tc.Auth)
	}
	if tc.Auth == "oauth" {
		hasID := tc.ClientID != ""
		hasSecret := tc.ClientSecret != ""
		if hasID != hasSecret {
			return fmt.Errorf("config: tools.%s: client_id and client_secret must both be set or both empty", name)
		}
	}
	if tc.Auth != "oauth" {
		if tc.ClientID != "" || tc.ClientSecret != "" {
			return fmt.Errorf("config: tools.%s: client_id and client_secret require auth = \"oauth\"", name)
		}
		if len(tc.Scopes) > 0 {
			return fmt.Errorf("config: tools.%s: scopes require auth = \"oauth\"", name)
		}
	}
	return nil
}

// validPluginTypes are the recognised type values for plugins.
var validPluginTypes = map[string]bool{"subprocess": true, "docker": true}

func validatePlugins(plugins map[string]PluginConfig, tools map[string]ToolConfig) error {
	for name, pc := range plugins {
		if pc.Type == "" {
			return fmt.Errorf("config: plugins.%s: type is required (\"subprocess\" or \"docker\")", name)
		}
		if !validPluginTypes[pc.Type] {
			return fmt.Errorf("config: plugins.%s: invalid type %q", name, pc.Type)
		}
		if pc.Type == "docker" {
			if pc.Image == "" {
				return fmt.Errorf("config: plugins.%s: image is required for docker plugins", name)
			}
		} else {
			if pc.Command == "" {
				return fmt.Errorf("config: plugins.%s: command is required", name)
			}
		}
		if _, exists := tools[name]; exists {
			return fmt.Errorf("config: plugins.%s: name conflicts with tools.%s", name, name)
		}
	}
	return nil
}

func DefaultConfigPath() string {
	return filepath.Join(defaultDataDir(), "denkeeper.toml")
}

// DefaultDBPath returns the default path for the SQLite database.
func DefaultDBPath() string {
	return filepath.Join(defaultDataDir(), "data", "memory.db")
}

// defaultDataDir returns the data directory from DENKEEPER_DATA_DIR or ~/.denkeeper.
func defaultDataDir() string {
	if v := os.Getenv("DENKEEPER_DATA_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".denkeeper")
}
