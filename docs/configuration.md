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

## `[approval]`

| Key | Default | Meaning |
|-----|---------|---------|
| `noninteractive` | `"deny"` | how gated tools are handled when no human is available (`"deny"` or `"approve"`) |

Applies to `-p` one-shot mode and to non-TTY stdin. Interactive TTY sessions
always ask. `--approve-all` / `--deny-all` on the command line override the
config.

## `[sandbox]`

| Key | Default | Meaning |
|-----|---------|---------|
| `read_roots` | `[cwd]` | directories the sandbox may read |
| `write_roots` | `[cwd]` | directories the sandbox may write (bash's only write surface) |
| `exec_roots` | system dirs + `$PATH` | extra directories from which `bash` may execute binaries |
| `runtime_read_roots` | – | extra read-only runtime dirs (locale, CA bundles, …) |
| `insecure` | `false` | **disable Landlock enforcement — development only, never use for real work** |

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
| `gate` | unset = **gated** | `gate = false` lets the server's tools run without asking |

See [mcp.md](mcp.md) for the lifecycle model.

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

[approval]
noninteractive = "deny"   # fail-closed for -p / piped sessions

[web]
search_max_results = 5

[[mcp_servers]]
name    = "docs"
command = "/usr/local/bin/docs-mcp"
gate    = false           # read-only reference tools, no asking
```
