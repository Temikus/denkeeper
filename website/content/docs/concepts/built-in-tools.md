---
title: "Built-in Tools"
description: "Web search and fetch, JavaScript execution, decision-model classification, the KV store, task tools, and browser automation."
date: 2025-01-01T00:00:00+00:00
lastmod: 2026-10-05T00:00:00+00:00
draft: false
weight: 35
toc: true
---

Alongside external [MCP tool servers](/docs/concepts/tools/), Denkeeper ships tools that run in-process. They need no subprocess, no container, and no separate install — just a config section.

All of them respect the agent's permission tier.

## Web search and fetch

Enabled by default. Gives agents `web_search` and `web_fetch`.

```toml
[web]
enabled = true

[web.search]
provider = "duckduckgo"   # or "tavily"
max_results = 5

[web.fetch]
max_response_chars = 24000
respect_robots_txt = true
```

`web_fetch` converts a page to Markdown and returns at most `max_response_chars` of it, paginating through `start_index` for longer pages. The default of 8000 is conservative; because each pagination round re-reads the whole conversation context, raising it to 24000–32000 is usually *cheaper* than fetching an article in four calls.

The live value is formatted into the tool description, so the model can plan its pagination rather than discovering the limit by hitting it.

For JavaScript-heavy pages that return an empty shell, Jina Reader can be enabled as a fallback fetcher under `[web.fetch.jina]`.

By default, `web_fetch` cannot reach loopback, private, link-local or cloud-metadata addresses, so a prompt-injected page cannot point the agent at Denkeeper's own API or your LAN. A refused fetch returns an error naming the setting that would allow it, or saying it is never allowed. `allowed_domains` and `blocked_domains` limit which hosts can be fetched at all. Before opening private or loopback ranges for a home-lab service, read [Network policy](/docs/reference/config/#network-policy): `allow_private` opens your whole LAN to every agent, while `allowed_private_hosts` opens only the hosts you list.

{{< callout context="note" >}}
Running agents keep their `[web]` settings until restart; agents created after a reload use the new values. `max_response_chars` is also editable from the dashboard's Server page.
{{< /callout >}}

## Running JavaScript

`run_javascript` executes a short ES5.1 snippet against a JSON `input` and returns the result. It is useful for the arithmetic and data-reshaping that language models are unreliable at — filtering a list, summing a column, reformatting a payload.

```toml
[script]
enabled = true
timeout = "2s"
max_output_chars = 16000
max_input_bytes = 262144
max_concurrent = 4
```

Each call gets a **fresh VM with no host globals** — no network, no filesystem, no `require`, no access to previous calls. The interpreter is pure Go, so there is no Node.js dependency.

The tool is disabled entirely in the `restricted` tier.

{{< callout context="danger" >}}
There is no per-VM heap cap. `max_concurrent` bounds how many snippets can allocate simultaneously — roughly `max_concurrent × rate × timeout` — but it is not a hard memory ceiling. On constrained hardware such as a Raspberry Pi, lower it.

`max_concurrent` is process-global, shared across every agent. Add `max_concurrent_per_agent` if you want to stop one agent monopolizing the pool.
{{< /callout >}}

## Classifying with a decision model

`decide` puts typed questions about a JSON `state` to a [decision model](/docs/concepts/deciders/#as-an-agent-tool) and returns a probability for each answer. Skills use it to triage, route or filter for a fraction of a chat completion's cost.

```toml
[decide]
decider = "jev"   # an [[llm.deciders]] entry
```

It only reads, so it works in every tier and in dry runs. Whatever `state` the agent passes goes to the decider's provider.

## The KV store

Per-agent key-value storage with optional TTL, exposed as `kv_get`, `kv_set`, `kv_set_nx`, `kv_delete`, and `kv_list`.

```toml
[kv]
max_keys_per_agent = 1000
max_value_bytes = 65536
list_max_bytes = 16384
list_value_head_bytes = 1024
cleanup_interval = "1h"
```

`kv_list` is size-capped so one call over a busy namespace cannot flood the model's context. Every key comes back, but values are budgeted: a value longer than `list_value_head_bytes` is cut to its head and marked `value_truncated`, and once `list_max_bytes` of values is spent the remaining entries arrive with `value_omitted: true` plus a top-level `truncated` and `omitted_values` count, so the agent knows to `kv_get` them individually. Pass `keys_only: true` when you only need to see what is in the namespace.

It exists because an agent's memory is prose, and prose is a bad place to keep state that has to be *exact*. Typical uses:

- **Locks** — `kv_set_nx` succeeds only if the key is absent, so an agent can claim a task it must not start twice
- **Counters** — how many times something has happened
- **Caches** — an API result with a TTL, so a daily lookup happens once
- **Cross-session coordination** — checking whether a routine already ran today

Reads are allowed at every tier; writes are denied in `restricted`.

The namespaces an agent chooses are its own. Treat any convention you suggest as a starting point rather than a schema it must obey.

## Tasks

Tasks are how work moves between your agents, outside harnesses such as Claude Code, and you. They are off until you set [`[tasks] enabled = true`](/docs/reference/config/#tasks). Each agent then gets `task_list`, `task_get`, `task_create`, `task_checkout`, `task_comment`, and `task_update`, and acts on tasks as itself.

- **Delegating** is filing a task with an assignee. Passing `parent` makes it a subtask of the agent's own task; subtasks nest at most three deep.
- **Claiming** with `task_checkout` is atomic: one agent holds a task at a time. A refused claim names the holder, and the agent should move on rather than retry.
- **Review**: the filer reviews by default, so an assignee moves finished work to `review` and the filer closes it.
- **Unassigned** tasks are plain to-dos that anyone may claim.

Reads (`task_list`, `task_get`) work at every tier; the rest are denied in `restricted`. Outside harnesses get the same tools over the [MCP server](/docs/guides/mcp-server/).

**Check-ins.** Nothing wakes an agent when a task is assigned to it. Instead, the agent checks its list on a schedule. On the Tasks page, assigning a task to an agent with no check-in offers **Check every 30 min**. That adds a `check-tasks` skill to the agent and a [`headless`](/docs/reference/config/#schedules) schedule that runs it every 30 minutes with no chat. Each check-in claims one task, works on it, and reports in the task thread. You can also run it yourself with `/check-tasks`. Every check-in is a model call, even when there is nothing to do, so change the interval or pause it on the **Schedules** page. A check-in has no chat to ask you in, so a `supervised` agent's tool calls that need approval go to its [supervisor](/docs/concepts/supervisors/), and are denied if it has none.

## Browser automation

Off by default. When enabled, the agent drives a real browser running in a container.

```toml
[browser]
enabled = true
memory_limit = "512m"
session_ttl = "10m"
max_pages = 5

[browser.url_allowlist]
domains = ["*.wikipedia.org", "news.ycombinator.com"]
```

An empty allowlist means unrestricted. Individual agents can narrow it further with `browser_url_allowlist`, and private, link-local, and cloud-metadata addresses are blocked regardless of what the allowlist says.

Each agent gets its own persistent profile directory, so a login survives between sessions. Profiles are managed through the `browser_profile_list`, `browser_profile_info`, `browser_profile_clear`, and `browser_profile_delete` Config MCP tools, the `/api/v1/browser/*` endpoints, or the dashboard's Browser page.

{{< callout context="danger" >}}
A browser with a persistent profile is the most powerful capability an agent can hold — it inherits every session you have logged it into, and web pages are attacker-controlled input. Set a URL allowlist, and prefer a dedicated profile over one carrying credentials that matter.
{{< /callout >}}

## Memoization

Identical calls to *idempotent* tools are memoized within a single turn — see [Tools (MCP)](/docs/concepts/tools/). Of the built-ins, `web_search`, `web_fetch`, `decide`, `kv_get`, `kv_list`, and `approval_audit` are cache-eligible. `run_javascript` deliberately is not.

See the [configuration reference](/docs/reference/config/) for every option in `[web]`, `[script]`, `[decide]`, `[kv]`, and `[browser]`.
