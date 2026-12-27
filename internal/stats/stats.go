package stats

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/store"
)

type Options struct {
	Since string // e.g. "30d", "7d", "2026-11-01"
	Until string // same formats as Since; empty means now
	Repo  string
}

// rolePrompt opens every session that another session started as a role run.
const rolePrompt = "You are running as role "

type BucketStats struct {
	Key                       string  `json:"key"`
	Sessions                  int     `json:"sessions"`
	HumanTurns                int     `json:"human_turns"`
	AgentTurns                int     `json:"agent_turns"`
	DelegatedSessions         int     `json:"delegated_sessions"`
	DelegatedAgentTurns       int     `json:"delegated_agent_turns"`
	BoundaryHumanTurns        int     `json:"boundary_human_turns"`
	MidFlightHumanTurns       int     `json:"mid_flight_human_turns"`
	MidFlightInterventionRate float64 `json:"mid_flight_intervention_rate"`
	RedirectTurns             int     `json:"redirect_turns"`
	WarmupTokensTotal         int     `json:"warmup_tokens_total"`
	WarmupTokensPerSession    float64 `json:"warmup_tokens_per_session"`
	MainMerges                int     `json:"main_merges"`
	DemoMerges                int     `json:"demo_merges"`
	DemoToShipYield           float64 `json:"demo_to_ship_yield"`
	MergesPerHumanTurn        float64 `json:"merges_per_human_turn"`
	AgentTurnsPerHumanTurn    float64 `json:"agent_turns_per_human_turn"`
	MemShowCalls              int     `json:"mem_show_calls"`
	HydrationRate             float64 `json:"coordinator_hydration_rate"`
	TriageLatencySecAvg       float64 `json:"triage_latency_sec_avg"`
	TriageEvents              int     `json:"triage_events"`
}

type Report struct {
	GeneratedAt string        `json:"generated_at"`
	Since       string        `json:"since"`
	Until       string        `json:"until,omitempty"`
	RepoFilter  string        `json:"repo_filter,omitempty"`
	Overall     BucketStats   `json:"overall"`
	ByRepo      []BucketStats `json:"by_repo"`
	ByWeek      []BucketStats `json:"by_week"`
}

type Comparison struct {
	BaselineSince                  string      `json:"baseline_since"`
	BaselineGeneratedAt            string      `json:"baseline_generated_at"`
	CurrentSince                   string      `json:"current_since"`
	CurrentGeneratedAt             string      `json:"current_generated_at"`
	DeltaMergesPerHumanTurn        float64     `json:"delta_merges_per_human_turn"`
	DeltaAgentTurnsPerHumanTurn    float64     `json:"delta_agent_turns_per_human_turn"`
	DeltaMidFlightInterventionRate float64     `json:"delta_mid_flight_intervention_rate"`
	DeltaWarmupTokensPerSession    float64     `json:"delta_warmup_tokens_per_session"`
	DeltaTriageLatencySecAvg       float64     `json:"delta_triage_latency_sec_avg"`
	DeltaHydrationRate             float64     `json:"delta_coordinator_hydration_rate"`
	Baseline                       BucketStats `json:"baseline"`
	Current                        BucketStats `json:"current"`
}

func ParseSince(s string) (time.Time, error) {
	if s == "" {
		return time.Now().UTC().AddDate(0, 0, -30), nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid since %q: %w", s, err)
		}
		return time.Now().UTC().AddDate(0, 0, -n), nil
	}
	if strings.HasSuffix(s, "w") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "w"))
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid since %q: %w", s, err)
		}
		return time.Now().UTC().AddDate(0, 0, -7*n), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported --since format %q (use e.g. 30d, 4w, 2026-12-01)", s)
}

func Compute(st *store.Store, opts Options) (*Report, error) {
	sinceTime, err := ParseSince(opts.Since)
	if err != nil {
		return nil, err
	}
	sinceISO := sinceTime.Format(time.RFC3339)
	untilTime := time.Now().UTC()
	if opts.Until != "" {
		if untilTime, err = ParseSince(opts.Until); err != nil {
			return nil, err
		}
	}
	untilISO := untilTime.Format(time.RFC3339)

	// Load judged redirect turn IDs (redirects_or_overrules >= 0.70). Only each turn's newest judgment counts, so a
	// turn scored by several judges doesn't get several chances to pass.
	redirectTurns := make(map[string]bool)
	jRows, err := st.DB.Query(`
		SELECT turn_id FROM (
			SELECT turn_id, scalar_value, ROW_NUMBER() OVER (PARTITION BY turn_id ORDER BY judged_at DESC) AS n
			FROM judgments WHERE question_id = 'redirects_or_overrules'
		) WHERE n = 1 AND scalar_value >= 0.70
	`)
	if err == nil {
		for jRows.Next() {
			var tid string
			if jRows.Scan(&tid) == nil {
				redirectTurns[tid] = true
			}
		}
		_ = jRows.Close()
	}

	// Load whole sessions that were active in the window: a session's kickoff and last message can fall outside it.
	q := `
		SELECT t.turn_id, t.session_id, t.role, t.ts, t.token_est, t.repo,
			s.source_path LIKE '%/tasks/%' OR (t.role = 'user' AND t.text LIKE ? || '%')
		FROM turns t JOIN sessions s ON s.session_id = t.session_id
		WHERE t.origin = '' AND t.session_id IN (
			SELECT session_id FROM turns WHERE origin = '' AND ts >= ? AND ts < ?
		)`
	args := []any{rolePrompt, sinceISO, untilISO}
	if opts.Repo != "" {
		q += ` AND t.repo = ?`
		args = append(args, opts.Repo)
	}
	q += ` ORDER BY t.session_id, t.seq ASC`

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type turnLite struct {
		turnID    string
		sessionID string
		role      string
		ts        string
		tokens    int
		repo      string
	}
	delegated := make(map[string]bool)
	seenTurn := make(map[string]bool) // a copied session file keeps its entry ids and times
	sessTurns := make(map[string][]turnLite)
	for rows.Next() {
		var tl turnLite
		var isDelegated bool
		if err := rows.Scan(&tl.turnID, &tl.sessionID, &tl.role, &tl.ts, &tl.tokens, &tl.repo, &isDelegated); err != nil {
			return nil, err
		}
		if isDelegated {
			delegated[tl.sessionID] = true
		}
		entry := tl.turnID[strings.LastIndex(tl.turnID, ":")+1:] + "|" + tl.ts
		if seenTurn[entry] {
			continue
		}
		seenTurn[entry] = true
		sessTurns[tl.sessionID] = append(sessTurns[tl.sessionID], tl)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	overall := &BucketStats{Key: "overall"}
	byRepo := make(map[string]*BucketStats)
	byWeek := make(map[string]*BucketStats)

	getBucket := func(m map[string]*BucketStats, k string) *BucketStats {
		if k == "" {
			k = "unknown"
		}
		b, ok := m[k]
		if !ok {
			b = &BucketStats{Key: k}
			m[k] = b
		}
		return b
	}

	inWindow := func(ts string) bool { return ts >= sinceISO && ts < untilISO }
	for sessionID, list := range sessTurns {
		first := 0
		for first < len(list) && !inWindow(list[first].ts) {
			first++
		}
		if first == len(list) {
			continue
		}
		repo := list[first].repo
		week := isoWeekKey(list[first].ts)
		rb := getBucket(byRepo, repo)
		wb := getBucket(byWeek, week)

		// Subagent and role-run prompts come from an agent, so they say nothing about how often a human steps in.
		if delegated[sessionID] {
			for _, b := range []*BucketStats{overall, rb, wb} {
				b.DelegatedSessions++
				for _, tl := range list {
					if tl.role == "assistant" && inWindow(tl.ts) {
						b.DelegatedAgentTurns++
					}
				}
			}
			continue
		}
		for _, b := range []*BucketStats{overall, rb, wb} {
			b.Sessions++
		}

		// Identify user turns in this session so we can cleanly split boundary vs mid-flight.
		var userIdxs []int
		for i, tl := range list {
			if tl.role == "user" {
				userIdxs = append(userIdxs, i)
			} else if tl.role == "assistant" && inWindow(tl.ts) {
				for _, b := range []*BucketStats{overall, rb, wb} {
					b.AgentTurns++
				}
			}
		}

		for pos, idx := range userIdxs {
			tl := list[idx]
			if !inWindow(tl.ts) {
				continue
			}
			isBoundary := pos == 0 || pos == len(userIdxs)-1
			isRedirect := redirectTurns[tl.turnID]
			isWarmup := pos < 2 || isRedirect
			for _, b := range []*BucketStats{overall, rb, wb} {
				b.HumanTurns++
				if isBoundary {
					b.BoundaryHumanTurns++
				} else {
					b.MidFlightHumanTurns++
				}
				if isRedirect {
					b.RedirectTurns++
				}
				if isWarmup {
					b.WarmupTokensTotal += tl.tokens
				}
			}
		}
	}

	// Add git merges (main and demo) in window.
	gq := `SELECT repo, branch_kind, sha, ts FROM git_merges WHERE unixepoch(ts) >= unixepoch(?) AND unixepoch(ts) < unixepoch(?)`
	gargs := []any{sinceISO, untilISO}
	if opts.Repo != "" {
		gq += ` AND repo = ?`
		gargs = append(gargs, opts.Repo)
	}
	gRows, err := st.DB.Query(gq, gargs...)
	if err == nil {
		seen := make(map[string]bool) // the same repo can be stored under two names
		for gRows.Next() {
			var repo, kind, sha, ts string
			if gRows.Scan(&repo, &kind, &sha, &ts) == nil {
				if seen[kind+sha] {
					continue
				}
				seen[kind+sha] = true
				week := isoWeekKey(ts)
				rb := getBucket(byRepo, repo)
				wb := getBucket(byWeek, week)
				for _, b := range []*BucketStats{overall, rb, wb} {
					if kind == "main" {
						b.MainMerges++
					} else if kind == "demo" {
						b.DemoMerges++
					}
				}
			}
		}
		_ = gRows.Close()
	}

	// Add telemetry: mem_show hydration & triage_focus_sec.
	tq := `SELECT event_type, ts, repo, value_num FROM telemetry WHERE ts >= ? AND ts < ?`
	targs := []any{sinceISO, untilISO}
	if opts.Repo != "" {
		tq += ` AND repo = ?`
		targs = append(targs, opts.Repo)
	}
	triageSums := map[*BucketStats]float64{}
	tRows, err := st.DB.Query(tq, targs...)
	if err == nil {
		for tRows.Next() {
			var evType, ts, repo string
			var val float64
			if tRows.Scan(&evType, &ts, &repo, &val) == nil {
				week := isoWeekKey(ts)
				rb := getBucket(byRepo, repo)
				wb := getBucket(byWeek, week)
				for _, b := range []*BucketStats{overall, rb, wb} {
					switch evType {
					case "mem_show":
						b.MemShowCalls++
					case "triage_focus_sec":
						b.TriageEvents++
						triageSums[b] += val
					}
				}
			}
		}
		_ = tRows.Close()
	}

	finalize := func(b *BucketStats) {
		if b.Sessions > 0 {
			b.MidFlightInterventionRate = round3(float64(b.MidFlightHumanTurns) / float64(b.Sessions))
			b.WarmupTokensPerSession = round1(float64(b.WarmupTokensTotal) / float64(b.Sessions))
		}
		if b.HumanTurns > 0 {
			b.MergesPerHumanTurn = round3(float64(b.MainMerges) / float64(b.HumanTurns))
			b.AgentTurnsPerHumanTurn = round2(float64(b.AgentTurns) / float64(b.HumanTurns))
		}
		if b.DemoMerges > 0 {
			b.DemoToShipYield = round3(float64(b.MainMerges) / float64(b.DemoMerges))
		}
		if b.AgentTurns > 0 {
			b.HydrationRate = round4(float64(b.MemShowCalls) / float64(b.AgentTurns))
		}
		if b.TriageEvents > 0 {
			b.TriageLatencySecAvg = round2(triageSums[b] / float64(b.TriageEvents))
		}
	}

	finalize(overall)
	var repoList []BucketStats
	for _, b := range byRepo {
		finalize(b)
		repoList = append(repoList, *b)
	}
	sort.Slice(repoList, func(i, j int) bool {
		if repoList[i].HumanTurns != repoList[j].HumanTurns {
			return repoList[i].HumanTurns > repoList[j].HumanTurns
		}
		return repoList[i].Key < repoList[j].Key
	})

	var weekList []BucketStats
	for _, b := range byWeek {
		finalize(b)
		weekList = append(weekList, *b)
	}
	sort.Slice(weekList, func(i, j int) bool { return weekList[i].Key < weekList[j].Key })

	return &Report{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Since:       sinceISO,
		Until:       untilISO,
		RepoFilter:  opts.Repo,
		Overall:     *overall,
		ByRepo:      repoList,
		ByWeek:      weekList,
	}, nil
}

func ExportJSON(rep *Report, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ReadBaseline returns the period a baseline file covers.
func ReadBaseline(path string) (since, until string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	var base Report
	if err := json.Unmarshal(raw, &base); err != nil {
		return "", "", err
	}
	if base.Since == "" || base.GeneratedAt == "" {
		return "", "", fmt.Errorf("baseline %s has no since or generated_at", path)
	}
	if base.Until != "" {
		return base.Since, base.Until, nil
	}
	return base.Since, base.GeneratedAt, nil
}

// Compare recounts the baseline's period from the Ledger, so a change in how turns are counted can't look like a
// change in how you work. The numbers saved in the baseline file are not used.
func Compare(st *store.Store, current *Report, baselinePath string) (*Comparison, error) {
	since, until, err := ReadBaseline(baselinePath)
	if err != nil {
		return nil, err
	}
	base, err := Compute(st, Options{Since: since, Until: until, Repo: current.RepoFilter})
	if err != nil {
		return nil, err
	}
	return &Comparison{
		BaselineSince:                  base.Since,
		CurrentSince:                   current.Since,
		BaselineGeneratedAt:            until,
		CurrentGeneratedAt:             current.GeneratedAt,
		DeltaMergesPerHumanTurn:        round3(current.Overall.MergesPerHumanTurn - base.Overall.MergesPerHumanTurn),
		DeltaAgentTurnsPerHumanTurn:    round2(current.Overall.AgentTurnsPerHumanTurn - base.Overall.AgentTurnsPerHumanTurn),
		DeltaMidFlightInterventionRate: round3(current.Overall.MidFlightInterventionRate - base.Overall.MidFlightInterventionRate),
		DeltaWarmupTokensPerSession:    round1(current.Overall.WarmupTokensPerSession - base.Overall.WarmupTokensPerSession),
		DeltaTriageLatencySecAvg:       round2(current.Overall.TriageLatencySecAvg - base.Overall.TriageLatencySecAvg),
		DeltaHydrationRate:             round4(current.Overall.HydrationRate - base.Overall.HydrationRate),
		Baseline:                       base.Overall,
		Current:                        current.Overall,
	}, nil
}

func isoWeekKey(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return "unknown"
	}
	y, w := t.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
