# mem

**Stop re-explaining your architecture to every fresh coding agent, and stop parsing walls of chat prose to figure out what your agents actually did.**

`mem` is a local-first memory, triage, and measurement layer for coding agents (Pi, Claude Code, Codex, and friends). It's built for a **human-on-the-loop** workflow: you stay in the loop during design and scoping, then step *on* the loop while isolated agents execute—only getting pulled back in when something truly needs judgment, an assumption needs auditing, or a worktree is ready to demo.

---

## The Problem It Solves

Once you run more than one agent session across repos and worktrees, three things break down fast:

1. **Groundhog Day context warmup.** Every new session starts from zero and defaults to over-engineering ("All The Stuff") until you prune it back to your taste—again.
2. **Parsing "Claudish."** When a worker finishes or stalls, figuring out what it actually decided, what it assumed, and what's left means scrolling through hundreds of lines of self-justifying chat prose.
3. **Vibes-only workflow changes.** Without measuring how often you have to step in mid-flight vs. how much work ships, it's impossible to tell whether new agent tooling is actually giving you leverage or just making you babysit faster.

---

## How `mem` Works (The Experience)

`mem` splits agent history into two clean concepts:

- **The Ledger** — The immutable, append-only timeline of what happened: your raw harness JSONL transcripts (Pi's active `parentId` tree branch + Claude Code logs) plus verbatim probability scores from an **external decision model** (`judgments.jsonl`).
- **The Manifest** — The current tip of a unit of work (`mem report`), storing one source of truth with two views:
  - **Contract & Architecture** (what *you* see by default): `goal`, `scope_in`, `scope_out`, `interfaces` (UI/API/schemas), `arch_decisions`, `assumptions`, `evidence_paths`, and discrete status (`DONE`, `DONE (ASSUMPTIONS:k)`, `PARTIAL`, `PARKED`, `STOPPED`, `NEEDS YOU`).
  - **Execution Anchors** (what *agents* need, tucked behind a toggle in `mem ui`): ~85% deterministic git metadata (`branch`, `worktree`, `base..head` SHAs, `touched_files`, `shared_surfaces`, verification exit codes) plus `key_symbols` and `dead_ends`.

### Why an External Decision Model?

Agents are notoriously bad at self-reporting when they quietly guessed or got overruled ("sunk-cost rationalization"). So `mem` runs an unbiased external judge asynchronously over turns, scoring 8 discourse/execution signals + 2 triage gates:

- **Signals:** `sets_direction`, `redirects_or_overrules`, `commits_decision`, `supersedes_prior`, `flags_assumption_or_risk`, `verifies_with_evidence`, `delivers_milestone`, `signals_friction`
- **Triage gates:** `needs_evidence`, `is_irreversible`

When you (or a coordinating agent) look up history:
- `mem brief` gives you the Manifest tip + the few turns that actually mattered—no transcript scrolling.
- `mem search` blends **FTS5 BM25 + file-path overlap + prose-only `sqlite-vec` embeddings** via Reciprocal Rank Fusion, boosts decisions/redirects, and **penalizes turns superseded by a later `supersedes_prior` turn** so stale brainstorming stops leaking into new work.
- `mem show <TURN_ID> --window 1` hydrates verbatim prose on demand (and logs every call to telemetry so you can spot coordinators bloating on raw transcripts).
- `mem ui` opens a fast TUI (and Herdr plugin) unifying live panes and historical sessions: Manifest Contract on top, `a` to inspect Execution Anchors, `1–4` to filter the Ledger by decisions/redirects/risks, and `f` to flag any bad judgment straight into your eval set.

---

## Architecture & Storage

Everything lives under `~/.local/share/mem/` (overridable via `MEM_HOME`):

- **Durable logs (source of truth):**
  - Raw Pi (`~/.pi/agent/sessions/*/*.jsonl`) and Claude Code (`~/.claude/projects/*/*.jsonl`) transcripts (read-only).
  - `judgments.jsonl` — append-only, keyed by `(session_id, turn_id, model, schema_hash)`.
  - `manifests.jsonl` — append-only versioned Manifest revisions.
  - `eval/golden_turns.jsonl` & `eval/golden_queries.jsonl` — frozen local CI datasets.
- **Derived SQLite WAL DB (`mem.db`):**
  - `sessions`, `turns`, `turns_fts` (FTS5 BM25), `turns_vec` (`sqlite-vec` `vec0` over prose-only turns with code blocks/diffs/stdout stripped), `judgments`, `manifests`, `git_merges`, `telemetry`, `eval_runs`.
  - **`vec_cache`** — persistent `(content_hash, model_id) -> BLOB` embedding cache that survives `mem rebuild`, so re-indexing never pays to re-embed unchanged prose.

---

## Setup

### 1. Build & Install the CLI

Requires Go 1.26+ (managed via `mise.toml`):

```bash
cd ~/dev/mem
mise run test
mise run build
mise run install   # installs `mem` into GOBIN
```

### 2. Local Embeddings (`llama.cpp`) + Deterministic Judge (OpenRouter `Mammoth-1`)

The sweet spot on a laptop is **local embeddings** (for sub-30 ms `before_agent_start` auto-radar) paired with a **hosted deterministic decision model** like `baseten/mammoth-1` or `typesafe/jev-1.14` on OpenRouter (~$0.10 / 1M input tokens, $0 output — a few dollars a *year* for solo dev volume):

```bash
# Local embeddings via llama.cpp (~500 MB RAM, ~20 ms/query on Apple Silicon)
brew install llama.cpp
llama-server \
  -hf Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0 \
  --embeddings --pooling last \
  --host 127.0.0.1 --port 8081
```

Configure `~/.local/share/mem/config.json` (keep secrets out of config files—pass API keys via env vars):

```json
{
  "judge": {
    "provider": "decisions",
    "base_url": "https://openrouter.ai/api/alpha/decisions",
    "model": "baseten/mammoth-1"
  },
  "embedder": {
    "provider": "openai",
    "base_url": "http://127.0.0.1:8081/v1",
    "model": "Qwen3-Embedding-0.6B"
  },
  "radar": {
    "enabled": false,
    "threshold": 0.015,
    "limit": 5
  }
}
```

Other supported providers work out of the box via env or flags:
- **OpenRouter Decisions / System One** (`baseten/mammoth-1`, `typesafe/jev-1.14`, `jaredpalmer/kev-4b`, or self-hosted Kev): `MEM_JUDGE_PROVIDER=decisions` + `OPENROUTER_API_KEY`
- **Google Gemini API** (AI Studio / AI Ultra credits): `MEM_JUDGE_PROVIDER=gemini` (`gemini-3.5-flash-lite`, `gemini-4-hydrogen`, etc.) & `MEM_EMBED_PROVIDER=gemini` (`gemini-embedding-001` / `gemini-embedding-2`) + `GEMINI_API_KEY`
- **Any OpenAI-compatible server** (`llama-server`, Ollama, vLLM, OpenRouter chat): `MEM_JUDGE_PROVIDER=openai` / `MEM_EMBED_PROVIDER=openai`

### 3. Capture Your Uncontaminated Baseline First (Phase 0)

Do this **before** installing agent hooks so your "before" numbers reflect your real baseline:

```bash
mem ingest
OPENROUTER_API_KEY=... mem judge --since 30d
mem embed --since 30d
mem stats --since 30d --export ~/.local/share/mem/baseline.json
```

### 4. Wire Pi & Herdr

Once `baseline.json` is locked:

```bash
# Try the Pi extension for one session first
pi -e ~/dev/mem/extensions/mem.ts

# Install globally as a Pi package (registers mem_brief, mem_search, mem_show, mem_report + async ingest)
pi install ~/dev/mem

# Optional: enable before_agent_start auto-radar & background judge/embed
export MEM_RADAR=1
export MEM_AUTO_JUDGE=1
export MEM_AUTO_EMBED=1

# Optional: link the Herdr plugin (`alt+m` launches `mem ui`, sidebar tokens under `--source mem`)
herdr plugin link ~/dev/mem
```

---

## Measuring What Actually Matters

`mem` stays strictly scoped to two questions: **are you moving from in-the-loop to on-the-loop**, and **is `mem`'s own machinery working?**

- **Operational posture (`mem stats --compare baseline.json`):**
  - **Leverage Ratio:** `main` first-parent merges & agent turns ÷ total repo-wide human turns (with `demo` merges tracked alongside as a demo-to-ship yield diagnostic).
  - **Mid-Flight Intervention Rate:** Human turns between kickoff and end vs. boundary turns.
  - **Context-Warmup Tax:** User tokens spent in turns 1–2 and on judged `redirects_or_overrules` turns.
  - **Triage Latency & Hydration Rate:** Active `mem ui` seconds inspecting a Manifest, and `mem show` calls per agent turn.
- **Offline component CI (`mem eval`, runs in <30s):**
  - **Layer 1 (Judge):** Brier Score (overall, 50/50 holdout, cross-harness Pi vs. Claude) + per-signal `FNR@0.70`.
  - **Layer 2 (Retrieval):** 3-mode ablation (`fts` vs. `fts+vec` vs. `fts+vec+judge`) measuring `Recall@5`, `MRR`, `Stale-Leak Rate`, `Abstention FPR`, `TOK/Q`, and p95 latency.
  - **Fair model comparison (`mem eval compare`):** Multiple judge and embedding models coexist in `mem.db` without colliding; `eval_runs` hashes both golden files so you can compare e.g. `Mammoth-1` vs. `Jev` vs. `Gemini` or `Qwen3-Embedding-0.6B` vs. `gemini-embedding-001` apples-to-apples.
- **Layer 3 pinned historical replay (`mem replay`):**
  - Checks out a detached temporary worktree at `<commit>^` and seeds an isolated `mem.db` strictly before the commit's timestamp to compare `amnesiac` vs. `mem_seeded` runs with zero temporal leakage.

```bash
# Bootstrap frozen golden sets (~35 min once)
mem eval bootstrap-turns --limit 150 --top 30
mem eval bootstrap-queries --top 25

# Run & compare setups
mem eval run --label "mammoth+qwen06b"
mem eval compare

# Inspect or run a pinned historical replay
mem replay list --repo-dir ~/dev/your-repo
mem replay run --repo-dir ~/dev/your-repo --commit <SHA> --dry-run
```

## Further Reading

- [`docs/canonical-memory-integration.md`](docs/canonical-memory-integration.md) — How `mem`, `pi-observational-memory`, and `pi-canonical-memory` fit together for long-lived Primes.
