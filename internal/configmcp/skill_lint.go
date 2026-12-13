package configmcp

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/skill"
)

// ScheduleLookup is the part of the scheduler the skill helpers need.
type ScheduleLookup interface {
	EntriesByAgent(agent string) []scheduler.Entry
}

// SchedulesForSkill returns the sorted names of agent's schedules, enabled or
// not, that run skillName. A nil sched means no schedules exist; pass an
// untyped nil, not a nil *Scheduler.
func SchedulesForSkill(sched ScheduleLookup, agent, skillName string) []string {
	if sched == nil || skillName == "" {
		return nil
	}
	var names []string
	for _, e := range sched.EntriesByAgent(agent) {
		if e.Skill == skillName {
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	return names
}

// LintSkillWrite checks a skill payload before any surface writes it for
// agent. alwaysOn is the agent's always_on_skills set. prior is the skill being
// replaced (nil on create). A non-nil error rejects the write; warnings are for
// the caller's result. A payload that doesn't parse is left for the write path
// to reject, so its error message is unchanged.
func LintSkillWrite(sched ScheduleLookup, alwaysOn map[string]bool, agent string, prior *skill.Skill, payload string) ([]string, error) {
	next, err := skill.ParseFile("(payload)", []byte(payload))
	if err != nil {
		return nil, nil
	}
	if raw := scheduleTriggers(next); len(raw) > 0 {
		return nil, fmt.Errorf("skills no longer carry schedule: triggers (%s): a schedule names the skill it runs, so set the schedule's skill instead", strings.Join(raw, ", "))
	}

	renamed := prior != nil && prior.Name != next.Name
	if err := checkRename(sched, alwaysOn, agent, prior, next.Name); err != nil {
		return nil, err
	}

	scheduled := len(SchedulesForSkill(sched, agent, next.Name)) > 0
	var warnings []string
	if prior != nil && next.Body != prior.Body && next.Version == prior.Version {
		warnings = append(warnings, fmt.Sprintf("body changed but version is still %q; bump it so telemetry can tell the revisions apart", next.Version))
	}
	if prior != nil {
		if dropped := scheduleTriggers(prior); len(dropped) > 0 {
			warnings = append(warnings, fmt.Sprintf("removed %s: a schedule names the skill it runs, and scheduled_by lists them", strings.Join(dropped, ", ")))
		}
	}
	warnings = append(warnings, activationWarnings(alwaysOn, next, prior == nil || renamed)...)
	if next.MaxToolRounds == 0 && scheduled {
		warnings = append(warnings, "scheduled skill has no max_tool_rounds; unattended runs are bounded only by the agent's round limit")
	}
	return warnings, nil
}

// activationWarnings covers how the skill's body reaches the agent. newName is
// true on a create or rename, the only times the always-on note is news.
func activationWarnings(alwaysOn map[string]bool, next *skill.Skill, newName bool) []string {
	if alwaysOn[next.Name] {
		if newName {
			return []string{fmt.Sprintf("%q is in this agent's always_on_skills, so its body goes into every turn", next.Name)}
		}
		return nil
	}
	if strings.TrimSpace(next.Description) == "" {
		return []string{"skill has no description, so the agent cannot tell when to load it with skill_load; add one that says when it applies"}
	}
	return nil
}

// checkRename refuses renaming a skill that schedules or always_on_skills
// still name, since both would keep pointing at the old name.
func checkRename(sched ScheduleLookup, alwaysOn map[string]bool, agent string, prior *skill.Skill, to string) error {
	if prior == nil || prior.Name == to {
		return nil
	}
	from := prior.Name
	if names := SchedulesForSkill(sched, agent, from); len(names) > 0 {
		return fmt.Errorf("schedules still run %q (%s): point them at %q with schedule_update first, or the renamed skill would lose its schedules", from, strings.Join(names, ", "), to)
	}
	if alwaysOn[from] {
		return fmt.Errorf("%q is in this agent's always_on_skills, which only the operator can edit: ask them to replace %q with %q there first, or the renamed skill would drop out of every turn", from, from, to)
	}
	return nil
}

// scheduleTriggers returns s's schedule: triggers as written.
func scheduleTriggers(s *skill.Skill) []string {
	var raw []string
	for _, t := range s.ParsedTriggers {
		if t.Type == skill.TriggerSchedule {
			raw = append(raw, fmt.Sprintf("%q", t.Raw))
		}
	}
	return raw
}

// dropScheduleTriggers removes the schedule: triggers a skill already had, so
// any edit retires them. A newly added one is kept for LintSkillWrite to refuse.
func dropScheduleTriggers(triggers, prior []string) []string {
	had := map[string]bool{}
	for _, raw := range prior {
		if t, err := skill.ParseTrigger(raw); err == nil && t.Type == skill.TriggerSchedule {
			had[t.Raw] = true
		}
	}
	var out []string
	for _, raw := range triggers {
		if !had[strings.TrimSpace(raw)] {
			out = append(out, raw)
		}
	}
	return out
}

// FormatSkillWarnings renders warnings as a suffix for a success message.
func FormatSkillWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	return "\nWarnings:\n- " + strings.Join(warnings, "\n- ")
}

// scheduleLookup keeps a nil scheduler a nil interface.
func (s *Server) scheduleLookup() ScheduleLookup {
	if s.deps.Sched == nil {
		return nil
	}
	return s.deps.Sched
}

// alwaysOnSkills returns the agent's always_on_skills set, or nil.
func (s *Server) alwaysOnSkills() map[string]bool {
	if s.deps.AlwaysOnSkills == nil {
		return nil
	}
	return s.deps.AlwaysOnSkills()
}
