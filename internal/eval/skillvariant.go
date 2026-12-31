package eval

import (
	"encoding/json"
	"strings"

	"github.com/Temikus/denkeeper/internal/agent"
)

// skillReadTools are the config-MCP tools whose results carry skill text.
// skill_list carries only descriptions, but a description is part of an edit.
var skillReadTools = map[string]bool{
	"skill_load": true, "skill_get": true, "skill_list": true, "skill_read_file": true,
}

// isSkillReadTool reports whether rec is a skill read on the agent's
// config-MCP server (registered as "config-<agent>"), matching a
// collision-qualified name (<server>__<tool>) too. An external server's tool
// of the same name is not one.
func isSkillReadTool(rec agent.ToolCallRecord) bool {
	if !strings.HasPrefix(rec.ServerName, "config-") {
		return false
	}
	name := rec.ToolName
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	return skillReadTools[name]
}

// skillUsed reports whether a turn reached the skill its variant changes, or,
// for a variant without its own change, any skill the run changes: its body
// was in the prompt, or a call read it by name.
func skillUsed(result *agent.TurnResult, ov Overlay) bool {
	if result == nil || len(ov.Skills) == 0 {
		return false
	}
	names := make(map[string]bool, len(ov.Skills))
	if ov.Skill != "" {
		names[ov.Skill] = true
	} else {
		for _, o := range ov.Skills {
			names[o.Name] = true
		}
	}
	for _, n := range result.Skills {
		if names[n] {
			return true
		}
	}
	for _, rec := range result.ToolCalls {
		if rec.Outcome != "ok" && rec.Outcome != "cached" || !isSkillReadTool(rec) {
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
