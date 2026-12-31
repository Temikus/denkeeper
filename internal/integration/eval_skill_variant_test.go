//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/eval"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/tool"
)

const (
	liveReviewPayload = "+++\nname = \"review\"\ndescription = \"LIVE-DESC review notes\"\n+++\n\nLIVE-BODY follow the old steps\n"
	candReviewPayload = "+++\nname = \"review\"\ndescription = \"CAND-DESC review notes\"\n+++\n\nCAND-BODY follow the new steps\n"
)

// A skill variant runs its candidate file and the baseline runs the live file
// as it was at run creation, through the prompt's skill index and through
// skill_load on the real config MCP server. The judge sees neither body.
func TestEvalRun_SkillVariant_EachSideReadsItsOwnSkill(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "review.md")
	if err := os.WriteFile(path, []byte(liveReviewPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err := skill.ParseFile(path, []byte(liveReviewPayload))
	if err != nil {
		t.Fatal(err)
	}
	live.Source = path

	// The config MCP server answers from a skill edited after the run was
	// created. The baseline must still read the snapshot, not this.
	moved := *live
	moved.Body = "EDITED-AFTER-CREATION body"
	moved.Description = "EDITED-DESC"

	toolMgr := tool.NewManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
	srv := configmcp.New(configmcp.Deps{
		AgentName:      "default",
		PermissionTier: func() string { return "autonomous" },
		GetSkill: func(name string) (skill.Skill, bool) {
			return moved, name == moved.Name
		},
		GetSkills:      func() []skill.Skill { return []skill.Skill{moved} },
		AlwaysOnSkills: func() map[string]bool { return nil },
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	session, err := srv.Connect(context.Background())
	if err != nil {
		t.Fatalf("config MCP connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if err := toolMgr.RegisterSession(context.Background(), "config-default", session); err != nil {
		t.Fatalf("registering config MCP: %v", err)
	}

	loadThenAnswer := func() []*llm.ChatResponse {
		return []*llm.ChatResponse{
			{
				FinishReason: "tool_calls",
				ToolCalls: []llm.ToolCall{{ID: "call_1", Type: "function",
					Function: llm.FunctionCall{Name: "skill_load", Arguments: `{"name":"review"}`}}},
				Model: "test-model",
			},
			{Content: "Reviewed the notes.", FinishReason: "stop", Model: "test-model"},
		}
	}
	h := evalHarness(t, &HarnessOpts{
		Responses: append(loadThenAnswer(), loadThenAnswer()...),
		Agents: []agentSetup{{
			Name: "default", Tier: "autonomous", Adapters: []string{"api"},
			Skills: []skill.Skill{*live},
		}},
		ToolManager: toolMgr,
	})
	seedEvalSet(t, h, "skills", "please review my notes")

	runID := startEvalRun(t, h, map[string]any{
		"task_set": "skills", "base_agent": "default", "k": 1,
		"variants": []map[string]any{
			{"name": "current"},
			{"name": "candidate", "skill": map[string]any{"name": "review", "payload": candReviewPayload}},
		},
	})
	if got := evalRunStatus(t, h, runID); got.Status != eval.StatusDone {
		t.Fatalf("run status = %q, want done", got.Status)
	}

	variants, err := h.EvalStore.ListVariants(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	wantBody := map[int64]string{}
	for _, v := range variants {
		ov, err := eval.DecodeOverlay(v.Overlay)
		if err != nil || len(ov.Skills) != 1 {
			t.Fatalf("variant %q overlay = %s (%v), want one frozen skill", v.Name, v.Overlay, err)
		}
		switch v.Name {
		case "current":
			if ov.Skill != "" || ov.Skills[0].Payload != configmcp.SkillPayloadFromFile(liveReviewPayload) {
				t.Errorf("baseline overlay = %+v, want the live file snapshotted and no candidate", ov)
			}
			wantBody[v.ID] = "LIVE-BODY"
		case "candidate":
			if ov.Skill != "review" || ov.Skills[0].Payload != candReviewPayload {
				t.Errorf("candidate overlay = %+v, want its own payload", ov)
			}
			wantBody[v.ID] = "CAND-BODY"
		}
	}

	samples := evalSamples(t, h, runID)
	if len(samples) != 2 {
		t.Fatalf("got %d samples, want 2", len(samples))
	}
	for _, smp := range samples {
		var records []agent.ToolCallRecord
		if err := json.Unmarshal([]byte(smp.Trace), &records); err != nil || len(records) != 1 {
			t.Fatalf("sample %d trace = %s (%v)", smp.ID, smp.Trace, err)
		}
		got := records[0].Result
		if !strings.Contains(got, wantBody[smp.VariantID]) || strings.Contains(got, "EDITED") {
			t.Errorf("variant %d skill_load returned %q, want %s", smp.VariantID, got, wantBody[smp.VariantID])
		}
		if !smp.SkillUsed {
			t.Errorf("sample %d loaded the skill but skill_used is false", smp.ID)
		}
	}

	// The skill index in each side's first request names its own description.
	var sawLive, sawCand bool
	for _, req := range h.MockLLM.requestsFrom(0) {
		sys := systemText(req)
		if strings.Contains(sys, "EDITED-DESC") {
			t.Errorf("a prompt listed the post-creation edit:\n%s", sys)
		}
		hasLive, hasCand := strings.Contains(sys, "LIVE-DESC"), strings.Contains(sys, "CAND-DESC")
		if hasLive && hasCand {
			t.Errorf("one prompt listed both versions of the skill")
		}
		sawLive, sawCand = sawLive || hasLive, sawCand || hasCand
	}
	if !sawLive || !sawCand {
		t.Errorf("skill index: live listed %v, candidate listed %v; want both sides", sawLive, sawCand)
	}

	summary := evalSummary(t, h, runID)
	for _, m := range summary.Variants {
		if m.SkillSamples != 1 {
			t.Errorf("variant %q skill_samples = %d, want 1", m.Name, m.SkillSamples)
		}
	}

	pending, err := h.EvalStore.ListPending(context.Background(), runID, 0, 0)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %d (%v), want 2", len(pending), err)
	}
	for _, item := range pending {
		blinded, err := h.EvalStore.GetBlindedItem(context.Background(), item.ItemID)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(blinded)
		for _, leak := range []string{"LIVE-BODY", "CAND-BODY", "LIVE-DESC", "CAND-DESC"} {
			if strings.Contains(string(raw), leak) {
				t.Errorf("blinded item %d shows the judge %q:\n%s", item.ItemID, leak, raw)
			}
		}
		if len(blinded.ResponseA.ToolCalls) != 1 || blinded.ResponseA.ToolCalls[0].Result == "" {
			t.Errorf("blinded item %d dropped the skill_load call instead of withholding its text", item.ItemID)
		}
	}

	// The live engine kept its own skill.
	if sk, _ := h.Dispatcher.Agent("default").GetSkill("review"); !strings.Contains(sk.Body, "LIVE-BODY") {
		t.Errorf("live skill body = %q after the run", sk.Body)
	}
}

func TestEvalRun_SkillVariant_Rejected(t *testing.T) {
	h := evalHarness(t, &HarnessOpts{
		Agents: []agentSetup{{Name: "default", Tier: "autonomous", Adapters: []string{"api"}}},
	})
	seedEvalSet(t, h, "skills", "please review my notes")

	for name, tc := range map[string]struct {
		variant map[string]any
		want    string
	}{
		"model and skill": {map[string]any{"name": "c", "llm_model": "test-model",
			"skill": map[string]any{"name": "review", "payload": candReviewPayload}}, "not both"},
		"renamed": {map[string]any{"name": "c",
			"skill": map[string]any{"name": "other", "payload": candReviewPayload}}, "cannot rename"},
		"removal": {map[string]any{"name": "c",
			"skill": map[string]any{"name": "review", "payload": ""}}, "cannot remove"},
		"unparseable": {map[string]any{"name": "c",
			"skill": map[string]any{"name": "review", "payload": "no frontmatter"}}, "skill payload"},
		"bad name": {map[string]any{"name": "c",
			"skill": map[string]any{"name": "../review", "payload": candReviewPayload}}, "skill name"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := h.Do(h.AuthedRequest(http.MethodPost, "/api/v1/eval/runs", map[string]any{
				"task_set": "skills", "base_agent": "default", "k": 1,
				"variants": []map[string]any{{"name": "current"}, tc.variant},
			}))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("status %d body %s, want 400 mentioning %q", rec.Code, rec.Body.String(), tc.want)
			}
		})
	}
}

// A candidate that adds a command trigger puts its body in the prompt of the
// turns that send the command, and only on its own side.
func TestEvalRun_SkillVariant_CommandTriggerInjectsCandidateBody(t *testing.T) {
	live, err := skill.ParseFile("review.md", []byte(liveReviewPayload))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	live.Source = filepath.Join(dir, "review.md")
	if err := os.WriteFile(live.Source, []byte(liveReviewPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	cand := strings.Replace(candReviewPayload, "+++\n\n", "triggers = [\"command:review\"]\n+++\n\n", 1)

	h := evalHarness(t, &HarnessOpts{
		Agents: []agentSetup{{Name: "default", Tier: "autonomous", Adapters: []string{"api"},
			Skills: []skill.Skill{*live}}},
	})
	seedEvalSet(t, h, "skills", "/review")
	runID := startEvalRun(t, h, map[string]any{
		"task_set": "skills", "base_agent": "default", "k": 1,
		"variants": []map[string]any{
			{"name": "current"},
			{"name": "candidate", "skill": map[string]any{"name": "review", "payload": cand}},
		},
	})
	evalRunStatus(t, h, runID)

	var bodies []string
	for _, req := range h.MockLLM.requestsFrom(0) {
		sys := systemText(req)
		switch {
		case strings.Contains(sys, "CAND-BODY"):
			bodies = append(bodies, "candidate")
		case strings.Contains(sys, "LIVE-BODY"):
			bodies = append(bodies, "live")
		default:
			bodies = append(bodies, "none")
		}
	}
	if len(bodies) != 2 || !slices.Contains(bodies, "candidate") || !slices.Contains(bodies, "none") {
		t.Errorf("bodies in the two prompts = %v, want the candidate's on one side and none on the other", bodies)
	}
	variants, err := h.EvalStore.ListVariants(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	nameOf := map[int64]string{}
	for _, v := range variants {
		nameOf[v.ID] = v.Name
	}
	for _, smp := range evalSamples(t, h, runID) {
		if want := nameOf[smp.VariantID] == "candidate"; smp.SkillUsed != want {
			t.Errorf("variant %q skill_used = %v, want %v", nameOf[smp.VariantID], smp.SkillUsed, want)
		}
	}
}
