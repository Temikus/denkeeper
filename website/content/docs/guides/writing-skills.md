---
title: "Writing Skills"
description: "How to create custom skills for your Denkeeper agent."
date: 2025-01-01T00:00:00+00:00
lastmod: 2026-11-24T00:00:00+00:00
draft: false
weight: 30
toc: true
---

Skills are markdown files that teach the agent how to handle specific tasks. They are the simplest way to extend Denkeeper.

## Anatomy of a skill

Create a file in `~/.denkeeper/skills/`:

```markdown
+++
name = "expense-tracker"
description = "Track and categorize expenses"
version = "1.0.0"
triggers = ["command:expense"]

[requires]
tools = []
+++

## Instructions

When the user reports an expense:

1. Extract the amount, currency, and category
2. Confirm the details with the user
3. Store it in your memory for the weekly summary

## Categories

- Food & dining
- Transport
- Entertainment
- Utilities
- Other

## Response format

Always acknowledge with: "Logged: $AMOUNT for CATEGORY"
```

## Frontmatter fields

| Field | Required | Description |
|---|---|---|
| `name` | Yes | Unique identifier |
| `description` | Yes | What the skill does (shown in Telegram command menu for command triggers) |
| `version` | No | Semantic version |
| `triggers` | No | When to activate (see below) |
| `requires.tools` | No | MCP tools this skill needs. The skill is skipped while any of them is unavailable, and an active declaration narrows the tools the model is shown (see below) |
| `max_tool_rounds` | No | Cap on tool-call rounds for turns this skill drives (command or schedule trigger). Only lowers the agent's limit, never raises it; must be ≥ 0 |
| `max_output_tokens` | No | Cap on output tokens per completion for turns this skill drives. Same name and unit as the agent's `max_output_tokens`. Only lowers a cap set on the agent or in `[llm]` (see below); 0 or omitted means no skill cap; must be ≥ 0 |

## YAML frontmatter

The same skill can be written with YAML between `---` lines, the form skills.sh and other tools use:

```markdown
---
name: expense-tracker
description: Track and categorize expenses
version: 1.0.0
triggers:
  - command:expense
---

## Instructions
...
```

The fields are the same. Keys Denkeeper does not read are kept when the skill is edited, and the skill stays YAML. New skills are written as TOML. Some YAML features are refused; see [YAML frontmatter](/docs/concepts/skills/#yaml-frontmatter) for the rules and for what an edit keeps.

## Trigger types

- **`command:name`** — activates when the user's message starts with `/name` or `!name` (case-insensitive), on any adapter or channel — Telegram, Discord, the web dashboard, or the REST chat API
- **A schedule** — a `[[schedules]]` entry whose `skill` field names this skill runs it. The skill does not name the schedule: skill writes (REST, MCP, or the agent itself) refuse a `schedule:` trigger, and any edit removes one an older skill still has. `scheduled_by` lists the schedules that run a skill
- **No triggers** — *on demand*: the prompt lists the skill's name and the first line of its description, and the agent loads the body with `skill_load` when a request fits. Write that line to say when the skill applies; a skill with no description gets a warning when it is written and at startup. If the list is over its 8,000-byte cap or turned off (`[skills] index = false`), the agent finds the skill with `skill_list`
- **Always on** — the operator lists the skill in the agent's `always_on_skills` in the config file, and its body goes into every turn

`max_tool_rounds` and `max_output_tokens` apply only when a single skill explicitly drives the turn (a command match, or a schedule naming it). An always-on skill is in every turn, so capping on it would throttle unrelated conversation, and a skill loaded with `skill_load` joins a turn whose caps are already set — both are deliberately exempt.

Like `max_tool_rounds`, a skill's `max_output_tokens` only lowers a cap that is already set, on the agent or in [`[llm]`](/docs/reference/config/#llm). When neither the agent nor `[llm]` sets `max_output_tokens`, the skill's value is sent as is, even above the provider default (4096 on Anthropic), and a value above the model's own output limit makes every request fail. A cap that cuts off a tool call, or a reply with no text, ends the turn early with the `output_limit` wrap-up instead of running the half-written call; a text reply cut off by the cap is sent as far as it got, and its `llm` audit event carries `output_limit: true`.

## Tool requirements

A skill that names tools in `requires.tools` is only injected while **every** one of them is registered:

```toml
requires.tools = ["gmail_list", "gmail_send"]
```

If the MCP server hosting `gmail_list` is disconnected or disabled, the skill goes quiet — it is left out of the system prompt entirely rather than instructing the agent to call a tool that isn't there. Availability is re-checked on every message, so the skill comes back on its own the moment the server reconnects. No restart or config reload is involved.

Notes:

- Names are matched exactly as the MCP server advertises them (same as auto-approve rules). A typo means the skill never activates.
- This applies to scheduled skills too: a run whose tools are missing does nothing and logs a warning, rather than half-executing.
- `skill_load` follows the same rule: it refuses a skill whose required tools are missing and names them, so the agent never loads instructions it cannot follow.
- Deactivation and reactivation are logged once per change, not once per message.
- A skill with no `requires.tools` is always active — the field is opt-in.

### What the model is shown

The declaration also narrows the tool list sent to the model. On a turn where at least one active skill declares `requires.tools`, only the union of those declarations is advertised — everything else is hidden for that turn, so a focused skill is not distracted by the agent's entire tool surface.

- Declare **everything** the skill calls. A tool you forget is invisible for that turn, not merely undocumented.
- A turn where no active skill declares anything advertises every tool, as before. The narrowing is opt-in per turn, the same way the field is.
- An always-on skill is in every turn, so a declaration on one narrows ordinary conversation too. A skill loaded with `skill_load` does not narrow anything, since the turn's tools are set before it loads.
- The agent's own management tools (skills, persona, schedules, KV) are never hidden — otherwise a mistyped declaration would be unfixable from the inside.

## Agent-specific skills

Place skills in an agent's persona directory to scope them:

```
~/.denkeeper/agents/work-assistant/skills/standup.md
```

Agent-specific skills are merged with global skills. Same-name agent skills override global ones.

## Testing a skill

The fastest loop is a **dry run** — it executes the turn now and shows you the transcript without storing anything:

```bash
curl -X POST -H "Authorization: Bearer dk_..." \
  -H "Content-Type: application/json" \
  -d '{"message": "coffee, $12"}' \
  https://localhost:8080/api/v1/skills/default/expense-tracker/dry-run
```

The dashboard's Skills page exposes the same thing with a transcript panel. This matters most for scheduled skills: without it, testing a 7am briefing means waiting until 7am.

A dry run persists nothing and suppresses non-read-only tools, but it does spend real tokens and does let read-only tools hit the network. See [Dry Runs & Previews](/docs/concepts/dry-runs/) for exactly what is and is not isolated.

To test the real path end to end:

1. Create the skill file
2. Restart Denkeeper (skills are loaded at startup)
3. If the skill has a `command:` trigger, send the command in Telegram
4. Check that the agent follows the instructions
