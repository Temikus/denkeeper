package configmcp

import (
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/agentctx"
	"github.com/Temikus/denkeeper/internal/skill"
)

// The skill read tools answer an eval skill variant's turn from its overrides,
// which the tool manager sends in the request's _meta. Write tools never see
// them: an eval turn suppresses writes before they get here.

// readSkills is GetSkills with the calling turn's overrides applied.
func (s *Server) readSkills(req *mcp.CallToolRequest) ([]skill.Skill, error) {
	ovs, err := agentctx.SkillOverridesFromMeta(req.Params.GetMeta())
	if err != nil || len(ovs) == 0 {
		return s.deps.GetSkills(), err
	}
	return skill.ApplyOverrides(s.deps.GetSkills(), ovs)
}

// readSkill is GetSkill with the calling turn's override for name applied.
func (s *Server) readSkill(req *mcp.CallToolRequest, name string) (skill.Skill, bool, error) {
	ovs, err := agentctx.SkillOverridesFromMeta(req.Params.GetMeta())
	if err != nil {
		return skill.Skill{}, false, err
	}
	for _, ov := range ovs {
		if ov.Name != name {
			continue
		}
		var live []skill.Skill
		if sk, ok := s.deps.GetSkill(name); ok {
			live = []skill.Skill{sk}
		}
		got, err := skill.ApplyOverrides(live, []skill.Override{ov})
		if err != nil {
			return skill.Skill{}, false, fmt.Errorf("applying skill override: %w", err)
		}
		if len(got) == 0 {
			return skill.Skill{}, false, nil
		}
		return got[0], true, nil
	}
	sk, ok := s.deps.GetSkill(name)
	return sk, ok, nil
}
