package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Temikus/denkeeper/internal/adapter"
	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/audit"
	"github.com/Temikus/denkeeper/internal/configmcp"
	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/skill"
)

// maxTranscriptFieldLen caps tool arguments and results in a dry-run
// transcript. Results are unbounded in principle (a web_fetch page, a large KV
// value) and the transcript is rendered in a browser panel, so it is trimmed
// here rather than in the record itself.
const maxTranscriptFieldLen = 8 * 1024

// dryRunInput is the request body shared by both dry-run endpoints. Schedules
// derive their own message text, so they only accept AsOf.
type dryRunInput struct {
	// Message is the user text to run. Required for skill dry-runs, ignored
	// for schedules.
	Message string `json:"message"`
	// AsOf pins the clock (RFC3339). Empty means now. Pinning matters because
	// both date-injection points — the scheduled-message header and the
	// "## Current Date" prompt section — feed dated keys the agent writes.
	AsOf string `json:"as_of"`
	// Model runs this preview against a model other than the agent's live one.
	// Empty uses the live model. The override applies to this request only and
	// changes nothing about the agent. Checked against what the agent's
	// provider advertises when that list is available — see
	// validateModelOverride, which rejects only a name the provider is known
	// not to have.
	Model string `json:"model"`
	// Mode selects how a skill preview is invoked: "schedule" (the scheduler
	// fires it — no user message), "command" (the user types its command:
	// trigger) or "message" (an ordinary chat turn). Empty infers the mode
	// from the skill's triggers and from whether a schedule names it, so a
	// caller that doesn't care gets the invocation the skill actually has.
	// Ignored by the schedule endpoint, which has exactly one way of firing.
	Mode string `json:"mode"`
	// Args are the optional arguments appended after the command in "command"
	// mode. Ignored in the other modes.
	Args string `json:"args"`
	// Tools is "suppress" (default: tools not known read-only return a
	// marker) or "live" (every call runs for real, through the agent's tier
	// and approval chain; a call that would need a human is denied).
	// Conversation, memory and delivery stay suppressed either way.
	Tools string `json:"tools" enums:"suppress,live"`
}

// Dry-run tool modes.
const (
	toolsSuppress = "suppress"
	toolsLive     = "live"
)

// Skill invocation modes.
const (
	modeSchedule = "schedule"
	modeCommand  = "command"
	modeMessage  = "message"
)

// dryRunToolCall is one tool call in a transcript.
type dryRunToolCall struct {
	Tool       string `json:"tool"`
	Server     string `json:"server,omitempty"`
	Round      int    `json:"round"`
	Outcome    string `json:"outcome"`
	Suppressed bool   `json:"suppressed"`
	DurationMs int64  `json:"duration_ms"`
	Arguments  string `json:"arguments,omitempty"`
	Result     string `json:"result,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Error      string `json:"error,omitempty"`
}

// dryRunTranscript is what both endpoints return: everything the turn did.
// Nothing is sent, remembered or stored as conversation; tools write only when
// Tools is "live".
type dryRunTranscript struct {
	Agent          string    `json:"agent"`
	ConversationID string    `json:"conversation_id"`
	AsOf           time.Time `json:"as_of"`
	Prompt         string    `json:"prompt"`
	Response       string    `json:"response"`
	Rounds         int       `json:"rounds"`
	// StopReason is why the tool loop ended — "repeated_calls", "max_rounds",
	// "stop_requested", "cancelled" or "output_limit" (the model hit its
	// output-token limit). Omitted when the model finished on its own, so its
	// presence alone means the turn was cut short and the response is a
	// wrap-up rather than a completed answer.
	StopReason string `json:"stop_reason,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Model      string `json:"model,omitempty"`
	Provider   string `json:"provider,omitempty"`
	// RequestedModel is set only when the caller overrode the model, so the UI
	// can mark a transcript as "not your live model" without knowing the agent
	// config. Model is what actually answered; the two can differ if the
	// provider redirected.
	RequestedModel string `json:"requested_model,omitempty"`
	// Mode reports how the turn was invoked, so a transcript records which of
	// a skill's entry points it actually exercised.
	Mode string `json:"mode,omitempty"`
	// Tools is the tool mode the turn ran under: "suppress" or "live".
	Tools string `json:"tools"`
	// ScheduledBy names the schedule a "schedule" preview stood in for. Empty
	// when the caller asked for a scheduled run of a skill nothing schedules,
	// which is a hypothetical rather than a rehearsal.
	ScheduledBy string `json:"scheduled_by,omitempty"`
	// ReplyGuard reports a reply sanity guard trip, omitted when nothing
	// tripped. A preview evaluates the guard but never substitutes the text,
	// so Response still holds what the model produced and this says what a
	// live scheduled turn would have delivered instead.
	ReplyGuard   *agent.ReplyGuardVerdict `json:"reply_guard,omitempty"`
	TokensPrompt int                      `json:"tokens_prompt"`
	TokensTotal  int                      `json:"tokens_total"`
	CostUSD      float64                  `json:"cost_usd"`
	SuppressedN  int                      `json:"suppressed_count"`
	ToolCalls    []dryRunToolCall         `json:"tool_calls"`
}

// newDryRunConvID mints the in-flight identity for one preview. It is used for
// cost attribution, audit grouping and log correlation, and is never written
// to the conversations table.
func newDryRunConvID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A collision only muddles audit grouping for concurrent previews;
		// the timestamp keeps identities distinct in practice.
		return fmt.Sprintf("dryrun:%d", time.Now().UnixNano())
	}
	return "dryrun:" + hex.EncodeToString(b[:])
}

// parseDryRunInput decodes the body and resolves the clock. An absent body is
// valid — both endpoints have usable defaults.
func parseDryRunInput(r *http.Request) (dryRunInput, time.Time, error) {
	var input dryRunInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil && err.Error() != "EOF" {
		return input, time.Time{}, fmt.Errorf("invalid JSON: %w", err)
	}
	switch input.Tools {
	case "":
		input.Tools = toolsSuppress
	case toolsSuppress, toolsLive:
	default:
		return input, time.Time{}, fmt.Errorf("invalid tools: must be %q or %q", toolsSuppress, toolsLive)
	}
	if input.AsOf == "" {
		return input, time.Now(), nil
	}
	t, err := time.Parse(time.RFC3339, input.AsOf)
	if err != nil {
		return input, time.Time{}, fmt.Errorf("invalid as_of: must be RFC3339")
	}
	return input, t, nil
}

// modelValidationTimeout bounds the provider round-trip that checking a model
// override costs. Listing is a live call on most providers (only OpenRouter
// caches), so an unresponsive one must degrade to "cannot validate" rather than
// hold the request open.
const modelValidationTimeout = 5 * time.Second

// validateModelOverride returns a client-error message when the caller asked
// for a model the agent's provider positively does not know, and "" otherwise.
//
// It deliberately fails open. The advertised set comes from the provider
// (OpenRouter lists hundreds and the set moves), so an empty, stale or
// unreachable listing means "cannot validate", not "reject" — a model that
// genuinely works must never be turned away because a listing call failed. The
// one thing it rejects is a name the provider does know the full set of and
// does not contain, which is the typo this exists to catch.
//
// Only the agent's *default* provider is queried: an override changes the model
// alone (llm.Router.WithModel keeps the provider map and the default provider),
// so that is the provider that will receive it, and filtering keeps the cost at
// one round-trip instead of one per registered provider. The check is skipped
// entirely when there is no override, which is the common path.
func (s *Server) validateModelOverride(ctx context.Context, e *agent.Engine, model string) string {
	if model == "" || model == e.ModelName() {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, modelValidationTimeout)
	defer cancel()

	provider := e.ProviderName()
	advertised := e.ListModelDetails(ctx, provider)
	if len(advertised) == 0 {
		s.logger.Debug("model override not validated: provider advertises no models",
			"agent", e.Name(), "provider", provider, "model", model)
		return ""
	}
	for _, m := range advertised {
		if m.ID == model {
			return ""
		}
	}
	return fmt.Sprintf("unknown model %q for provider %q", model, provider)
}

// truncateField trims a transcript field to the render cap.
func truncateField(s string) (string, bool) {
	if len(s) <= maxTranscriptFieldLen {
		return s, false
	}
	return s[:maxTranscriptFieldLen], true
}

// buildTranscript converts an engine turn result into the API shape.
func buildTranscript(agentName string, result *agent.TurnResult) dryRunTranscript {
	t := dryRunTranscript{
		Agent:          agentName,
		ConversationID: result.ConversationID,
		AsOf:           result.AsOf,
		Prompt:         result.Prompt,
		Response:       result.Response,
		Rounds:         result.Rounds,
		StopReason:     result.StopReason,
		ReplyGuard:     result.ReplyGuard,
		DurationMs:     result.DurationMs,
		Model:          result.Model,
		Provider:       result.Provider,
		RequestedModel: result.RequestedModel,
		TokensPrompt:   result.Tokens.Prompt,
		TokensTotal:    result.Tokens.Total,
		CostUSD:        result.CostUSD,
		ToolCalls:      make([]dryRunToolCall, 0, len(result.ToolCalls)),
	}
	for _, rec := range result.ToolCalls {
		args, argsTrunc := truncateField(rec.Arguments)
		res, resTrunc := truncateField(rec.Result)
		call := dryRunToolCall{
			Tool:       rec.ToolName,
			Server:     rec.ServerName,
			Round:      rec.Round,
			Outcome:    rec.Outcome,
			Suppressed: rec.Outcome == "suppressed",
			DurationMs: rec.DurationMs,
			Arguments:  args,
			Result:     res,
			Truncated:  argsTrunc || resTrunc,
			Error:      rec.ErrorMsg,
		}
		if call.Suppressed {
			t.SuppressedN++
		}
		t.ToolCalls = append(t.ToolCalls, call)
	}
	return t
}

// evalAuditMode returns the configured dry-run/eval audit mode.
func (s *Server) evalAuditMode() string {
	cfg := s.appConfig()
	if cfg == nil {
		return agent.AuditFull
	}
	return cfg.Eval.AuditMode()
}

// emitDryRunAudit records that a preview happened. This is the coarse anchor
// on top of the per-round events: it survives the "summary" opt-down, and it
// is the one event that says *who* asked for the preview and on what.
func (s *Server) emitDryRunAudit(r *http.Request, agentName, target string, policy agent.ExecPolicy, result *agent.TurnResult, runErr error) {
	if s.deps.Auditor == nil {
		return
	}
	detail := map[string]any{
		"target": target,
		"as_of":  policy.AsOf.Format(time.RFC3339),
		"tools":  toolsMode(policy),
	}
	if result != nil && result.RequestedModel != "" {
		detail["model_override"] = result.RequestedModel
	}
	status := audit.StatusOK
	summary := fmt.Sprintf("Dry run: %s", target)
	if runErr != nil {
		status = audit.StatusError
		detail["error"] = runErr.Error()
		summary += " (failed)"
	} else if result != nil {
		detail["rounds"] = result.Rounds
		detail["cost"] = result.CostUSD
		detail["tool_calls"] = len(result.ToolCalls)
	}
	body, _ := json.Marshal(detail)
	s.deps.Auditor.Emit(r.Context(), audit.Event{
		Category:       audit.CategoryEval,
		Action:         "dry_run",
		Agent:          agentName + "#" + string(agent.ExecDryRun),
		Summary:        summary,
		Detail:         string(body),
		Status:         status,
		Source:         string(agent.ExecDryRun),
		ConversationID: policy.ConvID,
	})
}

func toolsMode(policy agent.ExecPolicy) string {
	if policy.LiveTools {
		return toolsLive
	}
	return toolsSuppress
}

// runDryRun executes the turn and writes the transcript or the error.
func (s *Server) runDryRun(w http.ResponseWriter, r *http.Request, e *agent.Engine, msg adapter.IncomingMessage, policy agent.ExecPolicy, target, mode, scheduledBy string) {
	result, err := e.DryRun(r.Context(), msg, policy)
	s.emitDryRunAudit(r, e.Name(), target, policy, result, err)
	if err != nil {
		s.logger.Warn("dry run failed", "agent", e.Name(), "target", target, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("dry run failed: %v", err)})
		return
	}
	transcript := buildTranscript(e.Name(), result)
	s.logger.Info("dry run complete", "agent", e.Name(), "target", target, "tools", toolsMode(policy),
		"rounds", result.Rounds, "tool_calls", len(result.ToolCalls), "suppressed", transcript.SuppressedN, "cost", result.CostUSD)
	transcript.Mode = mode
	transcript.Tools = toolsMode(policy)
	transcript.ScheduledBy = scheduledBy
	writeJSON(w, http.StatusOK, transcript)
}

// handleDryRunSchedule godoc
// @Summary Preview what a schedule would do
// @Description Runs the schedule's message through its agent under a dry-run execution policy: the real persona, skills and read-only tools apply, but every write is suppressed and nothing is persisted, sent to an adapter, or remembered. With tools=live every tool call runs for real through the agent's tier and approval chain (a call that needs a human is denied), so writes have real side effects; conversation, memory and delivery stay suppressed. Returns the full transcript with suppressed calls marked. Costs real tokens.
// @Tags schedules
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param name path string true "Schedule name"
// @Param body body dryRunInput false "Optional as_of (RFC3339) to pin the clock, model to override the agent's model, and tools (suppress|live)"
// @Success 200 {object} dryRunTranscript "Dry-run transcript"
// @Failure 400 {object} map[string]string "Invalid JSON, invalid as_of, invalid tools, or unknown model"
// @Failure 404 {object} map[string]string "Schedule or agent not found"
// @Failure 500 {object} map[string]string "Dry run failed"
// @Failure 503 {object} map[string]string "Schedule management not available, or emergency stop (panic) active"
// @Router /schedules/{name}/dry-run [post]
func (s *Server) handleDryRunSchedule(w http.ResponseWriter, r *http.Request) {
	if s.deps.Scheduler == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "schedule management is not available",
		})
		return
	}

	name := r.PathValue("name")
	entry, ok := s.deps.Scheduler.GetEntry(name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("schedule %q not found", name)})
		return
	}

	input, asOf, err := parseDryRunInput(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	agentName := entry.Agent
	if agentName == "" {
		if fb := s.deps.Dispatcher.FallbackAgent(); fb != nil {
			agentName = fb.Name()
		}
	}
	e := s.deps.Dispatcher.Agent(agentName)
	if e == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("agent %q not found", agentName)})
		return
	}

	if errMsg := s.validateModelOverride(r.Context(), e, input.Model); errMsg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errMsg})
		return
	}

	// Build the message through the same helper the live job uses, so the
	// preview is the message that fires — header, skill and cron included.
	// The adapter binding is deliberately left empty: a dry run has no
	// delivery target, and the engine never reaches an adapter under a policy.
	cfg := scheduler.Config{
		Name:        entry.Name,
		Type:        string(entry.Type),
		Schedule:    entry.Expr,
		Skill:       entry.Skill,
		Agent:       agentName,
		SessionTier: entry.SessionTier,
		SessionMode: entry.SessionMode,
		Channel:     entry.Channel,
	}
	convID := newDryRunConvID()
	msg := configmcp.BuildScheduledMessage(cfg, agent.AdapterBinding{}, convID, asOf, time.Time{}, e.Location())

	s.runDryRun(w, r, e, msg, agent.ExecPolicy{
		Kind:      agent.ExecDryRun,
		ConvID:    convID,
		AsOf:      asOf,
		Model:     input.Model,
		AuditMode: s.evalAuditMode(),
		LiveTools: input.Tools == toolsLive,
	}, "schedule "+name, modeSchedule, entry.Name)
}

// handleDryRunSkill godoc
// @Summary Preview what a skill would do for a given message
// @Description Previews a skill under a dry-run execution policy, invoked the way it actually fires. 'schedule' injects the scheduler's fire-time header and names the skill (no user message), using the schedule that fires it when one exists; 'command' sends its command: trigger so trigger matching is exercised; 'message' sends an ordinary chat turn. Omitting mode infers it: a command: trigger means 'command', a schedule naming the skill means 'schedule', and a skill with neither is previewed as 'message': unless it is in always_on_skills, the model must load it with skill_load as it would live. Real persona and read-only tools apply; every write is suppressed and nothing is persisted, sent, or remembered. With tools=live every tool call runs for real through the agent's tier and approval chain (a call that needs a human is denied); conversation, memory and delivery stay suppressed. Costs real tokens.
// @Tags skills
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param agent path string true "Agent name"
// @Param name path string true "Skill name"
// @Param body body dryRunInput true "Invocation: mode (schedule|command|message), plus message or args for the mode that needs one, and optional as_of (RFC3339) / model override / tools (suppress|live). Omitting mode infers it from the skill's triggers and from whether a schedule names it."
// @Success 200 {object} dryRunTranscript "Dry-run transcript"
// @Failure 400 {object} map[string]string "Invalid JSON, invalid mode, missing message, no command trigger, invalid as_of, invalid tools, or unknown model"
// @Failure 404 {object} map[string]string "Agent or skill not found"
// @Failure 500 {object} map[string]string "Dry run failed"
// @Failure 503 {object} map[string]string "Emergency stop (panic) is active"
// @Router /skills/{agent}/{name}/dry-run [post]
func (s *Server) handleDryRunSkill(w http.ResponseWriter, r *http.Request) {
	agentName := r.PathValue("agent")
	skillName := r.PathValue("name")

	e := s.deps.Dispatcher.Agent(agentName)
	if e == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("agent %q not found", agentName)})
		return
	}
	if _, ok := e.GetSkill(skillName); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("skill %q not found", skillName)})
		return
	}

	sk, _ := e.GetSkill(skillName)

	input, asOf, err := parseDryRunInput(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if errMsg := s.validateModelOverride(r.Context(), e, input.Model); errMsg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errMsg})
		return
	}

	// On-demand and scheduled skills are indistinguishable from frontmatter:
	// the difference lives in [[schedules]], so the inference needs the
	// schedule that fires this skill, not just its triggers.
	entry, scheduled := s.scheduleForSkill(agentName, skillName)

	mode := resolveSkillMode(input, sk, scheduled)
	convID := newDryRunConvID()
	msg, errMsg := buildSkillDryRunMessage(mode, skillName, sk, input, convID, asOf, e.Location(), entry, scheduled)
	if errMsg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errMsg})
		return
	}

	scheduledBy := ""
	if mode == modeSchedule && scheduled {
		scheduledBy = entry.Name
	}

	s.runDryRun(w, r, e, msg, agent.ExecPolicy{
		Kind:      agent.ExecDryRun,
		ConvID:    convID,
		AsOf:      asOf,
		Model:     input.Model,
		AuditMode: s.evalAuditMode(),
		LiveTools: input.Tools == toolsLive,
	}, "skill "+agentName+"/"+skillName, mode, scheduledBy)
}

// commandTrigger returns the skill's first command: trigger, or "" if it has
// none. A skill without one has no command entry point at all.
func commandTrigger(sk skill.Skill) string {
	for _, t := range sk.ParsedTriggers {
		if t.Type == skill.TriggerCommand {
			return t.Command
		}
	}
	return ""
}

// schedulesForSkill returns the names of every schedule that fires the given
// skill on the given agent, sorted. A schedule with no agent runs on the
// fallback agent, the same resolution handleDryRunSchedule does. Entries()
// walks a map, so the result is sorted rather than left in map order.
func (s *Server) schedulesForSkill(agentName, skillName string) []string {
	if skillName == "" {
		return nil
	}
	return s.schedulesWhere(agentName, func(e scheduler.Entry) bool { return e.Skill == skillName })
}

// schedulesForAgent returns the names of every user schedule that fires on the
// given agent, skill-driven or not, sorted. Never nil, so it encodes as [].
func (s *Server) schedulesForAgent(agentName string) []string {
	names := s.schedulesWhere(agentName, func(e scheduler.Entry) bool { return e.Type == scheduler.ScheduleTypeAgent })
	if names == nil {
		names = []string{}
	}
	return names
}

// schedulesWhere returns the sorted names of the schedules that match keep and
// run on agentName, resolving an entry with no agent to the fallback agent.
func (s *Server) schedulesWhere(agentName string, keep func(scheduler.Entry) bool) []string {
	if s.deps.Scheduler == nil {
		return nil
	}
	fallback := ""
	if fb := s.deps.Dispatcher.FallbackAgent(); fb != nil {
		fallback = fb.Name()
	}
	var names []string
	for _, e := range s.deps.Scheduler.Entries() {
		if !keep(e) {
			continue
		}
		owner := e.Agent
		if owner == "" {
			owner = fallback
		}
		if owner == agentName {
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	return names
}

// scheduleForSkill returns the schedule a skill preview should stand in for:
// the first by name when several fire it, so the choice is stable across
// requests rather than whatever the entry map yielded.
func (s *Server) scheduleForSkill(agentName, skillName string) (scheduler.Entry, bool) {
	names := s.schedulesForSkill(agentName, skillName)
	if len(names) == 0 {
		return scheduler.Entry{}, false
	}
	entry, ok := s.deps.Scheduler.GetEntry(names[0])
	return entry, ok
}

// resolveSkillMode picks the invocation to preview. An explicit mode wins; a
// caller that sent only a message keeps the message semantics it asked for;
// otherwise the skill's real entry points decide, so the default is always one
// the skill actually has. A skill with neither a command: trigger nor a
// schedule is always on or on demand (loaded with skill_load), so it is
// previewed as a message and never a scheduler header.
func resolveSkillMode(input dryRunInput, sk skill.Skill, scheduled bool) string {
	if input.Mode != "" {
		return input.Mode
	}
	if strings.TrimSpace(input.Message) != "" {
		return modeMessage
	}
	if commandTrigger(sk) != "" {
		return modeCommand
	}
	if scheduled {
		return modeSchedule
	}
	return modeMessage
}

// buildSkillDryRunMessage renders the message for one invocation mode, each
// shaped like the real path it stands in for. Returns a validation message
// instead when the mode cannot be satisfied.
//
// The modes differ in more than text. Only the scheduled path names the skill
// (msg.SkillName), which is what forces its body to be injected; the command
// and message paths leave it empty so ordinary trigger matching runs, which is
// the thing those paths actually depend on.
func buildSkillDryRunMessage(mode, skillName string, sk skill.Skill, input dryRunInput, convID string, asOf time.Time, loc *time.Location, entry scheduler.Entry, scheduled bool) (adapter.IncomingMessage, string) {
	msg := adapter.IncomingMessage{
		ConversationID: convID,
		UserName:       "dry-run",
		Timestamp:      asOf,
	}

	switch mode {
	case modeSchedule:
		if scheduled {
			// A schedule really fires this skill, so build the message through
			// the same helper the live job uses: the preview then carries the
			// schedule's name, cron and tier rather than leaving them blank.
			return configmcp.BuildScheduledMessage(scheduler.Config{
				Name:        entry.Name,
				Type:        string(entry.Type),
				Schedule:    entry.Expr,
				Skill:       skillName,
				Agent:       entry.Agent,
				SessionTier: entry.SessionTier,
				SessionMode: entry.SessionMode,
				Channel:     entry.Channel,
			}, agent.AdapterBinding{}, convID, asOf, time.Time{}, loc), ""
		}
		// Nothing schedules this skill; the caller asked for a scheduled run
		// anyway ("what would happen if I scheduled it"), so synthesise the
		// header the scheduler would inject at the pinned time.
		msg.Text = scheduler.FormatScheduledText("", skillName, asOf, loc)
		msg.SkillName = skillName
		msg.IsScheduled = true

	case modeCommand:
		cmd := commandTrigger(sk)
		if cmd == "" {
			return msg, fmt.Sprintf("skill %q has no command: trigger, so it cannot be run as a command", skillName)
		}
		msg.Text = "/" + cmd
		if args := strings.TrimSpace(input.Args); args != "" {
			msg.Text += " " + args
		}

	case modeMessage:
		if strings.TrimSpace(input.Message) == "" {
			return msg, "message is required when mode is \"message\""
		}
		msg.Text = input.Message

	default:
		return msg, fmt.Sprintf("invalid mode %q: want \"schedule\", \"command\" or \"message\"", mode)
	}
	return msg, ""
}
