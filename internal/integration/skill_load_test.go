//go:build integration

package integration

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/skill/skilltest"
	"github.com/Temikus/denkeeper/internal/tool"
)

// A trigger-less skill stays out of the system prompt; the model reads its
// body by calling skill_load, which runs through the real config MCP server.
func TestChat_OnDemandSkill_LoadedWithSkillLoad(t *testing.T) {
	const body = "REVIEW-BODY-MARKER"
	review := skilltest.New("review", "Review this week's notes", nil, body)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	toolMgr := tool.NewManager(logger)
	srv := configmcp.New(configmcp.Deps{
		AgentName:      "default",
		PermissionTier: func() string { return "autonomous" },
		GetSkill: func(name string) (skill.Skill, bool) {
			return review, name == review.Name
		},
		AlwaysOnSkills: func() map[string]bool { return nil },
		Logger:         logger,
	})
	session, err := srv.Connect(context.Background())
	if err != nil {
		t.Fatalf("config MCP connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if err := toolMgr.RegisterSession(context.Background(), "config-default", session); err != nil {
		t.Fatalf("registering config MCP: %v", err)
	}

	h := NewHarness(t, &HarnessOpts{
		Responses: []*llm.ChatResponse{
			{
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{{
					ID: "call_1", Type: "function",
					Function: llm.FunctionCall{Name: "skill_load", Arguments: `{"name":"review"}`},
				}},
				TokensUsed: llm.TokenUsage{Prompt: 10, Completion: 5, Total: 15},
				Model:      "test-model",
			},
			{
				Content:      "Reviewed.",
				FinishReason: "stop",
				TokensUsed:   llm.TokenUsage{Prompt: 20, Completion: 5, Total: 25},
				Model:        "test-model",
			},
		},
		Agents: []agentSetup{{
			Name: "default", Tier: "autonomous", Adapters: []string{"api"},
			Skills: []skill.Skill{review},
		}},
		ToolManager: toolMgr,
	})

	rec := h.Do(h.AuthedRequest("POST", "/api/v1/chat", map[string]string{
		"message":    "can you review my notes?",
		"session_id": "skill-load",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	last := h.MockLLM.LastRequest()
	system := systemText(last)
	if strings.Contains(system, body) {
		t.Error("on-demand skill body reached the system prompt")
	}
	if !strings.Contains(system, "- review (on demand): Review this week's notes") {
		t.Errorf("on-demand skill not listed:\n%s", system)
	}
	var loaded bool
	for _, m := range last.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "## Skill: review") && strings.Contains(m.Content, body) {
			loaded = true
		}
	}
	if !loaded {
		t.Errorf("skill_load result with the body missing from the follow-up request: %+v", last.Messages)
	}
}
