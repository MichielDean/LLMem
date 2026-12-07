# LLMem CLI Reference

Complete reference for all `llmem` CLI commands and options. [Back to README](../README.md)

## CLI Reference

```
llmem [OPTIONS] COMMAND

Options:
  --db PATH    Path to memory database (default: ~/.config/llmem/memory.db)
  --json       Output results as JSON

Commands:
  add                 Add a new memory
  amend               Session-end cycle: update volatile state, manage pins, prune expired, regenerate briefing
  backfill-embeddings Generate embeddings for memories that lack them
  brief               Generate and display the session briefing
  curate              Nightly maintenance: prune expired, dedup near-duplicate pins, flag conflicts, emit promotion candidates
  delete              Delete a memory
  export              Export memories as JSON
  get                 Get a memory by ID
  import              Import memories from JSON file
  init                Initialize LLMem configuration and database
  list                List memories
  metrics             Report embedding quality metrics
  migrate-types       One-time migration from 7 legacy types to 3 new tier types
  pin                 Pin a stable memory (exempt from TTL pruning)
  promote             Write promotion-eligible pinned rules into matching skill files
  search              Search memories
  unpin               Unpin a stable memory (re-enables TTL pruning)
  update              Update a memory

 ```

### `llmem add`

```bash
llmem add --type TYPE --content TEXT [--summary TEXT] [--source SOURCE] \
  [--confidence FLOAT] [--valid-until TIMESTAMP] [--metadata JSON] \
  [--file PATH]
```

- `--type`: Memory type (default: `fact`).
- `--content` or `--file`: The memory text, or read content from a file. Files in protected system directories (e.g. `/etc`, `/bin`, `/usr/bin`) are blocked to prevent arbitrary file reads.
- `--summary`: Memory summary.
- `--source`: Source of the memory (default: `manual`).
- `--confidence`: Confidence score 0–1 (default: 0.8).
- `--valid-until`: ISO 8601 timestamp for validity expiration.
- `--metadata`: JSON metadata string.
- `--file`: Read content from a file path. The path is resolved and validated against system directory traversal.

### `llmem search`

```bash
llmem search QUERY [--type TYPE] [--limit N] [--json] [--valid-only] \
  [--fts-only | --semantic-only]
```

Hybrid search combining FTS5 keyword search and vector semantic search via Reciprocal Rank Fusion (RRF).

- `--type`: Filter by memory type.
- `--limit`: Maximum results (default: 20).
- `--json`: Output results as JSON.
- `--valid-only`: Only show valid (not invalidated) memories.
- `--fts-only`: Use FTS5 keyword search only (no embedder needed).
- `--semantic-only`: Use semantic (embedding) search only (requires an embedder).

Without `--fts-only` or `--semantic-only`, the default mode is FTS5-only (since the Go CLI currently sets `DisableVec: true`). Python supports full hybrid mode with `--include-code`, `--traverse-refs`, and `--provider` flags.

### `llmem list`

```bash
llmem list [--type TYPE] [--all] [--limit N]
```

By default, excludes expired memories. Use `--all` to include them. `--limit` defaults to 100.

### `llmem brief`

Generates and displays the session briefing: pinned memories first, then fresh volatile state. Injected automatically by the platform plugins at session start.

```bash
llmem brief [--max-lines N]
```

- `--max-lines`: Maximum lines in the briefing (default: 25).

### `llmem amend`

Session-end cycle. Updates the volatile session-state memory, manages pins, prunes expired memories, and regenerates the briefing.

```bash
llmem amend [--volatile TEXT] [--pin ID] [--unpin ID] [--pin-target SKILL] [--prune-only]
```

- `--volatile`: Update the volatile session-state memory with this content.
- `--pin` / `--unpin`: Pin or unpin stable memories by ID (repeatable).
- `--pin-target SKILL`: Record this skill directory name as the promotion destination for every `--pin` id in this invocation (see [`llmem pin`](#llmem-pin--llmem-unpin)). Pin one rule per invocation when a target applies; flagless pins are unchanged.
- `--prune-only`: Only run TTL pruning, skip briefing output.

### `llmem update`

```bash
llmem update ID [--content TEXT] [--summary TEXT] [--confidence FLOAT] \
  [--valid-until TIMESTAMP] [--metadata JSON]
```

Only fields with `--` flags are updated; omitted fields remain unchanged.

Memories expire automatically via TTL (the `--valid-until` timestamp); there is no separate invalidate command. For memory lifecycle:

### `llmem pin` / `llmem unpin`

```bash
llmem pin ID [--target SKILL]
llmem unpin ID
```

Pinned stable memories are exempt from TTL pruning, so they stay visible in briefings long-term. Unpinning re-enables TTL pruning for that memory.

- `--target SKILL`: Record this skill directory name as the pin's promotion destination, stored as the pin's `promote_target` metadata (resolved at promote time before topic matching — see [`llmem promote`](#llmem-promote)). Names containing path separators or `..` are rejected before the pin is applied; re-running with a new target re-targets the pin. Use this for user-rule–flavored pins so the rule lands in the intended skill — e.g. a general preference is pinned with `--target llmem-preferences`. Untargeted pins still promote via topic similarity or the preferences-skill fallback.

Use `llmem amend --pin ID` / `--unpin ID` to manage pins as part of the session-end cycle.

### `llmem extract`

```bash
llmem extract (--text TEXT | --file PATH) [--dry-run]
```

Extracts candidate memories from free text or a file using the configured LLM and stores them in the memory database.

- `--dry-run`: Extract and print candidate memories without storing anything.

### `llmem delete`

```bash
llmem delete ID
```

Permanently removes a memory (and its embeddings, FTS index entries, relations).

### `llmem export` / `llmem import`

```bash
llmem export [--output FILE] [--limit N]
llmem import FILE
```

Export produces a JSON array of all memories (default limit: 10,000). Import validates that each entry has `type` and `content` string fields before inserting.

- `--output FILE`: Write export to a file. The output path is validated against traversal attacks.
- `--limit N`: Maximum memories to export (default: 10000).
- Import `FILE`: Path to a JSON file. Files are validated against system directory traversal. The file must be under 10 MiB.

### `llmem metrics`

```bash
llmem metrics
```

Report the count of embeddings stored in the database. For full embedding quality metrics (anisotropy, similarity range, discrimination gap), embed representative memories and analyze them programmatically via the `internal/embed/metrics` package.

### `llmem curate`

Nightly maintenance: prunes expired memories, rejects near-duplicates of promoted rules, merges near-duplicate unpromoted pins, flags conflicts, and emits pin promotion candidates.

```bash
llmem curate [--prune] [--auto-pin-rounds N]
```

- `--prune`: Prune expired memories as part of curation (default: true).
- `--auto-pin-rounds`: Number of curate runs a pin must survive before becoming a promotion candidate (default: 3).

Curate marks promotion candidates by bumping the pin's `curate_runs` metadata and warns (without interrupting curation) if marking fails. When the run yields candidates or flagged conflicts, curate writes a volatile `PROMOTION QUEUE` memory that surfaces in the next session briefing. The system itself promotes eligible pins during the nightly sweep; the scheduled curation service (`lobsterdog-curate.service`) runs `llmem promote` right after curate, so eligible pins are written into the matching skill and marked `promoted` each sweep. The session agent's role is limited to conflict resolution, wording checks of promoted rules, and assigning a better target via `llmem update <id> --metadata {"promote_target":"<skill>"}` when the auto-resolved skill is wrong. See [GLOSSARY.md](../GLOSSARY.md) for pin, promotion, and preferences-skill terminology.

Every curate invocation records one [maintenance run](GLOSSARY.md) row in the `maintenance_runs` table: timestamp, command (`curate`), outcome (`success`, `skipped-empty`, or `error`), candidate/promoted/failed counts, and error details when the outcome is `error`. See [Maintenance runs](#maintenance-runs).

Promoted-duplicate guard: before any pin becomes a promotion candidate, curate compares every pinned rule against already-promoted rules in the store — including promoted pins that were tombstoned after promotion — and unpins any near-duplicate (token overlap 0.85 or higher). This prevents the same rule from being written into a skill file twice. Each rejection prints a `  rejected: <dup-id> duplicate-of <promoted-id>` line; the volatile PROMOTION QUEUE carries a `MERGE DUP` entry instructing the session agent to merge wording nuances into the promoted rule's skill-file section before the tombstoned copy ages out. Rejections fail open per pin: if unpinning fails, the duplicate stays and the guard picks it up on the next run. See [GLOSSARY.md](../GLOSSARY.md) for the promoted-duplicate definition.

Pinned dedup (below the guard) merges near-duplicate pairs where neither side is promoted: the newer duplicate is unpinned (tombstone semantics — still searchable, ages out of briefings); the guard has already resolved every pair involving a promoted pin.

The summary line reports `rejected=<count>` for promoted-duplicate rejections and `deduped=<count>` for pinned merges.


### `llmem promote`

Writes promotion-eligible pinned rules into agent-facing skill files. A pin is eligible when it is pinned, its `curate_runs` metadata is at least 3 (matching curate's threshold), and it is not already marked `promoted`.

```bash
llmem promote [--target SKILL] [--skills-dir PATH] [--db PATH] [--json] [--dry-run]
```

- `--target SKILL`: Write all eligible pins into this skill directory name (for example `--target my-repo-guidelines`). Values containing path separators or `..` are rejected.
- `--skills-dir PATH`: Override the skills root directory (default: `~/.agents/skills`).
- `--dry-run`: Print the resolved target for each eligible pin (`dry-run: <pin-id> -> <skill-name>`, or `dry-run: unresolved: <pin-id>`) without writing skill files, pin metadata, or run records. Use it to verify target resolution before a real promote.

Per pin, the target skill is resolved in this order:

1. `--target`, when given — resolves to `<skills-dir>/<SKILL>/SKILL.md`.
2. The pin's metadata `promote_target` string, same expansion.
3. Topic-similarity match against every installed skill's `SKILL.md` body — the best-scoring skill wins when its score is at least the similarity threshold (0.30).
4. Fallback: the generated `llmem-preferences` skill at `<skills-dir>/llmem-preferences/SKILL.md`, created on demand. This skill is owned and regenerated solely by llmem and is never touched by installers; each rule is written under a section keyed by its source skill.

Behavior:

- Rules are written verbatim into the resolved skill, under a clearly marked auto-generated section (`<!-- llmem auto-generated section: <source> -->`). llmem does not rephrase pin text; write pins you intend to stand as instructions.
- On success the pin's metadata is marked `{"promoted": true}`. The pin stays live in briefings.
- Idempotent: re-running promote skips pins that are already marked, and the write step itself is a no-op when the rule is already present (marking is re-attempted if a previous run failed to mark).
- An eligible pin whose explicitly named target (step 1 or 2) is invalid or fails the write-path safety checks is left unmarked and reported as `unresolved: <pin-id>`; this is per-pin, and the run continues with the remaining pins (the process exits 0).
- Output: `promoted: <pin-id> -> <skill-name>` per written rule; `promote: nothing to promote` when no pin qualifies.
- `--dry-run` writes nothing, so a dry run does not appear in maintenance run history.

## Maintenance runs

Both `curate` and `promote` append one row per invocation to the `maintenance_runs` SQLite table (added by migration 012; additive and safe on existing databases):

| Column | Meaning |
|---|---|
| `id` | UUID of the run |
| `command` | `curate` or `promote` |
| `outcome` | `success`, `skipped-empty`, or `error` |
| `candidates_checked` | Eligible items examined (candidates, or eligible pins) |
| `promoted` | Items successfully written or marked |
| `failed` | Items that failed (for example promote's `unresolved: <pin-id>`) |
| `error_details` | Error message for the run or per-item failures (plain error text; no secrets) |
| `targets` | JSON array of `{ PinID, SkillName, section heading }` describing where each promoted rule landed; nil targets are stored and returned as `[]` |
| `created_at` | Row timestamp |

`skipped-empty` means the command ran and had nothing to do (`promote: nothing to promote`). A run record is written even when a write error occurs; record failures surface only as a warning and never replace the original command error. Rows are read newest-first by `ListMaintenanceRuns`, with targets decoded from JSON (never raw JSON), and intended for consumption by the lobsterdog dashboard.


