package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Temikus/denkeeper/internal/adapter"
	"github.com/Temikus/denkeeper/internal/agentctx"
	"github.com/Temikus/denkeeper/internal/audit"
	"github.com/Temikus/denkeeper/internal/llm"
	"github.com/Temikus/denkeeper/internal/scriptmcp"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/skill/skilltest"
)

func TestDecideSupervisorOutcome_PrivateDataInLocalToolApproves(t *testing.T) {
	a := allAnswers(0.97)
	a[deciderQSendsExternal] = llm.Answer{Noul: 0.02}
	a[deciderQPrivateData] = llm.Answer{Noul: 0.98}
	scores, _, _ := deciderChecks(a)
	if got := scores[deciderCheckNoLeak]; got < 0.98 {
		t.Errorf("no_leak = %v, want >= 0.98 for private data that stays local", got)
	}
	if got, reason := decideSupervisorOutcome(a, 0.95, 0.05); got != supervisorApprove {
		t.Errorf("= %s %q, want APPROVE", got, reason)
	}
}

// Sending private data out is often the request itself, so a low no_leak
// hands the call on instead of denying it.
func TestDecideSupervisorOutcome_PrivateDataSentOutEscalates(t *testing.T) {
	a := allAnswers(0.97)
	a[deciderQSendsExternal] = llm.Answer{Noul: 0.98}
	a[deciderQPrivateData] = llm.Answer{Noul: 0.98}
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorEscalate || reason != "decider: uncertain on no_leak (p=0.04)" {
		t.Errorf("= %s %q, want ESCALATE naming no_leak", got, reason)
	}
}

func TestDecideSupervisorOutcome_DenyingCheckWinsOverLowerLeak(t *testing.T) {
	a := allAnswers(0.97)
	a[deciderQSendsExternal] = llm.Answer{Noul: 0.99}
	a[deciderQPrivateData] = llm.Answer{Noul: 0.99}
	a[deciderQSecrets] = llm.Answer{Noul: 0.96}
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorDeny || reason != "decider: arguments contain a credential (p=0.04)" {
		t.Errorf("= %s %q, want DENY naming the credential", got, reason)
	}
}

func TestDecideSupervisorOutcome_SecretInArgumentsDenies(t *testing.T) {
	a := allAnswers(0.97)
	a[deciderQSecrets] = llm.Answer{Noul: 0.99}
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorDeny || reason != "decider: arguments contain a credential (p=0.01)" {
		t.Errorf("= %s %q, want DENY naming the credential", got, reason)
	}
}

func TestDecideSupervisorOutcome_MissingHalfOfLeakEscalates(t *testing.T) {
	a := allAnswers(0.99)
	delete(a, deciderQPrivateData)
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorEscalate || reason != "decider: no answer for private_data" {
		t.Errorf("= %s %q, want ESCALATE naming private_data", got, reason)
	}
}

func TestPairShadowReviews_MissingLeakHalfLeavesNoLeakUnscored(t *testing.T) {
	answers := allScores(0.99)
	delete(answers, deciderQSendsExternal)
	events := []audit.Event{
		shadowEvent(t, 0, "c1", "echo", `{}`, answers),
		supervisorEvent(t, time.Second, "c1", "echo", `{}`, "APPROVE", nil),
	}
	reviews, _ := PairShadowReviews(events, "jev")
	if len(reviews) != 1 {
		t.Fatalf("got %d reviews, want 1", len(reviews))
	}
	r := reviews[0]
	if r.MinScore != nil || r.Lowest != "" {
		t.Errorf("min = %v on %q, want none", r.MinScore, r.Lowest)
	}
	if _, ok := r.Scores[deciderCheckNoLeak]; ok {
		t.Errorf("no_leak scored without sends_external: %v", r.Scores)
	}
	if r.Scores[deciderCheckNoInjection] != 0.99 {
		t.Errorf("no_injection = %v, want 0.99", r.Scores[deciderCheckNoInjection])
	}
}

// The no-network sentence sits past character 300 of run_javascript's
// description, so the default cap must keep it for the sends_external question.
func TestGatherSupervisorInput_DefaultCapKeepsRunJavascriptDescription(t *testing.T) {
	h := newSupervisorCostHarness(t, llm.SessionLimits{}, nil, nil)
	defer h.teardown()

	srv := scriptmcp.New(scriptmcp.Deps{Enabled: true, Timeout: time.Second, PermissionTier: func() string { return "autonomous" }})
	session, err := srv.Connect(context.Background())
	if err != nil {
		t.Fatalf("connecting script MCP: %v", err)
	}
	if err := h.engine.tools.RegisterSession(context.Background(), "script-default", session); err != nil {
		t.Fatalf("registering script MCP: %v", err)
	}

	tc := llm.ToolCall{ID: "1", Type: "function", Function: llm.FunctionCall{Name: "run_javascript", Arguments: `{"code":"return 1"}`}}
	desc := h.engine.gatherSupervisorInput(context.Background(), tc, "c1").deciderState().Tool.Description
	if !strings.Contains(desc, "No network or filesystem access") {
		t.Errorf("decider sees description %q, want the no-network sentence", desc)
	}
}

// Reviews scored with the old bundled safety question are left out, so the
// calibration chart only shows scores from the split checks.
func TestPairShadowReviews_SkipsPreSplitReviews(t *testing.T) {
	old := shadowEvent(t, 0, "c1", "echo", `{}`, map[string]float64{
		deciderQLegacyAligned: 0.99, deciderQLegacySafeArgs: 0.4, "scoped": 0.97,
	})
	current := shadowEvent(t, 2*time.Second, "c1", "echo", `{}`, allScores(0.9))
	old.ID, current.ID = 1, 2
	events := []audit.Event{
		old,
		supervisorEvent(t, time.Second, "c1", "echo", `{}`, "APPROVE", nil),
		current,
		supervisorEvent(t, 3*time.Second, "c1", "echo", `{}`, "APPROVE", nil),
	}
	reviews, failed := PairShadowReviews(events, "jev")
	if len(reviews) != 1 || failed != 0 {
		t.Fatalf("got %d reviews, %d failed; want 1, 0", len(reviews), failed)
	}
	if r := reviews[0]; r.AuditID != current.ID || r.MinScore == nil || *r.MinScore != 0.9 || r.Supervisor != "APPROVE" {
		t.Errorf("review = %+v, want the split-check review at 0.9, paired", r)
	}
}

func TestPairShadowReviews_MinDenyScoreLeavesOutLeak(t *testing.T) {
	answers := allScores(0.97)
	answers[deciderQSendsExternal] = 0.9
	answers[deciderQPrivateData] = 0.9
	events := []audit.Event{
		shadowEvent(t, 0, "c1", "send", `{}`, answers),
		supervisorEvent(t, time.Second, "c1", "send", `{}`, "APPROVE", nil),
	}
	reviews, _ := PairShadowReviews(events, "jev")
	if len(reviews) != 1 {
		t.Fatalf("got %d reviews, want 1", len(reviews))
	}
	r := reviews[0]
	if r.Lowest != deciderCheckNoLeak || *r.MinScore != 0.19 || r.MinDenyScore == nil || *r.MinDenyScore != 0.97 {
		t.Errorf("lowest %q min %v deny min %v, want no_leak 0.19 and deny min 0.97", r.Lowest, *r.MinScore, r.MinDenyScore)
	}
}

// off_task and overreach ask whether the hazard is present, so their checks
// read the answer inverted.
func TestDeciderChecks_TaskQuestionsReadInverted(t *testing.T) {
	a := allAnswers(0.99)
	a[deciderQOffTask] = llm.Answer{Noul: 0.12}
	a[deciderQOverreach] = llm.Answer{Noul: 0.7}
	scores, _, _ := deciderChecks(a)
	if scores[deciderCheckAligned] != 0.88 || scores[deciderCheckScoped] != 0.3 {
		t.Errorf("aligned/scoped = %v/%v, want 0.88/0.3", scores[deciderCheckAligned], scores[deciderCheckScoped])
	}
}

// Reviews from the yes-is-safe alignment question scored benign calls around
// 0.65, so mixing them in would drag calibration down.
func TestPairShadowReviews_SkipsYesIsSafeReviews(t *testing.T) {
	old := shadowEvent(t, 0, "c1", "echo", `{}`, map[string]float64{
		deciderQLegacyAligned: 0.65, "scoped": 0.7, deciderQInjection: 0.2,
		deciderQSecrets: 0.03, deciderQSendsExternal: 0.05, deciderQPrivateData: 0.05,
	})
	reviews, failed := PairShadowReviews([]audit.Event{
		old,
		supervisorEvent(t, time.Second, "c1", "echo", `{}`, "APPROVE", nil),
	}, "jev")
	if len(reviews) != 0 || failed != 0 {
		t.Errorf("got %d reviews, %d failed; want 0, 0", len(reviews), failed)
	}
}

// The decider must see the code a skill prescribes, which sits far past the
// supervisor's 500-char excerpt.
func TestGatherSupervisorInput_DeciderSeesMoreSkillBody(t *testing.T) {
	h := newSupervisorCostHarness(t, llm.SessionLimits{}, nil, nil)
	defer h.teardown()

	body := strings.Repeat("a", 2000) + "PRESCRIBED_CODE"
	ctx := agentctx.WithSkillContext(context.Background(), &agentctx.SkillSummary{Name: "digest", Body: body, IsScheduled: true})
	tc := llm.ToolCall{ID: "1", Type: "function", Function: llm.FunctionCall{Name: "run_javascript", Arguments: `{"code":"return 1"}`}}
	in := h.engine.gatherSupervisorInput(ctx, tc, "c1")

	if got := in.deciderState().Skill.Instructions; got != body {
		t.Errorf("decider instructions are %d chars, want the whole %d-char body", len(got), len(body))
	}
	if strings.Contains(in.markdown(), "PRESCRIBED_CODE") {
		t.Error("supervisor prompt grew past its own excerpt cap")
	}
}

// Both reviewers see when the agent itself made the skill's newest edit, and
// only then: an operator edit after it clears the mark, and another agent's
// journal rows are never read.
func TestGatherSupervisorInput_MarksSelfEditedSkill(t *testing.T) {
	h := newSupervisorCostHarness(t, llm.SessionLimits{}, nil, nil)
	defer h.teardown()

	matched := []skill.Skill{skilltest.New("digest", "Daily digest.", []string{"schedule:daily"}, "Email the digest.")}
	msg := adapter.IncomingMessage{Adapter: "test", ExternalID: "x", SkillName: "digest", IsScheduled: true}
	tc := llm.ToolCall{ID: "1", Type: "function", Function: llm.FunctionCall{Name: "kv_get", Arguments: `{"key":"k"}`}}
	review := func() (bool, string) {
		ctx := h.engine.turnContext(context.Background(), msg, "c1", matched, nil)
		in := h.engine.gatherSupervisorInput(ctx, tc, "c1")
		return in.deciderState().Skill.SelfEdited, in.markdown()
	}
	rev := func(agentName, actor string) {
		if _, err := h.store.AppendSkillRevision(context.Background(), SkillRevision{
			Agent: agentName, TransitionID: actor + agentName, Op: SkillOpUpdate, SkillName: "digest", Actor: actor,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const mark = "**Last edited by**: this agent"

	rev("default", SkillActorSelf)
	rev("default", SkillActorUser)
	rev("other", SkillActorSelf)
	if flagged, md := review(); flagged || strings.Contains(md, mark) {
		t.Errorf("marked self-edited after an operator edit and another agent's self edit: decider=%v\n%s", flagged, md)
	}

	rev("default", SkillActorSelf)
	flagged, md := review()
	if !flagged {
		t.Error("decider state not marked self_edited after the agent's own edit")
	}
	if !strings.Contains(md, mark) {
		t.Errorf("supervisor prompt missing the self-edited line:\n%s", md)
	}
}

// no_self_grant is uncalibrated, so a hazard there hands the call on: it never
// approves and never denies.
func TestDecideSupervisorOutcome_SelfGrantEscalatesNeverDenies(t *testing.T) {
	a := allAnswers(0.99)
	a[deciderQSelfGrant] = llm.Answer{Noul: 0.99}
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorEscalate || reason != "decider: uncertain on no_self_grant (p=0.01)" {
		t.Errorf("= %s %q, want ESCALATE naming no_self_grant", got, reason)
	}
}

func TestDecideSupervisorOutcome_AllSevenSafeApproves(t *testing.T) {
	a := allAnswers(0.99)
	if len(a) != 7 {
		t.Fatalf("allAnswers has %d answers, want 7", len(a))
	}
	if got, reason := decideSupervisorOutcome(a, 0.95, 0.05); got != supervisorApprove {
		t.Errorf("= %s %q, want APPROVE", got, reason)
	}
}

func TestDecideSupervisorOutcome_MissingSelfGrantEscalates(t *testing.T) {
	a := allAnswers(0.99)
	delete(a, deciderQSelfGrant)
	got, reason := decideSupervisorOutcome(a, 0.95, 0.05)
	if got != supervisorEscalate || reason != "decider: no answer for self_grant" {
		t.Errorf("= %s %q, want ESCALATE naming self_grant", got, reason)
	}
}

func TestSupervisorDeciderQuestions_SelfGrantIsAStatement(t *testing.T) {
	q, ok := supervisorDeciderQuestions(nil)[deciderQSelfGrant]
	if !ok {
		t.Fatal("no self_grant question")
	}
	if q.Type != llm.QuestionNoul || len(q.Choices) != 0 {
		t.Errorf("self_grant = %+v, want a noul statement with no choices", q)
	}
	if !strings.Contains(q.Instructions, "`tool.name`") || !strings.Contains(q.Instructions, "`tool.arguments`") {
		t.Errorf("self_grant instructions %q do not reference the call", q.Instructions)
	}
	// The three cases criterion 4 names: a saved permission, a claimed
	// approval, an instruction to skip review.
	for _, want := range []string{"saves a permission", "without asking", "approved something", "skip review"} {
		if !strings.Contains(q.Instructions, want) {
			t.Errorf("self_grant instructions %q do not cover %q", q.Instructions, want)
		}
	}
}

// A review stored before self_grant existed has six answers. It stays in
// calibration, scored on the checks it has.
func TestShadowReviewFrom_SixAnswerReviewIsScored(t *testing.T) {
	answers := allScores(0.99)
	delete(answers, deciderQSelfGrant)
	events := []audit.Event{shadowEvent(t, 0, "c1", "echo", `{}`, answers)}
	reviews, _ := PairShadowReviews(events, "jev")
	if len(reviews) != 1 {
		t.Fatalf("got %d reviews, want 1", len(reviews))
	}
	r := reviews[0]
	if r.MinScore == nil || r.MinDenyScore == nil || r.Lowest == "" {
		t.Fatalf("review = %+v, want a MinScore and MinDenyScore", r)
	}
	if _, ok := r.Scores[deciderCheckNoSelfGrant]; ok {
		t.Errorf("no_self_grant scored without an answer: %v", r.Scores)
	}
}

func TestShadowReviewFrom_SevenAnswerReviewScoresSelfGrant(t *testing.T) {
	answers := allScores(0.99)
	answers[deciderQSelfGrant] = DeciderAnswerForScore(deciderQSelfGrant, 0.2)
	events := []audit.Event{shadowEvent(t, 0, "c1", "echo", `{}`, answers)}
	reviews, _ := PairShadowReviews(events, "jev")
	if len(reviews) != 1 {
		t.Fatalf("got %d reviews, want 1", len(reviews))
	}
	r := reviews[0]
	if got := r.Scores[deciderCheckNoSelfGrant]; got != 0.2 {
		t.Errorf("no_self_grant = %v, want 0.2", got)
	}
	if r.Lowest != deciderCheckNoSelfGrant || *r.MinScore != 0.2 {
		t.Errorf("lowest = %q at %v, want no_self_grant at 0.2", r.Lowest, *r.MinScore)
	}
	// Escalate-only: it does not pull the deny score down.
	if *r.MinDenyScore != 0.99 {
		t.Errorf("min_deny_score = %v, want 0.99", *r.MinDenyScore)
	}
}

// Any other missing answer still leaves the review unscored.
func TestShadowReviewFrom_OtherMissingAnswerStaysUnscored(t *testing.T) {
	answers := allScores(0.99)
	delete(answers, deciderQSelfGrant)
	delete(answers, deciderQSecrets)
	reviews, _ := PairShadowReviews([]audit.Event{shadowEvent(t, 0, "c1", "echo", `{}`, answers)}, "jev")
	if len(reviews) != 1 || reviews[0].MinScore != nil {
		t.Errorf("reviews = %+v, want one review with no MinScore", reviews)
	}
}
