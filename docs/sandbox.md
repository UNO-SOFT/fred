# The sandbox model

## Two layers

1. **`os.Root` containment (Go layer).** File tools (`read`, `write`, `edit`,
   `list`, `grep`, `glob`, skills) open every path through an `os.Root` built
   from the configured read/write roots. Absolute paths and `..` traversal
   that would escape the roots are rejected by Go itself, before any system
   call.
2. **Landlock (kernel layer).** Every tool call — including `bash`,
   `web_search`, `http_fetch` and every MCP server — runs in a freshly
   spawned child process that applies a Landlock policy **to itself, before
   doing anything**, and then performs the operation. The policy gates file
   read/write, binary execution, and (where the kernel ABI allows) TCP
   connections to allowed ports.

Landlock is a second, independent layer: even if a program escapes the Go
`os.Root` boundary (e.g. via a syscall it makes itself), the kernel denies
the access. And the TUI parent process is never restricted — only the
short-lived children are.

## The child model

```
fred (parent, unrestricted)
  └─ tool call: fred __sandbox-run <policy> <action>   (hidden subcommand)
       ├─ apply Landlock policy to self  (go-landlock, V4)
       ├─ perform the action:
       │    • file op    (via os.Root)
       │    • exec       (syscall.Exec; exit code + capped output is the data)
       │    • http       (dial pre-resolved IPs, allowed port only)
       └─ exit; parent reads the result
```

Why a child per call instead of one sandboxed process: Landlock restrictions
are **per-thread and sticky** — once applied, they cannot be relaxed, and
every new thread inherits them. A dedicated child per call gives every call
its own, minimal policy and a clean process boundary; the parent stays
free to do normal work (rendering, provider calls, config, MCP discovery).

Landlock specifics (go-landlock v0.11.2, policy V4):

- Landlock resolves a path to its **target inode** before the permission
  check. On NixOS-family systems binaries live under `/nix/store` and are
  reached through symlinks from `$PATH`; the store root is therefore granted
  automatically when it exists (no-op elsewhere).
- **ABI gate:** TCP port allowlists need ABI ≥ 2 (classic network rules);
  fred targets V4, which file+exec+TCP cover. **UDP is not grantable before
  ABI 10**, so a sandboxed child cannot do DNS lookups.
- If Landlock is unavailable (old kernel, seccomp, non-Linux) or cannot be
  applied, the tool call **fails** — fred never falls back to unsandboxed
  execution. The only bypass is the explicit `--insecure` /
  `[sandbox] insecure = true` opt-in, which is a development escape hatch.

## Network tools

Because the child cannot run UDP (DNS), the network path is split:

1. The **parent** resolves the hostname (via `net.DefaultResolver` with the
   call's context) — it is unrestricted.
2. The **child** receives the resolved IPs and may only dial those
   addresses on the allowed TCP port (for the built-in web tools, the port
   of the target URL). `http_fetch` follows **no** redirects: a 3xx and its
   location are returned as data.
3. The child's response (status, selected headers, body) is returned as one
   JSON line; body is capped (`[web] fetch_max_bytes`, default 1 MiB).

`web_search` uses the keyless DuckDuckGo Instant Answer endpoint; non-2xx or
unparseable answers come back as data (status + body), never as a tool error.

## `bash`

- Runs `sh -c <command>` inside the sandbox; the command's **exit code and
  output are data**, not an error (the model sees `exit code: N` plus
  stdout/stderr sections). An unresolvable inner command is exit 127 — data.
- The write surface is `write_roots` only; `/tmp` is **not** granted by
  default.
- Env: only `KEY=VALUE` overrides listed in the tool input are validated and
  passed through; a relative working `dir` is validated against the roots.
- `context.WithTimeout` (default 120s) kills the child on expiry; captured
  stdout/stderr is capped at 16 MiB with a truncation marker.
- Sandbox-level failures (exec failure, policy failure) are signalled with a
  `FRED_SANDBOX_ERR:` marker on stderr and surface as real errors, distinct
  from a command that merely exited non-zero.

## Cancellation and context

Every run is bound to a `context.Context` (via `exec.CommandContext`); if the
user interrupts (EOF/pipe close/`/exit`), the in-flight child is killed and
the error reported as an abort, not as an exit-code result.

## What this buys you

- **Fail-closed by default:** no Landlock → no tool run; no approver →
  gated tools denied; no key → provider calls fail.
- **Minimal per-call grant:** each child gets exactly the roots, ports, and
  exec set its action needs.
- **Auditable surface:** the capability surface is the built-in tools,
  markdown skills, and configured MCP servers — nothing is loaded
  dynamically, and every one of them passes the same human + sandbox gates.
