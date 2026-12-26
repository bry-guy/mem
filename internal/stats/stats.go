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
	Repo  string
}

type BucketStats struct {
	Key                       string  `json:"key"`
	Sessions                  int     `json:"sessions"`
	HumanTurns                int     `json:"human_turns"`
	AgentTurns                int     `json:"agent_turns"`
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
	RepoFilter  string        `json:"repo_filter,omitempty"`
	Overall     BucketStats   `json:"overall"`
	ByRepo      []BucketStats `json:"by_repo"`
	ByWeek      []BucketStats `json:"by_week"`
}

type Comparison struct {
	BaselineGeneratedAt            string  `json:"baseline_generated_at"`
	CurrentGeneratedAt             string  `json:"current_generated_at"`
	DeltaMergesPerHumanTurn        float64 `json:"delta_merges_per_human_turn"`
	DeltaAgentTurnsPerHumanTurn    float64 `json:"delta_agent_turns_per_human_turn"`
	DeltaMidFlightInterventionRate float64 `json:"delta_mid_flight_intervention_rate"`
	DeltaWarmupTokensPerSession    float64 `json:"delta_warmup_tokens_per_session"`
	DeltaTriageLatencySecAvg       float64 `json:"delta_triage_latency_sec_avg"`
	DeltaHydrationRate             float64 `json:"delta_coordinator_hydration_rate"`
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

	// Load judged redirect turn IDs (redirects_or_overrules >= 0.70).
	redirectTurns := make(map[string]bool)
	jRows, err := st.DB.Query(`
		SELECT DISTINCT turn_id FROM judgments
		WHERE question_id = 'redirects_or_overrules' AND scalar_value >= 0.70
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

	// Query turns within window.
	q := `SELECT turn_id, session_id, seq, role, ts, token_est, repo FROM turns WHERE origin = '' AND ts >= ?`
	args := []any{sinceISO}
	if opts.Repo != "" {
		q += ` AND repo = ?`
		args = append(args, opts.Repo)
	}
	q += ` ORDER BY session_id, seq ASC`

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type turnLite struct {
		turnID    string
		sessionID string
		seq       int
		role      string
		ts        string
		tokens    int
		repo      string
	}
	sessTurns := make(map[string][]turnLite)
	for rows.Next() {
		var tl turnLite
		if err := rows.Scan(&tl.turnID, &tl.sessionID, &tl.seq, &tl.role, &tl.ts, &tl.tokens, &tl.repo); err != nil {
			return nil, err
		}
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

	for _, list := range sessTurns {
		if len(list) == 0 {
			continue
		}
		repo := list[0].repo
		week := isoWeekKey(list[0].ts)
		rb := getBucket(byRepo, repo)
		wb := getBucket(byWeek, week)

		for _, b := range []*BucketStats{overall, rb, wb} {
			b.Sessions++
		}

		// Identify user turns in this session so we can cleanly split boundary vs mid-flight.
		var userIdxs []int
		for i, tl := range list {
			if tl.role == "user" {
				userIdxs = append(userIdxs, i)
			} else if tl.role == "assistant" {
				for _, b := range []*BucketStats{overall, rb, wb} {
					b.AgentTurns++
				}
			}
		}

		for pos, idx := range userIdxs {
			tl := list[idx]
			isBoundary := pos == 0 || (len(userIdxs) > 1 && pos == len(userIdxs)-1 && idx == len(list)-1)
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
	gq := `SELECT repo, branch_kind, ts FROM git_merges WHERE ts >= ?`
	gargs := []any{sinceISO}
	if opts.Repo != "" {
		gq += ` AND repo = ?`
		gargs = append(gargs, opts.Repo)
	}
	gRows, err := st.DB.Query(gq, gargs...)
	if err == nil {
		for gRows.Next() {
			var repo, kind, ts string
			if gRows.Scan(&repo, &kind, &ts) == nil {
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
	tq := `SELECT event_type, ts, repo, value_num FROM telemetry WHERE ts >= ?`
	targs := []any{sinceISO}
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

func Compare(current *Report, baselinePath string) (*Comparison, error) {
	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		return nil, err
	}
	var base Report
	if err := json.Unmarshal(raw, &base); err != nil {
		return nil, err
	}
	return &Comparison{
		BaselineGeneratedAt:            base.GeneratedAt,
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
