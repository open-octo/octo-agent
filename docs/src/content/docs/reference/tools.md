---
title: Tools
description: Every built-in tool octo gives the model.
---

Built-in tools are on by default (`--no-tools` disables all of them, including MCP and skill
execution). Every call goes through the permission engine before it runs.

## Filesystem & search

| Tool | Purpose |
|---|---|
| `read_file` | read a file, optionally a line range |
| `write_file` | create or overwrite a file |
| `edit_file` | apply a targeted find/replace edit |
| `glob` | find files by pattern |
| `grep` | search file contents |

## Shell

| Tool | Purpose |
|---|---|
| `terminal` | run a shell command (foreground or background) |
| `terminal_output` | read output from a running background command |
| `terminal_input` | write to a background command's stdin (POSIX-only, see [Compatibility](/docs/reference/compatibility/)) |
| `kill_shell` | stop a background command |

Backgrounding is explicit, chosen per call rather than inferred: `detached` (an untracked daemon
that outlives octo entirely), `run_in_background: "async"` (tracked, one-shot — its completion is
pushed automatically, and `terminal_output`/`terminal_input` don't apply to it), or
`run_in_background: "interactive"` (tracked and long-running, readable and writable via those two
tools).

Anything not backgrounded runs **synchronously with a timeout** — 120 seconds by default, or set
`timeout` (whole seconds, up to a 600s ceiling; a larger value is rejected with a pointer to
`run_in_background`). If the command doesn't finish in time it is **killed and an error is returned**
with whatever output it produced — it is **not** moved to the background. The model sizes `timeout`
to the command; genuinely long-running or must-outlive-the-session work is what the background/detached
modes are for. The one exception is human-initiated: a synchronous command actually runs as a hidden
background process under the hood, so a person can **promote** a still-running one instead of letting
the timeout kill it — in the TUI, `Ctrl+B`; in the Web UI, a button. There's no promote affordance in
IM — only the timeout applies there.

Inside a **sub-agent** even that manual promote is off: every `terminal` call runs synchronously (a
`run_in_background` or `detached` request is ignored), a timed-out command is killed with an error,
and the command isn't promotable (`Ctrl+B` / the button can't target it). A sub-agent returns within
the single turn that spawned it, so it has no later turn in which to collect a backgrounded process's
output — and letting it background one would leak the completion notice into the parent conversation,
unattributed. A genuinely long-running command belongs in the parent, not a sub-agent.

Output is capped at 1MiB of combined stdout+stderr per background process, oldest bytes trimmed
first; there's no cap on how many background processes can run at once, and all tracked ones (not
`detached`) are killed when the host process shuts down.

## Web

| Tool | Purpose |
|---|---|
| `web_fetch` | fetch and read a URL |
| `web_search` | search the web |
| `browser` | drive a real Chrome tab over CDP — see [Browser automation](/docs/guides/browser-automation/) |

With `DEEPSEEK_API_KEY` set, a `web_fetch` whose direct GET fails with an HTTP error — anti-bot
403 walls, hotlink 404s, 5xx — is retried through [DeepSeek's Fetch API](https://api-docs.deepseek.com/guides/search/),
which returns the page as Markdown ($0.75/1000 fetches; failed and empty pages are free). The retry
is skipped when `clean=false` (the API returns Markdown only, so it cannot answer a request for raw
markup) and for loopback, private-LAN and link-local URLs, which are never handed to a third party.
The result says so in its first line when the retry is what answered.

`web_search` works with no configuration by scraping DuckDuckGo and Bing HTML, but those results are
markedly worse than a real search index. Setting any one of these env vars switches it to a proper
API — the first one present wins:

| Env var | Backend | Free allowance |
|---|---|---|
| `DEEPSEEK_API_KEY` | [DeepSeek](https://platform.deepseek.com/) | none — $0.75/1000 searches, empty results free |
| `BRAVE_SEARCH_API_KEY` | [Brave Search](https://brave.com/search/api/) | 1000 searches/month |
| `TAVILY_API_KEY` | [Tavily](https://www.tavily.com/) | 1000 searches/month |
| `SERPER_API_KEY` | [Serper](https://serper.dev/) | 2500 one-off, then ~$1/1000 |
| `KEENABLE_API_KEY` | [Keenable](https://keenable.ai/) | 100,000 requests/month per organization, then $4/1000 ([pricing](https://docs.keenable.ai/pricing)) |

Any of the free tiers covers ordinary single-user use. `octo doctor` reports which backend is configured,
and each result card names the backend that actually answered — a card marked `scraped` means the
cascade fell through to HTML scraping, either because no key is set or because the keyed backend
errored, hit its quota, or returned nothing.

### DeepSeek server-side search

DeepSeek also offers a **server-side** search tool: the model service itself runs the search and the
answer arrives with citations, instead of octo calling a search API and feeding results back. It is
free (only model tokens are billed) and can run multi-step "deep search" — searching, opening pages,
and finding text within them — inside a single request.

To enable it, set `server_web_search: true` on a DeepSeek endpoint in `config.yml`, or toggle it in the
endpoint editor (Settings → Endpoints). It takes effect only when all of these hold:

- the endpoint's provider is `deepseek`;
- the base URL points at the official host `api.deepseek.com` (or is empty, i.e. the vendor default);
- the wire protocol is OpenAI chat-completions (the vendor default);
- the model is `deepseek-flash`.

A relay or self-hosted gateway is deliberately refused: gateways routinely drop the private extension
field this feature relies on, and the failure would be a hard 400 mid-conversation. `octo doctor`
reports an endpoint whose flag is set but cannot take effect.

While it is on, the local `web_search` tool is not offered to the model — one search path, not two.
`web_fetch` stays as-is. Server-side search results are not persisted into the conversation; they are
shown as live step cards in the Web UI and as status lines in the TUI.

## Agents & orchestration

| Tool | Purpose |
|---|---|
| `sub_agent` | spawn a sub-agent (inline or in the background — octo picks, not the model) |
| `sub_agent_send` / `sub_agent_status` / `sub_agent_kill` | follow up with, poll, or stop a sub-agent |
| `workflow` | run a deterministic multi-agent orchestration script |
| `workflow_status` / `workflow_kill` | check on or stop a background workflow run (completion is pushed automatically — no polling) |
| `workflow_save` | persist a script as a named, reusable workflow |
| `task_create` / `task_update` / `task_list` | track discrete steps of a larger piece of work |
| `schedule_wakeup` | ask to be resumed after a delay (used by [`/loop`](/docs/guides/loop/)-style recurring work) |

## Goals

| Tool | Purpose |
|---|---|
| `get_goal` / `create_goal` / `update_goal` | read, start, or revise the session's standing objective — see [Goals](/docs/guides/goals/) |

## Skills & MCP

| Tool | Purpose |
|---|---|
| `skill` | load one skill's full instructions on demand |
| `mcp_describe` / `mcp_call` | Tool Search bridge for deferred MCP schemas — see [Connect MCP servers](/docs/guides/connect-mcp-servers/) |
| `memory_recall` | query the configured external [memory backend](/docs/guides/memory-backends/); only present when one is configured |

Every connected MCP server's own tools also appear directly as `mcp__<server>__<tool>` when Tool
Search is off (or hasn't activated).

## Interaction & misc

| Tool | Purpose |
|---|---|
| `ask_user_question` | ask the user a clarifying question mid-turn |
| `send_message` | proactively push text to an IM chat that is **not** the current conversation (a normal reply already covers the current one) |
| `send_file` | send a local file over IM — defaults to the current chat; pass `platform`+`chat_id` to target a different one |
| `show_artifact` | display a built HTML/Markdown/image file in the Web UI's artifact panel |
| `restart_server` | request a server [restart](/docs/guides/self-host/#restarting) (e.g. after a config change); always `ask`-class, never allow-listable. Not available in the desktop build, where the server runs in-process with no supervisor — channel config is applied via hot-reload instead. |

Next: see how tool calls are gated in [The agent loop](/docs/concepts/agent-loop/).
