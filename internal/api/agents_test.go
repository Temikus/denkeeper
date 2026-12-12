package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/approval"
	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/security"
	"github.com/Temikus/denkeeper/internal/skill"
)

func TestAgentConfigUpdate_SessionTier(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"session_tier": "autonomous"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Verify tier changed on the engine.
	e := deps.Dispatcher.Agent("default")
	if e.PermissionTier() != "autonomous" {
		t.Errorf("permission tier = %q, want autonomous", e.PermissionTier())
	}
}

func TestAgentConfigUpdate_LLMModel(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"llm_model": "new-model-v2"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	e := deps.Dispatcher.Agent("default")
	if e.ModelName() != "new-model-v2" {
		t.Errorf("model = %q, want new-model-v2", e.ModelName())
	}
}

func TestAgentConfigUpdate_LLMProvider(t *testing.T) {
	cfg := testConfig(allScopesKey())

	// Build deps with two registered providers.
	logger := testLogger()
	mem, _ := agent.NewInMemoryStore()
	costTracker := llm.NewCostTracker(llm.SessionLimits{Hard: 1.0}, nil)
	perms, _ := security.NewPermissionEngine("supervised")
	router := llm.NewRouter("mock", "test-model", costTracker)
	router.RegisterProvider(&namedMockProvider{
		name:     "mock",
		response: &llm.ChatResponse{Content: "mock reply", TokensUsed: llm.TokenUsage{Total: 1}},
	})
	router.RegisterProvider(&namedMockProvider{
		name:     "other",
		response: &llm.ChatResponse{Content: "other reply", TokensUsed: llm.TokenUsage{Total: 1}},
	})
	approvalStore, _ := approval.NewInMemoryStore()
	approvalMgr := approval.NewManager(approvalStore, logger)
	e := agent.NewEngine("default", router, mem, nil, perms, nil, "test", []skill.Skill{}, nil, approvalMgr, logger)
	dispatcher := agent.NewDispatcher(
		map[string]*agent.Engine{"default": e},
		[]agent.Binding{{Pattern: "telegram", AgentName: "default"}},
		nil, logger,
	)
	deps := Deps{
		Dispatcher:  dispatcher,
		CostTracker: costTracker,
		Memory:      mem,
		Config:      config.NewHolder(&config.Config{Agents: []config.AgentInstanceConfig{{Name: "default"}}}),
	}

	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"llm_provider": "other"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	if e.ProviderName() != "other" {
		t.Errorf("provider = %q, want other", e.ProviderName())
	}
}

func TestAgentConfigUpdate_LLMProvider_Unknown(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"llm_provider": "nonexistent"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_SupervisorMaxArgsBytes(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"supervisor_max_args_bytes": 32768})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := deps.Dispatcher.Agent("default").SupervisorMaxArgsBytes(); got != 32768 {
		t.Errorf("engine SupervisorMaxArgsBytes = %d, want 32768", got)
	}
	if got := deps.Config.Get().Agents[0].SupervisorMaxArgsBytes; got != 32768 {
		t.Errorf("config SupervisorMaxArgsBytes = %d, want 32768", got)
	}
}

func TestAgentConfigUpdate_NegativeSupervisorMaxArgsBytes(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"supervisor_max_args_bytes": -1})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_InvalidTier(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"session_tier": "superuser"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_NotFound(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"session_tier": "autonomous"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/nonexistent", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestAgentConfigUpdate_WrongScope(t *testing.T) {
	cfg := testConfig(config.APIKeyConfig{
		Name:   "readonly",
		Key:    "dk-test-key",
		Scopes: []string{"agents:read"},
	})
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"session_tier": "autonomous"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

func TestAgentConfigUpdate_BrowserURLAllowlist(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"browser_url_allowlist": []string{"example.com", "*.trusted.io"}})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Verify in-memory config updated.
	got := deps.Config.Get().Agents[0].BrowserURLAllowlist
	if len(got) != 2 || got[0] != "example.com" || got[1] != "*.trusted.io" {
		t.Errorf("browser_url_allowlist = %v, want [example.com *.trusted.io]", got)
	}
}

func TestAgentConfigUpdate_Description(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"description": "Updated description"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	// Verify in-memory config updated.
	if deps.Config.Get().Agents[0].Description != "Updated description" {
		t.Errorf("description = %q, want 'Updated description'", deps.Config.Get().Agents[0].Description)
	}
}

// namedMockProvider is a mock LLM provider with a configurable name.
type namedMockProvider struct {
	name     string
	response *llm.ChatResponse
}

func (m *namedMockProvider) Name() string { return m.name }
func (m *namedMockProvider) ChatCompletion(_ context.Context, _ llm.ChatRequest) (*llm.ChatResponse, error) {
	return m.response, nil
}
func (m *namedMockProvider) HealthCheck(_ context.Context) error { return nil }

// testDepsWithAgent creates test deps with a named non-default agent alongside default.
func testDepsWithAgent(name string) Deps {
	logger := testLogger()
	mem, _ := agent.NewInMemoryStore()
	costTracker := llm.NewCostTracker(llm.SessionLimits{Hard: 1.0}, nil)

	mkEngine := func(n string) *agent.Engine {
		perms, _ := security.NewPermissionEngine("supervised")
		router := llm.NewRouter("mock", "test-model", costTracker)
		router.RegisterProvider(&mockProvider{
			response: &llm.ChatResponse{
				Content:      "Hello from mock!",
				TokensUsed:   llm.TokenUsage{Prompt: 10, Completion: 5, Total: 15},
				Model:        "test-model",
				FinishReason: "stop",
			},
		})
		approvalStore, _ := approval.NewInMemoryStore()
		approvalMgr := approval.NewManager(approvalStore, logger)
		return agent.NewEngine(n, router, mem, nil, perms, nil, "test", []skill.Skill{}, nil, approvalMgr, logger)
	}

	dispatcher := agent.NewDispatcher(
		map[string]*agent.Engine{"default": mkEngine("default"), name: mkEngine(name)},
		[]agent.Binding{{Pattern: "telegram", AgentName: "default"}},
		nil,
		logger,
	)

	return Deps{
		Dispatcher:  dispatcher,
		Scheduler:   scheduler.New(logger, nil),
		CostTracker: costTracker,
		Memory:      mem,
		Config: config.NewHolder(&config.Config{
			Agents: []config.AgentInstanceConfig{
				{Name: "default", Adapters: []string{"telegram"}},
				{Name: name},
			},
		}),
	}
}

func TestAgentConfigUpdate_Rename(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDepsWithAgent("alice")
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"name": "bob"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/alice", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Old name gone, new name exists.
	if deps.Dispatcher.Agent("alice") != nil {
		t.Error("agent 'alice' should no longer exist")
	}
	e := deps.Dispatcher.Agent("bob")
	if e == nil {
		t.Fatal("agent 'bob' should exist after rename")
	}
	if e.Name() != "bob" {
		t.Errorf("engine name = %q, want 'bob'", e.Name())
	}

	// In-memory config updated.
	found := false
	for _, ac := range deps.Config.Get().Agents {
		if ac.Name == "bob" {
			found = true
		}
		if ac.Name == "alice" {
			t.Error("in-memory config still has 'alice'")
		}
	}
	if !found {
		t.Error("in-memory config missing 'bob'")
	}
}

func TestAgentConfigUpdate_RenameDefault(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"name": "custom"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestAgentConfigUpdate_RenameDuplicate(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDepsWithAgent("alice")
	srv := New(cfg, deps, testLogger())

	// Try to rename alice to default (which already exists).
	body, _ := json.Marshal(map[string]any{"name": "default"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/alice", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want %d; body: %s", rec.Code, http.StatusConflict, rec.Body.String())
	}
}

func TestAgentConfigUpdate_RenameInvalidName(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDepsWithAgent("alice")
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"name": "INVALID NAME!"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/alice", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d; body: %s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestAgentConfigUpdate_Fallbacks_Valid(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	rules := []map[string]any{
		{"trigger": "rate_limit", "action": "wait_and_retry", "max_retries": 3, "backoff": "exponential"},
		{"trigger": "error", "action": "switch_provider", "provider": "ollama", "model": "llama3"},
	}
	body, _ := json.Marshal(map[string]any{"fallbacks": rules})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Verify in-memory config updated.
	got := deps.Config.Get().Agents[0].Fallbacks
	if len(got) != 2 {
		t.Fatalf("fallbacks len = %d, want 2", len(got))
	}
	if got[0].Trigger != "rate_limit" || got[0].Action != "wait_and_retry" || got[0].MaxRetries != 3 {
		t.Errorf("fallback[0] = %+v, unexpected", got[0])
	}
	if got[1].Trigger != "error" || got[1].Provider != "ollama" {
		t.Errorf("fallback[1] = %+v, unexpected", got[1])
	}
}

func TestAgentConfigUpdate_Fallbacks_InvalidTrigger(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	rules := []map[string]any{
		{"trigger": "invalid", "action": "wait_and_retry", "max_retries": 1},
	}
	body, _ := json.Marshal(map[string]any{"fallbacks": rules})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_Fallbacks_MissingProvider(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	rules := []map[string]any{
		{"trigger": "error", "action": "switch_provider"},
	}
	body, _ := json.Marshal(map[string]any{"fallbacks": rules})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_Fallbacks_EmptyClears(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	deps.Config.Get().Agents[0].Fallbacks = []config.FallbackConfig{
		{Trigger: "error", Action: "wait_and_retry", MaxRetries: 1},
	}
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"fallbacks": []any{}})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	if len(deps.Config.Get().Agents[0].Fallbacks) != 0 {
		t.Errorf("fallbacks should be empty, got %d", len(deps.Config.Get().Agents[0].Fallbacks))
	}
}

func TestAgentDetail_IncludesFallbacks(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	deps.Config.Get().Agents[0].Fallbacks = []config.FallbackConfig{
		{Trigger: "rate_limit", Action: "wait_and_retry", MaxRetries: 3, Backoff: "exponential"},
	}
	srv := New(cfg, deps, testLogger())

	req := authedRequest(http.MethodGet, "/api/v1/agents/default")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	fb, ok := resp["fallbacks"].([]any)
	if !ok {
		t.Fatalf("fallbacks field missing or wrong type: %v", resp["fallbacks"])
	}
	if len(fb) != 1 {
		t.Errorf("fallbacks len = %d, want 1", len(fb))
	}
}

func TestAgentConfigUpdate_MaxToolRounds(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"max_tool_rounds": 25})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	// Verify runtime value changed on the engine.
	e := deps.Dispatcher.Agent("default")
	if e.MaxToolRounds() != 25 {
		t.Errorf("max_tool_rounds = %d, want 25", e.MaxToolRounds())
	}

	// Verify in-memory config updated.
	var found bool
	for _, ac := range deps.Config.Get().Agents {
		if ac.Name == "default" {
			found = true
			if ac.MaxToolRounds != 25 {
				t.Errorf("config max_tool_rounds = %d, want 25", ac.MaxToolRounds)
			}
			break
		}
	}
	if !found {
		t.Fatal("agent 'default' not found in config")
	}
}

func TestAgentConfigUpdate_MaxToolRounds_Zero(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"max_tool_rounds": 0})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_MaxToolRounds_Negative(t *testing.T) {
	cfg := testConfig(allScopesKey())
	srv := New(cfg, testDeps(), testLogger())

	body, _ := json.Marshal(map[string]any{"max_tool_rounds": -1})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/default", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestAgentConfigUpdate_MaxOutputTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "denkeeper.toml")
	if err := os.WriteFile(path, []byte("[[agents]]\nname = \"default\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := testDeps()
	deps.ConfigPath = path
	srv := New(testConfig(allScopesKey()), deps, testLogger())

	rec := patchAgent(t, srv, map[string]any{"max_output_tokens": 16384})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := deps.Dispatcher.Agent("default").MaxOutputTokens(); got != 16384 {
		t.Errorf("engine max_output_tokens = %d, want 16384", got)
	}
	for _, ac := range deps.Config.Get().Agents {
		if ac.Name == "default" && ac.MaxOutputTokens != 16384 {
			t.Errorf("in-memory max_output_tokens = %d, want 16384", ac.MaxOutputTokens)
		}
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), "max_output_tokens = 16384") {
		t.Errorf("TOML not persisted:\n%s", saved)
	}
}

func TestAgentConfigUpdate_MaxOutputTokens_ZeroInheritsGlobal(t *testing.T) {
	deps := testDeps()
	deps.Config.Update(func(c *config.Config) { c.LLM.MaxOutputTokens = 8192 })
	srv := New(testConfig(allScopesKey()), deps, testLogger())
	deps.Dispatcher.Agent("default").SetMaxOutputTokens(16384)

	rec := patchAgent(t, srv, map[string]any{"max_output_tokens": 0})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := deps.Dispatcher.Agent("default").MaxOutputTokens(); got != 8192 {
		t.Errorf("engine max_output_tokens = %d, want global 8192", got)
	}
}

func TestAgentConfigUpdate_MaxOutputTokens_Negative(t *testing.T) {
	srv := New(testConfig(allScopesKey()), testDeps(), testLogger())

	rec := patchAgent(t, srv, map[string]any{"max_output_tokens": -1})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestAgentDetail_IncludesMaxOutputTokens(t *testing.T) {
	deps := testDeps()
	deps.Config.Update(func(c *config.Config) {
		for i := range c.Agents {
			if c.Agents[i].Name == "default" {
				c.Agents[i].MaxOutputTokens = 16384
			}
		}
	})
	deps.Dispatcher.Agent("default").SetMaxOutputTokens(16384)
	srv := New(testConfig(allScopesKey()), deps, testLogger())

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/default", nil)
	req.Header.Set("Authorization", "Bearer dk-test-key")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["max_output_tokens"] != float64(16384) {
		t.Errorf("max_output_tokens = %v, want 16384", resp["max_output_tokens"])
	}
	if resp["effective_max_output_tokens"] != float64(16384) {
		t.Errorf("effective_max_output_tokens = %v, want 16384", resp["effective_max_output_tokens"])
	}
}

func TestAgentDetail_IncludesMaxToolRounds(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	req := authedRequest(http.MethodGet, "/api/v1/agents/default")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	mtr, ok := resp["max_tool_rounds"].(float64)
	if !ok {
		t.Fatalf("max_tool_rounds field missing or wrong type: %v", resp["max_tool_rounds"])
	}
	if int(mtr) != 50 {
		t.Errorf("max_tool_rounds = %d, want 50 (default)", int(mtr))
	}
}

func TestAgentDetail_FallbacksEmptyNotNull(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	req := authedRequest(http.MethodGet, "/api/v1/agents/default")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	fb, ok := resp["fallbacks"].([]any)
	if !ok {
		t.Fatalf("fallbacks should be an array, got %T", resp["fallbacks"])
	}
	if len(fb) != 0 {
		t.Errorf("fallbacks should be empty, got %d", len(fb))
	}
}

func TestAgentDetail_IncludesSupervisorConfig(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	deps.Config.Get().Agents[0].Supervisor = "guard"
	deps.Config.Get().Agents[0].SupervisorTimeout = "10s"
	deps.Config.Get().Agents[0].SupervisorContextMessages = 3
	deps.Config.Get().Agents[0].SupervisorMaxArgsBytes = 32768
	srv := New(cfg, deps, testLogger())

	req := authedRequest(http.MethodGet, "/api/v1/agents/default")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["supervisor"] != "guard" {
		t.Errorf("supervisor = %v, want guard", resp["supervisor"])
	}
	if resp["supervisor_timeout"] != "10s" {
		t.Errorf("supervisor_timeout = %v, want 10s", resp["supervisor_timeout"])
	}
	cm, ok := resp["supervisor_context_messages"].(float64)
	if !ok {
		t.Fatalf("supervisor_context_messages missing or wrong type: %v", resp["supervisor_context_messages"])
	}
	if int(cm) != 3 {
		t.Errorf("supervisor_context_messages = %d, want 3", int(cm))
	}
	if resp["supervisor_max_args_bytes"] != float64(32768) {
		t.Errorf("supervisor_max_args_bytes = %v, want 32768", resp["supervisor_max_args_bytes"])
	}
}

func TestAgentDetail_OmitsSupervisorFieldsWhenUnset(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDeps()
	srv := New(cfg, deps, testLogger())

	req := authedRequest(http.MethodGet, "/api/v1/agents/default")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var resp map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, present := resp["supervisor"]; present {
		t.Errorf("supervisor should be absent when unset, got %v", resp["supervisor"])
	}
	if _, present := resp["supervisor_timeout"]; present {
		t.Errorf("supervisor_timeout should be absent when unset, got %v", resp["supervisor_timeout"])
	}
	if _, present := resp["supervisor_context_messages"]; present {
		t.Errorf("supervisor_context_messages should be absent when unset, got %v", resp["supervisor_context_messages"])
	}
	if _, present := resp["supervisor_max_args_bytes"]; present {
		t.Errorf("supervisor_max_args_bytes should be absent when unset, got %v", resp["supervisor_max_args_bytes"])
	}
}

// A schedule's job captures its agent, so a rename must re-register it under
// the new name; otherwise the renamed agent's scheduled skills read as ambient.
func TestAgentConfigUpdate_RenameMovesSchedules(t *testing.T) {
	cfg := testConfig(allScopesKey())
	deps := testDepsWithAgent("alice")
	if err := deps.Scheduler.Register(scheduler.Config{
		Name: "alice-weekly", Type: string(scheduler.ScheduleTypeAgent),
		Agent: "alice", Schedule: "@weekly", Skill: "review", Headless: true, Enabled: false,
	}, func(scheduler.Entry) {}); err != nil {
		t.Fatalf("registering schedule: %v", err)
	}
	srv := New(cfg, deps, testLogger())

	body, _ := json.Marshal(map[string]any{"name": "bob"})
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/agents/alice", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer dk-test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}

	entry, ok := deps.Scheduler.GetEntry("alice-weekly")
	if !ok {
		t.Fatal("schedule lost during rename")
	}
	if entry.Agent != "bob" || entry.Skill != "review" || entry.Enabled || !entry.Headless {
		t.Errorf("entry = agent %q skill %q enabled %v headless %v, want bob/review/false/true",
			entry.Agent, entry.Skill, entry.Enabled, entry.Headless)
	}
}
