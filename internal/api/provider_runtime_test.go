package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Temikus/denkeeper/internal/config"
)

// fakeProviderRuntime records what the handlers push to the live set.
type fakeProviderRuntime struct {
	mu      sync.Mutex
	applied []config.ProviderInstanceConfig
	removed []string
}

func (f *fakeProviderRuntime) Apply(pc config.ProviderInstanceConfig, _ *config.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, pc)
	return nil
}

func (f *fakeProviderRuntime) Remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, name)
}

// providerTestServer returns a server over cfg with a real TOML file holding
// toml, so the handlers' persist-then-update path runs end to end.
func providerTestServer(t *testing.T, cfg *config.Config, toml string, rt ProviderRuntime) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "denkeeper.toml")
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Server{
		cfg:    cfg.API,
		deps:   Deps{Config: config.NewHolder(cfg), ConfigPath: path, Providers: rt},
		logger: testLogger(),
	}, path
}

func createProvider(t *testing.T, s *Server, body string) providerCreateResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleCreateLLMProvider(rec, httptest.NewRequest(http.MethodPost, "/api/v1/llm/providers", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: status %d, body %s", rec.Code, rec.Body)
	}
	var resp providerCreateResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestCreateLLMProvider_AppliesLive(t *testing.T) {
	rt := &fakeProviderRuntime{}
	s, _ := providerTestServer(t, &config.Config{}, "", rt)

	resp := createProvider(t, s, `{"name":"anthropic","type":"anthropic","api_key":"sk-ant-x"}`)

	if resp.RestartRequired {
		t.Error("restart_required = true, want false when a runtime is wired")
	}
	if len(rt.applied) != 1 || rt.applied[0].Name != "anthropic" || rt.applied[0].APIKey != "sk-ant-x" {
		t.Errorf("applied = %+v, want the new anthropic instance", rt.applied)
	}
}

func TestCreateLLMProvider_FirstProviderBecomesDefault(t *testing.T) {
	s, path := providerTestServer(t, &config.Config{}, "", &fakeProviderRuntime{})

	resp := createProvider(t, s, `{"name":"anthropic","type":"anthropic","api_key":"sk-ant-x"}`)

	if !resp.Default {
		t.Error("default = false, want true for the first provider")
	}
	if got := s.appConfig().LLM.DefaultProvider; got != "anthropic" {
		t.Errorf("in-memory default_provider = %q, want anthropic", got)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `default_provider = 'anthropic'`) && !strings.Contains(string(data), `default_provider = "anthropic"`) {
		t.Errorf("TOML missing default_provider:\n%s", data)
	}
}

func TestCreateLLMProvider_ExistingDefaultKept(t *testing.T) {
	cfg := &config.Config{LLM: config.LLMConfig{
		DefaultProvider: "openrouter",
		Providers:       []config.ProviderInstanceConfig{{Name: "openrouter", Type: "openrouter", APIKey: "k"}},
	}}
	s, _ := providerTestServer(t, cfg, "[llm]\ndefault_provider = \"openrouter\"\n", &fakeProviderRuntime{})

	resp := createProvider(t, s, `{"name":"anthropic","type":"anthropic","api_key":"sk-ant-x"}`)

	if resp.Default || s.appConfig().LLM.DefaultProvider != "openrouter" {
		t.Errorf("default changed to %q (resp.default=%v), want openrouter kept", s.appConfig().LLM.DefaultProvider, resp.Default)
	}
}

func TestCreateLLMProvider_NoRuntime_RestartRequired(t *testing.T) {
	s, _ := providerTestServer(t, &config.Config{}, "", nil)

	resp := createProvider(t, s, `{"name":"anthropic","type":"anthropic","api_key":"sk-ant-x"}`)

	if !resp.RestartRequired {
		t.Error("restart_required = false, want true with no runtime wired")
	}
}

func TestPatchLLMProvider_ReplacesLive(t *testing.T) {
	rt := &fakeProviderRuntime{}
	cfg := &config.Config{LLM: config.LLMConfig{
		Providers: []config.ProviderInstanceConfig{{Name: "anthropic", Type: "anthropic", APIKey: "old"}},
	}}
	toml := "[[llm.providers]]\nname = \"anthropic\"\ntype = \"anthropic\"\napi_key = \"old\"\n"
	s, _ := providerTestServer(t, cfg, toml, rt)

	req := httptest.NewRequest(http.MethodPatch, "/api/v1/llm/providers/anthropic", strings.NewReader(`{"api_key":"new"}`))
	req.SetPathValue("name", "anthropic")
	rec := httptest.NewRecorder()
	s.handlePatchLLMProvider(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if len(rt.applied) != 1 || rt.applied[0].APIKey != "new" {
		t.Errorf("applied = %+v, want the instance rebuilt with the new key", rt.applied)
	}
	if !strings.Contains(rec.Body.String(), `"restart_required":false`) {
		t.Errorf("body = %s, want restart_required false", rec.Body)
	}
}

func TestDeleteLLMProvider_RemovesLive(t *testing.T) {
	rt := &fakeProviderRuntime{}
	cfg := &config.Config{LLM: config.LLMConfig{
		DefaultProvider: "openrouter",
		Providers: []config.ProviderInstanceConfig{
			{Name: "openrouter", Type: "openrouter", APIKey: "k"},
			{Name: "spare", Type: "anthropic", APIKey: "k"},
		},
	}}
	toml := "[llm]\ndefault_provider = \"openrouter\"\n\n" +
		"[[llm.providers]]\nname = \"openrouter\"\ntype = \"openrouter\"\napi_key = \"k\"\n\n" +
		"[[llm.providers]]\nname = \"spare\"\ntype = \"anthropic\"\napi_key = \"k\"\n"
	s, _ := providerTestServer(t, cfg, toml, rt)

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/llm/providers/spare", nil)
	req.SetPathValue("name", "spare")
	rec := httptest.NewRecorder()
	s.handleDeleteLLMProvider(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if len(rt.removed) != 1 || rt.removed[0] != "spare" {
		t.Errorf("removed = %v, want [spare]", rt.removed)
	}
}

func TestCreateLLMProvider_RejectsKeyOverPlainHTTP(t *testing.T) {
	s, path := providerTestServer(t, &config.Config{}, "", &fakeProviderRuntime{})

	rec := httptest.NewRecorder()
	s.handleCreateLLMProvider(rec, httptest.NewRequest(http.MethodPost, "/api/v1/llm/providers",
		strings.NewReader(`{"name":"lan","type":"openai","api_key":"sk-x","base_url":"http://192.168.1.10:8000/v1"}`)))

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "allow_insecure_base_url") {
		t.Fatalf("status %d body %s, want 400 naming the opt-out", rec.Code, rec.Body)
	}
	if data, _ := os.ReadFile(path); len(data) != 0 {
		t.Errorf("rejected provider was written:\n%s", data)
	}
}

func TestCreateLLMProvider_InsecureOptOutPersists(t *testing.T) {
	s, path := providerTestServer(t, &config.Config{}, "", &fakeProviderRuntime{})

	createProvider(t, s, `{"name":"lan","type":"openai","api_key":"sk-x","base_url":"http://192.168.1.10:8000/v1","allow_insecure_base_url":true}`)

	data, _ := os.ReadFile(path)
	cfg, err := config.Parse(append(data, "\n[api]\nenabled = true\n"...))
	if err != nil {
		t.Fatalf("saved config does not load: %v\n%s", err, data)
	}
	if !cfg.LLM.Providers[0].AllowInsecureBaseURL {
		t.Errorf("allow_insecure_base_url not persisted:\n%s", data)
	}
	if !s.findProviderInstance("lan").AllowInsecureBaseURL {
		t.Error("allow_insecure_base_url not set in memory")
	}
	rec := httptest.NewRecorder()
	s.handleGetLLMProviders(rec, httptest.NewRequest(http.MethodGet, "/api/v1/llm/providers", nil))
	if !strings.Contains(rec.Body.String(), `"allow_insecure_base_url":true`) {
		t.Errorf("GET llm/providers omits the opt-out: %s", rec.Body)
	}
}

func patchProvider(t *testing.T, s *Server, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/llm/providers/"+name, strings.NewReader(body))
	req.SetPathValue("name", name)
	rec := httptest.NewRecorder()
	s.handlePatchLLMProvider(rec, req)
	return rec
}

func TestPatchLLMProvider_InsecureURLRule(t *testing.T) {
	// An http provider saved before the rule: editing other fields keeps working,
	// while touching the key or URL needs https or the opt-out.
	lan := config.ProviderInstanceConfig{Name: "lan", Type: "openai", APIKey: "sk-x", BaseURL: "http://192.168.1.10:8000/v1"}
	cfg := &config.Config{LLM: config.LLMConfig{Providers: []config.ProviderInstanceConfig{lan}}}
	toml := "[[llm.providers]]\nname = \"lan\"\ntype = \"openai\"\napi_key = \"sk-x\"\nbase_url = \"http://192.168.1.10:8000/v1\"\n"
	s, path := providerTestServer(t, cfg, toml, &fakeProviderRuntime{})

	if rec := patchProvider(t, s, "lan", `{"organization":"org-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("organization-only patch: status %d body %s, want 200", rec.Code, rec.Body)
	}
	before, _ := os.ReadFile(path)
	if rec := patchProvider(t, s, "lan", `{"api_key":"sk-new"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("key patch over http: status %d, want 400", rec.Code)
	}
	if got := s.findProviderInstance("lan").APIKey; got != "sk-x" {
		t.Errorf("rejected patch changed the in-memory key to %q", got)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("rejected patch rewrote TOML:\n%s", after)
	}
	if rec := patchProvider(t, s, "lan", `{"allow_insecure_base_url":true}`); rec.Code != http.StatusOK {
		t.Fatalf("opt-out patch: status %d body %s, want 200", rec.Code, rec.Body)
	}
	if rec := patchProvider(t, s, "lan", `{"api_key":"sk-new"}`); rec.Code != http.StatusOK {
		t.Fatalf("key patch after opt-out: status %d body %s, want 200", rec.Code, rec.Body)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "allow_insecure_base_url = true") {
		t.Errorf("opt-out not persisted:\n%s", data)
	}
}

func TestPatchLLMProvider_RejectsMoveToPlainHTTP(t *testing.T) {
	cfg := &config.Config{LLM: config.LLMConfig{
		Providers: []config.ProviderInstanceConfig{{Name: "gw", Type: "openai", APIKey: "sk-x", BaseURL: "https://gw.example.com/v1"}},
	}}
	toml := "[[llm.providers]]\nname = \"gw\"\ntype = \"openai\"\napi_key = \"sk-x\"\nbase_url = \"https://gw.example.com/v1\"\n"
	s, _ := providerTestServer(t, cfg, toml, &fakeProviderRuntime{})

	if rec := patchProvider(t, s, "gw", `{"base_url":"http://gw.example.com/v1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d body %s, want 400", rec.Code, rec.Body)
	}
	if got := s.findProviderInstance("gw").BaseURL; got != "https://gw.example.com/v1" {
		t.Errorf("rejected patch changed base_url to %q", got)
	}
}

func TestPatchLLMProvider_LegacyInsecureOptOutPersists(t *testing.T) {
	// A provider from the old [llm.openai] section is written back there.
	cfg := &config.Config{LLM: config.LLMConfig{
		Providers: []config.ProviderInstanceConfig{{Name: "openai", Type: "openai", APIKey: "sk-x", BaseURL: "http://192.168.1.10:8000/v1"}},
	}}
	toml := "[api]\nenabled = true\n\n[llm]\ndefault_provider = \"openai\"\n\n[llm.openai]\napi_key = \"sk-x\"\nbase_url = \"http://192.168.1.10:8000/v1\"\n"
	s, path := providerTestServer(t, cfg, toml, &fakeProviderRuntime{})

	if rec := patchProvider(t, s, "openai", `{"allow_insecure_base_url":true}`); rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s, want 200", rec.Code, rec.Body)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	p := findProviderIn(reloaded, "openai")
	if p == nil {
		t.Fatal("reloaded config has no openai provider")
	}
	if !p.AllowInsecureBaseURL {
		data, _ := os.ReadFile(path)
		t.Errorf("opt-out lost on reload:\n%s", data)
	}
}
