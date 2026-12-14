package embed

import (
	"context"
	"testing"

	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

func TestIndexTurnsCacheHitAndVecTable(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	p1 := prose.Strip("Use SQLite WAL with persistent vec_cache")
	p2 := prose.Strip("We use Herdr sidebar tokens under 80 chars")
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:01:00Z",
	}, []store.Turn{
		{TurnID: "s1:1", SessionID: "s1", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: p1, ProseText: p1, ProseHash: prose.Hash(p1), Repo: "mem"},
		{TurnID: "s1:2", SessionID: "s1", Seq: 2, Role: "user", Timestamp: "2026-12-10T10:01:00Z", Text: p2, ProseText: p2, ProseHash: prose.Hash(p2), Repo: "mem"},
	})

	emb := NewLocalHashEmbedder("local-hash-64", 64)
	r1, err := IndexTurns(context.Background(), st, emb, IndexOptions{})
	if err != nil {
		t.Fatalf("IndexTurns 1: %v", err)
	}
	if r1.Computed != 2 || r1.Indexed != 2 || r1.CacheHits != 0 {
		t.Fatalf("unexpected r1: %+v", r1)
	}

	// Second run must hit vec_cache with 0 new embeddings computed.
	r2, err := IndexTurns(context.Background(), st, emb, IndexOptions{})
	if err != nil {
		t.Fatalf("IndexTurns 2: %v", err)
	}
	if r2.Computed != 0 || r2.CacheHits != 2 || r2.Indexed != 2 {
		t.Fatalf("expected 2 cache hits and 0 computed, got %+v", r2)
	}
}
