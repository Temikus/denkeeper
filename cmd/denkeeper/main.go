package main

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // embed IANA timezone database for minimal Docker images

	"github.com/spf13/cobra"

	"github.com/Temikus/denkeeper/internal/adapter"
	"github.com/Temikus/denkeeper/internal/adapter/discord"
	"github.com/Temikus/denkeeper/internal/adapter/telegram"
	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/api"
	"github.com/Temikus/denkeeper/internal/approval"
	"github.com/Temikus/denkeeper/internal/audit"
	"github.com/Temikus/denkeeper/internal/browser"
	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/decidemcp"
	"github.com/Temikus/denkeeper/internal/eval"
	"github.com/Temikus/denkeeper/internal/kv"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/llm/llmfactory"
	"github.com/Temikus/denkeeper/internal/llm/pricing"
	"github.com/Temikus/denkeeper/internal/mcpserver"
	"github.com/Temikus/denkeeper/internal/onboarding/chatapp"
	"github.com/Temikus/denkeeper/internal/opsreport"
	dkotel "github.com/Temikus/denkeeper/internal/otel"
	"github.com/Temikus/denkeeper/internal/persona"
	"github.com/Temikus/denkeeper/internal/plugin"
	"github.com/Temikus/denkeeper/internal/sandbox"
	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/scriptmcp"
	"github.com/Temikus/denkeeper/internal/security"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/skilleffect"
	"github.com/Temikus/denkeeper/internal/task"
	"github.com/Temikus/denkeeper/internal/tool"
	openaivoice "github.com/Temikus/denkeeper/internal/voice/openai"
	"github.com/Temikus/denkeeper/internal/web"
	"github.com/Temikus/denkeeper/internal/webfetch"
	"github.com/Temikus/denkeeper/internal/webmcp"
	"github.com/Temikus/denkeeper/internal/websearch"
)

// Build-time variables set via ldflags.
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

var cfgFile string

func main() {
	rootCmd := &cobra.Command{
		Use:   "denkeeper",
		Short: "Denkeeper — a security-first personal AI agent",
	}

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the Denkeeper agent",
		RunE:  runServe,
	}
	serveCmd.Flags().StringVarP(&cfgFile, "config", "c", "", "config file path (default: ~/.denkeeper/denkeeper.toml)")

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Printf("denkeeper version %s\n", version)
			fmt.Printf("  commit:    %s\n", commit)
			fmt.Printf("  built:     %s\n", date)
			fmt.Printf("  go:        %s\n", runtime.Version())
			fmt.Printf("  platform:  %s/%s\n", runtime.GOOS, runtime.GOARCH)
		},
	}

	rootCmd.AddCommand(serveCmd, versionCmd, newKeysCmd(), newPluginCmd(), newSessionsCmd(), newPasswdCmd(), newDecideCmd(), newKVCmd(), newAuditCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(exitCode(err))
	}
}

// parseChannel delegates to config.ParseChannel for backward compatibility.
func parseChannel(channel string) (adapterName, externalID string, ok bool) {
	return config.ParseChannel(channel)
}

// scheduleChannelResult holds the resolved delivery targets for a schedule.
type scheduleChannelResult struct {
	conversationID string
	targets        []agent.AdapterBinding
}

// resolveScheduleChannel resolves a schedule's channel string into delivery
// targets. Supports both "adapter:externalID" and "@channelname" formats.
// For broadcast channels, all specific bindings are returned.
func resolveScheduleChannel(channel string, d *agent.Dispatcher) (*scheduleChannelResult, error) {
	if channel == "" {
		return &scheduleChannelResult{}, nil
	}
	if channelName, isRef := config.ParseChannelRef(channel); isRef {
		channels := d.Channels()
		if channels == nil {
			return nil, fmt.Errorf("channel @%s not found: channels not configured", channelName)
		}
		ch, found := channels[channelName]
		if !found {
			return nil, fmt.Errorf("channel @%s not found", channelName)
		}
		convID := ch.ConversationID()
		if ch.IsBroadcast() {
			bindings := ch.ResolveAllBindings()
			if len(bindings) == 0 {
				return nil, fmt.Errorf("channel @%s has no specific adapter bindings for broadcast delivery", channelName)
			}
			return &scheduleChannelResult{conversationID: convID, targets: bindings}, nil
		}
		adapter, eid, wildcard, ok := ch.ResolveBinding()
		if !ok || wildcard {
			return nil, fmt.Errorf("channel @%s has only wildcard adapter bindings — schedules require a specific adapter:externalID binding", channelName)
		}
		return &scheduleChannelResult{
			conversationID: convID,
			targets:        []agent.AdapterBinding{{Adapter: adapter, ExternalID: eid}},
		}, nil
	}
	a, eid, ok := parseChannel(channel)
	if !ok {
		return nil, fmt.Errorf("invalid channel format %q", channel)
	}
	return &scheduleChannelResult{targets: []agent.AdapterBinding{{Adapter: a, ExternalID: eid}}}, nil
}

// buildChannelResolver returns a ChannelResolver that looks up channels from
// the dispatcher. For broadcast channels, all specific bindings are returned.
// For single-delivery channels (or unset), only the first specific binding is
// returned. Returns nil for channels that cannot be resolved.
func buildChannelResolver(d *agent.Dispatcher) configmcp.ChannelResolver {
	return func(name string) *configmcp.ChannelResolveResult {
		channels := d.Channels()
		if channels == nil {
			return nil
		}
		ch, found := channels[name]
		if !found {
			return nil
		}
		if ch.IsBroadcast() {
			bindings := ch.ResolveAllBindings()
			if len(bindings) == 0 {
				return nil
			}
			return &configmcp.ChannelResolveResult{
				ConversationID: ch.ConversationID(),
				Bindings:       bindings,
				Broadcast:      true,
			}
		}
		adapter, eid, wildcard, ok := ch.ResolveBinding()
		if !ok || wildcard {
			return nil
		}
		return &configmcp.ChannelResolveResult{
			ConversationID: ch.ConversationID(),
			Bindings:       []agent.AdapterBinding{{Adapter: adapter, ExternalID: eid}},
		}
	}
}

// llmClients holds the initialized LLM provider clients.
type llmClients struct {
	providers         *llm.ProviderSet // shared by every agent router
	deciders          *llm.DeciderSet  // live, keyed by [[llm.deciders]] name
	cost              *llm.CostTracker
	fallbacks         []llm.FallbackRule
	pricing           *pricing.Registry
	streamIdleTimeout time.Duration
}

// stores holds the initialized persistence stores and the approval manager.
type stores struct {
	memory          agent.MemoryStore
	approvalStore   *approval.SQLiteStore
	approvalManager *approval.Manager
	kvStore         *kv.SQLiteStore
	auditStore      *audit.SQLiteStore
	evalStore       *eval.Store
	taskStore       *task.Store
	pinStore        *tool.SQLitePinStore
}

// initStores creates the memory, approval, and KV stores that share a single
// WAL SQLite database. It also expires stale pending approvals from any
// previous run.
func initStores(cfg *config.Config, logger *slog.Logger) (stores, error) {
	memory, err := agent.NewSQLiteMemoryStore(cfg.Memory.DBPath)
	if err != nil {
		return stores{}, fmt.Errorf("initializing memory store: %w", err)
	}

	approvalStore, err := approval.NewSQLiteStore(cfg.Memory.DBPath)
	if err != nil {
		_ = memory.Close()
		return stores{}, fmt.Errorf("initializing approval store: %w", err)
	}

	if n, expErr := approvalStore.ExpirePending(context.Background()); expErr != nil {
		logger.Warn("failed to expire pending approvals", "error", expErr)
	} else if n > 0 {
		logger.Info("expired pending approvals from previous run", "count", n)
	}

	kvStore, err := kv.NewSQLiteStore(cfg.Memory.DBPath,
		kv.WithMaxKeysPerAgent(cfg.KV.MaxKeysPerAgent),
		kv.WithMaxValueBytes(cfg.KV.MaxValueBytes),
	)
	if err != nil {
		_ = approvalStore.Close()
		_ = memory.Close()
		return stores{}, fmt.Errorf("initializing kv store: %w", err)
	}

	// Eval tables live in the main DB: every run reads eval_tasks, and the
	// write rate is far below anything that would justify a separate file.
	// Created unconditionally, like kv — five empty tables is the whole
	// footprint for a user who never runs an eval.
	evalStore, err := eval.NewSQLiteStore(cfg.Memory.DBPath)
	if err != nil {
		_ = kvStore.Close()
		_ = approvalStore.Close()
		_ = memory.Close()
		return stores{}, fmt.Errorf("initializing eval store: %w", err)
	}

	taskStore, err := task.NewSQLiteStore(cfg.Memory.DBPath)
	if err != nil {
		_ = evalStore.Close()
		_ = kvStore.Close()
		_ = approvalStore.Close()
		_ = memory.Close()
		return stores{}, fmt.Errorf("initializing task store: %w", err)
	}

	pinStore, err := tool.NewSQLitePinStore(cfg.Memory.DBPath)
	if err != nil {
		_ = taskStore.Close()
		_ = evalStore.Close()
		_ = kvStore.Close()
		_ = approvalStore.Close()
		_ = memory.Close()
		return stores{}, fmt.Errorf("initializing tool pin store: %w", err)
	}

	// Audit store uses a separate DB file to avoid contention with the main store.
	var auditStore *audit.SQLiteStore
	if cfg.Audit.AuditEnabled() {
		auditDBPath := filepath.Join(filepath.Dir(cfg.Memory.DBPath), "audit.db")
		auditStore, err = audit.NewSQLiteStore(auditDBPath)
		if err != nil {
			_ = pinStore.Close()
			_ = taskStore.Close()
			_ = evalStore.Close()
			_ = kvStore.Close()
			_ = approvalStore.Close()
			_ = memory.Close()
			return stores{}, fmt.Errorf("initializing audit store: %w", err)
		}
	}

	return stores{
		memory:          memory,
		approvalStore:   approvalStore,
		approvalManager: approval.NewManager(approvalStore, logger),
		kvStore:         kvStore,
		auditStore:      auditStore,
		evalStore:       evalStore,
		taskStore:       taskStore,
		pinStore:        pinStore,
	}, nil
}

// auditReader returns st as an audit.Store, or a nil interface when the audit
// store is disabled. A nil *SQLiteStore in the interface would pass a nil check.
func auditReader(st *audit.SQLiteStore) audit.Store {
	if st == nil {
		return nil
	}
	return st
}

// opsScheduleSource boxes the scheduler for opsreport.New, which needs a nil
// interface rather than a nil pointer to leave schedules out.
func opsScheduleSource(s *scheduler.Scheduler) opsreport.ScheduleSource {
	if s == nil {
		return nil
	}
	return s
}

// closeStores closes all persistence stores in reverse order.
func (s stores) Close() {
	if s.auditStore != nil {
		_ = s.auditStore.Close()
	}
	if s.pinStore != nil {
		_ = s.pinStore.Close()
	}
	if s.taskStore != nil {
		_ = s.taskStore.Close()
	}
	if s.evalStore != nil {
		_ = s.evalStore.Close()
	}
	_ = s.kvStore.Close()
	_ = s.approvalStore.Close()
	_ = s.memory.Close()
}

func initLogger(cfg *config.Config) *slog.Logger {
	var logLevel slog.Level
	switch cfg.Log.Level {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}

	var handler slog.Handler
	if cfg.Log.Format == "json" {
		handler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})
	} else {
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})
	}
	return slog.New(handler)
}

func initLLMClients(cfg *config.Config) llmClients {
	providers := llm.NewProviderSet()
	for _, pc := range cfg.LLM.Providers {
		p, err := llmfactory.New(pc, cfg.LLM.OpenRouter, nil)
		if err != nil {
			slog.Warn("provider skipped", "provider", pc.Name, "error", err)
			continue
		}
		providers.Put(p)
	}

	fallbackRules := convertFallbacks(cfg.LLM.Fallbacks)

	// Build pricing registry with bundled defaults + operator overrides.
	reg := pricing.New()
	if cfg.Costs.DefaultRatePerKTokens > 0 {
		reg.SetFallbackRate(cfg.Costs.DefaultRatePerKTokens)
	}
	for prefix, mp := range cfg.Costs.ModelPrices {
		reg.RegisterPrefix(prefix, pricing.ModelPrice{
			InputPerMTok:       mp.InputPerMTok,
			OutputPerMTok:      mp.OutputPerMTok,
			CachedInputPerMTok: mp.CachedInputPerMTok,
		})
	}
	for _, pc := range cfg.LLM.Providers {
		applyProviderPricing(reg, pc)
	}

	cost := buildCostTracker(cfg)
	deciders := llm.NewDeciderSet(providers, cost)
	deciders.Sync(deciderConfigs(cfg))
	return llmClients{
		providers:         providers,
		deciders:          deciders,
		cost:              cost,
		fallbacks:         fallbackRules,
		pricing:           reg,
		streamIdleTimeout: time.Duration(cfg.LLM.StreamIdleTimeoutSecs) * time.Second,
	}
}

// deciderConfigs translates [[llm.deciders]] into decider configs. Load has
// validated each entry, including a decision-capable provider type.
func deciderConfigs(cfg *config.Config) []llm.DeciderConfig {
	out := make([]llm.DeciderConfig, 0, len(cfg.LLM.Deciders))
	for _, dc := range cfg.LLM.Deciders {
		out = append(out, deciderConfig(dc))
	}
	return out
}

func deciderConfig(dc config.DeciderConfig) llm.DeciderConfig {
	timeout, _ := time.ParseDuration(dc.Timeout) // validated by config.Load
	return llm.DeciderConfig{
		Name:           dc.Name,
		Provider:       dc.Provider,
		Model:          dc.Model,
		Timeout:        timeout,
		MaxInputTokens: dc.MaxInputTokens,
	}
}

// applyProviderPricing registers one instance's pricing overrides.
func applyProviderPricing(reg *pricing.Registry, pc config.ProviderInstanceConfig) {
	if pc.DefaultRatePerKTokens != nil && *pc.DefaultRatePerKTokens > 0 {
		reg.SetProviderFallbackRate(pc.Name, *pc.DefaultRatePerKTokens)
	}
	for model, mp := range pc.ModelPrices {
		reg.RegisterProviderModel(pc.Name, model, pricing.ModelPrice{
			InputPerMTok:       mp.InputPerMTok,
			OutputPerMTok:      mp.OutputPerMTok,
			CachedInputPerMTok: mp.CachedInputPerMTok,
		})
	}
}

func buildCostTracker(cfg *config.Config) *llm.CostTracker {
	defaults := llm.SessionLimits{
		Soft: cfg.LLM.CostLimitSoft,
		Hard: cfg.LLM.CostLimitHard,
	}
	overrides := make(map[string]llm.SessionLimits)
	for _, a := range cfg.Agents {
		if a.CostLimitSoft != nil || a.CostLimitHard != nil {
			l := defaults // start from global defaults
			if a.CostLimitSoft != nil {
				l.Soft = *a.CostLimitSoft
			}
			if a.CostLimitHard != nil {
				l.Hard = *a.CostLimitHard
			}
			overrides[a.Name] = l
		}
	}
	ct := llm.NewCostTracker(defaults, overrides)

	for _, p := range cfg.LLM.Providers {
		if p.CostLimitSoft != nil || p.CostLimitHard != nil {
			l := defaults
			if p.CostLimitSoft != nil {
				l.Soft = *p.CostLimitSoft
			}
			if p.CostLimitHard != nil {
				l.Hard = *p.CostLimitHard
			}
			ct.SetProviderLimits(p.Name, l)
		}
	}

	return ct
}

func initVoiceOpts(cfg *config.Config, logger *slog.Logger) *telegram.VoiceOpts {
	if cfg.Voice.STTProvider == "" && cfg.Voice.TTSProvider == "" {
		return nil
	}
	voiceOpts := &telegram.VoiceOpts{
		TTSVoice:       cfg.Voice.TTSVoice,
		AutoVoiceReply: cfg.Voice.AutoVoiceReply,
	}
	if cfg.Voice.STTProvider == "openai" {
		voiceOpts.STT = openaivoice.New(cfg.Voice.OpenAI.APIKey)
	}
	if cfg.Voice.TTSProvider == "openai" {
		voiceOpts.TTS = openaivoice.New(cfg.Voice.OpenAI.APIKey)
	}
	logger.Info("voice support enabled",
		"stt_provider", cfg.Voice.STTProvider,
		"tts_provider", cfg.Voice.TTSProvider,
		"auto_voice_reply", cfg.Voice.AutoVoiceReply,
	)
	return voiceOpts
}

func initAdapters(cfg *config.Config, logger *slog.Logger, voiceOpts *telegram.VoiceOpts) ([]adapter.Adapter, *telegram.Adapter, error) {
	var adapters []adapter.Adapter

	var tgAdapter *telegram.Adapter
	if cfg.Telegram.Token != "" {
		var err error
		tgAdapter, err = telegram.New(cfg.Telegram.Token, cfg.Telegram.AllowedUsers, logger, voiceOpts)
		if err != nil {
			return nil, nil, fmt.Errorf("initializing telegram: %w", err)
		}
		adapters = append(adapters, tgAdapter)
	}

	if cfg.Discord.Token != "" {
		discordAdapter, err := discord.New(cfg.Discord.Token, cfg.Discord.AllowedUsers, logger)
		if err != nil {
			return nil, nil, fmt.Errorf("initializing discord: %w", err)
		}
		adapters = append(adapters, discordAdapter)
	}

	return adapters, tgAdapter, nil
}

// cleanupFunc is a function to be called on shutdown.
type cleanupFunc func()

// initOAuthAndRegisterTools initialises OAuth support and registers the
// tools that were deferred during initSharedTools (those with auth=oauth).
func initOAuthAndRegisterTools(ctx context.Context, cfg *config.Config, mgr *tool.Manager, logger *slog.Logger) (*oauthState, *api.OAuthDeps, error) {
	oauthSt, oauthDeps, err := initOAuthSupport(ctx, cfg, mgr, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("initializing OAuth support: %w", err)
	}
	if err := registerDeferredOAuthTools(ctx, cfg, mgr, logger); err != nil {
		oauthSt.Close()
		return nil, nil, err
	}
	return oauthSt, oauthDeps, nil
}

// registerWithInitRetry wraps mgr.RegisterServer with exponential-backoff
// retry for remote (sse/http) transports. Stdio transports register once —
// their lifecycle is owned by the subprocess we spawn, so retry makes no sense.
//
// registerWithInitRetry tries to connect to an MCP server. For remote
// transports (SSE/HTTP), the first attempt is synchronous (fast fail on
// connection-refused). If it fails and retries are configured, the tool is
// registered as "connecting" and remaining retries happen in a background
// goroutine so that startup is not blocked.
//
// Returns (true, nil) when background retries were launched, (false, nil)
// on immediate success, or (false, err) for a non-retryable failure.
func registerWithInitRetry(ctx context.Context, mgr *tool.Manager, mcpCfg config.MCPConfig, name string, tc config.ToolConfig, logger *slog.Logger) (backgroundRetry bool, err error) {
	isRemote := tc.Transport == "sse" || tc.Transport == "sse-legacy" || tc.Transport == "http"

	// First attempt — always synchronous.
	if err := mgr.RegisterServer(ctx, name, tc); err == nil {
		return false, nil
	} else if !isRemote || mcpCfg.InitRetryAttempts <= 1 {
		// Local (stdio) servers or no retries configured — fail immediately.
		return false, err
	} else {
		// Remote server failed; register placeholder and retry in background.
		mgr.RegisterPending(name, tc, err.Error())

		attempts := mcpCfg.InitRetryAttempts
		baseBackoff := 2 * time.Second
		if d, parseErr := time.ParseDuration(mcpCfg.InitRetryBackoff); parseErr == nil && d > 0 {
			baseBackoff = d
		}
		const maxBackoff = 30 * time.Second

		logger.Warn("tool server initial connection failed, retrying in background",
			"name", name, "remaining_attempts", attempts-1, "error", err)

		go func() {
			for attempt := 2; attempt <= attempts; attempt++ {
				shift := attempt - 1
				if shift >= 63 {
					shift = 63
				}
				delay := baseBackoff << shift
				if delay > maxBackoff || delay <= 0 {
					delay = maxBackoff
				}

				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}

				if err := mgr.RegisterServer(ctx, name, tc); err == nil {
					logger.Info("tool server connected (background retry)",
						"name", name, "attempt", attempt, "transport", tc.Transport)
					return
				} else {
					logger.Warn("tool server background retry failed",
						"name", name, "attempt", attempt, "max_attempts", attempts, "error", err)
				}
			}
			mgr.MarkDisabled(name)
			logger.Error("tool server disabled after background retries exhausted — fix the configuration and restart",
				"name", name, "attempts", attempts)
		}()

		return true, nil
	}
}

// registerNonOAuthTools registers tools that don't require OAuth at startup.
// OAuth tools are deferred until after initOAuthSupport wires the handler factory.
func registerNonOAuthTools(ctx context.Context, cfg *config.Config, mgr *tool.Manager, mcpCfg config.MCPConfig, logger *slog.Logger) error {
	for name, tc := range cfg.Tools {
		if tc.Auth == "oauth" {
			logger.Info("tool server deferred (needs OAuth)", "name", name)
			continue
		}
		if warning, hasWarning := cfg.ToolWarnings[name]; hasWarning {
			logger.Warn("tool server has invalid configuration — registered as disabled",
				"name", name, "error", warning)
			mgr.RegisterDisabled(name, tc, warning, true)
			continue
		}
		if !tc.IsEnabled() {
			logger.Info("tool server disabled by config", "name", name)
			mgr.RegisterDisabled(name, tc, "disabled by user", false)
			continue
		}
		bg, err := registerWithInitRetry(ctx, mgr, mcpCfg, name, tc, logger)
		if err != nil {
			logger.Error("tool server disabled due to initialization error — fix the configuration and restart",
				"name", name, "error", err)
			continue
		}
		if !bg {
			logger.Info("tool server registered", "name", name, "transport", tc.Transport, "command", tc.Command)
		}
	}
	return nil
}

// registerDeferredOAuthTools registers tools with auth="oauth" that were
// skipped by initSharedTools. These must run after initOAuthSupport wires
// the OAuth handler factory into the tool manager.
func registerDeferredOAuthTools(ctx context.Context, cfg *config.Config, mgr *tool.Manager, logger *slog.Logger) error {
	for name, tc := range cfg.Tools {
		if tc.Auth != "oauth" {
			continue
		}
		if warning, hasWarning := cfg.ToolWarnings[name]; hasWarning {
			logger.Warn("OAuth tool server has invalid configuration — registered as disabled",
				"name", name, "error", warning)
			mgr.RegisterDisabled(name, tc, warning, true)
			continue
		}
		if !tc.IsEnabled() {
			logger.Info("OAuth tool server disabled by config", "name", name)
			mgr.RegisterDisabled(name, tc, "disabled by user", false)
			continue
		}
		bg, err := registerWithInitRetry(ctx, mgr, cfg.MCP, name, tc, logger)
		if err != nil {
			logger.Error("OAuth tool server disabled due to initialization error — fix the configuration and restart",
				"name", name, "error", err)
			continue
		}
		if !bg {
			logger.Info("tool server registered", "name", name, "transport", tc.Transport, "auth", tc.Auth)
		}
	}
	return nil
}

// newSharedToolManager builds the manager that owns external MCP servers.
// Pins and the auditor go on before any server registers, so drift found at
// startup is caught and audited.
func newSharedToolManager(cfg *config.Config, pins tool.PinStore, auditor audit.Emitter, logger *slog.Logger) *tool.Manager {
	m := tool.NewManager(logger, cfg.MCP)
	m.SetPinStore(pins)
	m.Auditor = auditor
	return m
}

func initSharedTools(ctx context.Context, cfg *config.Config, pins tool.PinStore, auditor audit.Emitter, logger *slog.Logger) (*tool.Manager, string, []cleanupFunc, error) {
	var sharedToolMgr *tool.Manager
	var cleanups []cleanupFunc

	// Helper to ensure sharedToolMgr is initialised exactly once.
	ensureToolMgr := func() {
		if sharedToolMgr == nil {
			sharedToolMgr = newSharedToolManager(cfg, pins, auditor, logger)
			cleanups = append(cleanups, func() { _ = sharedToolMgr.Close() })
		}
	}

	if len(cfg.Tools) > 0 {
		ensureToolMgr()
		if err := registerNonOAuthTools(ctx, cfg, sharedToolMgr, cfg.MCP, logger); err != nil {
			return nil, "", cleanups, err
		}
	}

	// Shared sandbox runtime — created on first need (plugins or browser).
	var sandboxRT sandbox.Runtime
	ensureSandboxRT := func() error {
		if sandboxRT != nil {
			return nil
		}
		rt, rtErr := createSandboxRuntime(cfg, logger)
		if rtErr != nil {
			return rtErr
		}
		sandboxRT = rt
		cleanups = append(cleanups, func() {
			if err := rt.Close(); err != nil {
				logger.Error("closing sandbox runtime", "error", err)
			}
		})
		return nil
	}

	if len(cfg.Plugins) > 0 {
		ensureToolMgr()
		if hasSandboxedPlugins(cfg.Plugins) {
			if err := ensureSandboxRT(); err != nil {
				return nil, "", cleanups, err
			}
		}
		if err := loadPlugins(ctx, cfg, sandboxRT, sharedToolMgr, logger); err != nil {
			return nil, "", cleanups, err
		}
	}

	// Browser automation — resolve profile dir and register as Docker-based MCP server.
	var browserProfileDir string
	if cfg.Browser.Enabled {
		ensureToolMgr()
		if err := ensureSandboxRT(); err != nil {
			return nil, "", cleanups, fmt.Errorf("browser sandbox runtime: %w", err)
		}
		var err error
		browserProfileDir, err = setupBrowser(ctx, cfg, sandboxRT, sharedToolMgr, logger)
		if err != nil {
			return nil, "", cleanups, err
		}
	}

	return sharedToolMgr, browserProfileDir, cleanups, nil
}

// loadPlugins initializes and starts configured plugins, registering their MCP tools.
func loadPlugins(ctx context.Context, cfg *config.Config, sandboxRT sandbox.Runtime, toolMgr *tool.Manager, logger *slog.Logger) error {
	existingToolNames := make(map[string]bool, len(cfg.Tools))
	for name := range cfg.Tools {
		existingToolNames[name] = true
	}

	var verifyOpts *plugin.VerifyOpts
	if len(cfg.Security.TrustedKeys) > 0 {
		trustedKeys, keyErr := security.LoadTrustedKeys(cfg.Security.TrustedKeys)
		if keyErr != nil {
			return fmt.Errorf("loading trusted plugin keys: %w", keyErr)
		}
		verifyOpts = &plugin.VerifyOpts{
			TrustedKeys:   trustedKeys,
			AllowUnsigned: cfg.Security.AllowUnsigned != nil && *cfg.Security.AllowUnsigned,
		}
	}

	pluginMgr := plugin.NewManager(logger, verifyOpts, sandboxRT)
	if err := pluginMgr.Load(cfg.Plugins, existingToolNames); err != nil {
		return fmt.Errorf("loading plugins: %w", err)
	}
	if err := pluginMgr.Start(ctx, toolMgr); err != nil {
		logger.Warn("one or more plugins failed to start", "error", err)
	}
	logger.Info("plugins loaded", "count", pluginMgr.Count())
	return nil
}

// resolveBrowserProfileDir resolves the browser profile base directory to an
// absolute path, creating it if necessary.
func resolveBrowserProfileDir(cfg *config.Config) (string, error) {
	profileDir := cfg.Browser.ProfileDir
	if !filepath.IsAbs(profileDir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolving browser profile dir: %w", err)
		}
		profileDir = filepath.Join(home, ".denkeeper", profileDir)
	}
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		return "", fmt.Errorf("creating browser profile dir %q: %w", profileDir, err)
	}
	return profileDir, nil
}

// setupBrowser resolves the profile directory and registers the browser MCP server.
// Returns the resolved profile directory path.
func setupBrowser(ctx context.Context, cfg *config.Config, rt sandbox.Runtime, toolMgr *tool.Manager, logger *slog.Logger) (string, error) {
	profileDir, err := resolveBrowserProfileDir(cfg)
	if err != nil {
		return "", err
	}
	if err := registerBrowser(ctx, cfg, profileDir, rt, toolMgr, logger); err != nil {
		return "", err
	}
	return profileDir, nil
}

// registerBrowser spawns the browser automation container and registers its MCP tools.
func registerBrowser(ctx context.Context, cfg *config.Config, profileDir string, rt sandbox.Runtime, toolMgr *tool.Manager, logger *slog.Logger) error {
	env := map[string]string{}
	if len(cfg.Browser.URLAllowlist.Domains) > 0 {
		env["BROWSER_URL_ALLOWLIST"] = strings.Join(cfg.Browser.URLAllowlist.Domains, ",")
	}

	proc, err := rt.Spawn(ctx, "denkeeper-browser", sandbox.SpawnOpts{
		Image:       cfg.Browser.Image,
		Args:        []string{"--headless", "--browser", "chromium", "--no-sandbox"},
		Network:     sandbox.NetworkEgress,
		MemoryLimit: cfg.Browser.MemoryLimit,
		CPULimit:    cfg.Browser.CPULimit,
		Env:         env,
		Tmpfs:       []string{"/tmp:size=64m"},
		ShmSize:     "64m",
		Volumes:     []string{profileDir + ":/data/profile"},
	})
	if err != nil {
		return fmt.Errorf("starting browser plugin: %w", err)
	}
	if err := toolMgr.RegisterServer(ctx, "browser", config.ToolConfig{Command: proc.Command, Args: proc.Args, Env: proc.Env}); err != nil {
		return fmt.Errorf("registering browser tools: %w", err)
	}
	logger.Info("browser automation registered",
		"image", cfg.Browser.Image,
		"profile_dir", profileDir,
	)
	return nil
}

// hasSandboxedPlugins returns true if any plugin in the map uses the docker type
// (which is handled by the sandbox runtime — Docker or Kubernetes).
func hasSandboxedPlugins(plugins map[string]config.PluginConfig) bool {
	for _, pc := range plugins {
		if pc.Type == "docker" {
			return true
		}
	}
	return false
}

// createSandboxRuntime creates the appropriate sandbox.Runtime based on config.
func createSandboxRuntime(cfg *config.Config, logger *slog.Logger) (sandbox.Runtime, error) {
	switch cfg.Sandbox.Runtime {
	case "kubernetes":
		return sandbox.NewKubernetesRuntime(sandbox.KubernetesConfig{
			Namespace:    cfg.Sandbox.Kubernetes.Namespace,
			Kubeconfig:   cfg.Sandbox.Kubernetes.Kubeconfig,
			RuntimeClass: cfg.Sandbox.Kubernetes.RuntimeClass,
		}, logger)
	default: // "docker"
		return sandbox.NewDockerRuntime()
	}
}

// agentBuildCtx holds all the shared state needed to build per-agent engines.
type agentBuildCtx struct {
	// cfg is the snapshot this build runs against. Engines built at startup
	// use the boot config; engines built later (the create-agent endpoint) get
	// a fresh snapshot from cfgHolder.
	cfg             *config.Config
	cfgHolder       *config.Holder
	configPath      string
	llm             llmClients
	memory          agent.MemoryStore
	sharedToolMgr   *tool.Manager
	lifecycleMgr    *tool.LifecycleManager
	approvalManager *approval.Manager
	kvStore         kv.Store
	browserProfiles *browser.ProfileService
	globalSkills    []skill.Skill
	sched           *scheduler.Scheduler
	adapters        []adapter.Adapter
	dispatcher      *agent.Dispatcher
	auditor         audit.Emitter
	auditStore      audit.Store // nil when [audit] is disabled
	evalStore       *eval.Store
	tasks           *task.Service
	scriptSem       chan struct{}
	logger          *slog.Logger
}

// connectConfigMCP creates the per-agent Config MCP server, connects it, and
// registers its tools into the agent's tool manager.
func connectConfigMCP(ctx context.Context, agentName, skillsDir string, e *agent.Engine, router *llm.Router, toolMgr *tool.Manager, abc agentBuildCtx) error {
	costTracker := abc.llm.cost
	cmcpSrv := configmcp.New(configmcp.Deps{
		AgentName:      agentName,
		AgentSkillsDir: skillsDir,
		MaxSkillBytes:  abc.cfg.Skills.MaxBytes,
		GetSkills:      e.Skills,
		AppendSkill:    e.AppendSkill,
		GetSkill:       e.GetSkill,
		UpdateSkill:    e.UpdateSkill,
		RemoveSkill:    e.RemoveSkill,
		SkillWriter:    buildSkillWriter(e, abc),
		Sched:          abc.sched,
		HandleMessage:  e.HandleMessage,
		ResolveAgentHandler: func(name string) func(context.Context, adapter.IncomingMessage) error {
			eng := abc.dispatcher.Agent(name)
			if eng == nil {
				return nil
			}
			return eng.HandleMessage
		},
		AgentTier: func(name string) string {
			if eng := abc.dispatcher.Agent(name); eng != nil {
				return eng.PermissionTier()
			}
			return ""
		},
		AgentLocation: func(name string) *time.Location {
			if eng := abc.dispatcher.Agent(name); eng != nil {
				return eng.Location()
			}
			return nil
		},
		PermissionTier: e.PermissionTier,
		LifecycleMgr:   abc.lifecycleMgr,
		KVStore:        abc.kvStore,
		Tasks:          abc.tasks,

		KVListMaxBytes:       abc.cfg.KV.ListMaxBytes,
		KVListValueHeadBytes: abc.cfg.KV.ListValueHeadBytes,
		KVDefaultTTL:         abc.cfg.KV.DefaultTTLs(),
		CostSummary: func() configmcp.CostSummaryData {
			return configmcp.CostSummaryData{
				GlobalCost:    costTracker.GlobalCost(),
				MaxPerSession: costTracker.MaxBudgetPerSession(),
				SessionCosts:  costTracker.AllSessionCosts(),
			}
		},
		TelemetrySummary: buildTelemetrySummary(abc.memory),
		SetFallbacks: func(rules []configmcp.FallbackRuleInput) {
			converted := make([]llm.FallbackRule, len(rules))
			for i, r := range rules {
				converted[i] = llm.FallbackRule{
					Trigger:    r.Trigger,
					Action:     r.Action,
					Provider:   r.Provider,
					Model:      r.Model,
					Scope:      r.Scope,
					MaxRetries: r.MaxRetries,
					Backoff:    r.Backoff,
				}
			}
			router.SetFallbacks(converted)
		},
		BrowserProfiles:   abc.browserProfiles,
		GetPersonaSection: e.PersonaSection,
		SavePersonaSection: func(section, content string) error {
			return e.SavePersonaSection(agent.PersonaActorSelf, section, content)
		},
		AppendMemoryEntry: func(entry string) error { return e.AppendMemoryEntry(agent.PersonaActorSelf, entry) },
		RemoveMemoryEntry: func(heading string) error { return e.RemoveMemoryEntry(agent.PersonaActorSelf, heading) },
		ConfigPath:        abc.configPath,
		ChannelResolver:   buildChannelResolver(abc.dispatcher),
		GetChannels: func() map[string]*agent.Channel {
			return abc.dispatcher.Channels()
		},
		SetActiveChannel:         abc.dispatcher.SetActiveChannelByKey,
		ActiveChannelsForChannel: abc.dispatcher.ActiveChannelsForChannel,
		Auditor:                  abc.auditor,
		AuditStore:               abc.auditStore,
		OpsReport:                opsreport.New(abc.memory, abc.kvStore, opsScheduleSource(abc.sched), abc.auditStore),
		IsSkillPinned:            buildIsSkillPinned(agentName, abc.memory),
		BumpSkillView:            buildSkillBump(abc.memory, abc.logger, "view"),
		AlwaysOnSkills:           e.AlwaysOnSkills,
		MissingSkillTools:        e.MissingSkillTools,
		BumpSkillPatch:           buildSkillBump(abc.memory, abc.logger, "patch"),
		SetSkillOrigin:           buildSkillOriginSetter(abc.memory, abc.logger),
		SearchMessages:           buildSearchMessages(agentName, abc.memory),
		NudgeReset: func(kind string) {
			_, _, convID := e.AdapterContext()
			if convID != "" {
				e.NudgeResetExternal(convID, kind)
			}
		},
		Logger: abc.logger,
	})
	session, err := cmcpSrv.Connect(ctx)
	if err != nil {
		return fmt.Errorf("starting config MCP for agent %q: %w", agentName, err)
	}
	if err := toolMgr.RegisterSession(ctx, "config-"+agentName, session); err != nil {
		return fmt.Errorf("registering config MCP for agent %q: %w", agentName, err)
	}
	// Self-management must never be filtered away by a skill's requires.tools:
	// the agent reads and patches its own skills through these tools, so hiding
	// them is how a bad declaration becomes unfixable from the inside.
	toolMgr.MarkAlwaysAdvertised("config-" + agentName)
	abc.logger.Info("config MCP registered", "agent", agentName, "tools", len(toolMgr.ToolDefs()))
	return nil
}

// buildSkillWriter returns the tracked writer behind the agent's own skill
// tools, so a skill the agent edits about itself is journaled and can be
// reverted. The actor is "self" — this is the agent editing its own skills, as
// opposed to an operator working through REST or external MCP.
//
// A memory store that does not carry the revision methods yields an untracked
// passthrough: skill edits keep working, they just have no undo history.
//
// The writer lives as long as the config MCP server, so it follows e.Name()
// across an agent rename.
func buildSkillWriter(e *agent.Engine, abc agentBuildCtx) configmcp.SkillWriter {
	store, _ := abc.memory.(skilleffect.Store)
	return skilleffect.NewFollowing(store, e.Name, abc.logger).
		Bind(e, agent.SkillActorSelf, abc.cfg.Skills.MaxBytes)
}

func buildTelemetrySummary(memory agent.MemoryStore) func(ctx context.Context, since *time.Time) (*agent.TelemetrySummary, error) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return nil
	}
	return func(ctx context.Context, since *time.Time) (*agent.TelemetrySummary, error) {
		return ts.GetTelemetrySummary(ctx, since, nil)
	}
}

func buildIsSkillPinned(agentName string, memory agent.MemoryStore) func(name string) (bool, error) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return nil
	}
	return func(name string) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		stats, err := ts.GetSkillUsage(ctx, agentName, name)
		if err != nil {
			return false, err
		}
		if stats == nil {
			return false, nil
		}
		return stats.Pinned, nil
	}
}

func buildSkillBump(memory agent.MemoryStore, logger *slog.Logger, kind string) func(agentName, skillName string) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return nil
	}
	return func(agentName, skillName string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		switch kind {
		case "view":
			err = ts.BumpSkillView(ctx, agentName, skillName)
		case "patch":
			err = ts.BumpSkillPatch(ctx, agentName, skillName)
		}
		if err != nil {
			logger.Debug("skill telemetry bump failed", "kind", kind, "skill", skillName, "error", err)
		}
	}
}

func seedSkillProvenance(ctx context.Context, agentName string, skills []skill.Skill, memory agent.MemoryStore, logger *slog.Logger) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return
	}
	for _, sk := range skills {
		existing, err := ts.GetSkillUsage(ctx, agentName, sk.Name)
		if err != nil {
			logger.Debug("checking skill provenance failed", "skill", sk.Name, "error", err)
			continue
		}
		if existing == nil {
			if err := ts.SetSkillOrigin(ctx, agentName, sk.Name, "operator"); err != nil {
				logger.Debug("seeding skill provenance failed", "skill", sk.Name, "error", err)
			}
		}
	}
}

func buildSkillOriginSetter(memory agent.MemoryStore, logger *slog.Logger) func(agentName, skillName, origin string) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return nil
	}
	return func(agentName, skillName, origin string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := ts.SetSkillOrigin(ctx, agentName, skillName, origin); err != nil {
			logger.Debug("setting skill origin failed", "skill", skillName, "origin", origin, "error", err)
		}
	}
}

func buildSearchMessages(agentName string, memory agent.MemoryStore) func(ctx context.Context, query string, limit int, agentFilter string) ([]agent.MessageSearchHit, error) {
	ts, ok := memory.(agent.TelemetryStore)
	if !ok {
		return nil
	}
	return ts.SearchMessages
}

// connectWebMCP creates the per-agent Web MCP server (search + fetch tools),
// connects it, and registers its tools into the agent's tool manager.
func connectWebMCP(ctx context.Context, agentName string, cfg *config.Config, permTier func() string, toolMgr *tool.Manager, logger *slog.Logger) error {
	if cfg.Web.Enabled != nil && !*cfg.Web.Enabled {
		return nil
	}

	var searchProvider websearch.Provider
	sp, err := websearch.NewProvider(cfg.Web.Search)
	if err != nil {
		logger.Warn("web search provider not available", "error", err)
	} else {
		searchProvider = sp
	}

	fetcher := buildWebFetcher(cfg.Web.Fetch, logger)

	srv := webmcp.New(webmcp.Deps{
		SearchProvider:   searchProvider,
		Fetcher:          fetcher,
		PermissionTier:   permTier,
		MaxResponseChars: cfg.Web.Fetch.MaxResponseChars,
		Logger:           logger,
	})
	session, err := srv.Connect(ctx)
	if err != nil {
		return fmt.Errorf("starting web MCP for agent %q: %w", agentName, err)
	}
	if err := toolMgr.RegisterSession(ctx, "web-"+agentName, session); err != nil {
		return fmt.Errorf("registering web MCP for agent %q: %w", agentName, err)
	}
	logger.Info("web MCP registered", "agent", agentName, "tools", len(toolMgr.ToolDefs()))
	return nil
}

// connectScriptMCP creates the per-agent Script MCP server (run_javascript) and
// registers it with the agent's tool manager. The tool runs short JS snippets in
// a sandboxed goja runtime to move deterministic formatting off the token path.
func connectScriptMCP(ctx context.Context, agentName string, cfg *config.Config, permTier func() string, sem chan struct{}, toolMgr *tool.Manager, logger *slog.Logger) error {
	if !cfg.Script.ScriptEnabled() {
		return nil
	}
	timeout, err := time.ParseDuration(cfg.Script.Timeout)
	if err != nil {
		timeout = 2 * time.Second
	}
	srv := scriptmcp.New(scriptmcp.Deps{
		Enabled:        cfg.Script.ScriptEnabled(),
		Timeout:        timeout,
		MaxOutputChars: cfg.Script.MaxOutputChars,
		MaxInputBytes:  cfg.Script.MaxInputBytes,
		Sem:            sem,
		AgentSem:       scriptmcp.NewSemaphore(cfg.Script.MaxConcurrentPerAgent),
		PermissionTier: permTier,
		Logger:         logger,
	})
	session, err := srv.Connect(ctx)
	if err != nil {
		return fmt.Errorf("starting script MCP for agent %q: %w", agentName, err)
	}
	if err := toolMgr.RegisterSession(ctx, "script-"+agentName, session); err != nil {
		return fmt.Errorf("registering script MCP for agent %q: %w", agentName, err)
	}
	logger.Info("script MCP registered", "agent", agentName)
	return nil
}

// connectInProcessTools registers the per-agent in-process tool servers that
// need no engine wiring beyond the permission tier: web, script and decide.
func connectInProcessTools(ctx context.Context, agentName string, permTier func() string, toolMgr *tool.Manager, abc agentBuildCtx) error {
	if err := connectWebMCP(ctx, agentName, abc.cfg, permTier, toolMgr, abc.logger); err != nil {
		return err
	}
	if err := connectScriptMCP(ctx, agentName, abc.cfg, permTier, abc.scriptSem, toolMgr, abc.logger); err != nil {
		return err
	}
	return connectDecideMCP(ctx, agentName, abc.cfg, abc.llm.deciders, toolMgr, abc.logger)
}

// connectDecideMCP creates the per-agent Decide MCP server (decide) and
// registers it with the agent's tool manager. The tool looks the decider up in
// the live set on every call, so editing that decider needs no restart;
// turning [decide] on or off, or pointing it at another name, does.
func connectDecideMCP(ctx context.Context, agentName string, cfg *config.Config, deciders *llm.DeciderSet, toolMgr *tool.Manager, logger *slog.Logger) error {
	if !cfg.Decide.DecideEnabled() {
		return nil
	}
	name := cfg.Decide.Decider
	srv := decidemcp.New(decidemcp.Deps{
		Resolve:     func() *llm.Decider { return deciders.Get(name) },
		DeciderName: name,
		AgentName:   agentName,
		Logger:      logger,
	})
	session, err := srv.Connect(ctx)
	if err != nil {
		return fmt.Errorf("starting decide MCP for agent %q: %w", agentName, err)
	}
	if err := toolMgr.RegisterSession(ctx, "decide-"+agentName, session); err != nil {
		return fmt.Errorf("registering decide MCP for agent %q: %w", agentName, err)
	}
	logger.Info("decide MCP registered", "agent", agentName, "decider", name)
	return nil
}

// warnWebFetchOptIns logs once at startup when [web.fetch] opens private or
// loopback addresses. The setting is global, so it is not logged per agent.
func warnWebFetchOptIns(w config.WebConfig, logger *slog.Logger) {
	o := webFetchOptIns(w)
	if !o.private && !o.loopback && len(o.privateHosts) == 0 {
		return
	}
	logger.Warn("web_fetch network policy opened for every agent",
		"allow_private", o.private, "allow_loopback", o.loopback, "allowed_private_hosts", o.privateHosts)
}

// warnWebFetchOptInsOnReload warns, in either direction, when a reload
// changes the effective opt-ins. Agents built after a reload (reloadNewAgents,
// the API agent factory) read the reloaded [web.fetch]; running agents keep
// theirs, so closing by reload leaves them open until restart.
func warnWebFetchOptInsOnReload(prev *config.Config, next config.WebConfig, logger *slog.Logger) {
	var was webFetchOpenings
	if prev != nil {
		was = webFetchOptIns(prev.Web)
	}
	now := webFetchOptIns(next)
	if was.private == now.private && was.loopback == now.loopback && sameEntries(was.privateHosts, now.privateHosts) {
		return
	}
	logger.Warn("[web.fetch] network policy changed by reload; agents created from now on use it, running agents keep the old policy until restart",
		"allow_private", now.private, "allow_loopback", now.loopback, "allowed_private_hosts", now.privateHosts,
		"was_allow_private", was.private, "was_allow_loopback", was.loopback, "was_allowed_private_hosts", was.privateHosts)
}

// sameEntries compares two lists as sets, so a reorder doesn't warn.
func sameEntries(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

type webFetchOpenings struct {
	private, loopback bool
	privateHosts      []string
}

// webFetchOptIns returns the effective opt-ins: none when web tools are off.
func webFetchOptIns(w config.WebConfig) webFetchOpenings {
	if !w.WebEnabled() {
		return webFetchOpenings{}
	}
	return webFetchOpenings{w.Fetch.AllowPrivate, w.Fetch.AllowLoopback, w.Fetch.AllowedPrivateHosts}
}

// buildWebFetcher constructs a Fetcher (with optional Jina fallback chain) from config.
func buildWebFetcher(fc config.WebFetchConfig, logger *slog.Logger) webfetch.Fetcher {
	timeout, err := time.ParseDuration(fc.Timeout)
	if err != nil {
		timeout = 30 * time.Second
	}

	primary := webfetch.NewDefaultFetcher(webfetch.Options{
		Timeout:             timeout,
		MaxSizeBytes:        fc.MaxSizeBytes,
		UserAgent:           fc.UserAgent,
		RespectRobotsTxt:    fc.RespectRobotsTxt,
		RespectAgentsTxt:    fc.RespectAgentsTxt,
		Logger:              logger,
		AllowPrivate:        fc.AllowPrivate,
		AllowLoopback:       fc.AllowLoopback,
		AllowedPrivateHosts: fc.AllowedPrivateHosts,
		AllowedDomains:      fc.AllowedDomains,
		BlockedDomains:      fc.BlockedDomains,
	})

	if !fc.Jina.Enabled {
		return primary
	}

	jina := webfetch.NewJinaFetcher(timeout, logger)
	return webfetch.NewChainFetcher(primary, jina, logger)
}

// agentSkillResult holds the resolved skills and directories for an agent.
type agentSkillResult struct {
	skills          []skill.Skill
	agentSkillsDir  string
	globalSkillsDir string
}

// loadAgentSkills merges global and agent-specific skills.
func loadAgentSkills(ac config.AgentInstanceConfig, abc agentBuildCtx) agentSkillResult {
	agentSkillsDir := filepath.Join(ac.PersonaDir, "skills")
	agentSkills, sErr := skill.LoadDir(agentSkillsDir, abc.logger)
	if sErr != nil {
		abc.logger.Debug("no agent-specific skills", "agent", ac.Name, "dir", agentSkillsDir)
	}

	effectiveGlobal := abc.globalSkills
	effectiveGlobalSkillsDir := abc.cfg.Agent.SkillsDir
	if ac.SkillsDir != "" && ac.SkillsDir != abc.cfg.Agent.SkillsDir {
		overrideSkills, oErr := skill.LoadDir(ac.SkillsDir, abc.logger)
		if oErr != nil {
			abc.logger.Warn("agent skills_dir loading error", "agent", ac.Name, "dir", ac.SkillsDir, "error", oErr)
		} else {
			effectiveGlobal = overrideSkills
			effectiveGlobalSkillsDir = ac.SkillsDir
		}
	}

	merged := skill.MergeSkills(effectiveGlobal, agentSkills)
	if len(merged) > 0 {
		abc.logger.Info("skills loaded for agent", "agent", ac.Name, "count", len(merged))
	}

	return agentSkillResult{
		skills:          merged,
		agentSkillsDir:  agentSkillsDir,
		globalSkillsDir: effectiveGlobalSkillsDir,
	}
}

// convertFallbacks converts config fallback rules to LLM router fallback rules.
func convertFallbacks(cfgs []config.FallbackConfig) []llm.FallbackRule {
	if len(cfgs) == 0 {
		return nil
	}
	rules := make([]llm.FallbackRule, len(cfgs))
	for i, f := range cfgs {
		rules[i] = llm.FallbackRule{
			Trigger:    f.Trigger,
			Action:     f.Action,
			Provider:   f.Provider,
			Model:      f.Model,
			Scope:      f.Scope,
			MaxRetries: f.MaxRetries,
			Backoff:    f.Backoff,
		}
	}
	return rules
}

// buildAgentRouter creates a per-agent LLM router with provider registrations.
func buildAgentRouter(provider, model string, maxOutputTokens int, abc agentBuildCtx) *llm.Router {
	router := llm.NewRouterWithProviders(provider, model, abc.llm.cost, abc.llm.providers)
	router.SetMaxOutputTokens(maxOutputTokens)
	if len(abc.llm.fallbacks) > 0 {
		router.SetFallbacks(abc.llm.fallbacks)
	}
	if abc.llm.pricing != nil {
		router.SetPricing(abc.llm.pricing)
	}
	if abc.llm.streamIdleTimeout > 0 {
		router.SetStreamIdleTimeout(abc.llm.streamIdleTimeout)
	}
	return router
}

// buildChannels converts config.ChannelConfig entries into agent.Channel pointers.
// Channels are always present in cfg.Channels after applyDefaults runs —
// either explicitly defined by the user or synthesized from agent adapter bindings.
func buildChannels(cfg *config.Config) []*agent.Channel {
	channels := make([]*agent.Channel, 0, len(cfg.Channels))
	for _, cc := range cfg.Channels {
		channels = append(channels, &agent.Channel{
			Name:        cc.Name,
			AgentName:   cc.Agent,
			Adapters:    cc.Adapters,
			Delivery:    cc.Delivery,
			Implicit:    cc.Implicit,
			SessionMode: cc.SessionMode,
		})
	}
	return channels
}

// buildDispatcherWithChannels creates a Dispatcher wired with channel-based routing.
// It synthesizes channels from config, sets up the active channel store, loads
// persisted /session selections, and returns the ready-to-use dispatcher.
func buildDispatcherWithChannels(
	ctx context.Context,
	cfg *config.Config,
	engines map[string]*agent.Engine,
	bindings []agent.Binding,
	adapters []adapter.Adapter,
	memory agent.MemoryStore,
	logger *slog.Logger,
) *agent.Dispatcher {
	channels := buildChannels(cfg)
	var opts []agent.DispatcherOption
	if len(channels) > 0 {
		var activeStore agent.ActiveChannelStore
		if acs, ok := memory.(agent.ActiveChannelStore); ok {
			activeStore = acs
		}
		opts = append(opts, agent.WithChannels(channels, activeStore))
	}
	d := agent.NewDispatcher(engines, bindings, adapters, logger, opts...)
	if err := d.LoadActiveChannels(ctx); err != nil {
		logger.Warn("failed to load active channel selections", "error", err)
	}
	return d
}

// buildAllAgents creates an Engine for each configured agent and collects their bindings.
// wireSupervisors links supervisor engines to supervised agents (second pass
// after all engines are built).
func wireSupervisors(agents []config.AgentInstanceConfig, engines map[string]*agent.Engine, deciders *llm.DeciderSet, logger *slog.Logger) {
	for _, ac := range agents {
		if e := engines[ac.Name]; e != nil {
			bindSupervisorDecider(e, ac, deciders, logger)
		}
		if ac.Supervisor == "" {
			continue
		}
		sup, ok := engines[ac.Supervisor]
		if !ok {
			continue // config validation catches this earlier
		}
		engines[ac.Name].SetSupervisor(sup)
		logger.Info("supervisor wired", "agent", ac.Name, "supervisor", ac.Supervisor)
	}
}

// configAutoApproveRules collects the per-agent auto_approve_tools lists into
// the agent → tools map that approval.Manager.SetConfigRules consumes.
func configAutoApproveRules(cfg *config.Config) map[string][]string {
	rules := make(map[string][]string, len(cfg.Agents))
	for _, ac := range cfg.Agents {
		if len(ac.AutoApproveTools) == 0 {
			continue
		}
		rules[ac.Name] = ac.AutoApproveTools
	}
	return rules
}

// warnUnadvertisedAutoApprove logs a warning for every auto_approve_tools entry
// that no currently-advertised tool matches. A typo'd name is inert — the real
// tool keeps paying supervisor latency forever — so it must be loud. It is
// never fatal and the rule is never dropped: a remote MCP server may still be
// connecting, and matching happens by name at call time, so the rule starts
// working the moment the tool appears.
func warnUnadvertisedAutoApprove(agentName string, want, advertised []string, logger *slog.Logger) {
	if len(want) == 0 {
		return
	}
	known := make(map[string]bool, len(advertised))
	for _, name := range advertised {
		known[name] = true
	}
	for _, name := range want {
		// persona_memory_manage:append matches calls to persona_memory_manage.
		if known[name] || known[approval.RuleTool(name)] {
			continue
		}
		logger.Warn("auto_approve_tools entry does not match any advertised tool (typo, or the server has not connected yet) — the rule is kept",
			"agent", agentName, "tool", name)
	}
}

// warnSkillActivation warns about always_on_skills names no loaded skill has,
// and names the skills that were in every turn before #664 (no trigger, no
// schedule) and are now on demand, so an operator can list them back.
func warnSkillActivation(ac config.AgentInstanceConfig, indexOn bool, skills []skill.Skill, schedules []config.ScheduleConfig, logger *slog.Logger) {
	loaded := make(map[string]bool, len(skills))
	for _, sk := range skills {
		loaded[sk.Name] = true
	}
	alwaysOn := make(map[string]bool, len(ac.AlwaysOnSkills))
	for _, name := range ac.AlwaysOnSkills {
		alwaysOn[name] = true
		if !loaded[name] {
			logger.Warn("always_on_skills names a skill this agent has not loaded; it is kept and applies once the skill exists",
				"agent", ac.Name, "skill", name)
		}
	}
	scheduled := map[string]bool{}
	for _, sc := range schedules {
		if sc.Agent == ac.Name || (sc.Agent == "" && ac.Name == "default") {
			scheduled[sc.Skill] = true
		}
	}
	warnUndescribedSkills(ac.Name, skills, alwaysOn, logger)
	var onDemand []string
	for _, sk := range skills {
		if len(sk.ParsedTriggers) == 0 && !scheduled[sk.Name] && !alwaysOn[sk.Name] {
			onDemand = append(onDemand, sk.Name)
		}
	}
	if len(onDemand) == 0 {
		return
	}
	slices.Sort(onDemand)
	how := "the agent loads them with skill_load when a request fits their description"
	if !indexOn {
		how = "the skill index is off, so the agent finds them only by calling skill_list"
	}
	logger.Warn("skills with no trigger are no longer in every turn: "+how+
		"; to keep one in every turn, add it to always_on_skills on this agent",
		"agent", ac.Name, "skills", strings.Join(onDemand, ", "))
}

// warnUndescribedSkills names skills the agent must decide to load but has no
// description to decide from.
func warnUndescribedSkills(agentName string, skills []skill.Skill, alwaysOn map[string]bool, logger *slog.Logger) {
	var names []string
	for _, sk := range skills {
		if !alwaysOn[sk.Name] && strings.TrimSpace(sk.Description) == "" {
			names = append(names, sk.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	logger.Warn("skills have no description, so the agent cannot tell when to load them with skill_load; add one that says when each applies",
		"agent", agentName, "skills", strings.Join(names, ", "))
}

func buildAllAgents(ctx context.Context, agents []config.AgentInstanceConfig, abc agentBuildCtx) (map[string]*agent.Engine, []agent.Binding, error) {
	engines := make(map[string]*agent.Engine, len(agents))
	var bindings []agent.Binding
	for _, ac := range agents {
		e, agentBindings, buildErr := buildAgentEngine(ctx, ac, abc)
		if buildErr != nil {
			return nil, nil, buildErr
		}
		engines[ac.Name] = e
		bindings = append(bindings, agentBindings...)
	}
	return engines, bindings, nil
}

// kvTargetAdapter gives the engine its write-target view of the KV store. It
// is the only caller of kv.Store.SetWriter: no REST or MCP path may set the
// writer, or an agent could forge "last written by <trusted skill>".
type kvTargetAdapter struct{ store kv.Store }

func (a kvTargetAdapter) KVTarget(ctx context.Context, agentName, key string) (bool, string, time.Time, error) {
	e, ok, err := a.store.GetEntry(ctx, agentName, key)
	if err != nil {
		return false, "", time.Time{}, fmt.Errorf("reading kv target %q: %w", key, err)
	}
	return ok, e.WrittenBy, e.UpdatedAt, nil
}

func (a kvTargetAdapter) StampKVWriter(ctx context.Context, agentName, key, value, skill string) error {
	return a.store.SetWriter(ctx, agentName, key, value, skill)
}

// kvTargetsFor returns nil when KV is off, so the engine gets no KV targets.
func kvTargetsFor(store kv.Store) agent.KVTargetStore {
	if store == nil {
		return nil
	}
	return kvTargetAdapter{store: store}
}

func buildAgentEngine(ctx context.Context, ac config.AgentInstanceConfig, abc agentBuildCtx) (*agent.Engine, []agent.Binding, error) {
	// Per-agent persona
	p, pErr := persona.Load(ac.PersonaDir)
	if pErr != nil {
		abc.logger.Warn("persona files not loaded, using empty persona", "agent", ac.Name, "dir", ac.PersonaDir, "error", pErr)
		p = persona.NewEmpty(ac.PersonaDir)
	} else {
		abc.logger.Info("persona loaded", "agent", ac.Name, "dir", ac.PersonaDir)
		agent.WarnStaleDirectivesInPersona(p, ac.Name, abc.logger)
	}
	p.SetCharLimits(abc.cfg.Memory.PersonaMemoryCharLimit, abc.cfg.Memory.PersonaUserCharLimit)

	sr := loadAgentSkills(ac, abc)

	// Per-agent permission tier (fall back to global session.tier)
	tier := abc.cfg.Session.Tier
	if ac.SessionTier != "" {
		tier = ac.SessionTier
	}
	permissions, pErr := security.NewPermissionEngine(tier)
	if pErr != nil {
		return nil, nil, fmt.Errorf("initializing permissions for agent %q: %w", ac.Name, pErr)
	}

	agentToolMgr := tool.NewManager(abc.logger)
	if abc.sharedToolMgr != nil {
		agentToolMgr.AdoptFrom(abc.sharedToolMgr)
	}

	model := abc.cfg.LLM.DefaultModel
	if ac.LLMModel != "" {
		model = ac.LLMModel
	}
	provider := abc.cfg.LLM.DefaultProvider
	if ac.LLMProvider != "" {
		provider = ac.LLMProvider
	}
	agentRouter := buildAgentRouter(provider, model, ac.EffectiveMaxOutputTokens(abc.cfg.LLM.MaxOutputTokens), abc)

	// Per-agent fallback overrides replace global rules when defined.
	if len(ac.Fallbacks) > 0 {
		agentRouter.SetFallbacks(convertFallbacks(ac.Fallbacks))
	}

	sendVia := func(ctx context.Context, msg adapter.OutgoingMessage) error {
		name := msg.Adapter
		if name == "" && len(abc.adapters) > 0 {
			name = abc.adapters[0].Name()
		}
		return abc.dispatcher.SendVia(ctx, name, msg)
	}

	e := agent.NewEngine(
		ac.Name,
		agentRouter,
		abc.memory,
		sendVia,
		permissions,
		p,
		persona.DefaultPrompt,
		sr.skills,
		agentToolMgr,
		abc.approvalManager,
		abc.logger,
	)
	e.SetMaxContextMessages(ac.MaxContextMessages)
	e.SetMaxToolRounds(ac.MaxToolRounds)
	e.SetSkillDirs(sr.agentSkillsDir, sr.globalSkillsDir)
	e.SetScheduler(abc.sched)
	e.SetAuditor(abc.auditor)
	approvalTimeout, _ := time.ParseDuration(abc.cfg.Session.ApprovalTimeout) // validated by config.Parse
	e.SetApprovalConfig(approvalTimeout, abc.cfg.Session.ApprovalRetries)

	applySupervisorKnobs(e, ac)
	e.SetLocation(agentLocation(abc.cfg, ac))
	e.SetSkillIndex(ac.EffectiveSkillIndex(abc.cfg.Skills.IndexEnabled()))
	e.SetAlwaysOnSkills(ac.AlwaysOnSkills)
	warnSkillActivation(ac, ac.EffectiveSkillIndex(abc.cfg.Skills.IndexEnabled()), sr.skills, abc.cfg.Schedules, abc.logger)
	e.SetReplyGuard(replyGuardFrom(abc.cfg))
	// Nil-check before boxing: a typed-nil *eval.Store in the TraceSink
	// interface reads as non-nil, which would turn every capture into a nil
	// dereference the first time an operator switched it on.
	if abc.evalStore != nil {
		e.SetTraceSink(abc.evalStore)
	}
	e.SetTraceCapture(abc.cfg.Eval.Capture, abc.cfg.Eval.TraceBytesCap())
	if t := kvTargetsFor(abc.kvStore); t != nil {
		e.SetKVTargets(t)
	}
	// Same check skill_create's handler makes, so a review never shows a
	// create the handler will refuse as a fresh one.
	skillsDir := sr.agentSkillsDir
	e.SetSkillFileCheck(func(name string) (bool, error) {
		return configmcp.SkillFileExists(skillsDir, name)
	})

	if err := connectConfigMCP(ctx, ac.Name, sr.agentSkillsDir, e, agentRouter, agentToolMgr, abc); err != nil {
		return nil, nil, err
	}

	seedSkillProvenance(ctx, ac.Name, sr.skills, abc.memory, abc.logger)

	if err := connectInProcessTools(ctx, ac.Name, e.PermissionTier, agentToolMgr, abc); err != nil {
		return nil, nil, err
	}

	agentRouter.SetTools(agentToolMgr.ToolDefs)

	warnUnadvertisedAutoApprove(ac.Name, ac.AutoApproveTools, agentToolMgr.ToolNames(), abc.logger)

	wireNudgeAndReviewer(ctx, ac, e, p, abc)

	var bindings []agent.Binding
	for _, binding := range ac.Adapters {
		bindings = append(bindings, agent.Binding{Pattern: binding, AgentName: ac.Name})
	}

	abc.logger.Info("agent initialized",
		"agent", ac.Name,
		"model", model,
		"tier", tier,
		"skills", len(sr.skills),
		"max_tool_rounds", e.MaxToolRounds(),
	)

	return e, bindings, nil
}

func wireNudgeAndReviewer(ctx context.Context, ac config.AgentInstanceConfig, e *agent.Engine, p *persona.Persona, abc agentBuildCtx) {
	if ac.NudgeMemoryInterval > 0 || ac.NudgeSkillInterval > 0 {
		e.SetNudgeConfig(ac.NudgeMemoryInterval, ac.NudgeSkillInterval)
	}

	if ac.ReviewerModel == "" {
		return
	}

	revEngine, err := buildReviewerEngine(ctx, ac, e, p, abc)
	if err != nil {
		abc.logger.Warn("reviewer engine failed, post-turn review disabled", "agent", ac.Name, "error", err)
		return
	}
	e.SetReviewer(revEngine)
	if ac.ReviewMaxIterations > 0 || ac.ReviewTimeout != "" {
		var revTimeout time.Duration
		if ac.ReviewTimeout != "" {
			revTimeout, _ = time.ParseDuration(ac.ReviewTimeout)
		}
		e.SetReviewerConfig(ac.ReviewMaxIterations, revTimeout)
	}
	abc.logger.Info("post-turn reviewer configured", "agent", ac.Name, "reviewer_model", ac.ReviewerModel)
}

// reviewerTier is the permission tier the post-turn reviewer runs at. See the
// comment in buildReviewerEngine for why it is neither autonomous nor
// restricted.
const reviewerTier = "supervised"

// reviewerConfigDeps builds the Config MCP dependencies for a post-turn
// reviewer engine. The reviewer is an unattended writer whose actions are
// steered by LLM output shaped by conversation content — including messages
// from external adapters — so this deliberately withholds every mutating
// capability except appending to persona memory.
//
// configmcp has no approval path of its own (applyOrSubmit executes directly);
// all approval gating lives in the Engine's supervised tool-call flow, which
// the headless reviewer cannot use. Registration is nil-gated per dependency,
// so the omissions below are what actually unregisters the tools:
//
//   - no UpdateSkill        → no skill_update / skill_patch / skill_write_file
//   - no AgentSkillsDir,
//     AppendSkill, RemoveSkill → no skill_create / skill_delete
//   - no SavePersonaSection  → no persona_update (soul/identity/user are
//     unreachable) and no memory "replace"
//   - no RemoveMemoryEntry   → no memory "remove"
//   - no Sched, HandleMessage, LifecycleMgr, ConfigPath, KVStore,
//     SetFallbacks, BrowserProfiles → no schedule/tool/plugin/config surface
//
// The resulting tool set is exactly: skill_list, skill_get, skill_read_file,
// persona_get, and append-only persona_memory_manage. Skill improvements are
// reported as text for skill-forge's weekly pass to act on; the propose-only
// KV path in design/heartbeat-improvements-2026-07.md Step 3.6 is a follow-up.
//
// Note the reviewer intentionally has no NudgeReset, so its memory appends do
// not reset the parent's review counters. That is pre-existing behaviour.
func reviewerConfigDeps(agentName string, parent *agent.Engine, tierFn func() string, memory agent.MemoryStore, logger *slog.Logger) configmcp.Deps {
	return configmcp.Deps{
		AgentName:         agentName,
		GetSkills:         parent.Skills,
		GetSkill:          parent.GetSkill,
		PermissionTier:    tierFn,
		GetPersonaSection: parent.PersonaSection,
		AppendMemoryEntry: func(entry string) error {
			return parent.AppendMemoryEntry(agent.PersonaActorReviewer, entry)
		},
		BumpSkillView: buildSkillBump(memory, logger, "view"),
		Logger:        logger,
	}
}

// buildEvalRunner wires the eval runner over the live dispatcher.
//
// Eval samples execute on the agent's *live* engine, not on a per-run rebuilt
// one: the unit of evaluation is model-in-harness, so the sample must see the
// real skills, tools, persona and auditor. Isolation is ExecPolicy's job
// (structural — the eval path never reaches the persistence layer) and the
// variant's model/provider overlay is a per-turn router clone, so nothing
// about the live engine is mutated.
func buildEvalRunner(cfg *config.Config, store *eval.Store, dispatcher *agent.Dispatcher, auditor audit.Emitter, logger *slog.Logger) *eval.Runner {
	return eval.NewRunner(store, liveEngineSource(dispatcher), auditor, eval.Config{
		MaxConcurrent:     cfg.Eval.MaxConcurrent,
		MaxCostPerRun:     cfg.Eval.MaxCostPerRun,
		DefaultK:          cfg.Eval.DefaultK,
		CompletenessFloor: cfg.Eval.CompletenessFloor,
		AuditMode:         cfg.Eval.AuditMode(),
	}, logger)
}

// buildEvalJudge wires the internal judge over the same live engines the
// runner uses, for its router: the judge overlay is a WithModel/WithProvider
// clone, so judging bills to the agent's own cost tracker and honours its
// pricing and fallback rules. It is unavailable — not absent — when
// [eval] judge_model is unset, so the endpoint can say why.
func buildEvalJudge(cfg *config.Config, store *eval.Store, dispatcher *agent.Dispatcher, auditor audit.Emitter, deciders *llm.DeciderSet, logger *slog.Logger) *eval.Judge {
	return eval.NewJudge(store, liveEngineSource(dispatcher), auditor, judgeConfigFrom(cfg, deciders, logger), logger)
}

// judgeConfigFrom translates the [eval] judge block. Shared with the reload
// path so a reloaded judge_model cannot mean one thing at boot and another
// after a reload. The judge decider comes from the live set, so it is re-read
// on every reload and decider change.
func judgeConfigFrom(cfg *config.Config, deciders *llm.DeciderSet, logger *slog.Logger) eval.JudgeConfig {
	jc := eval.JudgeConfig{
		Model:           cfg.Eval.JudgeModel,
		Provider:        cfg.Eval.JudgeProvider,
		MaxCost:         cfg.Eval.JudgeMaxCostPerRun,
		MaxConcurrent:   cfg.Eval.MaxConcurrent,
		DeciderRecordAt: cfg.Eval.JudgeDeciderRecordAt,
	}
	if name := cfg.Eval.JudgeDecider; name != "" {
		d := deciders.Get(name)
		if d == nil {
			logger.Warn("eval judge decider not running", "decider", name)
		} else {
			timeout, _ := time.ParseDuration(cfg.Eval.JudgeDeciderTimeout)
			jc.Decider = d.WithTimeout(timeout)
		}
	}
	return jc
}

// liveEngineSource resolves an agent name to its live engine for the eval
// runner and the internal judge alike. One closure, not two: the nil-check is
// load-bearing — Agent returns a typed *agent.Engine, and a nil one wrapped in
// the interface reads as non-nil to every caller — and a second copy of that
// subtlety is a second thing to get wrong later.
func liveEngineSource(dispatcher *agent.Dispatcher) eval.EngineSource {
	return func(name string) (eval.Engine, bool) {
		e := dispatcher.Agent(name)
		if e == nil {
			return nil, false
		}
		return e, true
	}
}

func buildReviewerEngine(ctx context.Context, ac config.AgentInstanceConfig, parent *agent.Engine, p *persona.Persona, abc agentBuildCtx) (*agent.Engine, error) {
	revProvider := ac.LLMProvider
	if ac.ReviewerProvider != "" {
		revProvider = ac.ReviewerProvider
	}
	if revProvider == "" {
		revProvider = abc.cfg.LLM.DefaultProvider
	}
	// Global cap, not the agent's: the reviewer runs its own reviewer_model.
	revRouter := buildAgentRouter(revProvider, ac.ReviewerModel, abc.cfg.LLM.MaxOutputTokens, abc)

	// The reviewer is headless: it sends through noopSend, so an approval
	// prompt it raised could never reach a human. Its safety boundary is
	// therefore capability reduction (see reviewerConfigDeps), not
	// supervision. "supervised" behaves identically to "autonomous" at the
	// tool gate while the approval manager is nil (engine.go: supervised
	// requires both), but withholds create_skill/modify_schedule/
	// execute_shell/access_filesystem from the allowlist. "restricted" is not
	// an option: it grants read-only tools only, and the append-only memory
	// tool the reviewer is meant to keep is a write.
	//
	// If a real approval manager is ever wired here, the supervised path will
	// block in WaitForResolution on an undeliverable approval — map supervisor
	// ESCALATE to DENY first, per design/heartbeat-improvements-2026-07.md
	// Step 3.6.
	revPerms, err := security.NewPermissionEngine(reviewerTier)
	if err != nil {
		return nil, fmt.Errorf("reviewer permissions: %w", err)
	}

	revToolMgr := tool.NewManager(abc.logger)
	revLogger := abc.logger.With("reviewer_for", ac.Name)

	noopSend := func(_ context.Context, _ adapter.OutgoingMessage) error { return nil }

	revEngine := agent.NewEngine(
		ac.Name+"-reviewer",
		revRouter,
		abc.memory,
		noopSend,
		revPerms,
		p,
		persona.DefaultPrompt,
		parent.Skills(),
		revToolMgr,
		nil,
		revLogger,
	)
	revEngine.SetLocation(agentLocation(abc.cfg, ac))
	// The reviewer holds a build-time skill snapshot and no scheduler, so its index would be stale.
	revEngine.SetSkillIndex(false)

	revCMCP := configmcp.New(reviewerConfigDeps(ac.Name, parent, revEngine.PermissionTier, abc.memory, revLogger))
	session, err := revCMCP.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("reviewer config MCP: %w", err)
	}
	if err := revToolMgr.RegisterSession(ctx, "config-"+ac.Name+"-reviewer", session); err != nil {
		return nil, fmt.Errorf("registering reviewer config MCP: %w", err)
	}
	// The reviewer's pinned 5-tool set is its whole capability; a filter must
	// never narrow it (see TestReviewerToolSet_Pinned).
	revToolMgr.MarkAlwaysAdvertised("config-" + ac.Name + "-reviewer")

	revRouter.SetTools(revToolMgr.ToolDefs)
	return revEngine, nil
}

func registerSchedules(ctx context.Context, cfg *config.Config, sched *scheduler.Scheduler, dispatcher *agent.Dispatcher, auditor audit.Emitter, logger *slog.Logger) error {
	for _, sc := range cfg.Schedules {
		sc := sc // capture loop variable

		resolved, chanErr := resolveScheduleChannel(sc.Channel, dispatcher)
		if chanErr != nil {
			logger.Warn("schedule has invalid channel, skipping", "name", sc.Name, "channel", sc.Channel, "error", chanErr)
			continue
		}

		// The header timestamp renders in the target agent's timezone;
		// fall back to the scheduler's cron-evaluation timezone.
		loc := sched.Location()
		if eng := dispatcher.Agent(sc.Agent); eng != nil {
			loc = eng.Location()
		}

		// Unknown agent = broken config → hard error. Missing skill = stale
		// reference that can be fixed at runtime → warn and skip.
		if sc.Skill != "" {
			eng := dispatcher.Agent(sc.Agent)
			if eng == nil {
				return fmt.Errorf("schedule %q targets unknown agent %q", sc.Name, sc.Agent)
			}
			if _, skillOK := eng.GetSkill(sc.Skill); !skillOK {
				logger.Error("schedule references missing skill, skipping", "name", sc.Name, "skill", sc.Skill, "agent", sc.Agent)
				continue
			}
		}

		targets := resolved.targets
		conversationID := resolved.conversationID
		if sc.Headless {
			// One run with no chat target; the engine sends nothing.
			targets = []agent.AdapterBinding{{}}
			conversationID = configmcp.HeadlessConversationID(sc.Name)
		}
		broadcast := len(targets) > 1
		targetAgent := sc.Agent // defaults to "default" from applyDefaults

		if err := sched.Register(scheduler.Config{
			Name:        sc.Name,
			Type:        sc.Type,
			Schedule:    sc.Schedule,
			Skill:       sc.Skill,
			Agent:       sc.Agent,
			SessionTier: sc.SessionTier,
			SessionMode: sc.SessionMode,
			Channel:     sc.Channel,
			Headless:    sc.Headless,
			Tags:        sc.Tags,
			Enabled:     *sc.Enabled,
		}, func(entry scheduler.Entry) {
			if sc.Channel == "" && !sc.Headless {
				logger.Debug("schedule fired, no channel configured", "name", entry.Name)
				return
			}
			var failed, succeeded int
			var lastErr string
			now := time.Now()
			for _, target := range targets {
				msg := buildScheduledMessage(sc, entry, target, conversationID, loc, now)
				if err := dispatcher.Dispatch(ctx, targetAgent, msg); err != nil {
					failed++
					lastErr = err.Error()
					logger.Error("dispatching scheduled message", "name", entry.Name, "agent", targetAgent,
						"target", target.Adapter+":"+target.ExternalID, "error", err)
				} else {
					succeeded++
				}
			}
			configmcp.EmitBroadcastFailure(ctx, auditor, broadcast, entry.Name, sc.Channel, conversationID, succeeded, failed, lastErr)
		}); err != nil {
			return fmt.Errorf("registering schedule %q: %w", sc.Name, err)
		}
	}
	return nil
}

// buildScheduledMessage assembles the synthetic message dispatched when a
// schedule fires. now is the fire time — it feeds both the rendered header
// text and Timestamp so the two can never disagree.
func buildScheduledMessage(sc config.ScheduleConfig, entry scheduler.Entry, target agent.AdapterBinding, conversationID string, loc *time.Location, now time.Time) adapter.IncomingMessage {
	msg := adapter.IncomingMessage{
		Adapter:        target.Adapter,
		ExternalID:     target.ExternalID,
		ConversationID: conversationID,
		UserName:       "scheduler",
		Text:           scheduler.FormatScheduledTextWithPrev(entry.Name, entry.Skill, now, entry.PrevRun, loc),
		SkillName:      sc.Skill,
		ScheduleName:   sc.Name,
		ScheduleCron:   sc.Schedule,
		IsScheduled:    true,
		Headless:       sc.Headless,
		Timestamp:      now,
	}
	if entry.SessionMode == "isolated" {
		msg.ConversationID = fmt.Sprintf("sched:%s:%d", entry.Name, now.UnixNano())
	}
	if entry.SessionTier != "" {
		msg.SessionTier = entry.SessionTier
	}
	return msg
}

func otelMetricsHandler(cfg *config.Config) http.Handler {
	if cfg.OTel.Enabled {
		return dkotel.PrometheusHandler()
	}
	return nil
}

type startAPIWithMCPArgs struct {
	dispatcher      *agent.Dispatcher
	sched           *scheduler.Scheduler
	cost            *llm.CostTracker
	deciders        *llm.DeciderSet
	memory          agent.MemoryStore
	approvalManager *approval.Manager
	lifecycleMgr    *tool.LifecycleManager
	browserProfiles *browser.ProfileService
	kvStore         kv.Store
	auditStore      audit.Store
	auditor         audit.Emitter
	evalStore       *eval.Store
	evalRunner      *eval.Runner
	evalJudge       *eval.Judge
	tasks           *task.Service
	taskDir         *taskDirectory
	oauthDeps       *api.OAuthDeps
	abc             agentBuildCtx
	cfgHolder       *config.Holder
	path            string
	logger          *slog.Logger
}

func startAPIWithMCP(ctx context.Context, cfg *config.Config, a startAPIWithMCPArgs) error {
	keyStore, hasActiveKey, err := initKeyStore(ctx, cfg, a.logger)
	if err != nil {
		return err
	}
	a.taskDir.setKeyStore(keyStore)

	mcpSrv := mcpserver.New(cfg.API.MCPServer, mcpserver.Deps{
		Dispatcher:      a.dispatcher,
		Scheduler:       a.sched,
		CostTracker:     a.cost,
		Memory:          a.memory,
		Config:          a.cfgHolder,
		Approvals:       a.approvalManager,
		LifecycleMgr:    a.lifecycleMgr,
		KeyStore:        keyStore,
		TOMLKeys:        cfg.API.Keys,
		KVStore:         a.kvStore,
		ChannelResolver: buildChannelResolver(a.dispatcher),
		Auditor:         a.auditor,
		AuditStore:      a.auditStore,
		EvalStore:       a.evalStore,
		Tasks:           a.tasks,
		ConfigPath:      a.path,
		Version:         version,
		Logger:          a.logger,
	})

	agentFactory := func(ac config.AgentInstanceConfig) (*agent.Engine, []agent.Binding, error) {
		// Build against the current snapshot, not the boot one, so an
		// agent created after a reload picks up the reloaded settings.
		abc := a.abc
		abc.cfg = a.cfgHolder.Get()
		return buildAgentEngine(ctx, ac, abc)
	}
	live := &liveProviders{set: a.abc.llm.providers}
	catalog := newCatalogRouter(a.abc.llm)
	rt := reloadRuntime{providers: live, buildAgent: agentFactory, deciders: a.abc.llm.deciders}

	return startAPIAndWireBroadcast(ctx, cfg, a.dispatcher, a.evalRunner, a.evalJudge, api.Deps{
		Dispatcher:        a.dispatcher,
		Scheduler:         a.sched,
		CostTracker:       a.cost,
		Memory:            a.memory,
		Config:            a.cfgHolder,
		Approvals:         a.approvalManager,
		LifecycleMgr:      a.lifecycleMgr,
		BrowserProfiles:   a.browserProfiles,
		WebHandler:        web.Handler(),
		MetricsHandler:    otelMetricsHandler(cfg),
		KeyStore:          keyStore,
		KVStore:           a.kvStore,
		AuditStore:        a.auditStore,
		Auditor:           a.auditor,
		EvalStore:         a.evalStore,
		EvalRunner:        a.evalRunner,
		EvalJudge:         a.evalJudge,
		Tasks:             a.tasks,
		ConfigPath:        a.path,
		ModelLister:       catalog.ListModels,
		ModelDetailLister: catalog.ListModelDetails,
		OAuthDeps:         a.oauthDeps,
		MCPHandler:        mcpSrv.Handler(),
		Deciders:          a.deciders,
		ReloadFunc:        buildReloadFunc(a.path, a.cfgHolder, a.dispatcher, a.approvalManager, a.evalJudge, rt, a.logger),
		RestartFunc:       selfRestartFunc,
		RestartManaged:    detectProcessManager(os.Getenv, fileExists),
		AgentFactory:      agentFactory,
		Providers:         live,
		DeciderRuntime: liveDeciderRuntime{
			set: a.deciders, providers: a.abc.llm.providers, dispatcher: a.dispatcher, judge: a.evalJudge, logger: a.logger,
		},
		ChatApps:  map[string]chatapp.Prober{"telegram": chatapp.Telegram{}, "discord": chatapp.Discord{}},
		Version:   version,
		Commit:    commit,
		BuildDate: date,
	}, hasActiveKey, a.logger)
}

func initKeyStore(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*api.KeyStore, bool, error) {
	keyStore, err := api.NewKeyStore(cfg.Memory.DBPath)
	if err != nil {
		return nil, false, fmt.Errorf("initializing api key store: %w", err)
	}

	existingKeys, _ := keyStore.List(ctx)
	hasActiveKey := len(cfg.API.Keys) > 0
	for _, k := range existingKeys {
		if !k.Revoked {
			hasActiveKey = true
			break
		}
	}
	if !hasActiveKey && cfg.API.Auth.PasswordHash == "" {
		logger.Warn("no API keys or password found — open the web dashboard to complete setup")
	}
	return keyStore, hasActiveKey, nil
}

func startAPIServer(ctx context.Context, cfg *config.Config, deps api.Deps, hasActiveKey bool, logger *slog.Logger) (*api.Server, error) {
	// Initialize auth subsystem if configured.
	if err := initAPIAuth(ctx, cfg, &deps, logger); err != nil {
		return nil, fmt.Errorf("initializing auth: %w", err)
	}

	// Generate a one-time setup PIN when no auth is configured yet.
	// The PIN secures the web-based account creation flow.
	if !hasActiveKey && cfg.API.Auth.PasswordHash == "" {
		pin, err := generateSetupPIN()
		if err != nil {
			return nil, fmt.Errorf("generating setup PIN: %w", err)
		}
		deps.SetupPIN = pin
		logger.Info("══════════════════════════════════════════════════")
		logger.Info("FIRST-RUN SETUP PIN", "pin", pin)
		logger.Info("Enter this PIN in the web dashboard to create your admin account.")
		logger.Info("══════════════════════════════════════════════════")
	}

	apiServer := api.New(cfg.API, deps, logger)
	go func() {
		if err := apiServer.Run(ctx); err != nil && ctx.Err() == nil {
			logger.Error("api server error", "error", err)
		}
	}()
	return apiServer, nil
}

// startAPIAndWireBroadcast starts the API server and wires the adapter→WebSocket
// broadcast so the web UI is notified when messages arrive via external adapters.
func startAPIAndWireBroadcast(ctx context.Context, cfg *config.Config, dispatcher *agent.Dispatcher, evalRunner *eval.Runner, evalJudge *eval.Judge, deps api.Deps, hasActiveKey bool, logger *slog.Logger) error {
	apiServer, err := startAPIServer(ctx, cfg, deps, hasActiveKey, logger)
	if err != nil {
		return err
	}

	hub := apiServer.WSHub()
	if hub != nil {
		dispatcher.OnBroadcast = func(agentName, convID, adapterName, channelName, summary string) {
			hub.Broadcast(api.ActivityFrame{
				Type:           api.FrameTypeActivity,
				ConversationID: convID,
				Agent:          agentName,
				Adapter:        adapterName,
				Channel:        channelName,
				Summary:        summary,
			})
		}
		if evalRunner != nil {
			evalRunner.OnProgress = func(e eval.ProgressEvent) {
				hub.Broadcast(api.EvalProgressFrame{
					Type:         api.FrameTypeEvalProgress,
					RunID:        e.RunID,
					Status:       e.Status,
					SamplesDone:  e.SamplesDone,
					SamplesTotal: e.SamplesTotal,
					CostSpent:    e.CostSpent,
					CostCap:      e.CostCap,
					ETASeconds:   e.ETASeconds,
				})
			}
		}
	}

	if hub != nil && deps.Tasks != nil {
		deps.Tasks.SetOnChange(func(c task.Change) {
			hub.Broadcast(api.TaskUpdatedFrame{Type: api.FrameTypeTaskUpdated, TaskID: c.TaskID, Kind: c.Kind})
		})
	}

	// Wire panic/resume hooks — pause scheduler and broadcast status.
	sched := deps.Scheduler
	dispatcher.OnPanic = func() {
		if sched != nil {
			sched.Pause()
		}
		// Eval runs are never in the dispatcher's inFlight map (only the
		// adapter message loop registers there), so the panic switch has to
		// cancel them explicitly. There is deliberately no counterpart in
		// OnResume: a panic is not a pause, and a stopped run stays stopped.
		if evalRunner != nil {
			evalRunner.StopAll()
		}
		// Judging spends real money on its own budget, and a pass is no more
		// in inFlight than a run is, so the panic switch has to reach it too.
		if evalJudge != nil {
			evalJudge.StopAll()
		}
		if hub != nil {
			hub.Broadcast(api.PanicStatusFrame{
				Type:    api.FrameTypePanicStatus,
				Active:  true,
				Message: "Emergency stop triggered — all processing paused",
				Since:   dispatcher.PanicTime().Format(time.RFC3339),
			})
		}
	}
	dispatcher.OnResume = func() {
		if sched != nil {
			sched.Resume()
		}
		if hub != nil {
			hub.Broadcast(api.PanicStatusFrame{
				Type:    api.FrameTypePanicStatus,
				Active:  false,
				Message: "Processing resumed",
			})
		}
	}

	return nil
}

// ensureSessionSecret auto-generates and persists a stable session secret when
// none is configured. This ensures OAuth MCP tools work out of the box on
// fresh installs without requiring the user to manually generate a key.
func ensureSessionSecret(cfg *config.Config, configPath string) error {
	if cfg.API.Auth.SessionSecret != "" {
		return nil
	}
	secret, err := generateSessionSecret()
	if err != nil {
		return fmt.Errorf("generating session secret: %w", err)
	}
	if err := config.SetSessionSecret(configPath, secret); err != nil {
		return fmt.Errorf("persisting session secret: %w", err)
	}
	cfg.API.Auth.SessionSecret = secret
	return nil
}

// generateSessionSecret returns a hex-encoded 32-byte (AES-256) random key.
func generateSessionSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := cryptorand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// generateSetupPIN returns a cryptographically random 6-digit PIN string.
func generateSetupPIN() (string, error) {
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("generating random PIN: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// resolveConfigPath returns the config file path from the CLI flag, env var, or default.
func resolveConfigPath() string {
	if cfgFile != "" {
		return cfgFile
	}
	if envPath := os.Getenv("DENKEEPER_CONFIG"); envPath != "" {
		return envPath
	}
	return config.DefaultConfigPath()
}

func runServe(_ *cobra.Command, _ []string) error {
	path := resolveConfigPath()

	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	if err := ensureSessionSecret(cfg, path); err != nil {
		return err
	}

	// Everything below wires against cfg directly — startup is single-threaded.
	// cfgHolder is what the serving paths get: a hot reload swaps its pointer,
	// so a request reads one whole config or the other, never a mix.
	cfgHolder := config.NewHolder(cfg)

	logger := initLogger(cfg)
	warnWebFetchOptIns(cfg.Web, logger)

	otelShutdown, err := dkotel.Setup(dkotel.Config{
		Enabled:        cfg.OTel.Enabled,
		TracesEndpoint: cfg.OTel.TracesEndpoint,
		ServiceName:    cfg.OTel.ServiceName,
	}, logger)
	if err != nil {
		return fmt.Errorf("initializing otel: %w", err)
	}
	defer func() { _ = otelShutdown(context.Background()) }()

	st, err := initStores(cfg, logger)
	if err != nil {
		return err
	}
	defer st.Close()

	clients := initLLMClients(cfg)
	voiceOpts := initVoiceOpts(cfg, logger)

	adapters, tgAdapter, err := initAdapters(cfg, logger, voiceOpts)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st.approvalManager.StartExpiryWorker(ctx, time.Hour)

	startKVCleanupWorker(ctx, st.kvStore, kvCleanupDuration(cfg.KV.CleanupInterval), logger)
	startMemoryCleanupWorker(ctx, st.memory, cfgHolder, logger)
	startTraceCleanupWorker(ctx, st.evalStore, cfg.Eval.RetentionDays, cfg.Audit.CleanupInterval, logger)

	// Audit emitter — wired into engines, dispatcher, scheduler, and tool manager.
	auditor, auditCloser := initAuditor(ctx, st.auditStore, cfg, logger)
	defer auditCloser()

	sharedToolMgr, browserProfileDir, cleanups, err := initSharedTools(ctx, cfg, st.pinStore, auditor, logger)
	for _, fn := range cleanups {
		defer fn()
	}
	if err != nil {
		return err
	}

	// Ensure shared tool manager exists for the lifecycle manager.
	if sharedToolMgr == nil {
		sharedToolMgr = newSharedToolManager(cfg, st.pinStore, auditor, logger)
		defer func() { _ = sharedToolMgr.Close() }()
	}

	// Initialize OAuth support and register deferred OAuth tools.
	oauthSt, oauthDeps, err := initOAuthAndRegisterTools(ctx, cfg, sharedToolMgr, logger)
	if err != nil {
		return err
	}
	defer oauthSt.Close()

	lifecycleMgr := tool.NewLifecycleManager(sharedToolMgr, path, cfg.MaxTools, logger)

	// Track plugins loaded at startup so ListPlugins can report them.
	for name, pc := range cfg.Plugins {
		lifecycleMgr.TrackPlugin(name, pc)
	}

	globalSkills := loadGlobalSkills(cfg.Agent.SkillsDir, logger)

	// Timezone is validated by config.Load; LoadLocation cannot fail here.
	schedLoc, _ := time.LoadLocation(cfg.API.Timezone)
	sched := scheduler.New(logger, schedLoc)

	browserProfiles := newBrowserProfiles(cfg, browserProfileDir, logger)

	dispatcher := agent.NewDispatcher(nil, nil, adapters, logger)
	dispatcher.Auditor = auditor
	sched.Auditor = auditor
	sharedToolMgr.Auditor = auditor
	st.approvalManager.Auditor = auditor

	taskDir := &taskDirectory{cfg: cfgHolder}
	tasks := newTaskService(cfg, st.taskStore, taskDir, auditor)

	abc := agentBuildCtx{
		cfg:             cfg,
		cfgHolder:       cfgHolder,
		configPath:      path,
		llm:             clients,
		memory:          st.memory,
		sharedToolMgr:   sharedToolMgr,
		lifecycleMgr:    lifecycleMgr,
		approvalManager: st.approvalManager,
		kvStore:         st.kvStore,
		browserProfiles: browserProfiles,
		globalSkills:    globalSkills,
		sched:           sched,
		adapters:        adapters,
		dispatcher:      dispatcher,
		auditor:         auditor,
		auditStore:      auditReader(st.auditStore),
		evalStore:       st.evalStore,
		tasks:           tasks,
		scriptSem:       scriptmcp.NewSemaphore(cfg.Script.MaxConcurrent),
		logger:          logger,
	}

	engines, bindings, err := buildAllAgents(ctx, cfg.Agents, abc)
	if err != nil {
		return err
	}

	// TOML-declared auto-approve rules. Applied after the build loop so every
	// agent's tool manager is populated (the per-agent reconciliation warning
	// already ran inside buildAgentEngine).
	st.approvalManager.SetConfigRules(ctx, configAutoApproveRules(cfg))

	wireSupervisors(cfg.Agents, engines, clients.deciders, logger)

	// Re-create dispatcher with the fully wired engines, bindings, and channels.
	dispatcher = buildDispatcherWithChannels(ctx, cfg, engines, bindings, adapters, st.memory, logger)

	// Update abc.dispatcher so the AgentFactory closure captures the final
	// dispatcher (with channels and engines wired up).
	abc.dispatcher = dispatcher
	taskDir.setDispatcher(dispatcher)

	wireCallbackResolver(tgAdapter, st.approvalManager, logger)
	wireSkillCommands(tgAdapter, engines, logger)

	// Built after the final dispatcher exists, since eval samples execute on
	// the live engines it owns. Construction starts no goroutine.
	evalRunner := buildEvalRunner(cfg, st.evalStore, dispatcher, auditor, logger)
	defer evalRunner.Shutdown()
	evalJudge := buildEvalJudge(cfg, st.evalStore, dispatcher, auditor, clients.deciders, logger)
	defer evalJudge.Shutdown()
	evalRunner.Halted = dispatcher.IsPanicked
	evalJudge.Halted = dispatcher.IsPanicked

	if err := registerSchedules(ctx, cfg, sched, dispatcher, auditor, logger); err != nil {
		return err
	}
	sched.Start()
	defer sched.Stop()

	handleShutdownSignals(cancel, logger)

	if cfg.API.IsEnabled() {
		if err := startAPIWithMCP(ctx, cfg, startAPIWithMCPArgs{
			dispatcher:      dispatcher,
			sched:           sched,
			cost:            clients.cost,
			deciders:        clients.deciders,
			memory:          st.memory,
			approvalManager: st.approvalManager,
			lifecycleMgr:    lifecycleMgr,
			browserProfiles: browserProfiles,
			kvStore:         st.kvStore,
			auditStore:      auditReader(st.auditStore),
			auditor:         auditor,
			evalStore:       st.evalStore,
			evalRunner:      evalRunner,
			evalJudge:       evalJudge,
			tasks:           tasks,
			taskDir:         taskDir,
			oauthDeps:       oauthDeps,
			abc:             abc,
			cfgHolder:       cfgHolder,
			path:            path,
			logger:          logger,
		}); err != nil {
			return err
		}
	}

	// Start MCP server health checker (respects [mcp] auto_restart config).
	sharedToolMgr.StartHealthChecker(ctx, 30*time.Second)

	logger.Info("denkeeper starting",
		"agents", len(engines),
		"provider", cfg.LLM.DefaultProvider,
		"default_model", cfg.LLM.DefaultModel,
	)

	return dispatcher.Run(ctx)
}

// wireCallbackResolver sets the Telegram callback resolver when a Telegram adapter is active.
func wireCallbackResolver(tgAdapter *telegram.Adapter, approvalMgr *approval.Manager, logger *slog.Logger) {
	if tgAdapter != nil {
		tgAdapter.SetCallbackResolver(approval.NewCallbackHandler(approvalMgr, logger))
	}
}

// wireSkillCommands registers skill command triggers with the Telegram adapter
// so they appear in the Telegram command picker alongside built-in commands.
func wireSkillCommands(tgAdapter *telegram.Adapter, engines map[string]*agent.Engine, logger *slog.Logger) {
	if tgAdapter == nil {
		return
	}

	seen := make(map[string]bool)
	var cmds []telegram.SkillCommand
	for _, e := range engines {
		for _, s := range e.Skills() {
			for _, t := range s.ParsedTriggers {
				if t.Type == skill.TriggerCommand && !seen[t.Command] {
					seen[t.Command] = true
					desc := s.Description
					if desc == "" {
						desc = s.Name
					}
					cmds = append(cmds, telegram.SkillCommand{
						Command:     t.Command,
						Description: desc,
					})
				}
			}
		}
	}

	if len(cmds) > 0 {
		tgAdapter.RegisterSkillCommands(cmds)
		logger.Info("registered skill commands with telegram", "count", len(cmds))
	}
}

// buildReloadFunc returns a function that re-reads the config file from disk
// and publishes it as the new snapshot, allowing hot-reloading of most
// settings. The pointer is swapped rather than the struct overwritten, so a
// request in flight during a reload sees one config or the other, never a mix.
// Per-agent engine knobs (supervisor timeout, max context messages, etc.) are
// re-applied to live engines so they don't go stale after a reload.
// reloadRuntime is what a reload needs beyond config to pick up providers and
// agents added to the TOML by hand. A zero value skips both.
type reloadRuntime struct {
	providers  *liveProviders
	buildAgent func(config.AgentInstanceConfig) (*agent.Engine, []agent.Binding, error)
	deciders   *llm.DeciderSet
}

func buildReloadFunc(path string, cfgHolder *config.Holder, dispatcher *agent.Dispatcher, approvals *approval.Manager, evalJudge *eval.Judge, rt reloadRuntime, logger *slog.Logger) func() error {
	return func() error {
		cfg, err := config.Load(path)
		if err != nil {
			return fmt.Errorf("reloading config: %w", err)
		}
		prev := cfgHolder.Get()
		cfgHolder.Store(cfg)
		warnWebFetchOptInsOnReload(prev, cfg.Web, logger)

		if rt.providers != nil {
			syncProviders(*rt.providers, cfg)
		}
		// Before new agents are built, so they bind the reloaded deciders.
		syncDeciders(cfg, rt.deciders, dispatcher, logger)
		if rt.buildAgent != nil {
			reloadNewAgents(cfg, dispatcher, rt, logger)
		}

		// Re-apply the TOML auto-approve policy wholesale: a reload that
		// narrows a list must narrow the effective rules too.
		approvals.SetConfigRules(context.Background(), configAutoApproveRules(cfg))

		// The internal judge holds its own snapshot of the [eval] judge block,
		// so it has to be told: without this, turning judge_model on and
		// reloading still 503s until a restart.
		evalJudge.SetConfig(judgeConfigFrom(cfg, rt.deciders, logger))

		for _, ac := range cfg.Agents {
			e := dispatcher.Agent(ac.Name)
			if e == nil {
				continue
			}
			e.SetMaxContextMessages(ac.MaxContextMessages)
			e.SetMaxToolRounds(ac.MaxToolRounds)
			e.SetMaxOutputTokens(ac.EffectiveMaxOutputTokens(cfg.LLM.MaxOutputTokens))
			if rev := e.Reviewer(); rev != nil {
				rev.SetMaxOutputTokens(cfg.LLM.MaxOutputTokens)
			}
			reconcileSupervisor(e, ac, dispatcher, logger)
			applySupervisorKnobs(e, ac)
			e.SetLocation(agentLocation(cfg, ac))
			e.SetSkillIndex(ac.EffectiveSkillIndex(cfg.Skills.IndexEnabled()))
			e.SetAlwaysOnSkills(ac.AlwaysOnSkills)
			warnSkillActivation(ac, ac.EffectiveSkillIndex(cfg.Skills.IndexEnabled()), e.Skills(), cfg.Schedules, logger)
			e.SetReplyGuard(replyGuardFrom(cfg))
			e.SetTraceCapture(cfg.Eval.Capture, cfg.Eval.TraceBytesCap())
			warnUnadvertisedAutoApprove(ac.Name, ac.AutoApproveTools, e.ToolNames(), logger)
		}

		logger.Info("config reloaded from disk", "path", path)
		return nil
	}
}

// reloadNewAgents builds and registers agents present in cfg but not yet
// running, then wires their supervisors. This is what makes "edit
// denkeeper.toml, then Reload" work after setup was skipped. Adapter bindings
// for these agents still need a restart.
func reloadNewAgents(cfg *config.Config, dispatcher *agent.Dispatcher, rt reloadRuntime, logger *slog.Logger) {
	var added []config.AgentInstanceConfig
	for _, ac := range cfg.Agents {
		if dispatcher.Agent(ac.Name) != nil {
			continue
		}
		e, _, err := rt.buildAgent(ac)
		if err != nil {
			logger.Warn("reload: agent not built", "agent", ac.Name, "error", err)
			continue
		}
		if err := dispatcher.AddAgent(ac.Name, e); err != nil {
			logger.Warn("reload: agent not registered", "agent", ac.Name, "error", err)
			continue
		}
		added = append(added, ac)
		logger.Info("reload: agent added", "agent", ac.Name)
	}
	if len(added) == 0 {
		return
	}
	engines := make(map[string]*agent.Engine, len(cfg.Agents))
	for _, ac := range cfg.Agents {
		if e := dispatcher.Agent(ac.Name); e != nil {
			engines[ac.Name] = e
		}
	}
	wireSupervisors(added, engines, rt.deciders, logger)
}

// replyGuardFrom translates the TOML reply-guard policy into the engine-side
// form. The guard is global rather than per-agent: it is an operator safety
// net on unattended output, not an agent trait.
func replyGuardFrom(cfg *config.Config) agent.ReplyGuard {
	rg := cfg.Safety.ReplyGuard
	return agent.ReplyGuard{
		Enabled:             rg.IsEnabled(),
		OnRoleMarkup:        rg.OnRoleMarkup,
		OnOversized:         rg.OnOversized,
		OnNoToolCalls:       rg.OnNoToolCalls,
		OnLeakedToolCall:    rg.OnLeakedToolCall,
		MaxReplyBytes:       rg.MaxReplyBytes,
		MaxCompletionTokens: rg.MaxCompletionTokens,
		ExcerptBytes:        rg.ExcerptBytes,
	}
}

// applySupervisorKnobs sets every knob, so a key cleared on reload reverts to
// its default instead of keeping the previous override.
func applySupervisorKnobs(e *agent.Engine, ac config.AgentInstanceConfig) {
	supTimeout, _ := time.ParseDuration(ac.SupervisorTimeout) // validated at load; "" = 0 = default
	e.SetSupervisorTimeout(supTimeout)
	e.SetSupervisorContextMessages(ac.SupervisorContextMessages)
	e.SetSupervisorBodyExcerptLen(ac.SupervisorBodyExcerptLen)
	e.SetSupervisorToolDescLen(ac.SupervisorToolDescLen)
	e.SetSupervisorMaxArgsBytes(ac.SupervisorMaxArgsBytes)
	// Re-tunes the bound decider; syncDeciders does the binding.
	e.SetSupervisorDeciderConfig(deciderStageFrom(ac))
}

// reconcileSupervisor rewires an agent's supervisor on reload to match
// `supervisor =`. Load has validated the reference; a named supervisor that is
// not running (it failed to build) is cleared, which sends calls to a human.
func reconcileSupervisor(e *agent.Engine, ac config.AgentInstanceConfig, dispatcher *agent.Dispatcher, logger *slog.Logger) {
	var want *agent.Engine
	if ac.Supervisor != "" {
		if want = dispatcher.Agent(ac.Supervisor); want == nil {
			logger.Warn("reload: supervisor not running; tool calls go to a human", "agent", ac.Name, "supervisor", ac.Supervisor)
		}
	}
	if e.Supervisor() == want {
		return
	}
	e.SetSupervisor(want)
	logger.Info("reload: supervisor rewired", "agent", ac.Name, "supervisor", ac.Supervisor)
}

func deciderStageFrom(ac config.AgentInstanceConfig) agent.DeciderStageConfig {
	return agent.DeciderStageConfig{
		Mode:      ac.SupervisorDeciderMode,
		ApproveAt: ac.SupervisorDeciderApproveAt,
		DenyAt:    ac.SupervisorDeciderDenyAt,
	}
}

// agentLocation resolves the effective timezone for an agent's injected date
// metadata: agent timezone > api.timezone > UTC. Both values are validated by
// config.Load, so LoadLocation cannot fail here; UTC is a defensive fallback.
func agentLocation(cfg *config.Config, ac config.AgentInstanceConfig) *time.Location {
	tz := cfg.API.Timezone
	if ac.Timezone != "" {
		tz = ac.Timezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

// detectProcessManager reports whether something will start the process again
// after selfRestartFunc stops it. A heuristic: the UI only uses it to choose
// between "restarting…" and "run denkeeper serve again" copy.
func detectProcessManager(getenv func(string) string, exists func(string) bool) bool {
	switch {
	case getenv("INVOCATION_ID") != "": // systemd
		return true
	case getenv("KUBERNETES_SERVICE_HOST") != "":
		return true
	case strings.HasPrefix(getenv("XPC_SERVICE_NAME"), "homebrew.mxcl."): // brew services
		return true
	}
	return exists("/.dockerenv") || exists("/run/.containerenv")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// selfRestartFunc sends SIGTERM to the current process so that a process
// manager (systemd, Docker, K8s) can restart it.
func selfRestartFunc() error {
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		return fmt.Errorf("finding own process: %w", err)
	}
	return p.Signal(syscall.SIGTERM)
}

// handleShutdownSignals starts a goroutine that cancels the context on SIGINT/SIGTERM.
func handleShutdownSignals(cancel context.CancelFunc, logger *slog.Logger) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logger.Info("received signal, shutting down", "signal", sig)
		cancel()
	}()
}

// kvCleanupDuration parses a duration string and falls back to 1 hour.
func kvCleanupDuration(s string) time.Duration {
	d, _ := time.ParseDuration(s)
	if d <= 0 {
		return time.Hour
	}
	return d
}

// newBrowserProfiles creates a ProfileService when browser automation is
// enabled and a profile directory was resolved. Returns nil otherwise.
func newBrowserProfiles(cfg *config.Config, profileDir string, logger *slog.Logger) *browser.ProfileService {
	if cfg.Browser.Enabled && profileDir != "" {
		return browser.NewProfileService(profileDir, logger)
	}
	return nil
}

// loadGlobalSkills loads skills from the given directory, logging warnings on
// error. Returns nil if no skills are found or on error.
func loadGlobalSkills(dir string, logger *slog.Logger) []skill.Skill {
	skills, err := skill.LoadDir(dir, logger)
	if err != nil {
		logger.Warn("global skill loading error", "dir", dir, "error", err)
		return nil
	}
	if len(skills) > 0 {
		logger.Info("global skills loaded", "dir", dir, "count", len(skills))
	}
	return skills
}

// initAPIAuth sets up session-based auth (password + OIDC) on the API deps when configured.
func initAPIAuth(ctx context.Context, cfg *config.Config, deps *api.Deps, logger *slog.Logger) error {
	auth := cfg.API.Auth
	hasPassword := auth.PasswordHash != ""
	hasOIDC := auth.OIDC.Enabled

	if !hasPassword && !hasOIDC {
		return nil
	}

	maxAge, _ := time.ParseDuration(auth.SessionMaxAge) // validated in config
	secure := cfg.API.TLS                               // Secure cookies only when TLS is enabled
	sm, err := api.NewSessionManager(auth.SessionSecret, maxAge, secure)
	if err != nil {
		return fmt.Errorf("creating session manager: %w", err)
	}

	// Set up server-tracked session store.
	sessDBPath := filepath.Join(cfg.DataDir, "data", "sessions.db")
	sessStore, err := api.NewSessionStore(sessDBPath)
	if err != nil {
		return fmt.Errorf("creating session store: %w", err)
	}
	sm.Store = sessStore

	// Purge expired sessions periodically.
	go func() { //nolint:gosec // G118: long-running background goroutine is intentionally not request-scoped
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			if n, purgeErr := sessStore.PurgeExpired(context.Background()); purgeErr != nil {
				logger.Warn("session purge failed", "error", purgeErr)
			} else if n > 0 {
				logger.Info("purged expired sessions", "count", n)
			}
		}
	}()

	deps.Sessions = sm

	if hasPassword {
		deps.PasswordHash = auth.PasswordHash
		logger.Info("dashboard password login enabled")
	}

	if hasOIDC {
		oidcCfg := auth.OIDC
		provider, oidcErr := api.NewOIDCProvider(ctx,
			oidcCfg.Issuer, oidcCfg.ClientID, oidcCfg.ClientSecret,
			oidcCfg.RedirectURL, oidcCfg.Scopes, oidcCfg.AllowedEmails,
			sm, logger)
		if oidcErr != nil {
			return fmt.Errorf("initializing OIDC provider: %w", oidcErr)
		}
		deps.OIDCProvider = provider
		logger.Info("dashboard OIDC login enabled", "issuer", oidcCfg.Issuer)
	}

	return nil
}

// startKVCleanupWorker runs a background goroutine that periodically removes
// expired KV entries. Mirrors the approval expiry worker pattern.
func startKVCleanupWorker(ctx context.Context, store *kv.SQLiteStore, interval time.Duration, logger *slog.Logger) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := store.Cleanup(ctx); err != nil {
					logger.Warn("kv cleanup failed", "error", err)
				}
			}
		}
	}()
}

// startMemoryCleanupWorker runs a background goroutine that enforces
// retention policies (time-based and count-based) on stored conversations.
// No-op if the memory store does not support telemetry (PruneByCount).
func startMemoryCleanupWorker(ctx context.Context, mem agent.MemoryStore, cfgHolder *config.Holder, logger *slog.Logger) {
	store, ok := mem.(*agent.SQLiteMemoryStore)
	if !ok {
		return
	}
	interval, err := time.ParseDuration(cfgHolder.Get().Memory.CleanupInterval)
	if err != nil {
		interval = time.Hour
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Re-read per tick so a reloaded retention policy takes
				// effect without a restart. The ticker interval itself is
				// fixed at boot.
				mc := cfgHolder.Get().Memory
				runMemoryCleanup(ctx, store, &mc, logger)
			}
		}
	}()
}

func runMemoryCleanup(ctx context.Context, store *agent.SQLiteMemoryStore, cfg *config.MemoryConfig, logger *slog.Logger) {
	if cfg.RetentionDays > 0 {
		cutoff := time.Now().Add(-time.Duration(cfg.RetentionDays) * 24 * time.Hour)
		n, err := store.PruneConversations(ctx, cutoff)
		if err != nil {
			logger.Warn("memory retention prune failed", "error", err)
		} else if n > 0 {
			logger.Info("pruned old conversations", "count", n, "retention_days", cfg.RetentionDays)
		}
	}
	if cfg.MaxConversations > 0 {
		n, err := store.PruneByCount(ctx, cfg.MaxConversations)
		if err != nil {
			logger.Warn("memory count prune failed", "error", err)
		} else if n > 0 {
			logger.Info("pruned excess conversations", "count", n, "max", cfg.MaxConversations)
		}
	}
}

// initAuditor creates the audit emitter and returns it along with a cleanup function.
func initAuditor(ctx context.Context, store *audit.SQLiteStore, cfg *config.Config, logger *slog.Logger) (audit.Emitter, func()) {
	if store == nil {
		return audit.NopEmitter{}, func() {}
	}
	be := audit.NewBufferedEmitter(store, cfg.Audit.BufferSize, logger)
	be.Start(ctx)
	startAuditCleanupWorker(ctx, store, cfg.Audit.RetentionDays, cfg.Audit.CleanupInterval, logger)
	return be, be.Close
}

// startTraceCleanupWorker runs periodic retention enforcement on captured turn
// traces. They carry their own [eval] retention_days because they are the most
// sensitive rows in the database; the cleanup *cadence* is shared with audit,
// since one sweep interval per instance is plenty and a second knob would only
// be another thing to get wrong.
func startTraceCleanupWorker(ctx context.Context, store *eval.Store, retentionDays int, interval string, logger *slog.Logger) {
	if store == nil {
		return
	}
	startRetentionWorker(ctx, "turn trace", retentionDays, interval, logger, store.PruneTracesBefore)
}

// startAuditCleanupWorker runs periodic retention enforcement on the audit store.
func startAuditCleanupWorker(ctx context.Context, store *audit.SQLiteStore, retentionDays int, interval string, logger *slog.Logger) {
	startRetentionWorker(ctx, "audit event", retentionDays, interval, logger, store.PruneBefore)
}

// startRetentionWorker sweeps rows older than retentionDays on the given
// cadence. The loop is identical for every store that ages rows out, so it
// lives once and takes the prune as a function.
//
// A non-positive retention means unlimited: the config layer defaults both
// current callers to a positive value, so this is a guard for a caller that
// does not, not a supported setting.
func startRetentionWorker(ctx context.Context, what string, retentionDays int, interval string, logger *slog.Logger, prune func(context.Context, time.Time) (int, error)) {
	if retentionDays <= 0 {
		return
	}
	dur, err := time.ParseDuration(interval)
	if err != nil {
		dur = time.Hour
	}

	go func() {
		ticker := time.NewTicker(dur)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
				n, pruneErr := prune(ctx, cutoff)
				if pruneErr != nil {
					logger.Warn(what+" retention prune failed", "error", pruneErr)
				} else if n > 0 {
					logger.Info("pruned old rows", "kind", what, "count", n, "retention_days", retentionDays)
				}
			}
		}
	}()
}
