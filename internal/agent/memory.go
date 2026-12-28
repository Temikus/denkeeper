package agent

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// StoredMessage represents a message persisted in the memory store.
type StoredMessage struct {
	ID               int64     `db:"id"`
	ConversationID   string    `db:"conversation_id"`
	Role             string    `db:"role"`
	Content          string    `db:"content"`
	ReasoningContent string    `db:"reasoning_content"`
	TokensUsed       int       `db:"tokens_used"`
	Cost             float64   `db:"cost"`
	Model            string    `db:"model"`
	Provider         string    `db:"provider"`
	TokensPrompt     int       `db:"tokens_prompt"`
	TokensCompletion int       `db:"tokens_completion"`
	TokensCached     int       `db:"tokens_cached"`
	CreatedAt        time.Time `db:"created_at"`
}

// ConversationInfo provides metadata about a conversation.
type ConversationInfo struct {
	ID           string    `db:"id"            json:"id"`
	Adapter      string    `db:"adapter"       json:"adapter"`
	ExternalID   string    `db:"external_id"   json:"external_id"`
	CreatedAt    time.Time `db:"created_at"    json:"created_at"`
	MessageCount int       `db:"message_count" json:"message_count"`
}

// ToolCallRecord represents a persisted tool call linked to an assistant message.
type ToolCallRecord struct {
	ID             int64  `db:"id"              json:"id"`
	MessageID      int64  `db:"message_id"      json:"message_id"`
	ConversationID string `db:"conversation_id" json:"conversation_id"`
	ToolName       string `db:"tool_name"       json:"tool_name"`
	ServerName     string `db:"server_name"     json:"server_name"`
	Round          int    `db:"round"           json:"round"`
	DurationMs     int64  `db:"duration_ms"     json:"duration_ms"`
	Success        bool   `db:"success"         json:"success"`
	// Outcome refines Success: "ok", "rejected" (healthy tool, bad args),
	// "failed" (transport/exec failure), "denied" (a reviewer or operator
	// said no), "approval_timeout" (no operator answered in time),
	// "supervisor_error" (a supervisor or enforcing decider failed and the
	// hand-off it caused went unanswered),
	// "cached" (identical idempotent call served from the within-turn cache;
	// Success true, DurationMs 0, nothing executed), or "suppressed" (a write
	// refused by a dry-run/eval execution policy; Success true, nothing ran).
	Outcome string `db:"outcome"    json:"outcome"`
	// Arguments and Result are in-memory only — AddToolCalls inserts an
	// explicit column list, so these never reach the database. They exist so a
	// caller holding the returned records (the dry-run transcript, an eval
	// sample) can show what the call actually did; live turns still persist
	// name/server/round/outcome only.
	Arguments string `db:"-" json:"arguments,omitempty"`
	Result    string `db:"-" json:"result,omitempty"`
	// Target and Risks are set on suppressed writes only: what the call would
	// have hit in live state, and the Risk* hazards that poses. In-memory only.
	Target *WriteTarget `db:"-" json:"target,omitempty"`
	Risks  []string     `db:"-" json:"risks,omitempty"`
	// SkillName / SkillVersion identify the skill that owned the turn this
	// call ran under, when ownership is unambiguous (single-skill/scheduled
	// turns). Blank for interactive multi-match or unmatched turns.
	SkillName    string    `db:"skill_name"    json:"skill_name,omitempty"`
	SkillVersion string    `db:"skill_version" json:"skill_version,omitempty"`
	ErrorMsg     string    `db:"error_msg"  json:"error_msg,omitempty"`
	CreatedAt    time.Time `db:"created_at" json:"created_at"`
}

// SkillUsageRecord represents a skill matched for a user message.
type SkillUsageRecord struct {
	ID             int64     `db:"id"              json:"id"`
	MessageID      int64     `db:"message_id"      json:"message_id"`
	ConversationID string    `db:"conversation_id" json:"conversation_id"`
	SkillName      string    `db:"skill_name"      json:"skill_name"`
	MatchType      string    `db:"match_type"      json:"match_type"`
	CreatedAt      time.Time `db:"created_at"      json:"created_at"`
}

// ConversationStatsRow holds aggregated telemetry for a conversation.
type ConversationStatsRow struct {
	ConversationID  string    `db:"conversation_id"   json:"conversation_id"`
	Agent           string    `db:"agent"             json:"agent"`
	TotalMessages   int       `db:"total_messages"    json:"total_messages"`
	TotalCost       float64   `db:"total_cost"        json:"total_cost"`
	TotalPrompt     int       `db:"total_tokens_prompt"      json:"total_tokens_prompt"`
	TotalCompletion int       `db:"total_tokens_completion"  json:"total_tokens_completion"`
	TotalCached     int       `db:"total_tokens_cached"      json:"total_tokens_cached"`
	TotalToolCalls  int       `db:"total_tool_calls"  json:"total_tool_calls"`
	TotalToolErrors int       `db:"total_tool_errors" json:"total_tool_errors"`
	LastModel       string    `db:"last_model"        json:"last_model"`
	LastProvider    string    `db:"last_provider"     json:"last_provider"`
	UpdatedAt       time.Time `db:"updated_at"        json:"updated_at"`
}

// ConversationInfoWithStats combines conversation metadata with telemetry stats.
type ConversationInfoWithStats struct {
	ConversationInfo
	TotalCost    float64    `db:"total_cost"    json:"total_cost"`
	TotalPrompt  int        `db:"total_tokens_prompt"  json:"total_tokens_prompt"`
	TotalCompl   int        `db:"total_tokens_completion" json:"total_tokens_completion"`
	LastModel    string     `db:"last_model"    json:"last_model"`
	LastProvider string     `db:"last_provider" json:"last_provider"`
	UpdatedAt    *time.Time `db:"updated_at"    json:"updated_at,omitempty"`
}

// SessionListOpts controls pagination and filtering for session listing.
type SessionListOpts struct {
	Limit  int // 0 = no limit (return all)
	Offset int
	Agent  string // filter by agent prefix in conversation ID or recorded stats agent
	// ExcludeScheduled hides isolated scheduled-run conversations (sched:*).
	ExcludeScheduled bool
}

// ScheduledConversationPrefix prefixes isolated scheduled-run conversation IDs.
const ScheduledConversationPrefix = "sched:"

// sessionListWhere builds the WHERE clause for ListConversations*. The query
// must alias conversations as c and LEFT JOIN conversation_stats as cs.
func sessionListWhere(opts SessionListOpts) (string, []any) {
	var conds []string
	var args []any
	if opts.Agent != "" {
		conds = append(conds, `(c.id LIKE ? ESCAPE '\' OR cs.agent = ?)`)
		args = append(args, escapeLike(opts.Agent)+":%", opts.Agent)
	}
	if opts.ExcludeScheduled {
		conds = append(conds, `c.id NOT LIKE ? ESCAPE '\'`)
		args = append(args, escapeLike(ScheduledConversationPrefix)+"%")
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// escapeLike escapes SQL LIKE wildcards (% and _) so the value is treated
// as a literal prefix. The caller must add ESCAPE '\' to the query.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// MemoryStore defines the interface for conversation persistence.
type MemoryStore interface {
	GetOrCreateConversation(ctx context.Context, adapter, externalID string) (string, error)
	// GetOrCreateConversationByID ensures a conversation row exists for the
	// given convID. The adapter and externalID are stored as metadata so that
	// ListConversations can report the correct source (e.g. "ws", "api",
	// "sched"). If the row already exists (INSERT OR IGNORE) the stored
	// adapter/externalID are left unchanged.
	GetOrCreateConversationByID(ctx context.Context, convID, adapter, externalID string) error
	AddMessage(ctx context.Context, convID string, msg StoredMessage) (int64, error)
	GetMessages(ctx context.Context, convID string, limit int) ([]StoredMessage, error)
	ListConversations(ctx context.Context, opts SessionListOpts) ([]ConversationInfo, int, error)
	// DeleteConversation removes a conversation and all its messages by ID.
	// Returns nil if the conversation does not exist (idempotent).
	DeleteConversation(ctx context.Context, convID string) error
	// ClearMessages removes all messages, tool calls, skill usages, and stats
	// for a conversation but keeps the conversation row itself. This allows
	// the session identity to be preserved while starting fresh.
	ClearMessages(ctx context.Context, convID string) error
	// ReplaceMessages atomically clears all messages and telemetry for a
	// conversation and inserts a single replacement message in one transaction.
	ReplaceMessages(ctx context.Context, convID string, replacement StoredMessage) error
	Close() error
}

// TelemetryStore extends MemoryStore with telemetry persistence methods.
// Implementations can be obtained by type-asserting a MemoryStore.
type TelemetryStore interface {
	AddToolCalls(ctx context.Context, convID string, messageID int64, calls []ToolCallRecord) error
	AddSkillUsages(ctx context.Context, convID string, messageID int64, skills []SkillUsageRecord) error
	UpdateConversationStats(ctx context.Context, convID, agent string, msg StoredMessage, toolCallCount, toolErrorCount int) error
	GetConversationStats(ctx context.Context, convID string) (*ConversationStatsRow, error)
	ListConversationsWithStats(ctx context.Context, opts SessionListOpts) ([]ConversationInfoWithStats, int, error)
	GetToolCalls(ctx context.Context, convID string) ([]ToolCallRecord, error)
	GetSkillUsages(ctx context.Context, convID string) ([]SkillUsageRecord, error)
	GetTelemetrySummary(ctx context.Context, since, until *time.Time) (*TelemetrySummary, error)
	GetCostsByAgent(ctx context.Context) ([]AgentCostSummary, error)
	GetCostsByProvider(ctx context.Context) ([]ProviderCostSummary, error)
	PruneByCount(ctx context.Context, maxConversations int) (int, error)

	BumpSkillView(ctx context.Context, agent, skill string) error
	BumpSkillUse(ctx context.Context, agent, skill string) error
	BumpSkillPatch(ctx context.Context, agent, skill string) error
	GetSkillUsage(ctx context.Context, agent, skill string) (*SkillUsageStats, error)
	ListSkillUsage(ctx context.Context, agent string) ([]SkillUsageStats, error)
	SetSkillState(ctx context.Context, agent, skill, state string) error
	SetSkillPinned(ctx context.Context, agent, skill string, pinned bool) error
	SetSkillOrigin(ctx context.Context, agent, skill, origin string) error

	SearchMessages(ctx context.Context, query string, limit int, agentFilter string) ([]MessageSearchHit, error)
}

// SkillUsageStats holds per-skill telemetry counters and metadata.
type SkillUsageStats struct {
	SkillName     string     `db:"skill_name" json:"skill_name"`
	AgentName     string     `db:"agent_name" json:"agent_name"`
	ViewCount     int        `db:"view_count" json:"view_count"`
	UseCount      int        `db:"use_count" json:"use_count"`
	PatchCount    int        `db:"patch_count" json:"patch_count"`
	LastViewedAt  *time.Time `db:"last_viewed_at" json:"last_viewed_at,omitempty"`
	LastUsedAt    *time.Time `db:"last_used_at" json:"last_used_at,omitempty"`
	LastPatchedAt *time.Time `db:"last_patched_at" json:"last_patched_at,omitempty"`
	CreatedAt     time.Time  `db:"created_at" json:"created_at"`
	State         string     `db:"state" json:"state"`
	Pinned        bool       `db:"pinned" json:"pinned"`
	ArchivedAt    *time.Time `db:"archived_at" json:"archived_at,omitempty"`
	Origin        string     `db:"origin" json:"origin"`
}

// SQLiteMemoryStore implements MemoryStore and TelemetryStore using SQLite.
type SQLiteMemoryStore struct {
	db *sqlx.DB
}

// Compile-time interface checks.
var (
	_ MemoryStore          = (*SQLiteMemoryStore)(nil)
	_ TelemetryStore       = (*SQLiteMemoryStore)(nil)
	_ ActiveChannelStore   = (*SQLiteMemoryStore)(nil)
	_ InterestingTurnStore = (*SQLiteMemoryStore)(nil)
)

const schema = `
CREATE TABLE IF NOT EXISTS conversations (
    id TEXT PRIMARY KEY,
    adapter TEXT NOT NULL,
    external_id TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
-- (adapter, external_id) is metadata, not identity: sched:* and ephemeral
-- chan:* rows share it with the target chat's conversation, and a unique
-- index made GetOrCreateConversationByID silently drop them (#439).
DROP INDEX IF EXISTS idx_conversations_adapter_ext;

CREATE TABLE IF NOT EXISTS messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id TEXT NOT NULL REFERENCES conversations(id),
    role TEXT NOT NULL,
    content TEXT NOT NULL,
    tokens_used INTEGER DEFAULT 0,
    cost REAL DEFAULT 0.0,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_messages_conv ON messages(conversation_id, created_at);
`

// telemetryMigrations adds columns to the messages table for telemetry data.
// Each is idempotent — rerunning against an already-migrated DB is safe.
var telemetryMigrations = []string{
	`ALTER TABLE messages ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE messages ADD COLUMN provider TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE messages ADD COLUMN tokens_prompt INTEGER DEFAULT 0`,
	`ALTER TABLE messages ADD COLUMN tokens_completion INTEGER DEFAULT 0`,
	`ALTER TABLE messages ADD COLUMN tokens_cached INTEGER DEFAULT 0`,
	`ALTER TABLE messages ADD COLUMN reasoning_content TEXT NOT NULL DEFAULT ''`,
}

// statsMigrations adds columns to conversation_stats. These run after
// telemetryTablesSchema creates the table.
var statsMigrations = []string{
	`ALTER TABLE conversation_stats ADD COLUMN agent TEXT NOT NULL DEFAULT ''`,
}

// toolCallMigrations adds columns to tool_calls. These run after
// telemetryTablesSchema creates the table. The ALTER is guarded by
// isDuplicateColumn; the UPDATE's `AND outcome='ok'` predicate makes the
// legacy backfill idempotent so a second run never clobbers a row that has
// already been classified (e.g. 'rejected').
var toolCallMigrations = []string{
	`ALTER TABLE tool_calls ADD COLUMN outcome TEXT NOT NULL DEFAULT 'ok'`,
	`UPDATE tool_calls SET outcome='failed' WHERE success=0 AND outcome='ok'`,
	`ALTER TABLE tool_calls ADD COLUMN skill_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE tool_calls ADD COLUMN skill_version TEXT NOT NULL DEFAULT ''`,
}

const telemetryTablesSchema = `
CREATE TABLE IF NOT EXISTS tool_calls (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id INTEGER NOT NULL REFERENCES messages(id),
    conversation_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    server_name TEXT NOT NULL DEFAULT '',
    round INTEGER NOT NULL DEFAULT 1,
    duration_ms INTEGER DEFAULT 0,
    success INTEGER NOT NULL DEFAULT 1,
    error_msg TEXT NOT NULL DEFAULT '',
    skill_name TEXT NOT NULL DEFAULT '',
    skill_version TEXT NOT NULL DEFAULT '',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_tool_calls_msg ON tool_calls(message_id);
CREATE INDEX IF NOT EXISTS idx_tool_calls_conv ON tool_calls(conversation_id, created_at);

CREATE TABLE IF NOT EXISTS message_skills (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id INTEGER NOT NULL REFERENCES messages(id),
    conversation_id TEXT NOT NULL,
    skill_name TEXT NOT NULL,
    match_type TEXT NOT NULL DEFAULT 'always',
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_msg_skills_msg ON message_skills(message_id);
CREATE INDEX IF NOT EXISTS idx_msg_skills_conv ON message_skills(conversation_id);

CREATE TABLE IF NOT EXISTS conversation_stats (
    conversation_id TEXT PRIMARY KEY REFERENCES conversations(id),
    total_messages INTEGER DEFAULT 0,
    total_cost REAL DEFAULT 0.0,
    total_tokens_prompt INTEGER DEFAULT 0,
    total_tokens_completion INTEGER DEFAULT 0,
    total_tokens_cached INTEGER DEFAULT 0,
    total_tool_calls INTEGER DEFAULT 0,
    total_tool_errors INTEGER DEFAULT 0,
    last_model TEXT NOT NULL DEFAULT '',
    last_provider TEXT NOT NULL DEFAULT '',
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
`

const skillUsageSchema = `
CREATE TABLE IF NOT EXISTS skill_usage (
    skill_name      TEXT NOT NULL,
    agent_name      TEXT NOT NULL DEFAULT '',
    view_count      INTEGER NOT NULL DEFAULT 0,
    use_count       INTEGER NOT NULL DEFAULT 0,
    patch_count     INTEGER NOT NULL DEFAULT 0,
    last_viewed_at  DATETIME,
    last_used_at    DATETIME,
    last_patched_at DATETIME,
    created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    state           TEXT NOT NULL DEFAULT 'active',
    pinned          INTEGER NOT NULL DEFAULT 0,
    archived_at     DATETIME,
    origin          TEXT NOT NULL DEFAULT 'unknown',
    PRIMARY KEY (agent_name, skill_name)
);
CREATE INDEX IF NOT EXISTS idx_skill_usage_state ON skill_usage(state);
CREATE INDEX IF NOT EXISTS idx_skill_usage_last_used ON skill_usage(last_used_at);
`

// skillRevisionsSchema is the undo journal behind skill_revert: one row per
// tracked skill mutation, capturing the on-disk state that existed *before* it.
//
// prior_payload holds the raw bytes the file had before the mutation (NULL for
// 'create', where the prior state is "absent"), so the inverse restores exactly
// what was there rather than a re-serialization. transition_id groups a
// multi-skill edit and seq orders it, so a transition reverts LIFO — a rename
// followed by an update must be undone update-then-rename, or the update
// targets a name that no longer exists.
//
// reverted_at is the at-most-once armed flag: NULL = armed, non-NULL = already
// disposed. It is claimed with a conditional UPDATE (see
// MarkSkillRevisionReverted), which makes the claim race-free and restart-proof.
//
// created_at/reverted_at are DATETIME (not TEXT) so the driver converts them to
// time.Time on scan, matching every other table here; CURRENT_TIMESTAMP and
// datetime('now') produce the same value.
const skillRevisionsSchema = `
CREATE TABLE IF NOT EXISTS skill_revisions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    agent         TEXT NOT NULL,
    transition_id TEXT NOT NULL,
    seq           INTEGER NOT NULL,
    op            TEXT NOT NULL,
    skill_name    TEXT NOT NULL,
    prior_name    TEXT,
    prior_payload TEXT,
    new_version   TEXT,
    prior_version TEXT,
    actor         TEXT NOT NULL,
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    reverted_at   DATETIME
);
CREATE INDEX IF NOT EXISTS idx_skill_revisions_skill
    ON skill_revisions(agent, skill_name, id DESC);
CREATE INDEX IF NOT EXISTS idx_skill_revisions_transition
    ON skill_revisions(agent, transition_id, seq DESC);
`

const channelSchema = `
CREATE TABLE IF NOT EXISTS active_channels (
    adapter_key TEXT PRIMARY KEY,
    channel_name TEXT NOT NULL,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
`

var fts5Statements = []string{
	`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content,
    role UNINDEXED,
    conversation_id UNINDEXED,
    content='messages',
    content_rowid='id',
    tokenize='porter unicode61 remove_diacritics 2'
)`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, content, role, conversation_id)
    VALUES (new.id, new.content, new.role, new.conversation_id);
END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, role, conversation_id)
    VALUES ('delete', old.id, old.content, old.role, old.conversation_id);
END`,
	`CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, role, conversation_id)
    VALUES ('delete', old.id, old.content, old.role, old.conversation_id);
    INSERT INTO messages_fts(rowid, content, role, conversation_id)
    VALUES (new.id, new.content, new.role, new.conversation_id);
END`,
}

const fts5Backfill = `
INSERT OR IGNORE INTO messages_fts(rowid, content, role, conversation_id)
SELECT id, content, role, conversation_id FROM messages
WHERE id NOT IN (SELECT rowid FROM messages_fts)
`

// applyMigrations runs a set of idempotent ALTER/UPDATE statements, tolerating
// duplicate-column errors so re-running against a migrated DB is safe.
func applyMigrations(db *sqlx.DB, migrations []string) error {
	for _, m := range migrations {
		if _, err := db.Exec(m); err != nil && !isDuplicateColumn(err) {
			return fmt.Errorf("migrating schema: %w", err)
		}
	}
	return nil
}

// backfillOrphanConversations recreates conversation rows the pre-#439 unique
// index dropped. Their messages survived, but listing and retention pruning
// both start from conversations, so they were invisible and never pruned. The
// original target chat is unknown; adapter records the ID prefix (sched/chan).
const backfillOrphanConversations = `
INSERT OR IGNORE INTO conversations (id, adapter, external_id, created_at)
SELECT m.conversation_id,
       substr(m.conversation_id, 1, instr(m.conversation_id, ':') - 1),
       m.conversation_id,
       MIN(m.created_at)
FROM messages m
WHERE NOT EXISTS (SELECT 1 FROM conversations c WHERE c.id = m.conversation_id)
GROUP BY m.conversation_id`

// initDB runs the base schema then applies telemetry migrations.
func initDB(db *sqlx.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return fmt.Errorf("initializing schema: %w", err)
	}
	if _, err := db.Exec(backfillOrphanConversations); err != nil {
		return fmt.Errorf("backfilling orphaned conversations: %w", err)
	}
	if err := applyMigrations(db, telemetryMigrations); err != nil {
		return err
	}
	if _, err := db.Exec(telemetryTablesSchema); err != nil {
		return fmt.Errorf("initializing telemetry schema: %w", err)
	}
	if err := applyMigrations(db, statsMigrations); err != nil {
		return err
	}
	if err := applyMigrations(db, toolCallMigrations); err != nil {
		return err
	}
	if _, err := db.Exec(channelSchema); err != nil {
		return fmt.Errorf("initializing channel schema: %w", err)
	}
	if _, err := db.Exec(skillUsageSchema); err != nil {
		return fmt.Errorf("initializing skill usage schema: %w", err)
	}
	if _, err := db.Exec(skillRevisionsSchema); err != nil {
		return fmt.Errorf("initializing skill revisions schema: %w", err)
	}
	if err := initFTS5(db); err != nil {
		return fmt.Errorf("initializing FTS5: %w", err)
	}
	return nil
}

// isDuplicateColumn returns true when SQLite rejects an ALTER TABLE ADD COLUMN
// because the column already exists (idempotent migration guard).
func isDuplicateColumn(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate column name")
}

// NewSQLiteMemoryStore opens or creates a SQLite database at the given path.
func NewSQLiteMemoryStore(dbPath string) (*SQLiteMemoryStore, error) {
	// Ensure parent directory exists
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, fmt.Errorf("creating database directory: %w", err)
	}

	db, err := sqlx.Open("sqlite", dbPath+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	if err := initDB(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &SQLiteMemoryStore{db: db}, nil
}

// OpenSQLiteMemoryStoreReadOnly opens an existing database for reading only:
// no schema setup, no migrations, and a missing file is an error rather than
// a new database.
func OpenSQLiteMemoryStoreReadOnly(dbPath string) (*SQLiteMemoryStore, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("opening database read-only: %w", err)
	}
	db, err := sqlx.Open("sqlite", dbPath+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("opening database read-only: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("opening database read-only: %w", err)
	}
	return &SQLiteMemoryStore{db: db}, nil
}

// NewInMemoryStore creates an in-memory SQLite store (for testing).
func NewInMemoryStore() (*SQLiteMemoryStore, error) {
	db, err := sqlx.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	// Each pooled connection to ":memory:" is its own empty database.
	db.SetMaxOpenConns(1)
	if err := initDB(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &SQLiteMemoryStore{db: db}, nil
}

func (s *SQLiteMemoryStore) GetOrCreateConversation(ctx context.Context, adapterName, externalID string) (string, error) {
	convID := adapterName + ":" + externalID

	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO conversations (id, adapter, external_id) VALUES (?, ?, ?)`,
		convID, adapterName, externalID,
	)
	if err != nil {
		return "", fmt.Errorf("creating conversation: %w", err)
	}

	return convID, nil
}

func (s *SQLiteMemoryStore) GetOrCreateConversationByID(ctx context.Context, convID, adapter, externalID string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO conversations (id, adapter, external_id) VALUES (?, ?, ?)`,
		convID, adapter, externalID,
	)
	if err != nil {
		return fmt.Errorf("creating conversation: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) AddMessage(ctx context.Context, convID string, msg StoredMessage) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (conversation_id, role, content, reasoning_content, tokens_used, cost, model, provider, tokens_prompt, tokens_completion, tokens_cached)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		convID, msg.Role, msg.Content, msg.ReasoningContent, msg.TokensUsed, msg.Cost,
		msg.Model, msg.Provider, msg.TokensPrompt, msg.TokensCompletion, msg.TokensCached,
	)
	if err != nil {
		return 0, fmt.Errorf("adding message: %w", err)
	}
	id, _ := result.LastInsertId()
	return id, nil
}

func (s *SQLiteMemoryStore) GetMessages(ctx context.Context, convID string, limit int) ([]StoredMessage, error) {
	var messages []StoredMessage
	err := s.db.SelectContext(ctx, &messages,
		`SELECT id, conversation_id, role, content, reasoning_content, tokens_used, cost,
		        model, provider, tokens_prompt, tokens_completion, tokens_cached, created_at
		 FROM messages WHERE conversation_id = ?
		 ORDER BY created_at DESC LIMIT ?`,
		convID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("getting messages: %w", err)
	}
	slices.Reverse(messages)
	return messages, nil
}

// messageTimeLayout is how SQLite's CURRENT_TIMESTAMP renders created_at.
const messageTimeLayout = "2006-01-02 15:04:05"

// GetMessagesBefore returns the last limit messages of convID created at or
// before the given time (second resolution), oldest first.
func (s *SQLiteMemoryStore) GetMessagesBefore(ctx context.Context, convID string, before time.Time, limit int) ([]StoredMessage, error) {
	var messages []StoredMessage
	err := s.db.SelectContext(ctx, &messages,
		`SELECT id, conversation_id, role, content, reasoning_content, tokens_used, cost,
		        model, provider, tokens_prompt, tokens_completion, tokens_cached, created_at
		 FROM messages WHERE conversation_id = ? AND created_at <= ?
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		convID, before.UTC().Format(messageTimeLayout), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("getting messages before %s: %w", before.Format(time.RFC3339), err)
	}
	slices.Reverse(messages)
	return messages, nil
}

func (s *SQLiteMemoryStore) ListConversations(ctx context.Context, opts SessionListOpts) ([]ConversationInfo, int, error) {
	where, args := sessionListWhere(opts)

	// Count total matching rows.
	var total int
	countQ := `SELECT COUNT(*) FROM conversations c
	           LEFT JOIN conversation_stats cs ON cs.conversation_id = c.id` + where
	if err := s.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, fmt.Errorf("counting conversations: %w", err)
	}

	q := `SELECT c.id, c.adapter, c.external_id, c.created_at,
	             COALESCE(m.cnt, 0) AS message_count
	      FROM conversations c
	      LEFT JOIN (SELECT conversation_id, COUNT(*) AS cnt FROM messages GROUP BY conversation_id) m
	        ON m.conversation_id = c.id
	      LEFT JOIN conversation_stats cs ON cs.conversation_id = c.id` + where + `
	      ORDER BY COALESCE(cs.updated_at, c.created_at) DESC`
	if opts.Limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, opts.Limit, opts.Offset)
	}

	var convos []ConversationInfo
	if err := s.db.SelectContext(ctx, &convos, q, args...); err != nil {
		return nil, 0, fmt.Errorf("listing conversations: %w", err)
	}
	return convos, total, nil
}

func (s *SQLiteMemoryStore) DeleteConversation(ctx context.Context, convID string) error {
	// Delete telemetry tables first (FK to messages), then messages, then conversation.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM tool_calls WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("deleting tool calls: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM message_skills WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("deleting skill usages: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM conversation_stats WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("deleting conversation stats: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("deleting messages: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM conversations WHERE id = ?`, convID); err != nil {
		return fmt.Errorf("deleting conversation: %w", err)
	}
	return nil
}

// ClearMessages removes all messages, tool calls, skill usages, and stats
// for a conversation but keeps the conversation row itself.
func (s *SQLiteMemoryStore) ClearMessages(ctx context.Context, convID string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting clear transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := clearMessagesTx(ctx, tx, convID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceMessages atomically clears all messages and telemetry for a
// conversation and inserts a single replacement message in one transaction.
func (s *SQLiteMemoryStore) ReplaceMessages(ctx context.Context, convID string, replacement StoredMessage) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting replace transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := clearMessagesTx(ctx, tx, convID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (conversation_id, role, content, reasoning_content, tokens_used, cost, model, provider, tokens_prompt, tokens_completion, tokens_cached)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		convID, replacement.Role, replacement.Content, replacement.ReasoningContent,
		replacement.TokensUsed, replacement.Cost, replacement.Model, replacement.Provider,
		replacement.TokensPrompt, replacement.TokensCompletion, replacement.TokensCached,
	); err != nil {
		return fmt.Errorf("inserting replacement message: %w", err)
	}
	return tx.Commit()
}

// clearMessagesTx deletes all messages and telemetry for a conversation
// within an existing transaction. Shared by ClearMessages and ReplaceMessages.
func clearMessagesTx(ctx context.Context, tx *sqlx.Tx, convID string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("clearing tool calls: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_skills WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("clearing skill usages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_stats WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("clearing conversation stats: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE conversation_id = ?`, convID); err != nil {
		return fmt.Errorf("clearing messages: %w", err)
	}
	return nil
}

// ConversationCost returns the total cost of all messages in a conversation.
func (s *SQLiteMemoryStore) ConversationCost(ctx context.Context, convID string) (float64, error) {
	var cost float64
	err := s.db.GetContext(ctx, &cost,
		`SELECT COALESCE(SUM(cost), 0) FROM messages WHERE conversation_id = ?`, convID)
	if err != nil {
		return 0, fmt.Errorf("computing conversation cost: %w", err)
	}
	return cost, nil
}

// CountConversationsBefore returns the number of conversations created before the given time.
func (s *SQLiteMemoryStore) CountConversationsBefore(ctx context.Context, before time.Time) (int, error) {
	var count int
	err := s.db.GetContext(ctx, &count,
		`SELECT COUNT(*) FROM conversations WHERE created_at < ?`, before)
	if err != nil {
		return 0, fmt.Errorf("counting old conversations: %w", err)
	}
	return count, nil
}

// PruneConversations deletes all conversations (and their messages, tool calls,
// skill usages, and stats) created before the given time.
// Returns the number of conversations deleted.
func (s *SQLiteMemoryStore) PruneConversations(ctx context.Context, before time.Time) (int, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting prune transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	oldConvFilter := `SELECT id FROM conversations WHERE created_at < ?`
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM tool_calls WHERE conversation_id IN (`+oldConvFilter+`)`, before); err != nil {
		return 0, fmt.Errorf("deleting old tool calls: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM message_skills WHERE conversation_id IN (`+oldConvFilter+`)`, before); err != nil {
		return 0, fmt.Errorf("deleting old skill usages: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM conversation_stats WHERE conversation_id IN (`+oldConvFilter+`)`, before); err != nil {
		return 0, fmt.Errorf("deleting old conversation stats: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM messages WHERE conversation_id IN (`+oldConvFilter+`)`, before); err != nil {
		return 0, fmt.Errorf("deleting old messages: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM conversations WHERE created_at < ?`, before)
	if err != nil {
		return 0, fmt.Errorf("deleting old conversations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing prune transaction: %w", err)
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}

// AddToolCalls persists tool call records linked to an assistant message.
func (s *SQLiteMemoryStore) AddToolCalls(ctx context.Context, convID string, messageID int64, calls []ToolCallRecord) error {
	if len(calls) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting tool calls transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO tool_calls (message_id, conversation_id, tool_name, server_name, round, duration_ms, success, outcome, skill_name, skill_version, error_msg)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("preparing tool call insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, tc := range calls {
		successInt := 1
		if !tc.Success {
			successInt = 0
		}
		outcome := tc.Outcome
		if outcome == "" {
			outcome = "ok"
		}
		if _, err := stmt.ExecContext(ctx, messageID, convID, tc.ToolName, tc.ServerName, tc.Round, tc.DurationMs, successInt, outcome, tc.SkillName, tc.SkillVersion, tc.ErrorMsg); err != nil {
			return fmt.Errorf("inserting tool call %q: %w", tc.ToolName, err)
		}
	}
	return tx.Commit()
}

// AddSkillUsages persists skill usage records linked to a user message.
func (s *SQLiteMemoryStore) AddSkillUsages(ctx context.Context, convID string, messageID int64, skills []SkillUsageRecord) error {
	if len(skills) == 0 {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting skill usages transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO message_skills (message_id, conversation_id, skill_name, match_type)
		 VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("preparing skill usage insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, su := range skills {
		if _, err := stmt.ExecContext(ctx, messageID, convID, su.SkillName, su.MatchType); err != nil {
			return fmt.Errorf("inserting skill usage %q: %w", su.SkillName, err)
		}
	}
	return tx.Commit()
}

// UpdateConversationStats incrementally updates the conversation_stats row.
func (s *SQLiteMemoryStore) UpdateConversationStats(ctx context.Context, convID, agent string, msg StoredMessage, toolCallCount, toolErrorCount int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO conversation_stats (conversation_id, agent, total_messages, total_cost, total_tokens_prompt, total_tokens_completion, total_tokens_cached, total_tool_calls, total_tool_errors, last_model, last_provider, updated_at)
		 VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(conversation_id) DO UPDATE SET
		   agent = excluded.agent,
		   total_messages = total_messages + 1,
		   total_cost = total_cost + excluded.total_cost,
		   total_tokens_prompt = total_tokens_prompt + excluded.total_tokens_prompt,
		   total_tokens_completion = total_tokens_completion + excluded.total_tokens_completion,
		   total_tokens_cached = total_tokens_cached + excluded.total_tokens_cached,
		   total_tool_calls = total_tool_calls + excluded.total_tool_calls,
		   total_tool_errors = total_tool_errors + excluded.total_tool_errors,
		   last_model = excluded.last_model,
		   last_provider = excluded.last_provider,
		   updated_at = CURRENT_TIMESTAMP`,
		convID, agent, msg.Cost, msg.TokensPrompt, msg.TokensCompletion, msg.TokensCached,
		toolCallCount, toolErrorCount, msg.Model, msg.Provider,
	)
	if err != nil {
		return fmt.Errorf("updating conversation stats: %w", err)
	}
	return nil
}

// GetConversationStats returns the aggregated telemetry for a conversation.
func (s *SQLiteMemoryStore) GetConversationStats(ctx context.Context, convID string) (*ConversationStatsRow, error) {
	var row ConversationStatsRow
	err := s.db.GetContext(ctx, &row,
		`SELECT conversation_id, agent, total_messages, total_cost, total_tokens_prompt,
		        total_tokens_completion, total_tokens_cached, total_tool_calls,
		        total_tool_errors, last_model, last_provider, updated_at
		 FROM conversation_stats WHERE conversation_id = ?`, convID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("getting conversation stats: %w", err)
	}
	return &row, nil
}

// ListConversationsWithStats returns conversations joined with their telemetry stats.
func (s *SQLiteMemoryStore) ListConversationsWithStats(ctx context.Context, opts SessionListOpts) ([]ConversationInfoWithStats, int, error) {
	where, args := sessionListWhere(opts)

	// Count total matching rows.
	var total int
	countQ := `SELECT COUNT(*) FROM conversations c
	           LEFT JOIN conversation_stats cs ON cs.conversation_id = c.id` + where
	if err := s.db.GetContext(ctx, &total, countQ, args...); err != nil {
		return nil, 0, fmt.Errorf("counting conversations: %w", err)
	}

	q := `SELECT c.id, c.adapter, c.external_id, c.created_at,
	             COALESCE(m.cnt, 0) AS message_count,
	             COALESCE(cs.total_cost, 0) AS total_cost,
	             COALESCE(cs.total_tokens_prompt, 0) AS total_tokens_prompt,
	             COALESCE(cs.total_tokens_completion, 0) AS total_tokens_completion,
	             COALESCE(cs.last_model, '') AS last_model,
	             COALESCE(cs.last_provider, '') AS last_provider,
	             cs.updated_at
	      FROM conversations c
	      LEFT JOIN (SELECT conversation_id, COUNT(*) AS cnt FROM messages GROUP BY conversation_id) m
	        ON m.conversation_id = c.id
	      LEFT JOIN conversation_stats cs ON cs.conversation_id = c.id` + where + `
	      ORDER BY COALESCE(cs.updated_at, c.created_at) DESC`
	if opts.Limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, opts.Limit, opts.Offset)
	}

	var results []ConversationInfoWithStats
	if err := s.db.SelectContext(ctx, &results, q, args...); err != nil {
		return nil, 0, fmt.Errorf("listing conversations with stats: %w", err)
	}
	return results, total, nil
}

// toolCallRow is the raw DB scan target for tool_calls rows.
// The success column is INTEGER (0/1) which some SQLite drivers may not
// auto-scan to bool, so we use int and convert explicitly.
type toolCallRow struct {
	ID             int64     `db:"id"`
	MessageID      int64     `db:"message_id"`
	ConversationID string    `db:"conversation_id"`
	ToolName       string    `db:"tool_name"`
	ServerName     string    `db:"server_name"`
	Round          int       `db:"round"`
	DurationMs     int64     `db:"duration_ms"`
	Success        int       `db:"success"`
	Outcome        string    `db:"outcome"`
	SkillName      string    `db:"skill_name"`
	SkillVersion   string    `db:"skill_version"`
	ErrorMsg       string    `db:"error_msg"`
	CreatedAt      time.Time `db:"created_at"`
}

// GetToolCalls returns all tool call records for a conversation.
func (s *SQLiteMemoryStore) GetToolCalls(ctx context.Context, convID string) ([]ToolCallRecord, error) {
	var rows []toolCallRow
	err := s.db.SelectContext(ctx, &rows,
		`SELECT id, message_id, conversation_id, tool_name, server_name, round, duration_ms, success, outcome, skill_name, skill_version, error_msg, created_at
		 FROM tool_calls WHERE conversation_id = ?
		 ORDER BY created_at ASC`, convID)
	if err != nil {
		return nil, fmt.Errorf("getting tool calls: %w", err)
	}
	records := make([]ToolCallRecord, len(rows))
	for i, r := range rows {
		records[i] = ToolCallRecord{
			ID: r.ID, MessageID: r.MessageID, ConversationID: r.ConversationID,
			ToolName: r.ToolName, ServerName: r.ServerName, Round: r.Round,
			DurationMs: r.DurationMs, Success: r.Success != 0, Outcome: r.Outcome,
			SkillName: r.SkillName, SkillVersion: r.SkillVersion,
			ErrorMsg: r.ErrorMsg, CreatedAt: r.CreatedAt,
		}
	}
	return records, nil
}

// GetSkillUsages returns all skill usage records for a conversation.
func (s *SQLiteMemoryStore) GetSkillUsages(ctx context.Context, convID string) ([]SkillUsageRecord, error) {
	var records []SkillUsageRecord
	err := s.db.SelectContext(ctx, &records,
		`SELECT id, message_id, conversation_id, skill_name, match_type, created_at
		 FROM message_skills WHERE conversation_id = ?
		 ORDER BY created_at ASC`, convID)
	if err != nil {
		return nil, fmt.Errorf("getting skill usages: %w", err)
	}
	return records, nil
}

// PruneByCount deletes the oldest conversations when the total exceeds maxConversations.
// Returns the number of conversations deleted.
func (s *SQLiteMemoryStore) PruneByCount(ctx context.Context, maxConversations int) (int, error) {
	if maxConversations <= 0 {
		return 0, nil
	}

	var total int
	if err := s.db.GetContext(ctx, &total, `SELECT COUNT(*) FROM conversations`); err != nil {
		return 0, fmt.Errorf("counting conversations: %w", err)
	}
	excess := total - maxConversations
	if excess <= 0 {
		return 0, nil
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting prune-by-count transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	oldestFilter := `SELECT id FROM conversations ORDER BY created_at ASC LIMIT ?`
	if _, err := tx.ExecContext(ctx, `DELETE FROM tool_calls WHERE conversation_id IN (`+oldestFilter+`)`, excess); err != nil {
		return 0, fmt.Errorf("deleting excess tool calls: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_skills WHERE conversation_id IN (`+oldestFilter+`)`, excess); err != nil {
		return 0, fmt.Errorf("deleting excess skill usages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_stats WHERE conversation_id IN (`+oldestFilter+`)`, excess); err != nil {
		return 0, fmt.Errorf("deleting excess conversation stats: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE conversation_id IN (`+oldestFilter+`)`, excess); err != nil {
		return 0, fmt.Errorf("deleting excess messages: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM conversations WHERE id IN (`+oldestFilter+`)`, excess)
	if err != nil {
		return 0, fmt.Errorf("deleting excess conversations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("committing prune-by-count transaction: %w", err)
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}

// TelemetrySummary holds aggregated telemetry for the summary endpoint.
type TelemetrySummary struct {
	ByModel []ModelCostSummary  `json:"by_model"`
	ByTool  []ToolUsageSummary  `json:"by_tool"`
	BySkill []SkillUsageSummary `json:"by_skill"`
	// ByToolSkill breaks tool reliability down per owning (skill, version) so
	// callers can compare a skill's tool behaviour across versions (e.g. did an
	// edit reduce failures?). Only attributed tool calls appear here.
	ByToolSkill []ToolSkillUsageSummary `json:"by_tool_skill"`
}

// ModelCostSummary aggregates cost/token data per model.
type ModelCostSummary struct {
	Model        string  `db:"model"          json:"model"`
	Provider     string  `db:"provider"       json:"provider"`
	TotalCost    float64 `db:"total_cost"     json:"total_cost"`
	MessageCount int     `db:"message_count"  json:"message_count"`
	TotalPrompt  int     `db:"total_prompt"   json:"total_tokens_prompt"`
	TotalCompl   int     `db:"total_completion" json:"total_tokens_completion"`
	TotalCached  int     `db:"total_cached"   json:"total_tokens_cached"`
}

// ToolUsageSummary aggregates tool call data per tool.
type ToolUsageSummary struct {
	ToolName   string `db:"tool_name"     json:"tool_name"`
	ServerName string `db:"server_name"   json:"server_name"`
	CallCount  int    `db:"call_count"    json:"call_count"`
	// The non-ok outcomes are split into RejectionCount (healthy tool, bad
	// args), FailureCount (transport/exec failures), and DenialCount (approval
	// denials), so a "healthy but argued-with" or denied tool isn't reported as
	// broken. The legacy combined error_count field (rejected + failed + denied)
	// was removed from the payload — it conflated denials with real failures and
	// was misread as a "broken tool" signal (see issue #215). Reconstruct the old
	// total as the sum of all five non-ok counts below if needed.
	RejectionCount int `db:"rejection_count" json:"rejection_count"`
	FailureCount   int `db:"failure_count"   json:"failure_count"`
	DenialCount    int `db:"denial_count"    json:"denial_count"`
	// ApprovalTimeoutCount and SupervisorErrorCount are calls that did not run
	// because nobody decided, not because anyone said no (issue #433). Rows
	// written before that fix counted both as denials.
	ApprovalTimeoutCount int `db:"approval_timeout_count" json:"approval_timeout_count"`
	SupervisorErrorCount int `db:"supervisor_error_count" json:"supervisor_error_count"`
	// CachedCount counts calls served from the within-turn idempotent-result
	// cache. Included in CallCount (the model did make the call) but excluded
	// from AvgDuration (0ms hits would make a slow tool look fast).
	CachedCount int     `db:"cached_count"    json:"cached_count"`
	AvgDuration float64 `db:"avg_duration"    json:"avg_duration_ms"`
}

// ToolSkillUsageSummary aggregates tool call data per owning (skill, version).
// The outcome split mirrors ToolUsageSummary; the legacy combined error_count
// field was removed from the payload (issue #215) — prefer FailureCount for a
// "broken tool" signal and read DenialCount separately (approval denials aren't
// faults).
type ToolSkillUsageSummary struct {
	SkillName            string  `db:"skill_name"      json:"skill_name"`
	SkillVersion         string  `db:"skill_version"   json:"skill_version"`
	ToolName             string  `db:"tool_name"       json:"tool_name"`
	ServerName           string  `db:"server_name"     json:"server_name"`
	CallCount            int     `db:"call_count"      json:"call_count"`
	RejectionCount       int     `db:"rejection_count"        json:"rejection_count"`
	FailureCount         int     `db:"failure_count"          json:"failure_count"`
	DenialCount          int     `db:"denial_count"           json:"denial_count"`
	ApprovalTimeoutCount int     `db:"approval_timeout_count" json:"approval_timeout_count"`
	SupervisorErrorCount int     `db:"supervisor_error_count" json:"supervisor_error_count"`
	CachedCount          int     `db:"cached_count"           json:"cached_count"`
	AvgDuration          float64 `db:"avg_duration"           json:"avg_duration_ms"`
}

// SkillUsageSummary aggregates skill usage data per skill.
type SkillUsageSummary struct {
	SkillName  string `db:"skill_name"  json:"skill_name"`
	MatchCount int    `db:"match_count" json:"match_count"`
	MatchTypes string `db:"match_types" json:"match_types"`
}

// AgentCostSummary aggregates cost/token data per agent from persistent storage.
type AgentCostSummary struct {
	Agent        string  `db:"agent"            json:"agent"`
	Cost         float64 `db:"total_cost"       json:"cost"`
	InputTokens  int     `db:"total_prompt"     json:"input_tokens"`
	OutputTokens int     `db:"total_completion"  json:"output_tokens"`
	Messages     int     `db:"total_messages"   json:"messages"`
	Sessions     int     `db:"sessions"         json:"sessions"`
}

// ProviderCostSummary aggregates cost/token data per provider from message-level records.
type ProviderCostSummary struct {
	Provider     string  `db:"provider"          json:"provider"`
	Cost         float64 `db:"total_cost"        json:"cost"`
	InputTokens  int     `db:"total_prompt"      json:"input_tokens"`
	OutputTokens int     `db:"total_completion"   json:"output_tokens"`
	CachedTokens int     `db:"total_cached"      json:"cached_tokens"`
	Messages     int     `db:"messages"          json:"messages"`
}

// GetTelemetrySummary returns aggregated telemetry data, optionally filtered by time range.
func (s *SQLiteMemoryStore) GetTelemetrySummary(ctx context.Context, since, until *time.Time) (*TelemetrySummary, error) {
	summary := &TelemetrySummary{}

	timeFilter, args := buildTimeFilter(since, until)

	// Cost by model.
	modelQuery := `SELECT model, provider, SUM(cost) AS total_cost, COUNT(*) AS message_count,
	               SUM(tokens_prompt) AS total_prompt, SUM(tokens_completion) AS total_completion,
	               SUM(tokens_cached) AS total_cached
	               FROM messages WHERE role = 'assistant' AND model != ''` + timeFilter + `
	               GROUP BY model, provider ORDER BY total_cost DESC`
	if err := s.db.SelectContext(ctx, &summary.ByModel, modelQuery, args...); err != nil {
		return nil, fmt.Errorf("querying model summary: %w", err)
	}

	// Tool call frequency.
	toolQuery := `SELECT tool_name, server_name, COUNT(*) AS call_count,
	              SUM(CASE WHEN outcome = 'rejected' THEN 1 ELSE 0 END) AS rejection_count,
	              SUM(CASE WHEN outcome = 'failed' THEN 1 ELSE 0 END) AS failure_count,
	              SUM(CASE WHEN outcome = 'denied' THEN 1 ELSE 0 END) AS denial_count,
	              SUM(CASE WHEN outcome = 'approval_timeout' THEN 1 ELSE 0 END) AS approval_timeout_count,
	              SUM(CASE WHEN outcome = 'supervisor_error' THEN 1 ELSE 0 END) AS supervisor_error_count,
	              SUM(CASE WHEN outcome = 'cached' THEN 1 ELSE 0 END) AS cached_count,
	              COALESCE(AVG(CASE WHEN outcome != 'cached' THEN duration_ms END), 0) AS avg_duration
	              FROM tool_calls WHERE 1=1` + timeFilter + `
	              GROUP BY tool_name, server_name ORDER BY call_count DESC`
	if err := s.db.SelectContext(ctx, &summary.ByTool, toolQuery, args...); err != nil {
		return nil, fmt.Errorf("querying tool summary: %w", err)
	}

	// Skill usage frequency.
	skillQuery := `SELECT skill_name, COUNT(*) AS match_count,
	               GROUP_CONCAT(DISTINCT match_type) AS match_types
	               FROM message_skills WHERE 1=1` + timeFilter + `
	               GROUP BY skill_name ORDER BY match_count DESC`
	if err := s.db.SelectContext(ctx, &summary.BySkill, skillQuery, args...); err != nil {
		return nil, fmt.Errorf("querying skill summary: %w", err)
	}

	// Tool reliability per owning (skill, version). Same outcome split as the
	// global by_tool query, restricted to attributed calls so unowned
	// (interactive multi-match) calls don't pollute per-version comparisons.
	//
	// Cardinality is (skills x versions x tools). It's not explicitly capped:
	// old versions age out because tool_calls rows are pruned with their
	// conversations (max_conversations retention), and callers can pass a
	// since/days window. TODO: if a fast-churning skill ever bloats the
	// get_cost_summary payload, cap to the last N versions per skill (window
	// over MAX(created_at) — not the version string, which sorts lexically).
	toolSkillQuery := `SELECT skill_name, skill_version, tool_name, server_name, COUNT(*) AS call_count,
	              SUM(CASE WHEN outcome = 'rejected' THEN 1 ELSE 0 END) AS rejection_count,
	              SUM(CASE WHEN outcome = 'failed' THEN 1 ELSE 0 END) AS failure_count,
	              SUM(CASE WHEN outcome = 'denied' THEN 1 ELSE 0 END) AS denial_count,
	              SUM(CASE WHEN outcome = 'approval_timeout' THEN 1 ELSE 0 END) AS approval_timeout_count,
	              SUM(CASE WHEN outcome = 'supervisor_error' THEN 1 ELSE 0 END) AS supervisor_error_count,
	              SUM(CASE WHEN outcome = 'cached' THEN 1 ELSE 0 END) AS cached_count,
	              COALESCE(AVG(CASE WHEN outcome != 'cached' THEN duration_ms END), 0) AS avg_duration
	              FROM tool_calls WHERE skill_name != ''` + timeFilter + `
	              GROUP BY skill_name, skill_version, tool_name, server_name
	              ORDER BY skill_name, skill_version, call_count DESC`
	if err := s.db.SelectContext(ctx, &summary.ByToolSkill, toolSkillQuery, args...); err != nil {
		return nil, fmt.Errorf("querying tool-skill summary: %w", err)
	}

	return summary, nil
}

// GetCostsByAgent returns per-agent aggregated cost data from persistent storage.
func (s *SQLiteMemoryStore) GetCostsByAgent(ctx context.Context) ([]AgentCostSummary, error) {
	var results []AgentCostSummary
	err := s.db.SelectContext(ctx, &results,
		`SELECT agent,
		        SUM(total_cost) AS total_cost,
		        SUM(total_tokens_prompt) AS total_prompt,
		        SUM(total_tokens_completion) AS total_completion,
		        SUM(total_messages) AS total_messages,
		        COUNT(*) AS sessions
		 FROM conversation_stats
		 WHERE agent != ''
		 GROUP BY agent
		 ORDER BY total_cost DESC`)
	if err != nil {
		return nil, fmt.Errorf("querying costs by agent: %w", err)
	}
	return results, nil
}

// GetCostsByProvider returns per-provider aggregated cost data from message-level records.
func (s *SQLiteMemoryStore) GetCostsByProvider(ctx context.Context) ([]ProviderCostSummary, error) {
	var results []ProviderCostSummary
	err := s.db.SelectContext(ctx, &results,
		`SELECT provider,
		        SUM(cost) AS total_cost,
		        SUM(tokens_prompt) AS total_prompt,
		        SUM(tokens_completion) AS total_completion,
		        SUM(tokens_cached) AS total_cached,
		        COUNT(*) AS messages
		 FROM messages
		 WHERE role = 'assistant' AND provider != ''
		 GROUP BY provider
		 ORDER BY total_cost DESC`)
	if err != nil {
		return nil, fmt.Errorf("querying costs by provider: %w", err)
	}
	return results, nil
}

// buildTimeFilter creates a SQL time filter clause and args for since/until parameters.
func buildTimeFilter(since, until *time.Time) (string, []any) {
	var filter string
	var args []any
	if since != nil {
		filter += ` AND created_at >= ?`
		args = append(args, *since)
	}
	if until != nil {
		filter += ` AND created_at <= ?`
		args = append(args, *until)
	}
	return filter, args
}

func (s *SQLiteMemoryStore) Close() error {
	return s.db.Close()
}

// ---------------------------------------------------------------------------
// ActiveChannelStore implementation
// ---------------------------------------------------------------------------

func (s *SQLiteMemoryStore) GetActiveChannel(ctx context.Context, adapterKey string) (string, error) {
	var name string
	err := s.db.GetContext(ctx, &name,
		`SELECT channel_name FROM active_channels WHERE adapter_key = ?`, adapterKey)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("getting active channel for %q: %w", adapterKey, err)
	}
	return name, nil
}

func (s *SQLiteMemoryStore) SetActiveChannel(ctx context.Context, adapterKey, channelName string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO active_channels (adapter_key, channel_name, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(adapter_key) DO UPDATE SET channel_name = excluded.channel_name, updated_at = CURRENT_TIMESTAMP`,
		adapterKey, channelName)
	if err != nil {
		return fmt.Errorf("setting active channel for %q: %w", adapterKey, err)
	}
	return nil
}

func (s *SQLiteMemoryStore) ClearActiveChannel(ctx context.Context, adapterKey string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM active_channels WHERE adapter_key = ?`, adapterKey)
	if err != nil {
		return fmt.Errorf("clearing active channel for %q: %w", adapterKey, err)
	}
	return nil
}

func (s *SQLiteMemoryStore) ListActiveChannels(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT adapter_key, channel_name FROM active_channels`)
	if err != nil {
		return nil, fmt.Errorf("listing active channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[string]string)
	for rows.Next() {
		var key, name string
		if err := rows.Scan(&key, &name); err != nil {
			return nil, fmt.Errorf("scanning active channel row: %w", err)
		}
		result[key] = name
	}
	return result, rows.Err()
}

// --- Skill telemetry ---

func (s *SQLiteMemoryStore) BumpSkillView(ctx context.Context, agent, skill string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, view_count, last_viewed_at, created_at)
		VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			view_count = view_count + 1,
			last_viewed_at = CURRENT_TIMESTAMP`,
		skill, agent)
	if err != nil {
		return fmt.Errorf("bumping skill view: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) BumpSkillUse(ctx context.Context, agent, skill string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, use_count, last_used_at, created_at)
		VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			use_count = use_count + 1,
			last_used_at = CURRENT_TIMESTAMP`,
		skill, agent)
	if err != nil {
		return fmt.Errorf("bumping skill use: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) BumpSkillPatch(ctx context.Context, agent, skill string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, patch_count, last_patched_at, created_at)
		VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			patch_count = patch_count + 1,
			last_patched_at = CURRENT_TIMESTAMP`,
		skill, agent)
	if err != nil {
		return fmt.Errorf("bumping skill patch: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) GetSkillUsage(ctx context.Context, agent, skill string) (*SkillUsageStats, error) {
	var stats SkillUsageStats
	err := s.db.GetContext(ctx, &stats,
		`SELECT skill_name, agent_name, view_count, use_count, patch_count,
		        last_viewed_at, last_used_at, last_patched_at, created_at,
		        state, pinned, archived_at, origin
		 FROM skill_usage WHERE agent_name = ? AND skill_name = ?`,
		agent, skill)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting skill usage: %w", err)
	}
	return &stats, nil
}

func (s *SQLiteMemoryStore) ListSkillUsage(ctx context.Context, agent string) ([]SkillUsageStats, error) {
	var stats []SkillUsageStats
	err := s.db.SelectContext(ctx, &stats,
		`SELECT skill_name, agent_name, view_count, use_count, patch_count,
		        last_viewed_at, last_used_at, last_patched_at, created_at,
		        state, pinned, archived_at, origin
		 FROM skill_usage WHERE agent_name = ?
		 ORDER BY skill_name ASC`,
		agent)
	if err != nil {
		return nil, fmt.Errorf("listing skill usage: %w", err)
	}
	return stats, nil
}

func (s *SQLiteMemoryStore) SetSkillState(ctx context.Context, agent, skill, state string) error {
	var archivedAt any
	if state == "archived" {
		archivedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, state, archived_at, created_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			state = excluded.state,
			archived_at = excluded.archived_at`,
		skill, agent, state, archivedAt)
	if err != nil {
		return fmt.Errorf("setting skill state: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) SetSkillPinned(ctx context.Context, agent, skill string, pinned bool) error {
	pinnedInt := 0
	if pinned {
		pinnedInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, pinned, created_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			pinned = excluded.pinned`,
		skill, agent, pinnedInt)
	if err != nil {
		return fmt.Errorf("setting skill pinned: %w", err)
	}
	return nil
}

func (s *SQLiteMemoryStore) SetSkillOrigin(ctx context.Context, agent, skill, origin string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_usage (skill_name, agent_name, origin, created_at)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(agent_name, skill_name) DO UPDATE SET
			origin = excluded.origin`,
		skill, agent, origin)
	if err != nil {
		return fmt.Errorf("setting skill origin: %w", err)
	}
	return nil
}

// --- Skill revisions (undo journal) ---

// Skill mutation kinds recorded in skill_revisions.op. The name always
// describes the mutation that happened, never its inverse.
const (
	SkillOpCreate = "create"
	SkillOpUpdate = "update"
	SkillOpRename = "rename"
	SkillOpDelete = "delete"
)

// Actors recorded in skill_revisions.actor — who caused the mutation.
// SkillActorRevert marks a row written by an undo, which is what makes a revert
// itself revertible (and what a future auto-revert curator must refuse to
// auto-undo, or it would oscillate).
const (
	SkillActorSelf    = "self"    // the agent editing its own skills (config MCP)
	SkillActorUser    = "user"    // an operator via REST or external MCP
	SkillActorCurator = "curator" // an automated maintenance pass
	SkillActorRevert  = "revert"  // the inverse of an earlier revision
)

// SkillRevision is one row of the skill mutation undo journal. It records the
// on-disk state that existed *before* a mutation, so the mutation can be undone
// exactly once.
//
// PriorName and PriorPayload are pointers because NULL is load-bearing: a NULL
// PriorPayload means the skill file did not exist before the mutation (the
// prior state is "absent"), which is a different instruction to the reverter
// than an empty file.
type SkillRevision struct {
	ID           int64  `db:"id"            json:"id"`
	Agent        string `db:"agent"         json:"agent"`
	TransitionID string `db:"transition_id" json:"transition_id"`
	// Seq orders revisions within one transition. It is assigned by
	// AppendSkillRevision; whatever a caller sets here is ignored.
	Seq       int    `db:"seq"        json:"seq"`
	Op        string `db:"op"         json:"op"`
	SkillName string `db:"skill_name" json:"skill_name"`
	// PriorName is the name before a rename; nil for every other op.
	PriorName *string `db:"prior_name" json:"prior_name,omitempty"`
	// PriorPayload is the raw file content before the mutation; nil when no
	// file existed (always so for SkillOpCreate).
	PriorPayload *string `db:"prior_payload" json:"prior_payload,omitempty"`
	// NewVersion and PriorVersion are the frontmatter versions after and
	// before the mutation. They are the join key against tool_calls
	// (skill_name/skill_version), i.e. by_tool_skill in GetTelemetrySummary —
	// not skill_usage, which is version-less. Empty means unknown (e.g. the
	// prior bytes did not parse).
	NewVersion   string    `db:"new_version"   json:"new_version,omitempty"`
	PriorVersion string    `db:"prior_version" json:"prior_version,omitempty"`
	Actor        string    `db:"actor"         json:"actor"`
	CreatedAt    time.Time `db:"created_at" json:"created_at"`
	// RevertedAt is nil while the revision is armed (revertible) and set once
	// it has been disposed of by a revert.
	RevertedAt *time.Time `db:"reverted_at" json:"reverted_at,omitempty"`
}

// skillRevisionColumns is the shared SELECT list. The COALESCEs keep the
// version fields plain strings (empty = unknown) rather than pointers.
const skillRevisionColumns = `id, agent, transition_id, seq, op, skill_name,
	       prior_name, prior_payload,
	       COALESCE(new_version, '') AS new_version,
	       COALESCE(prior_version, '') AS prior_version,
	       actor, created_at, reverted_at`

// AppendSkillRevision records a skill mutation and returns the new revision id.
// seq is assigned here as the next value within (agent, transition_id), so a
// caller only has to supply the transition id.
func (s *SQLiteMemoryStore) AppendSkillRevision(ctx context.Context, r SkillRevision) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO skill_revisions
			(agent, transition_id, seq, op, skill_name, prior_name,
			 prior_payload, new_version, prior_version, actor)
		VALUES (?, ?,
			(SELECT COALESCE(MAX(seq), 0) + 1 FROM skill_revisions
			  WHERE agent = ? AND transition_id = ?),
			?, ?, ?, ?, ?, ?, ?)`,
		r.Agent, r.TransitionID,
		r.Agent, r.TransitionID,
		r.Op, r.SkillName, r.PriorName, r.PriorPayload,
		r.NewVersion, r.PriorVersion, r.Actor)
	if err != nil {
		return 0, fmt.Errorf("appending skill revision: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("reading skill revision id: %w", err)
	}
	return id, nil
}

// LatestSkillRevision returns the newest still-armed revision for a skill, or
// for the whole agent when skillName is empty. Returns (nil, nil) when there is
// nothing left to revert.
func (s *SQLiteMemoryStore) LatestSkillRevision(ctx context.Context, agent, skillName string) (*SkillRevision, error) {
	query := `SELECT ` + skillRevisionColumns + `
		FROM skill_revisions
		WHERE agent = ? AND reverted_at IS NULL
		ORDER BY id DESC LIMIT 1`
	args := []any{agent}
	if skillName != "" {
		query = `SELECT ` + skillRevisionColumns + `
			FROM skill_revisions
			WHERE agent = ? AND skill_name = ? AND reverted_at IS NULL
			ORDER BY id DESC LIMIT 1`
		args = append(args, skillName)
	}

	var rev SkillRevision
	err := s.db.GetContext(ctx, &rev, query, args...)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting latest skill revision: %w", err)
	}
	return &rev, nil
}

// GetSkillRevision returns a revision by id regardless of whether it is still
// armed. Returns (nil, nil) when no such revision exists.
func (s *SQLiteMemoryStore) GetSkillRevision(ctx context.Context, id int64) (*SkillRevision, error) {
	var rev SkillRevision
	err := s.db.GetContext(ctx, &rev,
		`SELECT `+skillRevisionColumns+` FROM skill_revisions WHERE id = ?`, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting skill revision %d: %w", id, err)
	}
	return &rev, nil
}

// MarkSkillRevisionReverted claims a revision for undoing and reports whether
// this caller won the claim. The conditional UPDATE is the whole at-most-once
// mechanism: two concurrent reverts of the same revision both run the
// statement, exactly one affects a row, and the loser is told the revision was
// already disposed of. Because the flag lives in SQLite rather than memory, the
// guarantee also survives a restart.
func (s *SQLiteMemoryStore) MarkSkillRevisionReverted(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE skill_revisions SET reverted_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND reverted_at IS NULL`, id)
	if err != nil {
		return false, fmt.Errorf("claiming skill revision %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking skill revision claim %d: %w", id, err)
	}
	return n == 1, nil
}

// TransitionSkillRevisions returns the still-armed revisions of one transition
// in LIFO order (newest first) — the order they must be undone in.
func (s *SQLiteMemoryStore) TransitionSkillRevisions(ctx context.Context, agent, transitionID string) ([]SkillRevision, error) {
	var revs []SkillRevision
	err := s.db.SelectContext(ctx, &revs,
		`SELECT `+skillRevisionColumns+`
		 FROM skill_revisions
		 WHERE agent = ? AND transition_id = ? AND reverted_at IS NULL
		 ORDER BY seq DESC, id DESC`, agent, transitionID)
	if err != nil {
		return nil, fmt.Errorf("listing skill revisions for transition %q: %w", transitionID, err)
	}
	return revs, nil
}

// RenameSkillRevisionsAgent moves an agent's journal to its new name, so
// skill_revert and the self-edited mark still see edits made before a rename.
// Rows already under newName belong to a deleted agent and are dropped first,
// or a revert could undo that agent's edit on this one's skills.
func (s *SQLiteMemoryStore) RenameSkillRevisionsAgent(ctx context.Context, oldName, newName string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("starting skill revision rename: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM skill_revisions WHERE agent = ?`, newName); err != nil {
		return fmt.Errorf("clearing stale skill revisions for %q: %w", newName, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE skill_revisions SET agent = ? WHERE agent = ?`, newName, oldName); err != nil {
		return fmt.Errorf("renaming skill revisions from %q to %q: %w", oldName, newName, err)
	}
	return tx.Commit()
}

// DeleteSkillRevisionsAgent drops a deleted agent's journal, so a later agent
// given the same name does not inherit its revisions.
func (s *SQLiteMemoryStore) DeleteSkillRevisionsAgent(ctx context.Context, name string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM skill_revisions WHERE agent = ?`, name); err != nil {
		return fmt.Errorf("deleting skill revisions for %q: %w", name, err)
	}
	return nil
}

// TurnMessage is one {role, content} pair of context preceding a turn. It is
// the shape eval task pinned history is stored in.
type TurnMessage struct {
	Role    string `db:"role"    json:"role"`
	Content string `db:"content" json:"content"`
}

// InterestingTurn is one past user turn with the facts that decide whether it
// is worth offering as an eval test case. The facts are raw — which signals
// count, and how they rank, is the caller's policy (internal/eval decides
// both, since the cost decile is relative to the pool it asked for).
type InterestingTurn struct {
	MessageID      int64     `db:"message_id"`
	ConversationID string    `db:"conversation_id"`
	Content        string    `db:"content"`
	CreatedAt      time.Time `db:"created_at"`
	// Agent is the agent that handled the conversation, empty when its stats
	// row was pruned.
	Agent string `db:"agent"`
	// ToolCalls, MaxRound, Faults, ReplyCost and ReplyContent describe the
	// assistant reply to this turn: the next assistant message in the
	// conversation. ReplyContent is capped at replyPreviewMax runes.
	ToolCalls    int     `db:"tool_calls"`
	MaxRound     int     `db:"max_round"`
	Faults       int     `db:"faults"`
	ReplyCost    float64 `db:"reply_cost"`
	ReplyContent string  `db:"reply_content"`
	// CommandMatches counts skills that matched this turn via a command
	// trigger (match_type 'command'), as opposed to always-on or scheduled.
	CommandMatches int `db:"command_matches"`
	// Preceding holds up to precedingTurns messages immediately before this
	// one, oldest first, each capped at precedingContentMax runes.
	Preceding []TurnMessage `db:"-"`
}

// InterestingTurnStore is the narrow telemetry surface behind the eval
// "suggest test cases from history" endpoint. It is deliberately not folded
// into MemoryStore or TelemetryStore: obtain one by type-asserting a
// MemoryStore, the same way the API layer reaches TelemetryStore.
type InterestingTurnStore interface {
	ListInterestingTurns(ctx context.Context, q InterestingTurnQuery) ([]InterestingTurn, error)
}

// InterestingTurnQuery bounds a ListInterestingTurns call.
type InterestingTurnQuery struct {
	// Agent scopes the pool to one agent; empty means every agent.
	Agent string
	// Since is the oldest turn considered.
	Since time.Time
	// Limit bounds the candidate pool, not the number of suggestions.
	Limit int
	// Kind, when set, keeps only turns of that TurnKind. It is applied in SQL,
	// before Limit, so a rare kind is not crowded out of the pool.
	Kind string
}

// A past turn's kind, by the first rule that matches: a command-triggered
// skill, then a scheduler-generated prompt, then tool weight, else chat. The
// values are eval's history category slugs, and eval's categoryFor applies the
// same rules in Go; TestCategoryFor_AgreesWithStoreKind pins the two together.
const (
	TurnKindSkillCommand = "skill_command"
	TurnKindScheduled    = "scheduled"
	TurnKindToolHeavy    = "tool_heavy"
	TurnKindChat         = "chat"
)

// ToolHeavyThreshold is the tool-call count, or the round count, at which a
// turn reads as tool-heavy.
const ToolHeavyThreshold = 3

// ScheduledPrefix opens every prompt scheduler.FormatScheduledText builds,
// for both of its labels.
const ScheduledPrefix = "[Scheduled"

const (
	// precedingTurns is how many messages of context travel with a candidate,
	// enough to pin a short history without turning a suggestion into a
	// transcript.
	precedingTurns = 4
	// precedingContentMax caps each preceding message so one runaway tool dump
	// cannot dominate the response.
	precedingContentMax = 2000
	// replyPreviewMax caps the answering reply carried with a candidate: enough
	// to recognise what the agent did, not the whole answer.
	replyPreviewMax = 1000
	// interestingTurnsMaxLimit bounds the candidate pool. Preceding context is
	// fetched per turn, so the pool size is also the query count.
	interestingTurnsMaxLimit = 500
	// sqliteDatetimeLayout is what CURRENT_TIMESTAMP writes into a DATETIME
	// column.
	sqliteDatetimeLayout = "2006-01-02 15:04:05"
)

// turnKindSQL classifies a row of interestingTurnsQuery by the TurnKind rules.
// Built from the shared constants so the thresholds cannot drift from Go's.
var turnKindSQL = fmt.Sprintf(`CASE
        WHEN COALESCE(ms.command_matches, 0) > 0 THEN '%s'
        WHEN substr(c.content, 1, %d) = '%s' THEN '%s'
        WHEN COALESCE(tc.tool_calls, 0) >= %d OR COALESCE(tc.max_round, 0) >= %d THEN '%s'
        ELSE '%s'
    END`,
	TurnKindSkillCommand,
	len(ScheduledPrefix), ScheduledPrefix, TurnKindScheduled,
	ToolHeavyThreshold, ToolHeavyThreshold, TurnKindToolHeavy,
	TurnKindChat)

// interestingTurnsQuery pairs each user message with the assistant message
// that answered it (the next assistant row in the conversation) and rolls up
// that reply's tool calls. Agent scoping goes through conversation_stats,
// LEFT-joined so an unfiltered call still sees turns whose stats row was
// pruned.
var interestingTurnsQuery = `
SELECT
    c.message_id,
    c.conversation_id,
    c.content,
    c.created_at,
    c.agent,
    COALESCE(tc.tool_calls, 0)     AS tool_calls,
    COALESCE(tc.max_round, 0)      AS max_round,
    COALESCE(tc.faults, 0)         AS faults,
    COALESCE(r.cost, 0)            AS reply_cost,
    substr(r.content, 1, ?)        AS reply_content,
    COALESCE(ms.command_matches, 0) AS command_matches
FROM (
    SELECT m.id AS message_id, m.conversation_id, m.content, m.created_at,
           COALESCE(cs.agent, '') AS agent,
           (SELECT a.id FROM messages a
             WHERE a.conversation_id = m.conversation_id
               AND a.role = 'assistant'
               AND a.id > m.id
             ORDER BY a.id LIMIT 1) AS reply_id
    FROM messages m
    LEFT JOIN conversation_stats cs ON cs.conversation_id = m.conversation_id
    WHERE m.role = 'user'
      AND m.created_at >= ?
      AND (? = '' OR cs.agent = ?)
) c
JOIN messages r ON r.id = c.reply_id
LEFT JOIN (
    SELECT message_id,
           COUNT(*) AS tool_calls,
           MAX(round) AS max_round,
           SUM(CASE WHEN outcome IN ('rejected', 'failed') THEN 1 ELSE 0 END) AS faults
    FROM tool_calls GROUP BY message_id
) tc ON tc.message_id = c.reply_id
LEFT JOIN (
    SELECT message_id,
           SUM(CASE WHEN match_type = 'command' THEN 1 ELSE 0 END) AS command_matches
    FROM message_skills GROUP BY message_id
) ms ON ms.message_id = c.message_id
WHERE (? = '' OR ` + turnKindSQL + ` = ?)
ORDER BY c.created_at DESC, c.message_id DESC
LIMIT ?`

// ListInterestingTurns returns the most recent answered user turns matching q,
// newest first, with the reply telemetry a suggestion ranker needs.
func (s *SQLiteMemoryStore) ListInterestingTurns(ctx context.Context, q InterestingTurnQuery) ([]InterestingTurn, error) {
	limit := q.Limit
	if limit <= 0 || limit > interestingTurnsMaxLimit {
		limit = interestingTurnsMaxLimit
	}
	var turns []InterestingTurn
	// Bound as SQLite's own DATETIME text rather than a time.Time: created_at
	// is stored by CURRENT_TIMESTAMP in that layout, and the comparison is a
	// string comparison whichever way the driver renders the parameter.
	sinceText := q.Since.UTC().Format(sqliteDatetimeLayout)
	// Bind order is statement-text order: the reply cap sits in the outer
	// select list, ahead of the subquery's own bounds.
	if err := s.db.SelectContext(ctx, &turns, interestingTurnsQuery,
		replyPreviewMax+1, sinceText, q.Agent, q.Agent, q.Kind, q.Kind, limit); err != nil {
		return nil, fmt.Errorf("listing interesting turns: %w", err)
	}
	for i := range turns {
		turns[i].ReplyContent = truncateRunes(turns[i].ReplyContent, replyPreviewMax)
		preceding, err := s.precedingMessages(ctx, turns[i].ConversationID, turns[i].MessageID)
		if err != nil {
			return nil, err
		}
		turns[i].Preceding = preceding
	}
	return turns, nil
}

// precedingMessages returns the messages immediately before msgID in its
// conversation, oldest first.
func (s *SQLiteMemoryStore) precedingMessages(ctx context.Context, convID string, msgID int64) ([]TurnMessage, error) {
	var msgs []TurnMessage
	err := s.db.SelectContext(ctx, &msgs,
		`SELECT role, substr(content, 1, ?) AS content
		 FROM messages
		 WHERE conversation_id = ? AND id < ?
		 ORDER BY id DESC LIMIT ?`,
		precedingContentMax+1, convID, msgID, precedingTurns)
	if err != nil {
		return nil, fmt.Errorf("loading context before message %d: %w", msgID, err)
	}
	slices.Reverse(msgs)
	for i := range msgs {
		msgs[i].Content = truncateRunes(msgs[i].Content, precedingContentMax)
	}
	return msgs, nil
}

// truncateRunes cuts s to at most n runes, marking the cut with an ellipsis.
func truncateRunes(s string, n int) string {
	count := 0
	for i := range s {
		count++
		if count > n {
			return s[:i] + "…"
		}
	}
	return s
}

// MessageSearchHit represents a single FTS5 search result.
type MessageSearchHit struct {
	ID             int64     `db:"id"              json:"id"`
	ConversationID string    `db:"conversation_id" json:"conversation_id"`
	Role           string    `db:"role"            json:"role"`
	CreatedAt      time.Time `db:"created_at"      json:"created_at"`
	Snippet        string    `db:"snippet"         json:"snippet"`
}

// sanitizeFTS5Query quotes bare tokens that contain internal hyphens so FTS5
// doesn't misinterpret them as NOT operators (e.g. "2026-05-16" would become
// 2026 NOT 05 NOT 16, failing with "no such column: 05").
func sanitizeFTS5Query(query string) string {
	var result strings.Builder
	result.Grow(len(query) + 16)
	i := 0
	for i < len(query) {
		if query[i] == '"' {
			// Pass quoted phrases through unchanged.
			j := i + 1
			for j < len(query) && query[j] != '"' {
				j++
			}
			if j < len(query) {
				j++
			}
			result.WriteString(query[i:j])
			i = j
			continue
		}
		if query[i] == ' ' || query[i] == '\t' {
			result.WriteByte(query[i])
			i++
			continue
		}
		// Read a bare token (stops at whitespace or opening quote).
		j := i
		for j < len(query) && query[j] != ' ' && query[j] != '\t' && query[j] != '"' {
			j++
		}
		token := query[i:j]
		if fts5TokenNeedsQuoting(token) {
			result.WriteByte('"')
			result.WriteString(token)
			result.WriteByte('"')
		} else {
			result.WriteString(token)
		}
		i = j
	}
	return result.String()
}

// fts5TokenNeedsQuoting returns true for bare tokens with internal hyphens
// (dates, hyphenated words) that FTS5 would misparse. Leading-hyphen NOT
// prefixes and FTS5 keywords are left alone.
func fts5TokenNeedsQuoting(token string) bool {
	if len(token) == 0 {
		return false
	}
	// Leading hyphen is a valid NOT prefix.
	if token[0] == '-' {
		return false
	}
	// FTS5 operators and functions.
	upper := strings.ToUpper(token)
	switch upper {
	case "AND", "OR", "NOT":
		return false
	}
	if strings.HasPrefix(upper, "NEAR(") {
		return false
	}
	return strings.ContainsRune(token, '-')
}

// SearchMessages performs a full-text search across messages, optionally
// filtered by agent name via the conversation_stats join.
func (s *SQLiteMemoryStore) SearchMessages(ctx context.Context, query string, limit int, agentFilter string) ([]MessageSearchHit, error) {
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("search query must not be empty")
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	query = sanitizeFTS5Query(query)

	rows, err := s.db.QueryxContext(ctx, `
		SELECT
			m.id,
			m.conversation_id,
			m.role,
			m.created_at,
			snippet(messages_fts, 0, '<b>', '</b>', '...', 32) AS snippet
		FROM messages_fts
		JOIN messages m ON m.id = messages_fts.rowid
		JOIN conversation_stats cs ON cs.conversation_id = m.conversation_id
		WHERE messages_fts MATCH ?
		  AND (? = '' OR cs.agent = ?)
		ORDER BY rank
		LIMIT ?
	`, query, agentFilter, agentFilter, limit)
	if err != nil {
		return nil, fmt.Errorf("searching messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var hits []MessageSearchHit
	for rows.Next() {
		var h MessageSearchHit
		if err := rows.StructScan(&h); err != nil {
			return nil, fmt.Errorf("scanning search hit: %w", err)
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// initFTS5 creates the FTS5 virtual table and triggers, then backfills
// any existing messages not yet indexed.
func initFTS5(db *sqlx.DB) error {
	for _, stmt := range fts5Statements {
		if _, err := db.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("FTS5 schema: %w", err)
		}
	}
	if _, err := db.Exec(fts5Backfill); err != nil {
		return fmt.Errorf("FTS5 backfill: %w", err)
	}
	return nil
}
