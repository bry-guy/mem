#!/bin/sh
mem="$HOME/.local/bin/mem"
[ -x "$mem" ] && command -v jq >/dev/null || exit 0
input=$(jq -c '{transcript_path, session_id}') || exit 0
file=$(printf '%s' "$input" | jq -r '.transcript_path // empty')
id=$(printf '%s' "$input" | jq -r '.session_id // empty')
[ -f "$file" ] || exit 0
"$mem" refresh --file "$file" --session "$id" "$@" </dev/null >/dev/null 2>&1 &
exit 0
