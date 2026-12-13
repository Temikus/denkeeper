---
title: "Skills"
description: "Markdown-based instruction files that teach the agent how to behave."
date: 2025-01-01T00:00:00+00:00
lastmod: 2026-11-24T00:00:00+00:00
draft: false
weight: 20
toc: true
---

Skills are the simplest extension point. They are markdown files with TOML or YAML frontmatter that provide instructions to the agent. No code execution — skills teach the agent *how to behave* and *what steps to follow*.

## File format

```markdown
+++
name = "daily-briefing"
description = "Compile and deliver a daily briefing"
version = "1.0.0"
triggers = ["command:briefing"]

[requires]
tools = ["web-search", "calendar"]
+++

## Instructions

1. Check the user's calendar for today
2. Summarize top news from their preferred sources
3. List any pending tasks or reminders
4. Format as a concise morning briefing
```

### YAML frontmatter

Skills from other tools, such as skills.sh, often put YAML between `---` lines. Denkeeper reads that too:

```markdown
---
name: release-notes
description: >-
  Draft release notes from merged pull requests,
  grouped by area.
license: Apache-2.0
metadata:
  author: example
---

## Instructions

1. List the pull requests merged since the last tag
2. Group them by area and summarize each in one line
```

- Both forms use the same keys: `name`, `description`, `version`, `triggers`, `requires.tools`, `max_tool_rounds` and `max_output_tokens`. Denkeeper ignores other keys, such as `license` and `metadata` above, but keeps them when the skill is edited.
- A skill keeps the form it was written in. New skills are written as TOML.
- Anchors, aliases, merge keys, explicit tags (such as `!!binary`) and duplicate keys are refused. So is a TOML multi-line string with a line that is exactly `+++`, since the frontmatter ends at the first such line. A refused file is skipped, and the server log has a warning that names the file and the reason, with the line where there is one.
- Every top-level `.md` file in a skills directory, and every `SKILL.md` one folder down, loads as a skill when it starts with `---` or `+++` and has a `name` key. Check a downloaded skill's description before copying it in: the agent decides from that line whether to load the skill.
- A skill with no `triggers` is on demand in either form: the agent loads it with `skill_load` when a request fits its description. Most skills.sh skills have no triggers and work this way as they are.

### What an edit keeps

An edit that changes no frontmatter field, such as a body edit, writes the frontmatter back byte for byte, except that blank lines just inside the delimiters are dropped. An edit that changes a field rewrites the block:

- **YAML** keeps keys, their order and comments, and the quoting of every value it does not change; a changed value is written fresh in YAML's default style. It does not keep exact formatting. Blank lines and indentation can change, and a folded `description` can be rewrapped onto one line. A newly set field goes at the end.
- **TOML** keeps every key and value, but not comments or key order.

If a rewrite would change a key Denkeeper does not read, the edit is refused and the file is left as it was. Edit that file by hand.

## Triggers

Every skill is listed in the prompt by name and description (see [Skill index](#skill-index)). Its full instructions reach the agent in one of four ways:

- **`command:name`** — the user's message starts with `/name` or `!name` (case-insensitive), on any adapter or channel — Telegram, Discord, the web dashboard, or the REST chat API
- **A schedule** — a `[[schedules]]` entry whose `skill` names the skill runs it at the schedule's time
- **On demand** — the agent calls `skill_load` when a request fits the skill's description. This is how a skill with no triggers runs in chat, and a command or scheduled skill can be loaded the same way
- **Always on** — the operator lists the skill in the agent's `always_on_skills`, and its body goes into every turn, except while a tool it lists under `requires.tools` is unavailable. Only the config file sets this; an agent cannot add itself to the list

```toml
[[agents]]
name = "default"
always_on_skills = ["tone"]
```

{{< callout context="note" >}}
Before always_on_skills existed, a skill with no triggers that no schedule named went into every turn. Such skills are now on demand, and the agent logs a warning at startup naming them. Add any you want back in every turn to `always_on_skills`.
{{< /callout >}}

{{< callout context="danger" >}}
The schedule names its skill; the skill does not name its schedule. Skills do not carry `schedule:` triggers: a write that adds one is refused, and any edit removes the ones an older skill still has, with a warning. A skill's `scheduled_by` (REST, `skill_get`, `skill_list`) lists the schedules that run it.

```toml
[[schedules]]
name = "morning-briefing"
type = "agent"
schedule = "0 8 * * *"
skill = "daily-briefing"
```

{{< /callout >}}

## Other frontmatter fields

- **`requires.tools`** — names the MCP tools the skill depends on (`[requires] tools = [...]` in the example above). A skill naming a tool that isn't currently advertised is dropped from matching for that turn rather than included and left to fail; it reactivates automatically once the tool comes back. The declaration also gates what the model sees: once some active skill declares tools, only the union of those declarations is advertised for that turn (plus the agent's own management tools, which are never hidden). A turn where nothing declares anything advertises everything.
- **`max_tool_rounds`** — caps how many tool-call rounds this skill's turn may use, on top of the agent's own round limit. It can only lower the effective budget, never raise it, and only applies when this skill is the one driving the turn (a schedule naming it, or the sole matching `command:` trigger) — an always-on skill does not cap unrelated turns, and loading a skill with `skill_load` does not change the turn's caps.
- **`max_output_tokens`** — caps output tokens per completion for turns this skill drives. It shares its name and unit with the agent's [`max_output_tokens`](/docs/reference/config/), and follows the same rule as `max_tool_rounds` (applies only when this skill drives the turn). 0 or omitted means no skill cap. When a cap is set, on the agent or in [`[llm]`](/docs/reference/config/#llm), the skill's value can only lower it, never raise it. When neither the agent nor `[llm]` sets `max_output_tokens`, the skill's value is sent as is, even above the provider default (4096 on Anthropic), and a value above the model's own output limit makes every request fail. A cap that cuts off a tool call, or a reply with no text, ends the turn early with the `output_limit` wrap-up instead of running the half-written call; a text reply cut off by the cap is sent as far as it got, and its `llm` audit event carries `output_limit: true`.

## Skill index

Every turn, the system prompt lists all of the agent's skills under `## Available Skills`, one line each: the name, how the skill is triggered (its commands, the schedules that run it, "always on", or "on demand"), and the first line of its `description`. So when you ask "what does /briefing do?", the agent knows `briefing` exists even though the message did not trigger it, and when a request fits a skill it loads that skill with `skill_load`.

A skill's instructions are in the prompt only when it is always on or on a turn that triggers it. The first line of `description` is what the agent decides from, so keep it to one short line that says when the skill applies (longer text is cut at 120 characters). A skill whose `requires.tools` are missing is still listed. The list is capped at 8,000 bytes: past that, descriptions are left out, then any skill whose line does not fit.

The index is on by default. Turn it off for the whole instance with `[skills] index = false`, or for one agent with `skill_index = false` in its `[[agents]]` entry; see the [configuration reference](/docs/reference/config/). Without it, the agent finds on-demand skills only by calling `skill_list`.

## Directory structure

```
~/.denkeeper/
├── skills/                  # Global skills (shared across agents)
│   ├── daily-briefing.md
│   └── expense-tracker.md
└── agents/
    └── default/
        └── skills/          # Agent-specific skills (override global)
            └── custom.md
```

Agent-specific skills are merged with global skills. If both define a skill with the same name, the agent-specific version wins.

## Creating skills at runtime

In `supervised` or `autonomous` tiers, the agent can create new skills via the Config MCP server. In supervised mode, this requires human approval via the approval workflow.

## Undoing a skill change

Every runtime skill change — from the agent's own Config MCP tools, the REST API, or the external MCP server — is recorded in an undo journal *before* it is applied. Each entry holds the file's raw prior bytes, so a revert restores exactly what was there rather than a re-rendered approximation: a frontmatter field this build does not recognise still survives the round trip.

The `skill_revert` tool on the [MCP server](/docs/guides/mcp-server/) applies the inverse — deleting a created skill, restoring an updated or deleted one, renaming a renamed one back. Each journal entry can be spent only once, and the claim is persisted, so a revert cannot be applied twice even across a restart. Deleting a skill kept in a folder removes its `SKILL.md` and leaves the folder and its other files, so a revert can restore it; until then a new skill can't be created under that name.

Reverting restores the skill file. It does not undo what the skill did while it was live: messages already sent, tool calls already made and KV keys already written stay as they are.
