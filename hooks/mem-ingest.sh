#!/bin/sh
# Claude Code Stop hook: adds this session's transcript to mem's Ledger (github.com/bry-guy/mem) when a turn ends,
# then embeds its new turns, as mem's pi extension does when a run settles. Runs detached so the turn never waits on
# it; judges the session too when MEM_AUTO_JUDGE is 1. Does nothing where mem or jq isn't installed.
mem="$HOME/.local/bin/mem"
[ -x "$mem" ] && command -v jq >/dev/null || exit 0
input=$(cat)
file=$(printf '%s' "$input" | jq -r '.transcript_path // empty')
id=$(printf '%s' "$input" | jq -r '.session_id // empty')
[ -f "$file" ] || exit 0
(
	"$mem" ingest --file "$file" --no-git
	[ -n "$id" ] || exit 0
	"$mem" embed --session "$id"
	[ "$MEM_AUTO_JUDGE" = 1 ] && "$mem" judge --session "$id"
) </dev/null >/dev/null 2>&1 &
exit 0
