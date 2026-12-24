package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

// ErrNoDescriptorDrift is returned when a re-pin names a tool whose
// descriptor still matches its pin. Handlers classify with errors.Is.
var ErrNoDescriptorDrift = errors.New("tool descriptor has not changed since it was pinned")

// Descriptor parts, as named in ToolDrift.Changed and audit details.
const (
	partDescription  = "description"
	partInputSchema  = "input_schema"
	partOutputSchema = "output_schema"
	partAnnotations  = "annotations"
)

// DescriptorHashes holds a SHA-256 per descriptor part, so a drift record can
// say which part moved. Schemas and annotations are hashed as canonical JSON
// (sorted keys), so a server that only reorders keys does not drift.
type DescriptorHashes struct {
	Description  string `json:"description"`
	InputSchema  string `json:"input_schema"`
	OutputSchema string `json:"output_schema"`
	Annotations  string `json:"annotations"`
}

// changed lists the parts that differ, in a fixed order.
func (h DescriptorHashes) changed(other DescriptorHashes) []string {
	var parts []string
	if h.Description != other.Description {
		parts = append(parts, partDescription)
	}
	if h.InputSchema != other.InputSchema {
		parts = append(parts, partInputSchema)
	}
	if h.OutputSchema != other.OutputSchema {
		parts = append(parts, partOutputSchema)
	}
	if h.Annotations != other.Annotations {
		parts = append(parts, partAnnotations)
	}
	return parts
}

// DescriptorPin is the descriptor of one tool as the operator accepted it.
// Description keeps the text so a drift record can show what it replaced.
type DescriptorPin struct {
	Tool         string
	Hashes       DescriptorHashes
	ReadOnlyHint bool
	Description  string
	PinnedAt     time.Time
}

// PinStore persists descriptor pins per server. Satisfied by *SQLitePinStore.
type PinStore interface {
	LoadPins(ctx context.Context, server string) (map[string]DescriptorPin, error)
	SavePins(ctx context.Context, server string, pins []DescriptorPin) error
	DeletePins(ctx context.Context, server string) error
}

// ToolDrift is a tool whose live descriptor differs from its pin.
type ToolDrift struct {
	Tool    string   `json:"tool"`
	Changed []string `json:"changed"`
	// Blocked is true when the server pins descriptors (the default): the
	// tool is withheld and refused until an operator re-pins it.
	Blocked bool `json:"blocked"`
	// PinnedReadOnly and ReadOnly are the readOnlyHint values. A tool counts
	// as read-only only when both are true, so a false→true flip is not
	// trusted even on a warn-only server.
	PinnedReadOnly    bool             `json:"pinned_read_only_hint"`
	ReadOnly          bool             `json:"read_only_hint"`
	PinnedDescription string           `json:"pinned_description"`
	Description       string           `json:"description"`
	PinnedHashes      DescriptorHashes `json:"pinned_hashes"`
	Hashes            DescriptorHashes `json:"hashes"`
	DetectedAt        time.Time        `json:"detected_at"`
}

// pin returns the live descriptor as a pin, for re-pinning.
func (d ToolDrift) pin() DescriptorPin {
	return DescriptorPin{Tool: d.Tool, Hashes: d.Hashes, ReadOnlyHint: d.ReadOnly, Description: d.Description}
}

// digestTool hashes one discovered tool descriptor.
func digestTool(t *mcp.Tool) (DescriptorPin, error) {
	in, err := canonicalHash(t.InputSchema)
	if err != nil {
		return DescriptorPin{}, fmt.Errorf("hashing input schema: %w", err)
	}
	out, err := canonicalHash(t.OutputSchema)
	if err != nil {
		return DescriptorPin{}, fmt.Errorf("hashing output schema: %w", err)
	}
	// Absent and empty annotations say the same thing; hash them the same.
	ann := t.Annotations
	if ann == nil {
		ann = &mcp.ToolAnnotations{}
	}
	annHash, err := canonicalHash(ann)
	if err != nil {
		return DescriptorPin{}, fmt.Errorf("hashing annotations: %w", err)
	}
	desc := sha256.Sum256([]byte(t.Description))
	return DescriptorPin{
		Tool: t.Name,
		Hashes: DescriptorHashes{
			Description:  hex.EncodeToString(desc[:]),
			InputSchema:  in,
			OutputSchema: out,
			Annotations:  annHash,
		},
		ReadOnlyHint: ann.ReadOnlyHint,
		Description:  t.Description,
	}, nil
}

// canonicalHash hashes v re-encoded with sorted object keys. Numbers keep
// their literal text (UseNumber), so no float rounding can hide a change.
func canonicalHash(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return "", err
	}
	canon, err := json.Marshal(generic)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

const pinSchema = `
CREATE TABLE IF NOT EXISTS mcp_tool_pins (
    server             TEXT    NOT NULL,
    tool               TEXT    NOT NULL,
    description_hash   TEXT    NOT NULL,
    input_schema_hash  TEXT    NOT NULL,
    output_schema_hash TEXT    NOT NULL,
    annotations_hash   TEXT    NOT NULL,
    read_only_hint     INTEGER NOT NULL DEFAULT 0,
    description        TEXT    NOT NULL DEFAULT '',
    pinned_at          DATETIME NOT NULL,
    PRIMARY KEY (server, tool)
);
`

// SQLitePinStore keeps pins in the main Denkeeper database.
type SQLitePinStore struct {
	db *sqlx.DB
}

// NewSQLitePinStore opens dbPath and creates the pin table if needed.
func NewSQLitePinStore(dbPath string) (*SQLitePinStore, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0750); err != nil {
		return nil, fmt.Errorf("creating database directory: %w", err)
	}
	db, err := sqlx.Open("sqlite", dbPath+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("opening pin database: %w", err)
	}
	if _, err := db.Exec(pinSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initializing pin schema: %w", err)
	}
	return &SQLitePinStore{db: db}, nil
}

// Close closes the database connection.
func (s *SQLitePinStore) Close() error { return s.db.Close() }

type pinRow struct {
	Tool         string    `db:"tool"`
	Description  string    `db:"description_hash"`
	InputSchema  string    `db:"input_schema_hash"`
	OutputSchema string    `db:"output_schema_hash"`
	Annotations  string    `db:"annotations_hash"`
	ReadOnlyHint bool      `db:"read_only_hint"`
	Text         string    `db:"description"`
	PinnedAt     time.Time `db:"pinned_at"`
}

// LoadPins returns server's pins keyed by tool name.
func (s *SQLitePinStore) LoadPins(ctx context.Context, server string) (map[string]DescriptorPin, error) {
	var rows []pinRow
	err := s.db.SelectContext(ctx, &rows, `SELECT tool, description_hash, input_schema_hash,
		output_schema_hash, annotations_hash, read_only_hint, description, pinned_at
		FROM mcp_tool_pins WHERE server = ?`, server)
	if err != nil {
		return nil, fmt.Errorf("loading pins for %q: %w", server, err)
	}
	pins := make(map[string]DescriptorPin, len(rows))
	for _, r := range rows {
		pins[r.Tool] = DescriptorPin{
			Tool:         r.Tool,
			Hashes:       DescriptorHashes{r.Description, r.InputSchema, r.OutputSchema, r.Annotations},
			ReadOnlyHint: r.ReadOnlyHint,
			Description:  r.Text,
			PinnedAt:     r.PinnedAt,
		}
	}
	return pins, nil
}

// SavePins inserts or replaces pins in one transaction.
func (s *SQLitePinStore) SavePins(ctx context.Context, server string, pins []DescriptorPin) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("saving pins for %q: %w", server, err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	for _, p := range pins {
		_, err := tx.ExecContext(ctx, `INSERT INTO mcp_tool_pins (server, tool, description_hash,
			input_schema_hash, output_schema_hash, annotations_hash, read_only_hint, description, pinned_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (server, tool) DO UPDATE SET description_hash = excluded.description_hash,
				input_schema_hash = excluded.input_schema_hash, output_schema_hash = excluded.output_schema_hash,
				annotations_hash = excluded.annotations_hash, read_only_hint = excluded.read_only_hint,
				description = excluded.description, pinned_at = excluded.pinned_at`,
			server, p.Tool, p.Hashes.Description, p.Hashes.InputSchema, p.Hashes.OutputSchema,
			p.Hashes.Annotations, p.ReadOnlyHint, p.Description, now)
		if err != nil {
			return fmt.Errorf("saving pin %s/%s: %w", server, p.Tool, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("saving pins for %q: %w", server, err)
	}
	return nil
}

// DeletePins removes every pin for server.
func (s *SQLitePinStore) DeletePins(ctx context.Context, server string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM mcp_tool_pins WHERE server = ?`, server); err != nil {
		return fmt.Errorf("deleting pins for %q: %w", server, err)
	}
	return nil
}
