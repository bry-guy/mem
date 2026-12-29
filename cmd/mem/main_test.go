package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bry-guy/mem/internal/store"
)

func TestCLIEndToEndWorkflow(t *testing.T) {
	memHome := t.TempDir()
	piDir := t.TempDir()
	sub := filepath.Join(piDir, "--tmp--")
	_ = os.MkdirAll(sub, 0o755)

	sessPath := filepath.Join(sub, "s1.jsonl")
	_ = os.WriteFile(sessPath, []byte(`{"type":"session","version":3,"id":"sess-e2e","timestamp":"2026-12-12T10:00:00Z","cwd":"/tmp"}
{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-12T10:00:01Z","message":{"role":"user","content":"We should split storage into five files"}}
{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-12T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Proposed five files"}]}}
{"type":"message","id":"u2","parentId":"a1","timestamp":"2026-12-12T10:01:00Z","message":{"role":"user","content":"Stop splitting files: decided to use one single SQLite WAL mem.db instead"}}
`), 0o644)

	runCmd := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		full := append([]string{"--home", memHome}, args...)
		if err := run(full, strings.NewReader(""), &out, &errBuf); err != nil {
			t.Fatalf("mem %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	// Phase 0: ingest + stats export
	ingOut := runCmd("ingest", "--pi-dir", piDir, "--claude-dir", filepath.Join(piDir, "none"), "--no-git", "--json")
	if !strings.Contains(ingOut, `"turns_ingested": 3`) {
		t.Fatalf("unexpected ingest output: %s", ingOut)
	}
	basePath := filepath.Join(memHome, "baseline.json")
	runCmd("stats", "--since", "30d", "--export", basePath)
	if _, err := os.Stat(basePath); err != nil {
		t.Fatalf("baseline.json not written: %v", err)
	}

	// Phase 1: report manifest + brief + show
	repOut := runCmd("report", "--session", "sess-e2e", "--status", "DONE", "--goal", "Single mem.db", "--decisions", "One WAL file", "--waiting-on", "Review PR", "--assumptions", "Single host", "--json")
	if !strings.Contains(repOut, `"manifest_id": "sess-e2e:r1"`) {
		t.Fatalf("unexpected report output: %s", repOut)
	}
	briefOut := runCmd("brief", "sess-e2e")
	if !strings.Contains(briefOut, "DONE (ASSUMPTIONS:1)") || !strings.Contains(briefOut, "One WAL file") || !strings.Contains(briefOut, "Review PR") {
		t.Fatalf("brief missing expected fields: %s", briefOut)
	}
	showOut := runCmd("show", "sess-e2e:u2", "--window", "1")
	if !strings.Contains(showOut, "single SQLite WAL") {
		t.Fatalf("show missing turn text: %s", showOut)
	}

	// Phase 2: judge (heuristic offline)
	jOut := runCmd("judge", "--provider", "heuristic", "--json")
	if !strings.Contains(jOut, `"turns_judged": 3`) {
		t.Fatalf("unexpected judge output: %s", jOut)
	}

	// Phase 3: embed (local-hash offline) + search + radar
	eOut := runCmd("embed", "--provider", "local-hash", "--json")
	if !strings.Contains(eOut, `"indexed": 3`) {
		t.Fatalf("unexpected embed output: %s", eOut)
	}
	sOut := runCmd("search", "--json", "--session", "sess-e2e", "SQLite WAL files")
	var hits []map[string]any
	if err := json.Unmarshal([]byte(sOut), &hits); err != nil || len(hits) == 0 {
		t.Fatalf("search json failed: %v out=%s", err, sOut)
	}
	if hits[0]["turn_id"] != "sess-e2e:u2" {
		t.Fatalf("expected superseding decision sess-e2e:u2 ranked #1, got %v", hits[0]["turn_id"])
	}

	radarEmpty := runCmd("radar", "--timeout", "500ms", "--threshold", "0.05", "quantum banana astrophysics")
	if strings.TrimSpace(radarEmpty) != "" {
		t.Fatalf("expected radar abstention, got %q", radarEmpty)
	}
	radarExcl := runCmd("radar", "--exclude-session", "sess-e2e", "--threshold", "0.001", "SQLite WAL files")
	if strings.TrimSpace(radarExcl) != "" {
		t.Fatalf("expected radar to exclude current session sess-e2e, got %q", radarExcl)
	}
	t.Setenv("MEM_RADAR", "0")
	radarOff := runCmd("radar", "--threshold", "0.001", "SQLite WAL files")
	if strings.TrimSpace(radarOff) != "" {
		t.Fatalf("expected MEM_RADAR=0 to silence radar, got %q", radarOff)
	}

	// Verify local telemetry was logged for report, brief, show, search, and radar_abstain, including session_id.
	st, err := store.Open(memHome)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, ev := range []string{"mem_report", "mem_brief", "mem_show", "mem_search", "radar_abstain"} {
		var count int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM telemetry WHERE event_type = ?`, ev).Scan(&count); err != nil || count < 1 {
			t.Fatalf("expected telemetry event %q >= 1, got count=%d err=%v", ev, count, err)
		}
	}
	for _, ev := range []string{"mem_search", "radar_abstain"} {
		var count int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM telemetry WHERE event_type = ? AND session_id = 'sess-e2e'`, ev).Scan(&count); err != nil || count < 1 {
			t.Fatalf("expected telemetry event %q with session_id=sess-e2e, got count=%d err=%v", ev, count, err)
		}
	}
}

func TestParseFlagsAfterPositional(t *testing.T) {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	limit := fs.Int("limit", 10, "")
	repo := fs.String("repo", "", "")
	if err := parseFlags(fs, []string{"chunk", "embeddings", "--limit", "2", "--repo=mem"}); err != nil {
		t.Fatal(err)
	}
	if *limit != 2 || *repo != "mem" || strings.Join(fs.Args(), " ") != "chunk embeddings" {
		t.Fatalf("limit=%d repo=%q args=%q", *limit, *repo, fs.Args())
	}
}

func TestPrivateRepoIsReadableOnlyFromInside(t *testing.T) {
	memHome, root := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(memHome, "config.json"), []byte(`{"private_repos":["finances"],
		"sync":{"host":"mac","endpoint":"http://unused","default_bucket":"shared"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(memHome)
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"finances", "app"} {
		if err := os.MkdirAll(filepath.Join(root, repo), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertSessionAndTurns(store.Session{SessionID: repo + "-s", Harness: "pi", Repo: repo, StartedAt: "2026-12-26T00:00:00Z", UpdatedAt: "2026-12-26T00:00:00Z"},
			[]store.Turn{{TurnID: repo + "-s:1", SessionID: repo + "-s", Role: "user", Timestamp: "2026-12-26T00:00:00Z", Text: "quarterly estimate for " + repo, TouchedFiles: []string{"estimate.md"}, Repo: repo}}); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	mem := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := run(append([]string{"--home", memHome}, args...), strings.NewReader(""), &out, &errBuf)
		return out.String(), err
	}
	reads := [][]string{
		{"search", "--mode", "fts", "quarterly estimate"},
		{"search", "--mode", "fts", "--file", "estimate.md"},
		{"radar", "--threshold", "0", "quarterly estimate"},
		{"brief", "--active"},
	}

	t.Chdir(filepath.Join(root, "app"))
	for _, args := range reads {
		out, err := mem(args...)
		if err != nil || strings.Contains(out, "finances") || !strings.Contains(out, "app") {
			t.Errorf("from app, mem %v = %q, %v; want only app", args, out, err)
		}
	}
	for _, args := range [][]string{{"show", "finances-s:1"}, {"brief", "finances-s"}, {"search", "--repo", "finances", "estimate"}, {"brief", "--active", "--repo", "finances"},
		{"replay", "triage", "--dry-run", "--repo", "finances"}, {"replay", "list", "--repo-dir", filepath.Join(root, "finances")}} {
		if out, err := mem(args...); err == nil || out != "" {
			t.Errorf("from app, mem %v = %q, want a refusal", args, out)
		}
	}
	plan, err := mem("sync", "push", "--dry-run")
	if err != nil || strings.Contains(plan, "finances") || !strings.Contains(plan, "app") {
		t.Errorf("sync plan = %q, %v; a private repo must not reach the default bucket", plan, err)
	}

	t.Chdir(filepath.Join(root, "finances"))
	for _, args := range append(reads, []string{"show", "finances-s:1"}, []string{"brief", "finances-s"}) {
		if out, err := mem(args...); err != nil || !strings.Contains(out, "finances") {
			t.Errorf("from finances, mem %v = %q, %v; want its own history", args, out, err)
		}
	}
}
