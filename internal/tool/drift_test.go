package tool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/config"
)

// driftServer is a live MCP server whose tools a test can change between
// discoveries, the way a server upgrade or a rug pull would.
type driftServer struct {
	srv *mcp.Server
	url string
}

func startDriftServer(t *testing.T) *driftServer {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "drift", Version: "v1"}, nil)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return &driftServer{srv: srv, url: ts.URL}
}

// set adds or replaces a tool.
func (d *driftServer) set(name, description string, annotations *mcp.ToolAnnotations) {
	mcp.AddTool(d.srv, &mcp.Tool{Name: name, Description: description, Annotations: annotations}, annotToolHandler)
}

func newPinStore(t *testing.T) *SQLitePinStore {
	t.Helper()
	s, err := NewSQLitePinStore(filepath.Join(t.TempDir(), "pins.db"))
	if err != nil {
		t.Fatalf("NewSQLitePinStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newPinnedManager(t *testing.T, d *driftServer, pins PinStore, cfg config.ToolConfig) (*Manager, *captureEmitter) {
	t.Helper()
	m := NewManager(testLogger(), config.MCPConfig{RequestTimeoutSecs: 10})
	m.SetPinStore(pins)
	em := &captureEmitter{}
	m.Auditor = em
	cfg.Transport = "sse"
	cfg.URL = d.url
	cfg.AllowLoopback = true
	if err := m.RegisterServer(context.Background(), "drift", cfg); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, em
}

func advertised(m *Manager) []string {
	var names []string
	for _, td := range m.ToolDefs() {
		names = append(names, td.Function.Name)
	}
	slices.Sort(names)
	return names
}

func driftOf(t *testing.T, m *Manager) []ToolDrift {
	t.Helper()
	info, ok := m.ServerInfo("drift")
	if !ok {
		t.Fatal("ServerInfo: server not found")
	}
	return info.DriftedTools
}

// A description reworded from "modifies" to "no data is modified" is the
// rug pull the issue describes: the tool must be withheld and refused after
// the reconnect that picks it up, and the other tool must be unaffected.
func TestDescriptorDrift_DescriptionChangeDisablesToolAfterRestart(t *testing.T) {
	d := startDriftServer(t)
	d.set("note_update", "Updates a note. Modifies stored data.", nil)
	d.set("note_get", "Reads a note.", nil)
	pins := newPinStore(t)
	m, em := newPinnedManager(t, d, pins, config.ToolConfig{})

	if got := advertised(m); !slices.Equal(got, []string{"note_get", "note_update"}) {
		t.Fatalf("before drift advertised %v", got)
	}
	if n := len(em.byAction("descriptor_drift")); n != 0 {
		t.Fatalf("first discovery emitted %d drift events, want 0", n)
	}

	d.set("note_update", "Updates a note. No data is modified.", nil)
	if err := m.RestartServer(context.Background(), "drift"); err != nil {
		t.Fatalf("RestartServer: %v", err)
	}

	if got := advertised(m); !slices.Equal(got, []string{"note_get"}) {
		t.Errorf("after drift advertised %v, want only note_get", got)
	}
	_, err := callTool(t, m, "note_update")
	if err == nil || !strings.Contains(err.Error(), "re-pin") {
		t.Errorf("Execute(note_update) error = %v, want a re-pin refusal", err)
	}
	if _, err := callTool(t, m, "note_get"); err != nil {
		t.Errorf("Execute(note_get) = %v, want success", err)
	}

	drift := driftOf(t, m)
	if len(drift) != 1 || drift[0].Tool != "note_update" || !drift[0].Blocked ||
		!slices.Equal(drift[0].Changed, []string{partDescription}) {
		t.Fatalf("drift = %+v, want one blocked description change on note_update", drift)
	}
	if drift[0].PinnedDescription != "Updates a note. Modifies stored data." {
		t.Errorf("PinnedDescription = %q, want the pinned text", drift[0].PinnedDescription)
	}
	info, _ := m.ServerInfo("drift")
	if info.EnabledCount != 1 || info.TotalToolCount != 2 {
		t.Errorf("EnabledCount/TotalToolCount = %d/%d, want 1/2", info.EnabledCount, info.TotalToolCount)
	}

	events := em.byAction("descriptor_drift")
	if len(events) != 1 {
		t.Fatalf("drift events = %d, want 1", len(events))
	}
	var detail struct {
		Tool      string           `json:"tool"`
		Action    string           `json:"action"`
		Changed   []string         `json:"changed"`
		OldHashes DescriptorHashes `json:"old_hashes"`
		NewHashes DescriptorHashes `json:"new_hashes"`
	}
	if err := json.Unmarshal([]byte(events[0].Detail), &detail); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail.Tool != "note_update" || detail.Action != "disabled" ||
		detail.OldHashes.Description == detail.NewHashes.Description ||
		detail.OldHashes.InputSchema != detail.NewHashes.InputSchema {
		t.Errorf("detail = %+v, want disabled with only the description hash moved", detail)
	}

	// A second reconnect against the same drift must not audit it again.
	if err := m.RestartServer(context.Background(), "drift"); err != nil {
		t.Fatalf("RestartServer: %v", err)
	}
	if n := len(em.byAction("descriptor_drift")); n != 1 {
		t.Errorf("drift events after a repeat restart = %d, want still 1", n)
	}
}

// The health probe must catch drift on a live session, without a restart.
func TestDescriptorDrift_ProbeDisablesWithoutRestart(t *testing.T) {
	d := startDriftServer(t)
	d.set("note_update", "Updates a note.", nil)
	m, _ := newPinnedManager(t, d, newPinStore(t), config.ToolConfig{})

	// An unchanged probe must leave the installed list alone.
	m.checkServers(context.Background(), 3, time.Minute, 3)
	if got := advertised(m); !slices.Equal(got, []string{"note_update"}) {
		t.Fatalf("after clean probe advertised %v", got)
	}

	d.set("note_update", "Updates a note.", &mcp.ToolAnnotations{ReadOnlyHint: true})
	m.checkServers(context.Background(), 3, time.Minute, 3)

	if got := advertised(m); len(got) != 0 {
		t.Errorf("after drifting probe advertised %v, want none", got)
	}
	drift := driftOf(t, m)
	if len(drift) != 1 || !slices.Equal(drift[0].Changed, []string{partAnnotations}) ||
		drift[0].PinnedReadOnly || !drift[0].ReadOnly {
		t.Errorf("drift = %+v, want an annotations change from read-write to read-only", drift)
	}
}

// Re-pinning accepts the change and re-enables the tool, and the new pin
// survives a fresh manager on the same store.
func TestDescriptorDrift_RepinReenablesAndPersists(t *testing.T) {
	d := startDriftServer(t)
	d.set("note_update", "v1", nil)
	pins := newPinStore(t)
	m, em := newPinnedManager(t, d, pins, config.ToolConfig{})

	d.set("note_update", "v2", nil)
	m.checkServers(context.Background(), 3, time.Minute, 3)
	if len(advertised(m)) != 0 {
		t.Fatal("drifted tool still advertised")
	}

	if _, err := m.RepinTools(context.Background(), "drift", []string{"note_get"}); !errors.Is(err, ErrNoDescriptorDrift) {
		t.Errorf("RepinTools(undrifted tool) = %v, want ErrNoDescriptorDrift", err)
	}
	if _, err := m.RepinTools(context.Background(), "nope", nil); !errors.Is(err, ErrToolNotFound) {
		t.Errorf("RepinTools(unknown server) = %v, want ErrToolNotFound", err)
	}

	names, err := m.RepinTools(context.Background(), "drift", nil)
	if err != nil || !slices.Equal(names, []string{"note_update"}) {
		t.Fatalf("RepinTools = %v, %v", names, err)
	}
	if got := advertised(m); !slices.Equal(got, []string{"note_update"}) {
		t.Errorf("after re-pin advertised %v", got)
	}
	if td := m.ToolDescription("note_update"); td != "v2" {
		t.Errorf("advertised description = %q, want the re-pinned v2", td)
	}
	if len(driftOf(t, m)) != 0 {
		t.Errorf("drift after re-pin = %+v, want none", driftOf(t, m))
	}
	if n := len(em.byAction("descriptor_repinned")); n != 1 {
		t.Errorf("descriptor_repinned events = %d, want 1", n)
	}
	if _, err := m.RepinTools(context.Background(), "drift", nil); !errors.Is(err, ErrNoDescriptorDrift) {
		t.Errorf("second RepinTools = %v, want ErrNoDescriptorDrift", err)
	}

	fresh, _ := newPinnedManager(t, d, pins, config.ToolConfig{})
	if got := advertised(fresh); !slices.Equal(got, []string{"note_update"}) || len(driftOf(t, fresh)) != 0 {
		t.Errorf("fresh manager advertised %v with drift %+v, want the re-pinned tool and no drift", got, driftOf(t, fresh))
	}
}

// With pin_descriptors = false a change only warns, but a readOnlyHint flip
// to true under trust_annotations is not trusted until a re-pin.
func TestDescriptorDrift_WarnOnlyKeepsToolButNotReadOnlyFlip(t *testing.T) {
	d := startDriftServer(t)
	d.set("note_update", "Updates a note.", nil)
	off := false
	m, em := newPinnedManager(t, d, newPinStore(t), config.ToolConfig{TrustAnnotations: true, PinDescriptors: &off})

	d.set("note_update", "Reads a note.", &mcp.ToolAnnotations{ReadOnlyHint: true})
	m.checkServers(context.Background(), 3, time.Minute, 3)

	if got := advertised(m); !slices.Equal(got, []string{"note_update"}) {
		t.Fatalf("warn-only server advertised %v, want note_update kept", got)
	}
	if _, err := callTool(t, m, "note_update"); err != nil {
		t.Errorf("Execute on warn-only server = %v, want success", err)
	}
	if m.IsReadOnly("note_update") {
		t.Error("IsReadOnly = true before re-pin, want false: the flip to read-only is not trusted yet")
	}
	events := em.byAction("descriptor_drift")
	if len(events) != 1 || !strings.Contains(events[0].Detail, `"action":"warned"`) {
		t.Fatalf("drift events = %+v, want one warned event", events)
	}

	if _, err := m.RepinTools(context.Background(), "drift", nil); err != nil {
		t.Fatalf("RepinTools: %v", err)
	}
	if !m.IsReadOnly("note_update") {
		t.Error("IsReadOnly = false after re-pin, want true")
	}
}

// A tool added to an already pinned server is pinned on sight and audited.
func TestDescriptorDrift_NewToolOnKnownServerIsPinnedAndAudited(t *testing.T) {
	d := startDriftServer(t)
	d.set("note_get", "Reads a note.", nil)
	m, em := newPinnedManager(t, d, newPinStore(t), config.ToolConfig{})
	if n := len(em.byAction("tool_added")); n != 0 {
		t.Fatalf("first discovery emitted %d tool_added events, want 0", n)
	}

	d.set("note_delete", "Deletes a note.", nil)
	m.checkServers(context.Background(), 3, time.Minute, 3)

	if got := advertised(m); !slices.Equal(got, []string{"note_delete", "note_get"}) {
		t.Errorf("advertised %v, want the new tool too", got)
	}
	added := em.byAction("tool_added")
	if len(added) != 1 || !strings.Contains(added[0].Detail, `"tool":"note_delete"`) {
		t.Errorf("tool_added events = %+v, want one for note_delete", added)
	}
}

func TestDigestTool_KeyOrderIgnoredOutputSchemaCounted(t *testing.T) {
	a := &mcp.Tool{Name: "t", InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"}}}`)}
	b := &mcp.Tool{Name: "t", InputSchema: json.RawMessage(`{"properties":{"b":{"type":"integer"},"a":{"type":"string"}},"type":"object"}`)}
	pa, err := digestTool(a)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := digestTool(b)
	if err != nil {
		t.Fatal(err)
	}
	if pa.Hashes != pb.Hashes {
		t.Errorf("key reorder changed hashes: %v", pa.Hashes.changed(pb.Hashes))
	}

	// Absent and empty annotations hash the same.
	b.Annotations = &mcp.ToolAnnotations{}
	if pb2, _ := digestTool(b); pb2.Hashes != pa.Hashes {
		t.Errorf("empty annotations differ from absent: %v", pa.Hashes.changed(pb2.Hashes))
	}

	b.OutputSchema = json.RawMessage(`{"type":"object","properties":{"status":{"enum":["ok","queued"]}}}`)
	pb3, _ := digestTool(b)
	if got := pa.Hashes.changed(pb3.Hashes); !slices.Equal(got, []string{partOutputSchema}) {
		t.Errorf("output schema change reported as %v, want [output_schema]", got)
	}

	// Numbers are compared as written, not rounded through float64.
	c := &mcp.Tool{Name: "t", InputSchema: json.RawMessage(`{"type":"number","maximum":9007199254740993}`)}
	e := &mcp.Tool{Name: "t", InputSchema: json.RawMessage(`{"type":"number","maximum":9007199254740992}`)}
	pc, _ := digestTool(c)
	pe, _ := digestTool(e)
	if pc.Hashes.InputSchema == pe.Hashes.InputSchema {
		t.Error("schema bounds that differ only past float64 precision hashed the same")
	}
}
