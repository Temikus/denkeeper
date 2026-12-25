package skill

import "fmt"

// Override replaces one skill for a single non-live turn (an eval variant).
// Payload is the whole skill file; empty means the skill does not exist for
// that turn.
type Override struct {
	Name    string `json:"name"`
	Payload string `json:"payload,omitempty"`
}

// ApplyOverrides returns a copy of live with each override applied: replaced,
// added, or removed when its payload is empty. live is never modified. A
// replaced skill keeps the first live entry's Source, Dir and sub-files, since
// a payload carries only SKILL.md. LoadDir can load two files under one name,
// so every entry with that name goes: the override is the only one left.
func ApplyOverrides(live []Skill, ovs []Override) ([]Skill, error) {
	out := append([]Skill(nil), live...)
	for _, ov := range ovs {
		idx := -1
		kept := out[:0:0]
		for i := range out {
			if out[i].Name != ov.Name {
				kept = append(kept, out[i])
				continue
			}
			if idx < 0 {
				idx = len(kept)
				kept = append(kept, out[i])
			}
		}
		out = kept
		if ov.Payload == "" {
			if idx >= 0 {
				out = append(out[:idx], out[idx+1:]...)
			}
			continue
		}
		parsed, err := ParseFile("override:"+ov.Name, []byte(ov.Payload))
		if err != nil {
			return nil, fmt.Errorf("skill override %q: %w", ov.Name, err)
		}
		if parsed.Name != ov.Name {
			return nil, fmt.Errorf("skill override %q: payload names skill %q", ov.Name, parsed.Name)
		}
		if idx < 0 {
			out = append(out, *parsed)
			continue
		}
		parsed.Source, parsed.Dir, parsed.SubFileNames = out[idx].Source, out[idx].Dir, out[idx].SubFileNames
		out[idx] = *parsed
	}
	return out, nil
}
