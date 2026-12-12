package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Temikus/denkeeper/internal/audit"
	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/llm"
)

// validateCostFields checks that cost limit fields are non-negative.
func validateCostFields(soft, hard, rate *float64) string {
	if soft != nil && *soft < 0 {
		return "cost_limit_soft must be >= 0"
	}
	if hard != nil && *hard < 0 {
		return "cost_limit_hard must be >= 0"
	}
	if rate != nil && *rate < 0 {
		return "default_rate_per_1k_tokens must be >= 0"
	}
	return ""
}

// modelPricesToMap converts ModelPriceConfig map to a generic map for TOML persistence.
func modelPricesToMap(prices map[string]config.ModelPriceConfig) map[string]any {
	mp := make(map[string]any, len(prices))
	for model, price := range prices {
		mp[model] = map[string]any{
			"input":        price.InputPerMTok,
			"output":       price.OutputPerMTok,
			"cached_input": price.CachedInputPerMTok,
		}
	}
	return mp
}

// costChangesMap builds a TOML-compatible changes map from cost fields.
func costChangesMap(soft, hard, rate *float64, prices map[string]config.ModelPriceConfig) map[string]any {
	changes := make(map[string]any)
	if soft != nil {
		changes["cost_limit_soft"] = *soft
	}
	if hard != nil {
		changes["cost_limit_hard"] = *hard
	}
	if rate != nil {
		changes["default_rate_per_1k_tokens"] = *rate
	}
	if len(prices) > 0 {
		changes["model_prices"] = modelPricesToMap(prices)
	}
	return changes
}

// costPersistChanges builds a TOML changes map for cost fields, including explicit null clearing.
// A nil value signals UpdateLLMProviderInstanceConfig to delete the key from TOML.
func costPersistChanges(soft, hard, rate *float64, prices map[string]config.ModelPriceConfig, nulls nullCostFields) map[string]any {
	changes := costChangesMap(soft, hard, rate, prices)
	if nulls.Soft {
		changes["cost_limit_soft"] = nil
	}
	if nulls.Hard {
		changes["cost_limit_hard"] = nil
	}
	if nulls.Rate {
		changes["default_rate_per_1k_tokens"] = nil
	}
	return changes
}

// validateBaseURL returns an error message if the URL is invalid, or "" if ok.
func validateBaseURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "invalid base_url: must be a valid URL with scheme and host"
	}
	return ""
}

// validateProviderURL adds the transport rule to validateBaseURL: a key must
// not go over plain http to a non-loopback host unless the provider opts out.
func validateProviderURL(pc config.ProviderInstanceConfig) string {
	if msg := validateBaseURL(pc.BaseURL); msg != "" {
		return msg
	}
	if config.InsecureBaseURL(pc) {
		return "base_url must use https when an api_key is set (localhost and loopback IPs excepted); set allow_insecure_base_url to send the key over plain http"
	}
	return ""
}

// validatePatchURL checks the provider as it will be after input is applied,
// only when input changes the key, URL or opt-out, so editing other fields
// of an existing http provider still works.
func validatePatchURL(pc config.ProviderInstanceConfig, input *providerUpdateInput) string {
	if input.APIKey == nil && input.BaseURL == nil && input.AllowInsecureBaseURL == nil {
		return ""
	}
	if input.APIKey != nil {
		pc.APIKey = *input.APIKey
	}
	if input.BaseURL != nil {
		pc.BaseURL = *input.BaseURL
	}
	if input.AllowInsecureBaseURL != nil {
		pc.AllowInsecureBaseURL = *input.AllowInsecureBaseURL
	}
	return validateProviderURL(pc)
}

// nullCostFields tracks which cost fields were explicitly set to null in the JSON body.
type nullCostFields struct {
	Soft bool
	Hard bool
	Rate bool
}

// detectNullCostFields inspects raw JSON to identify cost fields explicitly set to null.
func detectNullCostFields(body []byte) nullCostFields {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nullCostFields{}
	}
	return nullCostFields{
		Soft: string(raw["cost_limit_soft"]) == "null",
		Hard: string(raw["cost_limit_hard"]) == "null",
		Rate: string(raw["default_rate_per_1k_tokens"]) == "null",
	}
}

// syncProviderCostTracker updates the live CostTracker with new provider limits.
func (s *Server) syncProviderCostTracker(name string, soft, hard *float64) {
	if soft == nil && hard == nil {
		return
	}
	limits := llm.SessionLimits{}
	if soft != nil {
		limits.Soft = *soft
	}
	if hard != nil {
		limits.Hard = *hard
	}
	s.deps.CostTracker.SetProviderLimits(name, limits)
}

// persistCreateProviderCosts persists cost fields to TOML and syncs the live CostTracker.
// Returns an error if TOML persistence fails (CostTracker is still synced).
func (s *Server) persistCreateProviderCosts(name string, soft, hard, rate *float64, prices map[string]config.ModelPriceConfig) error {
	changes := costChangesMap(soft, hard, rate, prices)
	var persistErr error
	if len(changes) > 0 {
		if err := config.UpdateLLMProviderInstanceConfig(s.deps.ConfigPath, name, changes); err != nil {
			s.logger.Warn("failed to persist provider cost config", "provider", name, "error", err)
			persistErr = err
		}
	}
	s.syncProviderCostTracker(name, soft, hard)
	return persistErr
}

// providerInfo is the JSON shape returned by GET /api/v1/llm/providers.
type providerInfo struct {
	Name                  string                             `json:"name"`
	Type                  string                             `json:"type"`
	Enabled               bool                               `json:"enabled"`
	APIKeySet             bool                               `json:"api_key_set"`
	BaseURL               string                             `json:"base_url,omitempty"`
	Organization          string                             `json:"organization,omitempty"`
	AllowInsecureBaseURL  bool                               `json:"allow_insecure_base_url,omitempty"`
	Reasoning             *config.OpenRouterReasoningCfg     `json:"reasoning,omitempty"`
	Routing               *providerRoutingCfg                `json:"routing,omitempty"`
	CostLimitSoft         *float64                           `json:"cost_limit_soft,omitempty"`
	CostLimitHard         *float64                           `json:"cost_limit_hard,omitempty"`
	DefaultRatePerKTokens *float64                           `json:"default_rate_per_1k_tokens,omitempty"`
	ModelPrices           map[string]config.ModelPriceConfig `json:"model_prices,omitempty"`
	ServesDecisions       bool                               `json:"serves_decisions"`
}

// providerRoutingCfg is the API shape for OpenRouter upstream provider routing,
// including sticky caching. Backed by the flat fields in [llm.openrouter].
type providerRoutingCfg struct {
	Order          []string `json:"order,omitempty"`
	AllowFallbacks *bool    `json:"allow_fallbacks,omitempty"`
	Sticky         *bool    `json:"sticky,omitempty"`
	StickyTTL      string   `json:"sticky_ttl,omitempty"`
}

type llmProvidersResponse struct {
	DefaultProvider string         `json:"default_provider"`
	DefaultModel    string         `json:"default_model"`
	CostLimitSoft   float64        `json:"cost_limit_soft"`
	CostLimitHard   float64        `json:"cost_limit_hard"`
	Providers       []providerInfo `json:"providers"`
	Deciders        []deciderInfo  `json:"deciders"`
}

// deciderInfo is one [[llm.deciders]] entry. UsedBy names what references it
// (see config.DeciderReferrers); a used decider cannot be deleted.
type deciderInfo struct {
	Name           string   `json:"name"`
	Provider       string   `json:"provider"`
	Model          string   `json:"model"`
	Timeout        string   `json:"timeout"`
	MaxInputTokens int      `json:"max_input_tokens"`
	UsedBy         []string `json:"used_by"`
}

// handleGetLLMProviders godoc
// @Summary List LLM providers
// @Description Returns all configured LLM providers with their settings, plus the configured decision models
// @Tags providers
// @Produce json
// @Security BearerAuth
// @Success 200 {object} llmProvidersResponse
// @Router /llm/providers [get]
func (s *Server) handleGetLLMProviders(w http.ResponseWriter, _ *http.Request) {
	snap := s.appConfig()
	cfg := snap.LLM

	providers := make([]providerInfo, 0, len(cfg.Providers))
	for _, pc := range cfg.Providers {
		pi := providerInfo{
			Name:                 pc.Name,
			Type:                 pc.Type,
			Enabled:              pc.APIKey != "" || pc.Type == "ollama",
			APIKeySet:            pc.APIKey != "",
			BaseURL:              pc.BaseURL,
			Organization:         pc.Organization,
			AllowInsecureBaseURL: pc.AllowInsecureBaseURL,
			ServesDecisions:      config.ServesDecisions(pc.Type),
		}
		if pc.Type == "openrouter" {
			r := cfg.OpenRouter.Reasoning
			pi.Reasoning = &r
			pi.Routing = &providerRoutingCfg{
				Order:          cfg.OpenRouter.ProviderOrder,
				AllowFallbacks: cfg.OpenRouter.ProviderAllowFallbacks,
				Sticky:         cfg.OpenRouter.ProviderSticky,
				StickyTTL:      cfg.OpenRouter.ProviderStickyTTL,
			}
		}
		pi.CostLimitSoft = pc.CostLimitSoft
		pi.CostLimitHard = pc.CostLimitHard
		pi.DefaultRatePerKTokens = pc.DefaultRatePerKTokens
		if len(pc.ModelPrices) > 0 {
			pi.ModelPrices = pc.ModelPrices
		}
		providers = append(providers, pi)
	}

	deciders := make([]deciderInfo, 0, len(cfg.Deciders))
	for _, dc := range cfg.Deciders {
		deciders = append(deciders, newDeciderInfo(snap, dc))
	}

	writeJSON(w, http.StatusOK, llmProvidersResponse{
		Deciders:        deciders,
		DefaultProvider: cfg.DefaultProvider,
		DefaultModel:    cfg.DefaultModel,
		CostLimitSoft:   cfg.CostLimitSoft,
		CostLimitHard:   cfg.CostLimitHard,
		Providers:       providers,
	})
}

// providerUpdateInput holds the mutable fields for PATCH /api/v1/llm/providers/{name}.
type providerUpdateInput struct {
	APIKey       *string `json:"api_key,omitempty"`
	BaseURL      *string `json:"base_url,omitempty"`
	Organization *string `json:"organization,omitempty"`
	// AllowInsecureBaseURL permits plain http to a non-loopback host while a key is set.
	AllowInsecureBaseURL *bool                          `json:"allow_insecure_base_url,omitempty"`
	Reasoning            *config.OpenRouterReasoningCfg `json:"reasoning,omitempty"`
	// Routing is a full replace, not a merge: a present routing object carries
	// the complete desired state, so any field it omits is cleared (both
	// in-memory via applyOpenRouterUpdate and in TOML via persistOpenRouterRouting).
	// Callers must send the full snapshot, not a delta.
	Routing               *providerRoutingCfg                `json:"routing,omitempty"`
	CostLimitSoft         *float64                           `json:"cost_limit_soft,omitempty"`
	CostLimitHard         *float64                           `json:"cost_limit_hard,omitempty"`
	DefaultRatePerKTokens *float64                           `json:"default_rate_per_1k_tokens,omitempty"`
	ModelPrices           map[string]config.ModelPriceConfig `json:"model_prices,omitempty"`
}

// handlePatchLLMProvider godoc
// @Summary Update LLM provider
// @Description Updates a provider instance's configuration (API key, base URL, etc.)
// @Tags providers
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param name path string true "Provider name"
// @Param body body providerUpdateInput true "Fields to update"
// @Success 200 {object} map[string]any "status, and restart_required when the change is saved but not live"
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /llm/providers/{name} [patch]
func (s *Server) handlePatchLLMProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	pc := s.findProviderInstance(name)
	if pc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "unknown provider: " + name,
		})
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reading body: " + err.Error()})
		return
	}

	var input providerUpdateInput
	if err := json.Unmarshal(body, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}

	// Detect explicitly null cost fields (distinct from absent).
	nullCosts := detectNullCostFields(body)

	if msg := validatePatchURL(*pc, &input); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	// Organization is only valid for OpenAI-type providers.
	if input.Organization != nil && pc.Type != "openai" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "organization is only supported for openai-type providers",
		})
		return
	}

	// Reasoning and routing are only valid for OpenRouter-type providers.
	if msg := validateOpenRouterUpdate(&input, pc.Type); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	if msg := validateCostFields(input.CostLimitSoft, input.CostLimitHard, input.DefaultRatePerKTokens); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}

	// Apply to in-memory config and persist.
	updated := s.applyLLMProviderUpdate(name, &input, nullCosts)
	s.persistLLMProvider(name, &input, nullCosts)
	live := s.applyProviderLive(name, updated)

	writeJSON(w, http.StatusOK, map[string]any{"status": "updated", "restart_required": !live})
}

// validateOpenRouterUpdate checks the OpenRouter-only fields (reasoning,
// routing) of a provider update. Returns an error message, or "" if valid.
func validateOpenRouterUpdate(input *providerUpdateInput, providerType string) string {
	if input.Reasoning != nil {
		if providerType != "openrouter" {
			return "reasoning is only supported for openrouter-type providers"
		}
		if err := config.ValidateOpenRouterReasoning(input.Reasoning); err != nil {
			return "invalid reasoning config: " + err.Error()
		}
	}
	if input.Routing != nil {
		if providerType != "openrouter" {
			return "routing is only supported for openrouter-type providers"
		}
		if ttl := input.Routing.StickyTTL; ttl != "" {
			if d, err := time.ParseDuration(ttl); err != nil || d < 0 {
				return `invalid routing config: sticky_ttl must be a non-negative duration (e.g. "1h")`
			}
		}
	}
	return ""
}

// findProviderInstance returns the named provider from the current config
// snapshot, or nil. The returned pointer aims into an immutable snapshot and
// must only be read; mutations go through Holder.Update.
func (s *Server) findProviderInstance(name string) *config.ProviderInstanceConfig {
	return findProviderIn(s.appConfig(), name)
}

// findProviderIn returns the named provider within cfg, or nil.
func findProviderIn(cfg *config.Config, name string) *config.ProviderInstanceConfig {
	if cfg == nil {
		return nil
	}
	for i := range cfg.LLM.Providers {
		if cfg.LLM.Providers[i].Name == name {
			return &cfg.LLM.Providers[i]
		}
	}
	return nil
}

// applyLLMProviderUpdate writes the update into a fresh snapshot, syncs the
// cost tracker, and returns the snapshot.
func (s *Server) applyLLMProviderUpdate(name string, input *providerUpdateInput, nulls nullCostFields) *config.Config {
	var soft, hard *float64
	updated := s.deps.Config.Update(func(c *config.Config) {
		pc := findProviderIn(c, name)
		if pc == nil {
			return
		}
		applyProviderFields(c, pc, input, nulls)
		soft, hard = pc.CostLimitSoft, pc.CostLimitHard
	})
	s.syncProviderCostTracker(name, soft, hard)
	return updated
}

// applyProviderFields writes a provider update into cfg, including the legacy
// single-slot mirrors that older read paths still consult.
func applyProviderFields(c *config.Config, pc *config.ProviderInstanceConfig, input *providerUpdateInput, nulls nullCostFields) {
	if input.APIKey != nil {
		pc.APIKey = *input.APIKey
	}
	if input.BaseURL != nil {
		pc.BaseURL = *input.BaseURL
	}
	if input.Organization != nil {
		pc.Organization = *input.Organization
	}
	if input.AllowInsecureBaseURL != nil {
		pc.AllowInsecureBaseURL = *input.AllowInsecureBaseURL
	}

	if pc.Type == "openrouter" {
		applyOpenRouterUpdate(c, input)
	}

	if nulls.Soft {
		pc.CostLimitSoft = nil
	} else if input.CostLimitSoft != nil {
		pc.CostLimitSoft = input.CostLimitSoft
	}
	if nulls.Hard {
		pc.CostLimitHard = nil
	} else if input.CostLimitHard != nil {
		pc.CostLimitHard = input.CostLimitHard
	}
	if nulls.Rate {
		pc.DefaultRatePerKTokens = nil
	} else if input.DefaultRatePerKTokens != nil {
		pc.DefaultRatePerKTokens = input.DefaultRatePerKTokens
	}
	if input.ModelPrices != nil {
		pc.ModelPrices = input.ModelPrices
	}

	// Keep legacy structs in sync for backward compat.
	syncLegacyProviderConfig(c, pc)
}

// applyOpenRouterUpdate applies reasoning and routing config (both under
// [llm.openrouter]) from a provider update. Caller ensures the provider is
// OpenRouter-typed.
func applyOpenRouterUpdate(c *config.Config, input *providerUpdateInput) {
	if input.Reasoning != nil {
		c.LLM.OpenRouter.Reasoning = *input.Reasoning
	}
	if input.Routing != nil {
		or := &c.LLM.OpenRouter
		or.ProviderOrder = input.Routing.Order
		or.ProviderAllowFallbacks = input.Routing.AllowFallbacks
		or.ProviderSticky = input.Routing.Sticky
		or.ProviderStickyTTL = input.Routing.StickyTTL
	}
}

// syncLegacyProviderConfig mirrors changes from a ProviderInstanceConfig back
// to the old-style config struct fields so existing code paths that read the
// legacy fields stay correct.
func syncLegacyProviderConfig(c *config.Config, pc *config.ProviderInstanceConfig) {
	switch pc.Name {
	case "anthropic":
		c.LLM.Anthropic.APIKey = pc.APIKey
		c.LLM.Anthropic.BaseURL = pc.BaseURL
		c.LLM.Anthropic.AllowInsecureBaseURL = pc.AllowInsecureBaseURL
	case "openrouter":
		c.LLM.OpenRouter.APIKey = pc.APIKey
	case "openai":
		c.LLM.OpenAI.APIKey = pc.APIKey
		c.LLM.OpenAI.BaseURL = pc.BaseURL
		c.LLM.OpenAI.Organization = pc.Organization
		c.LLM.OpenAI.AllowInsecureBaseURL = pc.AllowInsecureBaseURL
	case "ollama":
		c.LLM.Ollama.BaseURL = pc.BaseURL
	}
}

func (s *Server) persistLLMProvider(name string, input *providerUpdateInput, nulls nullCostFields) {
	if s.deps.ConfigPath == "" {
		return
	}

	changes := make(map[string]any)
	if input.APIKey != nil {
		changes["api_key"] = *input.APIKey
	}
	if input.BaseURL != nil {
		changes["base_url"] = *input.BaseURL
	}
	if input.Organization != nil {
		changes["organization"] = *input.Organization
	}
	if input.AllowInsecureBaseURL != nil {
		changes["allow_insecure_base_url"] = nil
		if *input.AllowInsecureBaseURL {
			changes["allow_insecure_base_url"] = true
		}
	}
	for k, v := range costPersistChanges(input.CostLimitSoft, input.CostLimitHard, input.DefaultRatePerKTokens, input.ModelPrices, nulls) {
		changes[k] = v
	}

	if len(changes) > 0 {
		if err := config.UpdateLLMProviderInstanceConfig(s.deps.ConfigPath, name, changes); err != nil {
			s.logger.Warn("failed to persist LLM provider config", "provider", name, "error", err)
		}
	}

	// Reasoning and routing config live under [llm.openrouter], not in
	// [[llm.providers]].
	s.persistOpenRouterReasoning(input)
	s.persistOpenRouterRouting(input)
}

// persistOpenRouterReasoning writes reasoning config to [llm.openrouter.reasoning].
func (s *Server) persistOpenRouterReasoning(input *providerUpdateInput) {
	if input.Reasoning == nil {
		return
	}
	r := make(map[string]any)
	if input.Reasoning.Enabled != nil {
		r["enabled"] = *input.Reasoning.Enabled
	}
	if input.Reasoning.Effort != "" {
		r["effort"] = input.Reasoning.Effort
	}
	if input.Reasoning.MaxTokens > 0 {
		r["max_tokens"] = input.Reasoning.MaxTokens
	}
	if input.Reasoning.Exclude != nil {
		r["exclude"] = *input.Reasoning.Exclude
	}
	if err := config.UpdateLLMProviderConfig(s.deps.ConfigPath, "openrouter", map[string]any{"reasoning": r}); err != nil {
		s.logger.Warn("failed to persist OpenRouter reasoning config", "error", err)
	}
}

// persistOpenRouterRouting writes routing config (flat keys) to [llm.openrouter].
// It mirrors applyOpenRouterUpdate's full replace: a routing PATCH carries the
// complete desired state, so a zero-value field is persisted as a deletion
// (nil) rather than skipped. Skipping would leave a stale TOML value that
// diverges from the in-memory config and resurrects on restart.
func (s *Server) persistOpenRouterRouting(input *providerUpdateInput) {
	if input.Routing == nil {
		return
	}
	// Default every key to nil (delete); set the ones the PATCH provides.
	r := map[string]any{
		"provider_order":           nil,
		"provider_sticky_ttl":      nil,
		"provider_allow_fallbacks": nil,
		"provider_sticky":          nil,
	}
	if len(input.Routing.Order) > 0 {
		r["provider_order"] = input.Routing.Order
	}
	if input.Routing.StickyTTL != "" {
		r["provider_sticky_ttl"] = input.Routing.StickyTTL
	}
	if input.Routing.AllowFallbacks != nil {
		r["provider_allow_fallbacks"] = *input.Routing.AllowFallbacks
	}
	if input.Routing.Sticky != nil {
		r["provider_sticky"] = *input.Routing.Sticky
	}
	if err := config.UpdateLLMProviderConfig(s.deps.ConfigPath, "openrouter", r); err != nil {
		s.logger.Warn("failed to persist OpenRouter routing config", "error", err)
	}
}

// llmConfigUpdateInput holds the mutable fields for PATCH /api/v1/llm/config.
type llmConfigUpdateInput struct {
	DefaultProvider *string  `json:"default_provider,omitempty"`
	DefaultModel    *string  `json:"default_model,omitempty"`
	CostLimitSoft   *float64 `json:"cost_limit_soft,omitempty"`
	CostLimitHard   *float64 `json:"cost_limit_hard,omitempty"`
}

// handlePatchLLMConfig godoc
// @Summary Update global LLM configuration
// @Description Updates default provider, model, and cost limits. Syncs limits to live CostTracker.
// @Tags providers
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body llmConfigUpdateInput true "Fields to update"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Router /llm/config [patch]
func (s *Server) handlePatchLLMConfig(w http.ResponseWriter, r *http.Request) {
	var input llmConfigUpdateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}

	if input.DefaultProvider != nil && *input.DefaultProvider != "" {
		if !s.appConfig().LLM.HasProvider(*input.DefaultProvider) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid default_provider: " + *input.DefaultProvider + " is not a configured provider",
			})
			return
		}
	}

	if input.CostLimitSoft != nil && *input.CostLimitSoft < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cost_limit_soft must be >= 0"})
		return
	}
	if input.CostLimitHard != nil && *input.CostLimitHard < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cost_limit_hard must be >= 0"})
		return
	}

	// Apply to in-memory config.
	updated := s.applyLLMConfigUpdate(&input)

	// Sync the live CostTracker so new sessions use updated limits.
	if updated != nil && (input.CostLimitSoft != nil || input.CostLimitHard != nil) {
		w.Header().Set("Deprecation", "true")
		w.Header().Set("Sunset", "2026-08-01")
		s.deps.CostTracker.SetDefaultLimits(llm.SessionLimits{
			Soft: updated.LLM.CostLimitSoft,
			Hard: updated.LLM.CostLimitHard,
		})
	}

	// Persist to TOML.
	s.persistLLMConfig(&input)

	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

// applyLLMConfigUpdate writes the global [llm] defaults into a fresh snapshot
// and returns it, or nil when no config is wired.
func (s *Server) applyLLMConfigUpdate(input *llmConfigUpdateInput) *config.Config {
	return s.deps.Config.Update(func(c *config.Config) {
		if input.DefaultProvider != nil {
			c.LLM.DefaultProvider = *input.DefaultProvider
		}
		if input.DefaultModel != nil {
			c.LLM.DefaultModel = *input.DefaultModel
		}
		if input.CostLimitSoft != nil {
			c.LLM.CostLimitSoft = *input.CostLimitSoft
		}
		if input.CostLimitHard != nil {
			c.LLM.CostLimitHard = *input.CostLimitHard
		}
	})
}

func (s *Server) persistLLMConfig(input *llmConfigUpdateInput) {
	if s.deps.ConfigPath == "" {
		return
	}

	changes := make(map[string]any)
	if input.DefaultProvider != nil {
		changes["default_provider"] = *input.DefaultProvider
	}
	if input.DefaultModel != nil {
		changes["default_model"] = *input.DefaultModel
	}
	if input.CostLimitSoft != nil {
		changes["cost_limit_soft"] = *input.CostLimitSoft
	}
	if input.CostLimitHard != nil {
		changes["cost_limit_hard"] = *input.CostLimitHard
	}
	if len(changes) > 0 {
		if err := config.UpdateLLMConfig(s.deps.ConfigPath, changes); err != nil {
			s.logger.Warn("failed to persist LLM config", "error", err)
		}
	}
}

// ---------------------------------------------------------------------------
// Provider create & delete
// ---------------------------------------------------------------------------

// providerCreateInput holds the fields for POST /api/v1/llm/providers.
type providerCreateInput struct {
	Name                  string                             `json:"name"`
	Type                  string                             `json:"type"`
	APIKey                string                             `json:"api_key,omitempty"`
	BaseURL               string                             `json:"base_url,omitempty"`
	Organization          string                             `json:"organization,omitempty"`
	AllowInsecureBaseURL  bool                               `json:"allow_insecure_base_url,omitempty"`
	CostLimitSoft         *float64                           `json:"cost_limit_soft,omitempty"`
	CostLimitHard         *float64                           `json:"cost_limit_hard,omitempty"`
	DefaultRatePerKTokens *float64                           `json:"default_rate_per_1k_tokens,omitempty"`
	ModelPrices           map[string]config.ModelPriceConfig `json:"model_prices,omitempty"`
}

// providerCreateResponse is the body of a successful POST /api/v1/llm/providers.
type providerCreateResponse struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// Default is true when this was the first provider and became default_provider.
	Default bool `json:"default,omitempty"`
	// RestartRequired is true when the provider is saved but not yet usable.
	RestartRequired bool   `json:"restart_required,omitempty"`
	Warning         string `json:"warning,omitempty"`
}

// handleCreateLLMProvider godoc
// @Summary Create LLM provider
// @Description Creates a new named provider instance, persists it to TOML and makes it usable by agents without a restart. The first provider on a config with no default_provider becomes the default.
// @Tags providers
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body providerCreateInput true "Provider configuration"
// @Success 201 {object} providerCreateResponse
// @Failure 400 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /llm/providers [post]
func (s *Server) handleCreateLLMProvider(w http.ResponseWriter, r *http.Request) {
	if s.deps.ConfigPath == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "config persistence not available",
		})
		return
	}

	var input providerCreateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "invalid JSON: " + err.Error(),
		})
		return
	}

	snap := s.appConfig()
	if status, msg := validateProviderCreate(&input, snap); status != 0 {
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}

	// Persist to TOML — source of truth.
	if err := config.AddLLMProviderToConfig(
		s.deps.ConfigPath, input.Name, input.Type,
		input.APIKey, input.BaseURL, input.Organization, input.AllowInsecureBaseURL,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "persisting provider to config: " + err.Error(),
		})
		return
	}

	makeDefault := s.persistFirstProviderDefault(snap, input.Name)
	costPersistErr := s.persistCreateProviderCosts(input.Name, input.CostLimitSoft, input.CostLimitHard, input.DefaultRatePerKTokens, input.ModelPrices)

	updated := s.deps.Config.Update(func(c *config.Config) {
		c.LLM.Providers = append(c.LLM.Providers, config.ProviderInstanceConfig{
			Name:                  input.Name,
			Type:                  input.Type,
			APIKey:                input.APIKey,
			BaseURL:               input.BaseURL,
			Organization:          input.Organization,
			AllowInsecureBaseURL:  input.AllowInsecureBaseURL,
			CostLimitSoft:         input.CostLimitSoft,
			CostLimitHard:         input.CostLimitHard,
			DefaultRatePerKTokens: input.DefaultRatePerKTokens,
			ModelPrices:           input.ModelPrices,
		})
		if makeDefault {
			c.LLM.DefaultProvider = input.Name
		}
	})
	live := s.applyProviderLive(input.Name, updated)

	if s.deps.Auditor != nil {
		s.deps.Auditor.Emit(r.Context(), audit.Event{
			Category: audit.CategoryConfig,
			Action:   "create_provider",
			Summary:  "Created LLM provider " + input.Name + " (type: " + input.Type + ")",
			Status:   audit.StatusOK,
			Source:   "api",
		})
	}

	resp := providerCreateResponse{Name: input.Name, Status: "created", Default: makeDefault, RestartRequired: !live}
	if costPersistErr != nil {
		resp.Warning = "cost fields not persisted to config: " + costPersistErr.Error()
	}
	writeJSON(w, http.StatusCreated, resp)
}

// validateProviderCreate checks a create body against snap. It returns a zero
// status when the input is valid.
func validateProviderCreate(input *providerCreateInput, snap *config.Config) (int, string) {
	if !config.ValidResourceName(input.Name) {
		return http.StatusBadRequest, "invalid provider name: must be lowercase alphanumeric with hyphens, 1-64 chars"
	}
	if !config.ValidProviderType(input.Type) {
		return http.StatusBadRequest, "invalid provider type: must be one of: anthropic, openai, openrouter, ollama"
	}
	if snap.LLM.HasProvider(input.Name) {
		return http.StatusConflict, "provider already exists: " + input.Name
	}
	if msg := validateProviderURL(config.ProviderInstanceConfig{
		APIKey: input.APIKey, BaseURL: input.BaseURL, AllowInsecureBaseURL: input.AllowInsecureBaseURL,
	}); msg != "" {
		return http.StatusBadRequest, msg
	}
	if input.Organization != "" && input.Type != "openai" {
		return http.StatusBadRequest, "organization is only supported for openai-type providers"
	}
	if msg := validateCostFields(input.CostLimitSoft, input.CostLimitHard, input.DefaultRatePerKTokens); msg != "" {
		return http.StatusBadRequest, msg
	}
	return 0, ""
}

// persistFirstProviderDefault makes name the default provider when snap has
// none, which is the case on a blank first-run config. It reports whether the
// default was written.
func (s *Server) persistFirstProviderDefault(snap *config.Config, name string) bool {
	if snap.LLM.DefaultProvider != "" {
		return false
	}
	if err := config.UpdateLLMConfig(s.deps.ConfigPath, map[string]any{"default_provider": name}); err != nil {
		s.logger.Warn("failed to persist first provider as default", "provider", name, "error", err)
		return false
	}
	return true
}

// handleDeleteLLMProvider godoc
// @Summary Delete LLM provider
// @Description Removes a provider instance. Rejected with 409 and a used_by list while default_provider, a fallback rule, a decider, the eval judge, or an agent's llm_provider, reviewer_provider or fallback rule names it.
// @Tags providers
// @Produce json
// @Security BearerAuth
// @Param name path string true "Provider name"
// @Success 204 "No Content"
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]any
// @Router /llm/providers/{name} [delete]
func (s *Server) handleDeleteLLMProvider(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing provider name"})
		return
	}
	if s.deps.ConfigPath == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "config persistence not available",
		})
		return
	}

	// One snapshot for both preconditions: a reload between them would let the
	// provider pass the existence check and be judged against another config's
	// references.
	snap := s.appConfig()
	if !snap.LLM.HasProvider(name) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "provider not found: " + name,
		})
		return
	}

	if refs := config.ProviderReferrers(snap, name); len(refs) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "provider is in use by " + strings.Join(refs, ", "),
			"used_by": refs,
		})
		return
	}

	// Persist removal to TOML — source of truth.
	if err := config.RemoveLLMProviderFromConfig(s.deps.ConfigPath, name); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "removing provider from config: " + err.Error(),
		})
		return
	}

	// Remove from in-memory config.
	s.deps.Config.Update(func(c *config.Config) {
		for i := range c.LLM.Providers {
			if c.LLM.Providers[i].Name == name {
				c.LLM.Providers = append(c.LLM.Providers[:i], c.LLM.Providers[i+1:]...)
				break
			}
		}
	})
	// Safe while live: the reference check above means no agent routes to it.
	if s.deps.Providers != nil {
		s.deps.Providers.Remove(name)
	}

	if s.deps.Auditor != nil {
		s.deps.Auditor.Emit(r.Context(), audit.Event{
			Category: audit.CategoryConfig,
			Action:   "delete_provider",
			Summary:  "Deleted LLM provider " + name,
			Status:   audit.StatusOK,
			Source:   "api",
		})
	}

	w.WriteHeader(http.StatusNoContent)
}
