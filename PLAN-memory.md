# Plan: make fred's memory evolve through use, and inject it

Source of inspiration: lemma (see `lemma-analysis.md`). We take its *arithmetic*
(confidence, decay, injection ranking, three-layer payload) and drop its
*architecture* (SQLite, MCP `tools/list` hack, per-request full table scans).

## Why not SQLite (revisited)

`internal/memory` stays JSON-on-disk:
- project memory lives in `<cwd>/.fred/memory.json` and must stay diffable and
  reviewable in git; a binary DB in the repo is the wrong artifact;
- `memory.NewStore(projectRoot)` is called with the *project root* so that
  worktree sessions share it — one shared DB file across worktrees means
  concurrent writers and WAL files in the source tree;
- fragment counts are in the hundreds, not millions: full read + full save is
  microseconds.

What SQLite would actually buy (FTS5, incremental writes) is not the bottleneck.
The bottleneck is that memory *never changes* after being written and is *never
shown to the model without an explicit tool call*.

## Decisions

1. **Inject into the system prompt, not into tool descriptions.** fred owns the
   prompt (`internal/agent/prompt.go`) and regenerates it per request, so this is
   strictly better than lemma's `memory_read` description suffix. No MCP involved.
2. **Confidence is a float, but the model only ever sees a band** (`high`/`medium`/`low`).
3. **Decay is lazy and time-based**, not a startup sweep: lemma's linear model
   subtracts a flat amount per *run*, so a server restarted daily decays 30x
   faster than one restarted monthly. We decay from `LastAccessed` to `now` and
   persist the result, so the rate is wall-clock correct and there is no timer.
4. **Impressions are tracked separately from uses.** Lemma's hole: injected
   memories are seen for free every turn but do not count as use, so
   "seen but unused" fragments age forever while eating budget. We record
   `Impressions` and let them decay confidence slowly — a discounted signal,
   never conflated with a real read.
5. **Token estimate: reuse `agent.estimateTokens`** (1 token / 4 ASCII chars,
   1 token / non-ASCII rune) rather than lemma's `len/3.5`, so the injected
   block is counted consistently by `contextTokens`.
6. **Old files keep working.** New fields get JSON tags and `omitempty`; a file
   without them decodes to confidence 0, which we then floor to the default.

## Ordered steps

1. `internal/memory/scoring.go` — the arithmetic, in one place:
   - `DefaultConfidence = 0.5`, clamps, `BoostAccess = 0.015`, `Penalty = 0.02`,
     `PracticeSuccess/Failure = 0.02/0.03`, `ImpressionPenalty`, `DecayRate`,
     half-lives per type.
   - `InjectionScore(f, now) = Confidence*0.7 + max(0, 1-age/180d)*0.3`
   - `Quality(f, now)` — the composite lemma uses for "stale?" hints.
   - `ConfidenceBand`, `AgeLabel`, `EstimateTokens`.
   - `DropRedundant(fs, threshold)` — greedy token-overlap dedup.
2. `Fragment` grows `Confidence`, `Accessed`, `Impressions`, `LastAccessed`,
   `DecayedAt` — all JSON-tagged, `omitempty` where sensible.
3. `Search` ranks by `relevance*InjectionScore` (query still decides *what*
   matches, confidence decides *what wins*); `List` ranks by `InjectionScore`.
4. `Practice` bumps confidence by outcome and opens an access window; new
   `Feedback(scope, id, useful bool)` for an explicit yes/no on a fragment.
5. `Decay(now)` — lazy per fragment: elapsed time since `max(LastAccessed,
   DecayedAt, Created)`; linear floor or Ebbinghaus `0.5^(days/halfLife)`;
   impressions subtract; persist `DecayedAt`. Idempotent, no timer, no lock.
6. `Inject(cfg) string` — the three layers:
   - full content (XML-tagged `<memory id confidence age scope type>`),
   - one-line index,
   - guides with usage record.
   Budgets enforced greedily with a hard `break`, never mid-entry.
7. `config.MemoryConfig` + `[memory]` TOML table, defaulted in `applyDefaults`.
8. `agent`: append the injected block to the system prompt (skipped for
   subagents with no memory store) and count it in `contextTokens`.
9. `tools/builtin`: `memory_feedback` tool; nudge `memory_search`'s description.
10. Tests: scoring formulas, decay idempotence + shielding, injection budgets,
    redundancy filter, JSON back-compat with a pre-existing memory file.
11. Docs: README "Memory" section, `docs/configuration.md` `[memory]` table.

## Status: implemented

Steps 1-11 are done. Files:

- new `internal/memory/scoring.go` — every constant and formula in one place.
- new `internal/memory/inject.go` — `InjectConfig`, `InjectDefaults`, `Inject`.
- new `internal/memory/evolve_test.go`, `internal/agent/prompt_memory_test.go`.
- `internal/memory/memory.go` — Fragment evolution fields, lazy decay on read,
  `Access`/`Feedback`/`Practice` through one `evolve` helper, ranking by
  `InjectionScore`.
- `internal/config/config.go` — `[memory]` table + defaults + validation.
- `internal/agent/prompt.go` — `SystemPromptWithMemory`; `agent.prompt()` is
  what `messages()` and `contextTokens()` now use, so the block is counted.
- `internal/tools/builtin/memory.go` — `memory_feedback`; search/read record a
  use; `builtin.go` registers the tool (20 built-ins).

### Two findings worth keeping

1. **lemma's redundancy threshold does not survive contact with a real
   corpus.** At `0.6` over the whole fragment text, eight unrelated fred notes
   about different subsystems collapsed into *one* fragment (measured, not
   guessed) — because the overlap is taken over the smaller word set and
   domain vocabulary is shared. fred uses `0.9`; the test asserts that unrelated
   notes survive.
2. **lemma's half-lives are far too aggressive for hand-written memory.** A
   `warning` with a 30-day half-life is gone in three months. fred uses
   180-720 days by type, and nothing is ever deleted automatically: a wrong
   fragment should be corrected with `memory_feedback`, not eroded by time.

### Deliberately not done

- **Impression counting is implemented but off by default**
  (`InjectConfig.CountImpressions`). Recording it costs a corpus rewrite per
  turn; the mechanism is there for a caller that injects at a bounded rate.
- **No SQLite.** See "Why not SQLite" above.
- `Store.InjectionConfig()` (build the config from `config.Resolved`) would
  remove the field-by-field mapping in `SystemPromptWithMemory`; left out to
  avoid an extra indirection for one call site.