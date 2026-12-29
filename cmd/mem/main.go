package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/embed"
	"github.com/bry-guy/mem/internal/eval"
	"github.com/bry-guy/mem/internal/herdr"
	"github.com/bry-guy/mem/internal/ingest"
	"github.com/bry-guy/mem/internal/judge"
	"github.com/bry-guy/mem/internal/manifest"
	"github.com/bry-guy/mem/internal/replay"
	"github.com/bry-guy/mem/internal/search"
	"github.com/bry-guy/mem/internal/stats"
	"github.com/bry-guy/mem/internal/store"
	"github.com/bry-guy/mem/internal/ui"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "mem: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, _ io.Writer) error {
	// Allow leading global --home / --json flags before subcommand.
	var globalHome string
	var globalJSON bool
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--json":
			globalJSON = true
			args = args[1:]
		case args[0] == "--home" && len(args) > 1:
			globalHome = args[1]
			args = args[2:]
		case strings.HasPrefix(args[0], "--home="):
			globalHome = strings.TrimPrefix(args[0], "--home=")
			args = args[1:]
		case args[0] == "-h" || args[0] == "--help":
			printUsage(stdout)
			return nil
		default:
			return fmt.Errorf("unknown global flag %q", args[0])
		}
	}

	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	case "ingest":
		return cmdIngest(rest, globalHome, globalJSON, stdout)
	case "refresh":
		return cmdRefresh(rest, globalHome, stdout)
	case "brief":
		return cmdBrief(rest, globalHome, globalJSON, stdout)
	case "search":
		return cmdSearch(rest, globalHome, globalJSON, stdout)
	case "radar":
		return cmdRadar(rest, globalHome, globalJSON, stdout)
	case "show":
		return cmdShow(rest, globalHome, globalJSON, stdout)
	case "report":
		return cmdReport(rest, globalHome, globalJSON, stdin, stdout)
	case "stats":
		return cmdStats(rest, globalHome, globalJSON, stdout)
	case "judge":
		return cmdJudge(rest, globalHome, globalJSON, stdout, false)
	case "embed":
		return cmdEmbed(rest, globalHome, globalJSON, stdout)
	case "eval":
		return cmdEval(rest, globalHome, globalJSON, stdin, stdout)
	case "replay":
		return cmdReplay(rest, globalHome, globalJSON, stdout)
	case "ui":
		return cmdUI(rest, globalHome)
	case "sync":
		return cmdSync(rest, globalHome, globalJSON, stdout)
	case "rebuild":
		return cmdRebuild(rest, globalHome, globalJSON, stdout)
	default:
		return fmt.Errorf("unknown command %q (run `mem help`)", sub)
	}
}

func openStore(homeOverride string) (*config.Config, *store.Store, error) {
	cfg, err := config.Load(homeOverride)
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(cfg.HomeDir)
	if err != nil {
		return nil, nil, err
	}
	return cfg, st, nil
}

// hiddenRepos returns the private repos that the current directory is not part of.
func hiddenRepos(cfg *config.Config) []string {
	if len(cfg.PrivateRepos) == 0 {
		return nil
	}
	here := ""
	if wd, err := os.Getwd(); err == nil {
		here = ingest.RepoOf(wd)
	}
	var out []string
	for _, r := range cfg.PrivateRepos {
		if r != here {
			out = append(out, r)
		}
	}
	return out
}

func checkVisible(cfg *config.Config, repo string) error {
	if slices.Contains(hiddenRepos(cfg), repo) {
		return fmt.Errorf("%s is a private repo: its history can only be read from inside it", repo)
	}
	return nil
}

func cmdIngest(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	file := fs.String("file", "", "single JSONL transcript file")
	piDir := fs.String("pi-dir", "", "override Pi sessions dir")
	claudeDir := fs.String("claude-dir", "", "override Claude projects dir")
	repoDir := fs.String("repo-dir", "", "comma-separated extra git repo dirs to snapshot")
	noGit := fs.Bool("no-git", false, "skip git main/demo merge snapshot")
	force := fs.Bool("force", false, "re-ingest even unchanged files")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	opts := ingest.Options{
		PiDir:     cfg.PiDir,
		ClaudeDir: cfg.ClaudeDir,
		Single:    *file,
		NoGit:     *noGit,
		Force:     *force,
	}
	if *piDir != "" {
		opts.PiDir = *piDir
	}
	if *claudeDir != "" {
		opts.ClaudeDir = *claudeDir
	}
	if *repoDir != "" {
		opts.RepoDirs = splitCSV(*repoDir)
	}

	res, err := ingest.Run(st, opts)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, res)
	}
	fmt.Fprintf(out, "Ingested %d sessions (%d turns), skipped %d unchanged, synced %d git merges across %d repos.\n",
		res.SessionsIngested, res.TurnsIngested, res.SessionsSkipped, res.GitMergesSynced, len(res.ReposDiscovered))
	if len(res.Errors) > 0 {
		fmt.Fprintf(out, "Warnings (%d): %s\n", len(res.Errors), res.Errors[0])
	}
	return nil
}

func cmdBrief(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	active := fs.Bool("active", false, "list recent/active sessions")
	repo := fs.String("repo", "", "filter by repo")
	schema := fs.String("schema", "", "pin judgment schema version (e.g. 2.0.0, 1.0.0); empty = auto")
	limit := fs.Int("limit", 15, "max sessions")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	pullForRead(cfg, st)

	sessionID := ""
	if !*active && fs.NArg() > 0 {
		sessionID = fs.Arg(0)
		if sess, err := st.GetSession(sessionID); err != nil {
			return err
		} else if sess != nil {
			if err := checkVisible(cfg, sess.Repo); err != nil {
				return err
			}
		}
	}
	if err := checkVisible(cfg, *repo); err != nil {
		return err
	}
	schemaSel := *schema
	if schemaSel == "" {
		schemaSel = cfg.Judge.Schema
	}

	brief, err := manifest.BuildBriefWithOptions(st, manifest.BriefOptions{
		SessionID:       sessionID,
		Repo:            *repo,
		HiddenRepos:     hiddenRepos(cfg),
		Limit:           *limit,
		Schema:          schemaSel,
		PreferredSchema: judge.SchemaHash(),
		ThresholdFor:    cfg.Judge.ThresholdFor,
	})
	if err != nil {
		return err
	}
	_ = st.RecordTelemetry(store.TelemetryEvent{
		EventType: "mem_brief",
		Repo:      *repo,
		SessionID: sessionID,
		ValueNum:  float64(len(brief.KeyTurns)),
		Meta:      map[string]any{"active": *active || sessionID == ""},
	})
	if *asJSON {
		return writeJSON(out, brief)
	}

	if sessionID == "" {
		if len(brief.RecentSessions) == 0 {
			fmt.Fprintln(out, "No sessions found. Run `mem ingest` first.")
			return nil
		}
		for _, r := range brief.RecentSessions {
			goal := r.Goal
			if goal == "" {
				goal = "(no manifest)"
			}
			fmt.Fprintf(out, "%-12s %-18s %-16s %-16s %s\n", short(r.SessionID, 12), r.Status, r.Repo, r.Branch, goal)
		}
		return nil
	}

	if brief.Session != nil {
		fmt.Fprintf(out, "Session: %s  repo=%s branch=%s harness=%s\n", brief.Session.SessionID, brief.Session.Repo, brief.Session.Branch, brief.Session.Harness)
	}
	if brief.Manifest != nil {
		mf := brief.Manifest
		fmt.Fprintf(out, "Manifest rev:%d [%s] — %s\n", mf.Revision, manifest.FormatHerdrToken(mf), mf.Contract.Goal)
		if mf.Contract.Summary != "" {
			fmt.Fprintf(out, "  Summary:     %s\n", mf.Contract.Summary)
		}
		if w := mf.Contract.WaitingText(); w != "" {
			fmt.Fprintf(out, "  Waiting On:  %s\n", w)
		}
		if len(mf.Contract.ScopeIn) > 0 {
			fmt.Fprintf(out, "  Scope In:    %s\n", strings.Join(mf.Contract.ScopeIn, "; "))
		}
		if len(mf.Contract.ScopeOut) > 0 {
			fmt.Fprintf(out, "  Scope Out:   %s\n", strings.Join(mf.Contract.ScopeOut, "; "))
		}
		if decs := mf.Contract.AllDecisions(); len(decs) > 0 {
			fmt.Fprintf(out, "  Decisions:   %s\n", strings.Join(decs, "; "))
		}
		if len(mf.Contract.Assumptions) > 0 {
			fmt.Fprintf(out, "  Assumptions: %s\n", strings.Join(mf.Contract.Assumptions, "; "))
		}
		if len(mf.Contract.EvidencePaths) > 0 {
			fmt.Fprintf(out, "  Evidence:    %s\n", strings.Join(mf.Contract.EvidencePaths, ", "))
		}
		if mf.Anchors.HeadSHA != "" || len(mf.Anchors.TouchedFiles) > 0 {
			fmt.Fprintf(out, "  Anchors:     %s..%s files=%d shared=%d\n", mf.Anchors.BaseSHA, mf.Anchors.HeadSHA, len(mf.Anchors.TouchedFiles), len(mf.Anchors.SharedSurfaces))
		}
	}
	if len(brief.KeyTurns) > 0 {
		fmt.Fprintln(out, "Key Turns:")
		for _, k := range brief.KeyTurns {
			sig := ""
			if len(k.Signals) > 0 {
				sig = " [" + strings.Join(k.Signals, ",") + "]"
			}
			fmt.Fprintf(out, "  %s #%d (%s)%s %s\n", k.TurnID, k.Seq, k.Role, sig, k.Snippet)
		}
	}
	return nil
}

func cmdSearch(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	repo := fs.String("repo", "", "filter by repo")
	file := fs.String("file", "", "filter/boost by touched file path substring")
	sessionID := fs.String("session", os.Getenv("MEM_SESSION_ID"), "calling session ID for telemetry")
	modeStr := fs.String("mode", string(search.ModeFull), "search mode: fts | fts+vec | fts+vec+judge")
	schema := fs.String("schema", "", "pin judgment schema version (e.g. 2.0.0, 1.0.0); empty = auto")
	limit := fs.Int("limit", 10, "max hits")
	minScore := fs.Float64("min-score", 0, "minimum RRF score threshold")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" && *file == "" {
		return fmt.Errorf("usage: mem search QUERY [--repo R] [--file P]")
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := checkVisible(cfg, *repo); err != nil {
		return err
	}
	pullForRead(cfg, st)

	var emb embed.Embedder
	if st.HasVecTable() && *modeStr != string(search.ModeFTS) {
		emb = embed.NewFromConfig(cfg.Embedder)
	}
	schemaSel := *schema
	if schemaSel == "" {
		schemaSel = cfg.Judge.Schema
	}

	start := time.Now()
	hits, err := search.Run(context.Background(), st, search.Options{
		Query:           query,
		Repo:            *repo,
		HiddenRepos:     hiddenRepos(cfg),
		File:            *file,
		Mode:            search.Mode(*modeStr),
		Limit:           *limit,
		MinScore:        *minScore,
		MaxVecDist:      cfg.Radar.MaxVecDistance,
		Embedder:        emb,
		JudgeSchema:     schemaSel,
		PreferredSchema: judge.SchemaHash(),
		ThresholdFor:    cfg.Judge.ThresholdFor,
	})
	if err != nil {
		return err
	}
	_ = st.RecordTelemetry(store.TelemetryEvent{
		EventType: "mem_search",
		Repo:      *repo,
		SessionID: *sessionID,
		ValueNum:  float64(len(hits)),
		Meta:      map[string]any{"mode": *modeStr, "duration_ms": time.Since(start).Milliseconds()},
	})
	if *asJSON {
		if hits == nil {
			hits = []search.Hit{}
		}
		return writeJSON(out, hits)
	}
	if len(hits) == 0 {
		fmt.Fprintln(out, "No matches.")
		return nil
	}
	for _, h := range hits {
		sup := ""
		if h.Superseded {
			sup = fmt.Sprintf(" [SUPERSEDED by %s]", h.SupersededBy)
		}
		sig := ""
		if len(h.Signals) > 0 {
			sig = " {" + strings.Join(h.Signals, ",") + "}"
		}
		fmt.Fprintf(out, "%.4f  %-22s %-12s #%d (%s)%s%s\n        %s\n",
			h.Score, h.TurnID, h.Repo, h.Seq, h.Role, sup, sig, h.Snippet)
	}
	return nil
}

// cmdRadar implements Phase 3 before_agent_start auto-radar: returns 3-5 one-line pointers (~120 tokens)
// ONLY when scores clear the abstention threshold.
func cmdRadar(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("radar", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	repo := fs.String("repo", "", "filter by repo")
	file := fs.String("file", "", "optional active file")
	excludeSession := fs.String("exclude-session", "", "exclude turns from this session ID (e.g. active session)")
	limit := fs.Int("limit", 0, "max pointers (default from config: 5)")
	schema := fs.String("schema", "", "pin judgment schema version (e.g. 2.0.0, 1.0.0); empty = auto")
	threshold := fs.Float64("threshold", -1, "abstention score threshold")
	timeout := fs.Duration("timeout", 0, "optional wall-clock timeout (e.g. 250ms)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" {
		return nil
	}

	ctx := context.Background()
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	if !cfg.Radar.Enabled {
		return nil
	}

	lim := cfg.Radar.Limit
	if *limit > 0 {
		lim = *limit
	}
	thresh := cfg.Radar.Threshold
	if *threshold >= 0 {
		thresh = *threshold
	}

	var emb embed.Embedder
	if st.HasVecTable() {
		emb = embed.NewFromConfig(cfg.Embedder)
	}
	schemaSel := *schema
	if schemaSel == "" {
		schemaSel = cfg.Judge.Schema
	}
	start := time.Now()
	hits, err := search.Run(ctx, st, search.Options{
		Query:           query,
		Repo:            *repo,
		HiddenRepos:     hiddenRepos(cfg),
		File:            *file,
		ExcludeSession:  *excludeSession,
		Mode:            search.ModeFull,
		Limit:           lim,
		MinScore:        thresh,
		MaxVecDist:      cfg.Radar.MaxVecDistance,
		Embedder:        emb,
		EmbedTimeout:    time.Duration(cfg.Radar.EmbedTimeoutMS) * time.Millisecond,
		JudgeSchema:     schemaSel,
		PreferredSchema: judge.SchemaHash(),
		ThresholdFor:    cfg.Judge.ThresholdFor,
	})
	if err != nil {
		return err
	}
	evType := "radar_abstain"
	if len(hits) > 0 {
		evType = "radar_hit"
	}
	_ = st.RecordTelemetry(store.TelemetryEvent{
		EventType: evType,
		Repo:      *repo,
		SessionID: *excludeSession,
		ValueNum:  float64(len(hits)),
		Meta:      map[string]any{"duration_ms": time.Since(start).Milliseconds(), "threshold": thresh},
	})
	if *asJSON {
		if hits == nil {
			hits = []search.Hit{}
		}
		return writeJSON(out, hits)
	}
	for _, h := range hits {
		tag := ""
		if h.Superseded {
			tag = " (superseded)"
		}
		fmt.Fprintf(out, "- [%s] %s%s: %s\n", h.TurnID, h.Repo, tag, short(h.Snippet, 95))
	}
	return nil
}

func cmdShow(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	window := fs.Int("window", 0, "surrounding turns before/after")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: mem show TURN_ID [--window N]")
	}
	turnID := fs.Arg(0)

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	t, err := st.GetTurn(turnID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("turn not found: %s", turnID)
	}
	if err := checkVisible(cfg, t.Repo); err != nil {
		return err
	}

	// Log every mem show hydration call to telemetry (Checkpoint v4 context-hygiene alarm).
	_ = st.RecordTelemetry(store.TelemetryEvent{
		EventType: "mem_show",
		Repo:      t.Repo,
		SessionID: t.SessionID,
		TurnID:    t.TurnID,
		ValueNum:  1,
		Meta:      map[string]any{"window": *window},
	})

	turns, err := st.GetTurnsWindow(t.SessionID, t.Seq, *window)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, turns)
	}
	for _, item := range turns {
		marker := " "
		if item.TurnID == t.TurnID {
			marker = ">"
		}
		fmt.Fprintf(out, "%s === %s  seq:%d  role:%s  ts:%s ===\n%s\n\n",
			marker, item.TurnID, item.Seq, item.Role, item.Timestamp, item.Text)
	}
	return nil
}

func cmdReport(args []string, globalHome string, globalJSON bool, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	sessionID := fs.String("session", os.Getenv("MEM_SESSION_ID"), "session ID")
	status := fs.String("status", "DONE", "status: DONE|DONE_ASSUMPTIONS|PARTIAL|PARKED|STOPPED|NEEDS_YOU|ACTIVE")
	goal := fs.String("goal", "", "goal statement")
	summary := fs.String("summary", "", "terse summary")
	scopeIn := fs.String("scope-in", "", "comma-separated scope_in items")
	scopeOut := fs.String("scope-out", "", "comma-separated scope_out items")
	ifaces := fs.String("interfaces", "", "comma-separated interfaces (UI/API/schemas)")
	decisions := fs.String("decisions", "", "comma-separated key decisions")
	assumptions := fs.String("assumptions", "", "comma-separated assumptions")
	evidence := fs.String("evidence", "", "comma-separated evidence_paths")
	waitingOn := fs.String("waiting-on", "", "what/who this session is waiting on (for NEEDS_YOU/PARKED)")
	question := fs.String("question", "", "legacy alias for --waiting-on")
	computeNotes := fs.String("compute-notes", "", "compute/resource notes")
	keySymbols := fs.String("key-symbols", "", "comma-separated key_symbols (agent anchor)")
	deadEnds := fs.String("dead-ends", "", "comma-separated dead_ends (agent anchor)")
	cwd := fs.String("cwd", "", "working directory for deterministic git anchors (defaults to cwd)")
	fromStdin := fs.Bool("stdin", false, "read full Manifest JSON payload from stdin")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	_, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	var mf store.Manifest
	if *fromStdin {
		raw, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &mf); err != nil {
			return fmt.Errorf("parse stdin manifest JSON: %w", err)
		}
	}

	if mf.SessionID == "" {
		mf.SessionID = *sessionID
	}
	if mf.SessionID == "" {
		// Fall back to most recently updated session if none passed.
		if list, _ := st.ListSessions("", 1); len(list) > 0 {
			mf.SessionID = list[0].SessionID
		} else {
			mf.SessionID = "manual"
		}
	}
	if mf.Status == "" {
		mf.Status = strings.ToUpper(*status)
	}
	if *goal != "" {
		mf.Contract.Goal = *goal
	}
	if *summary != "" {
		mf.Contract.Summary = *summary
	}
	if *scopeIn != "" {
		mf.Contract.ScopeIn = splitCSV(*scopeIn)
	}
	if *scopeOut != "" {
		mf.Contract.ScopeOut = splitCSV(*scopeOut)
	}
	if *ifaces != "" {
		mf.Contract.Interfaces = splitCSV(*ifaces)
	}
	if *decisions != "" {
		mf.Contract.Decisions = splitCSV(*decisions)
	}
	if *assumptions != "" {
		mf.Contract.Assumptions = splitCSV(*assumptions)
	}
	if *evidence != "" {
		mf.Contract.EvidencePaths = splitCSV(*evidence)
	}
	if *waitingOn != "" {
		mf.Contract.WaitingOn = *waitingOn
	} else if *question != "" {
		mf.Contract.WaitingOn = *question
	}
	if *computeNotes != "" {
		mf.Contract.ComputeNotes = *computeNotes
	}
	if *keySymbols != "" {
		mf.Anchors.KeySymbols = splitCSV(*keySymbols)
	}
	if *deadEnds != "" {
		mf.Anchors.DeadEnds = splitCSV(*deadEnds)
	}

	workDir := *cwd
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	repo, anchors := manifest.PopulateAnchors(workDir, mf.Anchors)
	mf.Anchors = anchors
	if mf.Repo == "" {
		mf.Repo = repo
	}
	if mf.Branch == "" {
		mf.Branch = anchors.Branch
	}

	saved, err := st.SaveManifest(mf, true)
	if err != nil {
		return err
	}
	_ = st.RecordTelemetry(store.TelemetryEvent{
		EventType: "mem_report",
		Repo:      saved.Repo,
		SessionID: saved.SessionID,
		ValueNum:  float64(saved.Revision),
		Meta:      map[string]any{"status": saved.Status},
	})

	// Best-effort Herdr passive sidebar token push when inside a Herdr pane.
	tok := manifest.FormatHerdrToken(&saved)
	_ = herdr.ReportMetadata("", tok, saved.Revision)

	if *asJSON {
		return writeJSON(out, saved)
	}
	fmt.Fprintf(out, "Recorded Manifest %s [%s] repo=%s branch=%s touched_files=%d\n",
		saved.ManifestID, tok, saved.Repo, saved.Branch, len(saved.Anchors.TouchedFiles))
	return nil
}

func cmdStats(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	since := fs.String("since", "", "lookback window (e.g. 30d, 4w, 2026-11-15; default 30d, or the end of the baseline with --compare)")
	until := fs.String("until", "", "end of the window (same formats as --since; default now)")
	repo := fs.String("repo", "", "filter by repo")
	exportPath := fs.String("export", "", "export baseline JSON snapshot to path")
	comparePath := fs.String("compare", "", "compare current stats against baseline JSON file")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	_, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	if *since == "" && *comparePath != "" {
		if _, *since, err = stats.ReadBaseline(*comparePath); err != nil {
			return err
		}
	}
	rep, err := stats.Compute(st, stats.Options{Since: *since, Until: *until, Repo: *repo})
	if err != nil {
		return err
	}
	if *exportPath != "" {
		if err := stats.ExportJSON(rep, *exportPath); err != nil {
			return err
		}
	}

	if *comparePath != "" {
		cmp, err := stats.Compare(st, rep, *comparePath)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, cmp)
		}
		fmt.Fprintf(out, "Baseline %.10s to %.10s -> current from %.10s (%d -> %d sessions, %d -> %d human turns):\n",
			cmp.BaselineSince, cmp.BaselineGeneratedAt, cmp.CurrentSince,
			cmp.Baseline.Sessions, cmp.Current.Sessions, cmp.Baseline.HumanTurns, cmp.Current.HumanTurns)
		fmt.Fprintf(out, "  Merges / human turn:       %.3f -> %.3f (%+.3f)\n", cmp.Baseline.MergesPerHumanTurn, cmp.Current.MergesPerHumanTurn, cmp.DeltaMergesPerHumanTurn)
		fmt.Fprintf(out, "  Agent turns / human turn:  %.2f -> %.2f (%+.2f)\n", cmp.Baseline.AgentTurnsPerHumanTurn, cmp.Current.AgentTurnsPerHumanTurn, cmp.DeltaAgentTurnsPerHumanTurn)
		fmt.Fprintf(out, "  Mid-flight / session:      %.3f -> %.3f (%+.3f)\n", cmp.Baseline.MidFlightInterventionRate, cmp.Current.MidFlightInterventionRate, cmp.DeltaMidFlightInterventionRate)
		fmt.Fprintf(out, "  Warmup tokens / session:   %.1f -> %.1f (%+.1f)\n", cmp.Baseline.WarmupTokensPerSession, cmp.Current.WarmupTokensPerSession, cmp.DeltaWarmupTokensPerSession)
		fmt.Fprintf(out, "  Triage latency (sec avg):  %.2f -> %.2f (%+.2f)\n", cmp.Baseline.TriageLatencySecAvg, cmp.Current.TriageLatencySecAvg, cmp.DeltaTriageLatencySecAvg)
		fmt.Fprintf(out, "  Hydration rate (mem show): %.4f -> %.4f (%+.4f)\n", cmp.Baseline.HydrationRate, cmp.Current.HydrationRate, cmp.DeltaHydrationRate)
		return nil
	}

	if *asJSON {
		return writeJSON(out, rep)
	}

	o := rep.Overall
	fmt.Fprintf(out, "mem stats (since %s):\n", rep.Since)
	fmt.Fprintf(out, "  Sessions: %d | Human turns: %d (boundary:%d mid-flight:%d redirects:%d) | Agent turns: %d | Delegated: %d sessions, %d agent turns\n",
		o.Sessions, o.HumanTurns, o.BoundaryHumanTurns, o.MidFlightHumanTurns, o.RedirectTurns, o.AgentTurns, o.DelegatedSessions, o.DelegatedAgentTurns)
	fmt.Fprintf(out, "  Leverage: %.3f main merges/human turn | %.2f agent turns/human turn | main:%d demo:%d (yield:%.2f)\n",
		o.MergesPerHumanTurn, o.AgentTurnsPerHumanTurn, o.MainMerges, o.DemoMerges, o.DemoToShipYield)
	fmt.Fprintf(out, "  Posture:  mid-flight/session=%.2f | warmup tokens/session=%.1f | triage=%.1fs (%d) | mem_show rate=%.4f (%d)\n",
		o.MidFlightInterventionRate, o.WarmupTokensPerSession, o.TriageLatencySecAvg, o.TriageEvents, o.HydrationRate, o.MemShowCalls)

	if len(rep.ByRepo) > 0 {
		fmt.Fprintln(out, "\nBy Repo:")
		fmt.Fprintf(out, "  %-24s %4s %6s %6s %5s %5s %7s %8s\n", "REPO", "SESS", "HUMAN", "AGENT", "MAIN", "DEMO", "A/H", "WARMUP")
		for _, r := range rep.ByRepo {
			fmt.Fprintf(out, "  %-24s %4d %6d %6d %5d %5d %7.2f %8.1f\n",
				short(r.Key, 24), r.Sessions, r.HumanTurns, r.AgentTurns, r.MainMerges, r.DemoMerges, r.AgentTurnsPerHumanTurn, r.WarmupTokensPerSession)
		}
	}
	if len(rep.ByWeek) > 0 {
		fmt.Fprintln(out, "\nBy Week:")
		fmt.Fprintf(out, "  %-10s %4s %6s %6s %5s %5s %7s %8s\n", "WEEK", "SESS", "HUMAN", "AGENT", "MAIN", "DEMO", "A/H", "MID/S")
		for _, w := range rep.ByWeek {
			fmt.Fprintf(out, "  %-10s %4d %6d %6d %5d %5d %7.2f %8.2f\n",
				w.Key, w.Sessions, w.HumanTurns, w.AgentTurns, w.MainMerges, w.DemoMerges, w.AgentTurnsPerHumanTurn, w.MidFlightInterventionRate)
		}
	}
	if *exportPath != "" {
		fmt.Fprintf(out, "\nExported baseline snapshot to %s\n", *exportPath)
	}
	return nil
}

func applyJudgeOverride(cfg *config.JudgeConfig, provider, model string) {
	if provider != "" {
		cfg.Provider = provider
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "decisions", "openrouter-decisions", "mammoth", "jev":
			cfg.BaseURL = config.OpenRouterDecisionsBaseURL
			if cfg.APIKey == "" {
				cfg.APIKey = os.Getenv("OPENROUTER_API_KEY")
			}
			if model == "" {
				if strings.EqualFold(provider, "jev") {
					cfg.Model = "typesafe/jev-1.14"
				} else {
					cfg.Model = "baseten/mammoth-1"
				}
			}
		case "gemini-decisions", "gemini-decision":
			cfg.BaseURL = config.GeminiDecisionsBaseURL
			cfg.APIKey = os.Getenv("GEMINI_API_KEY")
			if model == "" {
				cfg.Model = "gemini-decision-2"
			}
		case "gemini":
			cfg.BaseURL = config.GeminiOpenAIBaseURL
			cfg.APIKey = os.Getenv("GEMINI_API_KEY")
			if model == "" {
				cfg.Model = "gemini-3.5-flash-lite"
			}
		}
	}
	if model != "" {
		cfg.Model = model
	}
}

func cmdJudge(args []string, globalHome string, globalJSON bool, out io.Writer, auto bool) error {
	fs := flag.NewFlagSet("judge", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	sessionID := fs.String("session", "", "judge only one session")
	turnID := fs.String("turn", "", "judge only one turn")
	since := fs.String("since", "", "lookback window (e.g. 30d)")
	limit := fs.Int("limit", 0, "max turns to judge")
	force := fs.Bool("force", false, "re-judge already judged turns")
	proseOnly := fs.Bool("prose-only", true, "skip empty-prose tool-call hops with exit code 0 (saves ~75% judge calls)")
	concurrency := fs.Int("concurrency", 4, "parallel judge worker requests")
	provider := fs.String("provider", "", "override judge provider (decisions|gemini-decisions|mammoth|jev|openai|gemini|heuristic)")
	model := fs.String("model", "", "override judge model")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	applyJudgeOverride(&cfg.Judge, *provider, *model)

	sinceISO := ""
	if *since != "" {
		t, err := stats.ParseSince(*since)
		if err != nil {
			return err
		}
		sinceISO = t.Format("2006-01-02T15:04:05Z")
	}

	opts := judge.RunOptions{
		SessionID:   *sessionID,
		TurnID:      *turnID,
		SinceISO:    sinceISO,
		Limit:       *limit,
		Force:       *force,
		ProseOnly:   *proseOnly,
		Concurrency: *concurrency,
	}
	if auto {
		opts.AutoScope = judge.AutoScope(cfg.Judge)
	}
	var res *judge.RunResult
	locked, err := withRefreshLock(filepath.Join(st.HomeDir, "judge.lock"), false, func(_ *os.File) error {
		var runErr error
		res, runErr = judge.RunOverStore(context.Background(), st, judge.NewFromConfig(cfg.Judge), opts)
		return runErr
	})
	if err != nil {
		return err
	}
	if !locked {
		if auto {
			return nil
		}
		return fmt.Errorf("another judge pass is running; retry when it finishes")
	}
	if *asJSON {
		return writeJSON(out, res)
	}
	fmt.Fprintf(out, "Judged %d turns (skipped %d) with model=%s schema=%s\n", res.TurnsJudged, res.TurnsSkipped, res.Model, res.SchemaHash)
	return nil
}

func cmdEmbed(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("embed", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	sessionID := fs.String("session", "", "embed only one session")
	since := fs.String("since", "", "lookback window (e.g. 30d)")
	batch := fs.Int("batch", 32, "batch size")
	provider := fs.String("provider", "", "override embedder provider (openai|gemini|local-hash)")
	model := fs.String("model", "", "override embedder model")
	prune := fs.Bool("prune", false, "delete vec_cache entries for models other than the active model and VACUUM")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	if *provider != "" {
		cfg.Embedder.Provider = *provider
	}
	if *model != "" {
		cfg.Embedder.Model = *model
	}

	if *prune {
		removed, err := st.PruneVecCache(cfg.Embedder.Model)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, map[string]any{"kept_model": cfg.Embedder.Model, "pruned": removed})
		}
		fmt.Fprintf(out, "Pruned %d cached vectors from unused models (kept %s) and vacuumed mem.db\n", removed, cfg.Embedder.Model)
		return nil
	}

	sinceISO := ""
	if *since != "" {
		t, err := stats.ParseSince(*since)
		if err != nil {
			return err
		}
		sinceISO = t.Format("2006-01-02T15:04:05Z")
	}

	emb := embed.NewFromConfig(cfg.Embedder)
	res, err := embed.IndexTurns(context.Background(), st, emb, embed.IndexOptions{
		SessionID: *sessionID,
		SinceISO:  sinceISO,
		BatchSize: *batch,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, res)
	}
	fmt.Fprintf(out, "Embedded model=%s dims=%d: indexed=%d (cache_hits=%d computed=%d skipped=%d)\n",
		res.ModelID, res.Dims, res.Indexed, res.CacheHits, res.Computed, res.Skipped)
	return nil
}

func cmdEval(args []string, globalHome string, globalJSON bool, in io.Reader, out io.Writer) error {
	sub := "run"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}

	fs := flag.NewFlagSet("eval", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	label := fs.String("label", "", "label for this eval run (saved in eval_runs for `mem eval compare`)")
	noSave := fs.Bool("no-save", false, "do not persist this eval run to eval_runs")
	limit := fs.Int("limit", 150, "sample size for bootstrap / compare")
	top := fs.Int("top", 30, "top disagreements for bootstrap-turns")
	threshold := fs.Float64("threshold", -1, "abstention threshold (default from config radar.threshold)")
	judgeProv := fs.String("judge-provider", "", "override judge provider (decisions|gemini-decisions|openai|gemini|jev|heuristic)")
	judgeMod := fs.String("judge-model", "", "override judge model")
	embedProv := fs.String("embed-provider", "", "override embedder provider (openai|gemini|local-hash)")
	embedMod := fs.String("embed-model", "", "override embedder model")
	if err := parseFlags(fs, rest); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	applyJudgeOverride(&cfg.Judge, *judgeProv, *judgeMod)
	if *embedProv != "" {
		cfg.Embedder.Provider = *embedProv
		if *embedProv == "gemini" && cfg.Embedder.APIKey == "" {
			cfg.Embedder.APIKey = os.Getenv("GEMINI_API_KEY")
		}
	}
	if *embedMod != "" {
		cfg.Embedder.Model = *embedMod
	}

	switch sub {
	case "run":
		j := judge.NewFromConfig(cfg.Judge)
		emb := embed.NewFromConfig(cfg.Embedder)
		abstThresh := cfg.Radar.Threshold
		if *threshold >= 0 {
			abstThresh = *threshold
		}
		rep, err := eval.Run(context.Background(), st, j, emb, cfg.GoldenTurnsPath(), cfg.GoldenQueriesPath(), abstThresh)
		if err != nil {
			return err
		}
		rep.Label = *label
		if rep.Label == "" {
			rep.Label = fmt.Sprintf("%s + %s", rep.JudgeModel, rep.EmbedModel)
		}
		if !*noSave {
			_ = eval.SaveRunWithLog(st, cfg.EvalRunsPath(), rep)
		}
		if *asJSON {
			return writeJSON(out, rep)
		}
		fmt.Fprintf(out, "mem eval [%s] completed in %dms (turns_hash=%s queries_hash=%s)\n",
			rep.Label, rep.DurationMs, rep.GoldenTurnsHash, rep.GoldenQueriesHash)
		if rep.Judge != nil {
			fmt.Fprintf(out, "\nLayer 1 — Judge Calibration (%s, turns=%d, holdout=%d): Brier=%.4f (holdout=%.4f)\n",
				rep.Judge.Model, rep.Judge.TotalTurns, rep.Judge.HoldoutTurns, rep.Judge.OverallBrier, rep.Judge.HoldoutBrier)
			if len(rep.Judge.ByHarness) > 0 {
				var parts []string
				for h, b := range rep.Judge.ByHarness {
					parts = append(parts, fmt.Sprintf("%s=%.4f", h, b))
				}
				fmt.Fprintf(out, "  Cross-harness Brier: %s\n", strings.Join(parts, "  "))
			}
			for _, s := range rep.Judge.PerSignal {
				fmt.Fprintf(out, "  %-26s n=%-3d pos=%-3d brier=%.4f fnr@0.70=%.4f\n",
					s.SignalID, s.Count, s.Positives, s.BrierScore, s.FNRAt070)
			}
		} else {
			fmt.Fprintf(out, "\nLayer 1 — No golden turns yet (%s). Run `mem eval bootstrap-turns` or press `f` in `mem ui`.\n", cfg.GoldenTurnsPath())
		}
		if len(rep.Retrieval) > 0 {
			fmt.Fprintln(out, "\nLayer 2 — Retrieval & Supersession Ablation:")
			fmt.Fprintf(out, "  %-16s %8s %8s %10s %10s %7s %9s\n", "MODE", "REC@5", "MRR", "STALE-LEAK", "ABST-FPR", "TOK/Q", "P95(ms)")
			for _, m := range rep.Retrieval {
				fmt.Fprintf(out, "  %-16s %8.4f %8.4f %10.4f %10.4f %7.1f %9.2f\n",
					m.Mode, m.RecallAt5, m.MRR, m.StaleLeakRate, m.AbstentionFPR, m.AvgTokensInjected, m.P95LatencyMs)
			}
		} else {
			fmt.Fprintf(out, "\nLayer 2 — No golden queries yet (%s). Run `mem eval bootstrap-queries`.\n", cfg.GoldenQueriesPath())
		}
		return nil

	case "compare":
		runs, err := eval.LoadSavedRunsWithLog(st, cfg.EvalRunsPath(), *limit)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, runs)
		}
		if len(runs) == 0 {
			fmt.Fprintln(out, "No saved eval runs yet. Run `mem eval run --label <name>` across two setups first.")
			return nil
		}
		fmt.Fprintf(out, "%-16s %-14s %-22s %-18s %-18s %7s %7s %7s %7s %8s %8s %s\n",
			"DATE", "MACHINE", "LABEL", "JUDGE", "EMBED", "BRIER", "HOLD", "REC@5", "MRR", "STALE", "ABST", "DATA-HASH")
		refTurns, refQueries := runs[0].GoldenTurnsHash, runs[0].GoldenQueriesHash
		hashMismatch := false
		for _, r := range runs {
			brier, hold := 0.0, 0.0
			if r.Judge != nil {
				brier, hold = r.Judge.OverallBrier, r.Judge.HoldoutBrier
			}
			var full eval.ModeRetrievalReport
			for _, m := range r.Retrieval {
				if m.Mode == search.ModeFull {
					full = m
				}
			}
			if r.GoldenTurnsHash != refTurns || r.GoldenQueriesHash != refQueries {
				hashMismatch = true
			}
			dateStr := r.RanAt
			if ts, err := time.Parse(time.RFC3339, r.RanAt); err == nil {
				dateStr = ts.Local().Format("2006-01-02 15:04")
			}
			mach := r.Machine
			if mach == "" {
				mach = "-"
			}
			fmt.Fprintf(out, "%-16s %-14s %-22s %-18s %-18s %7.4f %7.4f %7.4f %7.4f %8.4f %8.4f %s/%s\n",
				dateStr, short(mach, 14), short(r.Label, 22), short(r.JudgeModel, 18), short(r.EmbedModel, 18),
				brier, hold, full.RecallAt5, full.MRR, full.StaleLeakRate, full.AbstentionFPR,
				short(r.GoldenTurnsHash, 6), short(r.GoldenQueriesHash, 6))
		}
		if hashMismatch {
			fmt.Fprintln(out, "\nWarning: DATA-HASH differs across some rows — golden_turns.jsonl or golden_queries.jsonl changed between runs. Re-run setups on the same frozen golden files for a strict apples-to-apples comparison.")
		}
		return nil

	case "bootstrap-turns":
		if cfg.Judge.TeacherURL == "" {
			return fmt.Errorf("set MEM_TEACHER_URL + MEM_TEACHER_MODEL (and optional MEM_TEACHER_API_KEY) for frontier-vs-local disagreement sampling")
		}
		localJ := judge.NewFromConfig(cfg.Judge)
		teacherJ := &judge.OpenAIJudge{
			BaseURL: strings.TrimRight(cfg.Judge.TeacherURL, "/"),
			Model:   cfg.Judge.TeacherMod,
			APIKey:  cfg.Judge.TeacherKey,
		}
		cands, err := eval.FindDisagreements(context.Background(), st, localJ, teacherJ, *limit, *top, hiddenRepos(cfg)...)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, cands)
		}
		reader := bufio.NewReader(in)
		saved := 0
		for i, c := range cands {
			fmt.Fprintf(out, "\n[%d/%d] %s (%s) max_delta=%.2f on %s (local=%.2f teacher=%.2f)\n  %s\n",
				i+1, len(cands), c.Turn.TurnID, c.Turn.Role, c.MaxDelta, c.TopSignal,
				c.LocalScores[c.TopSignal], c.TeacherScores[c.TopSignal], short(c.Turn.ProseText, 240))
			fmt.Fprintf(out, "Adjudicate %s? [1=true / 0=false / s=skip / q=quit]: ", c.TopSignal)
			line, _ := reader.ReadString('\n')
			ans := strings.TrimSpace(strings.ToLower(line))
			if ans == "q" {
				break
			}
			if ans != "0" && ans != "1" {
				continue
			}
			v, _ := strconv.Atoi(ans)
			gt := eval.GoldenTurn{
				TurnID:    c.Turn.TurnID,
				SessionID: c.Turn.SessionID,
				Role:      c.Turn.Role,
				Text:      c.Turn.ProseText,
				Labels:    map[string]int{c.TopSignal: v},
				Holdout:   saved%2 == 1, // 50/50 locked holdout split
			}
			if err := eval.AppendGoldenTurn(cfg.GoldenTurnsPath(), gt); err != nil {
				return err
			}
			saved++
		}
		fmt.Fprintf(out, "Saved %d adjudicated turns to %s\n", saved, cfg.GoldenTurnsPath())
		return nil

	case "bootstrap-queries":
		cands, err := eval.MineCandidateQueries(st, *top, hiddenRepos(cfg)...)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, cands)
		}
		reader := bufio.NewReader(in)
		kept := 0
		for i, q := range cands {
			fmt.Fprintf(out, "\n[%d/%d] bucket=%s repo=%s\n  query:    %s\n  expected: %v  stale: %s\nKeep? [y/n/q]: ",
				i+1, len(cands), q.Bucket, q.Repo, q.Query, q.ExpectedTurnIDs, q.ForbiddenStaleTurnID)
			line, _ := reader.ReadString('\n')
			ans := strings.TrimSpace(strings.ToLower(line))
			if ans == "q" {
				break
			}
			if ans == "y" {
				if err := eval.AppendGoldenQuery(cfg.GoldenQueriesPath(), q); err != nil {
					return err
				}
				kept++
			}
		}
		fmt.Fprintf(out, "Saved %d queries to %s\n", kept, cfg.GoldenQueriesPath())
		return nil

	default:
		return fmt.Errorf("unknown eval subcommand %q (use: run | compare | bootstrap-turns | bootstrap-queries)", sub)
	}
}

func cmdReplay(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}

	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	repoDir := fs.String("repo-dir", ".", "path to git repository")
	commit := fs.String("commit", "", "target commit SHA on main to replay from its parent commit^")
	sessionID := fs.String("session", "", "optional session ID to extract Turn 1 prompt from")
	prompt := fs.String("prompt", "", "override Turn 1 kickoff prompt")
	agentCmd := fs.String("agent-cmd", "", "agent command template (e.g. \"pi -p {prompt}\")")
	verifyCmd := fs.String("verify-cmd", "", "verification command run inside worktree (e.g. \"mise run test\")")
	trials := fs.Int("trials", 1, "trials per condition (pass^k)")
	dryRun := fs.Bool("dry-run", false, "prepare pinned worktree and seeded mem.db without running agent")
	keep := fs.Bool("keep", false, "keep temporary replay worktrees after finishing")
	limit := fs.Int("limit", 15, "max candidate commits for `mem replay list`")
	perStratum := fs.Int("per-stratum", 20, "max cases per stratum for `mem replay triage`")
	seed := fs.Int64("seed", 42, "deterministic RNG seed for `mem replay triage`")
	repo := fs.String("repo", "", "filter repo for `mem replay triage`")
	since := fs.String("since", "", "filter cutoff window for `mem replay triage` (e.g. 30d, 2026-12-01)")
	rulesBaseline := fs.Bool("rules-baseline", false, "evaluate deterministic Arm-2 rules baseline in `mem replay triage`")
	seedMem := fs.Bool("seed-mem", true, "seed temporally isolated MEM_HOME per case when running --agent-cmd in `mem replay triage`")
	blindOut := fs.String("blind-out", "", "prefix path for A/B blind grading packet and 0600 reveal key")
	blindLimit := fs.Int("blind-limit", 20, "max pairs in blind preference packet")
	outPath := fs.String("out", "", "optional JSON report output path for `mem replay triage`")
	if err := parseFlags(fs, rest); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range []string{*repo, ingest.RepoOf(*repoDir)} {
		if err := checkVisible(cfg, r); err != nil {
			return err
		}
	}

	switch sub {
	case "list":
		cands, err := replay.ListCandidates(st, *repoDir, *limit)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, cands)
		}
		fmt.Fprintf(out, "%-12s %-20s %6s %-12s %s\n", "COMMIT", "DATE", "PRIOR", "SESSION", "SUBJECT / TURN-1")
		for _, c := range cands {
			fmt.Fprintf(out, "%-12s %-20s %6d %-12s %s\n", c.SHA, short(c.Timestamp, 20), c.PriorTurns, short(c.SessionID, 12), short(c.Subject, 72))
			if c.KickoffTurn1 != "" {
				fmt.Fprintf(out, "             Turn 1: %s\n", short(c.KickoffTurn1, 88))
			}
		}
		return nil

	case "run":
		rep, err := replay.Run(context.Background(), st, replay.RunOptions{
			HiddenRepos: hiddenRepos(cfg),
			RepoDir:     *repoDir,
			CommitSHA:   *commit,
			SessionID:   *sessionID,
			Prompt:      *prompt,
			AgentCmd:    *agentCmd,
			VerifyCmd:   *verifyCmd,
			EmbedModel:  cfg.Embedder.Model,
			Trials:      *trials,
			DryRun:      *dryRun,
			Keep:        *keep,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, rep)
		}
		fmt.Fprintf(out, "Replay %s@%s (pinned parent=%s, cutoff=%s)\n", rep.Repo, rep.CommitSHA, rep.ParentSHA, rep.CutoffTimestamp)
		fmt.Fprintf(out, "  Seeded Ledger (<cutoff): %d sessions, %d turns, %d judgments, %d cached vectors\n",
			rep.SeededSessions, rep.SeededTurns, rep.SeededJudgments, rep.SeededVectors)
		fmt.Fprintf(out, "  Prompt: %s\n", short(rep.Prompt, 120))
		if rep.DryRun {
			fmt.Fprintf(out, "  Dry-run workspace prepared at: %s\n", rep.WorkspaceDir)
			if len(rep.Results) > 0 {
				fmt.Fprintf(out, "    Worktree: %s\n    MEM_HOME: %s\n", rep.Results[0].Worktree, rep.Results[0].MemHome)
			}
			return nil
		}
		fmt.Fprintf(out, "  Pass rate (k=%d): amnesiac=%.2f  mem_seeded=%.2f\n", rep.TrialsPerMode, rep.AmnesiacPassRate, rep.SeededPassRate)
		for _, r := range rep.Results {
			fmt.Fprintf(out, "    %-10s trial=%d passed=%v agent_exit=%d mem_show=%d files=%d (%dms)\n",
				r.Condition, r.Trial, r.Passed, r.AgentExit, r.MemShowCalls, len(r.ChangedFiles), r.DurationMs)
		}
		return nil

	case "triage":
		rep, err := replay.RunTriage(context.Background(), st, replay.TriageOptions{
			HiddenRepos:   hiddenRepos(cfg),
			PerStratum:    *perStratum,
			Seed:          *seed,
			Repo:          *repo,
			Since:         *since,
			AgentCmd:      *agentCmd,
			RulesBaseline: *rulesBaseline,
			EmbedModel:    cfg.Embedder.Model,
			SeedMem:       *seedMem,
			BlindOut:      *blindOut,
			BlindLimit:    *blindLimit,
			DryRun:        *dryRun,
		})
		if err != nil {
			return err
		}
		if *outPath != "" {
			raw, err := json.MarshalIndent(rep, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(*outPath, append(raw, '\n'), 0o644); err != nil {
				return err
			}
		}
		if *asJSON {
			return writeJSON(out, rep)
		}
		fmt.Fprintf(out, "Triage Replay (evaluator=%s, seed=%d, sessions=%d, sampled=%d/%d/%d)\n",
			rep.Evaluator, rep.Seed, rep.UniqueSessions,
			rep.SampledCounts[replay.StratumNeedsInput],
			rep.SampledCounts[replay.StratumUnflagged],
			rep.SampledCounts[replay.StratumLaterRedirected])
		if rep.DryRun || rep.Metrics == nil {
			fmt.Fprintf(out, "  Dry-run sampled %d cases across 3 strata (pass --rules-baseline or --agent-cmd to score)\n", len(rep.Cases))
			return nil
		}
		m := rep.Metrics
		fmt.Fprintf(out, "  Escalation: precision=%.3f  recall=%.3f  f1=%.3f  redirect_catch_rate=%.3f\n",
			m.EscalationPrecision, m.EscalationRecall, m.EscalationF1, m.RedirectCatchRate)
		fmt.Fprintf(out, "  Errors:     false_negative_silent=%d (needs_input=%d, later_redirected=%d)  unnecessary_escalations=%d\n",
			m.FalseNegativeSilentErrors, m.FalseNegativeNeedsInput, m.FalseNegativeLaterRedirect, m.UnnecessaryEscalations)
		fmt.Fprintf(out, "  %-18s %5s %6s %6s %6s %5s\n", "STRATUM", "TOTAL", "AUTO", "ACT", "ESC", "ERR")
		for _, k := range []string{replay.StratumNeedsInput, replay.StratumUnflagged, replay.StratumLaterRedirected} {
			sc := m.ByStratum[k]
			fmt.Fprintf(out, "  %-18s %5d %6d %6d %6d %5d\n", k, sc.Total, sc.AutoHandle, sc.ActNotify, sc.Escalate, sc.Errors)
		}
		if rep.BlindPacketPath != "" {
			fmt.Fprintf(out, "  Blind packet (%d pairs): %s (key: %s)\n", rep.BlindPairs, rep.BlindPacketPath, rep.BlindKeyPath)
		}
		return nil

	default:
		return fmt.Errorf("unknown replay subcommand %q (use: list | run | triage)", sub)
	}
}

func cmdUI(args []string, globalHome string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	repo := fs.String("repo", "", "filter by repo")
	schema := fs.String("schema", "", "pin judgment schema version (e.g. 2.0.0, 1.0.0); empty = auto")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()
	pullForRead(cfg, st)
	schemaSel := *schema
	if schemaSel == "" {
		schemaSel = cfg.Judge.Schema
	}
	return ui.Run(st, ui.Options{
		Repo:            *repo,
		GoldenTurnsPath: cfg.GoldenTurnsPath(),
		Embedder:        embed.NewFromConfig(cfg.Embedder),
		Schema:          schemaSel,
		PreferredSchema: judge.SchemaHash(),
		ThresholdFor:    cfg.Judge.ThresholdFor,
	})
}

func cmdRebuild(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	fs := flag.NewFlagSet("rebuild", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	noGit := fs.Bool("no-git", false, "skip git merge refresh")
	if err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.ResetDerived(); err != nil {
		return err
	}
	ingRes, err := ingest.Run(st, ingest.Options{
		PiDir:     cfg.PiDir,
		ClaudeDir: cfg.ClaudeDir,
		NoGit:     *noGit,
		Force:     true,
	})
	if err != nil {
		return err
	}
	jCount, err := st.ReplayJudgmentsLog()
	if err != nil {
		return err
	}
	mCount, err := st.ReplayManifestsLog()
	if err != nil {
		return err
	}
	vCount, err := st.HydrateVecFromCache(cfg.Embedder.Model)
	if err != nil {
		return err
	}

	summary := map[string]any{
		"sessions_ingested":  ingRes.SessionsIngested,
		"turns_ingested":     ingRes.TurnsIngested,
		"judgments_replayed": jCount,
		"manifests_replayed": mCount,
		"vectors_hydrated":   vCount,
	}
	if *asJSON {
		return writeJSON(out, summary)
	}
	fmt.Fprintf(out, "Rebuilt mem.db (preserving vec_cache & telemetry): %d sessions, %d turns, %d judgments, %d manifests, %d cached vectors hydrated.\n",
		ingRes.SessionsIngested, ingRes.TurnsIngested, jCount, mCount, vCount)
	return nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func short(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "…"
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `mem — Human-on-the-loop Ledger, Manifest & Triage CLI (Checkpoint v4)

Usage:
  mem [--home DIR] [--json] <command> [flags]

Commands:
  ingest   Backfill/sync Pi & Claude Code JSONL transcripts + git main/demo merges
  refresh  Ingest one active transcript, then embed and optionally judge the session
  brief    Show current Manifest tip + top judgment turn coordinates (or --active list)
  search   Hybrid search (FTS5 BM25 + file overlap + sqlite-vec RRF + supersession)
  radar    Return 3-5 one-line turn pointers when score clears abstention threshold
  show     Hydrate verbatim turn + window (records mem_show telemetry)
  report   Append versioned Manifest revision (Contract + deterministic git Anchors)
  stats    Rolling Leverage Ratio, Mid-Flight Intervention Rate, Warmup Tax, Triage Latency
  judge    Score turns with pluggable external Judge (llama.cpp/OpenAI, Gemini, Jev, heuristic)
  embed    Compute prose-only embeddings into persistent vec_cache + sqlite-vec turns_vec
  eval     Run Layer 1/2 local CI (<30s), compare saved runs, or bootstrap golden sets
  replay   Layer 3 pinned historical commit replay (amnesiac vs temporally seeded mem.db)
  ui       Launch unified Herdr-ready Briefing & Judgment TUI
  sync     Share the Ledger with other machines through S3-compatible buckets (push, pull, status)
  rebuild  Rebuild mem.db from immutable logs while preserving vec_cache & telemetry
`)
}

// parseFlags parses fs from args, letting flags follow positional arguments (`mem search "query" --limit 5`, as the
// skill documents). flag.Parse alone stops at the first positional argument and leaves the flags after it in the query.
func parseFlags(fs *flag.FlagSet, args []string) error {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fs.Parse(append([]string{"--"}, pos...))
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}
