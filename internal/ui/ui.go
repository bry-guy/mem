package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/eval"
	"github.com/bry-guy/mem/internal/herdr"
	"github.com/bry-guy/mem/internal/manifest"
	"github.com/bry-guy/mem/internal/search"
	"github.com/bry-guy/mem/internal/store"
)

type Options struct {
	Repo            string
	GoldenTurnsPath string
	Embedder        embed.Embedder
	Schema          string                  // optional judgment schema pin (e.g. "2.0.0", "1.0.0", or exact schema_hash)
	PreferredSchema string                  // optional active schema_hash preferred in auto mode
	ThresholdFor    func(string) float64    // optional per-question threshold lookup (defaults to config.DefaultJudgeThreshold)
	SnapshotFn      func() []herdr.PaneInfo // optional test override; defaults to herdr.SnapshotPanes
}

type sessionEntry struct {
	SessionID   string
	Title       string
	Repo        string
	Branch      string
	Status      string // Manifest token if present
	Goal        string
	LivePane    string // non-empty if backed by an active Herdr pane
	LiveStatus  string // "working", "idle", "done", etc.
	Focused     bool   // true if this Herdr pane was focused when opening UI
	UpdatedAt   string
	TurnCount   int
	SignalCount int
	IsSubagent  bool
}

type turnRow struct {
	Turn    store.Turn
	Glyph   string   // single quiet marker: ? awaits, ↩ redirect, ◆ decision, ◈ finding, ★ milestone, ! risk/friction
	Labels  []string // human labels for preview/reader
	Signals []string // raw question + score for reader
	Kinds   map[string]bool
}

// Left-pane session scope tabs (rotated with Tab when Sessions pane is focused).
const (
	scopeHerdr = iota
	scopeAll
	scopeAllWithSub
	scopeCount
)

// Right-pane views (rotated with Tab when right pane is focused).
const (
	viewBrief     = iota // Manifest state + recent turning points (default landing view)
	viewDecisions        // commits_decision, sets_direction, redirects_or_overrules, supersedes_prior, delivers_milestone, needs_input
	viewFindings         // establishes_finding
	viewHistory          // all prose turns
	viewRisks            // flags_risk, states_assumption, legacy flags_assumption_or_risk, signals_friction, is_irreversible, needs_evidence
	viewCount
)

// Full-height overlay modes inside the right pane.
const (
	overlayNone = iota
	overlayTurnReader
	overlayManifestReader
)

type model struct {
	st            *store.Store
	opts          Options
	thresholdFor  func(string) float64
	width, height int

	allSessions   []sessionEntry
	sessions      []sessionEntry
	sessionScope  int
	liveCount     int
	historicCount int
	sessIdx       int

	focusPane    int // 0=sessions, 1=right pane
	viewMode     int
	newestFirst  bool // toggled with 'o'
	overlay      int
	readerScroll int

	flagMode        bool
	flagNote        string
	searchInputMode bool
	searchActive    bool
	searchQuery     string
	searchHits      []search.Hit
	searchIdx       int
	searchTurnCache map[string]*store.Turn
	statusMsg       string

	currentManifest *store.Manifest
	turns           []turnRow // chronological (seq ASC)
	filteredTurns   []turnRow // rows shown in current viewMode
	turnIdx         int
	countDecisions  int
	countFindings   int
	countHistory    int
	countRisks      int

	focusStartedAt time.Time
	focusSessionID string
	focusRepo      string
}

var (
	styleTitle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleBorder   = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1)
	styleFocused  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("86")).Padding(0, 1)
	styleSel      = lipgloss.NewStyle().Reverse(true).Bold(true)
	styleDim      = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	styleBadge    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	styleLive     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	styleDecision = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("111"))
	styleFinding  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("141"))
	styleRedirect = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	styleRisk     = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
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
	tf := opts.ThresholdFor
	if tf == nil {
		tf = func(string) float64 { return config.DefaultJudgeThreshold }
	}
	m := model{
		st:              st,
		opts:            opts,
		thresholdFor:    tf,
		width:           120,
		height:          36,
		sessionScope:    scopeHerdr,
		viewMode:        viewBrief,
		newestFirst:     true,
		searchTurnCache: make(map[string]*store.Turn),
		focusStartedAt:  time.Now(),
	}
	m.loadSessions()
	m.loadSelectedSession()
	return m
}

func (m *model) loadSessions() {
	snapFn := m.opts.SnapshotFn
	if snapFn == nil {
		snapFn = herdr.SnapshotPanes
	}
	panes := snapFn()

	overviews, _ := m.st.ListSessionOverviews(m.opts.Repo, 150)
	ovByID := make(map[string]store.SessionOverview, len(overviews))
	ovByPath := make(map[string]store.SessionOverview, len(overviews))
	for _, ov := range overviews {
		ovByID[ov.SessionID] = ov
		if ov.SourcePath != "" {
			ovByPath[ov.SourcePath] = ov
		}
	}

	m.allSessions = nil
	seen := make(map[string]bool)
	m.liveCount = 0
	m.historicCount = 0

	m.appendLiveSessions(panes, ovByID, ovByPath, seen)
	m.appendHistoricSessions(overviews, seen)

	if m.liveCount == 0 && m.sessionScope == scopeHerdr {
		m.sessionScope = scopeAll
	}
	m.applySessionFilter("")
	for i, s := range m.sessions {
		if s.Focused {
			m.sessIdx = i
			break
		}
	}
}

func (m *model) appendLiveSessions(
	panes []herdr.PaneInfo,
	ovByID, ovByPath map[string]store.SessionOverview,
	seen map[string]bool,
) {
	for _, p := range panes {
		ov, ok := ovByID[p.SessionID]
		if !ok && p.SessionPath != "" {
			ov, ok = ovByPath[p.SessionPath]
		}
		sid := p.SessionID
		if ok {
			sid = ov.SessionID
		}
		if sid != "" {
			if seen[sid] {
				continue
			}
			seen[sid] = true
		}

		repo := displayRepo(ov.Repo, firstNonEmpty(ov.Cwd, p.Cwd))
		if m.opts.Repo != "" && repo != m.opts.Repo && ov.Repo != m.opts.Repo {
			continue
		}
		title := firstNonEmpty(p.Title, readPiSessionTitle(ov.SourcePath), cleanSnippet(ov.FirstPrompt), shortID(sid))
		entry := sessionEntry{
			SessionID:   sid,
			Title:       title,
			Repo:        repo,
			Branch:      ov.Branch,
			LivePane:    p.ID,
			LiveStatus:  firstNonEmpty(p.Status, "live"),
			Focused:     p.Focused,
			UpdatedAt:   ov.UpdatedAt,
			TurnCount:   ov.TurnCount,
			SignalCount: ov.SignalCount,
		}
		if sid != "" {
			if mf, _ := m.st.LatestManifest(sid); mf != nil {
				entry.Status = manifest.FormatHerdrToken(mf)
				entry.Goal = mf.Contract.Goal
			}
		}
		m.allSessions = append(m.allSessions, entry)
		m.liveCount++
	}
}

func (m *model) appendHistoricSessions(overviews []store.SessionOverview, seen map[string]bool) {
	for _, ov := range overviews {
		if seen[ov.SessionID] {
			continue
		}
		repo := displayRepo(ov.Repo, ov.Cwd)
		isSub := isSubagentSession(ov)
		var mfStatus, mfGoal string
		if mf, _ := m.st.LatestManifest(ov.SessionID); mf != nil {
			mfStatus = manifest.FormatHerdrToken(mf)
			mfGoal = mf.Contract.Goal
		}
		title := firstNonEmpty(mfGoal, readPiSessionTitle(ov.SourcePath), cleanSnippet(ov.FirstPrompt), shortID(ov.SessionID))
		m.allSessions = append(m.allSessions, sessionEntry{
			SessionID:   ov.SessionID,
			Title:       title,
			Repo:        repo,
			Branch:      ov.Branch,
			Status:      mfStatus,
			Goal:        mfGoal,
			UpdatedAt:   ov.UpdatedAt,
			TurnCount:   ov.TurnCount,
			SignalCount: ov.SignalCount,
			IsSubagent:  isSub,
		})
		if !isSub {
			m.historicCount++
		}
	}
}

func (m *model) applySessionFilter(keepSessionID string) {
	m.sessions = nil
	for _, s := range m.allSessions {
		switch m.sessionScope {
		case scopeHerdr:
			if s.LivePane == "" {
				continue
			}
		case scopeAll:
			if s.IsSubagent && s.LivePane == "" {
				continue
			}
		case scopeAllWithSub:
		}
		m.sessions = append(m.sessions, s)
	}
	if keepSessionID != "" {
		if idx := m.findSessionIdx(keepSessionID); idx >= 0 {
			m.sessIdx = idx
			return
		}
	}
	if m.sessIdx >= len(m.sessions) {
		m.sessIdx = max(0, len(m.sessions)-1)
	}
}

func (m *model) cycleSessionScope(delta int) {
	curID := m.focusSessionID
	next := (m.sessionScope + delta + scopeCount) % scopeCount
	if next == scopeHerdr && m.liveCount == 0 {
		next = (next + delta + scopeCount) % scopeCount
	}
	m.sessionScope = next
	m.applySessionFilter(curID)
	m.loadSelectedSession()
}

func (m *model) cycleView(delta int) {
	m.searchActive = false
	m.viewMode = (m.viewMode + delta + viewCount) % viewCount
	m.overlay = overlayNone
	m.readerScroll = 0
	m.turnIdx = 0
	m.applyFilter()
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
	m.overlay = overlayNone
	m.readerScroll = 0
	m.countDecisions, m.countFindings, m.countHistory, m.countRisks = 0, 0, 0, 0

	if len(m.sessions) == 0 || m.sessIdx < 0 || m.sessIdx >= len(m.sessions) {
		m.focusSessionID = ""
		return
	}
	sel := m.sessions[m.sessIdx]
	m.focusSessionID = sel.SessionID
	m.focusRepo = sel.Repo
	m.focusStartedAt = time.Now()
	if sel.SessionID == "" {
		return
	}

	m.currentManifest, _ = m.st.LatestManifest(sel.SessionID)
	rawTurns, _ := m.st.GetSessionTurns(sel.SessionID)
	jMap, _ := m.st.GetSessionJudgmentsFiltered(sel.SessionID, m.opts.Schema, m.opts.PreferredSchema)

	for _, t := range rawTurns {
		row := buildTurnRow(t, jMap[t.TurnID], m.thresholdFor)
		m.turns = append(m.turns, row)
		if row.Kinds["decision"] {
			m.countDecisions++
		}
		if row.Kinds["finding"] {
			m.countFindings++
		}
		if strings.TrimSpace(t.ProseText) != "" {
			m.countHistory++
		}
		if row.Kinds["risk"] {
			m.countRisks++
		}
	}
	m.applyFilter()
}

func buildTurnRow(t store.Turn, judgments []store.Judgment, thresholdFor func(string) float64) turnRow {
	row := turnRow{Turn: t, Kinds: map[string]bool{}}
	seenLabel := map[string]bool{}
	addLabel := func(label string) {
		if !seenLabel[label] {
			seenLabel[label] = true
			row.Labels = append(row.Labels, label)
		}
	}
	for _, j := range judgments {
		if j.ScalarValue < thresholdFor(j.QuestionID) {
			continue
		}
		row.Signals = append(row.Signals, fmt.Sprintf("%s %.2f", j.QuestionID, j.ScalarValue))
		switch j.QuestionID {
		case "needs_input", "awaits_role":
			row.Kinds["decision"] = true
			row.Kinds["brief"] = true
			addLabel("Needs Input")
		case "commits_decision", "sets_direction":
			row.Kinds["decision"] = true
			row.Kinds["brief"] = true
			addLabel("Decision")
		case "redirects_or_overrules", "supersedes_prior":
			row.Kinds["decision"] = true
			row.Kinds["brief"] = true
			addLabel("Redirect")
		case "establishes_finding":
			row.Kinds["finding"] = true
			row.Kinds["brief"] = true
			addLabel("Finding")
		case "delivers_milestone":
			row.Kinds["decision"] = true
			row.Kinds["brief"] = true
			addLabel("Milestone")
		case "flags_risk", "flags_assumption_or_risk", "is_irreversible":
			row.Kinds["risk"] = true
			addLabel("Risk")
		case "states_assumption":
			row.Kinds["risk"] = true
			addLabel("Assumption")
		case "signals_friction", "needs_evidence":
			row.Kinds["risk"] = true
			addLabel("Friction")
		}
	}

	switch {
	case seenLabel["Needs Input"]:
		row.Glyph = "?"
	case seenLabel["Redirect"]:
		row.Glyph = "↩"
	case seenLabel["Decision"]:
		row.Glyph = "◆"
	case seenLabel["Finding"]:
		row.Glyph = "◈"
	case seenLabel["Milestone"]:
		row.Glyph = "★"
	case seenLabel["Risk"] || seenLabel["Assumption"] || seenLabel["Friction"]:
		row.Glyph = "!"
	default:
		row.Glyph = " "
	}
	return row
}

func (m *model) applyFilter() {
	m.filteredTurns = nil
	if m.viewMode == viewBrief {
		// Brief lists the most recent turning points (newest-first, capped to 8) without dumping the full transcript.
		for i := len(m.turns) - 1; i >= 0; i-- {
			if m.turns[i].Kinds["brief"] {
				m.filteredTurns = append(m.filteredTurns, m.turns[i])
				if len(m.filteredTurns) >= 8 {
					break
				}
			}
		}
		// Fallback only when a session has neither Manifest nor turning points: show the opening prompt.
		if len(m.filteredTurns) == 0 && m.currentManifest == nil {
			for _, r := range m.turns {
				if strings.TrimSpace(r.Turn.ProseText) != "" {
					m.filteredTurns = append(m.filteredTurns, r)
					break
				}
			}
		}
		if m.turnIdx >= len(m.filteredTurns) {
			m.turnIdx = max(0, len(m.filteredTurns)-1)
		}
		return
	}

	for _, r := range m.turns {
		switch m.viewMode {
		case viewDecisions:
			if !r.Kinds["decision"] {
				continue
			}
		case viewFindings:
			if !r.Kinds["finding"] {
				continue
			}
		case viewHistory:
			if strings.TrimSpace(r.Turn.ProseText) == "" {
				continue
			}
		case viewRisks:
			if !r.Kinds["risk"] {
				continue
			}
		}
		m.filteredTurns = append(m.filteredTurns, r)
	}
	if m.newestFirst && len(m.filteredTurns) > 1 {
		slices.Reverse(m.filteredTurns)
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
			return m.handleFlagKey(msg)
		}
		if m.searchInputMode {
			return m.handleSearchInputKey(msg)
		}
		return m.handleNormalKey(msg)
	}
	return m, nil
}

func (m model) handleFlagKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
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
		m.flagNote = trimLastRune(m.flagNote)
	case tea.KeyRunes, tea.KeySpace:
		m.flagNote += msg.String()
	}
	return m, nil
}

func (m model) handleSearchInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.Type {
	case tea.KeyEsc:
		m.searchInputMode = false
		if len(m.searchHits) == 0 {
			m.searchActive = false
		}
	case tea.KeyEnter:
		m.searchInputMode = false
		m.runSearch()
	case tea.KeyBackspace:
		m.searchQuery = trimLastRune(m.searchQuery)
	case tea.KeyRunes, tea.KeySpace:
		m.searchQuery += msg.String()
	}
	return m, nil
}

func (m model) handleNormalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		return m.handleEsc()
	case "q", "ctrl+c":
		return m, tea.Quit
	case "/":
		m.searchInputMode = true
		m.statusMsg = ""
	case "tab":
		m.rotateFocusedTab(1)
	case "shift+tab":
		m.rotateFocusedTab(-1)
	case "h", "left":
		m.overlay = overlayNone
		m.focusPane = 0
	case "l", "right":
		m.focusPane = 1
	case "o":
		if m.viewMode != viewBrief {
			m.newestFirst = !m.newestFirst
			m.turnIdx = 0
			m.applyFilter()
		}
	case "m":
		m.toggleManifestReader()
	case "n":
		if m.overlay == overlayTurnReader && m.turnIdx < len(m.filteredTurns)-1 {
			m.turnIdx++
			m.readerScroll = 0
		}
	case "p":
		if m.overlay == overlayTurnReader && m.turnIdx > 0 {
			m.turnIdx--
			m.readerScroll = 0
		}
	case "f":
		if !m.searchActive && len(m.filteredTurns) > 0 {
			m.flagMode = true
			m.flagNote = ""
		}
	case "enter":
		m.handleEnter()
	case "j", "down":
		m.moveSelection(1)
	case "k", "up":
		m.moveSelection(-1)
	case "pgdown", "ctrl+d":
		if m.overlay != overlayNone {
			m.readerScroll += 10
		}
	case "pgup", "ctrl+u":
		if m.overlay != overlayNone {
			m.readerScroll = max(0, m.readerScroll-10)
		}
	}
	return m, nil
}

func (m model) handleEsc() (tea.Model, tea.Cmd) {
	if m.overlay != overlayNone {
		m.overlay = overlayNone
		m.readerScroll = 0
		return m, nil
	}
	if m.searchActive {
		m.searchActive = false
		m.searchHits = nil
		m.statusMsg = ""
		return m, nil
	}
	return m, tea.Quit
}

func (m *model) toggleManifestReader() {
	if m.overlay == overlayManifestReader {
		m.overlay = overlayNone
		m.readerScroll = 0
		return
	}
	if m.currentManifest == nil {
		m.statusMsg = "No Manifest reported yet for this session"
		return
	}
	m.overlay = overlayManifestReader
	m.readerScroll = 0
	m.focusPane = 1
}

func (m *model) rotateFocusedTab(delta int) {
	if m.focusPane == 0 {
		m.cycleSessionScope(delta)
	} else {
		m.cycleView(delta)
	}
}

func (m *model) handleEnter() {
	if m.searchActive {
		if len(m.searchHits) > 0 && m.searchIdx < len(m.searchHits) {
			m.jumpToHit(m.searchHits[m.searchIdx])
		}
		return
	}
	if m.focusPane == 0 {
		m.focusPane = 1
		return
	}
	if len(m.filteredTurns) == 0 {
		return
	}
	if m.overlay == overlayTurnReader {
		m.overlay = overlayNone
		m.readerScroll = 0
		return
	}
	m.overlay = overlayTurnReader
	m.readerScroll = 0
	t := m.filteredTurns[m.turnIdx].Turn
	_ = m.st.RecordTelemetry(store.TelemetryEvent{
		EventType: "mem_show",
		Repo:      t.Repo,
		SessionID: t.SessionID,
		TurnID:    t.TurnID,
		ValueNum:  1,
	})
}

func (m *model) moveSelection(delta int) {
	if m.overlay != overlayNone {
		m.readerScroll = max(0, m.readerScroll+delta)
		return
	}
	if m.searchActive && m.focusPane == 1 {
		next := m.searchIdx + delta
		if next >= 0 && next < len(m.searchHits) {
			m.searchIdx = next
		}
		return
	}
	if m.focusPane == 0 {
		next := m.sessIdx + delta
		if next >= 0 && next < len(m.sessions) {
			m.sessIdx = next
			m.searchActive = false
			m.statusMsg = ""
			m.loadSelectedSession()
		}
		return
	}
	next := m.turnIdx + delta
	if next >= 0 && next < len(m.filteredTurns) {
		m.turnIdx = next
	}
}

func (m *model) runSearch() {
	q := strings.TrimSpace(m.searchQuery)
	if q == "" {
		m.searchActive = false
		m.searchHits = nil
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	hits, err := search.Run(ctx, m.st, search.Options{
		Query:           q,
		Repo:            m.opts.Repo,
		Mode:            search.ModeFull,
		Limit:           30,
		Embedder:        m.opts.Embedder,
		JudgeSchema:     m.opts.Schema,
		PreferredSchema: m.opts.PreferredSchema,
		ThresholdFor:    m.thresholdFor,
	})
	if err != nil {
		m.statusMsg = fmt.Sprintf("Search error: %v", err)
		return
	}
	m.searchHits = hits
	m.searchIdx = 0
	m.searchActive = true
	m.overlay = overlayNone
	m.focusPane = 1
	m.statusMsg = fmt.Sprintf("%d hits for %q", len(hits), q)
}

func (m *model) jumpToHit(hit search.Hit) {
	m.searchActive = false
	idx := m.findSessionIdx(hit.SessionID)
	if idx < 0 && m.sessionScope != scopeAllWithSub {
		m.sessionScope = scopeAll
		m.applySessionFilter(hit.SessionID)
		idx = m.findSessionIdx(hit.SessionID)
		if idx < 0 {
			m.sessionScope = scopeAllWithSub
			m.applySessionFilter(hit.SessionID)
			idx = m.findSessionIdx(hit.SessionID)
		}
	}
	if idx >= 0 {
		m.sessIdx = idx
	}
	m.viewMode = viewHistory
	m.loadSelectedSession()
	for i, r := range m.filteredTurns {
		if r.Turn.TurnID == hit.TurnID {
			m.turnIdx = i
			m.overlay = overlayTurnReader
			m.readerScroll = 0
			m.focusPane = 1
			return
		}
	}
}

func (m *model) findSessionIdx(sessionID string) int {
	for i, s := range m.sessions {
		if s.SessionID == sessionID {
			return i
		}
	}
	return -1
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
		m.statusMsg = fmt.Sprintf("Flagged %s", shortID(t.TurnID))
	}
}

func (m model) View() string {
	leftW := max(28, min(38, m.width/3))
	rightW := max(52, m.width-leftW-4)
	bodyH := max(12, m.height-4)

	leftView := m.renderSessionsPane(leftW, bodyH)
	rightView := m.renderRightPane(rightW, bodyH)

	mainView := lipgloss.JoinHorizontal(lipgloss.Top, leftView, rightView)
	return mainView + "\n" + m.renderFooter()
}

func (m model) renderSessionsPane(width, height int) string {
	scopeTabs := []string{
		fmt.Sprintf("Herdr(%d)", m.liveCount),
		fmt.Sprintf("All(%d)", m.liveCount+m.historicCount),
		fmt.Sprintf("+Sub(%d)", len(m.allSessions)),
	}
	scopeTabs[m.sessionScope] = styleBadge.Render("[" + scopeTabs[m.sessionScope] + "]")

	lines := []string{
		styleTitle.Render("Sessions"),
		strings.Join(scopeTabs, " "),
		"",
	}

	if len(m.sessions) == 0 {
		msg := "(no live Herdr panes — Tab for All)"
		if m.sessionScope != scopeHerdr {
			msg = "(no sessions — run `mem ingest`)"
		}
		lines = append(lines, styleDim.Render(msg))
	}

	maxRows := max(5, height-5)
	startS := max(0, m.sessIdx-maxRows/2)
	endS := min(len(m.sessions), startS+maxRows)
	innerW := max(16, width-4)

	for i := startS; i < endS; i++ {
		lines = append(lines, formatSessionRow(m.sessions[i], innerW, i == m.sessIdx))
	}

	box := styleBorder
	if m.focusPane == 0 {
		box = styleFocused
	}
	return box.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

func formatSessionRow(s sessionEntry, innerW int, selected bool) string {
	dot := "  "
	if s.LivePane != "" {
		if s.LiveStatus == "working" {
			dot = "● "
		} else {
			dot = "○ "
		}
	}

	meta := ""
	if s.LivePane == "" {
		meta = shortAge(s.UpdatedAt)
	}

	titleW := innerW - 2
	if meta != "" {
		titleW = innerW - 2 - len([]rune(meta)) - 1
	}
	title := truncateRunes(s.Title, max(8, titleW))
	pad := max(1, innerW-2-len([]rune(title))-len([]rune(meta)))

	if selected {
		raw := dot + title
		if meta != "" {
			raw += strings.Repeat(" ", pad) + meta
		}
		return styleSel.Render(truncateRunes(raw, innerW))
	}

	renderedDot := dot
	if s.LivePane != "" && s.LiveStatus == "working" {
		renderedDot = styleLive.Render(dot)
	} else if s.LivePane != "" {
		renderedDot = styleTitle.Render(dot)
	}
	if meta == "" {
		return renderedDot + title
	}
	return renderedDot + title + strings.Repeat(" ", pad) + styleDim.Render(meta)
}

func (m model) renderRightPane(width, height int) string {
	if m.searchActive {
		return m.renderSearchPane(width, height)
	}
	if m.overlay == overlayTurnReader && len(m.filteredTurns) > 0 {
		return m.renderTurnContextReader(width, height)
	}
	if m.overlay == overlayManifestReader && m.currentManifest != nil {
		return m.renderManifestReader(width, height)
	}

	previewH := min(10, max(6, height/3))
	listH := max(8, height-previewH)
	topBox := m.renderMainRightBox(width, listH)
	previewBox := m.renderLivePreviewBox(width, previewH)
	return lipgloss.JoinVertical(lipgloss.Left, topBox, previewBox)
}

func (m model) renderMainRightBox(width, height int) string {
	innerW := max(24, width-4)
	var lines []string

	// Session header (purely from mem.db; Herdr live badge is optional).
	if len(m.sessions) > 0 && m.sessIdx < len(m.sessions) {
		sel := m.sessions[m.sessIdx]
		hdr := styleTitle.Render(truncateRunes(sel.Title, max(16, innerW/2)))
		if sel.LivePane != "" {
			if sel.LiveStatus == "working" {
				hdr += " " + styleLive.Render("[working]")
			} else {
				hdr += " " + styleDim.Render("["+sel.LiveStatus+"]")
			}
		}
		if meta := m.sessionHeaderMeta(sel); meta != "" {
			hdr += "  " + styleDim.Render(truncateRunes(meta, max(12, innerW/2)))
		}
		lines = append(lines, hdr)
	}

	// View tab bar: Brief (default) -> Decisions -> Findings -> History -> Risks.
	tabs := []string{
		"Brief",
		fmt.Sprintf("Decisions(%d)", m.countDecisions),
		fmt.Sprintf("Findings(%d)", m.countFindings),
		fmt.Sprintf("History(%d)", m.countHistory),
		fmt.Sprintf("Risks(%d)", m.countRisks),
	}
	tabs[m.viewMode] = styleBadge.Render("[" + tabs[m.viewMode] + "]")
	tabLine := strings.Join(tabs, " ")
	if m.viewMode != viewBrief {
		order := "↓new"
		if !m.newestFirst {
			order = "↑old"
		}
		tabLine += "  " + styleDim.Render(order+"(o)")
	}
	lines = append(lines, tabLine)
	lines = append(lines, styleDim.Render(strings.Repeat("─", min(innerW, 76))))

	if m.viewMode == viewBrief {
		lines = append(lines, m.renderBriefBody(innerW, max(3, height-len(lines)-2))...)
	} else {
		lines = append(lines, m.renderLedgerRows(innerW, max(3, height-len(lines)-2))...)
	}

	box := styleBorder
	if m.focusPane == 1 {
		box = styleFocused
	}
	return box.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

// renderBriefBody shows Manifest state (if reported) plus the most recent judged turning points.
func (m model) renderBriefBody(innerW, availRows int) []string {
	var lines []string
	if m.currentManifest != nil {
		mf := m.currentManifest
		tok := manifest.FormatHerdrToken(mf)
		lines = append(lines, styleBadge.Render("Manifest "+tok)+" "+truncateRunes(mf.Contract.Goal, max(14, innerW-len(tok)-20))+"  "+styleDim.Render("[m: expand]"))
		if s := strings.TrimSpace(mf.Contract.Summary); s != "" {
			lines = append(lines, "  "+truncateRunes(cleanSnippet(s), max(14, innerW-2)))
		}
		if w := mf.Contract.WaitingText(); w != "" {
			lines = append(lines, styleRedirect.Render("  Waiting: ")+truncateRunes(cleanSnippet(w), max(14, innerW-11)))
		}
		lines = append(lines, "")
	}

	heading := "Recent turning points (Enter: read · Tab: full ledger)"
	if len(m.filteredTurns) == 0 {
		if m.currentManifest == nil {
			lines = append(lines, styleDim.Render("(no Manifest or judged turns yet — Tab for History)"))
		} else {
			lines = append(lines, styleDim.Render("(no judged turning points yet — press m for full Manifest or Tab for History)"))
		}
		return lines
	}
	if m.countDecisions == 0 && m.countFindings == 0 && m.currentManifest == nil {
		heading = "Opening prompt (no Manifest or judged turns yet — Tab for History)"
	}
	lines = append(lines, styleDim.Render(heading))

	rowBudget := max(2, availRows-len(lines))
	startT := max(0, m.turnIdx-rowBudget/2)
	endT := min(len(m.filteredTurns), startT+rowBudget)
	for i := startT; i < endT; i++ {
		lines = append(lines, formatLedgerRow(m.filteredTurns[i], innerW, i == m.turnIdx))
	}
	return lines
}

func (m model) renderLedgerRows(innerW, availRows int) []string {
	if len(m.filteredTurns) == 0 {
		msg := "(nothing in this view — Tab to switch)"
		if len(m.turns) == 0 {
			msg = "(no ingested turns for this session yet)"
		}
		return []string{styleDim.Render(msg)}
	}
	var lines []string
	startT := max(0, m.turnIdx-availRows/2)
	endT := min(len(m.filteredTurns), startT+availRows)
	for i := startT; i < endT; i++ {
		lines = append(lines, formatLedgerRow(m.filteredTurns[i], innerW, i == m.turnIdx))
	}
	return lines
}

func (m model) sessionHeaderMeta(sel sessionEntry) string {
	var parts []string
	if sel.Repo != "" {
		parts = append(parts, sel.Repo)
	}
	if sel.Branch != "" {
		parts = append(parts, sel.Branch)
	}
	if sel.TurnCount > 0 {
		parts = append(parts, fmt.Sprintf("%d turns", sel.TurnCount))
	}
	if ts := formatTimeLabel(sel.UpdatedAt); ts != "" {
		parts = append(parts, ts)
	}
	return strings.Join(parts, " · ")
}

func formatLedgerRow(r turnRow, innerW int, selected bool) string {
	role := "ai "
	if r.Turn.Role == "user" {
		role = "you"
	}
	glyph := r.Glyph
	if glyph == "" {
		glyph = " "
	}
	snip := turnPreviewText(r.Turn)
	age := shortAge(r.Turn.Timestamp)

	prefix := fmt.Sprintf("%s %s ", role, glyph)
	bodyW := max(8, innerW-len([]rune(prefix))-len([]rune(age))-1)
	body := truncateRunes(snip, bodyW)
	pad := max(1, innerW-len([]rune(prefix))-len([]rune(body))-len([]rune(age)))

	if selected {
		raw := prefix + body
		if age != "" {
			raw += strings.Repeat(" ", pad) + age
		}
		return styleSel.Render(truncateRunes(raw, innerW))
	}

	line := styleDim.Render(role+" ") + renderGlyph(glyph) + " " + body
	if age != "" {
		line += strings.Repeat(" ", pad) + styleDim.Render(age)
	}
	return line
}

func renderGlyph(g string) string {
	switch g {
	case "◆", "★":
		return styleDecision.Render(g)
	case "◈":
		return styleFinding.Render(g)
	case "↩", "?":
		return styleRedirect.Render(g)
	case "!":
		return styleRisk.Render(g)
	default:
		return " "
	}
}

func (m model) renderLivePreviewBox(width, height int) string {
	innerW := max(24, width-4)
	var lines []string

	if len(m.filteredTurns) == 0 || m.turnIdx >= len(m.filteredTurns) {
		lines = append(lines, styleDim.Render("Preview — highlight a turn above to read it here"))
		return styleBorder.Width(width).Height(height).Render(strings.Join(lines, "\n"))
	}

	r := m.filteredTurns[m.turnIdx]
	t := r.Turn
	hdr := fmt.Sprintf("Turn #%d · %s", t.Seq, roleLabel(t.Role))
	if ts := formatTimeLabel(t.Timestamp); ts != "" {
		hdr += " · " + ts
	}
	tagLine := ""
	if len(r.Labels) > 0 {
		tagLine = " · " + strings.Join(r.Labels, ", ")
	}
	lines = append(lines, styleTitle.Render(hdr)+styleBadge.Render(tagLine)+"  "+styleDim.Render("(Enter: full context)"))

	wrapped := wrapLines(cleanBody(t), innerW)
	maxBody := max(2, height-3)
	if len(wrapped) > maxBody {
		wrapped = append(wrapped[:maxBody-1], styleDim.Render("… (press Enter to read in full)"))
	}
	lines = append(lines, wrapped...)

	return styleBorder.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

func (m model) renderTurnContextReader(width, height int) string {
	innerW := max(24, width-4)
	r := m.filteredTurns[m.turnIdx]
	t := r.Turn

	header := fmt.Sprintf("Ledger Turn #%d · %s", t.Seq, roleLabel(t.Role))
	if ts := formatTimeLabel(t.Timestamp); ts != "" {
		header += " · " + ts
	}

	var all []string
	all = append(all, styleTitle.Render(header)+"  "+styleDim.Render("(j/k scroll · n/p next/prev · esc back)"))
	if len(r.Signals) > 0 {
		all = append(all, styleDecision.Render("Judgments: "+strings.Join(r.Signals, " · ")))
	}
	if len(t.TouchedFiles) > 0 {
		all = append(all, styleDim.Render("Files: "+strings.Join(t.TouchedFiles, ", ")))
	}
	all = append(all, styleDim.Render(strings.Repeat("─", min(innerW, 76))))

	prevTurn, nextTurn := m.neighborProseTurns(t.TurnID)
	if prevTurn != nil {
		all = append(all, styleDim.Render(fmt.Sprintf("Before · Turn #%d (%s):", prevTurn.Seq, roleLabel(prevTurn.Role))))
		for _, l := range clipLines(wrapLines(cleanBody(*prevTurn), innerW), 5) {
			all = append(all, styleDim.Render("  "+l))
		}
		all = append(all, "")
	}

	all = append(all, styleBadge.Render(fmt.Sprintf("Selected · Turn #%d (%s):", t.Seq, roleLabel(t.Role))))
	all = append(all, wrapLines(cleanBody(t), innerW)...)

	if nextTurn != nil {
		all = append(all, "")
		all = append(all, styleDim.Render(fmt.Sprintf("After · Turn #%d (%s):", nextTurn.Seq, roleLabel(nextTurn.Role))))
		for _, l := range clipLines(wrapLines(cleanBody(*nextTurn), innerW), 5) {
			all = append(all, styleDim.Render("  "+l))
		}
	}

	avail := max(4, height-2)
	scroll := min(m.readerScroll, max(0, len(all)-1))
	end := min(len(all), scroll+avail)
	return styleFocused.Width(width).Height(height).Render(strings.Join(all[scroll:end], "\n"))
}

func (m model) neighborProseTurns(turnID string) (prev, next *store.Turn) {
	pos := -1
	for i := range m.turns {
		if m.turns[i].Turn.TurnID == turnID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return nil, nil
	}
	for i := pos - 1; i >= 0; i-- {
		if strings.TrimSpace(m.turns[i].Turn.ProseText) != "" {
			cp := m.turns[i].Turn
			prev = &cp
			break
		}
	}
	for i := pos + 1; i < len(m.turns); i++ {
		if strings.TrimSpace(m.turns[i].Turn.ProseText) != "" {
			cp := m.turns[i].Turn
			next = &cp
			break
		}
	}
	return prev, next
}

func (m model) renderManifestReader(width, height int) string {
	innerW := max(24, width-4)
	mf := m.currentManifest

	var all []string
	all = append(all, styleTitle.Render("Manifest")+"  "+styleBadge.Render(manifest.FormatHerdrToken(mf))+"  "+styleDim.Render(fmt.Sprintf("rev:%d · %s · esc/m back", mf.Revision, mf.Repo)))
	all = append(all, styleDim.Render(strings.Repeat("─", min(innerW, 76))))

	addSection := func(label, body string) {
		if strings.TrimSpace(body) == "" {
			return
		}
		all = append(all, styleTitle.Render(label))
		all = append(all, wrapLines(body, innerW)...)
		all = append(all, "")
	}
	addList := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		all = append(all, styleTitle.Render(label))
		for _, it := range items {
			for i, l := range wrapLines(it, innerW-2) {
				if i == 0 {
					all = append(all, "• "+l)
				} else {
					all = append(all, "  "+l)
				}
			}
		}
		all = append(all, "")
	}

	// 1. Session State
	addSection("Goal", mf.Contract.Goal)
	addSection("Summary", mf.Contract.Summary)
	addSection("Waiting On", mf.Contract.WaitingText())

	// 2. Handoff Proof & Decisions
	addList("Decisions", mf.Contract.AllDecisions())
	addList("In Scope", mf.Contract.ScopeIn)
	addList("Out of Scope", mf.Contract.ScopeOut)
	addList("Assumptions", mf.Contract.Assumptions)
	addList("Evidence", mf.Contract.EvidencePaths)

	// 3. Optional Execution Anchors
	if mf.Anchors.Worktree != "" || mf.Anchors.HeadSHA != "" || len(mf.Anchors.TouchedFiles) > 0 || len(mf.Anchors.DeadEnds) > 0 {
		all = append(all, styleDim.Render("── Execution Anchors ──"))
		if mf.Anchors.Branch != "" || mf.Anchors.HeadSHA != "" {
			all = append(all, fmt.Sprintf("Branch: %s · Base: %s · Head: %s", mf.Anchors.Branch, shortID(mf.Anchors.BaseSHA), shortID(mf.Anchors.HeadSHA)))
		}
		if mf.Anchors.Worktree != "" {
			all = append(all, styleDim.Render("Worktree: "+mf.Anchors.Worktree))
		}
		addList("Touched Files", mf.Anchors.TouchedFiles)
		addList("Key Symbols", mf.Anchors.KeySymbols)
		addList("Dead Ends", mf.Anchors.DeadEnds)
	}

	avail := max(4, height-2)
	scroll := min(m.readerScroll, max(0, len(all)-1))
	end := min(len(all), scroll+avail)
	return styleFocused.Width(width).Height(height).Render(strings.Join(all[scroll:end], "\n"))
}

func (m model) renderSearchPane(width, height int) string {
	previewH := min(10, max(6, height/3))
	listH := max(8, height-previewH)
	innerW := max(24, width-4)

	var listLines []string
	listLines = append(listLines, styleTitle.Render(fmt.Sprintf("Search: %q", m.searchQuery))+"  "+styleDim.Render(fmt.Sprintf("(%d hits · enter: full context · esc: back)", len(m.searchHits))))
	listLines = append(listLines, styleDim.Render(strings.Repeat("─", min(innerW, 76))))

	availRows := max(3, listH-4)
	if len(m.searchHits) == 0 {
		listLines = append(listLines, styleDim.Render("(no matches)"))
	} else {
		start := max(0, m.searchIdx-availRows/2)
		end := min(len(m.searchHits), start+availRows)
		for i := start; i < end; i++ {
			h := m.searchHits[i]
			meta := fmt.Sprintf("[%s·%s] ", firstNonEmpty(h.Repo, "?"), shortAge(h.Timestamp))
			snip := cleanSnippet(h.Snippet)
			if i == m.searchIdx {
				listLines = append(listLines, styleSel.Render(truncateRunes(meta+snip, innerW)))
			} else {
				bodyW := max(8, innerW-len([]rune(meta)))
				listLines = append(listLines, styleDim.Render(meta)+truncateRunes(snip, bodyW))
			}
		}
	}
	listBox := styleFocused.Width(width).Height(listH).Render(strings.Join(listLines, "\n"))

	var prevLines []string
	if len(m.searchHits) > 0 && m.searchIdx < len(m.searchHits) {
		h := m.searchHits[m.searchIdx]
		hdr := fmt.Sprintf("Match · %s · Turn #%d (%s) · %s", firstNonEmpty(h.Repo, "?"), h.Seq, roleLabel(h.Role), formatTimeLabel(h.Timestamp))
		prevLines = append(prevLines, styleTitle.Render(hdr))
		body := h.Snippet
		if t := m.lookupSearchTurn(h.TurnID); t != nil {
			body = cleanBody(*t)
		}
		wrapped := wrapLines(body, innerW)
		maxBody := max(2, previewH-3)
		if len(wrapped) > maxBody {
			wrapped = append(wrapped[:maxBody-1], styleDim.Render("… (Enter: open with full context)"))
		}
		prevLines = append(prevLines, wrapped...)
	} else {
		prevLines = append(prevLines, styleDim.Render("Preview"))
	}
	prevBox := styleBorder.Width(width).Height(previewH).Render(strings.Join(prevLines, "\n"))
	return lipgloss.JoinVertical(lipgloss.Left, listBox, prevBox)
}

func (m model) lookupSearchTurn(turnID string) *store.Turn {
	if t, ok := m.searchTurnCache[turnID]; ok {
		return t
	}
	t, err := m.st.GetTurn(turnID)
	if err != nil {
		return nil
	}
	m.searchTurnCache[turnID] = t
	return t
}

func (m model) renderFooter() string {
	if m.flagMode {
		return styleBadge.Render("Flag note (Enter to save, Esc to cancel): ") + m.flagNote + "█"
	}
	if m.searchInputMode {
		return styleBadge.Render("Search memory (Enter to run, Esc to cancel): ") + m.searchQuery + "█"
	}
	tabHint := "tab: scope"
	if m.focusPane == 1 {
		tabHint = "tab: view"
	}
	help := fmt.Sprintf("/: search · ←/→: pane · %s · enter: read · esc: quit", tabHint)
	if m.viewMode != viewBrief {
		help = fmt.Sprintf("/: search · ←/→: pane · %s · o: order · enter: read · esc: quit", tabHint)
	}
	if m.currentManifest != nil {
		help = "m: manifest · " + help
	}
	if m.statusMsg != "" {
		return styleBadge.Render(m.statusMsg) + "  " + styleDim.Render(help)
	}
	return styleDim.Render(help)
}

func cleanBody(t store.Turn) string {
	if s := strings.TrimSpace(t.ProseText); s != "" {
		return s
	}
	if s := strings.TrimSpace(t.Text); s != "" {
		return s
	}
	return turnPreviewText(t)
}

func turnPreviewText(t store.Turn) string {
	if s := cleanSnippet(t.ProseText); s != "" {
		return s
	}
	if s := cleanSnippet(t.Text); s != "" {
		return s
	}
	if len(t.Tools) > 0 {
		var parts []string
		for _, tl := range t.Tools {
			label := tl.Name
			if tl.ExitCode != nil && *tl.ExitCode != 0 {
				label += fmt.Sprintf("(exit %d)", *tl.ExitCode)
			} else if tl.IsError {
				label += "(err)"
			}
			parts = append(parts, label)
			if len(parts) == 3 {
				break
			}
		}
		return "(tools: " + strings.Join(parts, ", ") + ")"
	}
	if t.LastExitCode != nil && *t.LastExitCode != 0 {
		return fmt.Sprintf("(command exit %d)", *t.LastExitCode)
	}
	return "(tool turn)"
}

func roleLabel(role string) string {
	if role == "user" {
		return "you"
	}
	return "ai"
}

func clipLines(lines []string, maxN int) []string {
	if len(lines) <= maxN {
		return lines
	}
	return append(lines[:maxN-1], "…")
}

func displayRepo(repo, cwd string) string {
	if idx := strings.Index(cwd, "/pi-projects/"); idx >= 0 {
		rest := cwd[idx+len("/pi-projects/"):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			return rest[:slash]
		}
		if rest != "" {
			return rest
		}
	}
	if repo != "" {
		return repo
	}
	if cwd != "" {
		return filepath.Base(cwd)
	}
	return ""
}

func isSubagentSession(ov store.SessionOverview) bool {
	if strings.Contains(ov.SourcePath, "/tasks/") {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(ov.FirstPrompt), "You are running as role ")
}

// readPiSessionTitle returns the latest session_info name from the head/tail of a Pi JSONL transcript.
// shortcut: reads only first 32KB and last 64KB to keep TUI startup instant; store session_title in SQLite during ingest if full-file fidelity is ever needed.
func readPiSessionTitle(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()

	const headMax = 32 * 1024
	const tailMax = 64 * 1024
	if size <= headMax+tailMax {
		buf := make([]byte, size)
		n, _ := f.Read(buf)
		return scanSessionInfoName(buf[:n])
	}

	tail := make([]byte, tailMax)
	if _, err := f.Seek(size-tailMax, 0); err == nil {
		n, _ := f.Read(tail)
		if title := scanSessionInfoName(tail[:n]); title != "" {
			return title
		}
	}
	head := make([]byte, headMax)
	if _, err := f.Seek(0, 0); err == nil {
		n, _ := f.Read(head)
		return scanSessionInfoName(head[:n])
	}
	return ""
}

func scanSessionInfoName(buf []byte) string {
	marker := []byte(`"session_info"`)
	if !bytes.Contains(buf, marker) {
		return ""
	}
	var title string
	for _, line := range bytes.Split(buf, []byte{'\n'}) {
		if !bytes.Contains(line, marker) {
			continue
		}
		var entry struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Type == "session_info" && strings.TrimSpace(entry.Name) != "" {
			title = strings.TrimSpace(entry.Name)
		}
	}
	return title
}

func parseTimestamp(ts string) (time.Time, bool) {
	if ts == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func shortAge(ts string) string {
	t, ok := parseTimestamp(ts)
	if !ok {
		return ""
	}
	d := max(0, time.Since(t))
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return t.Format("Jan 2")
	}
}

func formatTimeLabel(ts string) string {
	t, ok := parseTimestamp(ts)
	if !ok {
		return ""
	}
	d := max(0, time.Since(t))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Format("Jan 2")
	}
}

func cleanSnippet(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	if maxLen == 1 {
		return "…"
	}
	return string(r[:maxLen-1]) + "…"
}

func trimLastRune(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return ""
	}
	return string(r[:len(r)-1])
}

func wrapLines(text string, width int) []string {
	if width <= 10 {
		width = 60
	}
	var out []string
	for _, para := range strings.Split(text, "\n") {
		if strings.TrimSpace(para) == "" {
			out = append(out, "")
			continue
		}
		words := strings.Fields(para)
		cur := ""
		for _, w := range words {
			if cur == "" {
				cur = w
			} else if len([]rune(cur))+1+len([]rune(w)) <= width {
				cur += " " + w
			} else {
				out = append(out, cur)
				cur = w
			}
		}
		if cur != "" {
			out = append(out, cur)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
