# Integrating `mem` with `pi-canonical-memory` (for Long-Lived Primes)

## Role Split

`pi-observational-memory`, `pi-canonical-memory`, and `mem` occupy distinct layers and should not collapse into one another for long-lived Primes (`dots`, `labrat`):

- **`pi-observational-memory`** — Intra-session working-memory compression (`recall(<id>)`), keeping one active session within its context window.
- **`pi-canonical-memory`** — Always-on curated **semantic memory** (`canonical/core.md` ≤150 lines + `canonical/topics/*.md` index + race-free `inbox/` notes). Guarantees critical world knowledge, runbooks, and invariants are always in prompt on wake-up without relying on search.
- **`mem`** — Cross-session **episodic Ledger + Manifest coordination + triage**. Tracks raw immutable JSONL transcripts, external decision-model judgments (`commits_decision`, `redirects_or_overrules`, `supersedes_prior`, `flags_assumption_or_risk`, etc.), versioned Manifests, hybrid search, and leverage metrics.

*(For short-lived, repo-scoped coding workers, `AGENTS.md` + `mem` Manifests + `mem search` can replace `pi-canonical-memory`. For long-lived Primes that persist across months, keep both.)*

## Follow-Up Integration: Automated `mem` → `pi-canonical-memory` Inbox Bridge

Right now `pi-canonical-memory` relies on agents remembering to call `memory_note` into `inbox/`. When an agent makes a durable decision or gets redirected by the user without calling `memory_note`, `core.md` and `topics/*.md` drift out of date.

### Proposed Bridge (Zero Race Conditions)

Because `pi-canonical-memory`'s `inbox/` is already append-only and race-free (`<UTC-ISO>-<rand>.md`), `mem` can feed it safely without touching `canonical/` directly:

1. **Trigger:** After `mem judge` scores new turns for a Prime's repo/workspace (or in a scheduled upkeep job), select turns clearing a high-precision threshold on durable signals:
   - `commits_decision >= 0.80`
   - `redirects_or_overrules >= 0.80`
   - `supersedes_prior >= 0.80`
   - `flags_assumption_or_risk >= 0.85` (optional, tagged `risk`)
2. **Idempotent Cursor:** Track exported `(turn_id, model, schema_hash)` in `mem.db` (e.g. `telemetry` event `canonical_inbox_export`) so each qualifying turn is written to `inbox/` at most once.
3. **Note Format:** Append an immutable Markdown note into `<PI_CANONICAL_MEMORY_DIR>/inbox/` containing:
   - YAML frontmatter (`source: mem`, `turn_id`, `session_id`, `repo`, `signals`, `ts`)
   - The turn's prose text + 1-turn prior context snippet (plus `superseded_by` pointer if applicable)
   - Pointer command (`mem show <turn_id> --window 1`) so consolidation can cite provenance.
4. **Consolidation:** `pi-canonical-memory`'s existing fail-closed LLM consolidator merges pending `inbox/` notes into `core.md` / `topics/*.md` and archives the notes — preserving `pi-canonical-memory`'s strict line caps and shrink-ratio guardrails.

### Open Questions to Verify When Implementing

- **Noise vs. recall threshold:** Tune the export threshold (`0.80` vs `0.85`) against real Prime sessions so `inbox/` doesn't flood consolidation with minor local implementation chatter.
- **Scope filtering:** Only bridge sessions belonging to the Prime's workspace/repos (or explicitly configured `repo -> canonical_memory_dir` mappings in `~/.local/share/mem/config.json`).
- **Supersession handling:** When a turn fires `supersedes_prior >= 0.80`, include the superseded turn's prose snippet in the inbox note so the consolidator explicitly replaces the obsolete fact in `core.md` / `topics/*.md` rather than keeping both.
