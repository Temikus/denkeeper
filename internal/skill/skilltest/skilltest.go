// Package skilltest provides constructors for building skill.Skill values in
// tests. It lives in its own package (rather than a _test.go file) so that
// tests in other packages can use it, and because nothing in the production
// build graph imports it, it is never linked into the shipped binary.
//
// Always prefer these constructors over a bare skill.Skill{} literal when the
// skill declares triggers: skill.MatchSkills keys off ParsedTriggers, so a
// literal that sets Triggers but leaves ParsedTriggers nil is treated as
// "no triggers" and its command silently never matches.
package skilltest

import "github.com/Temikus/denkeeper/internal/skill"

// New constructs a Skill with parsed triggers for use in tests.
// Panics if any trigger string is invalid.
func New(name, description string, triggers []string, body string) skill.Skill {
	parsed, err := skill.ParseTriggers(triggers)
	if err != nil {
		panic("skilltest.New: " + err.Error())
	}
	return skill.Skill{
		Name:           name,
		Description:    description,
		Triggers:       triggers,
		ParsedTriggers: parsed,
		Body:           body,
	}
}

// NewVersioned is New with an explicit Version, for tests that assert on the
// version field. Panics if any trigger string is invalid.
func NewVersioned(name, description, version string, triggers []string, body string) skill.Skill {
	s := New(name, description, triggers, body)
	s.Version = version
	return s
}

// NewWithRequiresTools is New with an explicit requires.tools declaration, for
// tests that exercise tool-requirement gating. Like MaxToolRounds, Requires has
// no parsed companion field, so assigning it directly on a value from New is
// equally safe. Panics if any trigger string is invalid.
func NewWithRequiresTools(name, description string, triggers []string, body string, tools []string) skill.Skill {
	s := New(name, description, triggers, body)
	s.Requires = skill.SkillRequires{Tools: tools}
	return s
}

// NewWithRoundCap is New with an explicit MaxToolRounds, for tests that
// exercise the per-skill tool-round cap. Unlike Triggers, MaxToolRounds has no
// parsed companion field, so assigning it directly on a value from New is
// equally safe — this constructor just keeps such tests to one line. Panics if
// any trigger string is invalid.
func NewWithRoundCap(name, description string, triggers []string, body string, maxRounds int) skill.Skill {
	s := New(name, description, triggers, body)
	s.MaxToolRounds = maxRounds
	return s
}

// NewWithOutputCap is New with an explicit MaxOutputTokens, for tests that
// exercise the per-skill output-token cap. Like MaxToolRounds it has no parsed
// companion field. Panics if any trigger string is invalid.
func NewWithOutputCap(name, description string, triggers []string, body string, maxOutputTokens int) skill.Skill {
	s := New(name, description, triggers, body)
	s.MaxOutputTokens = maxOutputTokens
	return s
}
