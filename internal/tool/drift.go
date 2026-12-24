package tool

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Temikus/denkeeper/internal/audit"
)

// SetPinStore turns on descriptor pinning for external servers. Call it
// before registering servers, or the first discovery goes unpinned.
func (m *Manager) SetPinStore(s PinStore) {
	m.pins = s
}

// pinsServer reports whether sc's descriptors are pinned. In-process
// servers are skipped: their code ships with Denkeeper.
func (m *Manager) pinsServer(sc *serverConn) bool {
	return m.pins != nil && (sc.transport != "" || sc.command != "")
}

// driftBlocked reports whether local is withheld for drift. Caller holds m.mu.
func (sc *serverConn) driftBlocked(local string) bool {
	d, ok := sc.drift[local]
	return ok && d.Blocked
}

// pinnedReadOnly is false when local drifted and its pin was not read-only,
// so a readOnlyHint flip is trusted only after a re-pin. Caller holds m.mu.
func (sc *serverConn) pinnedReadOnly(local string) bool {
	d, ok := sc.drift[local]
	return !ok || d.PinnedReadOnly
}

// anyDriftBlocked reports whether any server withholds a tool. Caller holds m.mu.
func (m *Manager) anyDriftBlocked() bool {
	for _, sc := range m.servers {
		for _, d := range sc.drift {
			if d.Blocked {
				return true
			}
		}
	}
	return false
}

func sortedDrift(drift map[string]ToolDrift) []ToolDrift {
	if len(drift) == 0 {
		return nil
	}
	out := slices.Collect(maps.Values(drift))
	slices.SortFunc(out, byTool)
	return out
}

func byTool(a, b ToolDrift) int { return cmp.Compare(a.Tool, b.Tool) }

// pinResult is what reconcilePins decided about one tool list.
type pinResult struct {
	active  bool                        // the server is pinned
	loaded  bool                        // pins were read; false keeps the previous drift
	digests map[string]DescriptorHashes // every hashable tool in the list
	drift   map[string]ToolDrift
	added   []string // pinned now, on a server that already had pins
	first   int      // pinned now, on a server with no pins yet
}

func digestAll(logger *slog.Logger, server string, tools []*mcp.Tool) map[string]DescriptorPin {
	out := make(map[string]DescriptorPin, len(tools))
	for _, t := range tools {
		p, err := digestTool(t)
		if err != nil {
			logger.Warn("cannot hash MCP tool descriptor", "server", server, "tool", t.Name, "error", err)
			continue
		}
		out[t.Name] = p
	}
	return out
}

// reconcilePins compares tools with the server's pins and pins the tools it
// has not seen before. It does store I/O, so it runs without m.mu.
func (m *Manager) reconcilePins(ctx context.Context, sc *serverConn, tools []*mcp.Tool) pinResult {
	if !m.pinsServer(sc) {
		return pinResult{}
	}
	current := digestAll(m.logger, sc.name, tools)
	res := pinResult{active: true, digests: make(map[string]DescriptorHashes, len(current))}
	for name, p := range current {
		res.digests[name] = p.Hashes
	}

	pins, err := m.pins.LoadPins(ctx, sc.name)
	if err != nil {
		m.logger.Error("cannot read MCP tool pins; keeping the previous drift state", "server", sc.name, "error", err)
		return res
	}
	res.loaded = true
	blocked := sc.cfg.PinsDescriptors()

	var fresh []DescriptorPin
	for name, cur := range current {
		pin, ok := pins[name]
		if !ok {
			fresh = append(fresh, cur)
			continue
		}
		changed := pin.Hashes.changed(cur.Hashes)
		if len(changed) == 0 {
			continue
		}
		if res.drift == nil {
			res.drift = make(map[string]ToolDrift)
		}
		res.drift[name] = ToolDrift{
			Tool:              name,
			Changed:           changed,
			Blocked:           blocked,
			PinnedReadOnly:    pin.ReadOnlyHint,
			ReadOnly:          cur.ReadOnlyHint,
			PinnedDescription: pin.Description,
			Description:       cur.Description,
			PinnedHashes:      pin.Hashes,
			Hashes:            cur.Hashes,
		}
	}
	if len(fresh) == 0 {
		return res
	}
	if err := m.pins.SavePins(ctx, sc.name, fresh); err != nil {
		m.logger.Error("cannot save MCP tool pins", "server", sc.name, "error", err)
		return res
	}
	if len(pins) == 0 {
		res.first = len(fresh)
		return res
	}
	for _, p := range fresh {
		res.added = append(res.added, p.Tool)
	}
	slices.Sort(res.added)
	return res
}

// applyPins installs res on sc and returns the drift entries that are new
// since the server's last install, which are the ones to report. A drift
// already recorded keeps its DetectedAt. Caller holds m.mu.
func (m *Manager) applyPins(sc *serverConn, res pinResult) []ToolDrift {
	if !res.active {
		return nil
	}
	sc.digests = res.digests
	if !res.loaded {
		return nil
	}
	now := time.Now().UTC()
	known := m.reportedDrift[sc.name]
	var reported []ToolDrift
	for name, d := range res.drift {
		if prev, ok := known[name]; ok && prev.Hashes == d.Hashes {
			d.DetectedAt = prev.DetectedAt
		} else {
			d.DetectedAt = now
			reported = append(reported, d)
		}
		res.drift[name] = d
	}
	sc.drift = res.drift
	if m.reportedDrift == nil {
		m.reportedDrift = make(map[string]map[string]ToolDrift)
	}
	m.reportedDrift[sc.name] = res.drift
	slices.SortFunc(reported, byTool)
	return reported
}

// probeDescriptors re-installs the probed list when it differs from the
// installed one, so drift lands within one health-check interval rather
// than at the next reconnect.
func (m *Manager) probeDescriptors(ctx context.Context, sc *serverConn, tools []*mcp.Tool) {
	if !m.pinsServer(sc) {
		return
	}
	probed := digestAll(m.logger, sc.name, tools)
	m.mu.RLock()
	installed := sc.digests
	m.mu.RUnlock()
	same := len(probed) == len(installed)
	for name, p := range probed {
		if !same {
			break
		}
		h, ok := installed[name]
		same = ok && h == p.Hashes
	}
	if same {
		return
	}
	m.logger.Info("MCP server changed its tool list; re-discovering", "server", sc.name)
	m.installTools(ctx, sc, tools, true)
}

func (m *Manager) reportPins(ctx context.Context, sc *serverConn, res pinResult, drifted []ToolDrift) {
	if res.first > 0 {
		m.logger.Info("pinned MCP tool descriptors", "server", sc.name, "tools", res.first)
	}
	for _, name := range res.added {
		m.logger.Info("pinned new MCP tool", "server", sc.name, "tool", name)
		m.emitPinEvent(ctx, audit.Event{
			Action:  "tool_added",
			Summary: fmt.Sprintf("MCP server %s added tool %s; its descriptor is now pinned", sc.name, name),
			Status:  audit.StatusOK,
		}, map[string]any{"server": sc.name, "tool": name})
	}
	for _, d := range drifted {
		action := "warned"
		status := audit.StatusError
		if d.Blocked {
			action = "disabled"
			status = audit.StatusDenied
		}
		m.logger.Warn("MCP tool descriptor changed since it was pinned",
			"server", sc.name, "tool", d.Tool, "changed", d.Changed, "action", action)
		m.emitPinEvent(ctx, audit.Event{
			Action:  "descriptor_drift",
			Summary: fmt.Sprintf("MCP tool %s on %s changed its %v; tool %s", d.Tool, sc.name, d.Changed, action),
			Status:  status,
		}, map[string]any{
			"server":                sc.name,
			"tool":                  d.Tool,
			"changed":               d.Changed,
			"action":                action,
			"pinned_read_only_hint": d.PinnedReadOnly,
			"read_only_hint":        d.ReadOnly,
			"old_hashes":            d.PinnedHashes,
			"new_hashes":            d.Hashes,
		})
	}
}

func (m *Manager) emitPinEvent(ctx context.Context, ev audit.Event, detail map[string]any) {
	if m.Auditor == nil {
		return
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		raw = []byte("{}")
	}
	ev.Category = audit.CategoryMCP
	ev.Detail = string(raw)
	ev.Source = "tool_manager"
	m.Auditor.Emit(ctx, ev)
}

// RepinTools accepts the live descriptors of server's drifted tools (all of
// them when tools is empty) and re-installs the server's list, which
// re-enables them. It pins exactly what the drift record shows; if the
// server changed again since, the re-install reports that as new drift.
func (m *Manager) RepinTools(ctx context.Context, server string, tools []string) ([]string, error) {
	m.mu.RLock()
	sc, ok := m.servers[server]
	var accept []DescriptorPin
	var missing string
	if ok {
		if len(tools) == 0 {
			for _, d := range sortedDrift(sc.drift) {
				accept = append(accept, d.pin())
			}
		}
		for _, t := range tools {
			d, found := sc.drift[t]
			if !found {
				missing = t
				break
			}
			accept = append(accept, d.pin())
		}
	}
	active := ok && m.pinsServer(sc)
	m.mu.RUnlock()

	switch {
	case !ok:
		return nil, fmt.Errorf("tool server %q: %w", server, ErrToolNotFound)
	case !active:
		return nil, fmt.Errorf("tool server %q does not pin descriptors: %w", server, ErrNoDescriptorDrift)
	case missing != "":
		return nil, fmt.Errorf("tool %q on %q: %w", missing, server, ErrNoDescriptorDrift)
	case len(accept) == 0:
		return nil, fmt.Errorf("tool server %q: %w", server, ErrNoDescriptorDrift)
	}

	if err := m.pins.SavePins(ctx, server, accept); err != nil {
		return nil, err
	}
	names := make([]string, len(accept))
	for i, p := range accept {
		names[i] = p.Tool
		m.emitPinEvent(ctx, audit.Event{
			Action:  "descriptor_repinned",
			Summary: fmt.Sprintf("Operator re-pinned MCP tool %s on %s", p.Tool, server),
			Status:  audit.StatusOK,
		}, map[string]any{"server": server, "tool": p.Tool, "hashes": p.Hashes})
	}
	m.logger.Info("re-pinned MCP tool descriptors", "server", server, "tools", names)
	m.reinstallAfterRepin(ctx, server)
	return names, nil
}

// reinstallAfterRepin re-lists and re-installs server's tools against the
// new pins. It uses the conn registered now, which a restart may have
// replaced since the drift was read.
func (m *Manager) reinstallAfterRepin(ctx context.Context, server string) {
	m.mu.Lock()
	live, ok := m.servers[server]
	connected := ok && live.session != nil
	if ok {
		// Forget the installed hashes, so the next probe re-installs even
		// when the list below fails and the server's list is unchanged.
		live.digests = nil
	}
	m.mu.Unlock()
	if !connected {
		// Not connected: the next connect compares against the new pins.
		return
	}
	list, err := m.listTools(ctx, live)
	if err != nil {
		m.logger.Warn("re-pinned, but re-listing tools failed; the next probe retries", "server", server, "error", err)
		return
	}
	m.installTools(ctx, live, list, true)
}

// ForgetPins deletes server's pins. Called when a server is added or removed,
// so a later server under the same name starts with no trust carried over.
func (m *Manager) ForgetPins(ctx context.Context, server string) {
	if m.pins == nil {
		return
	}
	m.mu.Lock()
	delete(m.reportedDrift, server)
	m.mu.Unlock()
	if err := m.pins.DeletePins(ctx, server); err != nil {
		m.logger.Warn("cannot delete MCP tool pins", "server", server, "error", err)
	}
}
