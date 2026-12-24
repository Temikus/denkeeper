package api

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/eval"
	"github.com/Temikus/denkeeper/internal/skill"
)

// evalSkillInput is a candidate skill for one variant: the whole skill file.
type evalSkillInput struct {
	// Name is the skill the candidate replaces, or adds when no such skill
	// exists. It must match the name in the payload's frontmatter.
	Name string `json:"name"`
	// Payload is the complete skill file, frontmatter included.
	Payload string `json:"payload"`
}

// variantOverlay builds a variant's own change, before freezeEvalSkills. A
// variant changes one thing, so a result has one cause.
func (s *Server) variantOverlay(in evalVariantInput) (eval.Overlay, string) {
	ov := eval.Overlay{Model: in.LLMModel, Provider: in.LLMProvider}
	if in.Skill == nil {
		return ov, ""
	}
	if in.LLMModel != "" || in.LLMProvider != "" {
		return ov, "change a model or a skill, not both; use two variants"
	}
	if errMsg := s.checkEvalSkill(in.Skill); errMsg != "" {
		return ov, errMsg
	}
	ov.Skill = in.Skill.Name
	ov.Skills = []skill.Override{{Name: in.Skill.Name, Payload: in.Skill.Payload}}
	return ov, ""
}

// checkEvalSkill validates a candidate skill, returning a client-error message.
func (s *Server) checkEvalSkill(in *evalSkillInput) string {
	if err := configmcp.ValidateSkillName(in.Name); err != nil {
		return fmt.Sprintf("skill name: %v", err)
	}
	if strings.TrimSpace(in.Payload) == "" {
		return "skill payload is required; a variant cannot remove a skill"
	}
	if limit := s.skillMaxBytes(); limit > 0 && len(in.Payload) > limit {
		return fmt.Sprintf("skill payload is %d bytes, over the %d-byte limit", len(in.Payload), limit)
	}
	parsed, err := skill.ParseFile(in.Name, []byte(in.Payload))
	if err != nil {
		return fmt.Sprintf("skill payload: %v", err)
	}
	if parsed.Name != in.Name {
		return fmt.Sprintf("skill payload names %q, not %q; a variant cannot rename a skill", parsed.Name, in.Name)
	}
	return ""
}

// freezeEvalSkills gives every variant the skill files it runs. Each skill any
// variant changes is snapshotted from the live agent once, here, and every
// variant without its own candidate for that skill runs the snapshot. A
// skill edited while the run is in flight therefore reaches neither side, and
// a rerun of the stored variants reproduces the run.
func freezeEvalSkills(e *agent.Engine, overlays []eval.Overlay) error {
	var targets []string
	for _, ov := range overlays {
		if ov.Skill != "" && !slices.Contains(targets, ov.Skill) {
			targets = append(targets, ov.Skill)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	live := make(map[string]string, len(targets))
	for _, name := range targets {
		payload, err := liveSkillPayload(e, name)
		if err != nil {
			return fmt.Errorf("snapshotting skill %q: %w", name, err)
		}
		live[name] = payload
	}
	for i := range overlays {
		frozen := make([]skill.Override, 0, len(targets))
		for _, name := range targets {
			payload := live[name]
			if overlays[i].Skill == name {
				// A variant carries one skill override until here: its candidate.
				payload = overlays[i].Skills[0].Payload
			}
			frozen = append(frozen, skill.Override{Name: name, Payload: payload})
		}
		overlays[i].Skills = frozen
	}
	return nil
}

// liveSkillPayload reads the file behind the agent's loaded skill, or ""
// when the agent has no such skill. A global skill is read from its source.
func liveSkillPayload(e *agent.Engine, name string) (string, error) {
	sk, loaded := e.GetSkill(name)
	if !loaded {
		return "", nil
	}
	var (
		content string
		ok      bool
		err     error
	)
	if dir := e.SkillsDir(); dir != "" {
		if content, ok, err = configmcp.ReadSkillFile(dir, name); err != nil {
			return "", err
		}
	}
	if !ok {
		if sk.Source == "" {
			return "", fmt.Errorf("the loaded skill has no file to read")
		}
		data, err := os.ReadFile(sk.Source) // #nosec G304 -- path of a skill the agent loaded
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", sk.Source, err)
		}
		content = string(data)
	}
	payload := configmcp.SkillPayloadFromFile(content)
	parsed, err := skill.ParseFile(name, []byte(payload))
	if err != nil {
		return "", fmt.Errorf("the skill file no longer parses: %w", err)
	}
	if parsed.Name != name {
		return "", fmt.Errorf("the skill file now names %q", parsed.Name)
	}
	return payload, nil
}
