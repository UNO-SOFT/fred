# fred

A sandboxed terminal coding agent, written in Go.

fred is a chat loop over an LLM endpoint (OpenAI-compatible or Anthropic) where
**every tool call passes a Landlock entry point**: each call runs in a freshly
spawned sandboxed child of the same binary, file access is contained by
`os.Root`, and tools that change state or leave the machine require a human
approval. There is **no plugin system**: the entire capability surface is the
built-in tools, markdown skills, and MCP stdio servers — and all of it passes
the same two gates (human + sandbox).

```
you ──> fred (TUI / one-shot)
           │
           ▼
        agent loop ──> LLM provider (OpenAI / Anthropic, local or remote)
           │
           ▼  tool call
        ┌───┴─────────────────────────────────────────────┐
        │ 1. human gate   (gated tools: ask, or deny)      │
        │ 2. sandbox gate (fresh child, Landlock applied)  │
        │ 3. os.Root      (file paths contained)           │
        └───┬─────────────────────────────────────────────┘
            ▼
        tool result ──> back to the model ──> ... final answer
```

## Why

- **Containment by default.** The model can run tools, but each tool runs in a
  child process that has applied Landlock restrictions to itself before doing
  anything. If Landlock is unavailable or cannot be enforced, the call fails —
  fred never runs a tool unsandboxed.
- **A human in the loop.** `write`, `edit`, `bash`, `web_search`,
  `http_fetch` and all MCP tools are gated: they pause and ask. Read-only
  tools (`read`, `list`, `grep`, `glob`, `list_skills`, `load_skill`) do not.
  Denials can carry a note that is forwarded to the model as
  `<tool_call_denied_with_instructions>`.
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

Built-in tools (all sandboxed; `[gated]` = requires human approval):

| Tool | Gated | Purpose |
|------|-------|---------|
| `read` | | read a file (relative paths, contained) |
| `write` | `[gated]` | write/create a file |
| `edit` | `[gated]` | replace an exact substring in a file |
| `list` | | list a directory |
| `grep` | | search lines by regex (recursive) |
| `glob` | | find files by glob pattern |
| `bash` | `[gated]` | run `sh -c` in the sandbox; exit code is data |
| `web_search` | `[gated]` | web search (keyless DuckDuckGo Instant Answer API) |
| `http_fetch` | `[gated]` | fetch an HTTP(S) URL; redirects returned as data |
| `list_skills` | | list available markdown skills |
| `load_skill` | | load a skill by name as instructions |

MCP stdio servers add tools namespaced as `mcp_<server>_<tool>` (gated by
default). See [docs/mcp.md](docs/mcp.md).

Skills are markdown files (e.g. `.fred/skills/release-notes.md`); the model can
discover and load them with `list_skills` / `load_skill`.

## Commands (interactive mode)

`/help` `/tools` `/model [name]` `/provider [name]` `/sessions` `/resume <id>` `/clear` `/exit`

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

In interactive mode you can also start a line with `!` to run a command
directly in your shell (e.g. `!git diff`). The command runs in your own
terminal — it does **not** go to the model, does **not** pass the approval
gate, and is **not** sandboxed or recorded in the session. It is an escape
hatch for quick shell access, not a way to bypass fred's safety model.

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
internal/agent/        the tool loop, approval gate, system prompt, registry build
internal/config/       TOML config: load, merge, validate, resolve
internal/mcp/          MCP stdio client (official go-sdk) over the sandbox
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
