package search

import (
	"context"
	"strings"
	"testing"

	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

func TestHybridSearchAndSupersessionSuppression(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	t1Text := "We should split storage into five separate SQLite files for embeddings and turns"
	t2Text := "Stop splitting files: keep storage in one single SQLite WAL mem.db instead of five files"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s1:stale", SessionID: "s1", Seq: 1, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: t1Text, ProseText: prose.Strip(t1Text), ProseHash: prose.Hash(prose.Strip(t1Text)), Repo: "mem"},
		{TurnID: "s1:current", SessionID: "s1", Seq: 2, Role: "user", Timestamp: "2026-12-10T10:05:00Z", Text: t2Text, ProseText: prose.Strip(t2Text), ProseHash: prose.Hash(prose.Strip(t2Text)), Repo: "mem"},
	})

	emb := embed.NewLocalHashEmbedder("local-hash-64", 64)
	if _, err := embed.IndexTurns(context.Background(), st, emb, embed.IndexOptions{}); err != nil {
		t.Fatal(err)
	}

	// Mark turn 2 as superseding prior + committing decision.
	_ = st.AppendJudgments([]store.Judgment{
		{SessionID: "s1", TurnID: "s1:current", QuestionID: "supersedes_prior", ScalarValue: 0.94, Confidence: 0.94, Probs: map[string]float64{"yes": 0.94}, Model: "m", SchemaHash: "h", JudgedAt: "2026-12-10T10:06:00Z"},
		{SessionID: "s1", TurnID: "s1:current", QuestionID: "commits_decision", ScalarValue: 0.90, Confidence: 0.90, Probs: map[string]float64{"yes": 0.90}, Model: "m", SchemaHash: "h", JudgedAt: "2026-12-10T10:06:00Z"},
	}, false)

	hits, err := Run(context.Background(), st, Options{
		Query:    "storage SQLite files",
		Mode:     ModeFull,
		Limit:    5,
		Embedder: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].TurnID != "s1:current" {
		t.Fatalf("expected current decision first, got %s (stale=%+v)", hits[0].TurnID, hits)
	}
	if !hits[1].Superseded || hits[1].SupersededBy != "s1:current" {
		t.Fatalf("expected stale hit to be marked superseded by s1:current, got %+v", hits[1])
	}

	// Abstention test: completely unrelated query with threshold must return 0 hits.
	empty, err := Run(context.Background(), st, Options{
		Query:    "quantum astrophysics banana telescope",
		Mode:     ModeFull,
		Limit:    5,
		MinScore: 0.02,
		Embedder: emb,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected abstention (0 hits), got %+v", empty)
	}
}

func TestHitSnippetShowsMatchedChunk(t *testing.T) {
	long := strings.Repeat("filler words here ", 300) + "the sqlite-vec chunk join"
	tr := &store.Turn{TurnID: "s1:t2", Text: long, ProseText: prose.Strip(long)}
	if got := hitSnippet(tr, "s1:t2#1", 40); !strings.HasPrefix(got, "… ") || !strings.Contains(prose.Chunks(long)[1], strings.TrimSuffix(got[len("… "):], "…")) {
		t.Fatalf("chunk snippet = %q", got)
	}
	if got := hitSnippet(tr, "…the sqlite-vec chunk join", 160); got != "…the sqlite-vec chunk join" {
		t.Fatalf("fts snippet = %q", got)
	}
	if got := hitSnippet(tr, "", 20); !strings.HasPrefix(got, "filler") {
		t.Fatalf("default snippet = %q", got)
	}
}
