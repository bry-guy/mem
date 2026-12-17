# Harness differences

What each harness writes into its transcripts, where that differs, and what `mem` does about it. A running list: add a
row when a difference turns up, and mark it handled once ingest copes with it.

| Area | Claude Code | pi | In mem |
|---|---|---|---|
| Pasted text | Recent versions wrap a paste in `<pasted_content>` inside the user turn. Older turns have no marker; `~/.claude/history.jsonl` keeps their `pastedContents` | No marker: a paste reads as typed text | Tagged pastes get chunks of their own and are cut to 300 bytes for the judge. **Open:** pi pastes and older Claude pastes are judged and embedded as if typed; joining `history.jsonl` is not done |
| Compaction | A `compact_boundary` entry has a null `parentUuid`; its `logicalParentUuid` often names an entry never written to the file | A `compaction` entry sits in the `parentId` chain like any other entry | Handled: the Claude walk falls back to the last entry written before the boundary; pi needs nothing |
| Harness text in user turns | System reminders, skill bodies (`isMeta`), compaction summaries (`isCompactSummary`), task notifications and slash-command wrappers arrive as user turns | Extension output is a separate `custom_message` entry | Handled: stripped or skipped at ingest |
| API errors | Written as assistant turns from model `<synthetic>` ("out of usage credits", spend and rate limits, "No response requested.") | Marked `stopReason: "error"`; the error text sits in `errorMessage`, outside the content | Handled: Claude's `<synthetic>` turns are dropped; pi's never become text |
| When a turn reaches the Ledger | Tool completions (`PostToolUse` and `PostToolUseFailure`) request a refresh; `Stop` always flushes | `turn_end` requests a refresh after the transcript write; `agent_settled` always flushes | Background refreshes coalesce per transcript to at most once per minute during active work. With no event (e.g. a long tool call), the next event or final flush picks up the tail. Search does not wait for embeddings or opt-in judging (`MEM_AUTO_JUDGE=1`) |
| Judge catch-up | Stop releases the session's last tool turn | Settle releases the session's last tool turn | Ingest and embedding stay session-local. Automatic judging can retry recent turns across opted-in sessions with the same judge settings. A busy judge skips the pass, not the final turn's eligibility. See [automatic judge catch-up](../README.md#4-wire-claude-code-pi--herdr). |
