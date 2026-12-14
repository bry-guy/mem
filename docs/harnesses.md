# Harness differences

What each harness writes into its transcripts, where that differs, and what `mem` does about it. A running list: add a
row when a difference turns up, and mark it handled once ingest copes with it.

| Area | Claude Code | pi | In mem |
|---|---|---|---|
| Pasted text | Recent versions wrap a paste in `<pasted_content>` inside the user turn. Older turns have no marker; `~/.claude/history.jsonl` keeps their `pastedContents` | No marker: a paste reads as typed text | Tagged pastes get chunks of their own and are cut to 300 bytes for the judge. **Open:** pi pastes and older Claude pastes are judged and embedded as if typed; joining `history.jsonl` is not done |
| Compaction | A `compact_boundary` entry has a null `parentUuid`; its `logicalParentUuid` often names an entry never written to the file | A `compaction` entry sits in the `parentId` chain like any other entry | Handled: the Claude walk falls back to the last entry written before the boundary; pi needs nothing |
| Harness text in user turns | System reminders, skill bodies (`isMeta`), compaction summaries (`isCompactSummary`), task notifications and slash-command wrappers arrive as user turns | Extension output is a separate `custom_message` entry | Handled: stripped or skipped at ingest |
| API errors | Written as assistant turns from model `<synthetic>` ("out of usage credits", spend and rate limits, "No response requested.") | Marked `stopReason: "error"`; the error text sits in `errorMessage`, outside the content | Handled: Claude's `<synthetic>` turns are dropped; pi's never become text |
| When a turn reaches the Ledger | The Stop hook ingests when Claude stops: a long autonomous run arrives in one batch at its end | The extension ingests when a run settles | Both embed new turns right after each ingest; judging then is opt-in (`MEM_AUTO_JUDGE=1`) |
