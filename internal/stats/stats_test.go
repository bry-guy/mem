package stats

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/bry-guy/mem/internal/store"
)

func TestComputeExportAndCompare(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if err := st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "app", StartedAt: now, UpdatedAt: now,
	}, []store.Turn{
		{TurnID: "s1:1", SessionID: "s1", Seq: 1, Role: "user", Timestamp: now, Text: "Kickoff goal", TokenEst: 40, Repo: "app"},
		{TurnID: "s1:2", SessionID: "s1", Seq: 2, Role: "assistant", Timestamp: now, Text: "Built v1", TokenEst: 30, Repo: "app"},
		{TurnID: "s1:3", SessionID: "s1", Seq: 3, Role: "user", Timestamp: now, Text: "Redirect mid flight", TokenEst: 20, Repo: "app"},
		{TurnID: "s1:4", SessionID: "s1", Seq: 4, Role: "assistant", Timestamp: now, Text: "Fixed", TokenEst: 15, Repo: "app"},
		{TurnID: "s1:5", SessionID: "s1", Seq: 5, Role: "user", Timestamp: now, Text: "Looks good", TokenEst: 10, Repo: "app"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertGitMerges([]store.GitMerge{
		{Repo: "app", BranchKind: "main", SHA: "abc1", Timestamp: now, Subject: "feat: one"},
		{Repo: "app", BranchKind: "demo", SHA: "def1", Timestamp: now, Subject: "demo: one"},
		{Repo: "app", BranchKind: "demo", SHA: "def2", Timestamp: now, Subject: "demo: two"},
	})
	_ = st.RecordTelemetry(store.TelemetryEvent{EventType: "mem_show", Timestamp: now, Repo: "app", ValueNum: 1})
	_ = st.RecordTelemetry(store.TelemetryEvent{EventType: "triage_focus_sec", Timestamp: now, Repo: "app", ValueNum: 12.5})

	rep, err := Compute(st, Options{Since: "7d"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if rep.Overall.HumanTurns != 3 || rep.Overall.AgentTurns != 2 {
		t.Fatalf("unexpected turns: %+v", rep.Overall)
	}
	if rep.Overall.BoundaryHumanTurns != 2 || rep.Overall.MidFlightHumanTurns != 1 {
		t.Fatalf("expected 2 boundary + 1 mid-flight, got %+v", rep.Overall)
	}
	if rep.Overall.MainMerges != 1 || rep.Overall.DemoMerges != 2 || rep.Overall.DemoToShipYield != 0.5 {
		t.Fatalf("unexpected merges: %+v", rep.Overall)
	}
	if rep.Overall.HydrationRate != 0.5 || rep.Overall.TriageLatencySecAvg != 12.5 {
		t.Fatalf("unexpected telemetry: %+v", rep.Overall)
	}

	basePath := filepath.Join(dir, "baseline.json")
	if err := ExportJSON(rep, basePath); err != nil {
		t.Fatal(err)
	}
	// The baseline is recounted from the Ledger, so stale numbers in the file don't matter.
	stale := *rep
	stale.Overall.MidFlightInterventionRate = 99
	if err := ExportJSON(&stale, basePath); err != nil {
		t.Fatal(err)
	}
	rep2 := *rep
	rep2.Overall.MidFlightInterventionRate = 0.25
	cmp, err := Compare(st, &rep2, basePath)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.DeltaMidFlightInterventionRate != -0.75 {
		t.Fatalf("expected -0.75 delta, got %v", cmp.DeltaMidFlightInterventionRate)
	}
}

func TestComputeCountsOnlyWhatAHumanDid(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	add := func(id, entry, path string, turns ...[3]string) {
		t.Helper()
		var out []store.Turn
		for i, x := range turns {
			out = append(out, store.Turn{
				TurnID: fmt.Sprintf("%s:%s%d", id, entry, i), SessionID: id, Seq: i, Role: x[0], Timestamp: x[1], Text: x[2], Repo: "app",
			})
		}
		sess := store.Session{SessionID: id, Harness: "pi", Repo: "app", StartedAt: turns[0][1], UpdatedAt: turns[0][1], SourcePath: path}
		if err := st.UpsertSessionAndTurns(sess, out); err != nil {
			t.Fatal(err)
		}
	}
	const before, in, after = "2026-11-10T00:00:00Z", "2026-11-20T00:00:00Z", "2026-12-20T00:00:00Z"
	human := [][3]string{
		{"user", before, "kickoff"}, {"assistant", before, "ok"},
		{"user", in, "steer"}, {"assistant", in, "ok"},
		{"user", in, "last word"}, {"assistant", in, "done"},
	}
	add("human", "h", "/s/human.jsonl", human...)
	add("human-copy", "h", "/s/human-copy.jsonl", human...)
	add("sub", "s", "/s/human/tasks/sub.jsonl", [3]string{"user", in, "explore"}, [3]string{"assistant", in, "found"})
	add("role", "r", "/s/role.jsonl", [3]string{"user", in, "You are running as role a/b for project c."}, [3]string{"assistant", in, "done"})
	add("later", "l", "/s/later.jsonl", [3]string{"user", after, "kickoff"})
	if err := st.UpsertGitMerges([]store.GitMerge{
		{Repo: "app", BranchKind: "main", SHA: "same", Timestamp: in},
		{Repo: "app-alias", BranchKind: "main", SHA: "same", Timestamp: in},
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := Compute(st, Options{Since: "2026-11-15", Until: "2026-12-14"})
	if err != nil {
		t.Fatal(err)
	}
	o := rep.Overall
	if o.Sessions != 1 || o.HumanTurns != 2 || o.AgentTurns != 2 || o.MainMerges != 1 {
		t.Errorf("want 1 session, 2 human turns, 2 agent turns and 1 merge, got %+v", o)
	}
	if o.DelegatedSessions != 2 || o.DelegatedAgentTurns != 2 {
		t.Errorf("want the subagent and the role run counted as delegated, got %+v", o)
	}
	if o.MidFlightHumanTurns != 1 || o.BoundaryHumanTurns != 1 {
		t.Errorf("want the session's last message counted as its end even with a reply after it, got %+v", o)
	}
}
