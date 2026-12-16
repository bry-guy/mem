package ingest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bry-guy/mem/internal/store"
)

func TestParsePiTreeActiveBranchAndToolFold(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sess.jsonl")
	// Tree has an abandoned branch ("abandoned1") and an active branch ending at "tr1".
	lines := `{"type":"session","version":3,"id":"pi-sess-1","timestamp":"2026-12-10T10:00:00Z","cwd":"/tmp"}
{"type":"message","id":"sys1","parentId":null,"timestamp":"2026-12-10T10:00:01Z","message":{"role":"system","content":"system prompt"}}
{"type":"message","id":"u1","parentId":"sys1","timestamp":"2026-12-10T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"Build mem store"}]}}
{"type":"message","id":"abandoned1","parentId":"u1","timestamp":"2026-12-10T10:00:03Z","message":{"role":"assistant","content":[{"type":"text","text":"Wrong abandoned branch"}]}}
{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-10T10:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"Writing store.go"},{"type":"toolCall","name":"write","arguments":{"path":"internal/store/store.go"}}]}}
{"type":"message","id":"tr1","parentId":"a1","timestamp":"2026-12-10T10:00:05Z","message":{"role":"toolResult","toolName":"write","isError":false,"content":[{"type":"text","text":"ok"}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, turns, err := ParsePiFile(p, map[string]gitInfo{})
	if err != nil {
		t.Fatalf("ParsePiFile: %v", err)
	}
	if sess.SessionID != "pi-sess-1" {
		t.Fatalf("session_id=%s", sess.SessionID)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 active turns (user + assistant, excluding system/abandoned/toolResult), got %d: %+v", len(turns), turns)
	}
	if turns[0].Role != "user" || turns[1].Role != "assistant" {
		t.Fatalf("unexpected roles: %s, %s", turns[0].Role, turns[1].Role)
	}
	if turns[1].Text != "Writing store.go" {
		t.Fatalf("abandoned branch leaked: %q", turns[1].Text)
	}
	if len(turns[1].TouchedFiles) != 1 || turns[1].TouchedFiles[0] != "internal/store/store.go" {
		t.Fatalf("touched files missing: %+v", turns[1].TouchedFiles)
	}
	if turns[1].LastExitCode == nil || *turns[1].LastExitCode != 0 {
		t.Fatalf("expected folded exit code 0, got %v", turns[1].LastExitCode)
	}
}

func TestParseClaudeToolResultFold(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "claude.jsonl")
	lines := `{"type":"user","uuid":"u1","parentUuid":null,"isSidechain":false,"sessionId":"cl-1","cwd":"/tmp","gitBranch":"feat/mem","timestamp":"2026-12-10T11:00:00Z","message":{"role":"user","content":"Add stats"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","isSidechain":false,"sessionId":"cl-1","cwd":"/tmp","gitBranch":"feat/mem","timestamp":"2026-12-10T11:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Running tests"},{"type":"tool_use","name":"Bash","input":{"command":"go test"}}]}}
{"type":"user","uuid":"tr1","parentUuid":"a1","isSidechain":false,"sessionId":"cl-1","cwd":"/tmp","gitBranch":"feat/mem","timestamp":"2026-12-10T11:00:06Z","message":{"role":"user","content":[{"type":"tool_result","is_error":true,"content":"FAIL"}]}}
`
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, turns, err := ParseClaudeFile(p, map[string]gitInfo{})
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	if sess.Branch != "feat/mem" || len(turns) != 2 {
		t.Fatalf("unexpected claude parse: branch=%s len=%d", sess.Branch, len(turns))
	}
	if turns[1].LastExitCode == nil || *turns[1].LastExitCode != 1 {
		t.Fatalf("expected exit code 1 from error tool_result, got %v", turns[1].LastExitCode)
	}
}

func TestParseClaudeDropsHarnessText(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "claude.jsonl")
	entry := func(uuid, parent, extra, content string) string {
		par := "null"
		if parent != "" {
			par = `"` + parent + `"`
		}
		c, _ := json.Marshal(content)
		return `{"type":"user","uuid":"` + uuid + `","parentUuid":` + par + extra + `,"sessionId":"cl-2","cwd":"/tmp","timestamp":"2026-12-10T11:00:00Z","message":{"role":"user","content":` + string(c) + `}}` + "\n"
	}
	lines := entry("u1", "", "", "<system-reminder>ignore me</system-reminder>Fix the parser") +
		entry("m1", "u1", `,"isMeta":true`, "Base directory for this skill: /tmp/skill") +
		entry("n1", "m1", "", "<task-notification><task-id>b1</task-id><status>completed</status></task-notification>") +
		entry("c1", "n1", "", "<command-message>review</command-message>\n<command-name>/review</command-name>\n<command-args>PR 12</command-args>") +
		entry("i1", "c1", "", "[Request interrupted by user for tool use]") +
		`{"type":"system","subtype":"compact_boundary","uuid":"b1","parentUuid":null,"logicalParentUuid":"never-written","sessionId":"cl-2","timestamp":"2026-12-10T11:00:00Z"}` + "\n" +
		entry("s1", "b1", `,"isCompactSummary":true`, "This session is being continued from a previous conversation that ran out of context.") +
		entry("u2", "s1", "", "<artifact-content-authored-by-others/>\n<pasted_content id=\"p1\">panic: nil map</pasted_content> what broke?") +
		`{"type":"assistant","uuid":"a1","parentUuid":"u2","sessionId":"cl-2","timestamp":"2026-12-10T11:00:00Z","isApiErrorMessage":true,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"You've hit your individual spend limit"}]}}` + "\n"
	if err := os.WriteFile(p, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	_, turns, err := ParseClaudeFile(p, map[string]gitInfo{})
	if err != nil {
		t.Fatalf("ParseClaudeFile: %v", err)
	}
	var texts []string
	for _, tr := range turns {
		texts = append(texts, tr.Text)
	}
	if len(turns) != 3 || turns[0].Text != "Fix the parser" ||
		!strings.Contains(turns[1].Text, "/review") || !strings.Contains(turns[1].Text, "PR 12") || strings.Contains(turns[1].Text, "command-") ||
		turns[2].Text != `<pasted_content id="p1">panic: nil map</pasted_content> what broke?` {
		t.Fatalf("unexpected turns: %q", texts)
	}
	if turns[2].ProseText != "panic: nil map what broke?" {
		t.Fatalf("ProseText = %q", turns[2].ProseText)
	}
}

func TestRunIncrementalSkip(t *testing.T) {
	memHome := t.TempDir()
	piDir := t.TempDir()
	sub := filepath.Join(piDir, "--tmp--")
	_ = os.MkdirAll(sub, 0o755)
	p := filepath.Join(sub, "s1.jsonl")
	_ = os.WriteFile(p, []byte(`{"type":"session","version":3,"id":"s1","timestamp":"2026-12-10T10:00:00Z","cwd":"/tmp"}
{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-10T10:00:01Z","message":{"role":"user","content":"Hello"}}
`), 0o644)

	st, err := store.Open(memHome)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	r1, err := Run(st, Options{PiDir: piDir, NoGit: true})
	if err != nil || r1.SessionsIngested != 1 || r1.TurnsIngested != 1 {
		t.Fatalf("first ingest: %+v err=%v", r1, err)
	}
	r2, err := Run(st, Options{PiDir: piDir, NoGit: true})
	if err != nil || r2.SessionsIngested != 0 || r2.SessionsSkipped != 1 {
		t.Fatalf("second ingest should skip unchanged: %+v err=%v", r2, err)
	}
}

func TestParsePiForkDeduplicatesParentTurns(t *testing.T) {
	dir := t.TempDir()
	parentPath := filepath.Join(dir, "2026-12-14T00-00-00Z_parent-sess-1.jsonl")
	childPath := filepath.Join(dir, "2026-12-15T00-00-00Z_child-sess-1.jsonl")

	parentLines := `{"type":"session","version":3,"id":"parent-sess-1","timestamp":"2026-12-14T00:00:00Z","cwd":"/tmp"}
{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-14T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Shared question"}]}}
{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-14T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Shared answer"}]}}
`
	childLines := `{"type":"session","version":3,"id":"child-sess-1","timestamp":"2026-12-15T00:00:00Z","cwd":"/tmp","parentSession":"` + filepath.ToSlash(parentPath) + `"}
{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-14T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Shared question"}]}}
{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-14T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Shared answer"}]}}
{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-12-15T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"New child follow-up"}]}}
`
	if err := os.WriteFile(parentPath, []byte(parentLines), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(childPath, []byte(childLines), 0o644); err != nil {
		t.Fatal(err)
	}

	sess, turns, err := ParsePiFile(childPath, map[string]gitInfo{})
	if err != nil {
		t.Fatalf("ParsePiFile: %v", err)
	}
	if sess.ParentSessionID != "parent-sess-1" {
		t.Fatalf("expected ParentSessionID=parent-sess-1, got %q", sess.ParentSessionID)
	}
	if len(turns) != 1 || turns[0].Text != "New child follow-up" {
		t.Fatalf("expected only 1 post-fork turn, got %d: %+v", len(turns), turns)
	}
}

func TestPiProjectNameDerivation(t *testing.T) {
	cases := []struct {
		cwd  string
		want string
	}{
		{"/Users/brain/.pi/agent/pi-projects/castaway", "castaway"},
		{"/Users/brain/.pi/agent/pi-projects/homelab/manifests", "homelab"},
		{"/Users/brain/.pi/agent/pi-projects", ""},
		{"/Users/brain/dev/mem", ""},
	}
	for _, tc := range cases {
		if got := piProjectName(tc.cwd); got != tc.want {
			t.Errorf("piProjectName(%q) = %q, want %q", tc.cwd, got, tc.want)
		}
	}
}
