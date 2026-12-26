package judge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

// SignalDef defines one Noul discourse/execution signal or triage gate (Checkpoint v4).
type SignalDef struct {
	ID          string `json:"id"`
	Category    string `json:"category"` // "signal" | "triage"
	Description string `json:"description"`
}

// Signals lists the domain-neutral discourse/execution signals and coordinator triage gates (v3).
var Signals = []SignalDef{
	{ID: "sets_direction", Category: "signal", Description: "Sets, changes, or reframes the goal, priorities, standing policy, or hard constraints for the work (including casual user steering)."},
	{ID: "redirects_or_overrules", Category: "signal", Description: "Pushes back, trims scope, revokes approval, rejects a proposal, or overrides an earlier choice."},
	{ID: "commits_decision", Category: "signal", Description: "Locks in a decision, explicit approval ('sounds fine', 'do it', 'approved'), standing preference, or strategy/implementation choice moving forward."},
	{ID: "supersedes_prior", Category: "signal", Description: "Invalidates or replaces an earlier decision, plan, or approach."},
	{ID: "establishes_finding", Category: "signal", Description: "Establishes a concrete root cause, diagnosis, or factual discovery from inspecting evidence, code, logs, or sources."},
	{ID: "needs_input", Category: "signal", Description: "Work is explicitly paused or blocked waiting on an answer, approval, decision, or action from a human, another agent, or external actor before continuing (NOT routine answers, summaries, or polite 'let me know' sign-offs)."},
	{ID: "delivers_milestone", Category: "signal", Description: "Produces a concrete artifact, checkpoint, diff, verified result, or completed handoff."},
	{ID: "verifies_with_evidence", Category: "signal", Description: "Backs a claim with measurements, benchmarks, test runs, screenshots, or primary sources."},
	{ID: "states_assumption", Category: "signal", Description: "States an unverified precondition baked into a plan, decision, or shipped change that has not been confirmed (NOT casual troubleshooting guesses or open questions)."},
	{ID: "flags_risk", Category: "signal", Description: "Identifies a substantive technical, operational, security, or business hazard — such as a potential race condition, data loss, security/sandbox escape, unresolved ambiguity that could break the plan, or potential cost overrun (NOT low-stakes code quality nitpicks, deferred cleanup, or routine summary footers)."},
	{ID: "signals_friction", Category: "signal", Description: "Detects a blocker, retry loop, context loss, or coordination breakdown."},
	{ID: "is_irreversible", Category: "triage", Description: "High blast-radius or hard-to-reverse action such as a production deploy, destructive delete, data/schema migration, publishing/merging shared external state, or changing live infra/secrets (NOT local edits, reversible config tweaks, or routine commits/pushes to a personal branch)."},
}

const (
	SchemaSemver  = "3.1.0"
	promptVersion = "checkpoint-v6-signals-v3.1"
)

// SchemaHash uniquely identifies the current signal schema + prompt version as "<semver>:<hash8>".
func SchemaHash() string {
	b, _ := json.Marshal(Signals)
	sum := sha256.Sum256(append([]byte(promptVersion+":"), b...))
	return SchemaSemver + ":" + hex.EncodeToString(sum[:4])
}

type TurnInput struct {
	Turn        store.Turn
	PrevSnippet string // brief prior turn context for supersession/redirect detection
}

type Result struct {
	Model      string
	SchemaHash string
	Scores     map[string]float64            // signal_id -> probability [0, 1]
	Probs      map[string]map[string]float64 // signal_id -> {"yes": p, "no": 1-p}
}

// Judge is the pluggable external decision-model interface.
type Judge interface {
	ModelID() string
	JudgeTurn(ctx context.Context, in TurnInput) (*Result, error)
}

func NewFromConfig(cfg config.JudgeConfig) Judge {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "gemini":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" || strings.Contains(base, "127.0.0.1:8080") {
			base = config.GeminiOpenAIBaseURL
		}
		model := cfg.Model
		if model == "" || model == "local-judge" {
			model = "gemini-3.5-flash-lite"
		}
		return &OpenAIJudge{
			BaseURL: base,
			Model:   model,
			APIKey:  cfg.APIKey,
			Client:  &http.Client{Timeout: 90 * time.Second},
		}
	case "gemini-decisions", "gemini-decision":
		endpoint := strings.TrimRight(cfg.BaseURL, "/")
		if endpoint == "" || strings.Contains(endpoint, "127.0.0.1:8080") || strings.Contains(endpoint, "openrouter.ai") {
			endpoint = config.GeminiDecisionsBaseURL
		}
		model := cfg.Model
		if model == "" || model == "local-judge" || strings.HasPrefix(model, "baseten/") {
			model = "gemini-decision-2"
		}
		return &DecisionsJudge{
			EndpointURL: endpoint,
			Model:       model,
			APIKey:      cfg.APIKey,
			GeminiMode:  true,
			Client:      &http.Client{Timeout: 60 * time.Second},
		}
	case "openrouter-decisions", "decisions", "systemone", "mammoth", "jev":
		endpoint := strings.TrimRight(cfg.BaseURL, "/")
		if endpoint == "" || strings.Contains(endpoint, "127.0.0.1:8080") {
			endpoint = config.OpenRouterDecisionsBaseURL
		}
		model := cfg.Model
		if model == "" || model == "local-judge" {
			if strings.ToLower(strings.TrimSpace(cfg.Provider)) == "jev" {
				model = "typesafe/jev-1.14"
			} else {
				model = "baseten/mammoth-1"
			}
		}
		return &DecisionsJudge{
			EndpointURL: endpoint,
			Model:       model,
			APIKey:      cfg.APIKey,
			Provider:    cfg.OpenRouterProvider,
			Client:      &http.Client{Timeout: 60 * time.Second},
		}
	case "heuristic", "mock", "offline":
		return &HeuristicJudge{Model: "heuristic-v1"}
	default:
		return &OpenAIJudge{
			BaseURL:  strings.TrimRight(cfg.BaseURL, "/"),
			Model:    cfg.Model,
			APIKey:   cfg.APIKey,
			Provider: cfg.OpenRouterProvider,
			Client:   &http.Client{Timeout: 90 * time.Second},
		}
	}
}

// ToStoreJudgments converts a Judge Result into flat store.Judgment rows.
func ToStoreJudgments(in TurnInput, res *Result) []store.Judgment {
	now := time.Now().UTC().Format(time.RFC3339)
	out := make([]store.Judgment, 0, len(Signals))
	for _, sig := range Signals {
		p := clamp01(res.Scores[sig.ID])
		probs := res.Probs[sig.ID]
		if len(probs) == 0 {
			probs = map[string]float64{"yes": p, "no": round4(1 - p)}
		}
		conf := math.Max(p, 1-p)
		out = append(out, store.Judgment{
			SessionID:   in.Turn.SessionID,
			TurnID:      in.Turn.TurnID,
			QuestionID:  sig.ID,
			ScalarValue: round4(p),
			Confidence:  round4(conf),
			Probs:       probs,
			Model:       res.Model,
			SchemaHash:  res.SchemaHash,
			JudgedAt:    now,
		})
	}
	return out
}

// OpenAIJudge calls POST <BaseURL>/chat/completions (compatible with llama-server, Ollama, vLLM, MLX-LM, OpenAI).
type OpenAIJudge struct {
	BaseURL  string
	Model    string
	APIKey   string
	Provider json.RawMessage // OpenRouter provider routing, sent as "provider" when set
	Client   *http.Client
}

func (j *OpenAIJudge) ModelID() string {
	if j.Model == "" {
		return "local-judge"
	}
	return j.Model
}

func (j *OpenAIJudge) JudgeTurn(ctx context.Context, in TurnInput) (*Result, error) {
	sysPrompt := buildSystemPrompt()
	userPrompt := buildUserPrompt(in)

	payload := map[string]any{
		"model":       j.ModelID(),
		"temperature": 0.0,
		"response_format": map[string]any{
			"type": "json_object",
		},
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	if len(j.Provider) > 0 {
		payload["provider"] = j.Provider
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	url := j.BaseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if j.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+j.APIKey)
	}
	client := j.Client
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("judge request %s: %w", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("judge HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode judge response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("judge returned empty choices")
	}
	scores, err := parseScoresJSON(parsed.Choices[0].Message.Content)
	if err != nil {
		return nil, err
	}
	return makeResult(j.ModelID(), scores), nil
}

// DecisionsJudge calls the OpenRouter Decisions / TypeSafe System One API
// (POST https://openrouter.ai/api/alpha/decisions or /v1/systemone) or Google's
// Gemini Decisions API (POST https://generativelanguage.googleapis.com/v1beta/decisions
// when GeminiMode is true).
type DecisionsJudge struct {
	EndpointURL string
	Model       string
	APIKey      string
	Provider    json.RawMessage // OpenRouter provider routing, sent as "provider" when set
	GeminiMode  bool            // true = Gemini Decisions API (input string + x-goog-api-key header)
	Client      *http.Client
}

func (j *DecisionsJudge) ModelID() string {
	if j.Model == "" {
		if j.GeminiMode {
			return "gemini-decision-2"
		}
		return "baseten/mammoth-1"
	}
	return j.Model
}

func (j *DecisionsJudge) JudgeTurn(ctx context.Context, in TurnInput) (*Result, error) {
	questions := make(map[string]map[string]any, len(Signals))
	for _, s := range Signals {
		questions[s.ID] = map[string]any{
			"type":         "noul",
			"instructions": s.Description,
		}
	}
	state := map[string]any{
		"role":      in.Turn.Role,
		"seq":       in.Turn.Seq,
		"repo":      in.Turn.Repo,
		"turn_text": prose.HeadTail(judgeBody(in.Turn), 2400),
	}
	if in.PrevSnippet != "" {
		state["previous_turn"] = in.PrevSnippet
	}
	if len(in.Turn.TouchedFiles) > 0 {
		state["touched_files"] = in.Turn.TouchedFiles
	}
	if in.Turn.LastExitCode != nil {
		state["last_exit_code"] = *in.Turn.LastExitCode
	}

	var payload map[string]any
	if j.GeminiMode {
		var sb strings.Builder
		fmt.Fprintf(&sb, "Role: %s\nSeq: %d\nRepo: %s\n", in.Turn.Role, in.Turn.Seq, in.Turn.Repo)
		if in.PrevSnippet != "" {
			fmt.Fprintf(&sb, "Previous turn: %s\n", in.PrevSnippet)
		}
		if len(in.Turn.TouchedFiles) > 0 {
			fmt.Fprintf(&sb, "Touched files: %s\n", strings.Join(in.Turn.TouchedFiles, ", "))
		}
		if in.Turn.LastExitCode != nil {
			fmt.Fprintf(&sb, "Last exit code: %d\n", *in.Turn.LastExitCode)
		}
		fmt.Fprintf(&sb, "\nTurn text:\n%s", prose.HeadTail(judgeBody(in.Turn), 2400))
		payload = map[string]any{
			"model":     j.ModelID(),
			"input":     sb.String(),
			"questions": questions,
		}
	} else {
		payload = map[string]any{
			"model":     j.ModelID(),
			"state":     state,
			"questions": questions,
		}
		if len(j.Provider) > 0 {
			payload["provider"] = j.Provider
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	url := j.EndpointURL
	if url == "" {
		if j.GeminiMode {
			url = config.GeminiDecisionsBaseURL
		} else {
			url = config.OpenRouterDecisionsBaseURL
		}
	}
	client := j.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	raw, err := j.postWithRetry(ctx, client, url, body)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Answers map[string]struct {
			Type string  `json:"type"`
			Noul float64 `json:"noul"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode decisions response: %w", err)
	}
	scores := make(map[string]float64, len(Signals))
	for _, s := range Signals {
		ans, ok := parsed.Answers[s.ID]
		if !ok || ans.Type != "noul" {
			return nil, fmt.Errorf("decisions response missing noul answer for %s", s.ID)
		}
		scores[s.ID] = clamp01(ans.Noul)
	}
	return makeResult(j.ModelID(), scores), nil
}

func (j *DecisionsJudge) postWithRetry(ctx context.Context, client *http.Client, url string, body []byte) ([]byte, error) {
	backoffs := []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if j.APIKey != "" {
			if j.GeminiMode {
				req.Header.Set("x-goog-api-key", j.APIKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+j.APIKey)
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("decisions request %s: %w", url, err)
		}
		raw, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode < 300 {
			return raw, nil
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && attempt < len(backoffs) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoffs[attempt]):
				continue
			}
		}
		return nil, fmt.Errorf("decisions HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
}

// HeuristicJudge is a fast deterministic offline judge for unit tests and zero-server dry runs.
// shortcut: keyword rules only, swap to OpenAIJudge (llama-server) or JevJudge for calibrated probabilities.
type HeuristicJudge struct {
	Model string
}

func (j *HeuristicJudge) ModelID() string {
	if j.Model == "" {
		return "heuristic-v1"
	}
	return j.Model
}

func (j *HeuristicJudge) JudgeTurn(_ context.Context, in TurnInput) (*Result, error) {
	low := strings.ToLower(in.Turn.ProseText)
	if low == "" {
		low = strings.ToLower(in.Turn.Text)
	}
	scores := map[string]float64{}
	for _, s := range Signals {
		scores[s.ID] = 0.05
	}

	if in.Turn.Role == "user" && in.Turn.Seq <= 2 {
		scores["sets_direction"] = 0.80
	}
	if containsAny(low, "goal", "north star", "what i'm trying to", "constraint", "scope out", "scope in") {
		scores["sets_direction"] = math.Max(scores["sets_direction"], 0.78)
	}
	if containsAny(low, "too complicated", "stop ", "don't ", "do not ", "instead", "over-engineered", "cut ", "wrong", "no, ", "reject", "trim") {
		scores["redirects_or_overrules"] = 0.82
	}
	if containsAny(low, "decided", "lock ", "locked", "let's use", "we will use", "switch to", "going with", "baseline", "i prefer", "i definitely want", "approved") {
		scores["commits_decision"] = 0.80
	}
	if containsAny(low, "instead of", "replace", "supersede", "drop ", "killed", "no longer", "reversed") {
		scores["supersedes_prior"] = 0.82
	}
	if containsAny(low, "root cause", "what went wrong", "the problem was", "turned out to be", "diagnosed") {
		scores["establishes_finding"] = 0.80
	}
	if containsAny(low, "want me to", "should we", "which of those", "waiting on", "say the word", "ready for your") {
		scores["needs_input"] = 0.78
	}
	if containsAny(low, "assume", "assumption", "assuming", "unverified") {
		scores["states_assumption"] = 0.76
	}
	if containsAny(low, "risk", "failure mode", "data loss", "regression", "security", "corrupt") {
		scores["flags_risk"] = 0.78
	}
	if containsAny(low, "passed", "benchmark", "measured", "screenshot", "test suite", "verified", "ok ") || (in.Turn.LastExitCode != nil && *in.Turn.LastExitCode == 0 && len(in.Turn.Tools) > 0) {
		scores["verifies_with_evidence"] = 0.76
	}
	if containsAny(low, "checkpoint", "implemented", "merged", "shipped", "built ", "done", "handoff", "manifest") {
		scores["delivers_milestone"] = 0.76
	}
	if containsAny(low, "failed", "error", "blocked", "stuck", "retry", "lost ", "mismatch", "broken") || (in.Turn.LastExitCode != nil && *in.Turn.LastExitCode != 0) {
		scores["signals_friction"] = 0.80
	}
	if containsAny(low, "migration", "drop table", "delete test", "force push", "rm -rf", "production", "secret") {
		scores["is_irreversible"] = 0.85
	}

	return makeResult(j.ModelID(), scores), nil
}

// JudgeStore runs the judge over matching unjudged turns, appending to judgments.jsonl and mem.db.
type RunOptions struct {
	AutoScope   string
	SessionID   string
	TurnID      string
	SinceISO    string
	Limit       int
	Force       bool
	ProseOnly   bool // skip pure tool-call hops that have empty prose and exit_code 0/nil
	Concurrency int  // parallel judge requests (default 4)
}

type RunResult struct {
	Model        string `json:"model"`
	SchemaHash   string `json:"schema_hash"`
	TurnsJudged  int    `json:"turns_judged"`
	TurnsSkipped int    `json:"turns_skipped"`
}

// BuildTurnInput attaches brief prior-turn context from the store so callers (backfill and eval) judge identically.
func BuildTurnInput(st *store.Store, t store.Turn) TurnInput {
	prevSnippet := ""
	if st != nil && t.Seq > 1 {
		win, _ := st.GetTurnsWindow(t.SessionID, t.Seq-1, 0)
		if len(win) > 0 {
			prevSnippet = prose.HeadTail(judgeBody(win[0]), 240)
		}
	}
	return TurnInput{Turn: t, PrevSnippet: prevSnippet}
}

const (
	autoWindow = 24 * time.Hour
	autoLimit  = 64
)

func AutoScope(cfg config.JudgeConfig) string {
	destination := strings.Join([]string{cfg.Provider, cfg.BaseURL, cfg.Model, string(cfg.OpenRouterProvider)}, "\x00")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(destination)))
}

func MarkAutoTurns(st *store.Store, session, scope string, final bool) error {
	now := time.Now()
	cutoff := now.Add(-autoWindow).Unix()
	if _, err := st.DB.Exec("DELETE FROM auto_judge_scope WHERE eligible_at < ?", cutoff); err != nil {
		return err
	}
	// Transcript refresh replaces every turn, so bind eligibility to stable IDs, not rowids.
	_, err := st.DB.Exec(`
		INSERT INTO auto_judge_scope (turn_id, session_id, destination, eligible_at)
		SELECT turn_id, session_id, ?, ? FROM turns
		WHERE session_id = ? AND origin = '' AND unixepoch(ts) BETWEEN ? AND ?
		AND (prose_text != '' OR last_exit_code != 0)
		AND (? OR NOT (role = 'assistant' AND tools_json != '[]'
			AND seq = (SELECT MAX(seq) FROM turns WHERE session_id = ?)))
		ON CONFLICT(turn_id) DO NOTHING`,
		scope, now.Unix(), session, cutoff, now.Unix(), final, session)
	return err
}

func RunOverStore(ctx context.Context, st *store.Store, j Judge, opts RunOptions) (*RunResult, error) {
	modelID := j.ModelID()
	schemaHash := SchemaHash()
	workers := opts.Concurrency
	if workers <= 0 {
		workers = 4
	}

	// Turns synced from another machine were judged there.
	q := `SELECT turn_id FROM turns WHERE origin = ''`
	var args []any
	if opts.TurnID != "" {
		q += ` AND turn_id = ?`
		args = append(args, opts.TurnID)
	}
	if opts.SessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, opts.SessionID)
	}
	if opts.AutoScope != "" {
		q += ` AND (session_id, turn_id) IN (SELECT session_id, turn_id FROM auto_judge_scope WHERE destination = ? AND eligible_at >= ?)
			AND (SELECT COUNT(*) FROM judgments j WHERE j.turn_id = turns.turn_id
				AND j.model = ? AND j.schema_hash = ?) < ?`
		args = append(args, opts.AutoScope, time.Now().Add(-autoWindow).Unix(), modelID, schemaHash, len(Signals))
		opts.Limit = autoLimit
	}
	if opts.SinceISO != "" {
		q += ` AND ts >= ?`
		args = append(args, opts.SinceISO)
	}
	if opts.ProseOnly {
		q += ` AND (prose_text != '' OR (last_exit_code IS NOT NULL AND last_exit_code != 0))`
	}
	q += ` ORDER BY ts DESC`
	if opts.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var turnIDs []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		turnIDs = append(turnIDs, tid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	res := &RunResult{Model: modelID, SchemaHash: schemaHash}
	var pending []TurnInput
	for _, tid := range turnIDs {
		if !opts.Force && opts.AutoScope == "" {
			var cnt int
			_ = st.DB.QueryRow(`SELECT COUNT(*) FROM judgments WHERE turn_id = ? AND model = ? AND schema_hash = ?`, tid, modelID, schemaHash).Scan(&cnt)
			if cnt >= len(Signals) {
				res.TurnsSkipped++
				continue
			}
		}
		t, err := st.GetTurn(tid)
		if err != nil || t == nil {
			continue
		}
		pending = append(pending, BuildTurnInput(st, *t))
	}

	if len(pending) == 0 {
		return res, nil
	}

	type jobOut struct {
		in  TurnInput
		res *Result
		err error
	}
	jobs := make(chan TurnInput, len(pending))
	results := make(chan jobOut, len(pending))
	for _, item := range pending {
		jobs <- item
	}
	close(jobs)

	var wg sync.WaitGroup
	nWorkers := min(workers, len(pending))
	for w := 0; w < nWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for in := range jobs {
				jr, err := j.JudgeTurn(ctx, in)
				results <- jobOut{in: in, res: jr, err: err}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var firstErr error
	for out := range results {
		if out.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("judge turn %s: %w", out.in.Turn.TurnID, out.err)
			}
			continue
		}
		if err := st.AppendJudgments(ToStoreJudgments(out.in, out.res), true); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		res.TurnsJudged++
	}
	return res, firstErr
}

func buildSystemPrompt() string {
	var b strings.Builder
	b.WriteString("You are a calibrated turn-level classifier for software engineering agent transcripts.\n")
	b.WriteString("Return ONLY a JSON object mapping each signal ID below to a calibrated probability in [0.0, 1.0].\n")
	b.WriteString("Use low probabilities (0.02-0.15) when absent, moderate (0.35-0.65) when ambiguous, and high (0.75-0.98) when clearly present.\n\nSignals:\n")
	for _, s := range Signals {
		fmt.Fprintf(&b, "- %s: %s\n", s.ID, s.Description)
	}
	return b.String()
}

func buildUserPrompt(in TurnInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "role: %s\nseq: %d\nrepo: %s\n", in.Turn.Role, in.Turn.Seq, in.Turn.Repo)
	if in.Turn.LastExitCode != nil {
		fmt.Fprintf(&b, "last_exit_code: %d\n", *in.Turn.LastExitCode)
	}
	if len(in.Turn.TouchedFiles) > 0 {
		fmt.Fprintf(&b, "touched_files: %s\n", strings.Join(in.Turn.TouchedFiles, ", "))
	}
	if in.PrevSnippet != "" {
		fmt.Fprintf(&b, "previous_turn: %s\n", in.PrevSnippet)
	}
	fmt.Fprintf(&b, "turn_text:\n%s\n", prose.HeadTail(judgeBody(in.Turn), 2000))
	return b.String()
}

func parseScoresJSON(content string) (map[string]float64, error) {
	s := strings.TrimSpace(content)
	if idx := strings.Index(s, "{"); idx >= 0 {
		if end := strings.LastIndex(s, "}"); end > idx {
			s = s[idx : end+1]
		}
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("parse judge JSON %q: %w", truncate(content, 160), err)
	}
	scores := make(map[string]float64, len(Signals))
	for _, sig := range Signals {
		v, ok := raw[sig.ID]
		if !ok {
			scores[sig.ID] = 0.0
			continue
		}
		switch x := v.(type) {
		case float64:
			scores[sig.ID] = clamp01(x)
		case bool:
			if x {
				scores[sig.ID] = 0.9
			} else {
				scores[sig.ID] = 0.1
			}
		case map[string]any:
			if yp, ok := x["yes"].(float64); ok {
				scores[sig.ID] = clamp01(yp)
			}
		}
	}
	return scores, nil
}

func makeResult(model string, scores map[string]float64) *Result {
	probs := make(map[string]map[string]float64, len(Signals))
	clean := make(map[string]float64, len(Signals))
	for _, sig := range Signals {
		p := clamp01(scores[sig.ID])
		clean[sig.ID] = p
		probs[sig.ID] = map[string]float64{"yes": round4(p), "no": round4(1 - p)}
	}
	return &Result{
		Model:      model,
		SchemaHash: SchemaHash(),
		Scores:     clean,
		Probs:      probs,
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return strings.ToValidUTF8(s[:maxLen], "") + "…"
}

// judgeBody is the turn text a judge reads: typed prose whole, and each paste cut to its start and end, so a long
// paste can't push out what Bryan typed around it.
func judgeBody(t store.Turn) string {
	var parts []string
	for _, seg := range prose.Segments(t.Text) {
		p := prose.Strip(seg.Text)
		if p == "" {
			continue
		}
		if seg.Pasted {
			p = "[pasted: " + prose.HeadTail(p, 300) + "]"
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return t.Text
	}
	return strings.Join(parts, " ")
}
