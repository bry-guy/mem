package store

import (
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
