package configmcp_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/skill/skilltest"
)

// newLintServer wires skill_update/skill_patch over an in-memory skill map
// seeded with existing (nil = empty).
func newLintServer(t *testing.T, existing *skill.Skill) (*mcp.ClientSession, *configmcp.Deps) {
	t.Helper()
	var mu sync.RWMutex
	skills := map[string]skill.Skill{}
	if existing != nil {
		skills[existing.Name] = *existing
	}
	return newTestServer(t, func(d *configmcp.Deps) {
		if err := os.MkdirAll(d.AgentSkillsDir, 0o755); err != nil {
			t.Fatalf("creating skills dir: %v", err)
		}
		d.GetSkill = func(name string) (skill.Skill, bool) {
			mu.RLock()
			defer mu.RUnlock()
			s, ok := skills[name]
			return s, ok
		}
		d.UpdateSkill = func(name string, s skill.Skill) bool {
			mu.Lock()
			defer mu.Unlock()
			skills[name] = s
			return true
		}
		d.RemoveSkill = func(name string) bool {
			mu.Lock()
			defer mu.Unlock()
			delete(skills, name)
			return true
		}
	})
}

func registerSchedule(t *testing.T, sched *scheduler.Scheduler, name, agentName string, enabled bool) {
	t.Helper()
	err := sched.Register(scheduler.Config{
		Name:     name,
		Type:     string(scheduler.ScheduleTypeAgent),
		Agent:    agentName,
		Schedule: "@weekly",
		Skill:    "review",
		Enabled:  enabled,
	}, func(scheduler.Entry) {})
	if err != nil {
		t.Fatalf("registering schedule: %v", err)
	}
}

func TestSkillCreate_ScheduleTrigger_Rejected(t *testing.T) {
	for _, trig := range []string{"schedule:weekly-review", "schedule:"} {
		session, deps := newLintServer(t, nil)
		registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

		text, isErr := callTool(t, session, "skill_create", map[string]any{
			"name":     "review",
			"body":     "Review skills.",
			"triggers": []string{trig},
		})
		if !isErr {
			t.Fatalf("trigger %q: expected rejection, got: %s", trig, text)
		}
		if !strings.Contains(text, "schedule's skill") {
			t.Errorf("trigger %q: error should point at the schedule: %s", trig, text)
		}
		if _, err := os.Stat(filepath.Join(deps.AgentSkillsDir, "review.md")); !os.IsNotExist(err) {
			t.Errorf("trigger %q: rejected skill was written to disk (stat err = %v)", trig, err)
		}
	}
}

// The schedule table, not frontmatter, says a skill is scheduled. A paused
// schedule still counts; another agent's schedule does not.
func TestSkillCreate_RoundCapWarningFollowsScheduleTable(t *testing.T) {
	cases := []struct {
		name, agent string
		enabled     bool
		wantWarning bool
	}{
		{"enabled schedule", "test-agent", true, true},
		{"paused schedule", "test-agent", false, true},
		{"other agent's schedule", "other-agent", true, false},
	}
	for _, tc := range cases {
		session, deps := newLintServer(t, nil)
		registerSchedule(t, deps.Sched, "weekly-review", tc.agent, tc.enabled)

		text, isErr := callTool(t, session, "skill_create", map[string]any{
			"name": "review",
			"body": "Review skills.",
		})
		if isErr {
			t.Fatalf("%s: a missing cap is a warning, not an error: %s", tc.name, text)
		}
		if got := strings.Contains(text, "max_tool_rounds"); got != tc.wantWarning {
			t.Errorf("%s: max_tool_rounds warning = %v, want %v: %s", tc.name, got, tc.wantWarning, text)
		}
	}
}

func TestSkillCreate_ScheduledWithRoundCap_NoWarning(t *testing.T) {
	session, deps := newLintServer(t, nil)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_create", map[string]any{
		"name":            "review",
		"body":            "Review skills.",
		"max_tool_rounds": 10,
	})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if strings.Contains(text, "Warning") {
		t.Errorf("clean skill should carry no warnings: %s", text)
	}
}

// Any edit retires the schedule: triggers a skill already carries, keeping
// its other triggers, and says so.
func TestSkillUpdate_CarriedOverScheduleTrigger_Removed(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", []string{"schedule:weekly-review", "command:review"}, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name":            "review",
		"body":            "Review skills carefully.",
		"version":         "1.1.0",
		"max_tool_rounds": 10,
	})
	if isErr {
		t.Fatalf("carried-over trigger should not block the edit: %s", text)
	}
	if !strings.Contains(text, `removed "schedule:weekly-review"`) || strings.Contains(text, "every turn") {
		t.Errorf("expected a removal warning and no every-turn warning: %s", text)
	}
	data, err := os.ReadFile(filepath.Join(deps.AgentSkillsDir, "review.md"))
	if err != nil {
		t.Fatalf("reading skill file: %v", err)
	}
	written, err := skill.ParseFile("review.md", data)
	if err != nil {
		t.Fatalf("parsing written skill: %v", err)
	}
	if len(written.Triggers) != 1 || written.Triggers[0] != "command:review" {
		t.Errorf("triggers on disk = %q, want [command:review]", written.Triggers)
	}
}

// An agent that reads a skill and sends its triggers back unchanged is
// retiring them, not adding them.
func TestSkillUpdate_ResentScheduleTrigger_Removed(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", []string{"schedule:weekly-review"}, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name":     "review",
		"triggers": []string{"schedule:weekly-review", "command:review"},
	})
	if isErr {
		t.Fatalf("resent trigger should not block the edit: %s", text)
	}
	if !strings.Contains(text, "removed") {
		t.Errorf("expected a removal warning: %s", text)
	}
}

func TestSkillUpdate_UnscheduledSkillLosingOnlyTrigger_WarnsEveryTurn(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", []string{"schedule:weekly-review"}, "Review skills.")
	session, _ := newLintServer(t, &existing)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name":    "review",
		"body":    "Review skills carefully.",
		"version": "1.1.0",
	})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if !strings.Contains(text, "every turn") {
		t.Errorf("expected an every-turn warning: %s", text)
	}
}

func TestSkillUpdate_NewScheduleTrigger_Rejected(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", []string{"schedule:weekly-review"}, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name":     "review",
		"triggers": []string{"schedule:weekly-review-sun-9am"},
	})
	if !isErr {
		t.Fatalf("expected rejection, got: %s", text)
	}
}

func TestSkillGet_ReportsScheduledBy(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", nil, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)
	registerSchedule(t, deps.Sched, "paused-review", "test-agent", false)
	registerSchedule(t, deps.Sched, "their-review", "other-agent", true)

	text, isErr := callTool(t, session, "skill_get", map[string]any{"name": "review"})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if !strings.Contains(text, `"scheduled_by": [
    "paused-review",
    "weekly-review"
  ]`) {
		t.Errorf("scheduled_by should list this agent's schedules, sorted: %s", text)
	}
}

func TestSkillUpdate_BodyChangedVersionKept_Warns(t *testing.T) {
	existing := skilltest.NewVersioned("greet", "", "1.0.0", nil, "Say hello.")
	session, _ := newLintServer(t, &existing)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name": "greet",
		"body": "Say hi.",
	})
	if isErr {
		t.Fatalf("an unchanged version is a warning, not an error: %s", text)
	}
	if !strings.Contains(text, "version") {
		t.Errorf("expected version warning in result: %s", text)
	}
}

func TestSkillUpdate_BodyAndVersionChanged_NoWarning(t *testing.T) {
	existing := skilltest.NewVersioned("greet", "", "1.0.0", nil, "Say hello.")
	session, _ := newLintServer(t, &existing)

	text, isErr := callTool(t, session, "skill_update", map[string]any{
		"name":    "greet",
		"body":    "Say hi.",
		"version": "1.0.1",
	})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if strings.Contains(text, "Warning") {
		t.Errorf("expected no warnings: %s", text)
	}
}

func TestSkillPatch_VersionKept_Warns(t *testing.T) {
	existing := skilltest.NewVersioned("greet", "", "1.0.0", nil, "Say hello.")
	session, _ := newLintServer(t, &existing)

	text, isErr := callTool(t, session, "skill_patch", map[string]any{
		"name":       "greet",
		"old_string": "hello",
		"new_string": "hi",
	})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if !strings.Contains(text, "version") {
		t.Errorf("expected version warning in result: %s", text)
	}
}

// Deleting the last schedule of a trigger-less skill makes it ambient, so the
// delete says so; with another schedule left, or a trigger, it stays quiet.
func TestScheduleDelete_LastScheduleOfTriggerlessSkill_Warns(t *testing.T) {
	cases := []struct {
		name        string
		triggers    []string
		second      bool
		wantWarning bool
	}{
		{"last schedule", nil, false, true},
		{"another schedule left", nil, true, false},
		{"command trigger", []string{"command:review"}, false, false},
	}
	for _, tc := range cases {
		existing := skilltest.NewVersioned("review", "", "1.0.0", tc.triggers, "Review skills.")
		session, deps := newLintServer(t, &existing)
		registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)
		if tc.second {
			registerSchedule(t, deps.Sched, "paused-review", "test-agent", false)
		}

		text, isErr := callTool(t, session, "schedule_delete", map[string]any{"name": "weekly-review"})
		if isErr {
			t.Fatalf("%s: unexpected error: %s", tc.name, text)
		}
		if got := strings.Contains(text, "every turn"); got != tc.wantWarning {
			t.Errorf("%s: every-turn warning = %v, want %v: %s", tc.name, got, tc.wantWarning, text)
		}
		if _, ok := deps.Sched.GetEntry("weekly-review"); ok {
			t.Errorf("%s: schedule not deleted", tc.name)
		}
	}
}
