package eval

import (
	"encoding/json"
	"strings"

	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/skill"
)

// skillReadTools are the config-MCP tools whose results carry skill text.
// skill_list carries only descriptions, but a description is part of an edit.
var skillReadTools = map[string]bool{
	"skill_load": true, "skill_get": true, "skill_list": true, "skill_read_file": true,
}

// isSkillReadTool also matches a collision-qualified name (<server>__<tool>).
func isSkillReadTool(name string) bool {
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	return skillReadTools[name]
}

// skillUsed reports whether a turn reached a skill in ovs: its body was in
// the prompt, or a call read it by name.
func skillUsed(result *agent.TurnResult, ovs []skill.Override) bool {
	if result == nil || len(ovs) == 0 {
		return false
	}
	names := make(map[string]bool, len(ovs))
	for _, ov := range ovs {
		names[ov.Name] = true
	}
	for _, n := range result.Skills {
		if names[n] {
			return true
		}
	}
	for _, rec := range result.ToolCalls {
		if rec.Outcome != "ok" && rec.Outcome != "cached" || !isSkillReadTool(rec.ToolName) {
			continue
		}
		var args struct {
			Name  string `json:"name"`
			Skill string `json:"skill"`
		}
		if json.Unmarshal([]byte(rec.Arguments), &args) == nil && (names[args.Name] || names[args.Skill]) {
			return true
		}
	}
	return false
}
