package eval

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/judge"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

func TestEvalLayers1And2(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	staleTxt := "We propose splitting memory storage across five separate database files"
	currTxt := "Stop splitting database files: locked single SQLite WAL mem.db instead of five files"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s1:stale", SessionID: "s1", Seq: 1, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: staleTxt, ProseText: prose.Strip(staleTxt), ProseHash: prose.Hash(prose.Strip(staleTxt)), Repo: "mem"},
		{TurnID: "s1:curr", SessionID: "s1", Seq: 2, Role: "user", Timestamp: "2026-12-10T10:05:00Z", Text: currTxt, ProseText: prose.Strip(currTxt), ProseHash: prose.Hash(prose.Strip(currTxt)), Repo: "mem"},
	})

	hj := &judge.HeuristicJudge{Model: "heuristic-v1"}
	if _, err := judge.RunOverStore(context.Background(), st, hj, judge.RunOptions{}); err != nil {
		t.Fatal(err)
	}
	emb := embed.NewLocalHashEmbedder("local-hash-64", 64)
	if _, err := embed.IndexTurns(context.Background(), st, emb, embed.IndexOptions{}); err != nil {
		t.Fatal(err)
	}

	turnsPath := filepath.Join(dir, "eval", "golden_turns.jsonl")
	queriesPath := filepath.Join(dir, "eval", "golden_queries.jsonl")

	_ = AppendGoldenTurn(turnsPath, GoldenTurn{
		TurnID:  "s1:curr",
		Labels:  map[string]int{"redirects_or_overrules": 1, "commits_decision": 1, "supersedes_prior": 1, "signals_friction": 0},
		Holdout: true,
	})
	_ = AppendGoldenQuery(queriesPath, GoldenQuery{
		QueryID:              "q1",
		Bucket:               "supersession",
		Query:                "database files memory storage",
		ExpectedTurnIDs:      []string{"s1:curr"},
		ForbiddenStaleTurnID: "s1:stale",
	})
	_ = AppendGoldenQuery(queriesPath, GoldenQuery{
		QueryID: "neg1",
		Bucket:  "abstention",
		Query:   "quantum superconducting espresso telemetry",
	})

	rep, err := Run(context.Background(), st, hj, emb, turnsPath, queriesPath, 0.02)
	if err != nil {
		t.Fatalf("eval.Run: %v", err)
	}
	if rep.Judge == nil || rep.Judge.HoldoutTurns != 1 {
		t.Fatalf("unexpected judge eval: %+v", rep.Judge)
	}
	if len(rep.Retrieval) != 3 {
		t.Fatalf("expected 3 ablation modes, got %d", len(rep.Retrieval))
	}
	full := rep.Retrieval[2]
	if full.RecallAt5 != 1.0 || full.StaleLeakRate != 0.0 || full.AbstentionFPR != 0.0 {
		t.Fatalf("expected perfect full-mode retrieval/supersession/abstention, got %+v", full)
	}
	if rep.Judge.ByHarness["pi"] == 0 && len(rep.Judge.ByHarness) == 0 {
		t.Fatalf("expected cross-harness Brier breakdown, got %+v", rep.Judge.ByHarness)
	}
}

type constantJudge struct {
	model string
	val   float64
}

func (c constantJudge) ModelID() string { return c.model }
func (c constantJudge) JudgeTurn(_ context.Context, _ judge.TurnInput) (*judge.Result, error) {
	scores := map[string]float64{}
	probs := map[string]map[string]float64{}
	for _, s := range judge.Signals {
		scores[s.ID] = c.val
		probs[s.ID] = map[string]float64{"yes": c.val, "no": 1 - c.val}
	}
	return &judge.Result{Model: c.model, SchemaHash: judge.SchemaHash(), Scores: scores, Probs: probs}, nil
}

func TestFairMultiModelIsolationAndCompare(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	staleTxt := "We propose splitting memory storage across five separate database files"
	currTxt := "Stop splitting database files: locked single SQLite WAL mem.db instead of five files"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s1:stale", SessionID: "s1", Seq: 1, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: staleTxt, ProseText: prose.Strip(staleTxt), ProseHash: prose.Hash(prose.Strip(staleTxt)), Repo: "mem"},
		{TurnID: "s1:curr", SessionID: "s1", Seq: 2, Role: "user", Timestamp: "2026-12-10T10:05:00Z", Text: currTxt, ProseText: prose.Strip(currTxt), ProseHash: prose.Hash(prose.Strip(currTxt)), Repo: "mem"},
	})

	// Store two DIFFERENT judge models AND two DIFFERENT embedder models in the SAME mem.db.
	goodJ := &judge.HeuristicJudge{Model: "judge-good"}
	badJ := constantJudge{model: "judge-bad", val: 0.01}
	_, _ = judge.RunOverStore(context.Background(), st, goodJ, judge.RunOptions{})
	_, _ = judge.RunOverStore(context.Background(), st, badJ, judge.RunOptions{})

	embA := embed.NewLocalHashEmbedder("embed-64", 64)
	embB := embed.NewLocalHashEmbedder("embed-32", 32)
	_, _ = embed.IndexTurns(context.Background(), st, embA, embed.IndexOptions{})
	_, _ = embed.IndexTurns(context.Background(), st, embB, embed.IndexOptions{})

	turnsPath := filepath.Join(dir, "eval", "golden_turns.jsonl")
	queriesPath := filepath.Join(dir, "eval", "golden_queries.jsonl")
	_ = AppendGoldenTurn(turnsPath, GoldenTurn{
		TurnID: "s1:curr", Labels: map[string]int{"supersedes_prior": 1, "commits_decision": 1}, Holdout: true,
	})
	_ = AppendGoldenQuery(queriesPath, GoldenQuery{
		QueryID: "q1", Bucket: "supersession", Query: "database files memory storage",
		ExpectedTurnIDs: []string{"s1:curr"}, ForbiddenStaleTurnID: "s1:stale",
	})

	rGood, err := Run(context.Background(), st, goodJ, embA, turnsPath, queriesPath, 0.02)
	if err != nil {
		t.Fatal(err)
	}
	rGood.Label = "good+64"
	if err := SaveRun(st, rGood); err != nil {
		t.Fatal(err)
	}

	rBad, err := Run(context.Background(), st, badJ, embB, turnsPath, queriesPath, 0.02)
	if err != nil {
		t.Fatal(err)
	}
	rBad.Label = "bad+32"
	if err := SaveRun(st, rBad); err != nil {
		t.Fatal(err)
	}

	// Verify zero cross-model bleeding: judge-bad must NOT inherit judge-good's supersession suppression!
	if rGood.Judge.OverallBrier >= rBad.Judge.OverallBrier {
		t.Fatalf("expected judge-good Brier < judge-bad Brier: good=%.4f bad=%.4f", rGood.Judge.OverallBrier, rBad.Judge.OverallBrier)
	}
	if rGood.Retrieval[2].StaleLeakRate != 0.0 || rBad.Retrieval[2].StaleLeakRate != 1.0 {
		t.Fatalf("expected isolated supersession: good_leak=%.2f bad_leak=%.2f", rGood.Retrieval[2].StaleLeakRate, rBad.Retrieval[2].StaleLeakRate)
	}
	if rGood.GoldenTurnsHash != rBad.GoldenTurnsHash || rGood.GoldenQueriesHash != rBad.GoldenQueriesHash {
		t.Fatalf("dataset hashes must match for fair comparison")
	}

	saved, err := LoadSavedRuns(st, 10)
	if err != nil || len(saved) != 2 {
		t.Fatalf("LoadSavedRuns: len=%d err=%v", len(saved), err)
	}
}

func TestEvalRunsJSONLPersistenceAndMerge(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	logPath := filepath.Join(dir, "eval", "eval_runs.jsonl")
	r1 := &EvalReport{RunID: "eval-1", Label: "run-1", RanAt: "2026-12-16T10:00:00Z", Machine: "mbp-personal", JudgeModel: "gemini-decision-2"}
	r2 := &EvalReport{RunID: "eval-2", Label: "run-2", RanAt: "2026-12-16T11:00:00Z", Machine: "mbp-work", JudgeModel: "baseten/mammoth-1"}

	if err := SaveRunWithLog(st, logPath, r1); err != nil {
		t.Fatal(err)
	}
	if err := appendJSONL(logPath, r2); err != nil {
		t.Fatal(err)
	}

	// Merge from both SQLite and eval_runs.jsonl, deduping r1 and picking up r2 from the log alone.
	merged, err := LoadSavedRunsWithLog(st, logPath, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged runs, got %d", len(merged))
	}
	if merged[0].RunID != "eval-2" || merged[0].Machine != "mbp-work" {
		t.Fatalf("expected newest run eval-2 first with machine mbp-work, got %+v", merged[0])
	}
	if merged[1].RunID != "eval-1" || merged[1].Machine != "mbp-personal" {
		t.Fatalf("expected eval-1 second, got %+v", merged[1])
	}
}
