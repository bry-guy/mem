package eval

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/judge"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/search"
	"github.com/bry-guy/mem/internal/store"
)

// GoldenTurn is one human-adjudicated ground-truth turn in eval/golden_turns.jsonl.
type GoldenTurn struct {
	TurnID    string         `json:"turn_id"`
	SessionID string         `json:"session_id,omitempty"`
	Role      string         `json:"role,omitempty"`
	Text      string         `json:"text,omitempty"`
	Labels    map[string]int `json:"labels"` // signal_id -> 0 | 1
	Holdout   bool           `json:"holdout"`
	Note      string         `json:"note,omitempty"`
	AddedAt   string         `json:"added_at,omitempty"`
}

// GoldenQuery is one retrieval/supersession/abstention case in eval/golden_queries.jsonl.
type GoldenQuery struct {
	QueryID              string   `json:"query_id"`
	Bucket               string   `json:"bucket"` // vocab_gap | supersession | abstention | multi_session
	Query                string   `json:"query"`
	Repo                 string   `json:"repo,omitempty"`
	File                 string   `json:"file,omitempty"`
	ExpectedTurnIDs      []string `json:"expected_turn_ids,omitempty"`
	ForbiddenStaleTurnID string   `json:"forbidden_stale_turn_id,omitempty"`
	Note                 string   `json:"note,omitempty"`
}

type SignalEval struct {
	SignalID   string  `json:"signal_id"`
	Count      int     `json:"count"`
	Positives  int     `json:"positives"`
	BrierScore float64 `json:"brier_score"`
	FNRAt070   float64 `json:"fnr_at_070"`
}

type JudgeEvalReport struct {
	Model        string             `json:"model"`
	SchemaHash   string             `json:"schema_hash"`
	TotalTurns   int                `json:"total_turns"`
	HoldoutTurns int                `json:"holdout_turns"`
	OverallBrier float64            `json:"overall_brier"`
	HoldoutBrier float64            `json:"holdout_brier"`
	ByHarness    map[string]float64 `json:"by_harness,omitempty"`
	PerSignal    []SignalEval       `json:"per_signal"`
}

type ModeRetrievalReport struct {
	Mode              search.Mode `json:"mode"`
	TotalQueries      int         `json:"total_queries"`
	PositiveQueries   int         `json:"positive_queries"`
	RecallAt5         float64     `json:"recall_at_5"`
	MRR               float64     `json:"mrr"`
	SupersessionCases int         `json:"supersession_cases"`
	StaleLeakRate     float64     `json:"stale_leak_rate"`
	AbstentionCases   int         `json:"abstention_cases"`
	AbstentionFPR     float64     `json:"abstention_fpr"`
	AvgTokensInjected float64     `json:"avg_tokens_injected"`
	P95LatencyMs      float64     `json:"p95_latency_ms"`
}

type EvalReport struct {
	RunID             string                `json:"run_id"`
	Label             string                `json:"label,omitempty"`
	RanAt             string                `json:"ran_at"`
	Machine           string                `json:"machine,omitempty"`
	DurationMs        int64                 `json:"duration_ms"`
	JudgeModel        string                `json:"judge_model,omitempty"`
	JudgeSchemaHash   string                `json:"judge_schema_hash,omitempty"`
	EmbedModel        string                `json:"embed_model,omitempty"`
	GoldenTurnsHash   string                `json:"golden_turns_hash,omitempty"`
	GoldenQueriesHash string                `json:"golden_queries_hash,omitempty"`
	Judge             *JudgeEvalReport      `json:"judge,omitempty"`
	Retrieval         []ModeRetrievalReport `json:"retrieval,omitempty"`
}

func AppendGoldenTurn(path string, gt GoldenTurn) error {
	if gt.AddedAt == "" {
		gt.AddedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return appendJSONL(path, gt)
}

func AppendGoldenQuery(path string, gq GoldenQuery) error {
	return appendJSONL(path, gq)
}

func LoadGoldenTurns(path string) ([]GoldenTurn, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []GoldenTurn
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var gt GoldenTurn
		if err := json.Unmarshal([]byte(line), &gt); err == nil {
			out = append(out, gt)
		}
	}
	return out, sc.Err()
}

func LoadGoldenQueries(path string) ([]GoldenQuery, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []GoldenQuery
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var gq GoldenQuery
		if err := json.Unmarshal([]byte(line), &gq); err == nil {
			out = append(out, gq)
		}
	}
	return out, sc.Err()
}

// Run executes Layer 1 (Judge calibration) and Layer 2 (3-mode retrieval ablation) CI locally.
// To guarantee fair model-vs-model comparisons, it isolates judgments to j.ModelID() and
// hydrates turns_vec for emb.ModelID() from vec_cache before running retrieval ablations.
func Run(ctx context.Context, st *store.Store, j judge.Judge, emb embed.Embedder, turnsPath, queriesPath string, abstentionMinScore float64) (*EvalReport, error) {
	start := time.Now()
	host, _ := os.Hostname()
	host = strings.TrimSuffix(strings.TrimSpace(host), ".local")
	rep := &EvalReport{
		RunID:             fmt.Sprintf("eval-%d", start.UTC().UnixNano()),
		RanAt:             start.UTC().Format(time.RFC3339),
		Machine:           host,
		JudgeSchemaHash:   judge.SchemaHash(),
		GoldenTurnsHash:   fileHash(turnsPath),
		GoldenQueriesHash: fileHash(queriesPath),
	}
	if j != nil {
		rep.JudgeModel = j.ModelID()
	}
	if emb != nil {
		rep.EmbedModel = emb.ModelID()
	}

	gTurns, err := LoadGoldenTurns(turnsPath)
	if err != nil {
		return nil, err
	}
	if len(gTurns) > 0 && j != nil {
		jr, err := evalJudge(ctx, st, j, gTurns)
		if err != nil {
			return nil, err
		}
		rep.Judge = jr
	}

	gQueries, err := LoadGoldenQueries(queriesPath)
	if err != nil {
		return nil, err
	}
	if len(gQueries) > 0 {
		if emb != nil {
			// Ensure turns_vec matches emb.ModelID() (hydrated from vec_cache so different embedders never collide).
			curModel, _, _ := st.GetMeta("vec_model")
			if curModel != emb.ModelID() || !st.HasVecTable() {
				_, _ = st.HydrateVecFromCache(emb.ModelID())
			}
		}
		for _, mode := range []search.Mode{search.ModeFTS, search.ModeHybrid, search.ModeFull} {
			mr, err := evalRetrieval(ctx, st, emb, rep.JudgeModel, gQueries, mode, abstentionMinScore)
			if err != nil {
				return nil, err
			}
			rep.Retrieval = append(rep.Retrieval, mr)
		}
	}

	rep.DurationMs = time.Since(start).Milliseconds()
	return rep, nil
}

// SaveRun persists an EvalReport into mem.db's eval_runs table for apples-to-apples comparisons.
func SaveRun(st *store.Store, rep *EvalReport) error {
	raw, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	return st.SaveEvalRun(store.EvalRunRecord{
		RunID:           rep.RunID,
		RanAt:           rep.RanAt,
		Label:           rep.Label,
		JudgeModel:      rep.JudgeModel,
		JudgeSchemaHash: rep.JudgeSchemaHash,
		EmbedModel:      rep.EmbedModel,
		TurnsHash:       rep.GoldenTurnsHash,
		QueriesHash:     rep.GoldenQueriesHash,
		DurationMs:      rep.DurationMs,
		ReportJSON:      string(raw),
	})
}

// SaveRunWithLog persists an EvalReport into both mem.db and an append-only eval_runs.jsonl log.
func SaveRunWithLog(st *store.Store, logPath string, rep *EvalReport) error {
	if err := SaveRun(st, rep); err != nil {
		return err
	}
	if logPath != "" {
		return appendJSONL(logPath, rep)
	}
	return nil
}

// LoadEvalRunsFromLog reads EvalReport records from an append-only eval_runs.jsonl file.
func LoadEvalRunsFromLog(path string) ([]EvalReport, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []EvalReport
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rep EvalReport
		if err := json.Unmarshal([]byte(line), &rep); err == nil && rep.RunID != "" {
			out = append(out, rep)
		}
	}
	return out, sc.Err()
}

func LoadSavedRuns(st *store.Store, limit int) ([]EvalReport, error) {
	return LoadSavedRunsWithLog(st, "", limit)
}

// LoadSavedRunsWithLog merges saved eval runs from mem.db and eval_runs.jsonl, deduped by RunID (newest first).
func LoadSavedRunsWithLog(st *store.Store, logPath string, limit int) ([]EvalReport, error) {
	if limit <= 0 {
		limit = 20
	}
	byID := make(map[string]EvalReport)
	if st != nil {
		recs, err := st.ListEvalRuns(limit * 4)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			var rep EvalReport
			if err := json.Unmarshal([]byte(r.ReportJSON), &rep); err == nil && rep.RunID != "" {
				byID[rep.RunID] = rep
			}
		}
	}
	if logPath != "" {
		logRuns, err := LoadEvalRunsFromLog(logPath)
		if err != nil {
			return nil, err
		}
		for _, rep := range logRuns {
			if _, exists := byID[rep.RunID]; !exists {
				byID[rep.RunID] = rep
			}
		}
	}
	out := make([]EvalReport, 0, len(byID))
	for _, rep := range byID {
		out = append(out, rep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RanAt != out[j].RanAt {
			return out[i].RanAt > out[j].RanAt
		}
		return out[i].RunID > out[j].RunID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func evalJudge(ctx context.Context, st *store.Store, j judge.Judge, items []GoldenTurn) (*JudgeEvalReport, error) {
	type acc struct {
		count     int
		positives int
		brierSum  float64
		fn        int
	}
	perSig := make(map[string]*acc)
	harnessSum := make(map[string]float64)
	harnessN := make(map[string]int)
	var allSum, holdoutSum float64
	var allN, holdoutN, holdoutTurns int

	for _, gt := range items {
		if gt.Holdout {
			holdoutTurns++
		}
		// Prefer stored judgments for THIS exact model+schema; otherwise call judge live.
		preds := make(map[string]float64)
		js, _ := st.GetTurnJudgmentsFiltered(gt.TurnID, j.ModelID(), judge.SchemaHash(), judge.SchemaHash())
		for _, item := range js {
			preds[item.QuestionID] = item.ScalarValue
		}
		harness := ""
		if t, _ := st.GetTurn(gt.TurnID); t != nil {
			if sess, _ := st.GetSession(t.SessionID); sess != nil {
				harness = sess.Harness
			}
			if len(preds) == 0 {
				res, err := j.JudgeTurn(ctx, judge.BuildTurnInput(st, *t))
				if err != nil {
					return nil, fmt.Errorf("eval judge %s: %w", gt.TurnID, err)
				}
				preds = res.Scores
			}
		} else if len(preds) == 0 {
			turn := store.Turn{TurnID: gt.TurnID, SessionID: gt.SessionID, Role: gt.Role, Text: gt.Text, ProseText: gt.Text}
			res, err := j.JudgeTurn(ctx, judge.TurnInput{Turn: turn})
			if err != nil {
				return nil, fmt.Errorf("eval judge %s: %w", gt.TurnID, err)
			}
			preds = res.Scores
		}

		for sig, truth := range gt.Labels {
			p := preds[sig]
			diff := p - float64(truth)
			sq := diff * diff
			a := perSig[sig]
			if a == nil {
				a = &acc{}
				perSig[sig] = a
			}
			a.count++
			a.brierSum += sq
			if truth == 1 {
				a.positives++
				if p < 0.70 {
					a.fn++
				}
			}
			allSum += sq
			allN++
			if gt.Holdout {
				holdoutSum += sq
				holdoutN++
			}
			if harness != "" {
				harnessSum[harness] += sq
				harnessN[harness]++
			}
		}
	}

	rep := &JudgeEvalReport{
		Model:        j.ModelID(),
		SchemaHash:   judge.SchemaHash(),
		TotalTurns:   len(items),
		HoldoutTurns: holdoutTurns,
	}
	if allN > 0 {
		rep.OverallBrier = round4(allSum / float64(allN))
	}
	if holdoutN > 0 {
		rep.HoldoutBrier = round4(holdoutSum / float64(holdoutN))
	}
	if len(harnessN) > 0 {
		rep.ByHarness = make(map[string]float64, len(harnessN))
		for h, n := range harnessN {
			rep.ByHarness[h] = round4(harnessSum[h] / float64(n))
		}
	}
	for _, sig := range judge.Signals {
		a := perSig[sig.ID]
		if a == nil || a.count == 0 {
			continue
		}
		fnr := 0.0
		if a.positives > 0 {
			fnr = round4(float64(a.fn) / float64(a.positives))
		}
		rep.PerSignal = append(rep.PerSignal, SignalEval{
			SignalID:   sig.ID,
			Count:      a.count,
			Positives:  a.positives,
			BrierScore: round4(a.brierSum / float64(a.count)),
			FNRAt070:   fnr,
		})
	}
	return rep, nil
}

func evalRetrieval(ctx context.Context, st *store.Store, emb embed.Embedder, judgeModel string, queries []GoldenQuery, mode search.Mode, abstentionMin float64) (ModeRetrievalReport, error) {
	rep := ModeRetrievalReport{Mode: mode, TotalQueries: len(queries)}
	var recallHits, mrrSum float64
	var staleLeaks, abstentionFP, totalTokens int
	var latencies []float64

	for _, gq := range queries {
		minScore := 0.0
		if gq.Bucket == "abstention" || len(gq.ExpectedTurnIDs) == 0 {
			minScore = abstentionMin
		}
		t0 := time.Now()
		hits, err := search.Run(ctx, st, search.Options{
			Query:           gq.Query,
			Repo:            gq.Repo,
			File:            gq.File,
			Mode:            mode,
			Limit:           5,
			MinScore:        minScore,
			Embedder:        emb,
			JudgeModel:      judgeModel,
			PreferredSchema: judge.SchemaHash(),
		})
		if err != nil {
			return rep, err
		}
		latencies = append(latencies, float64(time.Since(t0).Microseconds())/1000.0)
		for _, h := range hits {
			totalTokens += prose.EstimateTokens(h.Snippet) + 8
		}

		if gq.Bucket == "abstention" || len(gq.ExpectedTurnIDs) == 0 {
			rep.AbstentionCases++
			if len(hits) > 0 {
				abstentionFP++
			}
			continue
		}

		rep.PositiveQueries++
		wantSet := make(map[string]bool)
		for _, id := range gq.ExpectedTurnIDs {
			wantSet[id] = true
		}

		firstExpectedRank := 0
		staleRank := 0
		staleMarkedSuperseded := false
		for i, h := range hits {
			rank := i + 1
			if wantSet[h.TurnID] && firstExpectedRank == 0 {
				firstExpectedRank = rank
			}
			if gq.ForbiddenStaleTurnID != "" && h.TurnID == gq.ForbiddenStaleTurnID && staleRank == 0 {
				staleRank = rank
				staleMarkedSuperseded = h.Superseded
			}
		}
		if firstExpectedRank > 0 {
			recallHits++
			mrrSum += 1.0 / float64(firstExpectedRank)
		}
		if gq.ForbiddenStaleTurnID != "" {
			rep.SupersessionCases++
			leaked := false
			if staleRank > 0 {
				if firstExpectedRank == 0 || staleRank < firstExpectedRank || !staleMarkedSuperseded {
					leaked = true
				}
			}
			if leaked {
				staleLeaks++
			}
		}
	}

	if rep.PositiveQueries > 0 {
		rep.RecallAt5 = round4(recallHits / float64(rep.PositiveQueries))
		rep.MRR = round4(mrrSum / float64(rep.PositiveQueries))
	}
	if rep.TotalQueries > 0 {
		rep.AvgTokensInjected = round2(float64(totalTokens) / float64(rep.TotalQueries))
	}
	if rep.SupersessionCases > 0 {
		rep.StaleLeakRate = round4(float64(staleLeaks) / float64(rep.SupersessionCases))
	}
	if rep.AbstentionCases > 0 {
		rep.AbstentionFPR = round4(float64(abstentionFP) / float64(rep.AbstentionCases))
	}
	rep.P95LatencyMs = round2(percentile95(latencies))
	return rep, nil
}

func fileHash(path string) string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// DisagreementCandidate represents a turn where local judge and frontier teacher disagree most.
type DisagreementCandidate struct {
	Turn          store.Turn         `json:"turn"`
	LocalScores   map[string]float64 `json:"local_scores"`
	TeacherScores map[string]float64 `json:"teacher_scores"`
	MaxDelta      float64            `json:"max_delta"`
	TopSignal     string             `json:"top_signal"`
}

// FindDisagreements compares local vs teacher judge across up to sampleLimit turns and returns top disagreements.
func FindDisagreements(ctx context.Context, st *store.Store, localJ, teacherJ judge.Judge, sampleLimit, topK int, hiddenRepos ...string) ([]DisagreementCandidate, error) {
	if sampleLimit <= 0 {
		sampleLimit = 150
	}
	if topK <= 0 {
		topK = 30
	}
	rows, err := st.DB.Query(`SELECT turn_id FROM turns WHERE prose_text != '' AND repo NOT IN (SELECT value FROM json_each(?)) ORDER BY ts DESC LIMIT ?`,
		store.JSONList(hiddenRepos), sampleLimit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()

	var cands []DisagreementCandidate
	for _, id := range ids {
		t, err := st.GetTurn(id)
		if err != nil || t == nil {
			continue
		}
		in := judge.TurnInput{Turn: *t}
		lr, err := localJ.JudgeTurn(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("local judge %s: %w", id, err)
		}
		tr, err := teacherJ.JudgeTurn(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("teacher judge %s: %w", id, err)
		}
		maxDelta := 0.0
		topSig := ""
		for _, s := range judge.Signals {
			d := math.Abs(lr.Scores[s.ID] - tr.Scores[s.ID])
			if d > maxDelta {
				maxDelta = d
				topSig = s.ID
			}
		}
		cands = append(cands, DisagreementCandidate{
			Turn:          *t,
			LocalScores:   lr.Scores,
			TeacherScores: tr.Scores,
			MaxDelta:      round4(maxDelta),
			TopSignal:     topSig,
		})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].MaxDelta > cands[j].MaxDelta })
	if len(cands) > topK {
		cands = cands[:topK]
	}
	return cands, nil
}

// MineCandidateQueries scans historical turns for cross-session file links and supersession chains.
func MineCandidateQueries(st *store.Store, limit int, hiddenRepos ...string) ([]GoldenQuery, error) {
	if limit <= 0 {
		limit = 25
	}
	var out []GoldenQuery
	seq := 0

	// 1. Mine supersession pairs from judged turns.
	rows, err := st.DB.Query(`
		SELECT t.turn_id, t.session_id, t.seq, t.repo, t.prose_text
		FROM turns t
		JOIN judgments j ON j.turn_id = t.turn_id
		WHERE j.question_id = 'supersedes_prior' AND j.scalar_value >= 0.65
			AND t.repo NOT IN (SELECT value FROM json_each(?))
		ORDER BY t.ts DESC LIMIT ?
	`, store.JSONList(hiddenRepos), limit/2+1)
	if err == nil {
		for rows.Next() {
			var tid, sid, repo, text string
			var tseq int
			if rows.Scan(&tid, &sid, &tseq, &repo, &text) == nil {
				var staleID string
				_ = st.DB.QueryRow(`SELECT turn_id FROM turns WHERE session_id = ? AND seq < ? ORDER BY seq DESC LIMIT 1`, sid, tseq).Scan(&staleID)
				if staleID != "" && len(strings.Fields(text)) >= 4 {
					seq++
					out = append(out, GoldenQuery{
						QueryID:              fmt.Sprintf("mined-sup-%d", seq),
						Bucket:               "supersession",
						Query:                firstWords(text, 10),
						Repo:                 repo,
						ExpectedTurnIDs:      []string{tid},
						ForbiddenStaleTurnID: staleID,
					})
				}
			}
		}
		_ = rows.Close()
	}

	// 2. Mine decision / direction turns with meaningful prose.
	dRows, err := st.DB.Query(`
		SELECT turn_id, repo, prose_text
		FROM turns
		WHERE role = 'user' AND length(prose_text) >= 40
			AND repo NOT IN (SELECT value FROM json_each(?))
		ORDER BY ts DESC LIMIT ?
	`, store.JSONList(hiddenRepos), limit)
	if err == nil {
		for dRows.Next() && len(out) < limit {
			var tid, repo, text string
			if dRows.Scan(&tid, &repo, &text) == nil {
				seq++
				out = append(out, GoldenQuery{
					QueryID:         fmt.Sprintf("mined-q-%d", seq),
					Bucket:          "vocab_gap",
					Query:           firstWords(text, 9),
					Repo:            repo,
					ExpectedTurnIDs: []string{tid},
				})
			}
		}
		_ = dRows.Close()
	}

	// 3. Add negative-control abstention queries.
	negatives := []string{
		"quantum superconducting espresso calibration protocol",
		"medieval maritime astrolabe bronze alloy specification",
		"antarctic penguin migration telemetry frequency band",
	}
	for i, q := range negatives {
		out = append(out, GoldenQuery{
			QueryID: fmt.Sprintf("neg-%d", i+1),
			Bucket:  "abstention",
			Query:   q,
		})
	}
	return out, nil
}

func appendJSONL(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		_ = f.Close()
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func firstWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) > n {
		fields = fields[:n]
	}
	return strings.Join(fields, " ")
}

func percentile95(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.95*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
