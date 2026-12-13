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
	return newLintServerAlwaysOn(t, existing, nil)
}

// newLintServerAlwaysOn is newLintServer for an agent with always_on_skills.
func newLintServerAlwaysOn(t *testing.T, existing *skill.Skill, alwaysOn map[string]bool) (*mcp.ClientSession, *configmcp.Deps) {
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
		if alwaysOn != nil {
			d.AlwaysOnSkills = func() map[string]bool { return alwaysOn }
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
		d.AppendSkill = func(s skill.Skill) {
			mu.Lock()
			defer mu.Unlock()
			skills[s.Name] = s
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

func assertScheduleTriggerRejected(t *testing.T, trig string) {
	t.Helper()
	session, deps := newLintServer(t, nil)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_create", map[string]any{
		"name":     "review",
		"body":     "Review skills.",
		"triggers": []string{trig},
	})
	if !isErr || !strings.Contains(text, "schedule's skill") {
		t.Fatalf("expected the schedule-trigger refusal, got: %s", text)
	}
	if _, err := os.Stat(filepath.Join(deps.AgentSkillsDir, "review.md")); !os.IsNotExist(err) {
		t.Errorf("rejected skill was written to disk (stat err = %v)", err)
	}
}

func TestSkillCreate_NamedScheduleTrigger_Rejected(t *testing.T) {
	assertScheduleTriggerRejected(t, "schedule:weekly-review")
}

func TestSkillCreate_BareScheduleTrigger_Rejected(t *testing.T) {
	assertScheduleTriggerRejected(t, "schedule:")
}

// roundCapWarned creates a cap-less skill after registering one schedule for
// it, and reports whether the result warns about max_tool_rounds.
func roundCapWarned(t *testing.T, agentName string, enabled bool) bool {
	t.Helper()
	session, deps := newLintServer(t, nil)
	registerSchedule(t, deps.Sched, "weekly-review", agentName, enabled)

	text, isErr := callTool(t, session, "skill_create", map[string]any{
		"name": "review",
		"body": "Review skills.",
	})
	if isErr {
		t.Fatalf("a missing cap is a warning, not an error: %s", text)
	}
	return strings.Contains(text, "max_tool_rounds")
}

func TestSkillCreate_EnabledSchedule_WarnsRoundCap(t *testing.T) {
	if !roundCapWarned(t, "test-agent", true) {
		t.Error("expected a max_tool_rounds warning")
	}
}

// A paused schedule still makes the skill scheduled.
func TestSkillCreate_PausedSchedule_WarnsRoundCap(t *testing.T) {
	if !roundCapWarned(t, "test-agent", false) {
		t.Error("expected a max_tool_rounds warning")
	}
}

func TestSkillCreate_OtherAgentsSchedule_NoRoundCapWarning(t *testing.T) {
	if roundCapWarned(t, "other-agent", true) {
		t.Error("another agent's schedule should not count")
	}
}

func TestSkillCreate_ScheduledWithRoundCap_NoWarning(t *testing.T) {
	session, deps := newLintServer(t, nil)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", true)

	text, isErr := callTool(t, session, "skill_create", map[string]any{
		"name":            "review",
		"description":     "Weekly skill review.",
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
	existing := skilltest.NewVersioned("greet", "Greets people.", "1.0.0", nil, "Say hello.")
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

// Renaming a skill that schedules still run would leave them firing at the old
// name.
func TestSkillUpdate_RenameScheduledSkill_Rejected(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", nil, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "test-agent", false)

	text, isErr := callTool(t, session, "skill_update", map[string]any{"name": "review", "new_name": "weekly"})
	if !isErr || !strings.Contains(text, "weekly-review") {
		t.Fatalf("expected a refusal naming the schedule, got: %s", text)
	}
	if _, err := os.Stat(filepath.Join(deps.AgentSkillsDir, "weekly.md")); !os.IsNotExist(err) {
		t.Errorf("refused rename wrote the new file (stat err = %v)", err)
	}
}

func TestSkillUpdate_RenameUnscheduledSkill_Allowed(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", []string{"command:review"}, "Review skills.")
	session, deps := newLintServer(t, &existing)
	registerSchedule(t, deps.Sched, "weekly-review", "other-agent", true)

	if text, isErr := callTool(t, session, "skill_update", map[string]any{"name": "review", "new_name": "weekly"}); isErr {
		t.Fatalf("unexpected refusal: %s", text)
	}
}

// Only the operator edits always_on_skills, so a rename would silently drop
// the skill out of every turn.
func TestSkillUpdate_RenameAlwaysOnSkill_Rejected(t *testing.T) {
	existing := skilltest.NewVersioned("review", "", "1.0.0", nil, "Review skills.")
	session, deps := newLintServerAlwaysOn(t, &existing, map[string]bool{"review": true})

	text, isErr := callTool(t, session, "skill_update", map[string]any{"name": "review", "new_name": "weekly"})
	if !isErr || !strings.Contains(text, "always_on_skills") {
		t.Fatalf("expected the always-on refusal, got: %s", text)
	}
	if _, err := os.Stat(filepath.Join(deps.AgentSkillsDir, "weekly.md")); !os.IsNotExist(err) {
		t.Errorf("refused rename wrote the new file (stat err = %v)", err)
	}
}

func TestSkillCreate_AlwaysOnName_Warns(t *testing.T) {
	session, _ := newLintServerAlwaysOn(t, nil, map[string]bool{"tone": true})

	text, isErr := callTool(t, session, "skill_create", map[string]any{"name": "tone", "body": "Speak plainly."})
	if isErr {
		t.Fatalf("unexpected refusal: %s", text)
	}
	if !strings.Contains(text, "every turn") {
		t.Errorf("expected an every-turn warning: %s", text)
	}
	text, isErr = callTool(t, session, "skill_update", map[string]any{"name": "tone", "description": "Plain words.", "version": "1.0.1"})
	if isErr {
		t.Fatalf("edit of the created skill failed: %s", text)
	}
	if strings.Contains(text, "every turn") {
		t.Errorf("an edit that keeps the name should not repeat the warning: %s", text)
	}
}

// An always-on body arrives every turn, so only an on-demand skill needs a
// description to be picked up.
func TestSkillCreate_NoDescription_WarnsUnlessAlwaysOn(t *testing.T) {
	session, _ := newLintServerAlwaysOn(t, nil, map[string]bool{"tone": true})

	text, isErr := callTool(t, session, "skill_create", map[string]any{"name": "notes", "description": "  ", "body": "Take notes."})
	if isErr {
		t.Fatalf("unexpected refusal: %s", text)
	}
	if !strings.Contains(text, "no description") {
		t.Errorf("expected a missing-description warning: %s", text)
	}
	text, _ = callTool(t, session, "skill_create", map[string]any{"name": "tone", "body": "Speak plainly."})
	if strings.Contains(text, "no description") {
		t.Errorf("an always-on skill should not get the description warning: %s", text)
	}
}
