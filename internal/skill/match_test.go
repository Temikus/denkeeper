package skill

import (
	"slices"
	"testing"
)

func makeSkill(name string, triggers ...string) Skill {
	parsed, _ := ParseTriggers(triggers)
	return Skill{
		Name:           name,
		Description:    name + " description",
		ParsedTriggers: parsed,
		Body:           name + " body",
	}
}

// A trigger-less skill is on demand: its body is not injected unless the
// operator lists it as always on.
func TestMatchSkills_NoTriggers_OnDemand(t *testing.T) {
	skills := []Skill{makeSkill("general")}
	if matched := MatchSkills(skills, MatchContext{MessageText: "hello"}); len(matched) != 0 {
		t.Fatalf("got %d matched, want 0", len(matched))
	}
	matched := MatchSkills(skills, MatchContext{MessageText: "hello", AlwaysOn: map[string]bool{"general": true}})
	if len(matched) != 1 || matched[0].Name != "general" {
		t.Fatalf("always on: got %v, want [general]", matched)
	}
}

func TestMatchSkills_CommandTrigger_SlashPrefix(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "/briefing"})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
}

func TestMatchSkills_CommandTrigger_BangPrefix(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "!briefing"})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
}

func TestMatchSkills_CommandTrigger_CaseInsensitive(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "/Briefing"})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
}

func TestMatchSkills_CommandTrigger_NoMatch(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "/other"})
	if len(matched) != 0 {
		t.Fatalf("got %d matched, want 0", len(matched))
	}
}

func TestMatchSkills_CommandTrigger_WithArgs(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "/briefing weather news"})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
}

func TestMatchSkills_CommandTrigger_PlainTextNoMatch(t *testing.T) {
	skills := []Skill{makeSkill("briefing", "command:briefing")}
	matched := MatchSkills(skills, MatchContext{MessageText: "briefing"})
	if len(matched) != 0 {
		t.Fatalf("got %d matched, want 0 (no / or ! prefix)", len(matched))
	}
}

func TestMatchSkills_ScheduleTrigger_MatchByName(t *testing.T) {
	skills := []Skill{makeSkill("daily-briefing", "schedule:daily:08:00")}
	matched := MatchSkills(skills, MatchContext{SkillName: "daily-briefing"})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
}

func TestMatchSkills_ScheduleTrigger_NoMatch(t *testing.T) {
	skills := []Skill{makeSkill("daily-briefing", "schedule:daily:08:00")}
	matched := MatchSkills(skills, MatchContext{SkillName: "other-skill"})
	if len(matched) != 0 {
		t.Fatalf("got %d matched, want 0", len(matched))
	}
}

func TestMatchSkills_SkillName_OverridesMissingScheduleTrigger(t *testing.T) {
	// A skill with only a command trigger should still match when the
	// scheduler explicitly names it via SkillName. Without this, a misconfigured
	// schedule (skill missing `schedule:` trigger) silently fires with no skill body.
	skills := []Skill{makeSkill("heartbeat", "command:heartbeat")}
	matched := MatchSkills(skills, MatchContext{
		SkillName:   "heartbeat",
		MessageText: "[Scheduled: heartbeat]",
	})
	if len(matched) != 1 {
		t.Fatalf("got %d matched, want 1", len(matched))
	}
	if matched[0].Name != "heartbeat" {
		t.Errorf("matched name = %q, want %q", matched[0].Name, "heartbeat")
	}
}

func TestMatchSkills_MixedSkills(t *testing.T) {
	skills := []Skill{
		makeSkill("always-on"),
		makeSkill("on-demand"),
		makeSkill("briefing", "command:briefing"),
		makeSkill("daily-briefing", "schedule:daily:08:00"),
		makeSkill("expense-tracker", "command:expense"),
	}
	alwaysOn := map[string]bool{"always-on": true}
	names := func(ctx MatchContext) []string {
		ctx.AlwaysOn = alwaysOn
		var out []string
		for _, s := range MatchSkills(skills, ctx) {
			out = append(out, s.Name)
		}
		return out
	}

	if got := names(MatchContext{MessageText: "hello"}); !slices.Equal(got, []string{"always-on"}) {
		t.Errorf("plain message: got %v", got)
	}
	if got := names(MatchContext{MessageText: "/briefing"}); !slices.Equal(got, []string{"always-on", "briefing"}) {
		t.Errorf("/briefing: got %v", got)
	}
	got := names(MatchContext{SkillName: "on-demand", MessageText: "[Scheduled: on-demand]"})
	if !slices.Equal(got, []string{"always-on", "on-demand"}) {
		t.Errorf("schedule: got %v", got)
	}
	// A legacy schedule: trigger no longer injects anything on its own.
	if got := names(MatchContext{MessageText: "daily"}); slices.Contains(got, "daily-briefing") {
		t.Errorf("legacy schedule trigger matched a plain message: %v", got)
	}
}

func TestMatchSkills_MultipleCommandTriggers(t *testing.T) {
	skills := []Skill{makeSkill("helper", "command:help", "command:skills")}

	matched := MatchSkills(skills, MatchContext{MessageText: "/help"})
	if len(matched) != 1 {
		t.Fatalf("/help: got %d matched, want 1", len(matched))
	}

	matched = MatchSkills(skills, MatchContext{MessageText: "/skills"})
	if len(matched) != 1 {
		t.Fatalf("/skills: got %d matched, want 1", len(matched))
	}
}

// TestMatchSkills_RawTriggersAreNotHonoured pins why tests use skilltest:
// matching reads ParsedTriggers only, so a Skill carrying raw Triggers with a
// nil ParsedTriggers never matches its own command. Production cannot reach
// this state (see TestParseFile_PopulatesParsedTriggers).
func TestMatchSkills_RawTriggersAreNotHonoured(t *testing.T) {
	// Deliberately malformed: Triggers set, ParsedTriggers left nil.
	bad := Skill{Name: "briefing", Triggers: []string{"command:briefing"}}
	if matched := MatchSkills([]Skill{bad}, MatchContext{MessageText: "/briefing"}); len(matched) != 0 {
		t.Fatalf("got %d matched, want 0: unparsed triggers are ignored", len(matched))
	}

	good := makeSkill("briefing", "command:briefing")
	if matched := MatchSkills([]Skill{good}, MatchContext{MessageText: "/briefing"}); len(matched) != 1 {
		t.Fatalf("got %d matched, want 1 for a properly parsed command trigger", len(matched))
	}
}

// TestParseFile_PopulatesParsedTriggers asserts the invariant that keeps the
// footgun above unreachable in production: ParseFile is the only constructor of
// a Skill outside tests, and it always fills ParsedTriggers when Triggers is
// non-empty.
func TestParseFile_PopulatesParsedTriggers(t *testing.T) {
	content := []byte("+++\nname = \"briefing\"\ntriggers = [\"command:briefing\", \"schedule:daily\"]\n+++\nbody")

	s, err := ParseFile("test.md", content)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(s.Triggers) != 2 {
		t.Fatalf("Triggers = %d, want 2", len(s.Triggers))
	}
	if len(s.ParsedTriggers) != len(s.Triggers) {
		t.Fatalf("ParsedTriggers = %d, want %d — invariant broken", len(s.ParsedTriggers), len(s.Triggers))
	}
}

// TestParseFile_RejectsUnparseableTriggers is the other half of the invariant:
// rather than yielding a Skill with raw triggers and no parsed ones (which would
// silently never match), ParseFile fails and the loader skips the file.
func TestParseFile_RejectsUnparseableTriggers(t *testing.T) {
	content := []byte("+++\nname = \"broken\"\ntriggers = [\"not-a-valid-trigger\"]\n+++\nbody")

	if _, err := ParseFile("test.md", content); err == nil {
		t.Fatal("expected an error for an unparseable trigger, got nil")
	}
}

func TestMatchSkills_EmptyMessage(t *testing.T) {
	skills := []Skill{
		makeSkill("always-on"),
		makeSkill("briefing", "command:briefing"),
	}
	matched := MatchSkills(skills, MatchContext{MessageText: "", AlwaysOn: map[string]bool{"always-on": true}})
	if len(matched) != 1 || matched[0].Name != "always-on" {
		t.Errorf("empty message: got %d matched, want 1 (always-on only)", len(matched))
	}
}
