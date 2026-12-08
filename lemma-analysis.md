# Lemma (xenitV1/lemma) — mechanism analysis

Source read via `http_fetch` from `https://raw.githubusercontent.com/xenitV1/lemma/main/...`
(files consulted: `src/intelligence/scoring.ts`, `src/db/schema.ts`, `src/db/memory-store.ts`,
`src/memory/core.ts`, `src/memory/config.ts`, `src/memory/recall-explanation.ts`,
`src/intelligence/proactive.ts`, `src/intelligence/consistency.ts`,
`src/server/index.ts`, `src/server/system-prompt.ts`, `src/server/prompt-content.ts`,
`src/server/handlers.ts`, `src/guides/core.ts`, `src/sessions/core.ts`,
`src/sessions/virtual.ts`, `docs/development/DEVELOPMENT.md`,
`tests/server/memory-injection.test.ts`, `tests/memory/injection-ranking.test.ts`).

---

# Q1 — "Knowledge evolves through use": confidence / decay mechanics

## 1.1 Columns that hold the state

All in `memories` (`src/db/schema.ts`, SCHEMA_V1 + additive migrations V3–V8):

| Column | Meaning | Notes |
|---|---|---|
| `confidence REAL DEFAULT 0.5 NOT NULL` | the single trust scalar | `CHECK (confidence >= 0 AND confidence <= 1)`, indexed (`idx_memories_confidence`) |
| `access_count INTEGER DEFAULT 0` | **lifetime** access counter | read by scoring/analytics; decay never touches it |
| `access_window INTEGER DEFAULT 0` (V4) | **decay-window** counter | added because decay used to zero `access_count`; seeded `= access_count` on upgrade |
| `last_accessed_at TEXT` | last access timestamp | also used as the eviction tie-breaker |
| `negative_hits INTEGER DEFAULT 0` | recall-time negative hits | distinct from feedback |
| `positive_feedback / negative_feedback INTEGER DEFAULT 0` | explicit `memory_feedback` counts | |
| `quality_score REAL` | composite quality in [0,1] | was dormant since v1; now populated on every touch |
| `refinement_count INTEGER DEFAULT 0` | maturity signal for scoring | |
| `distill_candidate INTEGER DEFAULT 0` | guide-promotion flag | set for `type IN ('pattern','lesson')` at add time |
| `invalidated_at TEXT` (V5) | logical invalidation | `NULL` = live; a timestamp hides it from recall |
| `created_at` | used as the *recency* input to injection ranking (not `last_accessed_at`) | |

Guides (`guides` table) carry a completely separate counter set:
`usage_count`, `success_count`, `failure_count`, `last_used_at`, `deprecated`,
`superseded_by`, plus side tables `guide_learnings`, `guide_contexts`,
`guide_memory_links`, and `session_guide_usage`.

## 1.2 Boost / penalty formulas (exact constants)

`src/memory/core.ts` — `boostOnAccess()` (the read path):

```ts
export function boostOnAccess(fragment, context = null) {
  const boosted = { ...fragment };
  boosted.confidence = Math.min(1.0, boosted.confidence + 0.015);  // +0.015, clamped at 1.0
  boosted.accessed++;
  boosted.lastAccessed = new Date().toISOString();
  ...
  boosted.quality_score = calculateQualityScore(boosted);
  store.updateMemory(db, fragment.id, { confidence, context_tags, access_count, quality_score });
  // decay window bump, separate from lifetime access_count (SCHEMA_V4)
  db.prepare(`UPDATE memories SET access_window = access_window + 1 WHERE legacy_id = ?`).run(fragment.id);
}
```

So: **+0.015 per access, hard clamp at 1.0**, `access_count++`, `access_window++`,
`last_accessed_at = now`, `context` string appended to `context_tags` (lowercased, deduped),
and `quality_score` recomputed. No EWMA anywhere.

`recordNegativeHit()` — the negative path:

```ts
confidence: Math.max(0, fragment.confidence - 0.02),   // −0.02, clamp at 0
negativeHits: (fragment.negativeHits || 0) + 1,
lastAccessed: new Date().toISOString(),
// SQL: confidence=?, negative_hits=negative_hits+1, quality_score=?, last_accessed_at=now
```

Other confidence deltas found in the codebase:

| Trigger | Delta | Where |
|---|---|---|
| `memory_feedback useful=true` | `boostOnAccess` (+0.015) **and** `positive_feedback += 1` | `handleMemoryFeedback` |
| `memory_feedback useful=false` | `recordNegativeHit` (−0.02) **and** `negative_feedback += 1` | `handleMemoryFeedback` |
| `session_start` preload (top-3 matches) | `store.boostConfidence(db, row.id, 0.02)` → `confidence = MIN(1.0, confidence + 0.02)`, `access_count+1`, `access_window+1` | `handleSessionStart` |
| `memory_add` conflict, loser with `overlap_score >= 0.7` | `confidence = MAX(0, confidence - 0.1)` | `handleMemoryAdd` |
| `memory_forget consolidate=true` | `confidence = MIN(confidence, 0.05)` (archive, not delete) | `handleMemoryForget` |
| `memory_merge consolidate=true` | sources get `confidence = MIN(confidence, 0.1)` + a `supersedes` relation | `store.mergeMemories` |
| one-time migration at startup | `confidence = MAX(confidence, 0.3)` | `migrateConfidenceFloor()` |
| `session_attempts` (separate table) | `boostAttempt(...,0.02)` on accept, `penalizeAttempt(...,0.02)` on dismiss, `ATTEMPT_DECAY_RATE = 0.002` flat on every `session_start` | `src/sessions/core.ts` |

`store.boostConfidence` (SQL-level, used by session_start):

```sql
UPDATE memories SET confidence = MIN(1.0, confidence + ?),
       access_count = access_count + 1,
       access_window = access_window + 1,
       last_accessed_at = datetime('now'),
       updated_at = datetime('now')
WHERE id = ?
```

## 1.3 Decay: exists, is a background sweep, NOT applied at read or at ranking

Single source of truth is `store.decayMemories(db)` in `src/db/memory-store.ts`,
reached only via `core.applySessionDecay()` which is called **once at server startup**
(`initializeContext()` in `src/server/index.ts`). It is rate-limited to once per 24h:

```ts
const DECAY_INTERVAL_HOURS = 24;
export function shouldRunDecay(lemmaDb) {
  const row = lemmaDb.prepare(`SELECT applied_at FROM schema_version WHERE version = -1`).get();
  if (!row) return true;
  return (Date.now() - new Date(row.applied_at).getTime()) / 3.6e6 >= DECAY_INTERVAL_HOURS;
}
export function markDecayRun(db) {
  db.prepare(`INSERT OR REPLACE INTO schema_version (version, applied_at) VALUES (-1, datetime('now'))`).run();
}
```

Two models (`config.decay.model`, default `"linear"`):

```ts
// LINEAR (default): flat −0.002 per 24h cycle, only for rows untouched this window
UPDATE memories SET confidence = MAX(0, confidence - 0.002), updated_at = datetime('now')
WHERE access_window = 0 AND confidence > 0;

// EBBINGHAUS (opt-in): type-aware exponential retention
const elapsedDays = Math.max(0.5, (Date.now() - lastMs) / 86400000);
const halfLife = decayCfg.half_life_days?.[type] || 60;
const retention = Math.pow(0.5, elapsedDays / halfLife);
UPDATE memories SET confidence = MAX(0, confidence * ?), ...
WHERE access_window = 0 AND confidence > 0 AND type = ?;
// then, for both models:
UPDATE memories SET access_window = 0;   // reset window only; access_count preserved
```

Half-life defaults (`src/memory/config.ts`):
`pattern 180, context 120, lesson 90, fact 60, warning 30` (days).

Key properties:
- Decay is **absolute-time independent**: linear mode subtracts a fixed 0.002 per run,
  not per-day-of-inactivity. Only the ebbinghaus mode uses true elapsed time.
- Decay only touches rows with `access_window = 0` (i.e. never read since the last sweep) —
  "accessed fragments are shielded" (matches DEVELOPMENT.md: "−0.002/session").
- Decay is *not* applied at injection-ranking time and *not* at read time. Ranking-time
  staleness enters only through the `recency` term of `injectionScore` (see Q2.3).

## 1.4 Composite quality score (drives "stale"/refine suggestions)

`src/intelligence/scoring.ts`:

```ts
export const QUALITY_SUGGESTION_THRESHOLD = 0.35;

export function calculateQualityScore(frag) {
  const confidence = typeof frag.confidence === "number" ? frag.confidence : 0.5;
  const pos = frag.positive_feedback || 0, neg = frag.negative_feedback || 0;
  const feedbackTotal = pos + neg;
  const feedbackRatio = feedbackTotal > 0 ? pos / feedbackTotal : 0.5; // neutral until feedback
  const usageScore = Math.min((frag.accessed || 0) / 10, 1);
  const refinementScore = Math.min((frag.refinement_count || 0) / 3, 1);
  const daysStale = (Date.now() - lastAccessedMs) / 86400000;
  const stalenessScore = clamp01(daysStale / 180);
  const negHitPenalty = Math.min((frag.negativeHits || 0) / 4, 1);

  return clamp01(
    0.40*confidence + 0.20*feedbackRatio + 0.15*usageScore
    + 0.10*refinementScore + 0.15*(1 - stalenessScore) - 0.35*negHitPenalty
  ); // rounded to 3 decimals
}
```

`isLowQuality(frag)` = `qualityScoreReasons(frag).length > 0 && score < 0.35`.
`qualityScoreReasons` only fires on an established track record:
- `neg > pos`;
- `negHits >= 2`;
- `accessed >= 3 && confidence < 0.4`;
- `daysStale > 120 && accessed >= 1`.

So a brand-new fragment is never punished for silence. `quality_score` never deletes or
down-weights anything on its own — it only emits refine suggestions.

## 1.5 What makes a fragment "stale" / deprecated / evicted / invalidated

There is **no automatic purge**. The mechanisms, strongest → weakest:

1. **Logical invalidation** (V5, `memory_forget invalidate=true`):
   `UPDATE memories SET invalidated_at = datetime('now')`. Every recall query
   (`loadMemory`, `searchMemories`) adds `WHERE m.invalidated_at IS NULL` by default.
   Reversible (`restoreMemory`). Prior content is preserved by the
   `memories_history_au` AFTER UPDATE trigger into `fragment_history` — it fires only when
   `fragment`/`title`/`description` change, *not* on confidence-only touches.
2. **Consolidate-archive** (`memory_forget consolidate=true`): `confidence = MIN(confidence, 0.05)`
   — still live, just ranked near the bottom.
3. **Supersede-downweight** (`memory_merge consolidate=true`): `confidence = MIN(confidence, 0.1)`
   plus a `supersedes` relation.
4. **Heat eviction** (V6, opt-in, `eviction.enabled=false` by default, `eviction.max_fragments=10000`):
   `store.evictColdFragments` moves the coldest rows into `fragments_archive` (restorable,
   never a content delete):

   ```sql
   SELECT id,
     confidence * 0.7
     + MAX(0.0, 1.0 - (julianday('now') - julianday(created_at)) / 180.0) * 0.3 AS heat
   FROM memories
   ORDER BY heat ASC, COALESCE(last_accessed_at, created_at) ASC
   LIMIT ?
   ```
   Runs once at startup via `core.applyEviction()`.
5. **Advisory only** (never mutates): `confidence < 0.2` ⇒ "very low confidence" cleanup hint
   in `runFullAnalysis`; `confidence < 0.4` on read ⇒ archive hint; orphan =
   `relations == 0 && accessed < 2` and orphans > 50% of the corpus triggers a `relate` hint.
6. **Evidence staleness** (V7, opt-in `verification.stale_check=false` by default):
   `memory_evidence(file_path, symbol, snippet, snippet_hash)`; a recall check re-reads the
   file and flags the fragment stale — advisory text only.
7. **Conflict spot-decay**: `−0.1` on the loser of a detected conflict with overlap ≥ 0.7.
8. **Self-consistency** (`src/intelligence/consistency.ts`) — explicitly *never* mutates
   confidence: outcome scores `success:1, partial:0.5, failure:0, abandoned:0`, needs
   `total >= 3`, `agreement = max(0, 1 - variance/0.25)`; verdicts
   `corroborated` (successRate ≥ 0.7 && agreement ≥ 0.6), `unreliable` (≤ 0.34),
   `divergent` (agreement < 0.5), else `insufficient`.

## 1.6 Guides vs memories

Guides are a **separate table with no confidence column at all**. Their "evolution" is pure
counter bookkeeping plus learnings accumulation:

- `guide_practice` (`handleGuidePractice`): resolves via `findSimilarGuideByName`
  (exact → FTS5 → LIKE → Levenshtein within `max(2, 0.3*len)`), then
  `usage_count += 1`, `last_used = today`, deduped appends to `contexts` / `learnings`,
  and `success_count++` or `failure_count++` from `outcome`.
  If no session is active, every memory in `session.memories_read` is linked as
  `validated_by` and gets its `related_guides` updated.
- `guide_distill` (`handleGuideDistill`): creates the guide from the memory's fragment if
  missing (`description = "Created via distillation from memory."`,
  `contexts = [project || "global"]`, `learnings = [fragment]`); otherwise appends the
  fragment to `learnings`, the project to `contexts`, and does `usage_count += 1`.
  Then records `source_memories += memoryId` on the guide, `related_guides += guideName` on
  the fragment, and clears `distill_candidate = false` on the fragment.
- Auto-practice: on virtual-session finalize, technologies seen in tool args bump
  `guide.auto_usage_count` (which is **always reset to 0** by `rowToGuide`, so
  `getTopGuides`'s `usage*0.7 + auto_usage*0.3` blend is effectively `usage_count` alone).
- `session_end` bumps `success_count`/`failure_count` for every guide in `session.guides_used`;
  a rate `< 0.4` with `total >= 3` produces an `improvement_suggestions` row.
- Promotion signals (`checkAfterMemoryRead` / `runFullAnalysis`): fragments of type
  `pattern`/`lesson` with `accessed >= 5` and no `related_guides` → distill suggestion
  (priority `high` at `accessed >= 10`); ≥3 `distill_candidate` fragments → distill hint;
  recurring key-phrase in ≥2 fragments → distill (high at ≥5 occurrences).
- Guide retirement: `deprecated = 1` / `superseded_by` set by `guide_update`; guides with
  `successRate < 0.3` after ≥5 attempts get a high-priority refine/deprecate suggestion.
  Deprecated or superseded guides are excluded from injection.

---

# Q2 — Auto-injection via `tools/list`

## 2.1 Where it happens

`src/server/index.ts`:

```ts
instance.setRequestHandler(ListToolsRequestSchema, async () => {
  traffic.logIncoming({ method: "tools/list", params: null });
  const tools = await buildInjectedTools(detectedProject);
  return { tools };
});
```

So injection is rebuilt **on every `tools/list` call** — there is no cache, no TTL, no
memoization. The cost per call is a full `core.loadMemory()` (whole `memories` table +
relations) plus `guides.loadGuides()` (whole `guides` table + per-guide contexts/learnings
queries). Nothing about it is gated on session start.

Separately, at server construction the MCP `instructions` field is set once:

```ts
function createServer(instructions: string) {
  const instance = new Server({ name: "lemma", version: VERSION }, {
    capabilities: { tools: { listChanged: true }, resources: { listChanged: true } },
    instructions,   // = buildInstructions(detectedProject)
  });
```

`buildInstructions` is computed **once**, at `getServer()`/`startServer()` time — it is not
recomputed per request. `getDynamicSystemPrompt()` exists and builds a `<project_context>`
/`<global_knowledge>` blob, but nothing in the server wires it into a response handler
(`prompts/list` is not registered); it is only exported. So the live channels are:
(a) MCP `instructions` (static per process), (b) `memory_read` tool description suffix
(dynamic, every tools/list), (c) `TOOL_NUDGES` appended to other tool descriptions,
(d) per-tool-response reminder notices appended by the `CallTool` handler.

Freshness is pushed rather than cached: `setNotifyChange` debounces (100 ms) and sends
`notifications/tools/list_changed` after memory mutations, so clients re-list.

## 2.2 What the payload is, and the exact template

The injection is a **suffix appended to the `memory_read` tool's `description`**. No
synthetic pseudo-tool; no `prompts/list`. Marker strings:

```ts
let injection = "\n\n---\nYOUR PERSISTENT MEMORY (injected automatically):\n\n";
...
let fullText = "== FULL MEMORY CONTENT ==\n";
fullText += emit(recent,      "-- RECENT (last 7 days) --");
fullText += emit(established, "-- ESTABLISHED --");
...
injection += `== MEMORY INDEX (use memory_read id="<id>" for details) ==\n${summaryText}\n`;
...
injection += `== ACTIVE GUIDES (use guide_get guide="<name>" for details) ==\n${guideText}\n`;
...
if (nothing at all) injection += "No memories yet. Use memory_add to start building your knowledge base.\n";
injection += `---\nCall memory_read to search your memories. Call memory_add to save new knowledge.\n`;
...
const memoryReadIdx = clonedTools.findIndex(t => t.name === "memory_read");
if (memoryReadIdx >= 0) {
  clonedTools[memoryReadIdx] = {
    ...clonedTools[memoryReadIdx],
    description: clonedTools[memoryReadIdx].description + injection,
  };
}
```

Full-content entry format (XML-tagged, plain-language bucket instead of a float, secrets
redacted):

```ts
const formatEntry = (f) => {
  const fragmentText = redactSecrets(f.fragment).redacted;
  return `<memory id="${f.id}" confidence="${confidenceLabel(f.confidence)}" age="${ageLabel(f.created)}" source="${f.source}">\n${f.title}\n${fragmentText}\n</memory>\n`;
};
// confidenceLabel: >=0.75 "high", >=0.4 "medium", else "low"
// ageLabel: <1d "today", <60d "Nd", else "Nmo"
```

Summary-index entry (one line):

```
[${f.id}] ${f.title} — ${f.description || "(no description)"} (${f.confidence.toFixed(2)})
```

Guide entry:

```
[guide: ${g.guide}] (${g.category}, used ${g.usage_count}x, success ${g.success_count}/${g.success_count + g.failure_count})
  Learnings: ${learnings.join("; ")}
```

Tool descriptions also get per-tool nudges from `TOOL_NUDGES` in `prompt-content.ts`
(`memory_read`: "⚠️ ALWAYS read before acting — your past self may have solved this…"),
applied *before* the memory suffix, so `memory_read` carries nudge **and** content.
Non-nudged tools keep their byte-identical static description (asserted in tests).

## 2.3 Selection algorithm (exact)

`buildInjectedTools(projectName)` in `src/server/system-prompt.ts`:

```ts
const globalFragments  = memory.filter(f => f.project === null || f.project === undefined);
const projectFragments = projectName ? memory.filter(f => f.project === projectName) : [];

const ranked = [...projectFragments, ...globalFragments]
  .sort((a, b) => core.injectionScore(b) - core.injectionScore(a));
const candidateWindow = ranked.slice(0, maxFullCount + maxSummaryCount + 20);
const deduped = dropRedundant(candidateWindow, 0.6);

const fullContentFrags = deduped.slice(0, maxFullCount);                                  // 15
const summaryFrags     = deduped.slice(maxFullCount, maxFullCount + maxSummaryCount);     // 30

const activeGuides = [...allGuides]
  .filter(g => !g.deprecated && !g.superseded_by)
  .sort((a, b) => b.usage_count - a.usage_count)
  .slice(0, maxGuideCount);                                                               // 20
```

The ranking function (`src/memory/core.ts`, the "single source of truth"):

```ts
export function injectionScore(fragment: MemoryFragment): number {
  const confidence = fragment.confidence;
  const daysSinceCreated = (Date.now() - new Date(fragment.created).getTime()) / 86400000;
  const recency = Math.max(0, 1 - daysSinceCreated / 180);   // linear over 180 days, floors at 0
  return confidence * 0.7 + recency * 0.3;
}
```

Note it uses `created`, **not** `last_accessed_at` — reading a memory does not keep it fresh
for ranking; only creation age matters.

Diversity filter (greedy, O(n·k) over the candidate window):

```ts
function tokenOverlap(a, b) {   // words longer than 2 chars
  const wa = new Set(a.toLowerCase().split(/\s+/).filter(w => w.length > 2));
  const wb = new Set(b.toLowerCase().split(/\s+/).filter(w => w.length > 2));
  let inter = 0; for (const w of wa) if (wb.has(w)) inter++;
  return inter / Math.min(wa.size, wb.size);   // fraction of the SMALLER set
}
function dropRedundant(fragments, threshold = 0.6) {
  const kept = [];
  for (const f of fragments) {
    if (kept.some(k => tokenOverlap(k.fragment, f.fragment) >= threshold)) continue;
    kept.push(f);
  }
  return kept;   // keeps the highest-ranked of each near-duplicate cluster
}
```

Filters actually applied: `invalidated_at IS NULL` (from `loadMemory`), and nothing else —
no `min_confidence`, no type filter, no per-project relevance query. Project fragments are
concatenated *before* global fragments but the sort is global, so order only breaks ties.

## 2.4 Token budget math — no tokenizer

`src/memory/config.ts`:

```ts
export function estimateTokens(text) {
  if (!text) return 0;
  return Math.ceil(text.length / 3.5);   // chars / 3.5, NOT chars/4, not a real BPE
}
```

Budgets are enforced **per layer, greedily, with a hard `break`** (never truncated
mid-entry):

```ts
let fullTokenBudget = maxFullTokens;              // 5000
const emit = (frags, header) => {
  let text = "";
  for (const f of frags) {
    const entry = formatEntry(f);
    const entryTokens = estimateTokens(entry);
    if (fullTokenBudget - entryTokens < 0) break;
    text += entry;
    fullTokenBudget -= entryTokens;
  }
  return text ? `${header}\n${text}` : "";
};
// then emit(recent /* age <= 7d */, "-- RECENT (last 7 days) --")
// then emit(established /* age > 7d */, "-- ESTABLISHED --")
// both draw from the SAME 5000-token budget; header lines are NOT charged to it
```

Summary layer: same pattern against `summary_index = 1000`.
Guide layer: same pattern against `guides_detail = 1000`, and each guide emits at most
`injection.max_guide_detail = 3` learnings.
Empty sections are omitted entirely; the `== FULL MEMORY CONTENT ==` header itself is kept
"for backward-compatible detection".

`buildInstructions` uses a different scheme: the static `INSTRUCTIONS_TEMPLATE` is always
returned in full, then

```ts
const headroom = maxTokens - estimateTokens(instructions);      // token_budget.instructions = 1500
if (headroom > 0) {
  const indexTokens = estimateTokens(index);
  if (indexTokens > headroom) index = index.substring(0, Math.floor(index.length * headroom / indexTokens));
  result = instructions + index;
}
```

i.e. the *index* is truncated by **character ratio** (a bug-ish approximation: it scales
length by a token ratio), and the template always survives (there's a test asserting this).
Its memory index is a plain top-N by confidence: top 8 project fragments, top 5 global,
formatted `[id] title (confidence)`, plus guide count.

## 2.5 The three layers, literally

1. **Full content** (≤15 fragments, ≤5000 est. tokens): title + **entire redacted fragment
   body**, XML-tagged with `id`, banded `confidence`, human `age`, `source`; split into
   `-- RECENT (last 7 days) --` and `-- ESTABLISHED --`.
2. **Summary index** (≤30 fragments, ≤1000 est. tokens): one line each —
   `[id] title — description (confidence)` — pointer to `memory_read id="<id>"`.
3. **Active guides** (≤20, ≤1000 est. tokens, ≤3 learnings each):
   `[guide: name] (category, used Nx, success S/S+F)` + `Learnings: a; b; c`.

## 2.6 Project scoping for injection

`detectedProject` is a module-level `export let` set once in `initializeContext()`:

```ts
export function detectProject(): string | null {
  const cwd = process.cwd();
  const projectName = path.basename(cwd).trim().toLowerCase();  // cwd basename, trimmed+lowercased
  return projectName || null;
}
```

Write-side normalization (`normalizeProjectKey`) additionally collapses any path to its
basename (`\`→`/`, strip trailing slashes, take last segment), trims, lowercases, and maps
the literal `"global"` → `null`. `resolveProjectScope(explicit)`: `null` → global,
`undefined`/empty → auto-detect, string → normalized. SCHEMA_V3 back-fills historical rows
the same way (slashes, basename, lowercase, `"global"`→NULL).

**Injection caveat:** `buildInjectedTools` does `memory.filter(f => f.project === projectName)`
— an exact string compare against `path.basename(process.cwd()).toLowerCase()`. There is no
`filterByProject` here (which would also admit global fragments), so a stored key that was
written before normalization, or written with a different basename than the server's cwd,
will silently not appear as a project fragment (it still appears as global if `project IS NULL`).

## 2.7 Does injection count as "accessed"? — **No.**

`buildInjectedTools` only reads (`core.loadMemory()`, `guides.loadGuides()`). There is no
`boostOnAccess`, no `access_count++`, no `access_window++`, no `last_accessed_at` write, no
`quality_score` recompute, and no session tracking on this path. `explainRecall`'s
provenance fields are literally named `confidence_before_read` /
`last_accessed_before_read`, confirming that boosting happens on the read path only.

Consequence (the feedback loop question): the auto-injection is **not** a self-reinforcing
loop. A fragment keeps its confidence and keeps aging; its `injectionScore` decays purely
through the `recency` term (180-day linear ramp to 0) plus whatever the 24h decay sweep did
while it sat at `access_window = 0`. The only way a memory climbs back is an explicit
`memory_read` / `memory_feedback` / `session_start` preload. Note the asymmetry: the model
sees the memory for free every turn, but must still call a tool for that visibility to
count as use — so "injected but never read" fragments are invisible to `access_count`
analytics yet occupy budget forever until decayed.

Also note: `searchAndSortFragments` (used by `memory_read`'s in-process path) sets
`frag.lastAccessed = nowDate` on the returned objects but does **not** persist it; only
`boostOnAccess`/`boostConfidence` write `last_accessed_at` to SQLite.

## 2.8 Cache / TTL

None for the injection itself — recomputed on every `tools/list`. The only adjacent caches:
`LemmaDB.prepareCached` (prepared-statement cache), `loadConfig()` memoized in `_config`,
`tfidf_cache` table (V8, for semantic search), and the 24h decay gate stored as
`schema_version` row `version = -1`. Change propagation relies on
`notifications/tools/list_changed` (debounced 100 ms) emitted from `setNotifyChange`.

---

# Implications for a Go reimplementation

**Cheap to copy (pure arithmetic / SQL, no dependencies):**
- `injectionScore = confidence*0.7 + max(0, 1 - age_days/180)*0.3` and the eviction `heat`
  SQL — identical formula in TS and SQL; port both.
- The boost/penalty constants: `+0.015` read, `−0.02` negative hit, `+0.02` session_start
  preload, `−0.1` conflict loser, `0.05`/`0.1` consolidate floors, `0.3` startup floor,
  clamps at `[0,1]`.
- `calculateQualityScore` weights (`0.40/0.20/0.15/0.10/0.15 − 0.35`) and
  `QUALITY_SUGGESTION_THRESHOLD = 0.35`, plus `qualityScoreReasons` gates.
- The two decay models and the 24h gate (`DECAY_INTERVAL_HOURS = 24`) — a single
  `UPDATE ... WHERE access_window = 0` at startup is trivial in Go with `database/sql`.
- The `access_count` (lifetime) vs `access_window` (decay window) split — this is the single
  most important correctness lesson in the codebase; copy it verbatim.
- `invalidated_at` + a `fragment_history` AFTER UPDATE trigger guarded by
  `WHEN old.fragment <> new.fragment OR ...` — SQLite triggers translate 1:1.
- `estimateTokens = ceil(len/3.5)` and the per-layer greedy `break` budget loop.
- `dropRedundant` token-overlap dedup, `normalizeProjectKey`, `detectProject`,
  `resolveProjectScope`.
- The FTS5 schema + reverse-relation trigger + `bm25()` ordering.

**Needs a rethink:**
- **`tools/list` injection has no cache.** Rebuilding it does a full table scan + N per-guide
  queries per request. In Go, cache the rendered suffix keyed by (project, DB generation
  counter) and invalidate on write — clients already handle `tools/list_changed`.
- **`loadMemory()` loads everything** (whole `memories` table + relations, JSON-parsed) for
  every ranking decision. Push ranking into SQL or keep an in-memory index.
- **Recency keyed on `created_at`, not `last_accessed_at`.** Intentional or not, this means
  heavy use never keeps a memory fresh for injection. Decide deliberately.
- **Injection doesn't count as access**, which makes "seen but unused" fragments
  permanently budget-consuming. Consider a discounted impression signal (e.g. a separate
  `impression_count` that feeds a small weight) rather than conflating it with real reads.
- **`chars/3.5` is not a tokenizer** and is language-dependent (CJK, code). If the Go target
  is a real model API, use a real tokenizer or at least a calibrated constant.
- **`buildInstructions` truncates by character ratio** — replace with entry-level skipping.
- **Exact-match project filter in injection** vs `filterByProject` elsewhere; unify on one
  scoping function.
- **`auto_usage_count` is dead** (`rowToGuide` hardcodes 0), making `getTopGuides`'s 0.7/0.3
  blend a no-op. Either persist it or drop it.
- **Decay is per-run, not per-unit-time** in linear mode: a server restarted daily decays
  30× faster than one restarted monthly. Prefer the ebbinghaus half-life model (or a
  timestamp-based linear rate) as the default in a fresh implementation.