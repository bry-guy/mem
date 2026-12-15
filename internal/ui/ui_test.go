package ui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/bry-guy/mem/internal/herdr"
	"github.com/bry-guy/mem/internal/store"
)

func seedTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC().Format(time.RFC3339)

	// Main castaway session with decision, finding, redirect, and tool-only friction turn.
	exitOne := 1
	if err := st.UpsertSessionAndTurns(store.Session{
		SessionID:  "sess-castaway-1",
		Harness:    "pi",
		Repo:       "pi-projects",
		Cwd:        "/Users/brain/.pi/agent/pi-projects/castaway",
		Branch:     "main",
		StartedAt:  now,
		UpdatedAt:  now,
		SourcePath: "/tmp/2026-12-15_sess-castaway-1.jsonl",
	}, []store.Turn{
		{
			TurnID:    "t1",
			SessionID: "sess-castaway-1",
			Seq:       1,
			Role:      "user",
			Timestamp: now,
			Text:      "Build next week's castaway game",
			ProseText: "Build next week's castaway game",
			Repo:      "pi-projects",
		},
		{
			TurnID:    "t2",
			SessionID: "sess-castaway-1",
			Seq:       2,
			Role:      "assistant",
			Timestamp: now,
			Text:      "Root cause: week 11 timer used UTC instead of ET",
			ProseText: "Root cause: week 11 timer used UTC instead of ET",
			Repo:      "pi-projects",
		},
		{
			TurnID:    "t3",
			SessionID: "sess-castaway-1",
			Seq:       3,
			Role:      "assistant",
			Timestamp: now,
			Text:      "We decided to use a grid puzzle for week 12",
			ProseText: "We decided to use a grid puzzle for week 12",
			Repo:      "pi-projects",
		},
		{
			TurnID:    "t4",
			SessionID: "sess-castaway-1",
			Seq:       4,
			Role:      "user",
			Timestamp: now,
			Text:      "Actually switch to a word ladder instead",
			ProseText: "Actually switch to a word ladder instead",
			Repo:      "pi-projects",
		},
		{
			TurnID:       "t5",
			SessionID:    "sess-castaway-1",
			Seq:          5,
			Role:         "assistant",
			Timestamp:    now,
			Text:         "",
			ProseText:    "",
			Tools:        []store.ToolSummary{{Name: "bash", ExitCode: &exitOne}},
			LastExitCode: &exitOne,
			Repo:         "pi-projects",
		},
	}); err != nil {
		t.Fatalf("seed castaway: %v", err)
	}
	if err := st.AppendJudgments([]store.Judgment{
		{
			SessionID:   "sess-castaway-1",
			TurnID:      "t2",
			QuestionID:  "establishes_finding",
			ScalarValue: 0.90,
			Confidence:  0.90,
			Model:       "test-judge",
			SchemaHash:  "v2",
			JudgedAt:    now,
		},
		{
			SessionID:   "sess-castaway-1",
			TurnID:      "t3",
			QuestionID:  "commits_decision",
			ScalarValue: 0.92,
			Confidence:  0.9,
			Model:       "test-judge",
			SchemaHash:  "v2",
			JudgedAt:    now,
		},
		{
			SessionID:   "sess-castaway-1",
			TurnID:      "t4",
			QuestionID:  "redirects_or_overrules",
			ScalarValue: 0.88,
			Confidence:  0.88,
			Model:       "test-judge",
			SchemaHash:  "v2",
			JudgedAt:    now,
		},
		{
			SessionID:   "sess-castaway-1",
			TurnID:      "t5",
			QuestionID:  "signals_friction",
			ScalarValue: 0.85,
			Confidence:  0.85,
			Model:       "test-judge",
			SchemaHash:  "v2",
			JudgedAt:    now,
		},
	}, false); err != nil {
		t.Fatalf("seed judgment: %v", err)
	}
	if _, err := st.SaveManifest(store.Manifest{
		SessionID: "sess-castaway-1",
		Status:    "NEEDS_YOU",
		Repo:      "castaway",
		Branch:    "main",
		Contract: store.ManifestContract{
			Goal:      "Ship week 12 word ladder puzzle",
			Summary:   "Word ladder prototype ready for review",
			WaitingOn: "Confirm difficulty curve",
			Decisions: []string{"Word ladder over grid puzzle"},
		},
		Anchors: store.ManifestAnchors{
			Branch:       "main",
			TouchedFiles: []string{"games/week12.ts"},
		},
	}, false); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	// Subagent session under /tasks/.
	if err := st.UpsertSessionAndTurns(store.Session{
		SessionID:  "sess-sub-1",
		Harness:    "pi",
		Repo:       "brain",
		Cwd:        "/Users/brain",
		StartedAt:  now,
		UpdatedAt:  now,
		SourcePath: "/tmp/parent/tasks/2026-12-15_sess-sub-1.jsonl",
	}, []store.Turn{{
		TurnID:    "t-sub",
		SessionID: "sess-sub-1",
		Seq:       1,
		Role:      "user",
		Timestamp: now,
		Text:      "Read-only investigation for subagent",
		ProseText: "Read-only investigation for subagent",
		Repo:      "brain",
	}}); err != nil {
		t.Fatalf("seed subagent: %v", err)
	}

	// Historic unjudged session.
	if err := st.UpsertSessionAndTurns(store.Session{
		SessionID:  "sess-plain-1",
		Harness:    "pi",
		Repo:       "mem",
		Cwd:        "/Users/brain/dev/mem",
		StartedAt:  now,
		UpdatedAt:  now,
		SourcePath: filepath.Join(t.TempDir(), "plain.jsonl"),
	}, []store.Turn{{
		TurnID:    "t-plain",
		SessionID: "sess-plain-1",
		Seq:       1,
		Role:      "user",
		Timestamp: now,
		Text:      "Hello historic session",
		ProseText: "Hello historic session",
		Repo:      "mem",
	}}); err != nil {
		t.Fatalf("seed plain: %v", err)
	}

	return st
}

func TestUIBriefDefaultManifestAndOrderToggle(t *testing.T) {
	st := seedTestStore(t)
	m := newModel(st, Options{
		SnapshotFn: func() []herdr.PaneInfo {
			return []herdr.PaneInfo{{
				ID:        "w6:p1",
				Title:     "castaway-week-12",
				Cwd:       "/Users/brain/.pi/agent/pi-projects/castaway",
				SessionID: "sess-castaway-1",
				Status:    "working",
				Focused:   true,
			}}
		},
	})

	// Defaults: Herdr scope (1 live session), Brief landing view with Manifest state + 3 turning points (t4, t3, t2).
	if m.sessionScope != scopeHerdr || len(m.sessions) != 1 {
		t.Fatalf("expected Herdr scope with 1 live session, got scope=%d len=%d", m.sessionScope, len(m.sessions))
	}
	if m.viewMode != viewBrief || len(m.filteredTurns) != 3 {
		t.Fatalf("expected Brief view with 3 turning points, got view=%d len=%d", m.viewMode, len(m.filteredTurns))
	}
	if m.filteredTurns[0].Turn.TurnID != "t4" {
		t.Fatalf("expected newest turning point t4 first in Brief, got %s", m.filteredTurns[0].Turn.TurnID)
	}

	view := m.View()
	for _, want := range []string{"[Brief]", "Manifest", "Ship week 12 word ladder", "Confirm difficulty curve", "Findings(1)"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in Brief view:\n%s", want, view)
		}
	}

	// Press 'm' -> full Manifest reader showing Decisions, Waiting On, and Touched Files.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
	m = next.(model)
	if m.overlay != overlayManifestReader {
		t.Fatalf("expected Manifest reader overlay after 'm'")
	}
	mfView := m.View()
	for _, want := range []string{"Word ladder over grid puzzle", "Confirm difficulty curve", "games/week12.ts"} {
		if !strings.Contains(mfView, want) {
			t.Fatalf("expected %q in Manifest reader:\n%s", want, mfView)
		}
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.overlay != overlayNone {
		t.Fatalf("expected Esc to close Manifest reader")
	}

	// Move to right pane, Tab to Decisions, toggle order with 'o' -> oldest first [t3, t4].
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.viewMode != viewDecisions || len(m.filteredTurns) != 2 || m.filteredTurns[0].Turn.TurnID != "t4" {
		t.Fatalf("expected Decisions newest-first [t4, t3], got view=%d len=%d", m.viewMode, len(m.filteredTurns))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	m = next.(model)
	if m.newestFirst || m.filteredTurns[0].Turn.TurnID != "t3" {
		t.Fatalf("expected oldest-first [t3, t4] after 'o', got newest=%v first=%s", m.newestFirst, m.filteredTurns[0].Turn.TurnID)
	}
}

func TestUIRotationPerSignalThresholdAndReader(t *testing.T) {
	st := seedTestStore(t)
	m := newModel(st, Options{
		SnapshotFn: func() []herdr.PaneInfo { return nil },
		ThresholdFor: func(q string) float64 {
			if q == "signals_friction" {
				return 0.90 // hides t5 (0.85) to verify per-question threshold works
			}
			return 0.65
		},
	})

	if m.sessionScope != scopeAll {
		t.Fatalf("expected fallback to scopeAll when no live Herdr panes, got %d", m.sessionScope)
	}

	// Focus right pane: Brief -> Decisions -> Findings -> History -> Risks.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = next.(model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.viewMode != viewDecisions {
		t.Fatalf("expected Decisions, got %d", m.viewMode)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.viewMode != viewFindings || len(m.filteredTurns) != 1 || m.filteredTurns[0].Turn.TurnID != "t2" {
		t.Fatalf("expected Findings(1) [t2], got view=%d len=%d", m.viewMode, len(m.filteredTurns))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.viewMode != viewHistory || len(m.filteredTurns) != 4 {
		t.Fatalf("expected History(4 prose turns), got view=%d len=%d", m.viewMode, len(m.filteredTurns))
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = next.(model)
	if m.viewMode != viewRisks || len(m.filteredTurns) != 0 {
		t.Fatalf("expected Risks(0) due to per-question 0.90 threshold on signals_friction, got len=%d", len(m.filteredTurns))
	}

	// Search for "grid puzzle" -> Enter opens Turn Context Reader with Before/After turns.
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	m = next.(model)
	for _, r := range "grid puzzle" {
		next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(model)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if !m.searchActive || len(m.searchHits) == 0 {
		t.Fatalf("expected search hits for 'grid puzzle'")
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if m.overlay != overlayTurnReader {
		t.Fatalf("expected turn context reader after Enter on hit")
	}
	readerView := m.View()
	if !strings.Contains(readerView, "Before") || !strings.Contains(readerView, "After") {
		t.Fatalf("expected Before and After surrounding context in reader:\n%s", readerView)
	}

	// First Esc closes reader; second Esc quits.
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if cmd != nil || m.overlay != overlayNone {
		t.Fatalf("expected first Esc to close reader without quitting")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatalf("expected second Esc to quit")
	}
}

func TestFormatTimeLabelNoDoubleAgo(t *testing.T) {
	old := time.Now().UTC().AddDate(0, 0, -20).Format(time.RFC3339)
	if got := formatTimeLabel(old); strings.Contains(got, "ago") {
		t.Fatalf("old date should not contain 'ago', got %q", got)
	}
}
