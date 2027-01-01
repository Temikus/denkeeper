---
title: "Agents"
description: "Multi-agent routing, personas, and adapter bindings."
date: 2025-01-01T00:00:00+00:00
lastmod: 2027-01-02T00:00:00+00:00
draft: false
weight: 10
toc: true
---

Denkeeper supports running multiple named agents within a single instance. Each agent has its own persona, skills, LLM model, and permission tier.

## Persona system

Each agent's identity is defined by persona files in its `persona_dir`:

| File | Purpose | Who updates it |
|---|---|---|
| `SOUL.md` | Core identity — personality, values, communication style | Agent (supervised requires approval; autonomous writes directly) |
| `USER.md` | What the agent knows about its user | Agent (user can edit directly) |
| `MEMORY.md` | Working memory — updated by the agent (`persona_memory_manage`) or the post-turn reviewer | Agent or post-turn reviewer |

These files are injected into the system prompt at the start of every conversation.

## Adapter bindings

Each agent declares which adapters it listens on:

```toml
[[agents]]
name = "default"
adapters = ["telegram"]           # all Telegram messages

[[agents]]
name = "work-assistant"
adapters = ["telegram:987654321"] # only this specific chat
```

The Dispatcher routes incoming messages to the correct agent based on these bindings. If no specific binding matches, messages go to the `"default"` agent.

For routing that is not a fixed 1:1 agent–adapter pair — one conversation shared across Telegram and Discord, or switching a chat between agents at runtime — see [Channels](/docs/concepts/channels/).

## Per-agent configuration

Each agent can override the global LLM model and permission tier:

```toml
[[agents]]
name = "home-automation"
persona_dir = "~/.denkeeper/agents/home-automation"
adapters = ["discord"]
llm_model = "meta-llama/llama-3.3-70b-instruct"
session_tier = "restricted"
```

## Self-modification rules

Agents can modify their own persona files within their permission tier:

- **MEMORY.md** — working memory, written with `persona_memory_manage`: directly in `autonomous`, with approval like any tool call in `supervised`, and not at all in `restricted` (the post-turn reviewer can still append to it)
- **USER.md** and **SOUL.md** — writable in `autonomous` (applies directly) and `supervised` (goes through the same per-tool-call human approval as any other MCP call); not writable in `restricted`
