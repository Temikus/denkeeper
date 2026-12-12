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
// agent. prior is the skill being replaced (nil on create). A non-nil error
// rejects the write; warnings are for the caller's result. A payload that
// doesn't parse is left for the write path to reject, so its error message is
// unchanged.
func LintSkillWrite(sched ScheduleLookup, agent string, prior *skill.Skill, payload string) ([]string, error) {
	next, err := skill.ParseFile("(payload)", []byte(payload))
	if err != nil {
		return nil, nil
	}
	if raw := scheduleTriggers(next); len(raw) > 0 {
		return nil, fmt.Errorf("skills no longer carry schedule: triggers (%s): a schedule names the skill it runs, so set the schedule's skill instead", strings.Join(raw, ", "))
	}

	if prior != nil && prior.Name != next.Name {
		if names := SchedulesForSkill(sched, agent, prior.Name); len(names) > 0 {
			return nil, fmt.Errorf("schedules still run %q (%s): point them at %q with schedule_update first, or the renamed skill would lose its schedules", prior.Name, strings.Join(names, ", "), next.Name)
		}
	}

	scheduled := len(SchedulesForSkill(sched, agent, next.Name)) > 0
	var warnings []string
	if prior != nil && next.Body != prior.Body && next.Version == prior.Version {
		warnings = append(warnings, fmt.Sprintf("body changed but version is still %q; bump it so telemetry can tell the revisions apart", next.Version))
	}
	if prior != nil {
		if dropped := scheduleTriggers(prior); len(dropped) > 0 {
			w := fmt.Sprintf("removed %s: a schedule names the skill it runs, and scheduled_by lists them", strings.Join(dropped, ", "))
			if len(next.ParsedTriggers) == 0 && !scheduled {
				w += "; with no trigger and no schedule, this skill now runs on every turn"
			}
			warnings = append(warnings, w)
		}
	}
	if next.MaxToolRounds == 0 && scheduled {
		warnings = append(warnings, "scheduled skill has no max_tool_rounds; unattended runs are bounded only by the agent's round limit")
	}
	return warnings, nil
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

// UnscheduleWarning returns a warning when deleting entry leaves its skill
// with no trigger and no other schedule, so it runs on every turn. Call it
// before the delete. getSkill looks a skill up on entry.Agent.
func UnscheduleWarning(sched ScheduleLookup, entry scheduler.Entry, getSkill func(string) (skill.Skill, bool)) string {
	if entry.Skill == "" || getSkill == nil {
		return ""
	}
	sk, ok := getSkill(entry.Skill)
	if !ok || len(sk.ParsedTriggers) > 0 {
		return ""
	}
	for _, name := range SchedulesForSkill(sched, entry.Agent, entry.Skill) {
		if name != entry.Name {
			return ""
		}
	}
	return fmt.Sprintf("skill %q has no trigger and no other schedule, so without %q it runs on every turn; pause the schedule instead, or give the skill a command: trigger", entry.Skill, entry.Name)
}
