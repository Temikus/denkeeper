package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/adapter"
	"github.com/Temikus/denkeeper/internal/approval"
	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/security"
	"github.com/Temikus/denkeeper/internal/tool"
)

type policyToolArgs struct {
	Value string `json:"value"`
}

// newPolicyTestEngine builds an engine whose tool server hosts one tool
// declared read-only ("read_thing") and one that is not ("write_thing"), so a
// single turn can exercise both sides of the suppression split. The counters
// report real handler invocations.
func newPolicyTestEngine(t *testing.T, responses []*llm.ChatResponse, tier string) (*Engine, *SQLiteMemoryStore, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	return newPolicyTestEngineWithProvider(t, &sequentialProvider{responses: responses}, tier)
}

// newPolicyTestEngineWithProvider is newPolicyTestEngine with the LLM provider
// supplied by the caller, for tests that assert on the request the engine
// actually put on the wire rather than only on what came back.
func newPolicyTestEngineWithProvider(t *testing.T, provider llm.Provider, tier string) (*Engine, *SQLiteMemoryStore, *atomic.Int64, *atomic.Int64) {
	t.Helper()

	var reads, writes atomic.Int64
	server := mcp.NewServer(&mcp.Implementation{Name: "policy-server", Version: "v1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "read_thing", Description: "reads"},
		func(_ context.Context, _ *mcp.CallToolRequest, args policyToolArgs) (*mcp.CallToolResult, any, error) {
			reads.Add(1)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "read " + args.Value}},
			}, nil, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "write_thing", Description: "writes"},
		func(_ context.Context, _ *mcp.CallToolRequest, args policyToolArgs) (*mcp.CallToolResult, any, error) {
			writes.Add(1)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "wrote " + args.Value}},
			}, nil, nil
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	toolMgr := tool.NewManager(testLogger(), config.MCPConfig{RequestTimeoutSecs: 10})
	if err := toolMgr.RegisterServer(context.Background(), "policy-tool", config.ToolConfig{
		Transport:       "sse",
		URL:             ts.URL,
		AllowLoopback:   true,
		IdempotentTools: []string{"read_thing"},
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	t.Cleanup(func() { _ = toolMgr.Close() })

	store, err := NewInMemoryStore()
	if err != nil {
		t.Fatalf("creating store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	costTracker := llm.NewCostTracker(llm.SessionLimits{Hard: 10.0}, nil)
	router := llm.NewRouter("mock", "test-model", costTracker)
	router.RegisterProvider(provider)

	permissions, err := security.NewPermissionEngine(tier)
	if err != nil {
		t.Fatalf("creating permissions: %v", err)
	}
	e := NewEngine("pamela", router, store, nil, permissions, nil, "test prompt", nil, toolMgr, nil, testLogger())
	return e, store, &reads, &writes
}

// toolCallResponse builds an LLM response requesting one tool call.
func toolCallResponse(id, name, args string) *llm.ChatResponse {
	return &llm.ChatResponse{
		ToolCalls: []llm.ToolCall{{
			ID:       id,
			Type:     "function",
			Function: llm.FunctionCall{Name: name, Arguments: args},
		}},
		FinishReason: "tool_calls",
		Model:        "test-model",
	}
}

func dryRunPolicy() ExecPolicy {
	return ExecPolicy{Kind: ExecDryRun, ConvID: "dryrun:test", AsOf: time.Date(2026, 7, 6, 10, 0, 0, 0, time.UTC)}
}

func TestDryRun_SuppressesWritesAndExecutesReads(t *testing.T) {
	e, _, reads, writes := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		toolCallResponse("c2", "read_thing", `{"value":"y"}`),
		{Content: "all done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if got := writes.Load(); got != 0 {
		t.Errorf("write_thing executed %d times, want 0 — the policy must suppress non-read-only tools", got)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("read_thing executed %d times, want 1 — read-only tools run for real", got)
	}
	if len(result.ToolCalls) != 2 {
		t.Fatalf("recorded %d tool calls, want 2", len(result.ToolCalls))
	}
	if got := result.ToolCalls[0].Outcome; got != outcomeSuppressed {
		t.Errorf("write outcome = %q, want %q", got, outcomeSuppressed)
	}
	if !result.ToolCalls[0].Success {
		t.Error("a suppressed call must not read as a failure — nothing is at fault")
	}
	assertNeutralStub(t, result.ToolCalls[0].Result, "write_thing")
	if got := result.ToolCalls[1].Outcome; got != "ok" {
		t.Errorf("read outcome = %q, want ok", got)
	}
	if result.Rounds != 2 {
		t.Errorf("Rounds = %d, want 2", result.Rounds)
	}
	if result.Response != "all done" {
		t.Errorf("Response = %q, want %q", result.Response, "all done")
	}
}

// An in-process config read is read-only but not memoisable. The policy must
// still run it, or every "what does /X do?" preview reads a suppression stub.
func TestDryRun_ExecutesInProcessReadOnlyTools(t *testing.T) {
	mgr := tool.NewManager(testLogger(), config.MCPConfig{RequestTimeoutSecs: 10})
	t.Cleanup(func() { _ = mgr.Close() })
	registerSatisfactionTools(t, mgr, "config", "skill_get", "skill_create")
	e := newSatisfactionEngine(t, mgr, nil, &sequentialProvider{responses: []*llm.ChatResponse{
		toolCallResponse("c1", "skill_get", `{}`),
		toolCallResponse("c2", "skill_create", `{}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}})

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if len(result.ToolCalls) != 2 {
		t.Fatalf("recorded %d tool calls, want 2", len(result.ToolCalls))
	}
	if got := result.ToolCalls[0]; got.Outcome != "ok" || got.Result != "ok" {
		t.Errorf("skill_get outcome/result = %q/%q, want it executed", got.Outcome, got.Result)
	}
	if got := result.ToolCalls[1].Outcome; got != outcomeSuppressed {
		t.Errorf("skill_create outcome = %q, want %q", got, outcomeSuppressed)
	}
}

// firstRequest returns the first ChatRequest the provider received, which is
// the one carrying the turn's assembled context.
func firstRequest(t *testing.T, p *capturingProvider) llm.ChatRequest {
	t.Helper()
	if len(p.requests) == 0 {
		t.Fatal("provider received no requests")
	}
	return p.requests[0]
}

// countContent reports how many messages carry exactly the given content.
func countContent(messages []llm.Message, content string) int {
	n := 0
	for _, m := range messages {
		if m.Content == content {
			n++
		}
	}
	return n
}

func TestDryRun_SendsTheTriggerMessageToTheModel(t *testing.T) {
	// A live turn's message reaches the model only because it is persisted and
	// read straight back as history. A policy turn persists nothing and loads no
	// history, so without an explicit hand-off the request is a system prompt
	// and nothing else — and a model given no prompt invents one, which is what
	// made a scheduled github-trending preview answer a question about creating
	// skills that nobody asked.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	const trigger = "[Scheduled: daily-github-trending | 2026-07-06T10:00:00+10:00 Australia/Sydney | 2026-W28]"
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{
		Text:        trigger,
		SkillName:   "daily-github-trending",
		IsScheduled: true,
	}, dryRunPolicy()); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	msgs := firstRequest(t, provider).Messages
	last := msgs[len(msgs)-1]
	if last.Role != "user" || last.Content != trigger {
		t.Errorf("last wire message = {%s, %q}, want {user, %q}", last.Role, last.Content, trigger)
	}
	if n := countContent(msgs, trigger); n != 1 {
		t.Errorf("trigger appeared %d times in the request, want exactly 1", n)
	}
}

func TestDryRun_HistoryFromPrecedesTheCurrentTurn(t *testing.T) {
	// HistoryFrom is the context *before* the turn, so borrowed messages come
	// first and the message being answered stays last. Getting this backwards
	// would ask the model to answer the borrowed conversation's final message.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}}
	e, store, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	ctx := context.Background()
	if err := store.GetOrCreateConversationByID(ctx, "chan:main", "telegram", "42"); err != nil {
		t.Fatalf("GetOrCreateConversationByID: %v", err)
	}
	for _, m := range []StoredMessage{
		{Role: "user", Content: "earlier question"},
		{Role: "assistant", Content: "earlier answer"},
	} {
		if _, err := store.AddMessage(ctx, "chan:main", m); err != nil {
			t.Fatalf("AddMessage: %v", err)
		}
	}

	policy := dryRunPolicy()
	policy.HistoryFrom = "chan:main"
	if _, err := e.DryRun(ctx, adapter.IncomingMessage{Text: "and now?"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	msgs := firstRequest(t, provider).Messages
	if len(msgs) != 4 {
		t.Fatalf("request carried %d messages, want 4 (system + 2 borrowed + the turn): %+v", len(msgs), msgs)
	}
	if msgs[0].Role != "system" {
		t.Errorf("message 0 role = %q, want system", msgs[0].Role)
	}
	// The two borrowed messages share a created_at to the second, so their
	// relative order is not the point — that they precede the turn is.
	for _, want := range []string{"earlier question", "earlier answer"} {
		if n := countContent(msgs[1:3], want); n != 1 {
			t.Errorf("borrowed message %q appeared %d times before the turn, want 1", want, n)
		}
	}
	if last := msgs[3]; last.Role != "user" || last.Content != "and now?" {
		t.Errorf("last message = {%s, %q}, want {user, \"and now?\"}", last.Role, last.Content)
	}
}

func TestLiveTurn_SendsTheUserMessageExactlyOnce(t *testing.T) {
	// The live path reads its user message back out of storage, so the explicit
	// hand-off must stay off there or every live turn would send it twice.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "hi", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	if _, err := e.Chat(context.Background(), adapter.IncomingMessage{
		Adapter: "api", ExternalID: "u1", Text: "hello",
	}); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	msgs := firstRequest(t, provider).Messages
	if n := countContent(msgs, "hello"); n != 1 {
		t.Errorf("live request carried the user message %d times, want exactly 1: %+v", n, msgs)
	}
}

func TestDryRun_PersistsNothing(t *testing.T) {
	e, store, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "read_thing", `{"value":"y"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	policy := dryRunPolicy()
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	ctx := context.Background()
	msgs, err := store.GetMessages(ctx, policy.ConvID, 50)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("stored %d messages, want 0", len(msgs))
	}

	calls, err := store.GetToolCalls(ctx, policy.ConvID)
	if err != nil {
		t.Fatalf("GetToolCalls: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("stored %d tool calls, want 0", len(calls))
	}

	stats, err := store.GetConversationStats(ctx, policy.ConvID)
	if err == nil && stats != nil {
		t.Errorf("conversation stats were written for a dry run: %+v", stats)
	}

	convs, total, err := store.ListConversations(ctx, SessionListOpts{Limit: 50})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if total != 0 || len(convs) != 0 {
		t.Errorf("dry run created %d conversation rows, want 0", total)
	}
}

func TestDryRun_PinsClockToAsOf(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	// A wall clock two months past as_of: a leaked e.now() would show here.
	e.now = func() time.Time { return time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC) }

	policy := dryRunPolicy()
	prompt := e.buildSystemPrompt(nil, adapter.IncomingMessage{}, &policy)
	if !strings.Contains(prompt.prompt, "Today is Monday 2026-07-06") {
		t.Errorf("system prompt should carry the pinned as_of date, got:\n%s", prompt.prompt)
	}
	if strings.Contains(prompt.prompt, "2026-09-30") {
		t.Error("system prompt leaked the wall clock instead of as_of")
	}
}

func TestDryRun_UnknownToolIsSuppressed(t *testing.T) {
	// Fail closed: the idempotency allowlist is the only "safe to execute"
	// signal, so anything it does not vouch for must not run.
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "mystery_tool", `{}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("recorded %d tool calls, want 1", len(result.ToolCalls))
	}
	if got := result.ToolCalls[0].Outcome; got != outcomeSuppressed {
		t.Errorf("unknown tool outcome = %q, want %q", got, outcomeSuppressed)
	}
	// An unclassified tool may be a read, so its stub must not claim success.
	assertNeutralStub(t, result.ToolCalls[0].Result, "mystery_tool")
}

// assertNeutralStub checks a suppressed call's result names the tool, keeps
// the [dry-run: prefix and does not claim the call succeeded.
func assertNeutralStub(t *testing.T, got, tool string) {
	t.Helper()
	if !strings.HasPrefix(got, "[dry-run:") {
		t.Errorf("suppressed result = %q, want the [dry-run: prefix", got)
	}
	if !strings.Contains(got, tool) {
		t.Errorf("suppressed result = %q, want it to name %s", got, tool)
	}
	for _, old := range []string{"assume success", "write suppressed"} {
		if strings.Contains(got, old) {
			t.Errorf("suppressed result = %q, must not say %q: the call may have been a read", got, old)
		}
	}
}

func TestSuppressedToolResult_TellsTheModelBothHalves(t *testing.T) {
	got := suppressedToolResult("search_emails")
	for _, want := range []string{
		`"search_emails" not executed`,
		"If this was a write, treat it as done.",
		"If it was a read, its result is unknown",
		"do not guess it or repeat the call, and carry on without it",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stub = %q, want it to contain %q", got, want)
		}
	}
}

func TestDryRun_ModelReceivesTheNeutralStub(t *testing.T) {
	// The record is what the transcript shows; the tool message is what the
	// model reads on the next round. Pin the second one.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy()); err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(provider.requests) < 2 {
		t.Fatalf("provider received %d requests, want 2", len(provider.requests))
	}
	var toolMsg *llm.Message
	for i, m := range provider.requests[1].Messages {
		if m.Role == "tool" && m.ToolCallID == "c1" {
			toolMsg = &provider.requests[1].Messages[i]
		}
	}
	if toolMsg == nil {
		t.Fatalf("second request carried no tool message for c1: %+v", provider.requests[1].Messages)
	}
	// The round's budget hint is appended after the stub, so match the prefix.
	if want := suppressedToolResult("write_thing"); !strings.HasPrefix(toolMsg.Content, want) {
		t.Errorf("tool message = %q, want it to start with %q", toolMsg.Content, want)
	}
	assertNeutralStub(t, toolMsg.Content, "write_thing")
}

func TestDryRun_SuppressedToolEndEventSaysNotExecuted(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	var ends []ChatEvent
	onEvent := func(ev ChatEvent) {
		if ev.Type == "tool_end" {
			ends = append(ends, ev)
		}
	}
	policy := dryRunPolicy()
	if _, err := e.chatWithApproval(context.Background(), adapter.IncomingMessage{Text: "go"}, &policy, onEvent); err != nil {
		t.Fatalf("chatWithApproval: %v", err)
	}
	if len(ends) != 1 {
		t.Fatalf("got %d tool_end events, want 1: %+v", len(ends), ends)
	}
	if got := ends[0].Text; got != "suppressed — not executed" {
		t.Errorf("tool_end text = %q, want %q", got, "suppressed — not executed")
	}
}

func TestDryRun_SuppressedResultIsNotCached(t *testing.T) {
	// A suppressed call executed nothing, so a later identical call must not
	// be told it has a "cached result from round N" that never existed.
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		toolCallResponse("c2", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	for i, rec := range result.ToolCalls {
		if rec.Outcome != outcomeSuppressed {
			t.Errorf("call %d outcome = %q, want %q", i, rec.Outcome, outcomeSuppressed)
		}
		if strings.Contains(rec.Result, "cached result") {
			t.Errorf("call %d served a cached result for a call that never executed", i)
		}
	}
}

func TestDryRun_SupervisedTierSkipsApproval(t *testing.T) {
	// approvals is nil here, but the tier is supervised: if the policy did not
	// disable the chain, an idempotent call would still take the supervised
	// path. The assertion that matters is that the turn completes without
	// blocking and the read executed.
	e, _, reads, writes := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "read_thing", `{"value":"y"}`),
		toolCallResponse("c2", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "supervised")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if got := reads.Load(); got != 1 {
		t.Errorf("read_thing executed %d times, want 1", got)
	}
	if got := writes.Load(); got != 0 {
		t.Errorf("write_thing executed %d times, want 0", got)
	}
	if result.Response != "done" {
		t.Errorf("Response = %q, want done", result.Response)
	}
}

func liveToolsPolicy() ExecPolicy {
	p := dryRunPolicy()
	p.LiveTools = true
	return p
}

func TestDryRun_LiveToolsExecutesWrites(t *testing.T) {
	e, _, _, writes := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, liveToolsPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if got := writes.Load(); got != 1 {
		t.Errorf("write_thing executed %d times, want 1", got)
	}
	if got := result.ToolCalls[0].Outcome; got != "ok" {
		t.Errorf("write outcome = %q, want ok", got)
	}
	if got := result.ToolCalls[0].Result; got != "wrote x" {
		t.Errorf("write result = %q, want the tool's real output", got)
	}
}

// A live call goes through the supervised chain exactly as a live turn would:
// an auto-approved write runs, and a call that would need a human (here the
// read, which has no rule) is denied, because a preview cannot ask one.
func TestDryRun_LiveToolsSupervisedUsesApprovalChain(t *testing.T) {
	e, _, reads, writes := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		toolCallResponse("c2", "read_thing", `{"value":"y"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "supervised")
	approvalStore, err := approval.NewInMemoryStore()
	if err != nil {
		t.Fatalf("creating approval store: %v", err)
	}
	t.Cleanup(func() { _ = approvalStore.Close() })
	mgr := approval.NewManager(approvalStore, testLogger())
	mgr.SetConfigRules(context.Background(), map[string][]string{"pamela": {"write_thing"}})
	e.approvals = mgr

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, liveToolsPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if got := writes.Load(); got != 1 {
		t.Errorf("auto-approved write_thing executed %d times, want 1", got)
	}
	if got := reads.Load(); got != 0 {
		t.Errorf("read_thing executed %d times, want 0: it has no rule and no human can approve it", got)
	}
	if got := result.ToolCalls[1].Outcome; got != outcomeDenied {
		t.Errorf("read outcome = %q, want %q", got, outcomeDenied)
	}
	if !strings.Contains(result.ToolCalls[1].Result, "a preview cannot ask one") {
		t.Errorf("denied result = %q, want the preview-specific reason", result.ToolCalls[1].Result)
	}
	pending, err := approvalStore.List(context.Background(), approval.StatusPending)
	if err != nil {
		t.Fatalf("ListPending: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("preview left %d pending approvals, want 0", len(pending))
	}
}

func TestEval_IgnoresLiveTools(t *testing.T) {
	e, _, _, writes := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	policy := liveToolsPolicy()
	policy.Kind = ExecEval
	policy.ConvID = "eval:r:t:0:v"
	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if got := writes.Load(); got != 0 {
		t.Errorf("write_thing executed %d times in an eval, want 0", got)
	}
	if got := result.ToolCalls[0].Outcome; got != outcomeSuppressed {
		t.Errorf("eval write outcome = %q, want %q", got, outcomeSuppressed)
	}
}

func TestDryRun_AuditEventsCarryPseudoIdentityAndSource(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "write_thing", `{"value":"x"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	auditor := &collectingAuditor{}
	e.SetAuditor(auditor)

	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy()); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if len(auditor.events) == 0 {
		t.Fatal("dry run emitted no audit events — full live-turn semantics are the default")
	}
	for _, ev := range auditor.events {
		if ev.Agent != "pamela#dryrun" {
			t.Errorf("event %s/%s agent = %q, want pamela#dryrun", ev.Category, ev.Action, ev.Agent)
		}
		if ev.Source != "dryrun" {
			t.Errorf("event %s/%s source = %q, want dryrun", ev.Category, ev.Action, ev.Source)
		}
		if ev.ConversationID != "dryrun:test" {
			t.Errorf("event %s/%s conversation = %q, want dryrun:test", ev.Category, ev.Action, ev.ConversationID)
		}
	}
}

func TestDryRun_SummaryAuditDropsPerRoundChatter(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "read_thing", `{"value":"y"}`),
		{Content: "done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	auditor := &collectingAuditor{}
	e.SetAuditor(auditor)

	policy := dryRunPolicy()
	policy.AuditMode = AuditSummary
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	for _, ev := range auditor.events {
		if ev.Status == "ok" && ev.Category != "eval" {
			t.Errorf("summary mode emitted an ok-status %s/%s event", ev.Category, ev.Action)
		}
	}
}

func TestLiveTurn_AuditEventsAreUnmarked(t *testing.T) {
	// The zero-footprint guarantee: a user who never runs a dry run sees no
	// change in the audit trail.
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "hi", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	auditor := &collectingAuditor{}
	e.SetAuditor(auditor)

	if _, err := e.Chat(context.Background(), adapter.IncomingMessage{
		Adapter: "api", ExternalID: "u1", Text: "hello",
	}); err != nil {
		t.Fatalf("Chat: %v", err)
	}

	if len(auditor.events) == 0 {
		t.Fatal("live turn emitted no audit events")
	}
	for _, ev := range auditor.events {
		if strings.Contains(ev.Agent, "#") {
			t.Errorf("live event %s/%s carries a pseudo-identity %q", ev.Category, ev.Action, ev.Agent)
		}
		if ev.Source == "dryrun" || ev.Source == "eval" {
			t.Errorf("live event %s/%s carries policy source %q", ev.Category, ev.Action, ev.Source)
		}
	}
}

func TestDryRun_RejectsLivePolicy(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "hi", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, ExecPolicy{ConvID: "dryrun:x"}); err == nil {
		t.Error("DryRun with a live policy should fail — it would persist a real turn")
	}
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, ExecPolicy{Kind: ExecDryRun}); err == nil {
		t.Error("DryRun without a conversation identity should fail")
	}
}

func TestExecPolicy_AuditAgent(t *testing.T) {
	cases := []struct {
		name   string
		policy *ExecPolicy
		want   string
	}{
		{"live", nil, "pamela"},
		{"dry run", &ExecPolicy{Kind: ExecDryRun}, "pamela#dryrun"},
		{"eval variant", &ExecPolicy{Kind: ExecEval, Variant: "candidate"}, "pamela#eval:candidate"},
		{"eval incumbent", &ExecPolicy{Kind: ExecEval}, "pamela#eval"},
	}
	for _, tc := range cases {
		if got := tc.policy.auditAgent("pamela"); got != tc.want {
			t.Errorf("%s: auditAgent() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDryRun_ModelOverrideDoesNotMutateTheEngineRouter(t *testing.T) {
	// The router is shared by every turn on an agent. If an override mutated it
	// instead of cloning, a preview would silently retarget the model of a live
	// turn already in flight — the reason WithModel exists.
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	before := e.router.DefaultModel()

	policy := dryRunPolicy()
	policy.Model = "some/other-model"
	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if after := e.router.DefaultModel(); after != before {
		t.Errorf("engine router model = %q after an override, want %q unchanged", after, before)
	}
	if result.RequestedModel != "some/other-model" {
		t.Errorf("RequestedModel = %q, want the override recorded", result.RequestedModel)
	}
}

func TestRouterFor_ReturnsEngineRouterWithoutOverride(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop"},
	}, "autonomous")

	if got := e.routerFor(nil); got != e.router {
		t.Error("a live turn must use the engine's own router, not a clone")
	}
	if got := e.routerFor(&ExecPolicy{Kind: ExecDryRun}); got != e.router {
		t.Error("a policy with no model override must reuse the engine router")
	}
	clone := e.routerFor(&ExecPolicy{Kind: ExecDryRun, Model: "other/model"})
	if clone == e.router {
		t.Error("a model override must produce a distinct router")
	}
	if clone.DefaultModel() != "other/model" {
		t.Errorf("clone model = %q, want other/model", clone.DefaultModel())
	}
}

// ---------------------------------------------------------------------------
// Stage B engine deltas: pinned history, provider overlay, stop reason
// ---------------------------------------------------------------------------

func TestDryRun_InlineHistoryPrecedesTheCurrentTurn(t *testing.T) {
	// Same ordering contract as HistoryFrom — pinned context first, the message
	// being answered last — but sourced from the caller rather than the store.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	policy := dryRunPolicy()
	policy.History = []StoredMessage{
		{Role: "user", Content: "pinned question"},
		{Role: "assistant", Content: "pinned answer"},
	}
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "and now?"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	msgs := firstRequest(t, provider).Messages
	if len(msgs) != 4 {
		t.Fatalf("request carried %d messages, want 4 (system + 2 pinned + the turn): %+v", len(msgs), msgs)
	}
	if msgs[1].Content != "pinned question" || msgs[2].Content != "pinned answer" {
		t.Errorf("pinned history not replayed in order: %+v", msgs)
	}
	last := msgs[len(msgs)-1]
	if last.Role != "user" || last.Content != "and now?" {
		t.Errorf("last wire message = {%s, %q}, want {user, \"and now?\"}", last.Role, last.Content)
	}
}

func TestDryRun_InlineHistoryWinsOverHistoryFrom(t *testing.T) {
	// A saved eval task carries the window that preceded it. If HistoryFrom won,
	// the task would silently re-scope itself to whatever the source conversation
	// looks like at run time — the drift the pinned field exists to prevent.
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}}
	e, store, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	ctx := context.Background()
	if err := store.GetOrCreateConversationByID(ctx, "chan:main", "telegram", "42"); err != nil {
		t.Fatalf("GetOrCreateConversationByID: %v", err)
	}
	if _, err := store.AddMessage(ctx, "chan:main", StoredMessage{Role: "user", Content: "live drift"}); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	policy := dryRunPolicy()
	policy.HistoryFrom = "chan:main"
	policy.History = []StoredMessage{{Role: "user", Content: "pinned question"}}
	if _, err := e.DryRun(ctx, adapter.IncomingMessage{Text: "and now?"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	msgs := firstRequest(t, provider).Messages
	if countContent(msgs, "live drift") != 0 {
		t.Errorf("request carried the live conversation's message; pinned history must win: %+v", msgs)
	}
	if countContent(msgs, "pinned question") != 1 {
		t.Errorf("pinned history missing from the request: %+v", msgs)
	}
}

func TestDryRun_EmptyInlineHistoryFallsBackToHistoryFrom(t *testing.T) {
	provider := &capturingProvider{responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "test-model"},
	}}
	e, store, _, _ := newPolicyTestEngineWithProvider(t, provider, "autonomous")

	ctx := context.Background()
	if err := store.GetOrCreateConversationByID(ctx, "chan:main", "telegram", "42"); err != nil {
		t.Fatalf("GetOrCreateConversationByID: %v", err)
	}
	if _, err := store.AddMessage(ctx, "chan:main", StoredMessage{Role: "user", Content: "borrowed"}); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	policy := dryRunPolicy()
	policy.HistoryFrom = "chan:main"
	policy.History = nil
	if _, err := e.DryRun(ctx, adapter.IncomingMessage{Text: "and now?"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if countContent(firstRequest(t, provider).Messages, "borrowed") != 1 {
		t.Error("nil History should leave the HistoryFrom path untouched")
	}
}

// namedProvider is a capturingProvider with a settable name, for asserting
// which of two registered providers a turn actually reached.
type namedProvider struct {
	name      string
	responses []*llm.ChatResponse
	callIndex int
	requests  []llm.ChatRequest
}

func (n *namedProvider) Name() string { return n.name }
func (n *namedProvider) ChatCompletion(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	n.requests = append(n.requests, req)
	if n.callIndex >= len(n.responses) {
		return nil, fmt.Errorf("no more mock responses (call %d)", n.callIndex)
	}
	resp := n.responses[n.callIndex]
	n.callIndex++
	return resp, nil
}
func (n *namedProvider) HealthCheck(_ context.Context) error { return nil }

func TestDryRun_ProviderOverrideRoutesElsewhereWithoutMutatingTheEngineRouter(t *testing.T) {
	primary := &namedProvider{name: "mock", responses: []*llm.ChatResponse{
		{Content: "from primary", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, primary, "autonomous")

	candidate := &namedProvider{name: "candidate-provider", responses: []*llm.ChatResponse{
		{Content: "from candidate", FinishReason: "stop", Model: "test-model"},
	}}
	e.router.RegisterProvider(candidate)
	before := e.router.DefaultProvider()

	policy := dryRunPolicy()
	policy.Provider = "candidate-provider"
	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if result.Response != "from candidate" {
		t.Errorf("response = %q, want the candidate provider's", result.Response)
	}
	if len(primary.requests) != 0 {
		t.Errorf("primary provider received %d requests, want 0", len(primary.requests))
	}
	if after := e.router.DefaultProvider(); after != before {
		t.Errorf("engine router provider = %q after an override, want %q unchanged", after, before)
	}
}

func TestDryRun_ModelAndProviderOverridesCompose(t *testing.T) {
	primary := &namedProvider{name: "mock", responses: []*llm.ChatResponse{
		{Content: "from primary", FinishReason: "stop", Model: "test-model"},
	}}
	e, _, _, _ := newPolicyTestEngineWithProvider(t, primary, "autonomous")

	candidate := &namedProvider{name: "candidate-provider", responses: []*llm.ChatResponse{
		{Content: "ok", FinishReason: "stop", Model: "candidate-model"},
	}}
	e.router.RegisterProvider(candidate)

	policy := dryRunPolicy()
	policy.Provider = "candidate-provider"
	policy.Model = "candidate-model"
	if _, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, policy); err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if len(candidate.requests) != 1 {
		t.Fatalf("candidate provider received %d requests, want 1", len(candidate.requests))
	}
	if got := candidate.requests[0].Model; got != "candidate-model" {
		t.Errorf("candidate saw model %q, want \"candidate-model\"", got)
	}
}

func TestDryRun_StopReasonEmptyOnCleanFinish(t *testing.T) {
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		{Content: "all done", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.StopReason != "" {
		t.Errorf("StopReason = %q, want empty on a clean finish", result.StopReason)
	}
}

func TestDryRun_StopReasonSurfacesMaxRounds(t *testing.T) {
	// A one-round budget with the model still asking for tools: the loop stops,
	// degrades to a wrap-up round, and the caller must be able to tell that the
	// answer is a wrap-up without scraping the honesty marker out of the text.
	e, _, _, _ := newPolicyTestEngine(t, []*llm.ChatResponse{
		toolCallResponse("c1", "read_thing", `{"value":"a"}`),
		toolCallResponse("c2", "read_thing", `{"value":"b"}`),
		{Content: "wrapped up", FinishReason: "stop", Model: "test-model"},
	}, "autonomous")
	e.SetMaxToolRounds(1)

	result, err := e.DryRun(context.Background(), adapter.IncomingMessage{Text: "go"}, dryRunPolicy())
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.StopReason != "max_rounds" {
		t.Errorf("StopReason = %q, want \"max_rounds\"", result.StopReason)
	}
}

func TestLoopStopReason_SlugIsMachineReadableAndStringIsProse(t *testing.T) {
	// String feeds the user-facing "[engine: turn ended early — …]" marker and
	// must stay prose; slug is what consumers group by. Asserting both together
	// so a future edit cannot quietly collapse them into one.
	cases := []struct {
		reason     loopStopReason
		wantSlug   string
		wantString string
	}{
		{stopNone, "", "none"},
		{stopRepeatedCalls, "repeated_calls", "repeated identical tool calls"},
		{stopMaxRounds, "max_rounds", "tool-call round budget exhausted"},
		{stopRequested, "stop_requested", "stop requested"},
		{stopCancelled, "cancelled", "cancelled at your request"},
	}
	for _, tc := range cases {
		if got := tc.reason.slug(); got != tc.wantSlug {
			t.Errorf("slug() = %q, want %q", got, tc.wantSlug)
		}
		if got := tc.reason.String(); got != tc.wantString {
			t.Errorf("String() = %q, want %q", got, tc.wantString)
		}
	}
}
