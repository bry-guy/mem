package search

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

type Mode string

const (
	ModeFTS    Mode = "fts"
	ModeHybrid Mode = "fts+vec"
	ModeFull   Mode = "fts+vec+judge"
)

type Options struct {
	Query           string
	Repo            string
	File            string
	HiddenRepos     []string // optional: leave these repos out of the results
	ExcludeSession  string   // optional: exclude turns from the active session (used by auto-radar)
	Mode            Mode
	Limit           int
	MinScore        float64 // abstention threshold (used by auto-radar / eval)
	MaxVecDist      float64 // optional L2 distance cutoff override (0 = auto-calibrated from store)
	Embedder        embed.Embedder
	EmbedTimeout    time.Duration        // optional: give up on the query embedding after this long and use word search alone
	JudgeModel      string               // optional: isolate judgments to one model for fair A/B eval comparisons
	JudgeSchema     string               // optional: pin judgment schema (e.g. "2.0.0", "1.0.0", or exact schema_hash); empty = auto
	PreferredSchema string               // optional: preferred active schema_hash in auto mode before falling back to latest
	ThresholdFor    func(string) float64 // optional per-question threshold lookup (defaults to config.DefaultJudgeThreshold)
}

type Hit struct {
	TurnID       string   `json:"turn_id"`
	SessionID    string   `json:"session_id"`
	Seq          int      `json:"seq"`
	Role         string   `json:"role"`
	Repo         string   `json:"repo"`
	Branch       string   `json:"branch"`
	Timestamp    string   `json:"ts"`
	Score        float64  `json:"score"`
	FTSRank      int      `json:"fts_rank,omitempty"`
	VecRank      int      `json:"vec_rank,omitempty"`
	FileMatch    bool     `json:"file_match,omitempty"`
	Superseded   bool     `json:"superseded,omitempty"`
	SupersededBy string   `json:"superseded_by,omitempty"`
	Signals      []string `json:"signals,omitempty"`
	Snippet      string   `json:"snippet"`
}

const rrfK = 60.0

// Run executes FTS5, FTS5+vec RRF, or FTS5+vec+judgment-weighted+supersession search.
func Run(ctx context.Context, st *store.Store, opts Options) ([]Hit, error) {
	if opts.Limit <= 0 {
		opts.Limit = 10
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeFull
	}
	poolLimit := opts.Limit * 4
	if poolLimit < 30 {
		poolLimit = 30
	}

	hidden := store.JSONList(opts.HiddenRepos)

	ftsRanks := make(map[string]int)
	vecRanks := make(map[string]int)
	// snippets holds the text around each hit's match: FTS5's snippet() for a word match, or the matched chunk for a
	// vector match deeper in a long turn. A turn's start often says nothing about why it matched.
	snippets := make(map[string]string)
	allWords := make(map[string]bool)
	fileMatches := make(map[string]bool)

	// 1. FTS5 BM25 search. Turns holding every query word rank first, then turns holding any: with OR alone, BM25's
	// length penalty lets a short turn with two common words outrank a long one with the rare word the query is about,
	// so each word added to a query buried its answer further.
	ftsExpr := buildFTSQuery(opts.Query)
	if ftsExpr != "" {
		rank := 0
		for pass, expr := range []string{strings.ReplaceAll(ftsExpr, " OR ", " AND "), ftsExpr} {
			q := `SELECT turn_id, snippet(turns_fts, 3, '', '', '…', 24) FROM turns_fts WHERE turns_fts MATCH ? AND repo NOT IN (SELECT value FROM json_each(?))`
			args := []any{expr, hidden}
			if opts.Repo != "" {
				q += ` AND repo = ?`
				args = append(args, opts.Repo)
			}
			q += ` ORDER BY bm25(turns_fts) ASC LIMIT ?`
			args = append(args, poolLimit)

			rows, err := st.DB.Query(q, args...)
			if err != nil {
				continue
			}
			for rows.Next() {
				var tid, snip string
				if rows.Scan(&tid, &snip) == nil && ftsRanks[tid] == 0 {
					rank++
					ftsRanks[tid] = rank
					snippets[tid] = snip
					allWords[tid] = pass == 0
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Exact / substring file-path overlap
	if opts.File != "" {
		q := `SELECT turn_id FROM turns WHERE touched_files_json LIKE ? AND repo NOT IN (SELECT value FROM json_each(?))`
		args := []any{"%" + opts.File + "%", hidden}
		if opts.Repo != "" {
			q += ` AND repo = ?`
			args = append(args, opts.Repo)
		}
		q += ` ORDER BY ts DESC LIMIT ?`
		args = append(args, poolLimit)
		rows, err := st.DB.Query(q, args...)
		if err == nil {
			for rows.Next() {
				var tid string
				if rows.Scan(&tid) == nil {
					fileMatches[tid] = true
				}
			}
			_ = rows.Close()
		}
	}

	// 3. Prose-only vector KNN via sqlite-vec (when mode includes vec & turns_vec exists)
	if (mode == ModeHybrid || mode == ModeFull) && opts.Embedder != nil && st.HasVecTable() && strings.TrimSpace(opts.Query) != "" {
		qProse := prose.Strip(opts.Query)
		if qProse != "" {
			embedCtx := ctx
			if opts.EmbedTimeout > 0 {
				var cancel context.CancelFunc
				embedCtx, cancel = context.WithTimeout(ctx, opts.EmbedTimeout)
				defer cancel()
			}
			vecs, err := opts.Embedder.Embed(embedCtx, []string{qProse})
			if err == nil && len(vecs) == 1 && len(vecs[0]) > 0 {
				qBlob := store.PackFloat32s(vecs[0])
				maxDist := opts.MaxVecDist
				if maxDist <= 0 {
					maxDist = st.VecDistCutoff()
				}
				// Rows are chunks of turns (store.ChunkID), partitioned by repo; a turn ranks by its nearest chunk.
				// Twice the pool leaves room for turns with several matching chunks.
				k := min(poolLimit*2, 4096)
				var rows *sql.Rows
				if opts.Repo != "" {
					rows, err = st.DB.Query(`
						SELECT substr(v.chunk_id, 1, instr(v.chunk_id, '#') - 1), v.repo, v.distance, v.chunk_id
						FROM turns_vec v
						WHERE v.repo = ? AND v.embedding MATCH ? AND k = ?
						ORDER BY v.distance ASC
					`, opts.Repo, qBlob, k)
				} else {
					rows, err = st.DB.Query(`
						SELECT substr(v.chunk_id, 1, instr(v.chunk_id, '#') - 1), v.repo, v.distance, v.chunk_id
						FROM turns_vec v
						WHERE v.embedding MATCH ? AND k = ?
						ORDER BY v.distance ASC
					`, qBlob, k)
				}
				if err == nil {
					rank := 0
					for rows.Next() {
						var tid, repo, chunkID string
						var dist float64
						if rows.Scan(&tid, &repo, &dist, &chunkID) == nil {
							if (opts.Repo != "" && repo != opts.Repo) || slices.Contains(opts.HiddenRepos, repo) {
								continue
							}
							if _, seen := vecRanks[tid]; seen {
								continue
							}
							if dist > maxDist {
								continue
							}
							rank++
							vecRanks[tid] = rank
							if _, ok := snippets[tid]; !ok && !strings.HasSuffix(chunkID, "#0") {
								snippets[tid] = chunkID
							}
						}
					}
					_ = rows.Close()
				}
			}
		}
	}

	// Collect all candidate turn IDs.
	candSet := make(map[string]bool)
	for tid := range ftsRanks {
		candSet[tid] = true
	}
	for tid := range vecRanks {
		candSet[tid] = true
	}
	for tid := range fileMatches {
		candSet[tid] = true
	}
	if len(candSet) == 0 {
		return nil, nil
	}

	// Hydrate candidate turns and compute base RRF scores.
	type candidate struct {
		turn      *store.Turn
		hit       Hit
		baseScore float64
		judgments map[string]float64
	}
	var cands []*candidate
	bySession := make(map[string][]*candidate)

	for tid := range candSet {
		t, err := st.GetTurn(tid)
		if err != nil || t == nil {
			continue
		}
		if opts.ExcludeSession != "" && t.SessionID == opts.ExcludeSession {
			continue
		}
		score := 0.0
		if r, ok := ftsRanks[tid]; ok {
			score += 1.0 / (rrfK + float64(r))
		}
		if r, ok := vecRanks[tid]; ok {
			score += 1.0 / (rrfK + float64(r))
		}
		if fileMatches[tid] {
			score += 1.0 / (rrfK + 5.0)
		}
		if allWords[tid] {
			score += 1.0 / (rrfK + 5.0)
		}
		c := &candidate{
			turn:      t,
			baseScore: score,
			hit: Hit{
				TurnID:    t.TurnID,
				SessionID: t.SessionID,
				Seq:       t.Seq,
				Role:      t.Role,
				Repo:      t.Repo,
				Branch:    t.Branch,
				Timestamp: t.Timestamp,
				Score:     score,
				FTSRank:   ftsRanks[tid],
				VecRank:   vecRanks[tid],
				FileMatch: fileMatches[tid],
				Snippet:   hitSnippet(t, snippets[tid], 160),
			},
			judgments: make(map[string]float64),
		}
		cands = append(cands, c)
		bySession[t.SessionID] = append(bySession[t.SessionID], c)
	}

	// 4. Judgment weighting + supersession decay (ModeFull only)
	if mode == ModeFull {
		threshFor := opts.ThresholdFor
		if threshFor == nil {
			threshFor = func(string) float64 { return config.DefaultJudgeThreshold }
		}
		for _, c := range cands {
			js, err := st.GetTurnJudgmentsFiltered(c.turn.TurnID, opts.JudgeModel, opts.JudgeSchema, opts.PreferredSchema)
			if err != nil {
				continue
			}
			for _, j := range js {
				if j.ScalarValue > c.judgments[j.QuestionID] {
					c.judgments[j.QuestionID] = j.ScalarValue
				}
				if j.ScalarValue >= threshFor(j.QuestionID) {
					c.hit.Signals = append(c.hit.Signals, fmt.Sprintf("%s=%.2f", j.QuestionID, j.ScalarValue))
				}
			}

			riskScore := c.judgments["flags_risk"]
			if riskScore == 0 {
				riskScore = c.judgments["flags_assumption_or_risk"]
			}
			mult := 1.0
			mult += 0.35 * c.judgments["commits_decision"]
			mult += 0.30 * c.judgments["redirects_or_overrules"]
			mult += 0.25 * c.judgments["sets_direction"]
			mult += 0.25 * c.judgments["establishes_finding"]
			mult += 0.20 * c.judgments["supersedes_prior"]
			mult += 0.15 * riskScore
			c.hit.Score *= mult
		}

		// Supersession suppression: if a later turn in the same session and conversation window
		// (within 80 turns and 24h) is a strong match to this query and has supersedes_prior >= threshold,
		// penalize earlier matching candidates in that window so current decisions outrank stale ones
		// without letting unrelated turns days later in multi-week sessions crush earlier topics.
		const (
			maxSupersedeSeqGap = 80
			maxSupersedeAge    = 24 * time.Hour
			maxSupersedeRank   = 15
		)
		supThresh := threshFor("supersedes_prior")
		for _, list := range bySession {
			if len(list) < 2 {
				continue
			}
			var sups []*candidate
			for _, c := range list {
				strongMatch := (c.hit.FTSRank > 0 && c.hit.FTSRank <= maxSupersedeRank) ||
					(c.hit.VecRank > 0 && c.hit.VecRank <= maxSupersedeRank)
				if c.judgments["supersedes_prior"] >= supThresh && strongMatch {
					sups = append(sups, c)
				}
			}
			if len(sups) == 0 {
				continue
			}
			for _, e := range list {
				eTime, errE := time.Parse(time.RFC3339, e.turn.Timestamp)
				var best *candidate
				for _, s := range sups {
					if s.turn.Seq <= e.turn.Seq || s.turn.Seq-e.turn.Seq > maxSupersedeSeqGap {
						continue
					}
					if errE == nil {
						if sTime, errS := time.Parse(time.RFC3339, s.turn.Timestamp); errS == nil && sTime.Sub(eTime) > maxSupersedeAge {
							continue
						}
					}
					if best == nil || s.turn.Seq > best.turn.Seq {
						best = s
					}
				}
				if best != nil {
					e.hit.Superseded = true
					e.hit.SupersededBy = best.turn.TurnID
					e.hit.Score *= 0.40
				}
			}
		}
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].hit.Score != cands[j].hit.Score {
			return cands[i].hit.Score > cands[j].hit.Score
		}
		return cands[i].hit.Timestamp > cands[j].hit.Timestamp
	})

	var out []Hit
	for _, c := range cands {
		if opts.MinScore > 0 && (c.baseScore < opts.MinScore || c.hit.Score < opts.MinScore) {
			continue
		}
		out = append(out, c.hit)
		if len(out) >= opts.Limit {
			break
		}
	}
	return out, nil
}

// buildFTSQuery turns a free-form user query into a safe FTS5 OR query over alphanumeric tokens.
func buildFTSQuery(raw string) string {
	fields := strings.Fields(raw)
	var terms []string
	seen := make(map[string]bool)
	stop := map[string]bool{
		"the": true, "and": true, "for": true, "with": true, "that": true,
		"this": true, "from": true, "what": true, "why": true, "how": true,
		"are": true, "was": true, "were": true, "have": true, "has": true,
	}
	for _, f := range fields {
		clean := strings.Trim(f, `"'()[]{}.,!?;:*+-~^`)
		clean = strings.ReplaceAll(clean, `"`, "")
		if len(clean) < 2 {
			continue
		}
		low := strings.ToLower(clean)
		if stop[low] || seen[low] {
			continue
		}
		seen[low] = true
		terms = append(terms, `"`+clean+`"`)
	}
	return strings.Join(terms, " OR ")
}

// hitSnippet is snip, FTS5's snippet() text, or, when snip is a turns_vec chunk id, the start of that chunk; else the
// turn's start.
func hitSnippet(t *store.Turn, snip string, maxLen int) string {
	if i := strings.LastIndexByte(snip, '#'); i >= 0 && snip[:i] == t.TurnID {
		n, err := strconv.Atoi(snip[i+1:])
		snip = ""
		if chunks := prose.Chunks(t.Text); err == nil && n < len(chunks) {
			snip = "… " + chunks[n]
		}
	}
	if snip = strings.Join(strings.Fields(snip), " "); snip == "" {
		return makeSnippet(t, maxLen)
	}
	if len(snip) > maxLen {
		snip = strings.ToValidUTF8(snip[:maxLen-1], "") + "…"
	}
	return snip
}

func makeSnippet(t *store.Turn, maxLen int) string {
	s := strings.TrimSpace(t.ProseText)
	if s == "" {
		s = strings.TrimSpace(t.Text)
	}
	if s == "" && (len(t.Tools) > 0 || len(t.TouchedFiles) > 0) {
		var parts []string
		for _, tl := range t.Tools {
			if tl.Path != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)", tl.Name, tl.Path))
			} else {
				parts = append(parts, tl.Name)
			}
		}
		if len(parts) > 0 {
			s = "[tools: " + strings.Join(parts, ", ") + "]"
		} else {
			s = "[files: " + strings.Join(t.TouchedFiles, ", ") + "]"
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxLen {
		return s[:maxLen-1] + "…"
	}
	return s
}
