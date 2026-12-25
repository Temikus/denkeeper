// Package audit provides a unified audit trail for all agent activity.
package audit

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// ParseFilterList normalizes multi-valued filter input into the union form
// ListOpts.Categories / ListOpts.Statuses expect. Each input may itself be
// comma-separated, so both `?category=llm,tool_call` and the repeated
// `?category=llm&category=tool_call` spelling arrive here as the same set.
// Blanks are dropped and duplicates collapsed, so a lone "" (the dashboard's
// "All" chip) yields nil — i.e. no filter.
func ParseFilterList(values ...string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, dup := seen[part]; dup {
				continue
			}
			seen[part] = struct{}{}
			out = append(out, part)
		}
	}
	return out
}

// Event categories.
const (
	CategoryToolCall   = "tool_call"
	CategorySkill      = "skill"
	CategoryChannel    = "channel"
	CategoryApproval   = "approval"
	CategorySchedule   = "schedule"
	CategoryLLM        = "llm"
	CategoryConfig     = "config"
	CategorySession    = "session"
	CategoryMCP        = "mcp"
	CategorySafety     = "safety"
	CategorySupervisor = "supervisor"
	// CategoryPersona covers persona memory writes, with the memory before
	// and after and who wrote it (detail.actor, also the event's source).
	CategoryPersona = "persona"
	// CategoryEval covers eval and dry-run lifecycle events (a preview was
	// run, a run started/finished). The per-round events those turns produce
	// keep their ordinary categories (llm, tool_call) and are told apart by
	// their source, not by this category.
	CategoryEval = "eval"
	// CategoryTask covers task lifecycle changes (filed, claimed, released,
	// reassigned, status, comment), whoever made them.
	CategoryTask = "task"
	// CategoryAudit covers the audit log's own records: prune checkpoints and
	// counts of lost events.
	CategoryAudit = "audit"
)

// Actions in CategoryAudit.
const (
	ActionPruneCheckpoint = "prune_checkpoint"
	ActionDroppedEvents   = "dropped_events"
)

// Event statuses.
const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusPending = "pending"
	StatusDenied  = "denied"
)

// Event represents a single audit log entry.
type Event struct {
	ID             int64     `json:"id"`
	Timestamp      time.Time `json:"timestamp"`
	Category       string    `json:"category"`
	Action         string    `json:"action"`
	Agent          string    `json:"agent"`
	Summary        string    `json:"summary"`
	Detail         string    `json:"detail"`
	Status         string    `json:"status"`
	DurationMs     int64     `json:"duration_ms"`
	Source         string    `json:"source"`
	ConversationID string    `json:"conversation_id"`
}

// ListOpts controls filtering and pagination for audit event queries.
//
// Categories and Statuses are unions: an event matches when it carries any one
// of the listed values. Empty (or nil) means "no filter on this field".
type ListOpts struct {
	Categories []string
	Agent      string
	Statuses   []string
	Source     string
	// ExcludeSources drops events carrying any of these sources. It is the
	// negative counterpart of Source: filtering *to* a source was always
	// possible, filtering one *out* was not — which matters because dry-run and
	// eval turns emit under the ordinary llm/tool_call categories and would
	// otherwise flood an unfiltered stream.
	ExcludeSources []string
	Search         string
	Since          *time.Time
	Until          *time.Time
	Limit          int
	Offset         int
	// DetailMaxChars cuts each Detail to its first N runes plus a marker
	// carrying the original length (see truncateDetail). 0 = no truncation.
	DetailMaxChars int
}

// truncateDetail cuts s to maxChars runes and appends a marker with the
// original rune count. The marker does not count towards maxChars.
func truncateDetail(s string, maxChars int) string {
	if maxChars <= 0 {
		return s
	}
	n := utf8.RuneCountInString(s)
	if n <= maxChars {
		return s
	}
	cut, runes := 0, 0
	for i := range s {
		if runes == maxChars {
			cut = i
			break
		}
		runes++
	}
	return fmt.Sprintf("%s…[truncated, %d chars total]", s[:cut], n)
}

// StatsOpts controls filtering for aggregate audit queries. Stats needs the
// same source exclusion as List: eval and dry-run events land under existing
// categories, so without it one preview visibly inflates the dashboard's
// headline counts.
type StatsOpts struct {
	Since          *time.Time
	ExcludeSources []string
}

// Stats holds aggregate counts for the audit log dashboard.
type Stats struct {
	Total          int            `json:"total"`
	ByCategory     map[string]int `json:"by_category"`
	ByStatus       map[string]int `json:"by_status"`
	EventsLastHour int            `json:"events_last_hour"`
}

// ListResult wraps a paginated list response.
type ListResult struct {
	Events []Event `json:"events"`
	Total  int     `json:"total"`
	Limit  int     `json:"limit"`
	Offset int     `json:"offset"`
}

// Emitter is the interface for emitting audit events.
// Implementations must be safe for concurrent use.
type Emitter interface {
	Emit(ctx context.Context, event Event)
}

// Store persists and queries audit events.
type Store interface {
	Insert(ctx context.Context, event Event) error
	InsertBatch(ctx context.Context, events []Event) error
	List(ctx context.Context, opts ListOpts) ([]Event, int, error)
	// ScanEvents streams every event opts' filters match to fn, in id order,
	// in one query. Unlike List it counts no total and ignores Limit and
	// Offset, so reading n rows costs one pass rather than one per page. fn
	// must not use the store: the in-memory store has one connection, and the
	// open query holds it. An error from fn stops the scan and is returned.
	ScanEvents(ctx context.Context, opts ListOpts, fn func(Event) error) error
	Stats(ctx context.Context, opts StatsOpts) (*Stats, error)
	PruneBefore(ctx context.Context, before time.Time) (int, error)
	// ReviewMark returns how far an operator has reviewed an agent's shadow
	// decider reviews. ok is false when they never have.
	ReviewMark(ctx context.Context, agent, decider string) (mark ReviewMark, ok bool, err error)
	// SetReviewMark moves the mark forward and returns the stored row. An
	// older ReviewedUpTo changes nothing: the newer mark comes back as stored.
	SetReviewMark(ctx context.Context, m ReviewMark) (ReviewMark, error)
	Close() error
}

// ReviewMark records that an operator reviewed one agent's shadow decider
// reviews up to a point in time.
type ReviewMark struct {
	Agent        string
	Decider      string
	ReviewedUpTo time.Time
	ReviewedBy   string
	UpdatedAt    time.Time
}
