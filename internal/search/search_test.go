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

func TestUnrelatedLaterSupersessionDoesNotPenalizeEarlierTopic(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	t1Text := "Keep pi-sync instead of switching to Mutagen for workspace mirroring"
	t2Text := "Drop kubectl token step from Phase 1 cluster checklist"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s-long", Harness: "pi", Repo: "brain", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T12:00:00Z",
	}, []store.Turn{
		{TurnID: "s-long:mutagen", SessionID: "s-long", Seq: 10, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: t1Text, ProseText: prose.Strip(t1Text), ProseHash: prose.Hash(prose.Strip(t1Text)), Repo: "brain"},
		{TurnID: "s-long:kubectl", SessionID: "s-long", Seq: 500, Role: "assistant", Timestamp: "2026-12-10T12:00:00Z", Text: t2Text, ProseText: prose.Strip(t2Text), ProseHash: prose.Hash(prose.Strip(t2Text)), Repo: "brain"},
	})
	_ = st.AppendJudgments([]store.Judgment{
		{SessionID: "s-long", TurnID: "s-long:kubectl", QuestionID: "supersedes_prior", ScalarValue: 0.95, Confidence: 0.95, Probs: map[string]float64{"yes": 0.95}, Model: "m", SchemaHash: "3.0.0:abc", JudgedAt: "2026-12-10T12:01:00Z"},
	}, false)

	hits, err := Run(context.Background(), st, Options{
		Query: "Mutagen workspace mirroring",
		Mode:  ModeFull,
		Limit: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].TurnID != "s-long:mutagen" {
		t.Fatalf("expected only mutagen hit, got %+v", hits)
	}
	if hits[0].Superseded {
		t.Fatalf("unrelated later supersession must not mark earlier topic superseded: %+v", hits[0])
	}
}

func TestLongRangeLooseMatchSupersessionDoesNotPenalizeEarlierMatch(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Both turns share a query keyword ("embedding") so both enter the candidate pool,
	// but the later turn is days/hundreds of turns away on a different topic.
	t1Text := "Keep local embedding server RAM low with sleep idle seconds"
	t2Text := "Stop prompting 1Password during embedding bucket rename"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s-multiweek", Harness: "pi", Repo: "mem", StartedAt: "2026-12-15T10:00:00Z", UpdatedAt: "2026-12-29T10:00:00Z",
	}, []store.Turn{
		{TurnID: "s-multiweek:ram", SessionID: "s-multiweek", Seq: 100, Role: "assistant", Timestamp: "2026-12-15T10:00:00Z", Text: t1Text, ProseText: prose.Strip(t1Text), ProseHash: prose.Hash(prose.Strip(t1Text)), Repo: "mem"},
		{TurnID: "s-multiweek:bucket", SessionID: "s-multiweek", Seq: 550, Role: "assistant", Timestamp: "2026-12-29T10:00:00Z", Text: t2Text, ProseText: prose.Strip(t2Text), ProseHash: prose.Hash(prose.Strip(t2Text)), Repo: "mem"},
	})
	_ = st.AppendJudgments([]store.Judgment{
		{SessionID: "s-multiweek", TurnID: "s-multiweek:bucket", QuestionID: "supersedes_prior", ScalarValue: 0.92, Confidence: 0.92, Probs: map[string]float64{"yes": 0.92}, Model: "m", SchemaHash: "3.0.0:abc", JudgedAt: "2026-12-29T10:01:00Z"},
	}, false)

	hits, err := Run(context.Background(), st, Options{
		Query: "local embedding server RAM low",
		Repo:  "mem",
		Mode:  ModeFull,
		Limit: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].TurnID != "s-multiweek:ram" {
		t.Fatalf("expected ram hit first, got %+v", hits)
	}
	if hits[0].Superseded {
		t.Fatalf("days-later turn must not supersede earlier topic: %+v", hits[0])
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

func TestAbstentionUsesPreJudgmentBaseScore(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Single-word weak FTS match gives baseScore = 1/(60+1) ~= 0.0164 (below MinScore 0.025).
	// Heavy judgment signals would boost hit.Score to ~0.036, which must NOT defeat MinScore abstention.
	text := "Tuning baroque instruments requires careful temperament selection"
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s-abs", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:00:00Z",
	}, []store.Turn{
		{TurnID: "s-abs:t1", SessionID: "s-abs", Seq: 1, Role: "assistant", Timestamp: "2026-12-10T10:00:00Z", Text: text, ProseText: prose.Strip(text), ProseHash: prose.Hash(prose.Strip(text)), Repo: "mem"},
	})
	_ = st.AppendJudgments([]store.Judgment{
		{SessionID: "s-abs", TurnID: "s-abs:t1", QuestionID: "commits_decision", ScalarValue: 0.99, Confidence: 0.99, Probs: map[string]float64{"yes": 0.99}, Model: "m", SchemaHash: "3.0.0:abc", JudgedAt: "2026-12-10T10:01:00Z"},
		{SessionID: "s-abs", TurnID: "s-abs:t1", QuestionID: "establishes_finding", ScalarValue: 0.99, Confidence: 0.99, Probs: map[string]float64{"yes": 0.99}, Model: "m", SchemaHash: "3.0.0:abc", JudgedAt: "2026-12-10T10:01:00Z"},
		{SessionID: "s-abs", TurnID: "s-abs:t1", QuestionID: "sets_direction", ScalarValue: 0.99, Confidence: 0.99, Probs: map[string]float64{"yes": 0.99}, Model: "m", SchemaHash: "3.0.0:abc", JudgedAt: "2026-12-10T10:01:00Z"},
	}, false)

	// Query shares only one word ("baroque"), so allWords is false and baseScore ~= 0.0164 < 0.025.
	hits, err := Run(context.Background(), st, Options{
		Query:    "baroque harpsichord meantone",
		Mode:     ModeFull,
		MinScore: 0.025,
		Limit:    5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected abstention when baseScore < MinScore despite judgment boost, got %+v", hits)
	}
}
