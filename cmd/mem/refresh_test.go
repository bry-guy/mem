package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bry-guy/mem/internal/store"
)

const refreshFirstTurn = "Let's compare storage options."

func TestRefreshPulseThrottleAndFinal(t *testing.T) {
	home := refreshTestHome(t)
	file := refreshTestTranscript(t, home, "pulse")
	runRefreshTest(t, home, file, "pulse")
	st := refreshTestStore(t, home)
	assertRefreshTurns(t, st, "pulse", refreshFirstTurn)
	if got := refreshTestJudgments(t, st, "pulse"); len(got) != 0 {
		t.Fatalf("default pulse judged turns: %+v", got)
	}

	prior := store.Judgment{
		SessionID: "pulse", TurnID: "pulse:u1", QuestionID: "commits_decision",
		ScalarValue: 0.75, Confidence: 0.75, Probs: map[string]float64{"yes": 0.75, "no": 0.25},
		Model: "fixture", SchemaHash: "v1", JudgedAt: "2026-01-01T10:00:02Z",
	}
	if err := st.AppendJudgments([]store.Judgment{prior}, true); err != nil {
		t.Fatal(err)
	}

	appendRefreshTestTranscript(t, file, `{"type":"message","id":"u2","parentId":"u1","timestamp":"2026-01-01T10:00:03Z","message":{"role":"user","content":"Decided to use SQLite WAL."}}
`)
	for i := 0; i < 2; i++ {
		runRefreshTest(t, home, file, "pulse")
		assertRefreshTurns(t, st, "pulse", refreshFirstTurn)
	}

	runRefreshTest(t, home, file, "pulse", "--final")
	assertRefreshTurns(t, st, "pulse", refreshFirstTurn, "Decided to use SQLite WAL.")
	want := map[string][]store.Judgment{prior.TurnID: {prior}}
	if got := refreshTestJudgments(t, st, "pulse"); !reflect.DeepEqual(got, want) {
		t.Fatalf("default final should preserve only the earlier judgment: got %+v, want %+v", got, want)
	}
}

func TestRefreshRecoversIncompleteTrailingJSONL(t *testing.T) {
	home := refreshTestHome(t)
	file := refreshTestTranscript(t, home, "partial")
	appendRefreshTestTranscript(t, file, `{"type":"message","id":"u2","parentId":"u1","timestamp":"2026-01-01T10:00:03Z","message":{"role":"user","content":"Decided to use `)

	runRefreshTest(t, home, file, "partial")
	st := refreshTestStore(t, home)
	assertRefreshTurns(t, st, "partial", refreshFirstTurn)

	appendRefreshTestTranscript(t, file, "SQLite WAL.\"}}\n")
	runRefreshTest(t, home, file, "partial", "--final")
	assertRefreshTurns(t, st, "partial", refreshFirstTurn, "Decided to use SQLite WAL.")
}

func TestRefreshThrottlesSessionsIndependently(t *testing.T) {
	home := refreshTestHome(t)
	first := refreshTestTranscript(t, home, "first")
	second := refreshTestTranscript(t, home, "second")

	runRefreshTest(t, home, first, "first")
	runRefreshTest(t, home, second, "second")

	st := refreshTestStore(t, home)
	assertRefreshTurns(t, st, "first", refreshFirstTurn)
	assertRefreshTurns(t, st, "second", refreshFirstTurn)

	locks, err := os.ReadDir(filepath.Join(home, "refresh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range locks {
		ago := time.Now().Add(-time.Minute)
		if err := os.Chtimes(filepath.Join(home, "refresh", l.Name()), ago, ago); err != nil {
			t.Fatal(err)
		}
	}
	appendRefreshTestTranscript(t, first, `{"type":"message","id":"u2","parentId":"u1","message":{"role":"user","content":"Still working."}}
`)
	runRefreshTest(t, home, first, "first")
	assertRefreshTurns(t, st, "first", refreshFirstTurn, "Still working.")
}

func TestRefreshPulseAutoJudgesWhenEnabled(t *testing.T) {
	home := refreshTestHome(t)
	t.Setenv("MEM_AUTO_JUDGE", "1")
	file := refreshTestTranscript(t, home, "auto")

	runRefreshTest(t, home, file, "auto")
	st := refreshTestStore(t, home)
	judgments := refreshTestJudgments(t, st, "auto")["auto:u1"]
	if len(judgments) == 0 || judgments[0].Model != "heuristic-v1" {
		t.Fatalf("plain pulse should judge the new turn with the offline provider: %+v", judgments)
	}
}

func TestRefreshRecoversOtherSessionAfterJudgeFailure(t *testing.T) {
	home := refreshTestHome(t)
	st := refreshTestStore(t, home)
	runRefreshTest(t, home, refreshTestTranscript(t, home, "off"), "off")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "cold start", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{}"}}]}`)
	}))
	defer server.Close()
	t.Setenv("MEM_AUTO_JUDGE", "1")
	t.Setenv("MEM_JUDGE_PROVIDER", "openai")
	t.Setenv("MEM_JUDGE_URL", server.URL)
	first := refreshTestTranscript(t, home, "first")
	err := cmdRefresh([]string{"--file", first, "--session", "first", "--final"}, home, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "cold start") {
		t.Fatalf("expected failed first pass, got %v", err)
	}

	t.Setenv("MEM_JUDGE_URL", server.URL+"/other")
	runRefreshTest(t, home, refreshTestTranscript(t, home, "other"), "other")
	if len(refreshTestJudgments(t, st, "first")) != 0 {
		t.Fatal("another destination picked up the failed turn")
	}
	t.Setenv("MEM_JUDGE_URL", server.URL)
	second := refreshTestTranscript(t, home, "second")
	runRefreshTest(t, home, second, "second")
	runRefreshTest(t, home, second, "second", "--final")
	if calls.Load() != 4 || len(refreshTestJudgments(t, st, "first")) != 1 ||
		len(refreshTestJudgments(t, st, "second")) != 1 || len(refreshTestJudgments(t, st, "off")) != 0 {
		t.Fatalf("want one failure, three successes and no idle calls; got %d calls", calls.Load())
	}
}

func TestRefreshBusyJudgePreservesFinalToolTail(t *testing.T) {
	home := refreshTestHome(t)
	t.Setenv("MEM_AUTO_JUDGE", "1")
	first := refreshTestTranscript(t, home, "first")
	appendRefreshTestTranscript(t, first, `{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"Testing."},{"type":"toolCall","name":"bash","arguments":{}}]}}
`)
	second := refreshTestTranscript(t, home, "second")
	runRefreshTest(t, home, first, "first")
	runRefreshTest(t, home, second, "second", "--final")
	st := refreshTestStore(t, home)
	if len(refreshTestJudgments(t, st, "first")["first:a1"]) != 0 {
		t.Fatal("another session's final flush judged a live tool call")
	}
	locked, err := withRefreshLock(filepath.Join(home, "judge.lock"), false, func(_ *os.File) error {
		runRefreshTest(t, home, first, "first", "--final")
		if len(refreshTestJudgments(t, st, "first")["first:a1"]) != 0 {
			t.Fatal("busy automatic pass bypassed the lock")
		}
		if err := cmdJudge(nil, home, false, io.Discard, false); err == nil {
			t.Fatal("manual judge ignored the lock")
		}
		return nil
	})
	if !locked || err != nil {
		t.Fatalf("lock: %v, %v", locked, err)
	}
	runRefreshTest(t, home, second, "second", "--final")
	if len(refreshTestJudgments(t, st, "first")["first:a1"]) == 0 {
		t.Fatal("lost final tool turn when judge was busy")
	}
}

func TestRefreshWaitsForFoldedToolResult(t *testing.T) {
	home := refreshTestHome(t)
	t.Setenv("MEM_AUTO_JUDGE", "1")
	file := refreshTestTranscript(t, home, "live")
	appendRefreshTestTranscript(t, file, `{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"Testing the chosen solution."},{"type":"toolCall","name":"bash","arguments":{}}]}}
`)
	runRefreshTest(t, home, file, "live")
	st := refreshTestStore(t, home)
	if len(refreshTestJudgments(t, st, "live")["live:a1"]) != 0 {
		t.Fatal("judged an open tool turn")
	}
	appendRefreshTestTranscript(t, file, `{"type":"message","id":"r1","parentId":"a1","message":{"role":"toolResult","toolName":"bash","isError":true,"content":[{"type":"text","text":"exit code 1"}]}}
`)
	runRefreshTest(t, home, file, "live", "--final")
	if len(refreshTestJudgments(t, st, "live")["live:a1"]) == 0 {
		t.Fatal("missing final tool judgment")
	}
}

func TestRefreshFinalWaitsForActiveLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	done := make(chan error, 1)
	_, err := withRefreshLock(path, false, func(_ *os.File) error {
		got, err := withRefreshLock(path, false, func(_ *os.File) error { return fmt.Errorf("overlapping pulse") })
		if err != nil || got {
			t.Fatalf("busy pulse: acquired=%v, err=%v", got, err)
		}
		started := make(chan struct{})
		go func() {
			close(started)
			got, err := withRefreshLock(path, true, func(_ *os.File) error { return nil })
			if !got && err == nil {
				err = fmt.Errorf("final skipped lock")
			}
			done <- err
		}()
		<-started
		select {
		case <-done:
			t.Fatal("final completed before first scan released lock")
		case <-time.After(20 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("final stuck after first scan")
	}
}

func refreshTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MEM_HOME", home)
	t.Setenv("MEM_PI_DIR", filepath.Join(home, "pi"))
	t.Setenv("MEM_CLAUDE_DIR", filepath.Join(home, "claude"))
	for _, key := range []string{
		"MEM_AUTO_JUDGE", "MEM_RADAR", "MEM_RADAR_THRESHOLD", "MEM_RADAR_LIMIT",
		"MEM_EMBED_PROVIDER", "MEM_EMBED_URL", "MEM_EMBED_MODEL", "MEM_EMBED_API_KEY",
		"MEM_JUDGE_PROVIDER", "MEM_JUDGE_URL", "MEM_JUDGE_MODEL", "MEM_JUDGE_API_KEY",
		"MEM_TEACHER_PROVIDER", "MEM_TEACHER_URL", "MEM_TEACHER_MODEL", "MEM_TEACHER_API_KEY",
	} {
		t.Setenv(key, "")
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
  "embedder": {"provider":"local-hash","base_url":"offline://embed"},
  "judge": {"provider":"heuristic","base_url":"offline://judge"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func refreshTestTranscript(t *testing.T, home, session string) string {
	t.Helper()
	file := filepath.Join(home, session+".jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	data := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":%q}
{"type":"message","id":"u1","parentId":null,"timestamp":%q,"message":{"role":"user","content":%q}}
`, session, now, now, refreshFirstTurn)
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func appendRefreshTestTranscript(t *testing.T, file, data string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("append transcript: write=%v close=%v", writeErr, closeErr)
	}
}

func runRefreshTest(t *testing.T, home, file, session string, flags ...string) {
	t.Helper()
	var out, stderr bytes.Buffer
	args := append([]string{"--home", home, "refresh", "--file", file, "--session", session}, flags...)
	if err := run(args, strings.NewReader(""), &out, &stderr); err != nil {
		t.Fatalf("mem %v failed: %v (stdout=%s stderr=%s)", args, err, &out, &stderr)
	}
}

func refreshTestStore(t *testing.T, home string) *store.Store {
	t.Helper()
	st, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func assertRefreshTurns(t *testing.T, st *store.Store, session string, want ...string) {
	t.Helper()
	turns, err := st.GetSessionTurns(session)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, turn := range turns {
		got = append(got, turn.Text)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("session %s turns: got %q, want %q", session, got, want)
	}
}

func refreshTestJudgments(t *testing.T, st *store.Store, session string) map[string][]store.Judgment {
	t.Helper()
	judgments, err := st.GetSessionJudgments(session)
	if err != nil {
		t.Fatal(err)
	}
	return judgments
}
