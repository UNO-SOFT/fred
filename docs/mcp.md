# MCP (Model Context Protocol) servers

fred speaks MCP over **stdio** using the official Go SDK
(`github.com/modelcontextprotocol/go-sdk`, v1.9.0). Configured servers add
tools to the same registry as the built-ins — and pass the same two gates
(human approval + sandbox) exactly like everything else. There is no other
way to extend fred; there is no plugin system.

## Configuration

```toml
[[mcp_servers]]
name    = "docs"
command = "/usr/local/bin/docs-mcp"
args    = ["--verbose"]
env     = { API_TOKEN = "..." }
read_roots  = ["/data/docs"]      # defaults to the sandbox read_roots
write_roots = ["/data/docs"]      # defaults to the sandbox write_roots
tcp_ports   = [443]               # TCP ports the server may use (default: none)
gate        = false               # optional; unset = tools are gated (ask a human)
```

Server names and tool names are sanitized to `[a-z0-9_-]`, and tools appear
in the model's tool list as **`mcp_<server>_<tool>`**.

## Lifecycle: one fresh sandboxed server per call

Every tool call (and every tool-listing) spawns a **new** server process as
a sandboxed child (`fred __sandbox-run`): Landlock policy applied, the
configured `command` executed with `args` and `env`, the SDK handshake
performed (`server/discover`, falling back to the legacy `initialize` on
`-32601`), the call executed, and the process torn down.

The deliberate trade-off:

- **Pro:** every MCP tool call is subject to the same per-call Landlock
  policy, output caps, timeouts and human gate as a built-in tool. A server
  cannot hold a long-lived, over-privileged process.
- **Con:** MCP servers that keep **state across calls** (open connections,
  caches, conversation sessions) are **not supported** — each invocation is
  independent. Write stateless servers, or treat each call as a new session.

Startup behaviour: if a server's `tools/list` fails, fred prints a **warning**
on the TUI (and in the one-shot preamble) and continues without that server's
tools — one broken server never blocks the rest. A server that dies
mid-call surfaces to the model as a tool error with the captured stderr.

## Gating

MCP tools are **gated by default** (`gate` unset → a human is asked, with the
call's arguments shown, and a denial may carry a note forwarded to the model).
Set `gate = false` for read-only/reference servers you trust to run without
asking; `gate = true` is the explicit form of the default.

## Output

A tool's text output is capped at **256 KiB** (`[fred: mcp tool output
truncated]` marker) so a chatty server cannot flood the model's context.

## Notes for server authors

- stdio servers must **flush stdout after every JSON-RPC message**. The SDK
  client reads line-oriented; a server that buffers stdout until exit
  deadlocks the handshake.
- stderr is free for logging (fred captures it for failure reports); stdout
  is the protocol channel only.
