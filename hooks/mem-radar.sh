#!/bin/sh
# Claude Code UserPromptSubmit auto-radar hook (parity with Pi's before_agent_start hook).
# Opt-in via MEM_RADAR=1; silent below abstention threshold or on error/timeout.
[ "${MEM_RADAR:-}" = "1" ] || exit 0
mem="${MEM_BIN:-$HOME/.local/bin/mem}"
[ -x "$mem" ] && command -v jq >/dev/null || exit 0

input=$(cat)
prompt=$(printf '%s' "$input" | jq -r '.prompt // empty' 2>/dev/null) || exit 0
[ "${#prompt}" -ge 12 ] || exit 0
prompt=$(printf '%s' "$prompt" | head -c 400)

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

if [ -n "$repo" ]; then
  out=$("$mem" radar --timeout 250ms --repo "$repo" "$prompt" 2>/dev/null) || exit 0
else
  out=$("$mem" radar --timeout 250ms "$prompt" 2>/dev/null) || exit 0
fi

[ -n "$out" ] || exit 0
printf '<mem_radar>\nRelevant prior Ledger pointers (use mem show only if needed):\n%s\n</mem_radar>\n' "$out"
exit 0
