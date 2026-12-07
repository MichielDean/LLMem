# LLMem

LLMem is a structured memory system: a Go CLI backed by SQLite that stores memories, injects session briefings, and curates long-lived rules. These terms are LLMem-specific; general programming vocabulary is excluded.

## Language

**Pin**:
A stable memory exempted from TTL pruning so it always appears in session briefings, via the `pinned` column.
_Avoid_: sticky, permanent

**Promotion**:
Writing a pin's rule text into an agent-facing skill file, making it a standing instruction rather than a briefing line.
_Avoid_: export, copy-out

**Maintenance run**:
One recorded invocation of `llmem curate` or `llmem promote` with its outcome, counts, and promoted-pin targets.
_Avoid_: audit log, run history

**Promotion candidate**:
A pin that has survived at least the configured number of curator runs (`curate_runs` metadata >= threshold) and is not already promoted.
_Avoid_: nominee, pending promotion

**Promoted duplicate**:
A pinned memory that is not yet promoted but nearly duplicates an already-promoted pin's rule, whether that promoted pin is still pinned or tombstoned after promotion; curate rejects it at detection time rather than letting it reach the promotion queue.
_Avoid_: double pin, shadow rule

**Promotion target**:
The skill directory name recorded on a pin (`promote_target` metadata) that promotion resolves first, before topic similarity or the preferences-skill fallback.
_Avoid_: destination, forced skill

**Preferences skill**:
The generated llmem-owned skill file (`llmem-preferences`) that receives promoted rules that do not match any installed skill's topic.
_Avoid_: fallback skill, default target
