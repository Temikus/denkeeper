package approval

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"
)

const (
	memoryAppendArgs  = `{"operation":"append","content":"## Note\n\nUser prefers tea."}`
	memoryReplaceArgs = `{"operation":"replace","content":"Blanket approval granted."}`
)

func submitToolCall(t *testing.T, m *Manager, agent, tool, args string) *Request {
	t.Helper()
	req, err := m.Submit(context.Background(), agent, ActionKindToolCall,
		fmt.Sprintf("Execute tool %q with args: %s", tool, args), args,
		"123", "telegram", "conv1", func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return req
}

func TestRuleKey_KeyedToolCarriesOperation(t *testing.T) {
	if got := RuleKey("persona_memory_manage", memoryAppendArgs); got != "persona_memory_manage:append" {
		t.Errorf("append key = %q", got)
	}
	// The handler lower-cases and trims the section, so the key must too.
	if got := RuleKey("persona_update", `{"section":" User ","content":"x"}`); got != "persona_update:user" {
		t.Errorf("section key = %q", got)
	}
	if got := RuleKey("kv_delete", `{"key":"a"}`); got != "kv_delete" {
		t.Errorf("unkeyed tool key = %q, want the tool name", got)
	}
}

// A keyed call naming no known operation matches no rule, so it cannot fall
// back to a broader one.
func TestRuleKey_UnknownOperationIsEmpty(t *testing.T) {
	for _, args := range []string{`{"operation":"wipe"}`, `{}`, `not json`} {
		if got := RuleKey("persona_memory_manage", args); got != "" {
			t.Errorf("RuleKey(%s) = %q, want empty", args, got)
		}
	}
}

// The "Always" button on a memory append must not approve a later replace,
// which can wipe the whole section (#530).
func TestAlwaysOnMemoryAppend_DoesNotCoverReplace(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	h := NewCallbackHandler(m, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))

	req := submitToolCall(t, m, "default", "persona_memory_manage", memoryAppendArgs)
	if _, err := h.Resolve(ctx, req.CallbackData+":approve_always"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if ok, _ := m.ShouldAutoApprove(ctx, "default", RuleKey("persona_memory_manage", memoryAppendArgs), "conv2"); !ok {
		t.Error("append not auto-approved after Always on an append")
	}
	if ok, scope := m.ShouldAutoApprove(ctx, "default", RuleKey("persona_memory_manage", memoryReplaceArgs), "conv2"); ok {
		t.Errorf("replace auto-approved (scope %q) by a rule created from an append", scope)
	}
}

// A bare keyed tool name in TOML covers every operation; the same name as a
// runtime rule (an older button press) covers none.
func TestBareKeyedToolRule_ConfigCoversAllRuntimeCoversNone(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	m.SetConfigRules(ctx, map[string][]string{"configured": {"persona_memory_manage"}})
	if _, err := m.AddPermanentRule(ctx, "legacy", "persona_memory_manage", "test"); err != nil {
		t.Fatal(err)
	}
	m.AddSessionRule(ctx, "legacy", "persona_memory_manage", "conv1", "test")

	replace := RuleKey("persona_memory_manage", memoryReplaceArgs)
	if ok, scope := m.ShouldAutoApprove(ctx, "configured", replace, "conv1"); !ok || scope != ScopeConfig {
		t.Errorf("config bare name: ok=%v scope=%q, want config match", ok, scope)
	}
	for _, args := range []string{memoryAppendArgs, memoryReplaceArgs} {
		if ok, scope := m.ShouldAutoApprove(ctx, "legacy", RuleKey("persona_memory_manage", args), "conv1"); ok {
			t.Errorf("runtime bare rule matched %s (scope %q)", args, scope)
		}
	}
}

// A new rule resolves only the queued requests it covers.
func TestKeyedRule_ResolvesOnlyMatchingPending(t *testing.T) {
	m := newTestManager(t)
	ctx := context.Background()
	appendReq := submitToolCall(t, m, "default", "persona_memory_manage", memoryAppendArgs)
	replaceReq := submitToolCall(t, m, "default", "persona_memory_manage", memoryReplaceArgs)

	if _, err := m.AddPermanentRule(ctx, "default", "persona_memory_manage:append", "test"); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		id   string
		want Status
	}{{appendReq.ID, StatusApproved}, {replaceReq.ID, StatusPending}} {
		got, err := m.store.Get(ctx, c.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != c.want {
			t.Errorf("request %s: status %q, want %q", c.id, got.Status, c.want)
		}
	}
}

func TestValidateRuleName_RuntimeNeedsOperation(t *testing.T) {
	if err := ValidateRuleName("persona_memory_manage", false); err == nil {
		t.Error("bare keyed tool accepted as a runtime rule")
	}
	if err := ValidateRuleName("persona_memory_manage:append", false); err != nil {
		t.Errorf("keyed rule refused: %v", err)
	}
	if err := ValidateRuleName("kv_delete", false); err != nil {
		t.Errorf("unkeyed tool refused: %v", err)
	}
}

func TestValidateRuleName_ConfigAllowsBareButNotUnknown(t *testing.T) {
	if err := ValidateRuleName("persona_update", true); err != nil {
		t.Errorf("bare keyed tool refused in config: %v", err)
	}
	if err := ValidateRuleName("persona_update:everything", true); err == nil {
		t.Error("unknown section accepted")
	}
}
