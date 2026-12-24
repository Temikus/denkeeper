package tool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sync"

	"github.com/Temikus/denkeeper/internal/config"
)

// ErrToolNotFound is returned when an operation targets a tool name that
// is not registered with the manager.
var ErrToolNotFound = errors.New("tool not found")

// DefaultMaxTools is the combined limit for tools + plugins.
const DefaultMaxTools = 50

// validName matches alphanumeric names with hyphens and underscores.
var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// PluginStatus exposes metadata about a registered plugin.
type PluginStatus struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Command      string   `json:"command,omitempty"`
	Image        string   `json:"image,omitempty"`
	Args         []string `json:"args,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	ToolNames    []string `json:"tool_names"`
	Status       string   `json:"status"`
}

// LifecycleManager coordinates adding and removing MCP tools and plugins
// at runtime, persisting changes to the TOML config file.
type LifecycleManager struct {
	toolMgr    *Manager
	configPath string
	maxTools   int
	mu         sync.Mutex
	logger     *slog.Logger

	// plugins tracks plugin metadata for list/inspect (keyed by name).
	plugins map[string]pluginMeta
}

// pluginMeta stores the config used to register a plugin, for list/inspect.
type pluginMeta struct {
	cfg  config.PluginConfig
	name string
}

// NewLifecycleManager creates a lifecycle manager wrapping the given tool.Manager.
// configPath is the path to denkeeper.toml. maxTools is the combined limit
// (0 uses DefaultMaxTools).
func NewLifecycleManager(toolMgr *Manager, configPath string, maxTools int, logger *slog.Logger) *LifecycleManager {
	if maxTools <= 0 {
		maxTools = DefaultMaxTools
	}
	return &LifecycleManager{
		toolMgr:    toolMgr,
		configPath: configPath,
		maxTools:   maxTools,
		logger:     logger,
		plugins:    make(map[string]pluginMeta),
	}
}

// AddTool validates the config, spawns the MCP server, registers it,
// and persists the [tools.<name>] section to denkeeper.toml.
func (lm *LifecycleManager) AddTool(ctx context.Context, name string, cfg config.ToolConfig) error {
	if err := validateToolName(name); err != nil {
		return err
	}
	transport, err := validateToolTransport(cfg)
	if err != nil {
		return err
	}
	if err := lm.toolMgr.checkRuntimeCommand(cfg); err != nil {
		return err
	}

	lm.mu.Lock()
	defer lm.mu.Unlock()

	if err := lm.checkConflict(name); err != nil {
		return err
	}
	if err := lm.checkLimit(); err != nil {
		return err
	}

	// The name passed checkConflict, so any persisted OAuth token under it is
	// an orphan from a previously deleted tool. Purge before RegisterServer
	// (which reads the store) so the new tool starts unauthenticated instead
	// of adopting the old token.
	lm.toolMgr.CleanupOAuthToken(name)
	lm.toolMgr.ForgetPins(ctx, name)

	if err := lm.toolMgr.RegisterServer(ctx, name, cfg); err != nil {
		return fmt.Errorf("starting tool %q: %w", name, err)
	}

	if err := addToolToConfig(lm.configPath, name, cfg); err != nil {
		// Best-effort rollback: unregister the server we just started.
		_ = lm.toolMgr.UnregisterServer(name)
		return fmt.Errorf("persisting tool %q to config: %w", name, err)
	}

	lm.logger.Info("tool added", "name", name, "transport", transport)
	return nil
}

// RemoveTool unregisters the MCP server and removes [tools.<name>] from denkeeper.toml.
func (lm *LifecycleManager) RemoveTool(ctx context.Context, name string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	// Clean up OAuth token if present.
	lm.toolMgr.CleanupOAuthToken(name)

	if err := lm.toolMgr.UnregisterServer(name); err != nil {
		return fmt.Errorf("unregistering tool %q: %w", name, err)
	}

	if err := removeToolFromConfig(lm.configPath, name); err != nil {
		return fmt.Errorf("removing tool %q from config: %w", name, err)
	}
	// Only once the config no longer names it, so a failed removal keeps
	// the server's pins for its next start.
	lm.toolMgr.ForgetPins(ctx, name)

	lm.logger.Info("tool removed", "name", name)
	return nil
}

// preserveUnsetFields carries over the fields a REST/UI tool edit does not
// send. Zeroing them would unscope the stdio subprocess env, re-advertise
// withheld tools, and re-enable a server the operator switched off.
func preserveUnsetFields(cfg, oldCfg config.ToolConfig) config.ToolConfig {
	if cfg.EnvPassthrough == nil {
		cfg.EnvPassthrough = oldCfg.EnvPassthrough
	}
	if cfg.DisabledTools == nil {
		cfg.DisabledTools = oldCfg.DisabledTools
	}
	if cfg.Enabled == nil {
		cfg.Enabled = oldCfg.Enabled
	}
	// TOML-only: no REST or UI edit sets it, so an edit must not reset it.
	if cfg.PinDescriptors == nil {
		cfg.PinDescriptors = oldCfg.PinDescriptors
	}
	return cfg
}

// UpdateTool replaces the configuration of an existing MCP tool server.
// It removes the old server and re-adds it with the new config atomically.
//
// Fields the caller left unset are preserved from the old config rather than
// zeroed: a nil EnvPassthrough/DisabledTools/Enabled means "not specified", an
// empty non-nil slice means "clear". Every other field replaces wholesale.
func (lm *LifecycleManager) UpdateTool(ctx context.Context, name string, cfg config.ToolConfig) error {
	transport, err := validateToolTransport(cfg)
	if err != nil {
		return err
	}

	lm.mu.Lock()
	defer lm.mu.Unlock()

	// Verify the tool exists and capture its old config.
	oldCfg, ok := lm.toolMgr.ServerToolConfig(name)
	if !ok {
		return fmt.Errorf("tool %q not found", name)
	}

	cfg = preserveUnsetFields(cfg, oldCfg)

	// A changed command line is checked like an add. An env-only edit checks
	// the env alone, since the respawned child reads it; the command came from
	// the operator or already passed. Other edits are not re-checked.
	if CommandLineChanged(oldCfg, cfg) {
		if err := lm.toolMgr.checkRuntimeCommand(cfg); err != nil {
			return err
		}
	} else if transportOf(cfg) == "stdio" && !maps.Equal(oldCfg.Env, cfg.Env) {
		if err := ValidateRuntimeEnv(cfg.Env); err != nil {
			return err
		}
	}

	// A stored token belongs to the OAuth identity it was issued for. If the
	// update changes that identity, discard the token so the tool re-auths —
	// before UnregisterServer, so a live handler's in-memory state clears too.
	// Updates that leave the identity untouched keep the token.
	if oauthIdentityChanged(oldCfg, cfg) {
		lm.toolMgr.CleanupOAuthToken(name)
	}

	// Remove old server.
	if err := lm.toolMgr.UnregisterServer(name); err != nil {
		return fmt.Errorf("unregistering tool %q: %w", name, err)
	}

	// Register with new config. A disabled server must not be started by an
	// edit — it goes back to the disabled entry it came from.
	if !cfg.IsEnabled() {
		lm.toolMgr.RegisterDisabled(name, cfg, "disabled by user", false)
	} else if err := lm.toolMgr.RegisterServer(ctx, name, cfg); err != nil {
		return fmt.Errorf("re-registering tool %q: %w", name, err)
	}

	// Persist updated config.
	if err := removeToolFromConfig(lm.configPath, name); err != nil {
		return fmt.Errorf("removing old config for tool %q: %w", name, err)
	}
	if err := addToolToConfig(lm.configPath, name, cfg); err != nil {
		return fmt.Errorf("persisting updated config for tool %q: %w", name, err)
	}

	lm.logger.Info("tool updated", "name", name, "transport", transport)
	return nil
}

// RestartTool stops and re-registers an MCP tool server, resetting its health state.
func (lm *LifecycleManager) RestartTool(ctx context.Context, name string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	if err := lm.toolMgr.RestartServer(ctx, name); err != nil {
		return fmt.Errorf("restarting tool %q: %w", name, err)
	}

	lm.logger.Info("tool restarted", "name", name)
	return nil
}

// UpdateDisabledTools updates the disabled tools for a server in memory and
// persists the change to TOML. No MCP reconnect is performed.
func (lm *LifecycleManager) UpdateDisabledTools(serverName string, disabledTools []string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	if _, ok := lm.toolMgr.ServerInfo(serverName); !ok {
		return fmt.Errorf("tool %q: %w", serverName, ErrToolNotFound)
	}

	if err := lm.toolMgr.SetDisabledTools(serverName, disabledTools); err != nil {
		return fmt.Errorf("updating disabled tools for %q: %w", serverName, err)
	}

	if err := updateDisabledToolsInConfig(lm.configPath, serverName, disabledTools); err != nil {
		return fmt.Errorf("persisting disabled tools for %q: %w", serverName, err)
	}

	lm.logger.Info("disabled tools updated", "name", serverName, "count", len(disabledTools))
	return nil
}

// DisableTool stops the MCP server process, marks it as user-disabled,
// and persists enabled=false to TOML.
func (lm *LifecycleManager) DisableTool(ctx context.Context, name string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	info, ok := lm.toolMgr.ServerInfo(name)
	if !ok {
		return fmt.Errorf("tool %q: %w", name, ErrToolNotFound)
	}
	if !info.Enabled {
		return nil
	}

	cfg, cfgOK := lm.toolMgr.ServerToolConfig(name)
	if !cfgOK {
		return fmt.Errorf("tool %q config not found", name)
	}

	if err := lm.toolMgr.UnregisterServer(name); err != nil {
		lm.logger.Warn("error stopping tool during disable", "name", name, "error", err)
	}

	// Mirror the TOML write into the retained config, so a later edit that
	// preserves Enabled sees "off" rather than "unspecified".
	disabled := false
	cfg.Enabled = &disabled
	lm.toolMgr.RegisterDisabled(name, cfg, "disabled by user", false)

	if err := updateEnabledInConfig(lm.configPath, name, false); err != nil {
		return fmt.Errorf("persisting disabled state for %q: %w", name, err)
	}

	lm.logger.Info("tool disabled", "name", name)
	return nil
}

// EnableTool starts a previously disabled MCP server and persists
// enabled=true to TOML.
func (lm *LifecycleManager) EnableTool(ctx context.Context, name string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	info, ok := lm.toolMgr.ServerInfo(name)
	if !ok {
		return fmt.Errorf("tool %q: %w", name, ErrToolNotFound)
	}
	// Already running — skip. Config-error and user-disabled servers
	// report Enabled=false, so they fall through to the re-register path.
	if info.Enabled && info.ConfigError == "" {
		return nil
	}

	cfg, cfgOK := lm.toolMgr.ServerToolConfig(name)
	if !cfgOK {
		return fmt.Errorf("tool %q config not found", name)
	}

	_ = lm.toolMgr.UnregisterServer(name)
	cfg.Enabled = nil // nil = enabled; keeps the retained config in step with TOML

	if err := lm.toolMgr.RegisterServer(ctx, name, cfg); err != nil {
		lm.toolMgr.RegisterDisabled(name, cfg, err.Error(), false)
		return fmt.Errorf("enabling tool %q: %w", name, err)
	}

	if err := updateEnabledInConfig(lm.configPath, name, true); err != nil {
		return fmt.Errorf("persisting enabled state for %q: %w", name, err)
	}

	lm.logger.Info("tool enabled", "name", name)
	return nil
}

// AddPlugin validates, optionally spawns, registers, and persists the
// [plugins.<name>] section.
// validatePluginConfig checks that a plugin config has valid type and required fields.
func validatePluginConfig(cfg config.PluginConfig) error {
	if cfg.Type != "subprocess" && cfg.Type != "docker" {
		return fmt.Errorf("type must be \"subprocess\" or \"docker\"")
	}
	if cfg.Type == "subprocess" && cfg.Command == "" {
		return fmt.Errorf("command is required for subprocess plugins")
	}
	if cfg.Type == "docker" && cfg.Image == "" {
		return fmt.Errorf("image is required for docker plugins")
	}
	return nil
}

// hasToolsCapability returns true if the plugin declares a "tools" capability.
func hasToolsCapability(cfg config.PluginConfig) bool {
	for _, c := range cfg.Capabilities {
		if c == "tools" {
			return true
		}
	}
	return false
}

// registerPluginServer registers the plugin's MCP server based on its type.
func (lm *LifecycleManager) registerPluginServer(ctx context.Context, name string, cfg config.PluginConfig) error {
	switch cfg.Type {
	case "subprocess":
		return lm.toolMgr.RegisterServer(ctx, name, config.ToolConfig{Command: cfg.Command, Args: cfg.Args, Env: cfg.Env})
	case "docker":
		dockerArgs := buildPluginDockerArgs(cfg)
		return lm.toolMgr.RegisterServer(ctx, name, config.ToolConfig{Command: "docker", Args: dockerArgs})
	}
	return nil
}

func (lm *LifecycleManager) AddPlugin(ctx context.Context, name string, cfg config.PluginConfig) error {
	if err := validateToolName(name); err != nil {
		return err
	}
	if err := validatePluginConfig(cfg); err != nil {
		return err
	}

	lm.mu.Lock()
	defer lm.mu.Unlock()

	if err := lm.checkConflict(name); err != nil {
		return err
	}
	if err := lm.checkLimit(); err != nil {
		return err
	}

	hasTools := hasToolsCapability(cfg)
	if hasTools {
		lm.toolMgr.ForgetPins(ctx, name)
		if err := lm.registerPluginServer(ctx, name, cfg); err != nil {
			return fmt.Errorf("starting plugin %q: %w", name, err)
		}
	}

	pe := pluginEntry{
		Type:         cfg.Type,
		Command:      cfg.Command,
		Image:        cfg.Image,
		Args:         cfg.Args,
		Env:          cfg.Env,
		Capabilities: cfg.Capabilities,
		MemoryLimit:  cfg.MemoryLimit,
		CPULimit:     cfg.CPULimit,
		Network:      cfg.Network,
		Volumes:      cfg.Volumes,
	}
	if err := addPluginToConfig(lm.configPath, name, pe); err != nil {
		if hasTools {
			_ = lm.toolMgr.UnregisterServer(name)
		}
		return fmt.Errorf("persisting plugin %q to config: %w", name, err)
	}

	lm.plugins[name] = pluginMeta{cfg: cfg, name: name}
	lm.logger.Info("plugin added", "name", name, "type", cfg.Type)
	return nil
}

// RemovePlugin unregisters and removes [plugins.<name>] from denkeeper.toml.
func (lm *LifecycleManager) RemovePlugin(ctx context.Context, name string) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	// Plugins never authenticate via OAuth, but a token row orphaned by an
	// old same-named tool may exist; clear it so the name is clean for reuse.
	lm.toolMgr.CleanupOAuthToken(name)

	// Try to unregister from tool manager (may not be there if no tools capability).
	_ = lm.toolMgr.UnregisterServer(name)

	if err := removePluginFromConfig(lm.configPath, name); err != nil {
		return fmt.Errorf("removing plugin %q from config: %w", name, err)
	}
	lm.toolMgr.ForgetPins(ctx, name)

	delete(lm.plugins, name)
	lm.logger.Info("plugin removed", "name", name)
	return nil
}

// ListTools returns metadata for all registered MCP tool servers.
func (lm *LifecycleManager) ListTools() []ServerStatus {
	names := lm.toolMgr.ServerNames()
	var result []ServerStatus
	for _, name := range names {
		info, ok := lm.toolMgr.ServerInfo(name)
		if !ok {
			continue
		}
		// Exclude in-process sessions (configmcp, webmcp) and plugin entries.
		// In-process sessions have no transport set; external servers have "stdio" or "sse".
		if info.Transport == "" {
			continue
		}
		lm.mu.Lock()
		_, isPlugin := lm.plugins[name]
		lm.mu.Unlock()
		if isPlugin {
			continue
		}
		result = append(result, info)
	}
	return result
}

// ListPlugins returns metadata for all registered plugins.
func (lm *LifecycleManager) ListPlugins() []PluginStatus {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	result := make([]PluginStatus, 0, len(lm.plugins))
	for name, meta := range lm.plugins {
		ps := PluginStatus{
			Name:         name,
			Type:         meta.cfg.Type,
			Command:      meta.cfg.Command,
			Image:        meta.cfg.Image,
			Args:         meta.cfg.Args,
			Capabilities: meta.cfg.Capabilities,
			Status:       "connected",
		}

		info, ok := lm.toolMgr.ServerInfo(name)
		if ok {
			ps.ToolNames = info.ToolNames
		} else {
			ps.Status = "stopped"
		}

		result = append(result, ps)
	}
	return result
}

// ToolManager returns the underlying tool.Manager.
func (lm *LifecycleManager) ToolManager() *Manager {
	return lm.toolMgr
}

// TrackPlugin registers a plugin that was loaded at startup so ListPlugins
// can report it. This avoids re-registering already-running plugins.
func (lm *LifecycleManager) TrackPlugin(name string, cfg config.PluginConfig) {
	lm.mu.Lock()
	defer lm.mu.Unlock()
	lm.plugins[name] = pluginMeta{cfg: cfg, name: name}
}

// checkConflict verifies no server or plugin with this name is already registered.
func (lm *LifecycleManager) checkConflict(name string) error {
	if _, ok := lm.toolMgr.ServerInfo(name); ok {
		return fmt.Errorf("name %q conflicts with an existing tool or plugin", name)
	}
	if _, ok := lm.plugins[name]; ok {
		return fmt.Errorf("name %q conflicts with an existing plugin", name)
	}
	return nil
}

// checkLimit verifies the combined tool+plugin count is within the configured max.
func (lm *LifecycleManager) checkLimit() error {
	count := len(lm.toolMgr.ServerNames()) + len(lm.plugins)
	if count >= lm.maxTools {
		return fmt.Errorf("maximum number of tools reached (%d)", lm.maxTools)
	}
	return nil
}

// oauthIdentityChanged reports whether an update alters the fields a stored
// OAuth token is bound to: auth mode, client credentials, scopes, or server
// URL. Tokens are keyed by tool name only, so when any of these change the
// old token must be discarded — nothing else stops the updated tool from
// reusing a token issued to a different identity. Transitions into OAuth
// also report true, purging rows orphaned by pre-cleanup versions.
func oauthIdentityChanged(oldCfg, newCfg config.ToolConfig) bool {
	if oldCfg.Auth != "oauth" && newCfg.Auth != "oauth" {
		return false
	}
	return oldCfg.Auth != newCfg.Auth ||
		oldCfg.ClientID != newCfg.ClientID ||
		oldCfg.ClientSecret != newCfg.ClientSecret ||
		oldCfg.URL != newCfg.URL ||
		!slices.Equal(oldCfg.Scopes, newCfg.Scopes)
}

func validateToolName(name string) error {
	if name == "" {
		return fmt.Errorf("name is required")
	}
	if !validName.MatchString(name) {
		return fmt.Errorf("name %q must be alphanumeric with hyphens or underscores", name)
	}
	return nil
}

// buildPluginDockerArgs constructs docker run arguments for a plugin config.
// Mirrors the logic in internal/plugin/docker.go.
func buildPluginDockerArgs(cfg config.PluginConfig) []string {
	args := []string{"run", "--rm", "-i"}

	network := cfg.Network
	if network == "" {
		network = "none"
	}
	args = append(args, "--network", network)
	args = append(args, "--cap-drop", "ALL", "--read-only", "--security-opt", "no-new-privileges")

	if cfg.MemoryLimit != "" {
		args = append(args, "--memory", cfg.MemoryLimit)
	}
	if cfg.CPULimit != "" {
		args = append(args, "--cpus", cfg.CPULimit)
	}

	for _, v := range cfg.Volumes {
		args = append(args, "-v", v)
	}
	for k, v := range cfg.Env {
		args = append(args, "-e", k+"="+v)
	}

	args = append(args, cfg.Image)
	if cfg.Command != "" {
		args = append(args, cfg.Command)
	}
	args = append(args, cfg.Args...)

	return args
}

// validateToolTransport checks the fields AddTool and UpdateTool share: a
// known transport with its required field, and the guidance cap. It returns
// the transport with the stdio default applied.
func validateToolTransport(cfg config.ToolConfig) (string, error) {
	transport := cfg.Transport
	if transport == "" {
		transport = "stdio"
	}
	switch transport {
	case "stdio":
		if cfg.Command == "" {
			return "", fmt.Errorf("command is required for stdio transport")
		}
	case "sse":
		if cfg.URL == "" {
			return "", fmt.Errorf("url is required for sse transport")
		}
	default:
		return "", fmt.Errorf("unsupported transport %q", transport)
	}
	if err := config.ValidateToolGuidance(cfg.Guidance); err != nil {
		return "", err
	}
	return transport, nil
}
