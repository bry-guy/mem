#!/bin/sh
# Claude Code UserPromptSubmit auto-radar hook (parity with Pi's before_agent_start hook).
# On by default (opt-out via MEM_RADAR=0 or radar.enabled=false); silent below abstention threshold or on error/timeout.
[ "${MEM_RADAR:-}" = "0" ] || [ "${MEM_RADAR:-}" = "false" ] && exit 0
mem="${MEM_BIN:-$HOME/.local/bin/mem}"
[ -x "$mem" ] && command -v jq >/dev/null || exit 0

input=$(cat)
prompt=$(printf '%s' "$input" | jq -r '.prompt // empty' 2>/dev/null) || exit 0
[ "${#prompt}" -ge 12 ] || exit 0
prompt=$(printf '%s' "$prompt" | head -c 400)

session_id=$(printf '%s' "$input" | jq -r '.session_id // empty' 2>/dev/null)
cwd=$(printf '%s' "$input" | jq -r '.cwd // empty' 2>/dev/null)
repo=""
if [ -n "$cwd" ]; then
  top=$(git -C "$cwd" rev-parse --show-toplevel 2>/dev/null)
  if [ -n "$top" ]; then
    repo=$(basename "$top")
  else
    repo=$(basename "$cwd")
  fi
fi

set -- radar --timeout 1500ms
[ -n "$repo" ] && set -- "$@" --repo "$repo"
[ -n "$session_id" ] && set -- "$@" --exclude-session "$session_id"
set -- "$@" "$prompt"

out=$("$mem" "$@" 2>/dev/null) || exit 0

[ -n "$out" ] || exit 0
printf '<mem_radar>\nRelevant prior Ledger pointers (use mem show only if needed):\n%s\n</mem_radar>\n' "$out"
exit 0
