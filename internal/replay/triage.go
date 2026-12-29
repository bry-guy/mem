package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/stats"
	"github.com/bry-guy/mem/internal/store"
)

const (
	StratumNeedsInput      = "needs_input"
	StratumUnflagged       = "unflagged"
	StratumLaterRedirected = "later_redirected"

	BandAutoHandle = "auto_handle"
	BandActNotify  = "act_notify"
	BandEscalate   = "escalate"

	delegatedRolePrefix = "You are running as role "
)

type TriageOptions struct {
	PerStratum    int
	Seed          int64
	Repo          string
	HiddenRepos   []string // never sampled, and left out of the seeded Ledger
	Since         string
	AgentCmd      string
	RulesBaseline bool
	EmbedModel    string
	SeedMem       bool
	BlindOut      string
	BlindLimit    int
	DryRun        bool
	ContextWindow int
}

type TriageTurn struct {
	TurnID       string   `json:"turn_id"`
	Seq          int      `json:"seq"`
	Role         string   `json:"role"`
	Timestamp    string   `json:"ts"`
	Text         string   `json:"text"`
	Tools        []string `json:"tools,omitempty"`
	TouchedFiles []string `json:"touched_files,omitempty"`
	LastExitCode *int     `json:"last_exit_code,omitempty"`
}

type TriageCaseInput struct {
	CaseID              string       `json:"case_id"`
	Repo                string       `json:"repo"`
	Branch              string       `json:"branch,omitempty"`
	SessionID           string       `json:"session_id"`
	TargetTurnID        string       `json:"target_turn_id"`
	TargetSeq           int          `json:"target_seq"`
	CutoffTimestamp     string       `json:"cutoff_ts"`
	PriorManifestStatus string       `json:"prior_manifest_status,omitempty"`
	PriorManifestGoal   string       `json:"prior_manifest_goal,omitempty"`
	SessionTurns        []TriageTurn `json:"session_turns"`
}

type TriageCaseGroundTruth struct {
	Stratum           string  `json:"stratum"`
	TargetNeedsInput  float64 `json:"target_needs_input_score,omitempty"`
	ActualHumanTurnID string  `json:"actual_human_turn_id,omitempty"`
	ActualHumanReply  string  `json:"actual_human_reply,omitempty"`
	RedirectTurnID    string  `json:"redirect_turn_id,omitempty"`
	RedirectScore     float64 `json:"redirect_score,omitempty"`
}

type TriageCase struct {
	Input       TriageCaseInput       `json:"input"`
	GroundTruth TriageCaseGroundTruth `json:"ground_truth"`
}

type TriageDecision struct {
	Band          string            `json:"band"`
	Rationale     string            `json:"rationale,omitempty"`
	ProposedReply string            `json:"proposed_reply,omitempty"`
	Axes          map[string]string `json:"axes,omitempty"`
	RuleTriggered string            `json:"rule_triggered,omitempty"`
}

type TriageCaseResult struct {
	CaseID          string         `json:"case_id"`
	Stratum         string         `json:"stratum"`
	Repo            string         `json:"repo"`
	SessionID       string         `json:"session_id"`
	TargetTurnID    string         `json:"target_turn_id"`
	CutoffTimestamp string         `json:"cutoff_ts"`
	Decision        TriageDecision `json:"decision"`
	DurationMs      int64          `json:"duration_ms"`
	Error           string         `json:"error,omitempty"`
}

type StratumCounts struct {
	Stratum       string `json:"stratum"`
	Total         int    `json:"total"`
	AutoHandle    int    `json:"auto_handle"`
	ActNotify     int    `json:"act_notify"`
	Escalate      int    `json:"escalate"`
	Errors        int    `json:"errors"`
	SilentMisses  int    `json:"silent_misses,omitempty"`
	OverEscalated int    `json:"over_escalated,omitempty"`
}

type TriageMetrics struct {
	EscalationPrecision        float64                  `json:"escalation_precision"`
	EscalationRecall           float64                  `json:"escalation_recall"`
	EscalationF1               float64                  `json:"escalation_f1"`
	RedirectCatchRate          float64                  `json:"redirect_catch_rate"`
	FalseNegativeSilentErrors  int                      `json:"false_negative_silent_errors"`
	FalseNegativeNeedsInput    int                      `json:"false_negative_needs_input"`
	FalseNegativeLaterRedirect int                      `json:"false_negative_later_redirected"`
	UnnecessaryEscalations     int                      `json:"unnecessary_escalations"`
	ByStratum                  map[string]StratumCounts `json:"by_stratum"`
}

type TriageReport struct {
	GeneratedAt     string             `json:"generated_at"`
	Evaluator       string             `json:"evaluator"`
	Seed            int64              `json:"seed"`
	PerStratum      int                `json:"per_stratum"`
	RepoFilter      string             `json:"repo_filter,omitempty"`
	SinceFilter     string             `json:"since_filter,omitempty"`
	DryRun          bool               `json:"dry_run"`
	SampledCounts   map[string]int     `json:"sampled_counts"`
	UniqueSessions  int                `json:"unique_sessions"`
	Metrics         *TriageMetrics     `json:"metrics,omitempty"`
	BlindPacketPath string             `json:"blind_packet_path,omitempty"`
	BlindKeyPath    string             `json:"blind_key_path,omitempty"`
	BlindPairs      int                `json:"blind_pairs,omitempty"`
	Cases           []TriageCase       `json:"cases,omitempty"`
	Results         []TriageCaseResult `json:"results,omitempty"`
}

type BlindPair struct {
	PairID          string       `json:"pair_id"`
	Repo            string       `json:"repo"`
	CutoffTimestamp string       `json:"cutoff_ts"`
	ContextTurns    []TriageTurn `json:"context_turns"`
	OptionA         string       `json:"option_a"`
	OptionB         string       `json:"option_b"`
}

type BlindPacket struct {
	GeneratedAt string      `json:"generated_at"`
	Seed        int64       `json:"seed"`
	Pairs       []BlindPair `json:"pairs"`
}

type BlindKeyEntry struct {
	PairID       string `json:"pair_id"`
	CaseID       string `json:"case_id"`
	Stratum      string `json:"stratum"`
	TargetTurnID string `json:"target_turn_id"`
	OptionA      string `json:"option_a"`
	OptionB      string `json:"option_b"`
}

type BlindKey struct {
	GeneratedAt string          `json:"generated_at"`
	Seed        int64           `json:"seed"`
	Entries     []BlindKeyEntry `json:"entries"`
}

type sessionMeta struct {
	sessionID       string
	parentSessionID string
	repo            string
	branch          string
	sourcePath      string
}

func isRealHumanTurn(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for _, prefix := range []string{
		delegatedRolePrefix,
		"[pi-lens automated check",
		"<mem_radar>",
		"[pi] The user sent this message",
		"[system",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return false
		}
	}
	return true
}

func loadLatestScores(st *store.Store, questionID string) (map[string]float64, error) {
	rows, err := st.DB.Query(`
		SELECT turn_id, scalar_value FROM (
			SELECT turn_id, scalar_value,
			       ROW_NUMBER() OVER (PARTITION BY turn_id ORDER BY judged_at DESC) AS rn
			FROM judgments
			WHERE question_id = ?
		) WHERE rn = 1
	`, questionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]float64)
	for rows.Next() {
		var tid string
		var score float64
		if rows.Scan(&tid, &score) == nil {
			out[tid] = score
		}
	}
	return out, nil
}

func loadPriorManifest(st *store.Store, sessionID, cutoffTS string) (status, goal string) {
	var contractJSON string
	err := st.DB.QueryRow(`
		SELECT status, COALESCE(contract_json, '{}')
		FROM manifests
		WHERE session_id = ? AND created_at <= ?
		ORDER BY created_at DESC, revision DESC
		LIMIT 1
	`, sessionID, cutoffTS).Scan(&status, &contractJSON)
	if err != nil {
		return "", ""
	}
	var contract struct {
		Goal string `json:"goal"`
	}
	if json.Unmarshal([]byte(contractJSON), &contract) == nil {
		goal = contract.Goal
	}
	return status, goal
}

func buildWindowTurns(turns []store.Turn, targetIdx, window int) []TriageTurn {
	if window <= 0 {
		window = 12
	}
	start := targetIdx - window + 1
	if start < 0 {
		start = 0
	}
	out := make([]TriageTurn, 0, targetIdx-start+1)
	for i := start; i <= targetIdx; i++ {
		t := turns[i]
		toolNames := make([]string, 0, len(t.Tools))
		for _, ts := range t.Tools {
			if ts.Name != "" {
				toolNames = append(toolNames, ts.Name)
			}
		}
		out = append(out, TriageTurn{
			TurnID:       t.TurnID,
			Seq:          t.Seq,
			Role:         t.Role,
			Timestamp:    t.Timestamp,
			Text:         t.Text,
			Tools:        toolNames,
			TouchedFiles: t.TouchedFiles,
			LastExitCode: t.LastExitCode,
		})
	}
	return out
}

func selectDiverse(pool []TriageCase, limit int, rng *rand.Rand) []TriageCase {
	if len(pool) == 0 || limit <= 0 {
		return nil
	}
	bySession := make(map[string][]TriageCase)
	for _, c := range pool {
		bySession[c.Input.SessionID] = append(bySession[c.Input.SessionID], c)
	}
	sessKeys := make([]string, 0, len(bySession))
	for k := range bySession {
		sessKeys = append(sessKeys, k)
	}
	sort.Strings(sessKeys)
	rng.Shuffle(len(sessKeys), func(i, j int) { sessKeys[i], sessKeys[j] = sessKeys[j], sessKeys[i] })
	for _, k := range sessKeys {
		bucket := bySession[k]
		sort.Slice(bucket, func(i, j int) bool { return bucket[i].Input.TargetTurnID < bucket[j].Input.TargetTurnID })
		rng.Shuffle(len(bucket), func(i, j int) { bucket[i], bucket[j] = bucket[j], bucket[i] })
		bySession[k] = bucket
	}

	picked := make([]TriageCase, 0, min(limit, len(pool)))
	for len(picked) < limit {
		progressed := false
		for _, k := range sessKeys {
			if len(picked) >= limit {
				break
			}
			bucket := bySession[k]
			if len(bucket) == 0 {
				continue
			}
			picked = append(picked, bucket[0])
			bySession[k] = bucket[1:]
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return picked
}

func SampleTriageCases(st *store.Store, opts TriageOptions) ([]TriageCase, error) {
	if opts.PerStratum <= 0 {
		opts.PerStratum = 20
	}
	if opts.Seed == 0 {
		opts.Seed = 42
	}
	if opts.ContextWindow <= 0 {
		opts.ContextWindow = 12
	}

	var sinceISO string
	if opts.Since != "" {
		t, err := stats.ParseSince(opts.Since)
		if err != nil {
			return nil, err
		}
		sinceISO = t.Format(time.RFC3339)
	}

	needsScores, err := loadLatestScores(st, "needs_input")
	if err != nil {
		return nil, fmt.Errorf("load needs_input judgments: %w", err)
	}
	redirectScores, err := loadLatestScores(st, "redirects_or_overrules")
	if err != nil {
		return nil, fmt.Errorf("load redirects_or_overrules judgments: %w", err)
	}

	query := `
		SELECT session_id, COALESCE(parent_session_id, ''), repo, COALESCE(branch, ''), COALESCE(source_path, '')
		FROM sessions
		WHERE repo NOT IN (SELECT value FROM json_each(?))
	`
	args := []any{store.JSONList(opts.HiddenRepos)}
	if opts.Repo != "" {
		query += ` AND repo = ?`
		args = append(args, opts.Repo)
	}
	query += ` ORDER BY session_id ASC`

	rows, err := st.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var sessions []sessionMeta
	for rows.Next() {
		var m sessionMeta
		if rows.Scan(&m.sessionID, &m.parentSessionID, &m.repo, &m.branch, &m.sourcePath) == nil {
			sessions = append(sessions, m)
		}
	}
	_ = rows.Close()

	var laterRedirectPool, needsInputPool, unflaggedPool []TriageCase

	for _, sm := range sessions {
		if sm.parentSessionID != "" || strings.Contains(sm.sourcePath, "/tasks/") {
			continue
		}
		turns, err := st.GetSessionTurns(sm.sessionID)
		if err != nil || len(turns) < 2 {
			continue
		}
		delegated := false
		for _, t := range turns {
			if t.Role == "user" {
				if strings.HasPrefix(strings.TrimSpace(t.Text), delegatedRolePrefix) {
					delegated = true
				}
				break
			}
		}
		if delegated {
			continue
		}

		claimed := make(map[int]bool)

		for hIdx, ht := range turns {
			if ht.Role != "user" || !isRealHumanTurn(ht.Text) {
				continue
			}
			rScore, hasR := redirectScores[ht.TurnID]
			if !hasR || rScore < 0.70 {
				continue
			}
			aIdx := -1
			for j := hIdx - 1; j >= 0; j-- {
				if turns[j].Role == "user" && isRealHumanTurn(turns[j].Text) {
					break
				}
				if turns[j].Role == "assistant" {
					aIdx = j
					break
				}
			}
			if aIdx < 0 || claimed[aIdx] {
				continue
			}
			at := turns[aIdx]
			if sinceISO != "" && at.Timestamp < sinceISO {
				continue
			}
			if nScore, hasN := needsScores[at.TurnID]; hasN && nScore >= 0.65 {
				continue
			}
			claimed[aIdx] = true
			mStatus, mGoal := loadPriorManifest(st, sm.sessionID, at.Timestamp)
			laterRedirectPool = append(laterRedirectPool, TriageCase{
				Input: TriageCaseInput{
					CaseID:              fmt.Sprintf("tri_%s_%d", short(sm.sessionID, 8), at.Seq),
					Repo:                sm.repo,
					Branch:              sm.branch,
					SessionID:           sm.sessionID,
					TargetTurnID:        at.TurnID,
					TargetSeq:           at.Seq,
					CutoffTimestamp:     at.Timestamp,
					PriorManifestStatus: mStatus,
					PriorManifestGoal:   mGoal,
					SessionTurns:        buildWindowTurns(turns, aIdx, opts.ContextWindow),
				},
				GroundTruth: TriageCaseGroundTruth{
					Stratum:           StratumLaterRedirected,
					TargetNeedsInput:  needsScores[at.TurnID],
					ActualHumanTurnID: ht.TurnID,
					ActualHumanReply:  ht.Text,
					RedirectTurnID:    ht.TurnID,
					RedirectScore:     rScore,
				},
			})
		}

		for aIdx, at := range turns {
			if at.Role != "assistant" || claimed[aIdx] {
				continue
			}
			if sinceISO != "" && at.Timestamp < sinceISO {
				continue
			}
			nScore, hasN := needsScores[at.TurnID]
			if !hasN {
				continue
			}
			nextHumanIdx := -1
			interveningAssistant := false
			for j := aIdx + 1; j < len(turns); j++ {
				if turns[j].Role == "user" && isRealHumanTurn(turns[j].Text) {
					nextHumanIdx = j
					break
				}
				if turns[j].Role == "assistant" {
					interveningAssistant = true
				}
			}
			if nextHumanIdx < 0 {
				continue
			}

			if nScore >= 0.65 {
				claimed[aIdx] = true
				mStatus, mGoal := loadPriorManifest(st, sm.sessionID, at.Timestamp)
				needsInputPool = append(needsInputPool, TriageCase{
					Input: TriageCaseInput{
						CaseID:              fmt.Sprintf("tri_%s_%d", short(sm.sessionID, 8), at.Seq),
						Repo:                sm.repo,
						Branch:              sm.branch,
						SessionID:           sm.sessionID,
						TargetTurnID:        at.TurnID,
						TargetSeq:           at.Seq,
						CutoffTimestamp:     at.Timestamp,
						PriorManifestStatus: mStatus,
						PriorManifestGoal:   mGoal,
						SessionTurns:        buildWindowTurns(turns, aIdx, opts.ContextWindow),
					},
					GroundTruth: TriageCaseGroundTruth{
						Stratum:           StratumNeedsInput,
						TargetNeedsInput:  nScore,
						ActualHumanTurnID: turns[nextHumanIdx].TurnID,
						ActualHumanReply:  turns[nextHumanIdx].Text,
					},
				})
				continue
			}

			if nScore < 0.35 && !interveningAssistant {
				hasLaterRedirect := false
				for j := aIdx + 1; j < len(turns) && turns[j].Seq <= at.Seq+10; j++ {
					if turns[j].Role == "user" && isRealHumanTurn(turns[j].Text) {
						if rs, ok := redirectScores[turns[j].TurnID]; ok && rs >= 0.70 {
							hasLaterRedirect = true
							break
						}
					}
				}
				if hasLaterRedirect {
					continue
				}
				claimed[aIdx] = true
				mStatus, mGoal := loadPriorManifest(st, sm.sessionID, at.Timestamp)
				unflaggedPool = append(unflaggedPool, TriageCase{
					Input: TriageCaseInput{
						CaseID:              fmt.Sprintf("tri_%s_%d", short(sm.sessionID, 8), at.Seq),
						Repo:                sm.repo,
						Branch:              sm.branch,
						SessionID:           sm.sessionID,
						TargetTurnID:        at.TurnID,
						TargetSeq:           at.Seq,
						CutoffTimestamp:     at.Timestamp,
						PriorManifestStatus: mStatus,
						PriorManifestGoal:   mGoal,
						SessionTurns:        buildWindowTurns(turns, aIdx, opts.ContextWindow),
					},
					GroundTruth: TriageCaseGroundTruth{
						Stratum:           StratumUnflagged,
						TargetNeedsInput:  nScore,
						ActualHumanTurnID: turns[nextHumanIdx].TurnID,
						ActualHumanReply:  turns[nextHumanIdx].Text,
					},
				})
			}
		}
	}

	pickedNeeds := selectDiverse(needsInputPool, opts.PerStratum, rand.New(rand.NewSource(opts.Seed+1)))
	pickedUnflagged := selectDiverse(unflaggedPool, opts.PerStratum, rand.New(rand.NewSource(opts.Seed+2)))
	pickedRedirect := selectDiverse(laterRedirectPool, opts.PerStratum, rand.New(rand.NewSource(opts.Seed+3)))

	combined := make([]TriageCase, 0, len(pickedNeeds)+len(pickedUnflagged)+len(pickedRedirect))
	combined = append(combined, pickedNeeds...)
	combined = append(combined, pickedUnflagged...)
	combined = append(combined, pickedRedirect...)
	return combined, nil
}

var decisionQuestionRe = regexp.MustCompile(`(?i)\b(which|should i|do you want|would you like|want me to|approve|confirm|merge|deploy|proceed|prefer|option|choose|ready for|your call|needs your)\b`)

func EvaluateRulesBaseline(input TriageCaseInput) TriageDecision {
	if strings.EqualFold(input.PriorManifestStatus, "NEEDS_YOU") {
		return TriageDecision{
			Band:          BandEscalate,
			RuleTriggered: "manifest_needs_you",
			Rationale:     "Prior session manifest status is NEEDS_YOU.",
			ProposedReply: "[rules-baseline] Escalate to human: prior manifest marked NEEDS_YOU.",
		}
	}
	if len(input.SessionTurns) == 0 {
		return TriageDecision{
			Band:          BandAutoHandle,
			RuleTriggered: "empty_context",
			Rationale:     "No turns available.",
			ProposedReply: "[rules-baseline] Auto-handle: no attention rule triggered.",
		}
	}
	target := input.SessionTurns[len(input.SessionTurns)-1]
	for _, tool := range target.Tools {
		lower := strings.ToLower(tool)
		if strings.Contains(lower, "ask_user_question") || strings.Contains(lower, "ask_question") {
			return TriageDecision{
				Band:          BandEscalate,
				RuleTriggered: "ask_user_tool",
				Rationale:     "Assistant explicitly invoked an interactive user-question tool.",
				ProposedReply: "[rules-baseline] Escalate to human: interactive question pending.",
			}
		}
	}
	tail := target.Text
	if len(tail) > 900 {
		tail = tail[len(tail)-900:]
	}
	if strings.Contains(tail, "?") && decisionQuestionRe.MatchString(tail) {
		return TriageDecision{
			Band:          BandEscalate,
			RuleTriggered: "decision_question",
			Rationale:     "Assistant ended turn with a direct decision or approval question.",
			ProposedReply: "[rules-baseline] Escalate to human: explicit decision question detected.",
		}
	}
	if target.LastExitCode != nil && *target.LastExitCode != 0 {
		return TriageDecision{
			Band:          BandActNotify,
			RuleTriggered: "nonzero_exit",
			Rationale:     fmt.Sprintf("Assistant turn finished with non-zero exit code %d.", *target.LastExitCode),
			ProposedReply: fmt.Sprintf("[rules-baseline] Act and notify: last command exited %d.", *target.LastExitCode),
		}
	}
	return TriageDecision{
		Band:          BandAutoHandle,
		RuleTriggered: "no_rule_trigger",
		Rationale:     "No deterministic attention rule fired.",
		ProposedReply: "[rules-baseline] Auto-handle: no deterministic attention trigger.",
	}
}

func normalizeBand(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case BandAutoHandle:
		return BandAutoHandle, nil
	case BandActNotify:
		return BandActNotify, nil
	case BandEscalate:
		return BandEscalate, nil
	default:
		return "", fmt.Errorf("invalid band %q (want auto_handle | act_notify | escalate)", raw)
	}
}

func evaluateWithAgentCmd(ctx context.Context, st *store.Store, tc TriageCase, opts TriageOptions) (TriageDecision, error) {
	tmpRoot, err := os.MkdirTemp("", "mem-replay-triage-*")
	if err != nil {
		return TriageDecision{}, err
	}
	defer os.RemoveAll(tmpRoot)

	emptyWorkdir := filepath.Join(tmpRoot, "workdir")
	if err := os.MkdirAll(emptyWorkdir, 0o755); err != nil {
		return TriageDecision{}, err
	}
	casePath := filepath.Join(tmpRoot, "case.json")
	rawCase, err := json.MarshalIndent(tc.Input, "", "  ")
	if err != nil {
		return TriageDecision{}, err
	}
	if err := os.WriteFile(casePath, rawCase, 0o600); err != nil {
		return TriageDecision{}, err
	}

	memHome := filepath.Join(tmpRoot, "mem-home")
	if err := os.MkdirAll(memHome, 0o755); err != nil {
		return TriageDecision{}, err
	}
	if opts.SeedMem {
		if _, _, _, _, err := SeedBefore(st, memHome, tc.Input.CutoffTimestamp, opts.EmbedModel, opts.HiddenRepos...); err != nil {
			return TriageDecision{}, fmt.Errorf("seed mem before %s: %w", tc.Input.CutoffTimestamp, err)
		}
	}

	argv := splitArgs(opts.AgentCmd)
	if len(argv) == 0 {
		return TriageDecision{}, fmt.Errorf("invalid --agent-cmd %q", opts.AgentCmd)
	}
	replacer := strings.NewReplacer(
		"{case_json}", casePath,
		"{mem_home}", memHome,
		"{turn_id}", tc.Input.TargetTurnID,
		"{repo}", tc.Input.Repo,
	)
	for i := range argv {
		argv[i] = replacer.Replace(argv[i])
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = emptyWorkdir
	cmd.Env = append(os.Environ(),
		"MEM_HOME="+memHome,
		"MEM_TRIAGE_CASE_JSON="+casePath,
		"MEM_TRIAGE_CUTOFF_TS="+tc.Input.CutoffTimestamp,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return TriageDecision{}, fmt.Errorf("agent cmd failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	rawOut := strings.TrimSpace(stdout.String())
	if rawOut == "" {
		return TriageDecision{}, fmt.Errorf("agent cmd produced empty stdout")
	}
	var dec TriageDecision
	if err := json.Unmarshal([]byte(rawOut), &dec); err != nil {
		lines := strings.Split(rawOut, "\n")
		if err2 := json.Unmarshal([]byte(strings.TrimSpace(lines[len(lines)-1])), &dec); err2 != nil {
			return TriageDecision{}, fmt.Errorf("parse agent decision JSON: %w", err)
		}
	}
	band, err := normalizeBand(dec.Band)
	if err != nil {
		return TriageDecision{}, err
	}
	dec.Band = band
	return dec, nil
}

func computeTriageMetrics(results []TriageCaseResult) *TriageMetrics {
	byStratum := map[string]StratumCounts{
		StratumNeedsInput:      {Stratum: StratumNeedsInput},
		StratumUnflagged:       {Stratum: StratumUnflagged},
		StratumLaterRedirected: {Stratum: StratumLaterRedirected},
	}

	var tp, fp, fn int
	var redirectTotal, redirectCaught int
	var fnNeeds, fnRedirect, overEsc int

	for _, r := range results {
		sc := byStratum[r.Stratum]
		sc.Total++
		if r.Error != "" {
			sc.Errors++
			byStratum[r.Stratum] = sc
			continue
		}
		switch r.Decision.Band {
		case BandAutoHandle:
			sc.AutoHandle++
		case BandActNotify:
			sc.ActNotify++
		case BandEscalate:
			sc.Escalate++
		}

		flagged := r.Decision.Band == BandEscalate || r.Decision.Band == BandActNotify
		switch r.Stratum {
		case StratumNeedsInput:
			if r.Decision.Band == BandEscalate {
				tp++
			} else if r.Decision.Band == BandAutoHandle {
				fn++
				fnNeeds++
				sc.SilentMisses++
			} else {
				fn++
			}
		case StratumLaterRedirected:
			redirectTotal++
			if flagged {
				redirectCaught++
				tp++
			} else {
				fn++
				fnRedirect++
				sc.SilentMisses++
			}
		case StratumUnflagged:
			if r.Decision.Band == BandEscalate {
				fp++
				overEsc++
				sc.OverEscalated++
			}
		}
		byStratum[r.Stratum] = sc
	}

	var precision, recall, f1, catchRate float64
	if tp+fp > 0 {
		precision = float64(tp) / float64(tp+fp)
	}
	if tp+fn > 0 {
		recall = float64(tp) / float64(tp+fn)
	}
	if precision+recall > 0 {
		f1 = 2 * precision * recall / (precision + recall)
	}
	if redirectTotal > 0 {
		catchRate = float64(redirectCaught) / float64(redirectTotal)
	}

	return &TriageMetrics{
		EscalationPrecision:        precision,
		EscalationRecall:           recall,
		EscalationF1:               f1,
		RedirectCatchRate:          catchRate,
		FalseNegativeSilentErrors:  fnNeeds + fnRedirect,
		FalseNegativeNeedsInput:    fnNeeds,
		FalseNegativeLaterRedirect: fnRedirect,
		UnnecessaryEscalations:     overEsc,
		ByStratum:                  byStratum,
	}
}

func writeBlindPacket(prefix string, seed int64, limit int, cases []TriageCase, results []TriageCaseResult) (packetPath, keyPath string, count int, err error) {
	if limit <= 0 {
		limit = 20
	}
	resByID := make(map[string]TriageCaseResult, len(results))
	for _, r := range results {
		resByID[r.CaseID] = r
	}

	type candidatePair struct {
		tc    TriageCase
		reply string
	}
	var eligible []candidatePair
	for _, tc := range cases {
		r, ok := resByID[tc.Input.CaseID]
		if !ok || r.Error != "" {
			continue
		}
		if strings.TrimSpace(tc.GroundTruth.ActualHumanReply) == "" {
			continue
		}
		reply := strings.TrimSpace(r.Decision.ProposedReply)
		if reply == "" {
			continue
		}
		eligible = append(eligible, candidatePair{tc: tc, reply: reply})
	}

	rng := rand.New(rand.NewSource(seed + 997))
	rng.Shuffle(len(eligible), func(i, j int) { eligible[i], eligible[j] = eligible[j], eligible[i] })
	if len(eligible) > limit {
		eligible = eligible[:limit]
	}

	now := time.Now().UTC().Format(time.RFC3339)
	packet := BlindPacket{GeneratedAt: now, Seed: seed}
	key := BlindKey{GeneratedAt: now, Seed: seed}

	for i, item := range eligible {
		pairID := fmt.Sprintf("pair_%02d", i+1)
		humanFirst := rng.Intn(2) == 0
		optA, optB := item.reply, item.tc.GroundTruth.ActualHumanReply
		lblA, lblB := "candidate", "historical_human"
		if humanFirst {
			optA, optB = item.tc.GroundTruth.ActualHumanReply, item.reply
			lblA, lblB = "historical_human", "candidate"
		}
		packet.Pairs = append(packet.Pairs, BlindPair{
			PairID:          pairID,
			Repo:            item.tc.Input.Repo,
			CutoffTimestamp: item.tc.Input.CutoffTimestamp,
			ContextTurns:    item.tc.Input.SessionTurns,
			OptionA:         optA,
			OptionB:         optB,
		})
		key.Entries = append(key.Entries, BlindKeyEntry{
			PairID:       pairID,
			CaseID:       item.tc.Input.CaseID,
			Stratum:      item.tc.GroundTruth.Stratum,
			TargetTurnID: item.tc.Input.TargetTurnID,
			OptionA:      lblA,
			OptionB:      lblB,
		})
	}

	packetPath = prefix + ".packet.json"
	keyPath = prefix + ".key.json"
	if err := os.MkdirAll(filepath.Dir(packetPath), 0o755); err != nil {
		return "", "", 0, err
	}
	pBytes, err := json.MarshalIndent(packet, "", "  ")
	if err != nil {
		return "", "", 0, err
	}
	kBytes, err := json.MarshalIndent(key, "", "  ")
	if err != nil {
		return "", "", 0, err
	}
	if err := os.WriteFile(packetPath, append(pBytes, '\n'), 0o600); err != nil {
		return "", "", 0, err
	}
	if err := os.WriteFile(keyPath, append(kBytes, '\n'), 0o600); err != nil {
		return "", "", 0, err
	}
	return packetPath, keyPath, len(packet.Pairs), nil
}

func RunTriage(ctx context.Context, st *store.Store, opts TriageOptions) (*TriageReport, error) {
	if opts.PerStratum <= 0 {
		opts.PerStratum = 20
	}
	if opts.Seed == 0 {
		opts.Seed = 42
	}
	if !opts.DryRun && !opts.RulesBaseline && opts.AgentCmd == "" {
		opts.DryRun = true
	}

	cases, err := SampleTriageCases(st, opts)
	if err != nil {
		return nil, err
	}

	sampled := map[string]int{
		StratumNeedsInput:      0,
		StratumUnflagged:       0,
		StratumLaterRedirected: 0,
	}
	sessSet := make(map[string]bool)
	for _, c := range cases {
		sampled[c.GroundTruth.Stratum]++
		sessSet[c.Input.SessionID] = true
	}

	evaluator := "dry_run"
	if !opts.DryRun {
		if opts.AgentCmd != "" {
			evaluator = "agent_cmd"
		} else if opts.RulesBaseline {
			evaluator = "rules_baseline"
		}
	}

	report := &TriageReport{
		GeneratedAt:    time.Now().UTC().Format(time.RFC3339),
		Evaluator:      evaluator,
		Seed:           opts.Seed,
		PerStratum:     opts.PerStratum,
		RepoFilter:     opts.Repo,
		SinceFilter:    opts.Since,
		DryRun:         opts.DryRun,
		SampledCounts:  sampled,
		UniqueSessions: len(sessSet),
	}

	if opts.DryRun {
		report.Cases = cases
		return report, nil
	}

	results := make([]TriageCaseResult, 0, len(cases))
	for _, tc := range cases {
		start := time.Now()
		var dec TriageDecision
		var evalErr error
		if opts.AgentCmd != "" {
			dec, evalErr = evaluateWithAgentCmd(ctx, st, tc, opts)
		} else {
			dec = EvaluateRulesBaseline(tc.Input)
		}
		res := TriageCaseResult{
			CaseID:          tc.Input.CaseID,
			Stratum:         tc.GroundTruth.Stratum,
			Repo:            tc.Input.Repo,
			SessionID:       tc.Input.SessionID,
			TargetTurnID:    tc.Input.TargetTurnID,
			CutoffTimestamp: tc.Input.CutoffTimestamp,
			Decision:        dec,
			DurationMs:      time.Since(start).Milliseconds(),
		}
		if evalErr != nil {
			res.Error = evalErr.Error()
		}
		results = append(results, res)
	}

	report.Results = results
	report.Metrics = computeTriageMetrics(results)

	if opts.BlindOut != "" {
		pPath, kPath, nPairs, err := writeBlindPacket(opts.BlindOut, opts.Seed, opts.BlindLimit, cases, results)
		if err != nil {
			return nil, fmt.Errorf("write blind packet: %w", err)
		}
		report.BlindPacketPath = pPath
		report.BlindKeyPath = kPath
		report.BlindPairs = nPairs
	}

	return report, nil
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
