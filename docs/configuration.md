# Configuration

fred is TOML-only. Three sources are deep-merged, highest precedence wins:

1. `--config <file>` — an explicit file (errors are fatal)
2. `./.fred.toml` — project file in the working directory
3. `~/.config/fred/config.toml` (or `$XDG_CONFIG_HOME/fred/config.toml`)

A project file only needs to set the fields it overrides. Unknown keys are
an error (typo protection).

## `[provider]`

| Key | Default | Meaning |
|-----|---------|---------|
| `kind` | `"openai"` | `"openai"` (any OpenAI-compatible endpoint) or `"anthropic"` |
| `model` | per kind | model name passed to the endpoint |
| `base_url` | per kind | endpoint URL; set a local address for local models |
| `api_key` | – | inline key; preferred over `api_key_env` when set |
| `api_key_env` | `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` | env var holding the key |
| `local_only` | `false` | fail-closed: the resolved `base_url` must be a local address |
| `max_tokens` | `8192` | request token budget |
| `context_window` | `128000` | model context size in tokens, used for automatic compaction; set to `-1` to disable |

Before each user turn fred estimates the context size (system prompt,
messages and tool specs) and, when it exceeds 80% of `context_window`,
summarizes the conversation and replaces the context with the summary.
`/compact` does the same on demand; `/context` shows the current estimate.
The estimate is approximate: fred has no endpoint tokenizer, so it assumes
about four ASCII characters (or one non-ASCII rune) per token.

`local_only = true` makes fred refuse to start in that directory unless the
base URL is local: a `unix` socket, a hostname that resolves to loopback,
private, or link-local addresses, or a hostname literally `localhost`/`127.*`/
`::1`. This is the mechanism for pinning a confidential codebase to a local
model — put a `.fred.toml` in the repo:

```toml
[provider]
kind       = "openai"
model      = "my-local-model.gguf"
base_url   = "http://localhost:8090/v1"
api_key    = "local"   # some local servers require a (dummy) Bearer key
local_only = true
```

The startup banner shows the provider source (`explicit --config`,
`project .fred.toml`, `user config`, or `default`) so you always know which
endpoint a given codebase talks to.

## `[providers.<name>]`

Several endpoints can be configured under named tables; one is marked
`default = true` (otherwise the first local or first configured table wins).
The `/provider` command in interactive mode lists them and switches between
them at runtime; `--provider <name>` selects the starting one:

`/model` with no argument queries the active endpoint (`GET /models` for
OpenAI-compatible endpoints, `GET /v1/models` for Anthropic) and lists the
available models, marking the one currently in use. If the endpoint does not
support model listing, the active model and endpoint details are shown with
the error. `/model <name>` switches the model used by the active endpoint
without changing its kind, base URL, or API key. This is handy when one
endpoint serves several models (a local gateway, an LLM proxy, a compatible
server). Like `/provider`, it is process-local: the config file is not
modified.

```toml
[providers.local]
kind      = "openai"
model     = "llama3"
base_url  = "http://localhost:11434/v1"

[providers.cloud]
kind      = "openai"
model     = "gpt-4o-mini"
base_url  = "https://api.openai.com/v1"
api_key_env = "OPENAI_API_KEY"
default   = true
```

`/provider <name>` only changes the running process: it never rewrites the
config file. Each provider resolves its own API key (inline, `api_key_env`,
or `api_key_command`), and `local_only` is checked per provider at load time.

The legacy single `[provider]` table is still accepted as an alias for
`[providers.default]`; the two forms must not be mixed in one config.

## `[sandbox]`

| Key | Default | Meaning |
|-----|---------|---------|
| `read_roots` | `[cwd]` | directories the sandbox may read |
| `write_roots` | `[cwd]` | directories the sandbox may write (bash's only write surface) |
| `exec_roots` | system dirs + `$PATH` | extra directories from which `bash` may execute binaries |
| `runtime_read_roots` | – | extra read-only runtime dirs (locale, CA bundles, …) |

Relative roots resolve against the working directory. Directories on `$PATH`
are always granted execute+read, and on NixOS-family systems `/nix/store` is
granted automatically (binaries there are reached through symlinks from PATH,
and Landlock resolves to the target inode).

## `[bash]`

| Key | Default | Meaning |
|-----|---------|---------|
| `timeout` | `"120s"` | per-command deadline; the child is killed on expiry |
| `max_output` | `1 MiB` | captured stdout+stderr cap (a truncation marker is appended) |

## `[web]`

| Key | Default | Meaning |
|-----|---------|---------|
| `fetch_max_bytes` | `1 MiB` | body cap for `http_fetch` |
| `fetch_timeout` | `"30s"` | dial+read deadline for `http_fetch` |
| `search_max_results` | `5` | result cap for `web_search` |

## `[skills]`

| Key | Default | Meaning |
|-----|---------|---------|
| `dirs` | project `.fred/skills` + user config `skills/` | skill directories (first match of a name wins; a missing dir is not an error) |

Skills are markdown files named `[a-z0-9_-].md`; the model discovers them via
`list_skills` / `load_skill`.

## `[[mcp_servers]]`

| Key | Default | Meaning |
|-----|---------|---------|
| `name` | required | namespace prefix: tools appear as `mcp_<name>_<tool>` |
| `command` | required | server executable |
| `args` | `[]` | server arguments |
| `env` | `{}` | environment for the server process |
| `read_roots` | the sandbox `read_roots` | server read roots |
| `write_roots` | the sandbox `write_roots` | server write roots |
| `tcp_ports` | `[]` | TCP ports the server may use |

See [mcp.md](mcp.md) for the lifecycle model.

## `[autorouter]`

| Key | Default | Meaning |
|-----|---------|---------|
| `enabled` | `false` | rank each request and pick the model per turn |
| `model` | – | small model used for ranking and for easy requests (required when enabled) |
| `threshold` | `3` | difficulty (1–5) at or above which the configured provider model is used |

When enabled, each user turn first sends a short classification request to
`autorouter.model` on the active endpoint. The reply is read as a digit 1–5
(1 = trivial, 5 = very hard). Requests below `threshold` are answered by the
small model; requests at or above it use the provider's configured `model`.
A failed classification is reported as an `[error]` event and the turn falls
back to the configured model, so routing never blocks work.

## `[worktree]`

| Key | Default | Meaning |
|-----|---------|---------|
| `enabled` | `false` | run every session in its own git worktree |
| `dir` | `.fred/worktrees` | parent directory for session worktrees |

When enabled (or with `--worktree`), fred creates a worktree on branch
`fred/<session-id>` from the repository's `HEAD`, changes into it, and runs
the whole session there. Tools and file paths are isolated from the main
checkout, so parallel sessions cannot collide. Project memory
(`<cwd>/.fred/memory.json`) stays with the main checkout. fred never merges
or removes the worktree on its own; `/worktree` prints the paths and the
merge/remove commands, and `fred git merge <session-id>` / `fred git prune`
do the merge and the cleanup for you.

## `[memory]`

| Key | Default | Meaning |
|-----|---------|---------|
| `decay` | `"linear"` | how unaccessed fragments age: `linear` (−0.002/day) or `ebbinghaus` (per-type half-life) |
| `full_tokens` | `800` | token budget for the fragments injected in full |
| `summary_tokens` | `300` | token budget for the one-line index |
| `guide_tokens` | `300` | token budget for the guide layer |
| `full_count` | `8` | cap on full entries, independent of the budget |
| `summary_count` | `20` | cap on index entries |
| `guide_count` | `6` | cap on guides |

Fragments are stored in two JSON files:

| Scope | Path |
|-------|------|
| project | `<cwd>/.fred/memory.json` |
| global | `$XDG_DATA_HOME/fred/memory.json` (or `~/.local/share/fred/memory.json`) |

Both directories are created on the first write. The model manages the files
through `memory_save`, `memory_search`, `memory_read`, `memory_delete`,
`memory_link`, `memory_practice` and `memory_feedback`; `/memory [query]` in
the TUI lists or searches them.

Every turn, the best-ranked fragments are injected into the system prompt (up
to the budgets above) — the model starts the session already knowing them.
Ranking is `confidence × 0.7 + recency × 0.3`, so what you read rises and what
is ignored sinks:

- reading a fragment (`memory_search`, `memory_read`) raises its confidence by
  0.015 and restarts its decay clock;
- `memory_feedback` with `useful = false` lowers it by 0.02, and a failed
  `memory_practice` by 0.03;
- a fragment that is injected repeatedly but never read slowly loses ground
  (0.002 per ten impressions), so stale knowledge stops crowding out fresh
  knowledge instead of living forever;
- nothing is ever deleted automatically. A fragment that is genuinely wrong
  should be corrected with `memory_feedback` or removed with `memory_delete`.

Decay is lazy: it is applied when memory is read, from the wall-clock time
since the fragment was last touched, so restarting fred often does not make
memory rot faster.

## Full example

```toml
# ~/.config/fred/config.toml
[provider]
kind      = "openai"
model     = "gpt-4o-mini"
api_key   = "sk-..."

[sandbox]
read_roots  = ["$HOME/projects"]
write_roots = ["$HOME/projects"]

[web]
search_max_results = 5

[memory]
decay         = "ebbinghaus"
full_tokens   = 800
summary_count = 20

[[mcp_servers]]
name    = "docs"
command = "/usr/local/bin/docs-mcp"
```
