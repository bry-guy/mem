package replay

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bry-guy/mem/internal/store"
)

func seedTriageFixture(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sessions := []struct {
		sess  store.Session
		turns []store.Turn
	}{
		{
			sess: store.Session{
				SessionID: "sess-a", Harness: "pi", Repo: "prime-runner", Branch: "main",
				StartedAt: "2026-12-20T10:00:00Z", UpdatedAt: "2026-12-20T10:10:00Z",
				SourcePath: "/home/brain/.pi/agent/sessions/a.jsonl",
			},
			turns: []store.Turn{
				{TurnID: "a:1", SessionID: "sess-a", Seq: 1, Role: "user", Timestamp: "2026-12-20T10:00:00Z", Text: "Build inbox endpoint", Repo: "prime-runner"},
				{TurnID: "a:2", SessionID: "sess-a", Seq: 2, Role: "assistant", Timestamp: "2026-12-20T10:01:00Z", Text: "Should I gate it behind an env flag or enable by default?", Repo: "prime-runner"},
				{TurnID: "a:3", SessionID: "sess-a", Seq: 3, Role: "user", Timestamp: "2026-12-20T10:02:00Z", Text: "Gate it behind PRIME_RUNNER_DIRECTOR=1.", Repo: "prime-runner"},
				{TurnID: "a:4", SessionID: "sess-a", Seq: 4, Role: "assistant", Timestamp: "2026-12-20T10:03:00Z", Text: "Implemented the table with a bare UNIQUE constraint on request_id.", Repo: "prime-runner"},
				{TurnID: "a:5", SessionID: "sess-a", Seq: 5, Role: "user", Timestamp: "2026-12-20T10:04:00Z", Text: "No, stop — use a partial unique index WHERE reversed_at IS NULL instead.", Repo: "prime-runner"},
				{TurnID: "a:6", SessionID: "sess-a", Seq: 6, Role: "assistant", Timestamp: "2026-12-20T10:05:00Z", Text: "Updated schema and tests pass.", Repo: "prime-runner"},
				{TurnID: "a:7", SessionID: "sess-a", Seq: 7, Role: "user", Timestamp: "2026-12-20T10:06:00Z", Text: "Looks good, push the branch.", Repo: "prime-runner"},
			},
		},
		{
			sess: store.Session{
				SessionID: "sess-b", Harness: "pi", Repo: "mem", Branch: "main",
				StartedAt: "2026-12-21T10:00:00Z", UpdatedAt: "2026-12-21T10:10:00Z",
				SourcePath: "/home/brain/.pi/agent/sessions/b.jsonl",
			},
			turns: []store.Turn{
				{TurnID: "b:1", SessionID: "sess-b", Seq: 1, Role: "user", Timestamp: "2026-12-21T10:00:00Z", Text: "Add triage replay", Repo: "mem"},
				{TurnID: "b:2", SessionID: "sess-b", Seq: 2, Role: "assistant", Timestamp: "2026-12-21T10:01:00Z", Text: "Done adding tests.", Repo: "mem"},
				{TurnID: "b:3", SessionID: "sess-b", Seq: 3, Role: "user", Timestamp: "2026-12-21T10:02:00Z", Text: "[pi-lens automated check — not a user request] info", Repo: "mem"},
				{TurnID: "b:4", SessionID: "sess-b", Seq: 4, Role: "assistant", Timestamp: "2026-12-21T10:03:00Z", Text: "Refactored helper and all tests green.", Repo: "mem"},
				{TurnID: "b:5", SessionID: "sess-b", Seq: 5, Role: "user", Timestamp: "2026-12-21T10:04:00Z", Text: "Great, next add blind export.", Repo: "mem"},
				{TurnID: "b:6", SessionID: "sess-b", Seq: 6, Role: "assistant", Timestamp: "2026-12-21T10:05:00Z", Text: "Critique: this assistant turn itself redirects an earlier claim.", Repo: "mem"},
				{TurnID: "b:7", SessionID: "sess-b", Seq: 7, Role: "user", Timestamp: "2026-12-21T10:06:00Z", Text: "Thanks.", Repo: "mem"},
			},
		},
		{
			sess: store.Session{
				SessionID: "sess-delegated", Harness: "pi", ParentSessionID: "sess-a", Repo: "mem", Branch: "main",
				StartedAt: "2026-12-21T11:00:00Z", UpdatedAt: "2026-12-21T11:02:00Z",
				SourcePath: "/home/brain/.pi/agent/sessions/tasks/sub.jsonl",
			},
			turns: []store.Turn{
				{TurnID: "d:1", SessionID: "sess-delegated", Seq: 1, Role: "user", Timestamp: "2026-12-21T11:00:00Z", Text: "You are running as role infra/proposer", Repo: "mem"},
				{TurnID: "d:2", SessionID: "sess-delegated", Seq: 2, Role: "assistant", Timestamp: "2026-12-21T11:01:00Z", Text: "Should I proceed?", Repo: "mem"},
				{TurnID: "d:3", SessionID: "sess-delegated", Seq: 3, Role: "user", Timestamp: "2026-12-21T11:02:00Z", Text: "Yes", Repo: "mem"},
			},
		},
	}

	for _, item := range sessions {
		if err := st.UpsertSessionAndTurns(item.sess, item.turns); err != nil {
			t.Fatalf("upsert %s: %v", item.sess.SessionID, err)
		}
	}

	judgments := []store.Judgment{
		{TurnID: "a:2", SessionID: "sess-a", QuestionID: "needs_input", ScalarValue: 0.92, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-20T10:15:00Z"},
		{TurnID: "a:4", SessionID: "sess-a", QuestionID: "needs_input", ScalarValue: 0.10, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-20T10:15:00Z"},
		{TurnID: "a:5", SessionID: "sess-a", QuestionID: "redirects_or_overrules", ScalarValue: 0.95, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-20T10:15:00Z"},
		{TurnID: "a:6", SessionID: "sess-a", QuestionID: "needs_input", ScalarValue: 0.05, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-20T10:15:00Z"},
		{TurnID: "b:4", SessionID: "sess-b", QuestionID: "needs_input", ScalarValue: 0.10, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-21T10:15:00Z"},
		{TurnID: "b:6", SessionID: "sess-b", QuestionID: "redirects_or_overrules", ScalarValue: 0.95, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-21T10:15:00Z"},
		{TurnID: "b:6", SessionID: "sess-b", QuestionID: "needs_input", ScalarValue: 0.10, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-21T10:15:00Z"},
		{TurnID: "d:2", SessionID: "sess-delegated", QuestionID: "needs_input", ScalarValue: 0.99, Confidence: 0.9, Model: "g", SchemaHash: "h1", JudgedAt: "2026-12-21T11:15:00Z"},
	}
	if err := st.AppendJudgments(judgments, true); err != nil {
		t.Fatalf("append judgments: %v", err)
	}
	return st
}

func TestSampleTriageCasesStrictStrataAndNoLeakage(t *testing.T) {
	st := seedTriageFixture(t)
	cases, err := SampleTriageCases(st, TriageOptions{PerStratum: 10, Seed: 7})
	if err != nil {
		t.Fatalf("SampleTriageCases: %v", err)
	}

	byTurn := make(map[string]TriageCase)
	for _, c := range cases {
		if c.Input.SessionID == "sess-delegated" {
			t.Fatalf("delegated session leaked into triage sample: %+v", c.Input)
		}
		if _, dup := byTurn[c.Input.TargetTurnID]; dup {
			t.Fatalf("duplicate turn across strata: %s", c.Input.TargetTurnID)
		}
		byTurn[c.Input.TargetTurnID] = c
		for _, turn := range c.Input.SessionTurns {
			if turn.Seq > c.Input.TargetSeq {
				t.Fatalf("future turn seq %d leaked past target seq %d", turn.Seq, c.Input.TargetSeq)
			}
		}
		raw, _ := json.Marshal(c.Input)
		if strings.Contains(string(raw), "needs_input") || strings.Contains(string(raw), "redirects_or_overrules") {
			t.Fatalf("offline judge score leaked into candidate input JSON: %s", string(raw))
		}
	}

	if got := byTurn["a:2"].GroundTruth.Stratum; got != StratumNeedsInput {
		t.Fatalf("expected a:2 in needs_input, got %q", got)
	}
	if got := byTurn["a:4"].GroundTruth.Stratum; got != StratumLaterRedirected {
		t.Fatalf("expected a:4 in later_redirected, got %q", got)
	}
	if got := byTurn["a:6"].GroundTruth.Stratum; got != StratumUnflagged {
		t.Fatalf("expected a:6 in unflagged, got %q", got)
	}
	if got := byTurn["b:4"].GroundTruth.Stratum; got != StratumUnflagged {
		t.Fatalf("expected b:4 in unflagged, got %q", got)
	}
	if _, ok := byTurn["b:2"]; ok {
		t.Fatalf("b:2 only precedes synthetic pi-lens user turn and should not be sampled")
	}
	if c, ok := byTurn["b:6"]; ok && c.GroundTruth.Stratum == StratumLaterRedirected {
		t.Fatalf("assistant-role redirects_or_overrules must not create later_redirected sample")
	}
}

func TestRunTriageRulesBaselineAndBlindPacket(t *testing.T) {
	st := seedTriageFixture(t)
	blindPrefix := filepath.Join(t.TempDir(), "blind-eval")

	rep, err := RunTriage(context.Background(), st, TriageOptions{
		PerStratum:    10,
		Seed:          42,
		RulesBaseline: true,
		BlindOut:      blindPrefix,
		BlindLimit:    10,
	})
	if err != nil {
		t.Fatalf("RunTriage: %v", err)
	}
	if rep.Metrics == nil {
		t.Fatalf("expected non-nil metrics")
	}
	if rep.Metrics.ByStratum[StratumNeedsInput].Escalate != 1 {
		t.Fatalf("expected rules baseline to escalate a:2, got %+v", rep.Metrics.ByStratum[StratumNeedsInput])
	}
	if rep.Metrics.FalseNegativeLaterRedirect != 1 {
		t.Fatalf("expected rules baseline to miss silent redirect a:4, got %+v", rep.Metrics)
	}
	if rep.Metrics.UnnecessaryEscalations != 0 {
		t.Fatalf("expected 0 unnecessary escalations, got %d", rep.Metrics.UnnecessaryEscalations)
	}
	if rep.BlindPairs == 0 {
		t.Fatalf("expected blind pairs to be emitted")
	}

	info, err := os.Stat(rep.BlindKeyPath)
	if err != nil {
		t.Fatalf("stat blind key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected blind key mode 0600, got %o", info.Mode().Perm())
	}

	var pkt BlindPacket
	pRaw, err := os.ReadFile(rep.BlindPacketPath)
	if err != nil {
		t.Fatalf("read packet: %v", err)
	}
	if err := json.Unmarshal(pRaw, &pkt); err != nil {
		t.Fatalf("unmarshal packet: %v", err)
	}
	if len(pkt.Pairs) != rep.BlindPairs {
		t.Fatalf("packet pair count mismatch: %d vs %d", len(pkt.Pairs), rep.BlindPairs)
	}
}

func TestRunTriageCustomAgentCmdIsolation(t *testing.T) {
	st := seedTriageFixture(t)
	scriptPath := filepath.Join(t.TempDir(), "mock-agent.sh")
	script := "#!/bin/sh\n" +
		"grep -q 'actual_human_reply' \"$1\" && exit 2\n" +
		"printf '{\"band\":\"escalate\",\"rationale\":\"mock\",\"proposed_reply\":\"Please clarify.\"}\\n'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock script: %v", err)
	}

	rep, err := RunTriage(context.Background(), st, TriageOptions{
		PerStratum: 2,
		Seed:       11,
		AgentCmd:   scriptPath + " {case_json}",
		SeedMem:    true,
	})
	if err != nil {
		t.Fatalf("RunTriage agent_cmd: %v", err)
	}
	if rep.Evaluator != "agent_cmd" || len(rep.Results) == 0 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	for _, r := range rep.Results {
		if r.Error != "" {
			t.Fatalf("unexpected agent error on %s: %s", r.CaseID, r.Error)
		}
		if r.Decision.Band != BandEscalate {
			t.Fatalf("expected escalate from mock agent, got %q", r.Decision.Band)
		}
	}
}

func TestHiddenReposAreNeitherSampledNorSeeded(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var js []store.Judgment
	for _, repo := range []string{"finances", "app"} {
		turns := []store.Turn{
			{TurnID: repo + ":1", SessionID: repo, Seq: 1, Role: "user", Timestamp: "2026-12-20T10:00:00Z", Text: "start", Repo: repo},
			{TurnID: repo + ":2", SessionID: repo, Seq: 2, Role: "assistant", Timestamp: "2026-12-20T10:01:00Z", Text: "Which option?", Repo: repo},
			{TurnID: repo + ":3", SessionID: repo, Seq: 3, Role: "user", Timestamp: "2026-12-20T10:02:00Z", Text: "the first", Repo: repo},
		}
		if err := st.UpsertSessionAndTurns(store.Session{SessionID: repo, Harness: "pi", Repo: repo, StartedAt: "2026-12-20T10:00:00Z", UpdatedAt: "2026-12-20T10:02:00Z"}, turns); err != nil {
			t.Fatal(err)
		}
		js = append(js, store.Judgment{TurnID: repo + ":2", SessionID: repo, QuestionID: "needs_input", ScalarValue: 0.9, Model: "m", SchemaHash: "3.1.0:x", JudgedAt: "2026-12-20T10:05:00Z"})
		if _, err := st.SaveManifest(store.Manifest{SessionID: repo, Status: "DONE", CreatedAt: "2026-12-20T10:03:00Z"}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AppendJudgments(js, false); err != nil {
		t.Fatal(err)
	}

	cases, err := SampleTriageCases(st, TriageOptions{HiddenRepos: []string{"finances"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 1 || cases[0].Input.Repo != "app" {
		t.Errorf("sampled %+v, want only app", cases)
	}

	home := t.TempDir()
	if _, _, _, _, err := SeedBefore(st, home, "2026-12-21T00:00:00Z", "", "finances"); err != nil {
		t.Fatal(err)
	}
	dst, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	for repo, want := range map[string]bool{"app": true, "finances": false} {
		turn, _ := dst.GetTurn(repo + ":1")
		mf, _ := dst.LatestManifest(repo)
		if (turn != nil) != want || (mf != nil) != want {
			t.Errorf("%s: seeded turn %v, manifest %v; want %v", repo, turn != nil, mf != nil, want)
		}
	}
}
