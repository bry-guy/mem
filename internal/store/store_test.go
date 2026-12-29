package store

import (
	"fmt"
	"math"
	"testing"

	"github.com/bry-guy/mem/internal/prose"
)

func TestStoreWALFTSVecAndRebuild(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	var mode string
	if err := st.DB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected wal mode, got %q", mode)
	}

	sess := Session{
		SessionID: "sess-1",
		Harness:   "pi",
		Repo:      "demo-repo",
		Cwd:       "/tmp/demo",
		Branch:    "main",
		StartedAt: "2026-12-10T10:00:00Z",
		UpdatedAt: "2026-12-10T10:05:00Z",
	}
	turns := []Turn{
		{
			TurnID:       "sess-1:t1",
			SessionID:    "sess-1",
			Seq:          1,
			Role:         "user",
			Timestamp:    "2026-12-10T10:00:00Z",
			Text:         "Switch storage to a single SQLite WAL database with vec_cache",
			ProseText:    "Switch storage to a single SQLite WAL database with vec_cache",
			ProseHash:    "hash-t1",
			TouchedFiles: []string{"internal/store/store.go"},
			TokenEst:     14,
			Repo:         "demo-repo",
			Branch:       "main",
		},
		{
			TurnID:       "sess-1:t2",
			SessionID:    "sess-1",
			Seq:          2,
			Role:         "assistant",
			Timestamp:    "2026-12-10T10:01:00Z",
			Text:         "Implemented single SQLite database in store.go",
			ProseText:    "Implemented single SQLite database in store.go",
			ProseHash:    "hash-t2",
			TouchedFiles: []string{"internal/store/store.go"},
			TokenEst:     10,
			Repo:         "demo-repo",
			Branch:       "main",
		},
	}
	if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
		t.Fatalf("UpsertSessionAndTurns: %v", err)
	}

	// Verify FTS5
	var ftsID string
	if err := st.DB.QueryRow(`SELECT turn_id FROM turns_fts WHERE turns_fts MATCH 'vec_cache'`).Scan(&ftsID); err != nil {
		t.Fatalf("FTS5 match: %v", err)
	}
	if ftsID != "sess-1:t1" {
		t.Fatalf("expected sess-1:t1, got %s", ftsID)
	}

	// Verify sqlite-vec vec0 + vec_cache persistence across ResetDerived
	v1 := []float32{1, 0, 0, 0}
	v2 := []float32{0, 1, 0, 0}
	if err := st.PutVecCache(prose.Hash(turns[0].Text), "test-embed", v1); err != nil {
		t.Fatalf("PutVecCache: %v", err)
	}
	if err := st.PutVecCache(prose.Hash(turns[1].Text), "test-embed", v2); err != nil {
		t.Fatalf("PutVecCache: %v", err)
	}
	n, err := st.HydrateVecFromCache("test-embed")
	if err != nil || n != 2 {
		t.Fatalf("HydrateVecFromCache: n=%d err=%v", n, err)
	}
	var nearest string
	var dist float64
	err = st.DB.QueryRow(`SELECT chunk_id, distance FROM turns_vec WHERE embedding MATCH ? AND k = 1`, PackFloat32s(v1)).Scan(&nearest, &dist)
	if err != nil {
		t.Fatalf("vec0 knn: %v", err)
	}
	if nearest != "sess-1:t1#0" || dist > 1e-5 {
		t.Fatalf("unexpected vec0 result: chunk=%s dist=%f", nearest, dist)
	}

	// Replacing a turn's chunks removes the ones beyond its new count.
	if err := st.ReplaceTurnVecs(map[string][][]float32{"sess-1:t1": {v1, v2, v1}}); err != nil {
		t.Fatalf("ReplaceTurnVecs: %v", err)
	}
	if err := st.ReplaceTurnVecs(map[string][][]float32{"sess-1:t1": {v2}}); err != nil {
		t.Fatalf("ReplaceTurnVecs: %v", err)
	}
	var chunkCount int
	if err := st.DB.QueryRow(`SELECT count(*) FROM turns_vec WHERE chunk_id LIKE 'sess-1:t1#%'`).Scan(&chunkCount); err != nil {
		t.Fatalf("count chunks: %v", err)
	}
	if chunkCount != 1 {
		t.Fatalf("expected 1 chunk for sess-1:t1 after replace, got %d", chunkCount)
	}

	// Verify Manifests & Judgments survive ResetDerived via JSONL replay
	if _, err := st.SaveManifest(Manifest{
		SessionID: "sess-1",
		Status:    "DONE",
		Repo:      "demo-repo",
		Branch:    "main",
		Contract:  ManifestContract{Goal: "Single mem.db"},
	}, true); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
	if err := st.AppendJudgments([]Judgment{{
		SessionID:   "sess-1",
		TurnID:      "sess-1:t1",
		QuestionID:  "commits_decision",
		ScalarValue: 0.92,
		Confidence:  0.92,
		Probs:       map[string]float64{"yes": 0.92, "no": 0.08},
		Model:       "test-4b",
		SchemaHash:  "v1",
		JudgedAt:    "2026-12-10T10:02:00Z",
	}}, true); err != nil {
		t.Fatalf("AppendJudgments: %v", err)
	}
	if err := st.RecordTelemetry(TelemetryEvent{EventType: "mem_show", Repo: "demo-repo", TurnID: "sess-1:t1", ValueNum: 1}); err != nil {
		t.Fatalf("RecordTelemetry: %v", err)
	}

	if err := st.ResetDerived(); err != nil {
		t.Fatalf("ResetDerived: %v", err)
	}
	// vec_cache & telemetry must survive ResetDerived!
	if _, ok, err := st.GetVecCache(prose.Hash(turns[0].Text), "test-embed"); err != nil || !ok {
		t.Fatalf("vec_cache lost on ResetDerived: ok=%v err=%v", ok, err)
	}
	var telCount int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM telemetry`).Scan(&telCount)
	if telCount != 1 {
		t.Fatalf("telemetry lost on ResetDerived: %d", telCount)
	}

	// Re-ingest turns, replay logs, hydrate vectors
	if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	if rn, err := st.ReplayJudgmentsLog(); err != nil || rn != 1 {
		t.Fatalf("ReplayJudgmentsLog: %d %v", rn, err)
	}
	if mn, err := st.ReplayManifestsLog(); err != nil || mn != 1 {
		t.Fatalf("ReplayManifestsLog: %d %v", mn, err)
	}
	if hn, err := st.HydrateVecFromCache("test-embed"); err != nil || hn != 2 {
		t.Fatalf("re-hydrate vec: %d %v", hn, err)
	}
}

func TestJudgmentSchemaVersionSwitchingAndIsolation(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.UpsertSessionAndTurns(Session{
		SessionID: "s-ver",
		Harness:   "pi",
		Repo:      "mem",
		StartedAt: "2026-12-10T10:00:00Z",
		UpdatedAt: "2026-12-10T10:05:00Z",
	}, []Turn{
		{TurnID: "s-ver:1", SessionID: "s-ver", Seq: 1, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: "Both v1 and v2", ProseText: "Both v1 and v2"},
		{TurnID: "s-ver:2", SessionID: "s-ver", Seq: 2, Role: "assistant", Timestamp: "2026-12-10T10:01:00Z", Text: "Legacy v1 only", ProseText: "Legacy v1 only"},
	}); err != nil {
		t.Fatal(err)
	}

	// Turn 1 has both legacy v1 (hex hash without ':') and v2 ("2.0.0:aabbccdd"). Turn 2 has only legacy v1.
	if err := st.AppendJudgments([]Judgment{
		{SessionID: "s-ver", TurnID: "s-ver:1", QuestionID: "flags_assumption_or_risk", ScalarValue: 0.90, Model: "m", SchemaHash: "deadbeef12345678", JudgedAt: "2026-12-10T10:00:10Z"},
		{SessionID: "s-ver", TurnID: "s-ver:1", QuestionID: "commits_decision", ScalarValue: 0.70, Model: "m", SchemaHash: "deadbeef12345678", JudgedAt: "2026-12-10T10:00:10Z"},
		{SessionID: "s-ver", TurnID: "s-ver:1", QuestionID: "establishes_finding", ScalarValue: 0.93, Model: "m", SchemaHash: "2.0.0:aabbccdd", JudgedAt: "2026-12-15T10:00:10Z"},
		{SessionID: "s-ver", TurnID: "s-ver:2", QuestionID: "commits_decision", ScalarValue: 0.85, Model: "m", SchemaHash: "deadbeef12345678", JudgedAt: "2026-12-10T10:01:10Z"},
	}, false); err != nil {
		t.Fatal(err)
	}

	// Auto mode with preferred 2.0.0:aabbccdd -> turn 1 gets ONLY v2 (no v1 mix), turn 2 seamlessly falls back to legacy v1.
	autoMap, err := st.GetSessionJudgmentsFiltered("s-ver", "", "2.0.0:aabbccdd")
	if err != nil {
		t.Fatal(err)
	}
	if len(autoMap["s-ver:1"]) != 1 || autoMap["s-ver:1"][0].QuestionID != "establishes_finding" {
		t.Fatalf("auto mode mixed schemas on turn 1: %+v", autoMap["s-ver:1"])
	}
	if len(autoMap["s-ver:2"]) != 1 || autoMap["s-ver:2"][0].QuestionID != "commits_decision" {
		t.Fatalf("auto mode failed to fall back to v1 on turn 2: %+v", autoMap["s-ver:2"])
	}

	// Pinning "1.0.0" switches back to legacy v1 on both turns.
	v1Map, err := st.GetSessionJudgmentsFiltered("s-ver", "1.0.0", "2.0.0:aabbccdd")
	if err != nil {
		t.Fatal(err)
	}
	if len(v1Map["s-ver:1"]) != 2 || len(v1Map["s-ver:2"]) != 1 {
		t.Fatalf("pinned 1.0.0 mismatch: t1=%+v t2=%+v", v1Map["s-ver:1"], v1Map["s-ver:2"])
	}

	// Pinning "2.0.0" returns only v2 turns.
	v2Map, err := st.GetSessionJudgmentsFiltered("s-ver", "2.0.0", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(v2Map["s-ver:1"]) != 1 || len(v2Map["s-ver:2"]) != 0 {
		t.Fatalf("pinned 2.0.0 mismatch: t1=%+v t2=%+v", v2Map["s-ver:1"], v2Map["s-ver:2"])
	}
}

func TestVecPartitionCalibrationAndPrune(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed 60 synthetic vectors for active model clustered around a ~0.85 pairwise L2 distance, plus stale model rows.
	for i := range 60 {
		angle := float64(i) * (2 * math.Pi / 60.0)
		// Base component 0.75 + ring radius 0.66 -> unit norm, median pairwise L2 ~0.93 -> 0.98*med ~0.91.
		v := []float32{0.75, float32(0.66 * math.Cos(angle)), float32(0.66 * math.Sin(angle)), 0}
		if err := st.PutVecCache(fmt.Sprintf("h-%03d", i), "active-model", v); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PutVecCache("old-1", "old-model", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSessionAndTurns(Session{
		SessionID: "s-a", Harness: "pi", Repo: "repo-a", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:00:00Z",
	}, []Turn{
		{TurnID: "s-a:1", SessionID: "s-a", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: "alpha repo turn", ProseText: "alpha repo turn", ProseHash: prose.Hash("alpha repo turn"), Repo: "repo-a"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSessionAndTurns(Session{
		SessionID: "s-b", Harness: "pi", Repo: "repo-b", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:00:00Z",
	}, []Turn{
		{TurnID: "s-b:1", SessionID: "s-b", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: "beta repo turn", ProseText: "beta repo turn", ProseHash: prose.Hash("beta repo turn"), Repo: "repo-b"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.PutVecCache(prose.Hash("alpha repo turn"), "active-model", []float32{1, 0, 0, 0})
	_ = st.PutVecCache(prose.Hash("beta repo turn"), "active-model", []float32{1, 0, 0, 0})

	n, err := st.HydrateVecFromCache("active-model")
	if err != nil || n != 2 {
		t.Fatalf("HydrateVecFromCache: n=%d err=%v", n, err)
	}

	// Partitioned query for repo-b must return only repo-b even though repo-a has an identical vector.
	var cid, repo string
	if err := st.DB.QueryRow(`SELECT chunk_id, repo FROM turns_vec WHERE repo = ? AND embedding MATCH ? AND k = 1`,
		"repo-b", PackFloat32s([]float32{1, 0, 0, 0})).Scan(&cid, &repo); err != nil {
		t.Fatalf("partitioned knn: %v", err)
	}
	if cid != "s-b:1#0" || repo != "repo-b" {
		t.Fatalf("got chunk=%s repo=%s, want s-b:1#0 repo-b", cid, repo)
	}

	// Cutoff must calibrate below DefaultMaxVecDist on the clustered corpus.
	cutoff := st.VecDistCutoff()
	if cutoff <= 0.60 || cutoff >= DefaultMaxVecDist {
		t.Fatalf("expected calibrated cutoff in (0.60, %.2f), got %.4f", DefaultMaxVecDist, cutoff)
	}

	// PruneVecCache must drop only the unused model.
	pruned, err := st.PruneVecCache("active-model")
	if err != nil || pruned != 1 {
		t.Fatalf("PruneVecCache: pruned=%d err=%v", pruned, err)
	}
	if _, ok, _ := st.GetVecCache("old-1", "old-model"); ok {
		t.Fatalf("expected old-model entry to be pruned")
	}
	if _, ok, _ := st.GetVecCache("h-000", "active-model"); !ok {
		t.Fatalf("expected active-model entry to remain")
	}
}
