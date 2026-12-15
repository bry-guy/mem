---
name: mem
description: Look up what earlier Claude Code and pi sessions decided, discovered, abandoned, or were redirected on through the `mem` Ledger (github.com/bry-guy/mem), and publish a Manifest state/handoff. Use before committing decisions, before starting an investigation, when hitting friction or redirects, when picking up work in an existing repo, and when finishing, parking, or handing off to another role.
---

# mem

`mem` (`~/.local/bin/mem`) indexes every Claude Code and pi transcript on this machine into a local Ledger (`mem.db`).
Pi exposes native tools (`mem_brief`, `mem_search`, `mem_show`, `mem_report`); Claude Code runs the same commands via
Bash (`--json` for structured output). Both harnesses keep the current session indexed and support automatic
`<mem_radar>` pointers when `MEM_RADAR=1`.

## When to search or brief (tied to judgment & Manifest transitions)

- **Before committing a decision or setting direction** (`commits_decision` / `sets_direction`): run `mem search` first
  to check for prior decisions, standing user preferences, or dead ends before proposing or locking in a choice.
- **Before starting a debugging or research investigation** (`establishes_finding`): run `mem search` first to check if
  an earlier session already diagnosed the root cause or established the fact.
- **When hitting friction or being redirected** (`signals_friction` / `redirects_or_overrules`): run `mem search` for
  prior constraints or earlier overruled paths before retrying the same approach.
- **When picking up work in an existing repo/project**: run `mem brief --active [--repo NAME]` (then `mem brief
  SESSION_ID`) before reading raw transcripts.
- **When `<mem_radar>` injects pointers**: inspect relevant turn IDs with `mem show TURN_ID [--window N]` instead of
  guessing from the snippet alone.
- **When finishing a unit of work, parking, or pausing for another role** (`DONE`, `PARTIAL`, `PARKED`, `NEEDS_YOU` /
  `awaits_role`): publish a terse Manifest with `mem report` (`status`, `goal`, `summary`, and `waiting_on`,
  `decisions`, `assumptions`, `evidence`, or `dead-ends` as applicable).

## Commands

- **Search prior work:** `mem search "QUERY" [--repo NAME] [--file PATH_SUBSTRING] [--limit 10]`
  (`--mode fts` if the local embedding server at `127.0.0.1:8081` is off).
- **Brief a session:** `mem brief --active [--repo NAME]` or `mem brief SESSION_ID`.
- **Read a turn verbatim:** `mem show TURN_ID [--window N]` using a `turn_id` from `brief`, `search`, or `<mem_radar>`.
- **Publish a Manifest:** `mem report --session SESSION_ID --status DONE|DONE_ASSUMPTIONS|PARTIAL|PARKED|STOPPED|NEEDS_YOU|ACTIVE --goal "..." [--summary "..." --waiting-on "..." --decisions "..." --assumptions "..." --evidence "..." --dead-ends "..."]`.

The Ledger holds transcripts verbatim: redact secrets from anything quoted out of it.
