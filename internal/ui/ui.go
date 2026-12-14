package ui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/bry-guy/mem/internal/eval"
	"github.com/bry-guy/mem/internal/herdr"
	"github.com/bry-guy/mem/internal/manifest"
	"github.com/bry-guy/mem/internal/store"
)

type Options struct {
	Repo            string
	GoldenTurnsPath string
}

type sessionEntry struct {
	SessionID string
	Repo      string
	Branch    string
	Status    string
	Goal      string
	LivePane  string // non-empty if backed by an active Herdr pane
	UpdatedAt string
}

type turnRow struct {
	Turn    store.Turn
	Signals []string
	MaxSig  float64
	Kinds   map[string]bool
}

type model struct {
	st              *store.Store
	opts            Options
	width, height   int
	sessions        []sessionEntry
	sessIdx         int
	focusPane       int // 0=sessions, 1=turns
	showAnchors     bool
	showVerbatim    bool
	filterMode      int // 0=all, 1=decisions, 2=redirects/supersede, 3=risks/friction
	flagMode        bool
	flagNote        string
	statusMsg       string

	currentManifest *store.Manifest
	turns           []turnRow
	filteredTurns   []turnRow
	turnIdx         int

	focusStartedAt  time.Time
	focusSessionID  string
	focusRepo       string
}

var (
	styleTitle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleBorder  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	styleFocused = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("86")).Padding(0, 1)
	styleSel     = lipgloss.NewStyle().Reverse(true).Bold(true)
	styleDim     = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	styleBadge   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
)

func Run(st *store.Store, opts Options) error {
	m := newModel(st, opts)
	p := tea.NewProgram(m, tea.WithAltScreen())
	finalModel, err := p.Run()
	if fm, ok := finalModel.(model); ok {
		fm.flushTriageFocus()
	}
	return err
}

func newModel(st *store.Store, opts Options) model {
	m := model{
		st:             st,
		opts:           opts,
		width:          120,
		height:         36,
		focusStartedAt: time.Now(),
	}
	m.loadSessions()
	m.loadSelectedSession()
	return m
}

func (m *model) loadSessions() {
	panes := herdr.SnapshotPanes()
	paneBySess := make(map[string]herdr.PaneInfo)
	for _, p := range panes {
		if p.SessionID != "" {
			paneBySess[p.SessionID] = p
		}
	}

	sessions, _ := m.st.ListSessions(m.opts.Repo, 100)
	m.sessions = nil
	seen := make(map[string]bool)

	// Put active Herdr panes at top when linked to a known session.
	for _, p := range panes {
		if p.SessionID == "" {
			continue
		}
		seen[p.SessionID] = true
		entry := sessionEntry{
			SessionID: p.SessionID,
			Repo:      p.Title,
			Status:    "LIVE",
			LivePane:  p.ID,
		}
		if s, _ := m.st.GetSession(p.SessionID); s != nil {
			entry.Repo = s.Repo
			entry.Branch = s.Branch
			entry.UpdatedAt = s.UpdatedAt
		}
		if mf, _ := m.st.LatestManifest(p.SessionID); mf != nil {
			entry.Status = manifest.FormatHerdrToken(mf)
			entry.Goal = mf.Contract.Goal
		}
		m.sessions = append(m.sessions, entry)
	}

	for _, s := range sessions {
		if seen[s.SessionID] {
			continue
		}
		entry := sessionEntry{
			SessionID: s.SessionID,
			Repo:      s.Repo,
			Branch:    s.Branch,
			Status:    "LOG",
			UpdatedAt: s.UpdatedAt,
		}
		if mf, _ := m.st.LatestManifest(s.SessionID); mf != nil {
			entry.Status = manifest.FormatHerdrToken(mf)
			entry.Goal = mf.Contract.Goal
		}
		if p, ok := paneBySess[s.SessionID]; ok {
			entry.LivePane = p.ID
		}
		m.sessions = append(m.sessions, entry)
	}
}

func (m *model) flushTriageFocus() {
	if m.focusSessionID == "" || m.focusStartedAt.IsZero() {
		return
	}
	sec := time.Since(m.focusStartedAt).Seconds()
	if sec >= 1.0 && sec <= 1800 {
		_ = m.st.RecordTelemetry(store.TelemetryEvent{
			EventType: "triage_focus_sec",
			Repo:      m.focusRepo,
			SessionID: m.focusSessionID,
			ValueNum:  sec,
		})
	}
}

func (m *model) loadSelectedSession() {
	m.flushTriageFocus()
	m.currentManifest = nil
	m.turns = nil
	m.filteredTurns = nil
	m.turnIdx = 0
	m.showVerbatim = false

	if len(m.sessions) == 0 || m.sessIdx < 0 || m.sessIdx >= len(m.sessions) {
		m.focusSessionID = ""
		return
	}
	sel := m.sessions[m.sessIdx]
	m.focusSessionID = sel.SessionID
	m.focusRepo = sel.Repo
	m.focusStartedAt = time.Now()

	m.currentManifest, _ = m.st.LatestManifest(sel.SessionID)
	rawTurns, _ := m.st.GetSessionTurns(sel.SessionID)
	jMap, _ := m.st.GetSessionJudgments(sel.SessionID)

	for _, t := range rawTurns {
		row := turnRow{Turn: t, Kinds: map[string]bool{}}
		for _, j := range jMap[t.TurnID] {
			if j.ScalarValue >= 0.65 {
				row.Signals = append(row.Signals, fmt.Sprintf("%s:%.2f", j.QuestionID, j.ScalarValue))
				if j.ScalarValue > row.MaxSig {
					row.MaxSig = j.ScalarValue
				}
				switch j.QuestionID {
				case "commits_decision", "sets_direction", "delivers_milestone":
					row.Kinds["decision"] = true
				case "redirects_or_overrules", "supersedes_prior":
					row.Kinds["redirect"] = true
				case "flags_assumption_or_risk", "signals_friction", "is_irreversible", "needs_evidence":
					row.Kinds["risk"] = true
				}
			}
		}
		m.turns = append(m.turns, row)
	}
	m.applyFilter()
}

func (m *model) applyFilter() {
	m.filteredTurns = nil
	for _, r := range m.turns {
		switch m.filterMode {
		case 1:
			if !r.Kinds["decision"] {
				continue
			}
		case 2:
			if !r.Kinds["redirect"] {
				continue
			}
		case 3:
			if !r.Kinds["risk"] {
				continue
			}
		}
		m.filteredTurns = append(m.filteredTurns, r)
	}
	if m.turnIdx >= len(m.filteredTurns) {
		m.turnIdx = max(0, len(m.filteredTurns)-1)
	}
}

func (m model) Init() tea.Cmd { return nil }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyMsg:
		if m.flagMode {
			switch msg.Type {
			case tea.KeyEsc:
				m.flagMode = false
				m.flagNote = ""
				m.statusMsg = "Flag cancelled"
			case tea.KeyEnter:
				m.commitFlag()
				m.flagMode = false
				m.flagNote = ""
			case tea.KeyBackspace:
				if len(m.flagNote) > 0 {
					m.flagNote = m.flagNote[:len(m.flagNote)-1]
				}
			case tea.KeyRunes, tea.KeySpace:
				m.flagNote += msg.String()
			}
			return m, nil
		}

		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "tab":
			m.focusPane = (m.focusPane + 1) % 2
		case "a":
			m.showAnchors = !m.showAnchors
		case "1":
			m.filterMode = 0
			m.applyFilter()
		case "2":
			m.filterMode = 1
			m.applyFilter()
		case "3":
			m.filterMode = 2
			m.applyFilter()
		case "4":
			m.filterMode = 3
			m.applyFilter()
		case "f":
			if len(m.filteredTurns) > 0 {
				m.flagMode = true
				m.flagNote = ""
			}
		case "enter":
			if m.focusPane == 1 && len(m.filteredTurns) > 0 {
				m.showVerbatim = !m.showVerbatim
				if m.showVerbatim {
					t := m.filteredTurns[m.turnIdx].Turn
					_ = m.st.RecordTelemetry(store.TelemetryEvent{
						EventType: "mem_show",
						Repo:      t.Repo,
						SessionID: t.SessionID,
						TurnID:    t.TurnID,
						ValueNum:  1,
					})
				}
			} else if m.focusPane == 0 {
				m.focusPane = 1
			}
		case "j", "down":
			if m.focusPane == 0 && m.sessIdx < len(m.sessions)-1 {
				m.sessIdx++
				m.loadSelectedSession()
			} else if m.focusPane == 1 && m.turnIdx < len(m.filteredTurns)-1 {
				m.turnIdx++
				m.showVerbatim = false
			}
		case "k", "up":
			if m.focusPane == 0 && m.sessIdx > 0 {
				m.sessIdx--
				m.loadSelectedSession()
			} else if m.focusPane == 1 && m.turnIdx > 0 {
				m.turnIdx--
				m.showVerbatim = false
			}
		}
	}
	return m, nil
}

func (m *model) commitFlag() {
	if m.opts.GoldenTurnsPath == "" || len(m.filteredTurns) == 0 {
		return
	}
	t := m.filteredTurns[m.turnIdx].Turn
	gt := eval.GoldenTurn{
		TurnID:    t.TurnID,
		SessionID: t.SessionID,
		Role:      t.Role,
		Text:      t.ProseText,
		Labels:    map[string]int{},
		Note:      strings.TrimSpace(m.flagNote),
	}
	if err := eval.AppendGoldenTurn(m.opts.GoldenTurnsPath, gt); err != nil {
		m.statusMsg = fmt.Sprintf("Flag error: %v", err)
	} else {
		m.statusMsg = fmt.Sprintf("Flagged %s -> %s", t.TurnID, m.opts.GoldenTurnsPath)
	}
}

func (m model) View() string {
	leftW := max(30, m.width/3)
	rightW := max(48, m.width-leftW-4)

	// Left: Session / Live Pane Picker
	var sessLines []string
	sessLines = append(sessLines, styleTitle.Render("Sessions & Panes"))
	if len(m.sessions) == 0 {
		sessLines = append(sessLines, styleDim.Render("(no sessions ingested — run `mem ingest`)"))
	}
	maxSess := max(5, m.height-6)
	startS := max(0, m.sessIdx-maxSess/2)
	endS := min(len(m.sessions), startS+maxSess)
	for i := startS; i < endS; i++ {
		s := m.sessions[i]
		prefix := "  "
		if s.LivePane != "" {
			prefix = "● "
		}
		line := fmt.Sprintf("%s[%s] %s (%s)", prefix, s.Status, s.Repo, shortID(s.SessionID))
		if len(line) > leftW-4 {
			line = line[:leftW-5] + "…"
		}
		if i == m.sessIdx {
			line = styleSel.Render(line)
		}
		sessLines = append(sessLines, line)
	}
	leftBox := styleBorder
	if m.focusPane == 0 {
		leftBox = styleFocused
	}
	leftView := leftBox.Width(leftW).Height(max(10, m.height-4)).Render(strings.Join(sessLines, "\n"))

	// Top-Right: Manifest Briefing (Contract default, 'a' toggles Execution Anchors)
	var mfLines []string
	mfLines = append(mfLines, styleTitle.Render("Manifest Briefing")+"  "+styleDim.Render("[a] toggle anchors"))
	if m.currentManifest == nil {
		mfLines = append(mfLines, styleDim.Render("No Manifest reported yet for this session. Use `mem report` to publish Contract & Anchors."))
	} else {
		mf := m.currentManifest
		mfLines = append(mfLines, fmt.Sprintf("%s  rev:%d  %s (%s)", styleBadge.Render(manifest.FormatHerdrToken(mf)), mf.Revision, mf.Repo, mf.Branch))
		if mf.Contract.Goal != "" {
			mfLines = append(mfLines, "Goal: "+mf.Contract.Goal)
		}
		if len(mf.Contract.ScopeIn) > 0 {
			mfLines = append(mfLines, "In: "+strings.Join(mf.Contract.ScopeIn, "; "))
		}
		if len(mf.Contract.ScopeOut) > 0 {
			mfLines = append(mfLines, "Out: "+strings.Join(mf.Contract.ScopeOut, "; "))
		}
		if len(mf.Contract.ArchDecisions) > 0 {
			mfLines = append(mfLines, "Decisions: "+strings.Join(mf.Contract.ArchDecisions, " | "))
		}
		if len(mf.Contract.Assumptions) > 0 {
			mfLines = append(mfLines, "Assumptions: "+strings.Join(mf.Contract.Assumptions, " | "))
		}
		if len(mf.Contract.EvidencePaths) > 0 {
			mfLines = append(mfLines, "Evidence: "+strings.Join(mf.Contract.EvidencePaths, ", "))
		}
		if m.showAnchors {
			mfLines = append(mfLines, styleDim.Render("── Execution Anchors ──"))
			mfLines = append(mfLines, fmt.Sprintf("Worktree: %s  Base:%s Head:%s", mf.Anchors.Worktree, mf.Anchors.BaseSHA, mf.Anchors.HeadSHA))
			if len(mf.Anchors.TouchedFiles) > 0 {
				mfLines = append(mfLines, "Files: "+strings.Join(mf.Anchors.TouchedFiles, ", "))
			}
			if len(mf.Anchors.SharedSurfaces) > 0 {
				mfLines = append(mfLines, "Shared: "+strings.Join(mf.Anchors.SharedSurfaces, ", "))
			}
			if len(mf.Anchors.DeadEnds) > 0 {
				mfLines = append(mfLines, "Dead ends: "+strings.Join(mf.Anchors.DeadEnds, "; "))
			}
		}
	}
	topRight := styleBorder.Width(rightW).Render(strings.Join(mfLines, "\n"))

	// Bottom-Right: Filterable Judgment / Ledger Log
	filterLabels := []string{"1:All", "2:Decisions", "3:Redirects", "4:Risks"}
	filterLabels[m.filterMode] = styleBadge.Render(filterLabels[m.filterMode])
	var logLines []string
	logLines = append(logLines, styleTitle.Render("Ledger & Judgments")+"  "+strings.Join(filterLabels, " "))
	if len(m.filteredTurns) == 0 {
		logLines = append(logLines, styleDim.Render("(no matching turns for current filter)"))
	} else if m.showVerbatim {
		t := m.filteredTurns[m.turnIdx].Turn
		logLines = append(logLines, styleBadge.Render(fmt.Sprintf("Verbatim %s [%s seq:%d]", t.TurnID, t.Role, t.Seq)))
		body := t.Text
		if len(body) > 900 {
			body = body[:900] + "…"
		}
		logLines = append(logLines, body)
	} else {
		maxRows := max(6, m.height-16)
		startT := max(0, m.turnIdx-maxRows/2)
		endT := min(len(m.filteredTurns), startT+maxRows)
		for i := startT; i < endT; i++ {
			r := m.filteredTurns[i]
			sigStr := ""
			if len(r.Signals) > 0 {
				sigStr = " [" + strings.Join(r.Signals, ",") + "]"
			}
			snip := strings.Join(strings.Fields(r.Turn.ProseText), " ")
			if snip == "" {
				snip = strings.Join(strings.Fields(r.Turn.Text), " ")
			}
			line := fmt.Sprintf("#%d %-4s%s %s", r.Turn.Seq, r.Turn.Role[:min(4, len(r.Turn.Role))], sigStr, snip)
			if len(line) > rightW-4 {
				line = line[:rightW-5] + "…"
			}
			if i == m.turnIdx {
				line = styleSel.Render(line)
			}
			logLines = append(logLines, line)
		}
	}
	botBox := styleBorder
	if m.focusPane == 1 {
		botBox = styleFocused
	}
	botRight := botBox.Width(rightW).Height(max(8, m.height-14)).Render(strings.Join(logLines, "\n"))

	rightCol := lipgloss.JoinVertical(lipgloss.Left, topRight, botRight)
	mainView := lipgloss.JoinHorizontal(lipgloss.Top, leftView, rightCol)

	footer := "tab: switch pane · j/k: move · enter: show turn · a: anchors · 1-4: filter · f: flag to eval · q: quit"
	if m.flagMode {
		footer = styleBadge.Render("Flag note (Enter to save, Esc to cancel): ") + m.flagNote + "█"
	} else if m.statusMsg != "" {
		footer = styleBadge.Render(m.statusMsg) + "  " + styleDim.Render(footer)
	} else {
		footer = styleDim.Render(footer)
	}
	return mainView + "\n" + footer
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
