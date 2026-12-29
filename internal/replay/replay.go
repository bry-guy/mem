package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

// Candidate represents a historical commit on main paired with its matching session kickoff.
type Candidate struct {
	SHA          string `json:"sha"`
	ParentSHA    string `json:"parent_sha"`
	Timestamp    string `json:"ts"`
	Subject      string `json:"subject"`
	Repo         string `json:"repo"`
	SessionID    string `json:"session_id,omitempty"`
	KickoffTurn1 string `json:"kickoff_turn1,omitempty"`
	PriorTurns   int    `json:"prior_turns_available"`
}

type RunOptions struct {
	HiddenRepos []string // left out of the seeded Ledger
	RepoDir     string
	CommitSHA   string
	SessionID   string
	Prompt      string
	AgentCmd    string // shell command template supporting {prompt}, {worktree}, {mem_home}, {mode}
	VerifyCmd   string // optional verification command run inside worktree (e.g. "mise run test")
	EmbedModel  string
	Trials      int
	DryRun      bool
	Keep        bool
}

type TrialResult struct {
	Condition    string   `json:"condition"` // "amnesiac" | "mem_seeded"
	Trial        int      `json:"trial"`
	Worktree     string   `json:"worktree,omitempty"`
	MemHome      string   `json:"mem_home,omitempty"`
	AgentExit    int      `json:"agent_exit"`
	VerifyExit   *int     `json:"verify_exit,omitempty"`
	Passed       bool     `json:"passed"`
	DurationMs   int64    `json:"duration_ms"`
	DiffStat     string   `json:"diff_stat,omitempty"`
	ChangedFiles []string `json:"changed_files,omitempty"`
	MemShowCalls int      `json:"mem_show_calls"`
	Error        string   `json:"error,omitempty"`
}

type Report struct {
	Repo             string        `json:"repo"`
	CommitSHA        string        `json:"commit_sha"`
	ParentSHA        string        `json:"parent_sha"`
	CutoffTimestamp  string        `json:"cutoff_ts"`
	Prompt           string        `json:"prompt"`
	SeededSessions   int           `json:"seeded_sessions"`
	SeededTurns      int           `json:"seeded_turns"`
	SeededJudgments  int           `json:"seeded_judgments"`
	SeededVectors    int           `json:"seeded_vectors"`
	TrialsPerMode    int           `json:"trials_per_mode"`
	DryRun           bool          `json:"dry_run"`
	WorkspaceDir     string        `json:"workspace_dir,omitempty"`
	AmnesiacPassRate float64       `json:"amnesiac_pass_rate"`
	SeededPassRate   float64       `json:"seeded_pass_rate"`
	Results          []TrialResult `json:"results,omitempty"`
}

// ListCandidates inspects first-parent commits on main/master in repoDir and matches them with ingested sessions.
func ListCandidates(st *store.Store, repoDir string, limit int) ([]Candidate, error) {
	if limit <= 0 {
		limit = 15
	}
	repoName, err := repoNameFromDir(repoDir)
	if err != nil {
		return nil, err
	}
	ref := "main"
	if exec.Command("git", "-C", repoDir, "rev-parse", "--verify", "--quiet", ref).Run() != nil {
		ref = "master"
	}
	out, err := exec.Command("git", "-C", repoDir, "log", "--first-parent", "-n", fmt.Sprintf("%d", limit), "--format=%H\t%P\t%aI\t%s", ref).Output()
	if err != nil {
		return nil, fmt.Errorf("git log %s: %w", repoDir, err)
	}

	var cands []Candidate
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 4 {
			continue
		}
		parent := strings.Fields(parts[1])
		parentSHA := ""
		if len(parent) > 0 {
			parentSHA = parent[0]
		}
		ts := normalizeTS(parts[2])
		c := Candidate{
			SHA:       parts[0][:min(12, len(parts[0]))],
			ParentSHA: parentSHA[:min(12, len(parentSHA))],
			Timestamp: ts,
			Subject:   parts[3],
			Repo:      repoName,
		}
		_ = st.DB.QueryRow(`SELECT COUNT(*) FROM turns WHERE repo = ? AND ts < ?`, repoName, ts).Scan(&c.PriorTurns)

		var sessID string
		_ = st.DB.QueryRow(`
			SELECT session_id FROM sessions
			WHERE repo = ? AND started_at <= ?
			ORDER BY updated_at DESC LIMIT 1
		`, repoName, ts).Scan(&sessID)
		if sessID != "" {
			c.SessionID = sessID
			var firstPrompt string
			_ = st.DB.QueryRow(`
				SELECT text FROM turns WHERE session_id = ? AND role = 'user' ORDER BY seq ASC LIMIT 1
			`, sessID).Scan(&firstPrompt)
			firstPrompt = strings.Join(strings.Fields(firstPrompt), " ")
			if len(firstPrompt) > 120 {
				firstPrompt = firstPrompt[:119] + "…"
			}
			c.KickoffTurn1 = firstPrompt
		}
		cands = append(cands, c)
	}
	return cands, nil
}

// SeedBefore creates a temporally isolated mem.db at dstHome containing ONLY records strictly before cutoffTS,
// without hiddenRepos.
func SeedBefore(src *store.Store, dstHome, cutoffTS, embedModel string, hiddenRepos ...string) (sessionsN, turnsN, judgmentsN, vecsN int, err error) {
	dst, err := store.Open(dstHome)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer dst.Close()

	// 1. Copy sessions started before cutoffTS and their turns strictly before cutoffTS.
	sRows, err := src.DB.Query(`
		SELECT session_id, harness, COALESCE(parent_session_id,''), repo, cwd, branch, worktree, started_at, updated_at, source_path, source_mtime, source_size
		FROM sessions WHERE started_at < ? AND repo NOT IN (SELECT value FROM json_each(?))
	`, cutoffTS, store.JSONList(hiddenRepos))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var sessions []store.Session
	for sRows.Next() {
		var s store.Session
		if err := sRows.Scan(&s.SessionID, &s.Harness, &s.ParentSessionID, &s.Repo, &s.Cwd, &s.Branch, &s.Worktree, &s.StartedAt, &s.UpdatedAt, &s.SourcePath, &s.SourceMtime, &s.SourceSize); err == nil {
			sessions = append(sessions, s)
		}
	}
	_ = sRows.Close()

	seededTurnIDs := make(map[string]bool)
	proseHashes := make(map[string]bool)

	for _, s := range sessions {
		allTurns, err := src.GetSessionTurns(s.SessionID)
		if err != nil {
			continue
		}
		var kept []store.Turn
		for _, t := range allTurns {
			if t.Timestamp < cutoffTS {
				kept = append(kept, t)
				seededTurnIDs[t.TurnID] = true
				for _, c := range prose.Chunks(t.Text) {
					proseHashes[prose.Hash(c)] = true
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		s.UpdatedAt = kept[len(kept)-1].Timestamp
		if err := dst.UpsertSessionAndTurns(s, kept); err != nil {
			return sessionsN, turnsN, judgmentsN, vecsN, err
		}
		sessionsN++
		turnsN += len(kept)
	}

	// 2. Copy judgments for seeded turns only.
	var jBatch []store.Judgment
	for tid := range seededTurnIDs {
		js, _ := src.GetTurnJudgments(tid)
		jBatch = append(jBatch, js...)
	}
	if len(jBatch) > 0 {
		if err := dst.AppendJudgments(jBatch, true); err != nil {
			return sessionsN, turnsN, judgmentsN, vecsN, err
		}
		judgmentsN = len(jBatch)
	}

	// 3. Copy manifests created strictly before cutoffTS.
	mRows, err := src.DB.Query(`
		SELECT raw_json FROM manifests
		WHERE created_at < ? AND session_id NOT IN (
			SELECT session_id FROM sessions WHERE repo IN (SELECT value FROM json_each(?))
		)
		ORDER BY created_at ASC`, cutoffTS, store.JSONList(hiddenRepos))
	if err == nil {
		for mRows.Next() {
			var raw string
			if mRows.Scan(&raw) == nil {
				var m store.Manifest
				if json.Unmarshal([]byte(raw), &m) == nil {
					_, _ = dst.SaveManifest(m, true)
				}
			}
		}
		_ = mRows.Close()
	}

	// 4. Copy cached embeddings for seeded prose hashes and hydrate turns_vec.
	if embedModel == "" {
		embedModel, _, _ = src.GetMeta("vec_model")
	}
	if embedModel != "" {
		for h := range proseHashes {
			if v, ok, err := src.GetVecCache(h, embedModel); err == nil && ok {
				_ = dst.PutVecCache(h, embedModel, v)
			}
		}
		vecsN, _ = dst.HydrateVecFromCache(embedModel)
	}

	return sessionsN, turnsN, judgmentsN, vecsN, nil
}

// Run executes (or prepares in dry-run mode) a pinned historical replay comparing Amnesiac vs mem-seeded.
func Run(ctx context.Context, src *store.Store, opts RunOptions) (*Report, error) {
	if opts.RepoDir == "" || opts.CommitSHA == "" {
		return nil, fmt.Errorf("--repo-dir and --commit are required")
	}
	if opts.Trials <= 0 {
		opts.Trials = 1
	}

	repoName, err := repoNameFromDir(opts.RepoDir)
	if err != nil {
		return nil, err
	}
	parentSHA, err := gitOut(opts.RepoDir, "rev-parse", opts.CommitSHA+"^")
	if err != nil {
		return nil, fmt.Errorf("resolve parent commit %s^: %w", opts.CommitSHA, err)
	}
	commitTSRaw, err := gitOut(opts.RepoDir, "show", "-s", "--format=%aI", opts.CommitSHA)
	if err != nil {
		return nil, fmt.Errorf("read commit timestamp: %w", err)
	}
	cutoffTS := normalizeTS(commitTSRaw)

	prompt := strings.TrimSpace(opts.Prompt)
	if prompt == "" {
		sessID := opts.SessionID
		if sessID == "" {
			_ = src.DB.QueryRow(`SELECT session_id FROM sessions WHERE repo = ? AND started_at <= ? ORDER BY updated_at DESC LIMIT 1`, repoName, cutoffTS).Scan(&sessID)
		}
		if sessID != "" {
			_ = src.DB.QueryRow(`SELECT text FROM turns WHERE session_id = ? AND role = 'user' ORDER BY seq ASC LIMIT 1`, sessID).Scan(&prompt)
		}
	}
	if prompt == "" {
		subj, _ := gitOut(opts.RepoDir, "show", "-s", "--format=%s", opts.CommitSHA)
		prompt = subj
	}

	wsDir, err := os.MkdirTemp("", "mem-replay-*")
	if err != nil {
		return nil, err
	}
	keepWS := opts.Keep || opts.DryRun
	if !keepWS {
		defer os.RemoveAll(wsDir)
	}

	seededBaseHome := filepath.Join(wsDir, "seeded-base")
	sN, tN, jN, vN, err := SeedBefore(src, seededBaseHome, cutoffTS, opts.EmbedModel, opts.HiddenRepos...)
	if err != nil {
		return nil, fmt.Errorf("seed replay mem.db: %w", err)
	}

	rep := &Report{
		Repo:            repoName,
		CommitSHA:       opts.CommitSHA,
		ParentSHA:       parentSHA[:min(12, len(parentSHA))],
		CutoffTimestamp: cutoffTS,
		Prompt:          prompt,
		SeededSessions:  sN,
		SeededTurns:     tN,
		SeededJudgments: jN,
		SeededVectors:   vN,
		TrialsPerMode:   opts.Trials,
		DryRun:          opts.DryRun,
	}
	if keepWS {
		rep.WorkspaceDir = wsDir
	}

	if opts.DryRun {
		wt := filepath.Join(wsDir, "worktree-pinned")
		if err := addDetachedWorktree(opts.RepoDir, wt, parentSHA); err != nil {
			return nil, err
		}
		rep.Results = append(rep.Results, TrialResult{
			Condition: "mem_seeded",
			Trial:     1,
			Worktree:  wt,
			MemHome:   seededBaseHome,
		})
		return rep, nil
	}

	if strings.TrimSpace(opts.AgentCmd) == "" {
		return nil, fmt.Errorf("either --dry-run or --agent-cmd (e.g. 'pi -p {prompt}') is required")
	}

	var amnPass, seedPass int
	for _, cond := range []string{"amnesiac", "mem_seeded"} {
		for trial := 1; trial <= opts.Trials; trial++ {
			trialDir := filepath.Join(wsDir, fmt.Sprintf("%s-t%d", cond, trial))
			wt := filepath.Join(trialDir, "wt")
			memHome := filepath.Join(trialDir, "mem")
			if err := os.MkdirAll(memHome, 0o755); err != nil {
				return rep, err
			}
			if cond == "mem_seeded" {
				if err := copyDirFiles(seededBaseHome, memHome); err != nil {
					return rep, err
				}
			} else {
				emptySt, err := store.Open(memHome)
				if err != nil {
					return rep, err
				}
				_ = emptySt.Close()
			}
			if err := addDetachedWorktree(opts.RepoDir, wt, parentSHA); err != nil {
				return rep, err
			}

			tr := runSingleTrial(ctx, cond, trial, wt, memHome, prompt, opts.AgentCmd, opts.VerifyCmd)
			rep.Results = append(rep.Results, tr)
			if tr.Passed {
				if cond == "amnesiac" {
					amnPass++
				} else {
					seedPass++
				}
			}
			if !keepWS {
				_ = exec.Command("git", "-C", opts.RepoDir, "worktree", "remove", "--force", wt).Run()
			}
		}
	}

	rep.AmnesiacPassRate = float64(amnPass) / float64(opts.Trials)
	rep.SeededPassRate = float64(seedPass) / float64(opts.Trials)
	return rep, nil
}

func runSingleTrial(ctx context.Context, cond string, trial int, wt, memHome, prompt, agentTpl, verifyCmd string) TrialResult {
	tr := TrialResult{
		Condition: cond,
		Trial:     trial,
		Worktree:  wt,
		MemHome:   memHome,
	}
	t0 := time.Now()

	agentArgv := expandTemplateArgs(agentTpl, map[string]string{
		"{prompt}":   prompt,
		"{worktree}": wt,
		"{mem_home}": memHome,
		"{mode}":     cond,
	})
	if len(agentArgv) == 0 {
		tr.AgentExit = 1
		tr.Error = "empty --agent-cmd"
		return tr
	}

	cmd := exec.CommandContext(ctx, agentArgv[0], agentArgv[1:]...)
	cmd.Dir = wt
	cmd.Env = append(os.Environ(), "MEM_HOME="+memHome, "MEM_REPLAY_MODE="+cond, "MEM_REPLAY_PROMPT="+prompt)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			tr.AgentExit = ee.ExitCode()
		} else {
			tr.AgentExit = 1
		}
		tr.Error = strings.TrimSpace(string(out))
		if len(tr.Error) > 400 {
			tr.Error = tr.Error[len(tr.Error)-400:]
		}
	}

	if verifyArgv := splitArgs(verifyCmd); len(verifyArgv) > 0 {
		vcmd := exec.CommandContext(ctx, verifyArgv[0], verifyArgv[1:]...)
		vcmd.Dir = wt
		vcmd.Env = append(os.Environ(), "MEM_HOME="+memHome)
		ec := 0
		if err := vcmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				ec = ee.ExitCode()
			} else {
				ec = 1
			}
		}
		tr.VerifyExit = &ec
		tr.Passed = tr.AgentExit == 0 && ec == 0
	} else {
		tr.Passed = tr.AgentExit == 0
	}

	tr.DurationMs = time.Since(t0).Milliseconds()
	if stat, err := gitOut(wt, "diff", "--stat"); err == nil {
		tr.DiffStat = stat
	}
	if files, err := gitOut(wt, "diff", "--name-only"); err == nil && files != "" {
		tr.ChangedFiles = strings.Split(files, "\n")
	}
	if st, err := store.Open(memHome); err == nil {
		_ = st.DB.QueryRow(`SELECT COUNT(*) FROM telemetry WHERE event_type = 'mem_show'`).Scan(&tr.MemShowCalls)
		_ = st.Close()
	}
	return tr
}

func expandTemplateArgs(tpl string, vars map[string]string) []string {
	raw := splitArgs(tpl)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		for k, v := range vars {
			tok = strings.ReplaceAll(tok, k, v)
		}
		out = append(out, tok)
	}
	return out
}

// splitArgs splits a command string into argv tokens respecting single and double quotes, without invoking a shell.
func splitArgs(s string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	inTok := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inTok = true
		case r == ' ' || r == '\t' || r == '\n':
			if inTok {
				args = append(args, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if inTok {
		args = append(args, cur.String())
	}
	return args
}

func addDetachedWorktree(repoDir, dst, sha string) error {
	cmd := exec.Command("git", "-C", repoDir, "worktree", "add", "--detach", dst, sha)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add %s: %w (%s)", sha, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyDirFiles(srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dstDir, e.Name()), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func repoNameFromDir(dir string) (string, error) {
	top, err := gitOut(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not a git repo (%s): %w", dir, err)
	}
	return filepath.Base(top), nil
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

func normalizeTS(ts string) string {
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ts
}
