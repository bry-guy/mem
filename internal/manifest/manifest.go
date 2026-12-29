package manifest

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/store"
)

type Brief struct {
	Session        *store.Session    `json:"session,omitempty"`
	Manifest       *store.Manifest   `json:"manifest,omitempty"`
	KeyTurns       []TurnCoordinate  `json:"key_turns"`
	OpenRisks      []TurnCoordinate  `json:"open_risks,omitempty"`
	RecentSessions []SessionBriefRow `json:"recent_sessions,omitempty"`
}

type TurnCoordinate struct {
	TurnID    string   `json:"turn_id"`
	Seq       int      `json:"seq"`
	Role      string   `json:"role"`
	Timestamp string   `json:"ts"`
	Signals   []string `json:"signals,omitempty"`
	Snippet   string   `json:"snippet"`
}

type SessionBriefRow struct {
	SessionID string `json:"session_id"`
	Repo      string `json:"repo"`
	Branch    string `json:"branch"`
	Status    string `json:"status"`
	Goal      string `json:"goal,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// PopulateAnchors fills ~85% deterministic git/worktree anchors for a Manifest from cwd.
func PopulateAnchors(cwd string, existing store.ManifestAnchors) (repo string, anchors store.ManifestAnchors) {
	anchors = existing
	if cwd == "" {
		return "", anchors
	}
	if top, err := gitOut(cwd, "rev-parse", "--show-toplevel"); err == nil && top != "" {
		if anchors.Worktree == "" {
			anchors.Worktree = top
		}
		repo = filepath.Base(top)
		if common, err := gitOut(cwd, "rev-parse", "--git-common-dir"); err == nil && common != "" {
			if !filepath.IsAbs(common) {
				common = filepath.Join(cwd, common)
			}
			common = filepath.Clean(common)
			if filepath.Base(common) == ".git" {
				repo = filepath.Base(filepath.Dir(common))
			}
		}
		if anchors.Branch == "" {
			if br, err := gitOut(cwd, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
				anchors.Branch = br
			}
		}
		if anchors.HeadSHA == "" {
			if sha, err := gitOut(cwd, "rev-parse", "--short=12", "HEAD"); err == nil {
				anchors.HeadSHA = sha
			}
		}
		if anchors.BaseSHA == "" {
			for _, ref := range []string{"main", "master", "HEAD~1"} {
				if base, err := gitOut(cwd, "merge-base", "HEAD", ref); err == nil && base != "" {
					if len(base) > 12 {
						base = base[:12]
					}
					anchors.BaseSHA = base
					break
				}
			}
		}
		if len(anchors.TouchedFiles) == 0 {
			anchors.TouchedFiles = detectTouchedFiles(cwd, anchors.BaseSHA)
		}
		if len(anchors.SharedSurfaces) == 0 {
			anchors.SharedSurfaces = detectSharedSurfaces(anchors.TouchedFiles)
		}
	} else {
		repo = filepath.Base(cwd)
	}
	return repo, anchors
}

func detectTouchedFiles(cwd, baseSHA string) []string {
	seen := make(map[string]bool)
	addLines := func(raw string) {
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				seen[line] = true
			}
		}
	}
	if baseSHA != "" {
		if diff, err := gitOut(cwd, "diff", "--name-only", baseSHA+"..HEAD"); err == nil {
			addLines(diff)
		}
	}
	if unstaged, err := gitOut(cwd, "diff", "--name-only"); err == nil {
		addLines(unstaged)
	}
	if staged, err := gitOut(cwd, "diff", "--cached", "--name-only"); err == nil {
		addLines(staged)
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func detectSharedSurfaces(files []string) []string {
	var out []string
	for _, f := range files {
		base := strings.ToLower(filepath.Base(f))
		low := strings.ToLower(f)
		if strings.HasSuffix(base, ".lock") ||
			base == "package-lock.json" ||
			base == "pnpm-lock.yaml" ||
			base == "go.mod" ||
			base == "go.sum" ||
			base == "package.json" ||
			base == "mise.toml" ||
			strings.Contains(low, "migration") ||
			strings.HasSuffix(base, ".sql") ||
			strings.HasSuffix(base, ".proto") ||
			strings.Contains(base, "openapi") ||
			strings.Contains(base, "schema") {
			out = append(out, f)
		}
	}
	return out
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

// BuildBrief assembles a concise briefing for one session (or recent active sessions when sessionID=="").
func BuildBrief(st *store.Store, sessionID, repo string, limit int) (*Brief, error) {
	return BuildBriefWithThreshold(st, sessionID, repo, limit, nil)
}

// BuildBriefWithThreshold builds a briefing using an optional per-question probability threshold function.
type BriefOptions struct {
	SessionID       string
	Repo            string
	HiddenRepos     []string // left out of the session list
	Limit           int
	Schema          string // optional judgment schema pin (e.g. "2.0.0", "1.0.0", or exact schema_hash)
	PreferredSchema string // optional active schema_hash preferred in auto mode
	ThresholdFor    func(string) float64
}

func BuildBriefWithThreshold(st *store.Store, sessionID, repo string, limit int, thresholdFor func(string) float64) (*Brief, error) {
	return BuildBriefWithOptions(st, BriefOptions{
		SessionID:    sessionID,
		Repo:         repo,
		Limit:        limit,
		ThresholdFor: thresholdFor,
	})
}

func BuildBriefWithOptions(st *store.Store, opts BriefOptions) (*Brief, error) {
	sessionID := opts.SessionID
	repo := opts.Repo
	limit := opts.Limit
	thresholdFor := opts.ThresholdFor
	if thresholdFor == nil {
		thresholdFor = func(string) float64 { return config.DefaultJudgeThreshold }
	}
	if limit <= 0 {
		limit = 10
	}
	if sessionID == "" {
		sessions, err := st.ListSessions(repo, limit, opts.HiddenRepos...)
		if err != nil {
			return nil, err
		}
		b := &Brief{}
		for _, sess := range sessions {
			row := SessionBriefRow{
				SessionID: sess.SessionID,
				Repo:      sess.Repo,
				Branch:    sess.Branch,
				Status:    "ACTIVE",
				UpdatedAt: sess.UpdatedAt,
			}
			if m, _ := st.LatestManifest(sess.SessionID); m != nil {
				row.Status = m.Status
				row.Goal = m.Contract.Goal
			}
			b.RecentSessions = append(b.RecentSessions, row)
		}
		return b, nil
	}

	sess, err := st.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	m, err := st.LatestManifest(sessionID)
	if err != nil {
		return nil, err
	}
	turns, err := st.GetSessionTurns(sessionID)
	if err != nil {
		return nil, err
	}
	jMap, err := st.GetSessionJudgmentsFiltered(sessionID, opts.Schema, opts.PreferredSchema)
	if err != nil {
		return nil, err
	}

	b := &Brief{
		Session:  sess,
		Manifest: m,
	}

	keySignals := map[string]bool{
		"sets_direction":         true,
		"redirects_or_overrules": true,
		"commits_decision":       true,
		"supersedes_prior":       true,
		"establishes_finding":    true,
		"needs_input":            true,
		"awaits_role":            true, // legacy v2 alias
		"delivers_milestone":     true,
		"verifies_with_evidence": true,
	}
	riskSignals := map[string]bool{
		"flags_risk":               true,
		"states_assumption":        true,
		"flags_assumption_or_risk": true,
		"signals_friction":         true,
	}

	for _, t := range turns {
		js := jMap[t.TurnID]
		var hitKey []string
		isRisk := false
		for _, j := range js {
			if j.ScalarValue >= thresholdFor(j.QuestionID) {
				if keySignals[j.QuestionID] {
					hitKey = append(hitKey, fmt.Sprintf("%s=%.2f", j.QuestionID, j.ScalarValue))
				}
				if riskSignals[j.QuestionID] {
					isRisk = true
					hitKey = append(hitKey, fmt.Sprintf("%s=%.2f", j.QuestionID, j.ScalarValue))
				}
			}
		}
		if len(hitKey) > 0 {
			coord := TurnCoordinate{
				TurnID:    t.TurnID,
				Seq:       t.Seq,
				Role:      t.Role,
				Timestamp: t.Timestamp,
				Signals:   hitKey,
				Snippet:   snippet(t, 140),
			}
			b.KeyTurns = append(b.KeyTurns, coord)
			if isRisk {
				b.OpenRisks = append(b.OpenRisks, coord)
			}
		}
	}

	// If session has no judgments yet, include first + most recent turns as anchors.
	if len(b.KeyTurns) == 0 && len(turns) > 0 {
		picks := []store.Turn{turns[0]}
		if len(turns) > 1 {
			start := len(turns) - 4
			if start < 1 {
				start = 1
			}
			picks = append(picks, turns[start:]...)
		}
		for _, t := range picks {
			b.KeyTurns = append(b.KeyTurns, TurnCoordinate{
				TurnID:    t.TurnID,
				Seq:       t.Seq,
				Role:      t.Role,
				Timestamp: t.Timestamp,
				Snippet:   snippet(t, 140),
			})
		}
	}
	return b, nil
}

// FormatHerdrToken formats a discrete verified state token strictly under Herdr's 80-character cap.
func FormatHerdrToken(m *store.Manifest) string {
	if m == nil {
		return "ACTIVE"
	}
	tok := strings.ToUpper(strings.TrimSpace(m.Status))
	switch tok {
	case "DONE_ASSUMPTIONS":
		tok = fmt.Sprintf("DONE (ASSUMPTIONS:%d)", len(m.Contract.Assumptions))
	case "DONE":
		if len(m.Contract.Assumptions) > 0 {
			tok = fmt.Sprintf("DONE (ASSUMPTIONS:%d)", len(m.Contract.Assumptions))
		}
	case "NEEDS_YOU":
		tok = "NEEDS YOU"
	case "":
		tok = "ACTIVE"
	}
	if len(tok) > 80 {
		tok = tok[:80]
	}
	return tok
}

func snippet(t store.Turn, maxLen int) string {
	s := strings.TrimSpace(t.ProseText)
	if s == "" {
		s = strings.TrimSpace(t.Text)
	}
	if s == "" && len(t.Tools) > 0 {
		var parts []string
		for _, tl := range t.Tools {
			if tl.Path != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)", tl.Name, tl.Path))
			} else {
				parts = append(parts, tl.Name)
			}
		}
		s = "[tools: " + strings.Join(parts, ", ") + "]"
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen {
		return s[:maxLen-1] + "…"
	}
	return s
}
