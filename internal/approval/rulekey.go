package approval

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// operationKeyedTools are tools whose risk depends on one argument: a memory
// append is routine, a replace can wipe the section. Their auto-approve rules
// are keyed "tool:value", so approving an append never approves a replace.
// values must match what each tool's config MCP handler accepts.
var operationKeyedTools = map[string][]string{
	"persona_memory_manage": {"append", "remove", "replace"},
	"persona_update":        {"identity", "soul", "user", "memory"},
}

// operationValue decodes the argument a keyed tool's handler switches on, the
// way the handler reads it (struct decode, so key case folds the same way).
func operationValue(tool, arguments string) string {
	switch tool {
	case "persona_memory_manage":
		var a struct {
			Operation string `json:"operation"`
		}
		if json.Unmarshal([]byte(arguments), &a) != nil {
			return ""
		}
		return a.Operation
	case "persona_update":
		var a struct {
			Section string `json:"section"`
		}
		if json.Unmarshal([]byte(arguments), &a) != nil {
			return ""
		}
		return strings.TrimSpace(strings.ToLower(a.Section))
	}
	return ""
}

// RuleKey is the auto-approve rule a call matches: the tool name, or
// "tool:value" for an operation-keyed tool. It is "" for a keyed call with no
// known value, which no rule matches and no button can create a rule from.
func RuleKey(tool, arguments string) string {
	values, keyed := operationKeyedTools[tool]
	if !keyed {
		return tool
	}
	v := operationValue(tool, arguments)
	if !slices.Contains(values, v) {
		return ""
	}
	return tool + ":" + v
}

// RequestRuleKey is RuleKey for a submitted tool_call request, whose summary
// names the tool and whose payload holds the call's arguments.
func RequestRuleKey(req *Request) string {
	return RuleKey(ExtractToolName(req.Summary), req.Payload)
}

// ruleTool returns the tool a keyed rule key belongs to, or "" when key is
// not "tool:value" for an operation-keyed tool.
func ruleTool(key string) string {
	tool, _, ok := strings.Cut(key, ":")
	if !ok {
		return ""
	}
	if _, keyed := operationKeyedTools[tool]; !keyed {
		return ""
	}
	return tool
}

// ValidateRuleName checks a rule name typed by a person. allowBare accepts a
// bare operation-keyed tool name, which only config rules may use: there it
// means every operation. A runtime rule must name one, or it would match
// nothing.
func ValidateRuleName(name string, allowBare bool) error {
	tool, value, hasValue := strings.Cut(name, ":")
	values, keyed := operationKeyedTools[tool]
	if !keyed {
		return nil
	}
	if !hasValue {
		if allowBare {
			return nil
		}
		return fmt.Errorf("%s is auto-approved per operation: use one of %s", tool, keyedNames(tool, values))
	}
	if !slices.Contains(values, value) {
		return fmt.Errorf("unknown %s operation %q: use one of %s", tool, value, keyedNames(tool, values))
	}
	return nil
}

func keyedNames(tool string, values []string) string {
	names := make([]string, len(values))
	for i, v := range values {
		names[i] = tool + ":" + v
	}
	return strings.Join(names, ", ")
}
