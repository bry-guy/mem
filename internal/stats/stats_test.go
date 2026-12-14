package stats

import (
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
	// Simulate lower mid-flight intervention rate to verify negative rounding works.
	rep2 := *rep
	rep2.Overall.MidFlightInterventionRate = 0.25
	cmp, err := Compare(&rep2, basePath)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.DeltaMidFlightInterventionRate != -0.75 {
		t.Fatalf("expected -0.75 delta, got %v", cmp.DeltaMidFlightInterventionRate)
	}
}
