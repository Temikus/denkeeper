package tool

import (
	"context"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/agentctx"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/skill"
)

// An eval skill variant's candidate text reaches in-process servers (config
// MCP answers skill reads from it) and never an external server.
func TestExecuteResult_SkillOverridesOnlyReachInProcessServers(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]map[string]any{}
	metaServer := func(label, toolName string) *mcp.Server {
		srv := mcp.NewServer(&mcp.Implementation{Name: label, Version: "v1"}, nil)
		srv.AddTool(&mcp.Tool{Name: toolName, InputSchema: map[string]any{"type": "object"}},
			func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				mu.Lock()
				seen[toolName] = req.Params.GetMeta()
				mu.Unlock()
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
			})
		return srv
	}
	m := newStructuredManager(t)
	registerFixedSession(t, m, "config-pamela", metaServer("config", "skill_load"))
	registerFixedSSE(t, m, "remote", metaServer("remote", "remote_read"))

	ovs := []skill.Override{{Name: "review", Payload: "CANDIDATE-TEXT"}}
	ctx := agentctx.WithSkillOverrides(context.Background(), ovs)
	for _, name := range []string{"skill_load", "remote_read"} {
		if _, err := m.ExecuteResult(ctx, llm.ToolCall{Function: llm.FunctionCall{Name: name, Arguments: `{}`}}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	got, err := agentctx.SkillOverridesFromMeta(seen["skill_load"])
	if err != nil || len(got) != 1 || got[0] != ovs[0] {
		t.Errorf("in-process server got overrides %+v (%v), want %+v", got, err, ovs)
	}
	if _, leaked := seen["remote_read"][agentctx.SkillOverridesMetaKey]; leaked {
		t.Errorf("external server received skill overrides: %v", seen["remote_read"])
	}
}
