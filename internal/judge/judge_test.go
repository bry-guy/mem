package judge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bry-guy/mem/internal/store"
)

func TestOpenAIJudgeAndRunOverStore(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		resp := map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": `{"sets_direction":0.1,"redirects_or_overrules":0.92,"commits_decision":0.85,"supersedes_prior":0.88,"flags_assumption_or_risk":0.1,"verifies_with_evidence":0.05,"delivers_milestone":0.05,"signals_friction":0.1,"needs_evidence":0.05,"is_irreversible":0.02}`,
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	j := &OpenAIJudge{BaseURL: srv.URL + "/v1", Model: "qwen3-4b"}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s1", Harness: "pi", Repo: "mem", StartedAt: "2026-12-10T10:00:00Z", UpdatedAt: "2026-12-10T10:00:00Z",
	}, []store.Turn{
		{TurnID: "s1:1", SessionID: "s1", Seq: 1, Role: "user", Timestamp: "2026-12-10T10:00:00Z", Text: "Drop 5-file split, use single mem.db instead", ProseText: "Drop 5-file split, use single mem.db instead", Repo: "mem"},
	})

	r1, err := RunOverStore(context.Background(), st, j, RunOptions{})
	if err != nil || r1.TurnsJudged != 1 || r1.TurnsSkipped != 0 {
		t.Fatalf("RunOverStore 1: %+v err=%v", r1, err)
	}
	// Idempotent second run must skip already-judged turn for same (model, schema_hash).
	r2, err := RunOverStore(context.Background(), st, j, RunOptions{})
	if err != nil || r2.TurnsJudged != 0 || r2.TurnsSkipped != 1 {
		t.Fatalf("RunOverStore 2: %+v err=%v", r2, err)
	}

	js, err := st.GetTurnJudgments("s1:1")
	if err != nil || len(js) != len(Signals) {
		t.Fatalf("expected %d judgments, got %d err=%v", len(Signals), len(js), err)
	}
}

func TestAutomaticWindowAndPendingLimit(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess := store.Session{SessionID: "s1", Harness: "pi"}
	now := time.Now().UTC()
	turns := make([]store.Turn, autoLimit+3)
	for i := range turns {
		turns[i] = store.Turn{SessionID: sess.SessionID, TurnID: fmt.Sprintf("turn-%03d", i),
			Seq: i + 1, Role: "user", Timestamp: now.Format(time.RFC3339), ProseText: "A decision."}
	}
	turns[0].Timestamp = now.Add(-2 * autoWindow).Format(time.RFC3339)
	refresh := func() {
		t.Helper()
		if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
			t.Fatal(err)
		}
		if err := MarkAutoTurns(st, sess.SessionID, "local", true); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	if _, err := st.DB.Exec("UPDATE auto_judge_scope SET eligible_at = ? WHERE turn_id = ?", now.Add(-time.Hour).Unix(), turns[1].TurnID); err != nil {
		t.Fatal(err)
	}
	refresh()
	var firstSeen int64
	if err := st.DB.QueryRow("SELECT eligible_at FROM auto_judge_scope WHERE turn_id = ?", turns[1].TurnID).Scan(&firstSeen); err != nil || firstSeen != now.Add(-time.Hour).Unix() {
		t.Fatalf("refresh changed original eligibility: %d, %v", firstSeen, err)
	}
	if _, err := st.DB.Exec("UPDATE auto_judge_scope SET eligible_at = 0 WHERE turn_id = ?", turns[1].TurnID); err != nil {
		t.Fatal(err)
	}
	j := &HeuristicJudge{Model: "local"}
	for _, want := range []int{autoLimit, 1, 0} {
		res, err := RunOverStore(context.Background(), st, j, RunOptions{AutoScope: "local", ProseOnly: true})
		if err != nil || res.TurnsJudged != want {
			t.Fatalf("want %d pending turns judged; got %+v, %v", want, res, err)
		}
	}
	for _, turn := range turns[:2] {
		res, err := RunOverStore(context.Background(), st, j, RunOptions{TurnID: turn.TurnID})
		if err != nil || res.TurnsJudged != 1 {
			t.Fatalf("expected manual-only backfill for %s; got %+v, %v", turn.TurnID, res, err)
		}
	}
}

func TestDecisionsJudgeAdapter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/alpha/decisions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		var req struct {
			Model     string                    `json:"model"`
			State     map[string]any            `json:"state"`
			Questions map[string]map[string]any `json:"questions"`
			Provider  map[string]any            `json:"provider"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Provider["zdr"] != true {
			t.Errorf("provider routing not sent: %v", req.Provider)
		}
		if req.Model != "baseten/mammoth-1" || len(req.Questions) != len(Signals) {
			t.Errorf("unexpected request: model=%s qlen=%d", req.Model, len(req.Questions))
		}
		answers := make(map[string]any, len(Signals))
		for _, s := range Signals {
			val := 0.04
			if s.ID == "commits_decision" {
				val = 0.91
			}
			answers[s.ID] = map[string]any{"type": "noul", "noul": val}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer srv.Close()

	j := &DecisionsJudge{EndpointURL: srv.URL + "/api/alpha/decisions", Model: "baseten/mammoth-1", APIKey: "k", Provider: json.RawMessage(`{"zdr":true}`)}
	res, err := j.JudgeTurn(context.Background(), TurnInput{Turn: store.Turn{TurnID: "t1", Role: "user", ProseText: "Locked SQLite WAL"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scores["commits_decision"] != 0.91 {
		t.Fatalf("expected 0.91, got %v", res.Scores["commits_decision"])
	}
}

func TestGeminiDecisionsJudgeAdapter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/decisions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("x-goog-api-key") != "g-key" {
			t.Errorf("missing x-goog-api-key header: %q", r.Header.Get("x-goog-api-key"))
		}
		var req struct {
			Model     string                    `json:"model"`
			Input     string                    `json:"input"`
			Questions map[string]map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Model != "gemini-decision-2" || req.Input == "" || len(req.Questions) != len(Signals) {
			t.Errorf("unexpected request: model=%s input_len=%d qlen=%d", req.Model, len(req.Input), len(req.Questions))
		}
		answers := make(map[string]any, len(Signals))
		for _, s := range Signals {
			val := 0.03
			if s.ID == "needs_input" {
				val = 0.88
			}
			answers[s.ID] = map[string]any{"type": "noul", "confidence": 0.92, "noul": val}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}))
	defer srv.Close()

	j := &DecisionsJudge{EndpointURL: srv.URL + "/v1beta/decisions", Model: "gemini-decision-2", APIKey: "g-key", GeminiMode: true}
	res, err := j.JudgeTurn(context.Background(), TurnInput{Turn: store.Turn{TurnID: "t2", Role: "assistant", ProseText: "Ready to deploy — approve before I run?"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Scores["needs_input"] != 0.88 {
		t.Fatalf("expected 0.88, got %v", res.Scores["needs_input"])
	}
}
