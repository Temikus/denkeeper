package configmcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pelletier/go-toml/v2"

	"github.com/Temikus/denkeeper/internal/adapter"
	"github.com/Temikus/denkeeper/internal/agent"
	"github.com/Temikus/denkeeper/internal/approval"
	"github.com/Temikus/denkeeper/internal/audit"
	"github.com/Temikus/denkeeper/internal/config"
	"github.com/Temikus/denkeeper/internal/scheduler"
	"github.com/Temikus/denkeeper/internal/security"
	"github.com/Temikus/denkeeper/internal/skill"
	"github.com/Temikus/denkeeper/internal/tool"
)

// registerTools registers all Config MCP tools. Every tool is gated on the
// dependency its handler needs: an absent dep means the tool is never
// registered, rather than registered and failing at call time. Capability is
// therefore a property of the Deps a caller passes — which is what lets
// read-mostly engines (the post-turn reviewer) be constrained by construction.
func (s *Server) registerTools() {
	s.registerSkillTools()
	s.registerScheduleTools()

	// Tool & plugin management (registered only when a lifecycle manager is wired).
	if s.deps.LifecycleMgr != nil {
		s.registerLifecycleTools()
	}

	// Fallback configuration tool.
	if s.deps.SetFallbacks != nil {
		s.registerFallbackTools()
	}

	// Cost summary tool.
	if s.deps.CostSummary != nil {
		s.registerCostTools()
	}

	// KV store tools (registered only when a KVStore is provided).
	if s.deps.KVStore != nil {
		s.registerKVTools()
	}

	// Task tools (registered only when the task service and an agent name are provided).
	if s.deps.Tasks != nil && s.deps.AgentName != "" {
		s.registerTaskTools()
	}

	// Browser profile tools (registered only when browser automation is enabled).
	if s.deps.BrowserProfiles != nil {
		s.registerBrowserTools()
	}

	// Persona tools (registered only when the section reader is provided).
	// Write tools inside are gated separately on their own deps.
	if s.deps.GetPersonaSection != nil {
		s.registerPersonaTools()
	}

	// Channel tools (registered only when channel access is available).
	if s.deps.GetChannels != nil {
		s.registerChannelTools()
	}

	// Session search (registered only when SearchMessages is provided).
	if s.deps.SearchMessages != nil {
		s.registerSearchTools()
	}

	// Own audit view. Without an agent name the scope filter would match nothing.
	if s.deps.AuditStore != nil && s.deps.AgentName != "" {
		s.registerAuditTools()
	}

	// Own health report. The agent is AgentName, so without one there is
	// nothing to scope to.
	if s.deps.OpsReport != nil && s.deps.AgentName != "" {
		s.registerOpsTools()
	}
}

// registerSkillTools registers the skill_* tools, each gated on the deps its
// handler dereferences.
//
//nolint:gocyclo // one branch per optional dep; splitting further would obscure the gate/tool pairing.
func (s *Server) registerSkillTools() {
	if s.deps.AgentSkillsDir != "" && s.deps.AppendSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_create",
			Description: "Create a new skill file for this agent. In supervised mode the tool call requires operator approval.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name":        {"type": "string",  "description": "Unique skill slug (e.g. send-daily-report)"},
					"description":{"type": "string",  "description": "One-line description of what this skill does"},
					"version":     {"type": "string",  "description": "Semver string, e.g. 1.0.0"},
					"triggers":    {"type": "array", "items": {"type": "string"}, "description": "Trigger strings, e.g. [\"command:skill-name\"]. To run the skill on a schedule, set the schedule's skill instead: skills do not carry schedule: triggers."},
					"body":        {"type": "string",  "description": "Markdown body — the skill instructions"},
					"max_tool_rounds": {"type": "integer", "minimum": 0, "description": "Optional cap on tool-call ROUNDS (not calls) for turns this skill drives. Omit or 0 for no cap; it can only lower the agent's budget, never raise it. Prefer this over telling the model in the body to count its own tool calls."},
					"max_output_tokens": {"type": "integer", "minimum": 0, "description": "Optional cap on output tokens per completion for turns this skill drives. Omit or 0 for no skill cap. It lowers a cap set on the agent or in [llm], and is sent as is when neither sets one."},
					"requires_tools": {"type": "array", "items": {"type": "string"}, "description": "Optional list of tool names this skill depends on (frontmatter [requires] tools). Declaring it documents the skill's tool surface; omit when the skill needs no particular tools."}
				},
				"required": ["name", "body"]
			}`),
		}, s.handleSkillCreate)
	}

	if s.deps.GetSkills != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_list",
			Description: "Return the list of skills currently loaded for this agent. scheduled_by names the schedules that run each skill.",
			InputSchema: json.RawMessage(`{"type": "object", "properties": {}}`),
		}, s.handleSkillList)
	}

	if s.deps.GetSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_get",
			Description: "Return the full details of a skill including its body content. scheduled_by names the schedules that run it.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name": {"type": "string", "description": "Name of the skill to retrieve"}
				},
				"required": ["name"]
			}`),
		}, s.handleSkillGet)
	}

	// Only an agent that runs skills on demand wires AlwaysOnSkills; the
	// post-turn reviewer does not, so its pinned tool set stays as it is.
	if s.deps.GetSkill != nil && s.deps.AlwaysOnSkills != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_load",
			Description: "Load a skill's instructions so you can follow them on this turn. Call it when a request fits a skill listed under Available Skills whose instructions are not already in your prompt. Returns the skill's body and the names of its sub-files, which skill_read_file reads.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name": {"type": "string", "description": "Name of the skill, as listed under Available Skills"}
				},
				"required": ["name"]
			}`),
		}, s.handleSkillLoad)
	}

	if s.deps.UpdateSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_update",
			Description: "Update an existing skill's content. In supervised mode the tool call requires operator approval.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name":        {"type": "string",  "description": "Name of the skill to update (must already exist)"},
					"new_name":    {"type": "string",  "description": "Rename the skill to this name (omit to keep current name)"},
					"description":{"type": "string",  "description": "New description (omit to keep current)"},
					"version":     {"type": "string",  "description": "New version (omit to keep current)"},
					"triggers":    {"type": "array", "items": {"type": "string"}, "description": "New triggers (omit to keep current). schedule: triggers are refused, and any edit removes the ones a skill already has: a schedule names the skill it runs."},
					"body":        {"type": "string",  "description": "New markdown body (omit to keep current)"},
					"max_tool_rounds": {"type": "integer", "minimum": 0, "description": "New cap on tool-call ROUNDS (not calls) for turns this skill drives; 0 removes the cap (omit to keep current). It can only lower the agent's budget, never raise it."},
					"max_output_tokens": {"type": "integer", "minimum": 0, "description": "New cap on output tokens per completion for turns this skill drives; 0 removes the cap (omit to keep current). It lowers a cap set on the agent or in [llm], and is sent as is when neither sets one."},
					"requires_tools": {"type": "array", "items": {"type": "string"}, "description": "New list of required tool names (omit to keep current; pass [] to clear)."}
				},
				"required": ["name"]
			}`),
		}, s.handleSkillUpdate)
	}

	if s.deps.GetSkill != nil && s.deps.UpdateSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_patch",
			Description: "Find-and-replace in a skill's body. The old_string must match exactly once. More surgical than skill_update for small edits.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name":       {"type": "string", "description": "Name of the skill to patch"},
					"old_string": {"type": "string", "description": "Exact text to find (must match exactly once)"},
					"new_string": {"type": "string", "description": "Replacement text (empty string deletes the match)"}
				},
				"required": ["name", "old_string", "new_string"]
			}`),
		}, s.handleSkillPatch)
	}

	if s.deps.GetSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_read_file",
			Description: "Read a sub-file from a subdirectory-form skill. Only files under references/, templates/, or scripts/ are accessible.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"skill":     {"type": "string", "description": "Name of the skill"},
					"file_path": {"type": "string", "description": "Relative path within the skill directory (e.g. references/oauth.md)"}
				},
				"required": ["skill", "file_path"]
			}`),
		}, s.handleSkillReadFile)
	}

	if s.deps.GetSkill != nil && s.deps.UpdateSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_write_file",
			Description: "Write a sub-file in a subdirectory-form skill. Creates parent directories if needed. Only references/, templates/, or scripts/ are writable. Flat-file skills are auto-converted to subdirectory form.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"skill":     {"type": "string", "description": "Name of the skill"},
					"file_path": {"type": "string", "description": "Relative path within the skill directory (e.g. templates/greeting.txt)"},
					"content":   {"type": "string", "description": "File content to write"}
				},
				"required": ["skill", "file_path", "content"]
			}`),
		}, s.handleSkillWriteFile)
	}

	if s.deps.AgentSkillsDir != "" && s.deps.RemoveSkill != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "skill_delete",
			Description: "Delete an existing skill by name. Removes it from memory and deletes the skill file. In supervised mode the tool call requires operator approval.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name": {"type": "string", "description": "Name of the skill to delete"}
				},
				"required": ["name"]
			}`),
		}, s.handleSkillDelete)
	}
}

// registerScheduleTools registers the schedule_* tools. All of them need a
// scheduler; the two that create or rewrite a job additionally need the
// message handler the job fires into.
func (s *Server) registerScheduleTools() {
	if s.deps.Sched == nil {
		return
	}

	if s.deps.HandleMessage != nil {
		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "schedule_add",
			Description: "Register a new recurring schedule for this agent. In supervised mode the tool call requires operator approval.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name":         {"type": "string",  "description": "Unique schedule identifier"},
					"schedule":     {"type": "string",  "description": "Timing expression: @daily, @every 5m, or 5-field cron"},
					"skill":        {"type": "string",  "description": "Skill name to invoke when the schedule fires"},
					"channel":      {"type": "string",  "description": "Delivery channel in adapter:externalID format (e.g. telegram:387956986, discord:1234567890). Use the channel from your Session Context. Required unless headless."},
					"session_mode": {"type": "string",  "description": "shared or isolated (default: isolated)"},
					"session_tier": {"type": "string",  "description": "Permission tier override for this schedule"},
					"tags":         {"type": "array", "items": {"type": "string"}, "description": "Freeform labels"},
					"enabled":      {"type": "boolean", "description": "Whether to start immediately (default: true)"},
					"headless":     {"type": "boolean", "description": "Run with no chat: the turn is stored and nothing is sent. Leave channel empty. Use it for work that reports elsewhere, such as checking your tasks."}
				},
				"required": ["name", "schedule"]
			}`),
		}, s.handleScheduleAdd)

		s.mcpServer.AddTool(&mcp.Tool{
			Name:        "schedule_update",
			Description: "Update an existing schedule's properties. Only provided fields are changed; omitted fields keep their current values.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"name":         {"type": "string",  "description": "Name of the schedule to update"},
					"schedule":     {"type": "string",  "description": "New timing expression"},
					"skill":        {"type": "string",  "description": "New skill name"},
					"channel":      {"type": "string",  "description": "New delivery channel in adapter:externalID format (e.g. telegram:387956986). Use the channel from your Session Context."},
					"session_mode": {"type": "string",  "description": "shared or isolated"},
					"session_tier": {"type": "string",  "description": "Permission tier override"},
					"tags":         {"type": "array", "items": {"type": "string"}, "description": "New tag list (replaces existing)"},
					"enabled":      {"type": "boolean", "description": "Enable or disable the schedule"},
					"headless":     {"type": "boolean", "description": "Run with no chat (channel must then be empty)"}
				},
				"required": ["name"]
			}`),
		}, s.handleScheduleUpdate)
	}

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "schedule_list",
		Description: "Return the schedules owned by you (this agent).",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}}`),
	}, s.handleScheduleList)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "schedule_delete",
		Description: "Delete an existing schedule by name. Removes it from the scheduler and from the config file. In supervised mode the tool call requires operator approval.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Name of the schedule to delete"}
			},
			"required": ["name"]
		}`),
	}, s.handleScheduleDelete)
}

// registerLifecycleTools registers the MCP tool and plugin management tools.
// Every handler here dereferences LifecycleMgr, so the caller gates on it.
func (s *Server) registerLifecycleTools() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "tool_list",
		Description: "List all MCP tools currently available to you, grouped by server.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}}`),
	}, s.handleToolList)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "tool_add",
		Description: "Add a new MCP tool server. Supports stdio (local subprocess) and sse (remote HTTP) transports. Every call waits for a one-off operator approval in every tier. A stdio command must be in the operator's [mcp] allowed_commands when that is set, and npx/uvx packages must be pinned to an exact version (name@1.2.3, name==1.2.3).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name":                 {"type": "string",  "description": "Unique name for the tool (used as [tools.<name>] in config)"},
				"transport":            {"type": "string",  "enum": ["stdio", "sse"], "description": "Transport type: stdio (default) for local subprocess, sse for remote HTTP"},
				"command":              {"type": "string",  "description": "Path to the MCP server binary (required for stdio)"},
				"url":                  {"type": "string",  "description": "Remote MCP server URL (required for sse)"},
				"args":                 {"type": "array", "items": {"type": "string"}, "description": "Command-line arguments (stdio only)"},
				"env":                  {"type": "object", "additionalProperties": {"type": "string"}, "description": "Environment variables"},
				"headers":              {"type": "object", "additionalProperties": {"type": "string"}, "description": "HTTP headers for sse transport (supports ${VAR} placeholders)"},
				"request_timeout_secs": {"type": "integer", "description": "Per-server request timeout override in seconds"}
			},
			"required": ["name"]
		}`),
	}, s.handleToolAdd)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "tool_remove",
		Description: "Remove an MCP tool server. The server process will be stopped immediately.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Name of the tool to remove"}
			},
			"required": ["name"]
		}`),
	}, s.handleToolRemove)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "tool_restart",
		Description: "Restart a crashed or disabled MCP tool server. Resets health state and re-connects.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Name of the tool server to restart"}
			},
			"required": ["name"]
		}`),
	}, s.handleToolRestart)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "plugin_list",
		Description: "List all plugins and their status.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}}`),
	}, s.handlePluginList)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "plugin_add",
		Description: "Add a new Docker plugin, run in a container. Every call waits for a one-off operator approval in every tier. Subprocess plugins, host or container networking and volumes are operator-only (TOML).",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name":         {"type": "string"},
				"type":         {"type": "string", "enum": ["docker"]},
				"command":      {"type": "string", "description": "Entrypoint override"},
				"image":        {"type": "string", "description": "Docker image (required for docker type)"},
				"args":         {"type": "array", "items": {"type": "string"}},
				"env":          {"type": "object", "additionalProperties": {"type": "string"}},
				"capabilities": {"type": "array", "items": {"type": "string"}, "description": "e.g. ['tools']"},
				"memory_limit": {"type": "string", "description": "Docker memory limit (e.g. '256m')"},
				"cpu_limit":    {"type": "string", "description": "Docker CPU limit (e.g. '0.5')"},
				"network":      {"type": "string", "description": "Docker network mode (default: 'none'; 'host' and 'container:...' are refused)"}
			},
			"required": ["name", "type"]
		}`),
	}, s.handlePluginAdd)

	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "plugin_remove",
		Description: "Remove a plugin. The process or container will be stopped.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"name": {"type": "string", "description": "Name of the plugin to remove"}
			},
			"required": ["name"]
		}`),
	}, s.handlePluginRemove)
}

// registerFallbackTools registers the LLM router fallback configuration tool.
func (s *Server) registerFallbackTools() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "set_fallback",
		Description: "Replace the LLM router's fallback rules. Pass an empty array to clear all rules.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"rules": {
					"type": "array",
					"items": {
						"type": "object",
						"properties": {
							"trigger":     {"type": "string",  "enum": ["error", "rate_limit", "cost_limit", "low_funds"], "description": "low_funds is deprecated and auto-migrates to cost_limit/soft"},
							"action":      {"type": "string",  "enum": ["switch_provider", "switch_model", "wait_and_retry"]},
							"provider":    {"type": "string",  "description": "Target provider (for switch_provider, or scoping switch_model)"},
							"model":       {"type": "string",  "description": "Target model (for switch_model)"},
							"scope":       {"type": "string",  "enum": ["soft", "hard"], "description": "Cost limit scope (for cost_limit)"},
							"max_retries": {"type": "integer", "description": "Retry count (for wait_and_retry)"},
							"backoff":     {"type": "string",  "enum": ["exponential", "constant"]}
						},
						"required": ["trigger", "action"]
					},
					"description": "Ordered list of fallback rules"
				}
			},
			"required": ["rules"]
		}`),
	}, s.handleSetFallback)
}

// --------------------------------------------------------------------------
// Handlers
// --------------------------------------------------------------------------

func (s *Server) handleSkillCreate(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.AgentSkillsDir == "" {
		return toolError("skill_create is not available: no agent skills directory configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("skill_create is not available in restricted mode"), nil
	}

	var input struct {
		Name            string   `json:"name"`
		Description     string   `json:"description"`
		Version         string   `json:"version"`
		Triggers        []string `json:"triggers"`
		Body            string   `json:"body"`
		MaxToolRounds   int      `json:"max_tool_rounds"`
		MaxOutputTokens int      `json:"max_output_tokens"`
		RequiresTools   []string `json:"requires_tools"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}
	if strings.TrimSpace(input.Body) == "" {
		return toolError("body is required"), nil
	}
	exists, err := s.skillExists(input.Name)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if exists {
		return toolError(fmt.Sprintf("skill %q already exists; use skill_update to change it", input.Name)), nil
	}

	version := input.Version
	if version == "" {
		version = "1.0.0"
	}

	payload := BuildSkillPayload(input.Name, input.Description, version, input.Triggers, input.Body, input.MaxToolRounds, input.MaxOutputTokens, input.RequiresTools)

	deps := s.deps
	applyFn := approval.ActionFunc(func(ctx context.Context, p string) error {
		if err := deps.skillWriter().Create(ctx, p); err != nil {
			return err
		}
		if deps.SetSkillOrigin != nil {
			deps.SetSkillOrigin(deps.AgentName, input.Name, "agent")
		}
		return nil
	})

	return s.applyLintedSkill(ctx, nil, approval.ActionKindCreateSkill,
		"Create new skill: "+input.Name, payload, applyFn)
}

// skillExists reports whether name is a loaded skill or already has a file on
// disk. The disk check matters because GetSkill does not gate skill_create and
// may be nil, and a file can exist that failed to load.
func (s *Server) skillExists(name string) (bool, error) {
	if s.deps.GetSkill != nil {
		if _, ok := s.deps.GetSkill(name); ok {
			return true, nil
		}
	}
	return SkillFileExists(s.deps.AgentSkillsDir, name)
}

func (s *Server) handleSkillList(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	type skillSummary struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Version     string   `json:"version"`
		Triggers    []string `json:"triggers"`
		SubFiles    []string `json:"sub_files,omitempty"`
		ScheduledBy []string `json:"scheduled_by,omitempty"`
	}

	skills, err := s.readSkills(req)
	if err != nil {
		return toolError(err.Error()), nil
	}
	summaries := make([]skillSummary, len(skills))
	for i, sk := range skills {
		summaries[i] = skillSummary{
			Name:        sk.Name,
			Description: sk.Description,
			Version:     sk.Version,
			Triggers:    sk.Triggers,
			SubFiles:    sk.SubFileNames,
			ScheduledBy: SchedulesForSkill(s.scheduleLookup(), s.deps.AgentName, sk.Name),
		}
	}

	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		return toolError("marshaling skills: " + err.Error()), nil
	}
	return toolText(string(data)), nil
}

func (s *Server) handleSkillGet(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	sk, ok, err := s.readSkill(req, input.Name)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found", input.Name)), nil
	}

	if s.deps.BumpSkillView != nil {
		s.deps.BumpSkillView(s.deps.AgentName, input.Name)
	}

	type skillDetail struct {
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Version     string   `json:"version"`
		Triggers    []string `json:"triggers"`
		Body        string   `json:"body"`
		SubFiles    []string `json:"sub_files,omitempty"`
		// Both are omitted when unset, so they show up only on skills that
		// declare them — where a read-modify-write must carry them back.
		MaxToolRounds   int      `json:"max_tool_rounds,omitempty"`
		MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
		RequiresTools   []string `json:"requires_tools,omitempty"`
		ScheduledBy     []string `json:"scheduled_by,omitempty"`
	}

	data, err := json.MarshalIndent(skillDetail{
		Name:            sk.Name,
		Description:     sk.Description,
		Version:         sk.Version,
		Triggers:        sk.Triggers,
		Body:            sk.Body,
		SubFiles:        sk.SubFileNames,
		MaxToolRounds:   sk.MaxToolRounds,
		MaxOutputTokens: sk.MaxOutputTokens,
		RequiresTools:   sk.Requires.Tools,
		ScheduledBy:     SchedulesForSkill(s.scheduleLookup(), s.deps.AgentName, sk.Name),
	}, "", "  ")
	if err != nil {
		return toolError("marshaling skill: " + err.Error()), nil
	}
	return toolText(string(data)), nil
}

// handleSkillLoad returns a skill's body as plain text for the model to follow.
// Unlike skill_get it leaves out the metadata only an edit needs.
func (s *Server) handleSkillLoad(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}
	sk, ok, err := s.readSkill(req, input.Name)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found; skill_list names every loaded skill", input.Name)), nil
	}
	// Same rule as the prompt: a skill whose tools are gone is left out.
	if s.deps.MissingSkillTools != nil {
		if missing := s.deps.MissingSkillTools(sk); len(missing) > 0 {
			return toolError(fmt.Sprintf("skill %q is unavailable: it needs %s, which this agent does not have right now", sk.Name, strings.Join(missing, ", "))), nil
		}
	}
	if s.deps.BumpSkillView != nil {
		s.deps.BumpSkillView(s.deps.AgentName, sk.Name)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Skill: %s\n\n%s", sk.Name, strings.TrimSpace(sk.Body))
	if len(sk.SubFileNames) > 0 {
		fmt.Fprintf(&b, "\n\nSub-files (read with skill_read_file): %s", strings.Join(sk.SubFileNames, ", "))
	}
	return toolText(b.String()), nil
}

// MergeSkillFields merges optional update fields with existing skill values and
// renders the payload with the given name in the skill's own dialect, keeping
// frontmatter keys Denkeeper does not read (skill.Render). A nil pointer (or a
// nil slice) keeps the existing value — notably, an omitted maxToolRounds,
// maxOutputTokens or requiresTools keeps the caps and the declared tool set the
// skill already carries rather than silently clearing them. A non-nil but empty
// slice clears, matching triggers.
func MergeSkillFields(name string, existing skill.Skill, desc, ver *string, triggers []string, body *string, maxToolRounds, maxOutputTokens *int, requiresTools []string) (string, error) {
	// Writes find a skill's file by name (skillFileRel), so a folder named
	// otherwise would get a second, flat copy instead of the edit.
	if existing.Dir != "" && filepath.Base(existing.Dir) != existing.Name {
		folder := filepath.Base(existing.Dir)
		return "", fmt.Errorf("skill %q keeps its files in the %s folder, which is not named after it, so this edit "+
			"cannot reach them. Edit %s in the skills directory (%w)", existing.Name, folder, path.Join(folder, "SKILL.md"), ErrSkillNotEditable)
	}
	description := existing.Description
	if desc != nil {
		description = *desc
	}
	version := existing.Version
	if ver != nil {
		version = *ver
	}
	trig := existing.Triggers
	if triggers != nil {
		trig = triggers
	}
	trig = dropScheduleTriggers(trig, existing.Triggers)
	b := existing.Body
	if body != nil {
		b = *body
	}
	rounds := existing.MaxToolRounds
	if maxToolRounds != nil {
		rounds = *maxToolRounds
	}
	outTokens := existing.MaxOutputTokens
	if maxOutputTokens != nil {
		outTokens = *maxOutputTokens
	}
	reqTools := existing.Requires.Tools
	if requiresTools != nil {
		reqTools = requiresTools
	}
	payload, err := skill.Render(existing, skill.Fields{
		Name: name, Description: description, Version: version, Triggers: trig,
		MaxToolRounds: rounds, MaxOutputTokens: outTokens, RequiresTools: reqTools,
	}, b)
	return payload, explainRenderError(err, existing)
}

// explainRenderError says what a reader can do when the unknown-key guard in
// skill.Render refuses a rewrite, naming the file when the skill knows it (only
// a directory-form skill records its path). Other errors pass through unchanged.
func explainRenderError(err error, existing skill.Skill) error {
	if !errors.Is(err, skill.ErrUnknownKeysChanged) {
		return err
	}
	where := "the skill's file in the agent's skills directory"
	if existing.Dir != "" {
		// Relative to the skills directory: Dir is a server path, and callers
		// over REST or MCP must not learn the host layout from it.
		where = path.Join(filepath.Base(existing.Dir), "SKILL.md") + " in the skills directory"
	}
	return fmt.Errorf("the edit was not saved: denkeeper could not rewrite this skill's frontmatter "+
		"without changing keys it does not read. Edit %s by hand (%w)", where, err)
}

func (s *Server) handleSkillUpdate(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.AgentSkillsDir == "" {
		return toolError("skill_update is not available: no agent skills directory configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("skill_update is not available in restricted mode"), nil
	}

	var input struct {
		Name            string   `json:"name"`
		NewName         *string  `json:"new_name"`
		Description     *string  `json:"description"`
		Version         *string  `json:"version"`
		Triggers        []string `json:"triggers"`
		Body            *string  `json:"body"`
		MaxToolRounds   *int     `json:"max_tool_rounds"`
		MaxOutputTokens *int     `json:"max_output_tokens"`
		RequiresTools   []string `json:"requires_tools"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	existing, ok := s.deps.GetSkill(input.Name)
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found", input.Name)), nil
	}

	effectiveName, isRename := resolveSkillRename(input.Name, input.NewName)
	if isRename {
		if _, exists := s.deps.GetSkill(effectiveName); exists {
			return toolError(fmt.Sprintf("skill %q already exists", effectiveName)), nil
		}
	}

	payload, err := MergeSkillFields(effectiveName, existing, input.Description, input.Version, input.Triggers, input.Body, input.MaxToolRounds, input.MaxOutputTokens, input.RequiresTools)
	if err != nil {
		return toolError("building skill: " + err.Error()), nil
	}
	applyFn, summary := s.buildSkillUpdateAction(input.Name, effectiveName, isRename, payload)

	return s.applyLintedSkill(ctx, &existing, approval.ActionKindUpdateSkill,
		summary, payload, applyFn)
}

func resolveSkillRename(name string, newName *string) (effectiveName string, isRename bool) {
	if newName != nil && strings.TrimSpace(*newName) != "" && *newName != name {
		return strings.TrimSpace(*newName), true
	}
	return name, false
}

func (s *Server) buildSkillUpdateAction(oldName, effectiveName string, isRename bool, _ string) (approval.ActionFunc, string) {
	deps := s.deps
	if isRename {
		fn := approval.ActionFunc(func(ctx context.Context, p string) error {
			if err := deps.skillWriter().Rename(ctx, oldName, p); err != nil {
				return err
			}
			if deps.BumpSkillPatch != nil {
				deps.BumpSkillPatch(deps.AgentName, effectiveName)
			}
			if deps.NudgeReset != nil {
				deps.NudgeReset("skill")
			}
			return nil
		})
		return fn, fmt.Sprintf("Rename skill: %s → %s", oldName, effectiveName)
	}
	fn := approval.ActionFunc(func(ctx context.Context, p string) error {
		if err := deps.skillWriter().Update(ctx, oldName, p); err != nil {
			return err
		}
		if deps.BumpSkillPatch != nil {
			deps.BumpSkillPatch(deps.AgentName, oldName)
		}
		if deps.NudgeReset != nil {
			deps.NudgeReset("skill")
		}
		return nil
	})
	return fn, "Update skill: " + oldName
}

// replaceOnce replaces old in body, refusing unless it matches exactly once.
func replaceOnce(body, old, replacement string) (string, error) {
	switch count := strings.Count(body, old); {
	case count == 0:
		return "", errors.New("old_string not found in skill body")
	case count > 1:
		return "", fmt.Errorf("old_string matches %d times; must match exactly once", count)
	}
	return strings.Replace(body, old, replacement, 1), nil
}

func (s *Server) handleSkillPatch(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.AgentSkillsDir == "" {
		return toolError("skill_patch is not available: no agent skills directory configured"), nil
	}
	tier := s.tier()
	if tier == "restricted" {
		return toolError("skill_patch is not available in restricted mode"), nil
	}

	var input struct {
		Name      string `json:"name"`
		OldString string `json:"old_string"`
		NewString string `json:"new_string"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}
	if input.OldString == "" {
		return toolError("old_string is required"), nil
	}

	sk, ok := s.deps.GetSkill(input.Name)
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found", input.Name)), nil
	}

	if s.deps.IsSkillPinned != nil {
		pinned, err := s.deps.IsSkillPinned(input.Name)
		if err == nil && pinned {
			return toolError(fmt.Sprintf("skill %q is pinned and cannot be patched", input.Name)), nil
		}
	}

	newBody, err := replaceOnce(sk.Body, input.OldString, input.NewString)
	if err != nil {
		return toolError(err.Error()), nil
	}
	// Body only, so the frontmatter block is reused byte for byte.
	payload, err := MergeSkillFields(input.Name, sk, nil, nil, nil, &newBody, nil, nil, nil)
	if err != nil {
		return toolError("building skill: " + err.Error()), nil
	}

	deps := s.deps
	skillName := input.Name
	applyFn := approval.ActionFunc(func(ctx context.Context, p string) error {
		if err := deps.skillWriter().Update(ctx, skillName, p); err != nil {
			return err
		}
		if deps.BumpSkillPatch != nil {
			deps.BumpSkillPatch(deps.AgentName, skillName)
		}
		if deps.NudgeReset != nil {
			deps.NudgeReset("skill")
		}
		return nil
	})

	return s.applyLintedSkill(ctx, &sk, approval.ActionKindUpdateSkill,
		"Patch skill: "+input.Name, payload, applyFn)
}

func (s *Server) handleSkillReadFile(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input struct {
		Skill    string `json:"skill"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Skill) == "" {
		return toolError("skill is required"), nil
	}
	if strings.TrimSpace(input.FilePath) == "" {
		return toolError("file_path is required"), nil
	}

	sk, ok, err := s.readSkill(req, input.Skill)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found", input.Skill)), nil
	}
	if sk.Dir == "" {
		return toolError(fmt.Sprintf("skill %q is a flat-file skill; sub-files are only available for subdirectory-form skills", input.Skill)), nil
	}

	resolved, err := skill.ValidateSubpath(sk.Dir, input.FilePath)
	if err != nil {
		return toolError(err.Error()), nil
	}

	data, err := os.ReadFile(resolved) // #nosec G304 -- path validated by ValidateSubpath
	if err != nil {
		if os.IsNotExist(err) {
			return toolError(fmt.Sprintf("file %q not found in skill %q", input.FilePath, input.Skill)), nil
		}
		return toolError(fmt.Sprintf("reading file: %v", err)), nil
	}

	if s.deps.BumpSkillView != nil {
		s.deps.BumpSkillView(s.deps.AgentName, input.Skill)
	}

	return toolText(string(data)), nil
}

func (s *Server) handleSkillWriteFile(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.AgentSkillsDir == "" {
		return toolError("skill_write_file is not available: no agent skills directory configured"), nil
	}
	if s.tier() == "restricted" {
		return toolError("skill_write_file is not available in restricted mode"), nil
	}

	var input struct {
		Skill    string `json:"skill"`
		FilePath string `json:"file_path"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Skill) == "" {
		return toolError("skill is required"), nil
	}
	if strings.TrimSpace(input.FilePath) == "" {
		return toolError("file_path is required"), nil
	}

	sk, ok := s.deps.GetSkill(input.Skill)
	if !ok {
		return toolError(fmt.Sprintf("skill %q not found", input.Skill)), nil
	}

	if s.deps.IsSkillPinned != nil {
		pinned, err := s.deps.IsSkillPinned(input.Skill)
		if err == nil && pinned {
			return toolError(fmt.Sprintf("skill %q is pinned and cannot be modified", input.Skill)), nil
		}
	}

	return s.writeSkillFile(ctx, &sk, input.FilePath, input.Content)
}

func (s *Server) writeSkillFile(ctx context.Context, sk *skill.Skill, filePath, content string) (*mcp.CallToolResult, error) {
	if sk.Dir == "" {
		if err := s.convertFlatToSubdir(sk); err != nil {
			return toolError(fmt.Sprintf("auto-converting to subdirectory form: %v", err)), nil
		}
	}

	resolved, err := skill.ValidateSubpath(sk.Dir, filePath)
	if err != nil {
		return toolError(err.Error()), nil
	}

	parentDir := filepath.Dir(resolved)
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return toolError(fmt.Sprintf("creating directory: %v", err)), nil
	}

	tmpPath := resolved + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(content), 0o644); err != nil { // #nosec G306
		return toolError(fmt.Sprintf("writing file: %v", err)), nil
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		_ = os.Remove(tmpPath)
		return toolError(fmt.Sprintf("renaming temp file: %v", err)), nil
	}

	sk.SubFileNames = skill.ScanSubFiles(sk.Dir)
	s.deps.UpdateSkill(sk.Name, *sk)

	if s.deps.BumpSkillPatch != nil {
		s.deps.BumpSkillPatch(s.deps.AgentName, sk.Name)
	}

	resp, _ := json.Marshal(map[string]any{
		"ok":        true,
		"file_path": filePath,
		"sub_files": sk.SubFileNames,
	})
	return toolText(string(resp)), nil
}

func (s *Server) convertFlatToSubdir(sk *skill.Skill) error {
	newDir := filepath.Join(s.deps.AgentSkillsDir, sk.Name)
	if err := os.MkdirAll(newDir, 0o750); err != nil {
		return fmt.Errorf("creating skill directory: %w", err)
	}

	oldPath := filepath.Join(s.deps.AgentSkillsDir, sk.Name+".md")
	newPath := filepath.Join(newDir, "SKILL.md")

	if _, err := os.Stat(oldPath); err == nil {
		if err := os.Rename(oldPath, newPath); err != nil {
			return fmt.Errorf("moving skill file: %w", err)
		}
	}

	sk.Dir = newDir
	sk.Source = newPath
	return nil
}

type scheduleAddInput struct {
	Name        string   `json:"name"`
	Schedule    string   `json:"schedule"`
	Skill       string   `json:"skill"`
	Channel     string   `json:"channel"`
	SessionMode string   `json:"session_mode"`
	SessionTier string   `json:"session_tier"`
	Tags        []string `json:"tags"`
	Enabled     *bool    `json:"enabled"`
	Headless    bool     `json:"headless"`
}

func parseScheduleAddInput(args json.RawMessage) (scheduleAddInput, string) {
	var input scheduleAddInput
	if err := json.Unmarshal(args, &input); err != nil {
		return input, "invalid arguments: " + err.Error()
	}
	if strings.TrimSpace(input.Name) == "" {
		return input, "name is required"
	}
	if strings.TrimSpace(input.Schedule) == "" {
		return input, "schedule is required"
	}
	if err := scheduler.ValidateExpr(input.Schedule); err != nil {
		return input, "invalid schedule expression: " + err.Error()
	}
	return input, ValidateScheduleDelivery(input.Channel, input.Headless)
}

func (s *Server) handleScheduleAdd(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.Sched == nil {
		return toolError("schedule_add is not available: no scheduler configured"), nil
	}
	if s.deps.HandleMessage == nil {
		return toolError("schedule_add is not available: no message handler configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("schedule_add is not available in restricted mode"), nil
	}

	input, errMsg := parseScheduleAddInput(req.Params.Arguments)
	if errMsg != "" {
		return toolError(errMsg), nil
	}
	if errMsg := ValidateScheduleTier(input.SessionTier, tier); errMsg != "" {
		return toolError(errMsg), nil
	}

	if input.Skill != "" && s.deps.GetSkill != nil {
		if _, ok := s.deps.GetSkill(input.Skill); !ok {
			return toolError(fmt.Sprintf("skill %q not found on agent %q", input.Skill, s.deps.AgentName)), nil
		}
	}

	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	sessionMode := input.SessionMode
	if sessionMode == "" {
		sessionMode = "isolated"
	}

	payload, err := BuildSchedulePayload(input.Name, input.Schedule, input.Skill,
		input.Channel, sessionMode, input.SessionTier, input.Tags, enabled, input.Headless)
	if err != nil {
		return toolError("building schedule payload: " + err.Error()), nil
	}

	cfg := scheduler.Config{
		Name:        input.Name,
		Type:        string(scheduler.ScheduleTypeAgent),
		Schedule:    input.Schedule,
		Skill:       input.Skill,
		Agent:       s.deps.AgentName,
		SessionTier: input.SessionTier,
		SessionMode: sessionMode,
		Channel:     input.Channel,
		Headless:    input.Headless,
		Tags:        input.Tags,
		Enabled:     enabled,
	}

	schedRef := s.deps.Sched
	handleMsg := s.deps.HandleMessage
	logger := s.deps.Logger
	chResolver := s.deps.ChannelResolver

	configPath := s.deps.ConfigPath
	agentName := s.deps.AgentName

	applyFn := approval.ActionFunc(func(_ context.Context, _ string) error {
		if err := schedRef.RegisterAndStart(cfg, BuildScheduleJob(cfg, handleMsg, logger, chResolver, BuildScheduleJobOpts{Auditor: s.deps.Auditor, Location: s.locationFor(agentName)})); err != nil {
			return err
		}
		if configPath != "" {
			return config.AddScheduleToConfig(configPath, cfg.Name, cfg.Schedule,
				cfg.Skill, cfg.Channel, cfg.SessionMode, cfg.SessionTier,
				agentName, cfg.Tags, cfg.Enabled, cfg.Headless)
		}
		return nil
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindModifySchedule,
		"Add schedule: "+input.Name+" ("+input.Schedule+")", payload, applyFn, false)
}

func (s *Server) handleScheduleList(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.Sched == nil {
		return toolText("[]"), nil
	}

	type entrySummary struct {
		Name        string `json:"name"`
		Type        string `json:"type"`
		Schedule    string `json:"schedule"`
		Skill       string `json:"skill,omitempty"`
		Agent       string `json:"agent,omitempty"`
		Channel     string `json:"channel,omitempty"`
		SessionMode string `json:"session_mode,omitempty"`
		Headless    bool   `json:"headless,omitempty"`
		Enabled     bool   `json:"enabled"`
	}

	entries := s.deps.Sched.EntriesByAgent(s.deps.AgentName)
	summaries := make([]entrySummary, len(entries))
	for i, e := range entries {
		summaries[i] = entrySummary{
			Name:        e.Name,
			Type:        string(e.Type),
			Schedule:    e.Expr,
			Skill:       e.Skill,
			Agent:       e.Agent,
			Channel:     e.Channel,
			SessionMode: e.SessionMode,
			Headless:    e.Headless,
			Enabled:     e.Enabled,
		}
	}

	data, err := json.MarshalIndent(summaries, "", "  ")
	if err != nil {
		return toolError("marshaling schedules: " + err.Error()), nil
	}
	return toolText(string(data)), nil
}

// ScheduleUpdateInput holds the parsed arguments for schedule_update.
// ScheduleUpdateInput holds the parsed arguments for schedule_update.
// Exported so the REST API can reuse it.
type ScheduleUpdateInput struct {
	Name        string   `json:"name"`
	Schedule    *string  `json:"schedule"`
	Skill       *string  `json:"skill"`
	Channel     *string  `json:"channel"`
	SessionMode *string  `json:"session_mode"`
	SessionTier *string  `json:"session_tier"`
	Agent       *string  `json:"agent"`
	Tags        []string `json:"tags"`
	Enabled     *bool    `json:"enabled"`
	// Headless runs with no chat; channel must then be empty. Absent = keep.
	Headless *bool `json:"headless"`
}

// MergeScheduleUpdate applies partial updates from input onto an existing entry
// and returns the merged scheduler.Config plus the channel parts. Returns an
// error string if validation fails.
func MergeScheduleUpdate(existing scheduler.Entry, input ScheduleUpdateInput) (scheduler.Config, string) {
	expr := existing.Expr
	if input.Schedule != nil {
		expr = *input.Schedule
	}
	if err := scheduler.ValidateExpr(expr); err != nil {
		return scheduler.Config{}, "invalid schedule expression: " + err.Error()
	}
	skill := existing.Skill
	if input.Skill != nil {
		skill = *input.Skill
	}
	channel := existing.Channel
	if input.Channel != nil {
		channel = *input.Channel
	}
	headless := existing.Headless
	if input.Headless != nil {
		headless = *input.Headless
	}
	if errMsg := ValidateScheduleDelivery(channel, headless); errMsg != "" {
		return scheduler.Config{}, errMsg
	}
	sessionMode := existing.SessionMode
	if input.SessionMode != nil {
		sessionMode = *input.SessionMode
	}
	sessionTier := existing.SessionTier
	if input.SessionTier != nil {
		sessionTier = *input.SessionTier
	}
	enabled := existing.Enabled
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	tags := existing.Tags
	if input.Tags != nil {
		tags = input.Tags
	}

	// An explicitly empty agent means "keep the current owner", not "clear the
	// owner stamp" — a schedule must always carry a concrete owning agent so it
	// stays visible in that agent's owner-scoped listing.
	agentName := existing.Agent
	if input.Agent != nil && *input.Agent != "" {
		agentName = *input.Agent
	}

	return scheduler.Config{
		Name:        input.Name,
		Type:        string(scheduler.ScheduleTypeAgent),
		Schedule:    expr,
		Skill:       skill,
		Agent:       agentName,
		SessionTier: sessionTier,
		SessionMode: sessionMode,
		Channel:     channel,
		Headless:    headless,
		Tags:        tags,
		Enabled:     enabled,
	}, ""
}

// ValidateScheduleTier rejects a schedule tier above ceiling: a schedule must
// not run with more permission than the agent it runs on or the agent writing
// it. Only an operator (TOML or an admin API key) may set a higher tier.
// Returns an error message, or "" when valid.
func ValidateScheduleTier(tier, ceiling string) string {
	if tier != "" && !security.ValidTier(tier) {
		return fmt.Sprintf("invalid session_tier %q: must be autonomous, supervised, or restricted", tier)
	}
	if tier != "" && security.TierExceeds(tier, ceiling) {
		return fmt.Sprintf("session_tier %q is above the agent's tier %q; only an operator can raise a schedule's tier", tier, ceiling)
	}
	return ""
}

// ValidateScheduleDelivery checks where a schedule's reply goes: a channel in
// adapter:externalID or @name form, or, for a headless schedule, nowhere.
// Returns an error message, or "" when valid.
func ValidateScheduleDelivery(channel string, headless bool) string {
	if headless {
		if channel != "" {
			return "a headless schedule answers in no chat, so leave channel empty"
		}
		return ""
	}
	if channel == "" {
		return "channel is required unless the schedule is headless"
	}
	if config.IsChannelRef(channel) {
		if _, ok := config.ParseChannelRef(channel); !ok {
			return fmt.Sprintf("channel %q is an invalid channel reference (use \"@channelname\")", channel)
		}
	} else if _, _, ok := config.ParseChannel(channel); !ok {
		return fmt.Sprintf("channel %q is not in adapter:externalID or @channelname format", channel)
	}
	return ""
}

// ownsSchedule reports whether the named schedule exists and is owned by this
// agent. Returns the entry when owned. When the schedule does not exist or
// belongs to another agent, ok is false so callers can return an identical
// "not found" response without leaking the existence of other agents'
// schedules.
func (s *Server) ownsSchedule(name string) (scheduler.Entry, bool) {
	e, ok := s.deps.Sched.GetEntry(name)
	if !ok || e.Agent != s.deps.AgentName {
		return scheduler.Entry{}, false
	}
	return e, true
}

// validateScheduleUpdateTier caps an updated schedule at this agent's tier,
// so editing an operator-raised schedule is refused too. A schedule moved to
// another agent must name its tier (an empty one runs at the target's) and is
// also capped at the target's tier.
func (s *Server) validateScheduleUpdateTier(cfg scheduler.Config) string {
	if errMsg := ValidateScheduleTier(cfg.SessionTier, s.tier()); errMsg != "" {
		return errMsg
	}
	if cfg.Agent == s.deps.AgentName {
		return ""
	}
	if cfg.SessionTier == "" {
		return "set session_tier when moving a schedule to another agent"
	}
	if s.deps.AgentTier == nil {
		return "cross-agent schedule reassignment is not supported"
	}
	return ValidateScheduleTier(cfg.SessionTier, s.deps.AgentTier(cfg.Agent))
}

// resolveScheduleHandler returns the message handler for the given agent name.
// If the agent matches this server's own agent, the local handler is returned.
// An empty agentName is treated as "self" (no reassignment).
// Otherwise it resolves via ResolveAgentHandler. Returns a non-empty error
// string on failure.
func (s *Server) resolveScheduleHandler(agentName string) (func(context.Context, adapter.IncomingMessage) error, string) {
	if agentName == s.deps.AgentName || agentName == "" {
		return s.deps.HandleMessage, ""
	}
	if s.deps.ResolveAgentHandler == nil {
		return nil, "cross-agent schedule reassignment is not supported"
	}
	h := s.deps.ResolveAgentHandler(agentName)
	if h == nil {
		return nil, fmt.Sprintf("agent %q not found", agentName)
	}
	return h, ""
}

func (s *Server) requireScheduleWrite() *mcp.CallToolResult {
	if s.deps.Sched == nil {
		return toolError("schedule_update is not available: no scheduler configured")
	}
	if s.deps.HandleMessage == nil {
		return toolError("schedule_update is not available: no message handler configured")
	}
	if s.tier() == "restricted" {
		return toolError("schedule_update is not available in restricted mode")
	}
	return nil
}

func (s *Server) handleScheduleUpdate(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if r := s.requireScheduleWrite(); r != nil {
		return r, nil
	}

	var input ScheduleUpdateInput
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	existing, ok := s.ownsSchedule(input.Name)
	if !ok {
		return toolError(fmt.Sprintf("schedule %q not found", input.Name)), nil
	}

	cfg, errMsg := MergeScheduleUpdate(existing, input)
	if errMsg != "" {
		return toolError(errMsg), nil
	}

	if cfg.Skill != "" && s.deps.GetSkill != nil {
		if _, ok := s.deps.GetSkill(cfg.Skill); !ok {
			return toolError(fmt.Sprintf("skill %q not found on agent %q", cfg.Skill, s.deps.AgentName)), nil
		}
	}

	handleMsg, resolveErr := s.resolveScheduleHandler(cfg.Agent)
	if resolveErr != "" {
		return toolError(resolveErr), nil
	}
	if errMsg := s.validateScheduleUpdateTier(cfg); errMsg != "" {
		return toolError(errMsg), nil
	}

	payload, err := BuildSchedulePayload(cfg.Name, cfg.Schedule, cfg.Skill,
		cfg.Channel, cfg.SessionMode, cfg.SessionTier, cfg.Tags, cfg.Enabled, cfg.Headless)
	if err != nil {
		return toolError("building schedule payload: " + err.Error()), nil
	}

	schedRef := s.deps.Sched
	logger := s.deps.Logger
	chResolver := s.deps.ChannelResolver
	configPath := s.deps.ConfigPath
	agentName := cfg.Agent

	applyFn := approval.ActionFunc(func(_ context.Context, _ string) error {
		if err := schedRef.Unregister(input.Name); err != nil {
			return fmt.Errorf("unregistering old schedule: %w", err)
		}
		if err := schedRef.RegisterAndStart(cfg, BuildScheduleJob(cfg, handleMsg, logger, chResolver, BuildScheduleJobOpts{Auditor: s.deps.Auditor, Location: s.locationFor(agentName)})); err != nil {
			return err
		}
		if configPath != "" {
			return config.UpdateScheduleInConfig(configPath, cfg.Name, cfg.Schedule,
				cfg.Skill, cfg.Channel, cfg.SessionMode, cfg.SessionTier,
				agentName, cfg.Tags, cfg.Enabled, cfg.Headless)
		}
		return nil
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindModifySchedule,
		"Update schedule: "+input.Name, payload, applyFn, false)
}

func (s *Server) handleSkillDelete(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.AgentSkillsDir == "" {
		return toolError("skill_delete is not available: no agent skills directory configured"), nil
	}
	if s.deps.RemoveSkill == nil {
		return toolError("skill_delete is not available: no skill removal configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("skill_delete is not available in restricted mode"), nil
	}

	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	if s.deps.GetSkill != nil {
		if _, ok := s.deps.GetSkill(input.Name); !ok {
			return toolError(fmt.Sprintf("skill %q not found", input.Name)), nil
		}
	}

	deps := s.deps
	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		// Disk-first: the writer removes the file before mutating memory, so a
		// real IO error leaves the skill intact in memory and on the next
		// reload (matching create/update/rename's persist-failure semantics).
		if err := deps.skillWriter().Delete(ctx, input.Name); err != nil {
			return fmt.Errorf("deleting skill file: %w", err)
		}
		deps.Logger.Info("skill deleted via config MCP", "name", input.Name)
		return nil
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindDeleteSkill,
		"Delete skill: "+input.Name, input.Name, applyFn, false)
}

func (s *Server) handleScheduleDelete(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.Sched == nil {
		return toolError("schedule_delete is not available: no scheduler configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("schedule_delete is not available in restricted mode"), nil
	}

	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	if _, ok := s.ownsSchedule(input.Name); !ok {
		return toolError(fmt.Sprintf("schedule %q not found", input.Name)), nil
	}

	schedRef := s.deps.Sched
	configPath := s.deps.ConfigPath
	logger := s.deps.Logger

	applyFn := approval.ActionFunc(func(_ context.Context, _ string) error {
		if err := schedRef.Unregister(input.Name); err != nil {
			return fmt.Errorf("unregistering schedule: %w", err)
		}
		if configPath != "" {
			if err := config.RemoveScheduleFromConfig(configPath, input.Name); err != nil {
				logger.Error("schedule deleted but config persistence failed", "name", input.Name, "error", err)
			}
		}
		logger.Info("schedule deleted via config MCP", "name", input.Name)
		return nil
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindModifySchedule,
		"Delete schedule: "+input.Name, input.Name, applyFn, false)
}

func (s *Server) handleSetFallback(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	tier := s.tier()
	if tier == "restricted" {
		return toolError("set_fallback is not available in restricted mode"), nil
	}

	var input struct {
		Rules []FallbackRuleInput `json:"rules"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}

	// Validate + auto-migrate legacy low_funds rules into cost_limit/soft.
	for i := range input.Rules {
		if input.Rules[i].Trigger == "low_funds" {
			input.Rules[i].Trigger = "cost_limit"
			if input.Rules[i].Scope == "" {
				input.Rules[i].Scope = "soft"
			}
		}
		r := input.Rules[i]
		switch r.Trigger {
		case "error", "rate_limit", "cost_limit":
		default:
			return toolError(fmt.Sprintf("rules[%d]: trigger must be error, rate_limit, or cost_limit", i)), nil
		}
		switch r.Action {
		case "switch_provider", "switch_model", "wait_and_retry":
		default:
			return toolError(fmt.Sprintf("rules[%d]: action must be switch_provider, switch_model, or wait_and_retry", i)), nil
		}
		if r.Trigger == "cost_limit" {
			switch r.Scope {
			case "soft", "hard":
			default:
				return toolError(fmt.Sprintf("rules[%d]: cost_limit requires scope of soft or hard", i)), nil
			}
		}
	}

	payload, _ := json.Marshal(input.Rules)

	setFn := s.deps.SetFallbacks
	rules := input.Rules
	applyFn := approval.ActionFunc(func(_ context.Context, _ string) error {
		setFn(rules)
		return nil
	})

	summary := fmt.Sprintf("Set %d fallback rule(s)", len(input.Rules))
	return applyOrSubmit(ctx, s.deps, approval.ActionKindModifyConfig,
		summary, string(payload), applyFn, false)
}

func (s *Server) registerCostTools() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "get_cost_summary",
		Description: "Return cost tracking data. global_cost/session_costs come from the in-memory tracker — spend since the last restart, and they drive live budget enforcement. lifetime_cost/window_cost/by_model/by_tool/by_skill/by_tool_skill come from persistent storage and are global across all agents. Without 'days' the persistent total lands in lifetime_cost (all-time); with 'days' it lands in window_cost alongside window_days (restart-proof spend over the last N days) and lifetime_cost is omitted — use window_cost, not global_cost, for week-over-week trends. by_model carries per-model cost/token totals; by_tool/by_skill carry call counts, outcome counts, and average duration. Each by_tool/by_tool_skill entry splits non-ok outcomes into failure_count (transport/exec failure — the real broken-tool signal), rejection_count (bad args), denial_count (a reviewer or operator said no — governance working, not a fault), approval_timeout_count (no operator answered in time) and supervisor_error_count (the supervisor or decider failed and nobody answered the hand-off — the reviewer is broken, not the tool; approval_audit shows the cause). There is no combined error field — do not sum these into an 'error rate'. by_tool_skill keys those per owning (skill_name, skill_version) so a skill's tool reliability can be compared across versions.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {"days": {"type": "integer", "description": "Restrict per-tool/per-skill stats to the last N days (0 or absent = all time)"}}}`),
	}, s.handleGetCostSummary)
}

func (s *Server) handleGetCostSummary(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input struct {
		Days int `json:"days"`
	}
	if len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
			return toolError("invalid arguments: " + err.Error()), nil
		}
	}

	data := s.deps.CostSummary()
	if s.deps.TelemetrySummary != nil {
		var since *time.Time
		if input.Days > 0 {
			t := time.Now().AddDate(0, 0, -input.Days)
			since = &t
		}
		summary, err := s.deps.TelemetrySummary(ctx, since)
		if err != nil {
			// Cost data is still useful on its own — report the failure inline.
			data.TelemetryError = err.Error()
		} else {
			data.ByModel = summary.ByModel
			data.ByTool = summary.ByTool
			data.BySkill = summary.BySkill
			data.ByToolSkill = summary.ByToolSkill
			// Persistent spend is restart-proof. Route it to the field that
			// matches the query so lifetime_cost never carries a windowed number:
			// a bounded 'days' query populates window_cost, an all-time query
			// populates lifetime_cost.
			total := sumModelCost(summary.ByModel)
			if input.Days > 0 {
				data.WindowCost = total
				data.WindowDays = input.Days
			} else {
				data.LifetimeCost = total
			}
		}
	}

	out, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return toolError("marshaling cost summary: " + err.Error()), nil
	}
	return toolText(string(out)), nil
}

// sumModelCost returns the total persistent spend across all per-model entries.
func sumModelCost(models []agent.ModelCostSummary) float64 {
	var total float64
	for i := range models {
		total += models[i].TotalCost
	}
	return total
}

// --------------------------------------------------------------------------
// Tool & plugin handlers
// --------------------------------------------------------------------------

func (s *Server) handleToolList(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolText("[]"), nil
	}

	tools := s.deps.LifecycleMgr.ListTools()
	if tools == nil {
		// ListTools declares a nil slice; emit [] rather than null.
		return toolText("[]"), nil
	}
	data, err := json.MarshalIndent(tools, "", "  ")
	if err != nil {
		return toolError("marshaling tools: " + err.Error()), nil
	}
	return toolText(string(data)), nil
}

func (s *Server) handleToolAdd(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolError("tool_add is not available: no lifecycle manager configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("tool_add is not available in restricted mode"), nil
	}

	var input struct {
		Name               string            `json:"name"`
		Command            string            `json:"command"`
		Args               []string          `json:"args"`
		Env                map[string]string `json:"env"`
		Transport          string            `json:"transport"`
		URL                string            `json:"url"`
		Headers            map[string]string `json:"headers"`
		RequestTimeoutSecs int               `json:"request_timeout_secs"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}
	if err := tool.ValidateUntrustedEnvRefs(input.Env, input.URL, input.Headers); err != nil {
		return toolError(err.Error()), nil
	}

	cfg := config.ToolConfig{
		Command:            input.Command,
		Args:               input.Args,
		Env:                input.Env,
		Transport:          input.Transport,
		URL:                input.URL,
		Headers:            input.Headers,
		RequestTimeoutSecs: input.RequestTimeoutSecs,
	}

	lm := s.deps.LifecycleMgr
	identifier := input.Command
	if input.URL != "" {
		identifier = input.URL
	}
	summary := fmt.Sprintf("Install tool: %s (%s)", input.Name, identifier)

	payload, _ := toml.Marshal(map[string]any{
		"name":      input.Name,
		"transport": input.Transport,
		"command":   input.Command,
		"url":       input.URL,
		"args":      input.Args,
		"env":       input.Env,
	})

	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		return lm.AddTool(ctx, input.Name, cfg)
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindInstallTool,
		summary, strings.TrimSpace(string(payload)), applyFn, false)
}

func (s *Server) handleToolRemove(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolError("tool_remove is not available: no lifecycle manager configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("tool_remove is not available in restricted mode"), nil
	}

	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	lm := s.deps.LifecycleMgr
	summary := "Remove tool: " + input.Name

	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		return lm.RemoveTool(ctx, input.Name)
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindInstallTool,
		summary, input.Name, applyFn, false)
}

func (s *Server) handleToolRestart(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolError("tool_restart is not available: no lifecycle manager configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("tool_restart is not available in restricted mode"), nil
	}

	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	lm := s.deps.LifecycleMgr
	summary := "Restart tool: " + input.Name

	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		return lm.RestartTool(ctx, input.Name)
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindInstallTool,
		summary, input.Name, applyFn, false)
}

func (s *Server) handlePluginList(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolText("[]"), nil
	}

	plugins := s.deps.LifecycleMgr.ListPlugins()
	data, err := json.MarshalIndent(plugins, "", "  ")
	if err != nil {
		return toolError("marshaling plugins: " + err.Error()), nil
	}
	return toolText(string(data)), nil
}

func (s *Server) handlePluginAdd(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolError("plugin_add is not available: no lifecycle manager configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("plugin_add is not available in restricted mode"), nil
	}

	var input struct {
		Name         string            `json:"name"`
		Type         string            `json:"type"`
		Command      string            `json:"command"`
		Image        string            `json:"image"`
		Args         []string          `json:"args"`
		Env          map[string]string `json:"env"`
		Capabilities []string          `json:"capabilities"`
		MemoryLimit  string            `json:"memory_limit"`
		CPULimit     string            `json:"cpu_limit"`
		Network      string            `json:"network"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}
	if input.Type != "subprocess" && input.Type != "docker" {
		return toolError("type must be \"subprocess\" or \"docker\""), nil
	}
	if err := tool.ValidateUntrustedEnvRefs(input.Env, "", nil); err != nil {
		return toolError(err.Error()), nil
	}

	cfg := config.PluginConfig{
		Type:         input.Type,
		Command:      input.Command,
		Image:        input.Image,
		Args:         input.Args,
		Env:          input.Env,
		Capabilities: input.Capabilities,
		MemoryLimit:  input.MemoryLimit,
		CPULimit:     input.CPULimit,
		Network:      input.Network,
	}
	// An agent never gets a host process or host networking, even with the
	// operator's approval of this call: those stay TOML-only.
	if err := tool.ValidateUntrustedPlugin(cfg); err != nil {
		return toolError(err.Error()), nil
	}

	lm := s.deps.LifecycleMgr
	summary := fmt.Sprintf("Install plugin: %s (%s)", input.Name, input.Type)

	payload, _ := toml.Marshal(map[string]any{
		"name": input.Name,
		"type": input.Type,
	})

	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		return lm.AddPlugin(ctx, input.Name, cfg)
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindInstallTool,
		summary, strings.TrimSpace(string(payload)), applyFn, false)
}

func (s *Server) handlePluginRemove(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s.deps.LifecycleMgr == nil {
		return toolError("plugin_remove is not available: no lifecycle manager configured"), nil
	}

	tier := s.tier()
	if tier == "restricted" {
		return toolError("plugin_remove is not available in restricted mode"), nil
	}

	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Name) == "" {
		return toolError("name is required"), nil
	}

	lm := s.deps.LifecycleMgr
	summary := "Remove plugin: " + input.Name

	applyFn := approval.ActionFunc(func(ctx context.Context, _ string) error {
		return lm.RemovePlugin(ctx, input.Name)
	})

	return applyOrSubmit(ctx, s.deps, approval.ActionKindInstallTool,
		summary, input.Name, applyFn, false)
}

// --------------------------------------------------------------------------
// Shared helpers
// --------------------------------------------------------------------------

// applyOrSubmit executes the action function directly and returns the result.
//
// Design invariant: Config MCP tools are always called through the Engine's
// tool execution path (engine.executeToolCall → tools.Execute). In supervised
// mode, the Engine obtains operator approval via a ChatEvent + inline keyboard
// BEFORE invoking the tool. Config MCP must not submit its own approval
// because (a) the operator has already approved the tool call, and (b) Config
// MCP has no mechanism to emit a ChatEvent, so a second approval request would
// never be surfaced and would silently time out.
//
// Individual handlers guard against restricted mode before reaching this point.
//
// The kind and forceApproval parameters are retained for call-site compatibility
// but are unused.
func applyOrSubmit(
	ctx context.Context,
	_ Deps,
	_ approval.ActionKind,
	summary string,
	payload string,
	fn approval.ActionFunc,
	_ bool,
) (*mcp.CallToolResult, error) {
	if err := fn(ctx, payload); err != nil {
		return toolError(fmt.Sprintf("action failed: %v", err)), nil
	}
	return toolText("Done: " + summary), nil
}

// applyLintedSkill runs LintSkillWrite before applyOrSubmit and appends any
// warnings to the success text.
func (s *Server) applyLintedSkill(ctx context.Context, prior *skill.Skill, kind approval.ActionKind, summary, payload string, fn approval.ActionFunc) (*mcp.CallToolResult, error) {
	warnings, err := LintSkillWrite(s.scheduleLookup(), s.alwaysOnSkills(), s.deps.AgentName, prior, payload)
	if err != nil {
		return toolError(err.Error()), nil
	}
	res, err := applyOrSubmit(ctx, s.deps, kind, summary, payload, fn, false)
	if err != nil || res.IsError {
		return res, err
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		tc.Text += FormatSkillWarnings(warnings)
	}
	return res, nil
}

// skillLogger is the minimal logging surface the skill-file helpers need.
// *slog.Logger satisfies it.
type skillLogger interface {
	Info(string, ...any)
}

// ValidateSkillName rejects names that are unsafe to use as the "<name>.md"
// filename a skill is persisted to. It is enforced inside the shared write
// helpers below — so every caller (REST, in-process config MCP, external MCP)
// gets the check on the exact name used for IO, independent of any validation
// the caller layer may also do. os.Root is the hard kernel-level backstop; this
// is the readable first line of defence with clearer error messages.
//
// The check is a deliberately lenient path-safety denylist (not an allowlist of
// permitted characters) so it never rejects an otherwise-legitimate skill name
// that already exists on disk — it only blocks names that could escape the
// skills directory.
func ValidateSkillName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid skill name %q", name)
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return fmt.Errorf("skill name %q must not contain path separators or %q", name, "..")
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("skill name must not contain NUL")
	}
	if filepath.Base(name) != name {
		return fmt.Errorf("invalid skill name %q", name)
	}
	return nil
}

// openSkillRoot creates the agent skills directory if needed and returns an
// os.Root confined to it. All skill-file IO goes through the returned root, so
// the OS-level path resolution refuses any write or remove that escapes the
// directory — be it ".." traversal or a symlink pointing outside. This is a
// hard boundary enforced by the kernel/runtime, independent of (and a backstop
// for) whatever name validation a caller may perform.
func openSkillRoot(agentSkillsDir string) (*os.Root, error) {
	if err := os.MkdirAll(agentSkillsDir, 0750); err != nil {
		return nil, fmt.Errorf("creating skills directory: %w", err)
	}
	root, err := os.OpenRoot(agentSkillsDir)
	if err != nil {
		return nil, fmt.Errorf("opening skills directory: %w", err)
	}
	return root, nil
}

// skillFileTrailer is appended to every persisted skill file. Shared between
// the size check and the writer so the cap reflects the exact bytes written.
const skillFileTrailer = "\n"

// checkSkillPayloadSize rejects a payload whose on-disk form (payload +
// trailer) would exceed maxBytes. maxBytes <= 0 disables the check. Skill
// content is written verbatim, so this bounds the per-file disk an authorized
// caller can consume in one write.
func checkSkillPayloadSize(payload string, maxBytes int) error {
	if size := len(payload) + len(skillFileTrailer); maxBytes > 0 && size > maxBytes {
		return fmt.Errorf("skill content is %d bytes, exceeds the %d-byte limit", size, maxBytes)
	}
	return nil
}

// skillFileRel is where name's skill file lives under root: "<name>.md" when
// that exists, else "<name>/SKILL.md" when a "<name>" folder exists (a
// directory-form skill, which skill_write_file creates under the skill's
// name), else "<name>.md". Write, read and remove all resolve through it, so
// the undo journal's prior bytes and a revert land on the same file.
func skillFileRel(root *os.Root, name string) (string, error) {
	flat := name + ".md"
	if _, err := root.Lstat(flat); err == nil {
		return flat, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("checking skill file %s: %w", flat, err)
	}
	fi, err := root.Lstat(name)
	if err == nil && fi.IsDir() {
		return name + "/SKILL.md", nil
	}
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("checking skill folder %s: %w", name, err)
	}
	return flat, nil
}

// setDirMeta gives s the folder and sub-files the loader would, when name's
// file lives in a folder. A payload parses without them, so without this an
// edit would leave memory treating the skill as flat.
func setDirMeta(root *os.Root, agentSkillsDir, name string, s *skill.Skill) {
	if rel, err := skillFileRel(root, name); err == nil && rel != name+".md" {
		s.Dir = filepath.Join(agentSkillsDir, name)
		s.SubFileNames = skill.ScanSubFiles(s.Dir)
	}
}

// writeSkillFileAtomic writes payload to name's skill file within root
// (skillFileRel) via a randomized temp-file + rename, so a partial write never
// replaces a good file and two concurrent writers to the same skill name
// cannot share (and corrupt) one temp file. Both operations are confined to
// root and reject names that escape it.
func writeSkillFileAtomic(root *os.Root, name, payload string) error {
	final, err := skillFileRel(root, name)
	if err != nil {
		return err
	}

	// Unique temp name within root, created O_EXCL so it can never collide with
	// a concurrent writer's temp file. Loader ignores it (not a *.md file).
	var f *os.File
	var tmp string
	for attempt := 0; ; attempt++ {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return fmt.Errorf("generating temp skill name: %w", err)
		}
		tmp = ".skill-" + hex.EncodeToString(rnd[:]) + ".tmp"
		var err error
		f, err = root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			break
		}
		if os.IsExist(err) && attempt < 8 {
			continue
		}
		return fmt.Errorf("creating temp skill file: %w", err)
	}

	if _, err := f.WriteString(payload + skillFileTrailer); err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return fmt.Errorf("writing skill file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("flushing skill file: %w", err)
	}
	if err := root.Rename(tmp, final); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("committing skill file: %w", err)
	}
	return nil
}

// ReadSkillFile returns the raw on-disk bytes of name's skill file
// (skillFileRel: "<name>.md" or "<name>/SKILL.md") from the agent's skills
// directory, read through an os.Root so the read is confined to that
// directory and cannot escape it via traversal or symlink — the same hard
// boundary the write and remove helpers above sit behind.
//
// ok is false (with a nil error) when the file, or the skills directory itself,
// does not exist. Any other IO failure is returned as an error: callers that
// journal these bytes as the "state before a mutation" must not mistake an
// unreadable file for an absent one.
//
// The bytes are returned verbatim, so the undo journal restores the file
// exactly: dialect, comments and formatting included.
func ReadSkillFile(agentSkillsDir, name string) (string, bool, error) {
	if err := ValidateSkillName(name); err != nil {
		return "", false, err
	}
	root, err := os.OpenRoot(agentSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("opening skills directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	rel, err := skillFileRel(root, name)
	if err != nil {
		return "", false, err
	}
	f, err := root.Open(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("opening skill file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(f)
	if err != nil {
		return "", false, fmt.Errorf("reading skill file: %w", err)
	}
	return string(data), true, nil
}

// skillOnDisk says what name has on disk: a skill file in either form, or only
// a "<name>" folder with no SKILL.md (what deleting a directory skill leaves).
type skillOnDisk int

const (
	skillAbsent skillOnDisk = iota
	skillFilePresent
	skillFolderOnly
)

func skillPresence(agentSkillsDir, name string) (skillOnDisk, error) {
	if err := ValidateSkillName(name); err != nil {
		return skillAbsent, err
	}
	root, err := os.OpenRoot(agentSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return skillAbsent, nil
		}
		return skillAbsent, fmt.Errorf("opening skills directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	if _, err := root.Lstat(name + ".md"); err == nil {
		return skillFilePresent, nil
	} else if !os.IsNotExist(err) {
		return skillAbsent, fmt.Errorf("checking skill file %s.md: %w", name, err)
	}
	// Only a real folder counts: a plain file called <name> is not a skill.
	fi, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return skillAbsent, nil
	}
	if err != nil {
		return skillAbsent, fmt.Errorf("checking skill folder %s: %w", name, err)
	}
	if !fi.IsDir() {
		return skillAbsent, nil
	}
	if _, err := root.Lstat(name + "/SKILL.md"); err == nil {
		return skillFilePresent, nil
	} else if !os.IsNotExist(err) {
		return skillAbsent, fmt.Errorf("checking skill file %s/SKILL.md: %w", name, err)
	}
	return skillFolderOnly, nil
}

// SkillFileExists reports whether name is taken on disk: a skill file in
// either form, "<name>.md" or "<name>/SKILL.md", whether or not it loaded, or
// a "<name>" folder left without its SKILL.md. Like ReadSkillFile, an IO
// failure other than "not found" is an error, not "absent".
func SkillFileExists(agentSkillsDir, name string) (bool, error) {
	p, err := skillPresence(agentSkillsDir, name)
	return p != skillAbsent, err
}

// RefuseExistingSkill returns an error wrapping ErrSkillExists if name is
// taken on disk. A leftover folder is refused too: a new skill written into it
// would silently take on the old skill's files.
func RefuseExistingSkill(agentSkillsDir, name string) error {
	return refuseExisting(agentSkillsDir, name, false)
}

// RefuseExistingSkillForRestore is RefuseExistingSkill for an undo of a
// delete: a leftover folder is where the deleted skill's files still are, so
// only a skill file refuses.
func RefuseExistingSkillForRestore(agentSkillsDir, name string) error {
	return refuseExisting(agentSkillsDir, name, true)
}

func refuseExisting(agentSkillsDir, name string, restoring bool) error {
	p, err := skillPresence(agentSkillsDir, name)
	if err != nil {
		return err
	}
	switch {
	case p == skillFilePresent:
		return fmt.Errorf("skill %q %w", name, ErrSkillExists)
	case p == skillFolderOnly && !restoring:
		return fmt.Errorf("skill %q %w as a %s folder with no SKILL.md, likely left by a deleted skill; "+
			"revert the delete, or remove or rename the folder by hand", name, ErrSkillExists, name)
	}
	return nil
}

// SkillPayloadFromFile converts raw skill-file bytes back into the payload form
// the Apply* helpers take, by removing the trailer writeSkillFileAtomic
// appends. Without it, feeding a file's own bytes back through a write helper
// would grow the file by one newline each round trip — which is exactly what an
// undo does when it restores the bytes it captured.
//
// The inverse is therefore "what the writer would have written", not a literal
// byte copy: a hand-authored file with no trailing newline comes back with one.
func SkillPayloadFromFile(content string) string {
	return strings.TrimSuffix(content, skillFileTrailer)
}

// ApplySkillCreate writes the skill file to disk and appends it to the
// in-memory skill list. It refuses a name that already has a file, or a
// leftover folder, with ErrSkillExists. Callers hold LockSkillCreate so that
// check stays true through the write.
func ApplySkillCreate(agentSkillsDir string, appendSkill func(skill.Skill), logger skillLogger, payload string, maxBytes int) error {
	return applySkillCreate(agentSkillsDir, appendSkill, logger, payload, maxBytes, false)
}

// ApplySkillRestore is ApplySkillCreate for an undo of a delete: it writes
// into a folder a deleted directory skill left behind, where that skill's
// other files still are.
func ApplySkillRestore(agentSkillsDir string, appendSkill func(skill.Skill), logger skillLogger, payload string, maxBytes int) error {
	return applySkillCreate(agentSkillsDir, appendSkill, logger, payload, maxBytes, true)
}

func applySkillCreate(agentSkillsDir string, appendSkill func(skill.Skill), logger skillLogger, payload string, maxBytes int, restoring bool) error {
	if err := checkSkillPayloadSize(payload, maxBytes); err != nil {
		return err
	}
	s, err := skill.ParseFile("(runtime)", []byte(payload))
	if err != nil {
		return fmt.Errorf("parsing skill: %w", err)
	}
	if err := refuseExisting(agentSkillsDir, s.Name, restoring); err != nil {
		return err
	}

	root, err := openSkillRoot(agentSkillsDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := writeSkillFileAtomic(root, s.Name, payload); err != nil {
		return err
	}
	setDirMeta(root, agentSkillsDir, s.Name, s)

	appendSkill(*s)
	logger.Info("skill created via config MCP", "name", s.Name, "file", filepath.Join(agentSkillsDir, s.Name+".md"))
	return nil
}

// ApplySkillUpdate writes the updated skill file to disk and replaces it in
// the in-memory skill list.
func ApplySkillUpdate(agentSkillsDir string, updateSkill func(string, skill.Skill) bool, logger skillLogger, name string, payload string, maxBytes int) error {
	if err := checkSkillPayloadSize(payload, maxBytes); err != nil {
		return err
	}
	s, err := skill.ParseFile("(runtime)", []byte(payload))
	if err != nil {
		return fmt.Errorf("parsing skill: %w", err)
	}
	if err := ValidateSkillName(name); err != nil {
		return err
	}

	root, err := openSkillRoot(agentSkillsDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := writeSkillFileAtomic(root, name, payload); err != nil {
		return err
	}
	setDirMeta(root, agentSkillsDir, name, s)

	updateSkill(name, *s)
	logger.Info("skill updated via config MCP", "name", name, "file", filepath.Join(agentSkillsDir, name+".md"))
	return nil
}

// CheckSkillRename refuses a rename that cannot be done or undone safely: a
// directory-form source (the journal cannot move a folder back), or a new
// name already taken on disk, loaded or not, the same check a create makes.
// The tracked writer runs it before journaling, so a refused rename leaves no
// revision; ApplySkillRename runs it again for untracked writes.
func CheckSkillRename(agentSkillsDir, oldName, newName string) error {
	if err := ValidateSkillName(oldName); err != nil {
		return err
	}
	root, err := os.OpenRoot(agentSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("opening skills directory: %w", err)
	}
	oldRel, err := skillFileRel(root, oldName)
	_ = root.Close()
	if err != nil {
		return err
	}
	if oldRel != oldName+".md" {
		return fmt.Errorf("skill %q keeps its files in the %s folder: rename its folder by hand, then "+
			"change the name field in its SKILL.md (%w)", oldName, oldName, ErrSkillNotEditable)
	}
	if newName == oldName {
		return nil
	}
	return RefuseExistingSkill(agentSkillsDir, newName)
}

// ApplySkillRename writes the skill under its new name, removes the old file,
// and updates the in-memory skill list (remove old + append new).
func ApplySkillRename(agentSkillsDir string, removeSkill func(string) bool, appendSkill func(skill.Skill), logger skillLogger, oldName string, payload string, maxBytes int) error {
	if err := checkSkillPayloadSize(payload, maxBytes); err != nil {
		return err
	}
	s, err := skill.ParseFile("(runtime)", []byte(payload))
	if err != nil {
		return fmt.Errorf("parsing skill: %w", err)
	}
	if err := ValidateSkillName(s.Name); err != nil {
		return err
	}
	if err := ValidateSkillName(oldName); err != nil {
		return err
	}

	if err := CheckSkillRename(agentSkillsDir, oldName, s.Name); err != nil {
		return err
	}

	root, err := openSkillRoot(agentSkillsDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	// Write new file first (crash-safe: worst case both files exist).
	if err := writeSkillFileAtomic(root, s.Name, payload); err != nil {
		return err
	}

	// Remove old file (confined to root). CheckSkillRename made it flat.
	if err := root.Remove(oldName + ".md"); err != nil && !os.IsNotExist(err) {
		logger.Info("old skill file removal failed (new file written successfully)", "old", oldName, "new", s.Name, "error", err)
	}

	// Update in-memory: remove old, append new.
	removeSkill(oldName)
	appendSkill(*s)
	logger.Info("skill renamed via config MCP", "old", oldName, "new", s.Name, "file", filepath.Join(agentSkillsDir, s.Name+".md"))
	return nil
}

// RemoveSkillFile deletes name's skill file (skillFileRel) from the agent's
// skills directory through an os.Root, so the removal is confined to that
// directory and cannot escape it via traversal or symlink. For a
// directory-form skill only SKILL.md goes: the loader then skips the folder,
// and its other files stay for a revert to come back to. A missing file or
// missing directory is not an error. Callers handle the in-memory removal
// separately.
func RemoveSkillFile(agentSkillsDir, name string) error {
	if err := ValidateSkillName(name); err != nil {
		return err
	}
	root, err := os.OpenRoot(agentSkillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("opening skills directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	rel, err := skillFileRel(root, name)
	if err != nil {
		return err
	}
	if err := root.Remove(rel); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing skill file: %w", err)
	}
	return nil
}

// BuildSkillPayload writes a new skill file (skill.RenderNew: TOML, +++). It is
// the create path on every surface; edits go through MergeSkillFields, which
// keeps the skill's dialect and unknown keys.
func BuildSkillPayload(name, description, version string, triggers []string, body string, maxToolRounds, maxOutputTokens int, requiresTools []string) string {
	return skill.RenderNew(skill.Fields{
		Name: name, Description: description, Version: version, Triggers: triggers,
		MaxToolRounds: maxToolRounds, MaxOutputTokens: maxOutputTokens, RequiresTools: requiresTools,
	}, body)
}

// BuildSchedulePayload marshals the schedule config to TOML for storage as
// approval payload.
func BuildSchedulePayload(name, schedule, skillName, channel, sessionMode, sessionTier string, tags []string, enabled, headless bool) (string, error) {
	type payload struct {
		Name        string   `toml:"name"`
		Schedule    string   `toml:"schedule"`
		Skill       string   `toml:"skill,omitempty"`
		Channel     string   `toml:"channel"`
		SessionMode string   `toml:"session_mode,omitempty"`
		SessionTier string   `toml:"session_tier,omitempty"`
		Tags        []string `toml:"tags,omitempty"`
		Enabled     bool     `toml:"enabled"`
		Headless    bool     `toml:"headless,omitempty"`
	}
	data, err := toml.Marshal(payload{
		Name:        name,
		Schedule:    schedule,
		Skill:       skillName,
		Channel:     channel,
		SessionMode: sessionMode,
		SessionTier: sessionTier,
		Tags:        tags,
		Enabled:     enabled,
		Headless:    headless,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// ChannelResolveResult holds the result of resolving a named channel reference.
type ChannelResolveResult struct {
	ConversationID string
	Bindings       []agent.AdapterBinding
	Broadcast      bool
}

// ChannelResolver looks up a channel by name and returns the resolution result.
// Returns nil if the channel is not found or has no usable bindings.
type ChannelResolver func(name string) *ChannelResolveResult

// BuildScheduleJobOpts holds parameters for BuildScheduleJob.
type BuildScheduleJobOpts struct {
	// Auditor emits audit events for broadcast delivery outcomes. May be nil.
	Auditor audit.Emitter

	// Location is the timezone rendered into the scheduled-message header.
	// Nil defaults to UTC.
	Location *time.Location
}

// locationFor resolves the header timezone for a schedule targeting the
// given agent: Deps.AgentLocation > scheduler location > UTC.
func (s *Server) locationFor(agentName string) *time.Location {
	if s.deps.AgentLocation != nil {
		if loc := s.deps.AgentLocation(agentName); loc != nil {
			return loc
		}
	}
	if s.deps.Sched != nil {
		return s.deps.Sched.Location()
	}
	return time.UTC
}

// BuildScheduledMessage renders the message a schedule fires at the given
// time, including the injected fire-time header (the model never infers
// "today" — see FormatScheduledText).
//
// It is shared by the live job closure and the schedule dry-run endpoint, so a
// preview is by construction the same message the schedule would actually
// send, not a re-creation that can drift from it.
//
// prevRun is the schedule's previous fire (zero for a first fire or a
// preview), rendered into the header so the skill never computes it.
func BuildScheduledMessage(cfg scheduler.Config, target agent.AdapterBinding, conversationID string, fireTime, prevRun time.Time, loc *time.Location) adapter.IncomingMessage {
	return adapter.IncomingMessage{
		Adapter:        target.Adapter,
		ExternalID:     target.ExternalID,
		ConversationID: conversationID,
		UserName:       "scheduler",
		Text:           scheduler.FormatScheduledTextWithPrev(cfg.Name, cfg.Skill, fireTime, prevRun, loc),
		SkillName:      cfg.Skill,
		ScheduleName:   cfg.Name,
		ScheduleCron:   cfg.Schedule,
		IsScheduled:    true,
		Headless:       cfg.Headless,
		SessionTier:    cfg.SessionTier,
		Timestamp:      fireTime,
	}
}

// HeadlessConversationID is the shared conversation a headless schedule runs
// in. An isolated one replaces it with a fresh ID per run.
func HeadlessConversationID(scheduleName string) string {
	return "sched:" + scheduleName
}

// BuildScheduleJob returns a JobFunc that dispatches a message when the
// schedule fires. Used by both schedule_add and schedule_update.
func BuildScheduleJob(cfg scheduler.Config, handleMsg func(context.Context, adapter.IncomingMessage) error, logger *slog.Logger, resolve ChannelResolver, opts BuildScheduleJobOpts) scheduler.JobFunc {
	var conversationID string
	var targets []agent.AdapterBinding
	var broadcast bool

	if cfg.Headless {
		// One run with no chat target; the engine sends nothing.
		targets = []agent.AdapterBinding{{}}
		conversationID = HeadlessConversationID(cfg.Name)
	} else if channelName, isRef := config.ParseChannelRef(cfg.Channel); isRef {
		if resolve == nil {
			logger.Error("schedule references channel but no resolver configured", "name", cfg.Name, "channel", cfg.Channel)
		} else if result := resolve(channelName); result == nil {
			logger.Error("schedule references unknown channel", "name", cfg.Name, "channel", cfg.Channel)
		} else {
			conversationID = result.ConversationID
			targets = result.Bindings
			broadcast = result.Broadcast
		}
	} else {
		a, eid, _ := config.ParseChannel(cfg.Channel)
		if a != "" {
			targets = []agent.AdapterBinding{{Adapter: a, ExternalID: eid}}
		}
	}

	return func(entry scheduler.Entry) {
		var failed, succeeded int
		var lastErr string
		now := time.Now()
		for _, target := range targets {
			msg := BuildScheduledMessage(cfg, target, conversationID, now, entry.PrevRun, opts.Location)
			if entry.SessionMode == "isolated" {
				msg.ConversationID = fmt.Sprintf("sched:%s:%d", entry.Name, entry.LastRun.UnixNano())
			}
			if err := handleMsg(context.Background(), msg); err != nil {
				failed++
				lastErr = err.Error()
				logger.Error("scheduled job failed", "name", entry.Name, "target", target.Adapter+":"+target.ExternalID, "error", err)
			} else {
				succeeded++
			}
		}
		EmitBroadcastFailure(context.Background(), opts.Auditor, broadcast, entry.Name, cfg.Channel, conversationID, succeeded, failed, lastErr)
	}
}

// EmitBroadcastFailure emits an audit event when broadcast delivery has
// failures. Safe to call with nil auditor or broadcast=false (no-op).
func EmitBroadcastFailure(ctx context.Context, auditor audit.Emitter, broadcast bool, scheduleName, channel, conversationID string, succeeded, failed int, lastErr string) {
	if !broadcast || failed == 0 || auditor == nil {
		return
	}
	summary := fmt.Sprintf("Schedule %s broadcast: %d/%d targets failed", scheduleName, failed, failed+succeeded)
	if succeeded > 0 {
		summary = fmt.Sprintf("Schedule %s broadcast: %d/%d delivered, %d failed", scheduleName, succeeded, failed+succeeded, failed)
	}
	auditor.Emit(ctx, audit.Event{
		Category:       audit.CategorySchedule,
		Action:         "broadcast_partial_failure",
		Summary:        summary,
		Detail:         fmt.Sprintf(`{"name":%q,"channel":%q,"succeeded":%d,"failed":%d,"last_error":%q}`, scheduleName, channel, succeeded, failed, lastErr),
		Status:         audit.StatusError,
		Source:         "scheduler",
		ConversationID: conversationID,
	})
}

func toolText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
		IsError: true,
	}
}

func (s *Server) registerSearchTools() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "session_search",
		Description: `Search across all past conversations for content matching a query. Returns relevant excerpts with conversation IDs you can follow up on. Use for "did we discuss X last week?" — separate from your live conversation context.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {"type": "string", "description": "FTS5 search expression. Use plain words for AND, OR for either, quoted phrases for exact match, NEAR(a b, 5) for proximity. Quote tokens containing hyphens (e.g. \"2026-05-16\") — bare hyphens are FTS5 NOT operators."},
				"limit": {"type": "integer", "description": "Max results (default 20, max 50)"}
			},
			"required": ["query"]
		}`),
	}, s.handleSessionSearch)
}

func (s *Server) handleSessionSearch(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var input struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &input); err != nil {
		return toolError("invalid arguments: " + err.Error()), nil
	}
	if strings.TrimSpace(input.Query) == "" {
		return toolError("query is required"), nil
	}

	hits, err := s.deps.SearchMessages(ctx, input.Query, input.Limit, s.deps.AgentName)
	if err != nil {
		s.deps.Logger.Error("session_search failed", "query", input.Query, "error", err)
		return toolError("search failed: " + err.Error()), nil
	}

	if len(hits) == 0 {
		return toolText("No results found for: " + input.Query), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d result(s) for: %s\n\n", len(hits), input.Query)
	for i, h := range hits {
		fmt.Fprintf(&sb, "%d. [%s] %s (%s)\n   %s\n\n",
			i+1, h.ConversationID, h.Role, h.CreatedAt.Format("2006-01-02 15:04"), h.Snippet)
	}
	return toolText(sb.String()), nil
}
