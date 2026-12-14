package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestIndexTurnsChunksLongTurnAndSurvivesReingest(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var paste strings.Builder
	for i := range 1500 {
		fmt.Fprintf(&paste, "frame %d ", i)
	}
	text := `<pasted_content id="p">` + paste.String() + "</pasted_content> why does the parser drop turns?"
	pt := prose.Strip(text)
	sess := store.Session{SessionID: "s1", Harness: "claude", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:00:00Z"}
	turns := []store.Turn{{TurnID: "s1:1", SessionID: "s1", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: text, ProseText: pt, ProseHash: prose.Hash(pt), Repo: "mem"}}
	if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
		t.Fatal(err)
	}
	chunks := len(prose.Chunks(text))
	if chunks < 3 {
		t.Fatalf("expected the paste to need several chunks, got %d", chunks)
	}

	emb := NewLocalHashEmbedder("local-hash-64", 64)
	countJoined := func() int {
		var n int
		if err := st.DB.QueryRow(`SELECT count(*) FROM turns_vec v JOIN turns t ON t.turn_id = substr(v.chunk_id, 1, instr(v.chunk_id, '#') - 1)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The first run creates turns_vec and fills it from the cache; the second replaces the turn's chunks in place.
	for run := 1; run <= 2; run++ {
		r, err := IndexTurns(context.Background(), st, emb, IndexOptions{})
		if err != nil {
			t.Fatalf("IndexTurns %d: %v", run, err)
		}
		if r.Indexed != 1 || r.Computed+r.CacheHits != chunks {
			t.Fatalf("run %d: unexpected result %+v for %d chunks", run, r, chunks)
		}
		if n := countJoined(); n != chunks {
			t.Fatalf("run %d: %d vectors, want %d", run, n, chunks)
		}
	}

	// Re-ingesting the session gives the turn a new rowid; its vectors still join by turn id.
	if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
		t.Fatal(err)
	}
	if n := countJoined(); n != chunks {
		t.Fatalf("after re-ingest: %d vectors join, want %d", n, chunks)
	}
}

func TestOpenAIEmbedderCutsLongInput(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		got = req.Input
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	e := &OpenAIEmbedder{BaseURL: srv.URL, Model: "m", MaxInputBytes: 4}
	// The 4-byte cut splits "é" (bytes 3-4 of "aaaé"), which must be dropped rather than sent as invalid UTF-8.
	if _, err := e.Embed(context.Background(), []string{"short", "aaaé tail", "ok"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "shor" || got[1] != "aaa" || got[2] != "ok" {
		t.Fatalf("unexpected inputs sent: %q", got)
	}
}
