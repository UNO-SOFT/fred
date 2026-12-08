# fred

A sandboxed terminal coding agent, written in Go.

fred is a chat loop over an LLM endpoint (OpenAI-compatible or Anthropic) where
**every tool call passes a Landlock entry point**: each call runs in a freshly
spawned sandboxed child of the same binary and file access is contained by
`os.Root`. There is **no plugin system**: the entire capability surface is the
built-in tools, markdown skills, and MCP stdio servers — and all of it passes
the same sandbox.

```
you ──> fred (TUI / one-shot)
           │
           ▼
        agent loop ──> LLM provider (OpenAI / Anthropic, local or remote)
           │
           ▼  tool call
        ┌───┴─────────────────────────────────────────────┐
        │ 1. sandbox (fresh child, Landlock applied)       │
        │ 2. os.Root (file paths contained)                │
        └───┬─────────────────────────────────────────────┘
            ▼
        tool result ──> back to the model ──> ... final answer
```

## Why

- **Containment by default.** The model can run tools, but each tool runs in a
  child process that has applied Landlock restrictions to itself before doing
  anything. If Landlock is unavailable or cannot be enforced, the call fails —
  fred never runs a tool unsandboxed.
- **Local-first for sensitive codebases.** A project `.fred.toml` can pin the
  provider to a local endpoint and set `local_only = true`; fred then refuses
  to run in that directory against any non-local provider. Confidential code
  stays on the machine.
- **No plugins, no dynamic code.** The capability surface is fixed and
  inspectable: built-in tools, markdown skill files, and MCP servers you
  configure.

## Quick start

Build:

```sh
go build -o fred ./cmd/fred
```

Configure (TOML only; see [docs/configuration.md](docs/configuration.md)):

```toml
# ~/.config/fred/config.toml
[provider]
kind      = "openai"
model     = "gpt-4o-mini"
api_key   = "sk-..."          # or set api_key_env; defaults to OPENAI_API_KEY

[sandbox]
read_roots  = ["$HOME/projects/myrepo"]
write_roots = ["$HOME/projects/myrepo"]
```

Run:

```sh
fred                        # interactive TUI
fred "fix the failing test" # one-shot: run the prompt and exit
echo "prompt" | fred -p     # one-shot, prompt from stdin
```

### Local provider example

Keep a confidential codebase on a local model. Put a `.fred.toml` in the repo:

```toml
[provider]
kind       = "openai"
model      = "my-local-model.gguf"
base_url   = "http://localhost:8090/v1"
api_key    = "local"          # some local servers require a (dummy) Bearer key
max_tokens = 8192
local_only = true             # fail-closed: refuse to run here against non-local endpoints

[sandbox]
read_roots  = ["."]
write_roots = ["."]
```

`local_only = true` makes fred refuse to start in that directory unless the
resolved base URL is a local address: a `unix` socket, or a host that resolves
to loopback, private, or link-local addresses.

## Tools

Built-in tools (all sandboxed):

| Tool | Purpose |
|------|---------|
| `read` | read a file (relative paths, contained) |
| `write` | write/create a file |
| `edit` | replace an exact substring in a file |
| `list` | list a directory |
| `grep` | search lines by regex (recursive) |
| `glob` | find files by glob pattern |
| `bash` | run `sh -c` in the sandbox; exit code is data |
| `web_search` | web search (keyless DuckDuckGo Instant Answer API) |
| `http_fetch` | fetch an HTTP(S) URL; redirects returned as data |
| `list_skills` | list available markdown skills |
| `load_skill` | load a skill by name as instructions |
| `todo_write` | replace the mission's task checklist |
| `todo_read` | read the current task checklist |
| `memory_save` | store a durable fact, pattern, lesson, warning or guide |
| `memory_search` | search project and global memory |
| `memory_read` | read one fragment and its relations |
| `memory_delete` | delete an obsolete fragment |
| `memory_link` | relate two fragments (supports, contradicts, ...) |
| `memory_practice` | record that a guide was used and whether it worked |
| `memory_feedback` | record that a fragment was right or wrong |
| `task` | delegate one self-contained part of the plan to a subagent |

MCP stdio servers add tools namespaced as `mcp_<server>_<tool>`. See
[docs/mcp.md](docs/mcp.md).

Skills are markdown files (e.g. `.fred/skills/release-notes.md`); the model can
discover and load them with `list_skills` / `load_skill`.

## Commands (interactive mode)

`/help` `/tools` `/model [name]` `/provider [name]` `/sessions` `/resume <id>` `/clear` `/compact [note]` `/context` `/todo` `/memory [query]` `/exit`

`/compact` asks the model to summarize the conversation and replaces the
context with that summary, so a long session can continue without carrying
the whole transcript. Optional words after the command guide the summary
(e.g. `/compact focus on the failing test`). The session id and its files are
kept; `/clear` removes the context without summarizing it.

Compaction also happens automatically: before a turn, fred estimates the
context size and, when it exceeds 80% of the configured `context_window`
(default 128000 tokens), summarizes it first. `/context` shows the estimate
and the threshold. The estimate is approximate — fred has no tokenizer — and
`context_window = -1` disables the automatic path.

While a turn runs, the TUI prints compact progress lines: `-> tool` with a
short argument summary (a path, a command, a query — never file contents or
write payloads), `[thinking]` for provider reasoning, and `[model]` for the
model's narration before tool calls. The full tool arguments stay in the
session file, not on the terminal.

After every tool call fred also prints a `[stats]` line with the
context size and the speed of the completion that requested the tools:

```
  -> bash go test ./...
  [stats] context ~12.3k/128k (9%) · 212 tok in 4.9s = 43.3 tok/s
```

The context figure is the same estimate `/context` shows (system prompt,
messages and tool specs). The token count and the speed come from the
endpoint's `usage` block when it reports one; otherwise fred estimates the
generated tokens and marks the count with `~`. Two endpoints report tokens
differently, so the speed is an average over the whole (non-streaming) call,
not a live rate. One-shot mode (`fred -p …`) prints the same line to stderr.

On a color terminal the model's answer is rendered as Markdown: styled
headings, emphasis, inline and fenced code, lists, quotes, links and simple
tables. Rendering is dependency-free and honors `NO_COLOR`; when stdout is
piped or redirected the answer is printed as plain Markdown, so `fred -p … >
answer.md` keeps working. `/md <file>` renders a Markdown file from the
working tree in the terminal.

With `[autorouter]` enabled, each turn first asks a small model how hard the
request is (1–5). Requests below `threshold` (default 3) are answered by
`model`; harder ones go to the configured provider model. This keeps small
questions and edits cheap without sending hard work to a weak model. A failed
classification falls back to the configured model.

```toml
[autorouter]
enabled   = true
model     = "gpt-4o-mini"
threshold = 3
```

On a terminal the input line has readline-style editing: arrow keys move the
cursor / recall earlier lines, Ctrl-A/E jump to line start/end, Ctrl-K/U/W
kill text, and Ctrl-R searches the history. History is persisted in
`$XDG_STATE_HOME/fred/history` (or `~/.local/state/fred/history`), so lines
from previous runs are available too.

Multiple endpoints can be configured as `[providers.<name>]` tables; one is
marked `default = true`. In interactive mode, `/provider` lists them and
`/provider <name>` switches the active endpoint for the rest of the session
(process-local only — the config file is not modified). `--provider <name>`
selects the starting endpoint. See [docs/configuration.md](docs/configuration.md).

`/model` lists the models available from the active provider (queried from
the endpoint); `/model <name>` switches the model used by the active endpoint (same endpoint, key and base URL — only the
model in each request changes). This is process-local too: the config file is
not modified. It is the quickest way to try a different model on an endpoint
that serves several (e.g. a local gateway or proxy).

### Orchestration

For multi-step work the main agent acts as a commander: it keeps a task
checklist (`todo_write` / `todo_read`; persisted next to the session file and
shown with `/todo`) and can delegate self-contained parts of the plan through
the `task` tool. A `task` starts a subagent with its own ephemeral
conversation and the same sandboxed tools — except `task` itself (no
recursive delegation) and the todo tools (the checklist belongs to the
commander). Three roles are available:

- `planner` — produces a detailed, ordered plan without executing it;
- `worker` — executes one assigned part and reports what changed;
- `reviewer` — inspects work and reports problems without editing.

Delegation is optional; small questions and single edits are done directly.
A subagent does not see the parent conversation, so the prompt it receives
must be complete.

### Memory

fred keeps durable memory across sessions, in the spirit of
[lemma](https://github.com/xenitV1/lemma). Fragments have a type (`fact`,
`pattern`, `lesson`, `warning`, `context` or `guide`), a title, content and
optional tags. They live in two JSON files:

- project — `<cwd>/.fred/memory.json`, for facts about this repository;
- global — `$XDG_DATA_HOME/fred/memory.json` (or
  `~/.local/share/fred/memory.json`), for reusable knowledge.

The model writes them with `memory_save`, searches them with
`memory_search` before substantial work, and relates them with
`memory_link` (`supports`, `contradicts`, `supersedes`, `related_to`).
`memory_practice` tracks how often a guide helped, and `memory_feedback`
records whether a fragment turned out to be right. `/memory [query]` lists or
searches fragments from the TUI. Nothing is recorded automatically: memory
only contains what the model (or you) chose to save.

Knowledge then evolves through use. Every fragment carries a confidence:
reading it raises it, negative feedback lowers it, and a fragment that keeps
being shown but never used slowly sinks. The best-ranked fragments are injected
into the system prompt at the start of every turn (a few hundred tokens, bounded
by `[memory]`), so fred begins a session already knowing what it learned last
time — and stops offering what stopped being useful.

### Session worktrees

With `--worktree` (or `[worktree] enabled = true`) each session gets its own
git worktree on branch `fred/<session-id>`, under
`$XDG_DATA_HOME/fred/worktrees/<session-id>` by default. The worktree becomes
the working directory, so every tool and file path is isolated: parallel
sessions cannot overwrite each other's work. Project memory stays with the
main checkout and is shared by all its worktrees.

The worktree is left in place when fred exits. Merging and removing it is
deliberately left to you, either by hand:

```sh
git -C <main> merge fred/<session-id>
git -C <main> worktree remove <worktree-path>
```

or with fred's git subcommands, run from the main checkout:

```sh
fred git merge <session-id>   # merge fred/<session-id> into the current branch
fred git prune                # remove worktrees and branches that are merged
                              # or carry no commits (dirty ones are kept)
```

`/worktree` prints these paths and commands. Resuming a session
(`fred --resume <id> --worktree`) re-enters its existing worktree; if the
directory was deleted, fred refuses to start rather than silently discarding
the record.

In interactive mode you can also start a line with `!` to run a command
directly in your shell (e.g. `!git diff`). The command runs in your own
terminal — it does **not** go to the model, and is **not** sandboxed or
recorded in the session. It is an escape hatch for quick shell access, not a
way to bypass fred's safety model.

## Safety model (in one paragraph)

Every tool call spawns a new child process of the fred binary
(`fred __sandbox-run`), which applies a Landlock policy (file read/write
roots, execute roots, and — where the kernel ABI allows — TCP port allowlists)
**to itself before acting**, and then performs the operation (file op,
`sh -c`, or a pre-resolved-IP HTTP dial). File tools additionally open paths
through `os.Root`, so absolute paths and `..` traversal are rejected at the
Go layer. The child exits when the call ends; its output (capped) is the
result. Network tools have DNS pre-resolved by the parent (UDP/53 is not
grantable on Landlock ABI < 10), and the child only dials the resolved
addresses on the allowed port. See [docs/sandbox.md](docs/sandbox.md).

## Configuration

TOML only, three levels deep-merged (highest wins):

1. `--config <file>` (explicit)
2. `./.fred.toml` (project)
3. `~/.config/fred/config.toml` (or `$XDG_CONFIG_HOME/fred/config.toml`)

Full reference: [docs/configuration.md](docs/configuration.md).

## Sessions

Conversations are persisted as JSONL under
`~/.local/share/fred/sessions` (or `$XDG_DATA_HOME/fred/sessions`). Use
`/sessions` and `/resume <id>` (or `fred --resume <id>`) to switch back.
`/clear` wipes the context but keeps the session id.

## Development

```sh
gofmt -l . && go vet ./... && go test ./... && go test -race ./... && go build ./...
```

Package layout:

```
cmd/fred/              entry point (also the hidden __sandbox-run child)
internal/agent/        the tool loop, system prompt, registry build
internal/config/       TOML config: load, merge, validate, resolve
internal/mcp/          MCP stdio client (official go-sdk) over the sandbox
internal/markdown/     dependency-free ANSI Markdown renderer
internal/provider/     OpenAI + Anthropic adapters, normalized types, retry
internal/sandbox/      Landlock child model: Runner (parent) + RunChild (child)
internal/session/      JSONL session store
internal/skills/       markdown skill store
internal/tools/        Tool interface, registry, MCP tool adapter
internal/tools/builtin/ the 11 built-in tools
internal/tui/          plain-ANSI chat UI
```

## License

AGPL-3.0 (see [LICENSE](LICENSE)).
