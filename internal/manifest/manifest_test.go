package manifest

import (
	"testing"

	"github.com/bry-guy/mem/internal/store"
)

func TestFormatHerdrTokenAndBuildBrief(t *testing.T) {
	m := &store.Manifest{
		Status: "DONE",
		Contract: store.ManifestContract{
			Goal:        "Build mem",
			Assumptions: []string{"SQLite WAL sufficient", "Single host"},
		},
	}
	if tok := FormatHerdrToken(m); tok != "DONE (ASSUMPTIONS:2)" {
		t.Fatalf("got %q", tok)
	}
	if tok := FormatHerdrToken(&store.Manifest{Status: "NEEDS_YOU"}); tok != "NEEDS YOU" {
		t.Fatalf("got %q", tok)
	}

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", Branch: "main", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s1:1", SessionID: "s1", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: "Use single SQLite DB", ProseText: "Use single SQLite DB", Repo: "mem"},
	})
	_, _ = st.SaveManifest(store.Manifest{SessionID: "s1", Status: "DONE", Repo: "mem", Contract: store.ManifestContract{Goal: "Single DB"}}, true)
	_ = st.AppendJudgments([]store.Judgment{{
		SessionID: "s1", TurnID: "s1:1", QuestionID: "commits_decision", ScalarValue: 0.91, Confidence: 0.91, Probs: map[string]float64{"yes": 0.91}, Model: "test", SchemaHash: "v1", JudgedAt: "2026-12-10T10:01:00Z",
	}}, false)

	brief, err := BuildBrief(st, "s1", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if brief.Manifest == nil || brief.Manifest.Contract.Goal != "Single DB" {
		t.Fatalf("missing manifest in brief: %+v", brief)
	}
	if len(brief.KeyTurns) != 1 || brief.KeyTurns[0].TurnID != "s1:1" {
		t.Fatalf("expected key turn s1:1, got %+v", brief.KeyTurns)
	}
}
