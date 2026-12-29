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

Agents are notoriously bad at self-reporting when they quietly guessed or got overruled ("sunk-cost rationalization"). So `mem` runs an unbiased external judge asynchronously over turns, scoring 11 domain-neutral signals + 2 triage gates:

- **Signals:** `sets_direction`, `redirects_or_overrules`, `commits_decision`, `supersedes_prior`, `establishes_finding`, `needs_input`, `delivers_milestone`, `verifies_with_evidence`, `states_assumption`, `flags_risk`, `signals_friction`
- **Triage gate:** `is_irreversible`

When you (or a coordinating agent) look up history:
- `mem brief` gives you the Manifest tip + the few turns that actually mattered—no transcript scrolling.
- `mem search` blends **FTS5 BM25 + file-path overlap + prose-only `sqlite-vec` embeddings** via Reciprocal Rank Fusion (turns holding every query word rank above turns holding some; each hit's snippet shows where it matched), boosts decisions/redirects/findings, and **penalizes turns superseded by a later `supersedes_prior` turn** so stale brainstorming stops leaking into new work.
- `mem show <TURN_ID> --window 1` hydrates verbatim prose on demand (and logs every call to telemetry so you can spot coordinators bloating on raw transcripts).
- `mem ui` opens a fast Brief-first TUI (and Herdr plugin) unifying live panes and historical sessions: starts on `Brief` (Manifest state + recent turning points), `m` to expand the full Manifest + Anchors, `Tab` to rotate `Brief → Decisions → Findings → History → Risks`, live preview as you scroll, `Enter` for a full context reader with before/after turns, `/` for global search, and `f` to flag any bad judgment straight into your eval set.

---

## Architecture & Storage

Everything lives under `~/.local/share/mem/` (overridable via `MEM_HOME`):

- **Durable logs (source of truth):**
  - Raw Pi (`~/.pi/agent/sessions/*/*.jsonl`) and Claude Code (`~/.claude/projects/*/*.jsonl`) transcripts (read-only).
  - `judgments.jsonl` — append-only, keyed by `(session_id, turn_id, model, schema_hash)`.
  - `manifests.jsonl` — append-only versioned Manifest revisions.
  - `eval/golden_turns.jsonl` & `eval/golden_queries.jsonl` — frozen local CI datasets.
- **Derived SQLite WAL DB (`mem.db`):**
  - `sessions`, `turns`, `turns_fts` (FTS5 BM25), `turns_vec` (`sqlite-vec` `vec0` over prose-only turns with code blocks/diffs/stdout stripped, one vector per chunk of at most 4000 bytes; pasted text is chunked apart from typed text, and a turn ranks by its nearest chunk), `judgments`, `manifests`, `git_merges`, `telemetry`, `eval_runs`.
  - Claude Code user turns keep only what was typed or pasted: its system reminders, background-task notices, slash-command and `!` output echoes, interrupt markers and compaction summaries are dropped at ingest, as are the API errors and usage-limit notices Claude Code writes as assistant turns. Pastes keep Claude Code's `<pasted_content>` tags, so the judge sees each paste cut to its start and end beside the words typed around it. A compacted session is read across all its compactions, not only from the last one.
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

The sweet spot on a laptop is **local embeddings** (sub-30 ms per query; a hosted embedder adds its round trip to auto-radar, up to `radar.embed_timeout_ms`, default 700) paired with a **hosted deterministic decision model** like `baseten/mammoth-1` or `typesafe/jev-1.14` on OpenRouter (~$0.10 / 1M input tokens, $0 output — a few dollars a *year* for solo dev volume):

```bash
# Local embeddings via llama.cpp (~500 MB RAM, ~20 ms/query on Apple Silicon)
brew install llama.cpp
llama-server \
  -hf Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0 \
  --embeddings --pooling last -c 16384 -ub 16384 \
  --host 127.0.0.1 --port 8081
```

`-ub` must hold one whole input. mem embeds a turn in chunks of at most 4000 bytes of prose, and cuts any input to
`embedder.max_input_bytes` (default 16000); a token is at least one byte, so that always fits a 16384-token context.
With `-c 4096 -ub 4096`, set `max_input_bytes` to 4000.

Configure `~/.local/share/mem/config.json` (keep secrets out of config files—pass API keys via env vars):

```json
{
  "judge": {
    "provider": "decisions",
    "base_url": "https://openrouter.ai/api/alpha/decisions",
    "model": "baseten/mammoth-1",
    "threshold": 0.65,
    "thresholds": {
      "flags_risk": 0.75
    }
  },
  "embedder": {
    "provider": "openai",
    "base_url": "http://127.0.0.1:8081/v1",
    "model": "Qwen3-Embedding-0.6B"
  },
  "radar": {
    "enabled": true,
    "threshold": 0.025,
    "limit": 5
  }
}
```

Other supported providers work out of the box via env or flags:
- **Google Gemini Decisions API** (`gemini-decision-2`, `$0.10 / 1M` input tokens, `$0` output, ~155ms median): `MEM_JUDGE_PROVIDER=gemini-decisions` + `GEMINI_API_KEY` (hits `POST https://generativelanguage.googleapis.com/v1beta/decisions`).
- **OpenRouter Decisions / System One** (`baseten/mammoth-1`, `google/gemini-decision-2`, `typesafe/jev-1.14`, `jaredpalmer/kev-4b`): `MEM_JUDGE_PROVIDER=decisions` + `OPENROUTER_API_KEY`. `judge.openrouter_provider` is sent verbatim as OpenRouter's [provider routing](https://openrouter.ai/docs/features/provider-routing) object, e.g. `{"zdr": true, "data_collection": "deny"}` for zero data retention.
- **Self-hosted Kev** (`python -m kev.serve --run jaredpalmer/kev-4b --port 8082`, `KEV_DTYPE=fp32` for repeatable scores): `"provider": "decisions"`, `"base_url": "http://127.0.0.1:8082/v1/systemone"`, and the `model` its `GET /v1/models` lists. `OPENROUTER_API_KEY` is only sent to OpenRouter; set `MEM_JUDGE_API_KEY` if the server uses `KEV_API_KEY`.
- **Google Gemini OpenAI-compat API** (generative fallback / embeddings): `MEM_JUDGE_PROVIDER=gemini` (`gemini-3.5-flash-lite`, `gemini-4-hydrogen`, etc.) & `MEM_EMBED_PROVIDER=gemini` (`gemini-embedding-001` / `gemini-embedding-2`) + `GEMINI_API_KEY`
- **Any OpenAI-compatible server** (`llama-server`, Ollama, vLLM, OpenRouter chat): `MEM_JUDGE_PROVIDER=openai` / `MEM_EMBED_PROVIDER=openai`

### 3. Capture Your Uncontaminated Baseline First (Phase 0)

Do this **before** installing agent hooks so your "before" numbers reflect your real baseline:

```bash
mem ingest
OPENROUTER_API_KEY=... mem judge --since 30d
mem embed --since 30d
mem stats --since 30d --export ~/.local/share/mem/baseline.json
```

### 4. Wire Claude Code, Pi & Herdr

Once `baseline.json` is locked, rebuild and install the matching CLI (`mise run build` and `mise run install`) before updating the plugins: version 0.2 uses `mem refresh`. Claude tool completions and pi turn ends refresh the Ledger during active runs, at most once a minute per transcript. Stop/settle always flushes. This is event-driven: a silent tool call does not wake a timer. Embedding and optional judging run in the background; their latency is separate from ingest.

```bash
# Install the Claude Code plugin and its mem skill
claude plugin marketplace add bry-guy/mem
claude plugin install mem@mem

# Try the Pi extension for one session first
pi -e ~/dev/mem/extensions/mem.ts

# Install globally as a Pi package (registers mem_brief, mem_search, mem_show, mem_report, the mem skill + async ingest)
pi install ~/dev/mem

# Optional: enable before_agent_start auto-radar & background judging (new turns are embedded after every ingest)
export MEM_RADAR=1
export MEM_AUTO_JUDGE=1

# Optional: link the Herdr plugin (a `briefing` popup pane running `mem ui`; sidebar tokens go under `--source mem`)
herdr plugin link ~/dev/mem
```

**Automatic judge catch-up** is off by default. With `MEM_AUTO_JUDGE=1`, a refresh makes eligible turns from that session available to other refreshes in the same mem home. Only turns dated within the past 24 hours qualify. Each pass tries up to 64 of the newest incomplete turns across opted-in sessions, for up to 24 hours from first eligibility. It uses the same provider, endpoint, model and provider routing settings. Complete judgments for the current model and schema are skipped before the limit. No pending work means no judge requests.

Only one judge pass runs per home, with up to four concurrent requests by default. A busy automatic pass skips instead of waiting; failed or skipped work can be picked up on the next eligible refresh. There is no timer. A concurrent manual `mem judge` reports that the judge is busy. Use `mem judge --session SESSION_ID` for explicit backfill, including older turns.

Herdr plugins can't bind keys; add one to `~/.config/herdr/config.toml`:

```toml
[[keys.command]]
key = "prefix+alt+m"
type = "popup"
command = "mem ui"
description = "mem briefing & ledger"
```

---

### 5. Share Between Machines (Optional)

Every machine keeps its own `mem.db`. `mem sync` exchanges turns, scores, vectors and Manifests as immutable files in S3-compatible buckets, so a turn is judged and embedded once. Sync is off until `config.json` has a `sync` block:

```json
"sync": {
  "host": "laptop",
  "endpoint": "https://s3.example.net",
  "region": "garage",
  "default_bucket": "mem-personal",
  "repos": { "infra": "mem-shared" },
  "credentials_file": "~/.config/mem/s3.json"
}
```

- **Buckets are the access boundary.** A session goes to its repo's bucket in `repos`, otherwise to `default_bucket`, and stays there until you `mem sync move` it. Without a `default_bucket`, unlisted repos are not uploaded. Give each machine a key for only the buckets it may read.
- **Private repos:** list a repo in the top-level `private_repos` and `mem search`, `brief`, `show`, radar, `mem replay` and the `mem eval` exports use its history only when run from inside that repo. It also never reaches `default_bucket`; give it its own bucket in `repos` to back it up. This keeps history from surfacing by accident. It is not a lock: any process running as you can still read `mem.db` and the transcripts, and `mem ui` shows everything.
- `credentials_file` holds `{"access_key_id": "...", "secret_access_key": "..."}`. `MEM_S3_ACCESS_KEY_ID` and `MEM_S3_SECRET_ACCESS_KEY` override it.
- Every machine must use the same embedding model; vectors from another model are ignored.
- Text shaped like a credential (private keys, provider tokens, `password=...`) is replaced with `[redacted]` before upload. This is a safety net, not a guarantee: anything typed into a session can reach every machine with that bucket's key.

```bash
mem sync push --dry-run   # sessions and turns per bucket, without contacting the server
mem sync                  # push and pull; the hooks do this after each turn
mem sync status
mem sync move --to mem-shared --repo app   # preview sharing history that is already in another bucket; --yes does it
mem sync pull --restore   # rebuild this machine's history on a new disk
```

## Measuring What Actually Matters

`mem` stays strictly scoped to two questions: **are you moving from in-the-loop to on-the-loop**, and **is `mem`'s own machinery working?**

- **Operational posture (`mem stats --compare baseline.json`):**
  - **Leverage Ratio:** `main` first-parent merges & agent turns ÷ total repo-wide human turns (with `demo` merges tracked alongside as a demo-to-ship yield diagnostic).
    `--compare` recounts the baseline's dates from the Ledger, so both periods are counted the same way. Subagent and role-run prompts aren't human turns. Run `mem ingest` first to pick up new merges.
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
- [`docs/harnesses.md`](docs/harnesses.md) — Where Claude Code's and pi's transcripts differ, and what `mem` still can't see in one of them.
