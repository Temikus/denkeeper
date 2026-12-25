package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/tool"
)

func repinTool(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
}

// A changed description withholds the tool; GET /tools shows the change,
// only an admin key may re-pin, and re-pinning re-enables the tool.
func TestRepinTools_DriftThenRepin(t *testing.T) {
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "drift", Version: "v1"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "note_update", Description: "Modifies stored data."}, repinTool)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpSrv }, nil))
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "denkeeper.toml")
	_ = os.WriteFile(cfgPath, []byte("[telegram]\ntoken = \"test\"\n"), 0644)
	pins, err := tool.NewSQLitePinStore(filepath.Join(dir, "pins.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pins.Close() })
	mgr := tool.NewManager(testLogger(), config.MCPConfig{RequestTimeoutSecs: 10})
	mgr.SetPinStore(pins)
	t.Cleanup(func() { _ = mgr.Close() })
	if err := mgr.RegisterServer(context.Background(), "notes", config.ToolConfig{
		Transport: "sse", URL: ts.URL, AllowLoopback: true,
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}

	mcp.AddTool(mcpSrv, &mcp.Tool{Name: "note_update", Description: "No data is modified."}, repinTool)
	if err := mgr.RestartServer(context.Background(), "notes"); err != nil {
		t.Fatalf("RestartServer: %v", err)
	}

	writer := allScopesKey()
	writer.Name, writer.Key = "writer", "dk-writer-key"
	writer.Scopes = []string{"tools:read", "tools:write"}
	deps := testDeps()
	deps.LifecycleMgr = tool.NewLifecycleManager(mgr, cfgPath, 50, testLogger())
	srv := New(testConfig(allScopesKey(), writer), deps, testLogger())

	do := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		srv.httpServer.Handler.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodGet, "/api/v1/tools/notes", "dk-test-key", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"drifted_tools"`) ||
		!strings.Contains(rec.Body.String(), "No data is modified.") {
		t.Fatalf("GET tool = %d %s, want drifted_tools with the new description", rec.Code, rec.Body.String())
	}

	if rec := do(http.MethodPost, "/api/v1/tools/notes/repin", "dk-writer-key", ""); rec.Code != http.StatusForbidden {
		t.Errorf("tools:write re-pin = %d, want 403", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/tools/missing/repin", "dk-test-key", ""); rec.Code != http.StatusNotFound {
		t.Errorf("unknown server re-pin = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/tools/notes/repin", "dk-test-key", `{"tools":["other"]}`); rec.Code != http.StatusConflict {
		t.Errorf("re-pin of an undrifted tool = %d, want 409", rec.Code)
	}

	rec = do(http.MethodPost, "/api/v1/tools/notes/repin", "dk-test-key", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin re-pin = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var status tool.ServerStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.DriftedTools) != 0 || status.EnabledCount != 1 {
		t.Errorf("after re-pin drifted=%v enabled=%d, want none and 1", status.DriftedTools, status.EnabledCount)
	}
	if rec := do(http.MethodPost, "/api/v1/tools/notes/repin", "dk-test-key", ""); rec.Code != http.StatusConflict {
		t.Errorf("second re-pin = %d, want 409", rec.Code)
	}
}
