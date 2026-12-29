package ingest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

type Options struct {
	PiDir     string
	ClaudeDir string
	Single    string // optional single JSONL file path
	RepoDirs  []string
	NoGit     bool
	Force     bool
}

type Result struct {
	SessionsIngested int      `json:"sessions_ingested"`
	SessionsSkipped  int      `json:"sessions_skipped"`
	TurnsIngested    int      `json:"turns_ingested"`
	GitMergesSynced  int      `json:"git_merges_synced"`
	ReposDiscovered  []string `json:"repos_discovered"`
	Errors           []string `json:"errors,omitempty"`
}

type gitInfo struct {
	Repo     string
	Root     string
	Branch   string
	Worktree string
}

var reExitCode = regexp.MustCompile(`(?i)exit(?:ed with)? code[:\s]+(\d+)`)

// Run ingests Pi and Claude Code JSONL transcripts and snapshots git main/demo merges.
func Run(st *store.Store, opts Options) (*Result, error) {
	res := &Result{}
	gitCache := make(map[string]gitInfo)
	repoRoots := make(map[string]string) // rootDir -> repoName

	addRepoRoot := func(dir string) {
		if dir == "" {
			return
		}
		gi := resolveGit(dir, gitCache)
		if gi.Root != "" {
			repoRoots[gi.Root] = gi.Repo
		}
	}

	var files []struct {
		path    string
		harness string
	}

	if opts.Single != "" {
		harness := detectHarness(opts.Single)
		files = append(files, struct{ path, harness string }{opts.Single, harness})
	} else {
		if opts.PiDir != "" {
			matches, _ := filepath.Glob(filepath.Join(opts.PiDir, "*", "*.jsonl"))
			for _, p := range matches {
				files = append(files, struct{ path, harness string }{p, "pi"})
			}
		}
		if opts.ClaudeDir != "" {
			matches, _ := filepath.Glob(filepath.Join(opts.ClaudeDir, "*", "*.jsonl"))
			for _, p := range matches {
				files = append(files, struct{ path, harness string }{p, "claude"})
			}
		}
	}

	for _, f := range files {
		info, err := os.Stat(f.path)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("stat %s: %v", f.path, err))
			continue
		}
		if !opts.Force {
			unchanged, err := st.SessionUnchanged(f.path, info.ModTime().UnixNano(), info.Size())
			if err == nil && unchanged {
				res.SessionsSkipped++
				// Still record repo root for git merge sync if known
				if sess, _ := findSessionByPath(st, f.path); sess != nil && sess.Cwd != "" {
					addRepoRoot(sess.Cwd)
				}
				continue
			}
		}

		var sess store.Session
		var turns []store.Turn
		switch f.harness {
		case "pi":
			sess, turns, err = ParsePiFile(f.path, gitCache)
		case "claude":
			sess, turns, err = ParseClaudeFile(f.path, gitCache)
		default:
			err = fmt.Errorf("unknown harness for %s", f.path)
		}
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("parse %s: %v", f.path, err))
			continue
		}
		if len(turns) == 0 {
			res.SessionsSkipped++
			continue
		}
		sess.SourcePath = f.path
		sess.SourceMtime = info.ModTime().UnixNano()
		sess.SourceSize = info.Size()

		if err := st.UpsertSessionAndTurns(sess, turns); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("upsert %s: %v", f.path, err))
			continue
		}
		res.SessionsIngested++
		res.TurnsIngested += len(turns)
		if sess.Cwd != "" {
			addRepoRoot(sess.Cwd)
		}
	}

	for _, dir := range opts.RepoDirs {
		addRepoRoot(dir)
	}

	if !opts.NoGit {
		// Deduplicate by repo name so worktrees of the same repo don't duplicate git log runs.
		seenRepo := make(map[string]bool)
		for root, repoName := range repoRoots {
			if seenRepo[repoName] {
				continue
			}
			seenRepo[repoName] = true
			merges := CollectGitMerges(root, repoName)
			if len(merges) > 0 {
				if err := st.UpsertGitMerges(merges); err != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("git merges %s: %v", repoName, err))
				} else {
					res.GitMergesSynced += len(merges)
				}
			}
		}
	}

	for _, name := range repoRoots {
		res.ReposDiscovered = append(res.ReposDiscovered, name)
	}
	res.ReposDiscovered = dedupStrings(res.ReposDiscovered)
	sort.Strings(res.ReposDiscovered)
	return res, nil
}

func findSessionByPath(st *store.Store, path string) (*store.Session, error) {
	var id string
	if err := st.DB.QueryRow(`SELECT session_id FROM sessions WHERE source_path = ?`, path).Scan(&id); err != nil {
		return nil, err
	}
	return st.GetSession(id)
}

func detectHarness(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "pi"
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for i := 0; i < 5 && sc.Scan(); i++ {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m["type"] == "session" && m["version"] != nil {
			return "pi"
		}
		if _, ok := m["parentUuid"]; ok {
			return "claude"
		}
		if _, ok := m["sessionId"]; ok {
			return "claude"
		}
	}
	return "pi"
}

type piEntry struct {
	Type              string          `json:"type"`
	ID                string          `json:"id"`
	ParentID          *string         `json:"parentId"`
	Timestamp         string          `json:"timestamp"`
	Cwd               string          `json:"cwd"`
	Message           json.RawMessage `json:"message"`
	ParentSes         string          `json:"parentSessionId"`
	ParentSessionPath string          `json:"parentSession"`
}

type piMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolName  string          `json:"toolName"`
	IsError   bool            `json:"isError"`
	Details   json.RawMessage `json:"details"`
	Timestamp any             `json:"timestamp"`
}

// ParsePiFile parses a Pi JSONL session file, walking parentId from the active leaf to root
// so abandoned /tree branches are excluded.
func ParsePiFile(path string, gitCache map[string]gitInfo) (store.Session, []store.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return store.Session{}, nil, err
	}
	defer f.Close()

	var sess store.Session
	sess.Harness = "pi"
	byID := make(map[string]piEntry)
	var ordered []piEntry
	var lastLeafID string
	var parentSessionPath string

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 256*1024), 32*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e piEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.Type == "session" {
			if e.ID != "" {
				sess.SessionID = e.ID
			}
			if e.Cwd != "" {
				sess.Cwd = e.Cwd
			}
			if e.Timestamp != "" {
				sess.StartedAt = normalizeTS(e.Timestamp)
			}
			if e.ParentSes != "" {
				sess.ParentSessionID = e.ParentSes
			}
			if e.ParentSessionPath != "" {
				parentSessionPath = e.ParentSessionPath
			}
			continue
		}
		if e.ID != "" {
			byID[e.ID] = e
			lastLeafID = e.ID
		}
		ordered = append(ordered, e)
	}
	if err := sc.Err(); err != nil {
		return store.Session{}, nil, err
	}

	if sess.SessionID == "" {
		sess.SessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}

	// Reconstruct active branch by walking parentId from lastLeafID -> root.
	var active []piEntry
	if lastLeafID != "" {
		seen := make(map[string]bool)
		cur := lastLeafID
		for cur != "" && !seen[cur] {
			seen[cur] = true
			e, ok := byID[cur]
			if !ok {
				break
			}
			active = append(active, e)
			if e.ParentID == nil {
				break
			}
			cur = *e.ParentID
		}
		// Reverse to chronological root -> leaf order.
		for i, j := 0, len(active)-1; i < j; i, j = i+1, j-1 {
			active[i], active[j] = active[j], active[i]
		}
	} else {
		active = ordered
	}

	gi := resolveGit(sess.Cwd, gitCache)
	sess.Repo = gi.Repo
	sess.Branch = gi.Branch
	sess.Worktree = gi.Worktree

	// When a Pi session was forked from a parentSession JSONL, Pi copies the shared prefix
	// verbatim with the parent's entry IDs. Skip those inherited entries so turns aren't
	// stored, embedded, judged, and returned twice across parent and child sessions.
	var inheritedIDs map[string]bool
	if parentSessionPath != "" {
		parentID, ids := collectParentPiMessageIDs(parentSessionPath, 8)
		if sess.ParentSessionID == "" && parentID != "" {
			sess.ParentSessionID = parentID
		}
		inheritedIDs = ids
	}

	var turns []store.Turn
	seq := 0
	for _, e := range active {
		if e.Type != "message" || len(e.Message) == 0 {
			continue
		}
		if e.ID != "" && inheritedIDs[e.ID] {
			continue
		}
		var m piMessage
		if err := json.Unmarshal(e.Message, &m); err != nil {
			continue
		}
		ts := normalizeTS(e.Timestamp)
		if ts == "" {
			ts = sess.StartedAt
		}
		switch m.Role {
		case "user":
			text := extractContentText(m.Content)
			if strings.TrimSpace(text) == "" {
				continue
			}
			seq++
			pt := prose.Strip(text)
			turns = append(turns, store.Turn{
				TurnID:       makeTurnID(sess.SessionID, e.ID, seq),
				SessionID:    sess.SessionID,
				Seq:          seq,
				ParentTurnID: ptrVal(e.ParentID),
				Role:         "user",
				Timestamp:    ts,
				Text:         text,
				ProseText:    pt,
				ProseHash:    prose.Hash(pt),
				TouchedFiles: extractPathsFromText(text),
				Tools:        []store.ToolSummary{},
				TokenEst:     prose.EstimateTokens(text),
				Repo:         sess.Repo,
				Branch:       sess.Branch,
				Worktree:     sess.Worktree,
			})
		case "assistant":
			text, tools, files := extractAssistantBlocks(m.Content)
			if strings.TrimSpace(text) == "" && len(tools) == 0 {
				continue
			}
			seq++
			pt := prose.Strip(text)
			turns = append(turns, store.Turn{
				TurnID:       makeTurnID(sess.SessionID, e.ID, seq),
				SessionID:    sess.SessionID,
				Seq:          seq,
				ParentTurnID: ptrVal(e.ParentID),
				Role:         "assistant",
				Timestamp:    ts,
				Text:         text,
				ProseText:    pt,
				ProseHash:    prose.Hash(pt),
				TouchedFiles: dedupStrings(files),
				Tools:        tools,
				TokenEst:     prose.EstimateTokens(text),
				Repo:         sess.Repo,
				Branch:       sess.Branch,
				Worktree:     sess.Worktree,
			})
		case "toolResult":
			// Fold compact tool execution outcome into preceding assistant turn.
			if len(turns) == 0 {
				continue
			}
			last := &turns[len(turns)-1]
			if last.Role != "assistant" {
				continue
			}
			ec := extractToolExitCode(m.IsError, m.Details, m.Content)
			last.LastExitCode = &ec
			matched := false
			for i := len(last.Tools) - 1; i >= 0; i-- {
				if last.Tools[i].Name == m.ToolName && last.Tools[i].ExitCode == nil {
					last.Tools[i].IsError = m.IsError
					c := ec
					last.Tools[i].ExitCode = &c
					matched = true
					break
				}
			}
			if !matched && m.ToolName != "" {
				c := ec
				last.Tools = append(last.Tools, store.ToolSummary{
					Name:     m.ToolName,
					IsError:  m.IsError,
					ExitCode: &c,
				})
			}
		}
	}

	if len(turns) > 0 {
		if sess.StartedAt == "" {
			sess.StartedAt = turns[0].Timestamp
		}
		sess.UpdatedAt = turns[len(turns)-1].Timestamp
	}
	if sess.UpdatedAt == "" {
		sess.UpdatedAt = sess.StartedAt
	}
	return sess, turns, nil
}

type claudeEntry struct {
	Type       string  `json:"type"`
	Subtype    string  `json:"subtype"`
	UUID       string  `json:"uuid"`
	ParentUUID *string `json:"parentUuid"`
	// LogicalParentUUID links a compact_boundary entry, whose parentUuid is null, to the turn before compaction. Claude
	// Code often never writes that turn to the file; the walk then continues from the last turn written before it.
	LogicalParentUUID *string `json:"logicalParentUuid"`
	IsSidechain       bool    `json:"isSidechain"`
	// IsMeta and IsCompactSummary mark user entries Claude Code wrote itself (skill bodies, caveats, the summary a
	// compacted session continues from), not text Bryan sent.
	IsMeta           bool            `json:"isMeta"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	SessionID        string          `json:"sessionId"`
	Cwd              string          `json:"cwd"`
	GitBranch        string          `json:"gitBranch"`
	Timestamp        string          `json:"timestamp"`
	Message          json.RawMessage `json:"message"`
}

// ParseClaudeFile parses a Claude Code JSONL transcript, walking the active parentUuid chain.
func ParseClaudeFile(path string, gitCache map[string]gitInfo) (store.Session, []store.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return store.Session{}, nil, err
	}
	defer f.Close()

	var sess store.Session
	sess.Harness = "claude"
	byID := make(map[string]claudeEntry)
	var ordered []claudeEntry
	var lastLeaf string
	beforeBoundary := make(map[string]string)

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 256*1024), 32*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e claudeEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		if e.SessionID != "" && sess.SessionID == "" {
			sess.SessionID = e.SessionID
		}
		if e.Cwd != "" && sess.Cwd == "" {
			sess.Cwd = e.Cwd
		}
		if e.GitBranch != "" && sess.Branch == "" {
			sess.Branch = e.GitBranch
		}
		if e.IsSidechain {
			continue
		}
		if e.UUID != "" {
			if e.Subtype == "compact_boundary" {
				beforeBoundary[e.UUID] = lastLeaf
			}
			byID[e.UUID] = e
			if e.Type == "user" || e.Type == "assistant" {
				lastLeaf = e.UUID
			}
		}
		if e.Type == "user" || e.Type == "assistant" {
			ordered = append(ordered, e)
		}
	}
	if err := sc.Err(); err != nil {
		return store.Session{}, nil, err
	}

	if sess.SessionID == "" {
		sess.SessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}

	var active []claudeEntry
	if lastLeaf != "" {
		seen := make(map[string]bool)
		cur := lastLeaf
		for cur != "" && !seen[cur] {
			seen[cur] = true
			e, ok := byID[cur]
			if !ok {
				break
			}
			active = append(active, e)
			parent := e.ParentUUID
			if parent == nil {
				parent = e.LogicalParentUUID
			}
			if e.Subtype == "compact_boundary" && (parent == nil || byID[*parent].UUID == "") {
				prev := beforeBoundary[e.UUID]
				parent = &prev
			}
			if parent == nil {
				break
			}
			cur = *parent
		}
		for i, j := 0, len(active)-1; i < j; i, j = i+1, j-1 {
			active[i], active[j] = active[j], active[i]
		}
	} else {
		active = ordered
	}

	gi := resolveGit(sess.Cwd, gitCache)
	sess.Repo = gi.Repo
	if sess.Branch == "" || sess.Branch == "HEAD" {
		sess.Branch = gi.Branch
	}
	sess.Worktree = gi.Worktree

	var turns []store.Turn
	seq := 0
	for _, e := range active {
		if len(e.Message) == 0 {
			continue
		}
		var m struct {
			Role    string          `json:"role"`
			Model   string          `json:"model"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(e.Message, &m); err != nil {
			continue
		}
		ts := normalizeTS(e.Timestamp)
		switch e.Type {
		case "user":
			// Claude Code wraps tool_result blocks inside type:"user" messages; fold those into previous assistant turn!
			if isClaudeToolResultOnly(m.Content) {
				if len(turns) > 0 && turns[len(turns)-1].Role == "assistant" {
					ec := extractClaudeToolResultExit(m.Content)
					turns[len(turns)-1].LastExitCode = &ec
				}
				continue
			}
			if e.IsMeta || e.IsCompactSummary {
				continue
			}
			text := cleanClaudeUserText(extractContentText(m.Content))
			if text == "" || strings.HasPrefix(text, "This session is being continued from a previous conversation") {
				continue
			}
			seq++
			pt := prose.Strip(text)
			turns = append(turns, store.Turn{
				TurnID:       makeTurnID(sess.SessionID, e.UUID, seq),
				SessionID:    sess.SessionID,
				Seq:          seq,
				ParentTurnID: ptrVal(e.ParentUUID),
				Role:         "user",
				Timestamp:    ts,
				Text:         text,
				ProseText:    pt,
				ProseHash:    prose.Hash(pt),
				TouchedFiles: extractPathsFromText(text),
				Tools:        []store.ToolSummary{},
				TokenEst:     prose.EstimateTokens(text),
				Repo:         sess.Repo,
				Branch:       sess.Branch,
				Worktree:     sess.Worktree,
			})
		case "assistant":
			// Claude Code writes API errors (usage credits, spend and rate limits) and "No response requested." as
			// assistant entries from model "<synthetic>"; no model said them.
			if m.Model == "<synthetic>" {
				continue
			}
			text, tools, files := extractAssistantBlocks(m.Content)
			if strings.TrimSpace(text) == "" && len(tools) == 0 {
				continue
			}
			seq++
			pt := prose.Strip(text)
			turns = append(turns, store.Turn{
				TurnID:       makeTurnID(sess.SessionID, e.UUID, seq),
				SessionID:    sess.SessionID,
				Seq:          seq,
				ParentTurnID: ptrVal(e.ParentUUID),
				Role:         "assistant",
				Timestamp:    ts,
				Text:         text,
				ProseText:    pt,
				ProseHash:    prose.Hash(pt),
				TouchedFiles: dedupStrings(files),
				Tools:        tools,
				TokenEst:     prose.EstimateTokens(text),
				Repo:         sess.Repo,
				Branch:       sess.Branch,
				Worktree:     sess.Worktree,
			})
		}
	}

	if len(turns) > 0 {
		sess.StartedAt = turns[0].Timestamp
		sess.UpdatedAt = turns[len(turns)-1].Timestamp
	}
	return sess, turns, nil
}

// SyncRepoGitMerges resolves the git repository containing dir and upserts its first-parent merges.
func SyncRepoGitMerges(st *store.Store, dir string) (string, int, error) {
	if dir == "" {
		return "", 0, nil
	}
	gi := resolveGit(dir, map[string]gitInfo{})
	if gi.Root == "" || gi.Repo == "" {
		return "", 0, nil
	}
	merges := CollectGitMerges(gi.Root, gi.Repo)
	if len(merges) == 0 {
		return gi.Repo, 0, nil
	}
	if err := st.UpsertGitMerges(merges); err != nil {
		return gi.Repo, 0, err
	}
	return gi.Repo, len(merges), nil
}

// CollectGitMerges snapshots git log --first-parent on main/master (and demo if present).
func CollectGitMerges(repoDir, repoName string) []store.GitMerge {
	var out []store.GitMerge
	if repoDir == "" {
		return out
	}

	// Work merged on GitHub reaches origin/main long before anyone updates the local branch, so read both.
	refs := func(branch string) []string {
		var found []string
		for _, ref := range []string{branch, "origin/" + branch} {
			if gitRefExists(repoDir, ref) {
				found = append(found, ref)
			}
		}
		return found
	}
	mainRefs := refs("main")
	if len(mainRefs) == 0 {
		mainRefs = refs("master")
	}
	if len(mainRefs) > 0 {
		out = append(out, readFirstParentLog(repoDir, repoName, "main", mainRefs...)...)
	}
	if demoRefs := refs("demo"); len(demoRefs) > 0 {
		out = append(out, readFirstParentLog(repoDir, repoName, "demo", demoRefs...)...)
	}
	return out
}

func gitRefExists(dir, ref string) bool {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", ref)
	return cmd.Run() == nil
}

func readFirstParentLog(dir, repoName, kind string, refs ...string) []store.GitMerge {
	args := append([]string{"-C", dir, "log", "--first-parent", "-n", "500", "--format=%H\t%cI\t%s"}, refs...)
	cmd := exec.Command("git", args...)
	raw, err := cmd.Output()
	if err != nil {
		return nil
	}
	var merges []store.GitMerge
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) < 2 {
			continue
		}
		subj := ""
		if len(parts) == 3 {
			subj = parts[2]
		}
		merges = append(merges, store.GitMerge{
			Repo:       repoName,
			BranchKind: kind,
			SHA:        parts[0],
			Timestamp:  normalizeTS(parts[1]),
			Subject:    subj,
		})
	}
	return merges
}

// RepoOf returns the repo name that a session started in dir is stored under.
func RepoOf(dir string) string { return resolveGit(dir, map[string]gitInfo{}).Repo }

func resolveGit(cwd string, cache map[string]gitInfo) gitInfo {
	if cwd == "" {
		return gitInfo{Repo: "unknown"}
	}
	if gi, ok := cache[cwd]; ok {
		return gi
	}
	gi := gitInfo{Repo: filepath.Base(cwd), Worktree: cwd}
	if st, err := os.Stat(cwd); err == nil && st.IsDir() {
		if top, err := gitCmd(cwd, "rev-parse", "--show-toplevel"); err == nil && top != "" {
			gi.Root = top
			gi.Worktree = top
			gi.Repo = filepath.Base(top)
			// Prefer git common-dir parent name when inside a worktree so repo name stays stable!
			if common, err := gitCmd(cwd, "rev-parse", "--git-common-dir"); err == nil && common != "" {
				if !filepath.IsAbs(common) {
					common = filepath.Join(cwd, common)
				}
				common = filepath.Clean(common)
				if filepath.Base(common) == ".git" {
					parent := filepath.Dir(common)
					gi.Repo = filepath.Base(parent)
					gi.Root = parent
				}
			}
			if br, err := gitCmd(cwd, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
				gi.Branch = br
			}
		}
	}
	if gi.Repo == "pi-projects" {
		if proj := piProjectName(cwd); proj != "" {
			gi.Repo = proj
		}
	}
	cache[cwd] = gi
	return gi
}

// piProjectName extracts <project> from a cwd under .../pi-projects/<project>(/...).
func piProjectName(cwd string) string {
	clean := filepath.ToSlash(filepath.Clean(cwd))
	const marker = "/pi-projects/"
	idx := strings.Index(clean, marker)
	if idx < 0 {
		return ""
	}
	rest := clean[idx+len(marker):]
	if rest == "" {
		return ""
	}
	name := strings.SplitN(rest, "/", 2)[0]
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

// collectParentPiMessageIDs walks a Pi session's parentSession chain (up to maxDepth)
// and returns the immediate parent's session ID plus the union of ancestor message entry IDs.
func collectParentPiMessageIDs(parentPath string, maxDepth int) (string, map[string]bool) {
	ids := make(map[string]bool)
	visited := make(map[string]bool)
	cur := parentPath
	var immediateParentID string

	for depth := 0; depth < maxDepth && cur != "" && !visited[cur]; depth++ {
		visited[cur] = true
		f, err := os.Open(cur)
		if err != nil {
			if depth == 0 {
				immediateParentID = sessionIDFromFilename(cur)
			}
			break
		}
		var nextParent string
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 256*1024), 32*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var e struct {
				Type              string `json:"type"`
				ID                string `json:"id"`
				ParentSessionPath string `json:"parentSession"`
			}
			if json.Unmarshal([]byte(line), &e) != nil {
				continue
			}
			if e.Type == "session" {
				if depth == 0 && e.ID != "" {
					immediateParentID = e.ID
				}
				if e.ParentSessionPath != "" {
					nextParent = e.ParentSessionPath
				}
				continue
			}
			if e.Type == "message" && e.ID != "" {
				ids[e.ID] = true
			}
		}
		_ = f.Close()
		cur = nextParent
	}
	return immediateParentID, ids
}

func sessionIDFromFilename(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if idx := strings.LastIndex(base, "_"); idx >= 0 && idx+1 < len(base) {
		return base[idx+1:]
	}
	return base
}

func gitCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

func makeTurnID(sessionID, nativeID string, seq int) string {
	shortSess := sessionID
	if len(shortSess) > 12 {
		shortSess = shortSess[:12]
	}
	if nativeID != "" {
		shortNative := nativeID
		if len(shortNative) > 12 {
			shortNative = shortNative[:12]
		}
		return fmt.Sprintf("%s:%s", shortSess, shortNative)
	}
	return fmt.Sprintf("%s:t%d", shortSess, seq)
}

func extractContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func extractAssistantBlocks(raw json.RawMessage) (string, []store.ToolSummary, []string) {
	if len(raw) == 0 {
		return "", nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil, nil
	}
	var blocks []struct {
		Type      string         `json:"type"`
		Text      string         `json:"text"`
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
		Input     map[string]any `json:"input"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", nil, nil
	}
	var texts []string
	var tools []store.ToolSummary
	var files []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		case "toolCall", "tool_use":
			args := b.Arguments
			if args == nil {
				args = b.Input
			}
			p := extractPathFromArgs(args)
			if p != "" {
				files = append(files, p)
			}
			tools = append(tools, store.ToolSummary{Name: b.Name, Path: p})
		}
	}
	return strings.Join(texts, "\n"), tools, files
}

func extractPathFromArgs(args map[string]any) string {
	if args == nil {
		return ""
	}
	for _, k := range []string{"path", "file_path", "file", "filePath", "target"} {
		if v, ok := args[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// Claude Code puts its own text into user messages: reminders, background-task notices, slash-command and `!` shell
// echoes. reClaudeHarnessBlock drops those blocks whole; reClaudeHarnessMarker drops bare markers; reClaudeTypedWrapper
// drops the tags around what Bryan typed (a slash command and its arguments, a `!` command) and keeps the text.
var (
	reClaudeHarnessBlock = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>` +
		`|<task-notification>.*?</task-notification>` +
		`|<local-command-stdout>.*?</local-command-stdout>` +
		`|<local-command-stderr>.*?</local-command-stderr>` +
		`|<local-command-caveat>.*?</local-command-caveat>` +
		`|<command-message>.*?</command-message>` +
		`|<bash-stdout>.*?</bash-stdout>` +
		`|<bash-stderr>.*?</bash-stderr>` +
		`|&lt;tools-used-before-summary>.*?&lt;/tools-used-before-summary>`)
	reClaudeHarnessMarker = regexp.MustCompile(`<artifact-content-authored-by-others/>|\[Request interrupted by user[^\]]*\]`)
	reClaudeTypedWrapper  = regexp.MustCompile(`</?(?:command-name|command-args|bash-input)>`)
)

// cleanClaudeUserText returns what Bryan typed or pasted into a Claude Code user message, or "" if Claude Code wrote
// all of it.
func cleanClaudeUserText(s string) string {
	s = reClaudeHarnessBlock.ReplaceAllString(s, "")
	s = reClaudeHarnessMarker.ReplaceAllString(s, "")
	s = reClaudeTypedWrapper.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isClaudeToolResultOnly(raw json.RawMessage) bool {
	var blocks []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil || len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			return false
		}
	}
	return true
}

func extractClaudeToolResultExit(raw json.RawMessage) int {
	var blocks []struct {
		IsError bool `json:"is_error"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		for _, b := range blocks {
			if b.IsError {
				return 1
			}
		}
	}
	return 0
}

func extractToolExitCode(isError bool, details, content json.RawMessage) int {
	if len(details) > 0 {
		var d map[string]any
		if json.Unmarshal(details, &d) == nil {
			for _, k := range []string{"exitCode", "exit_code"} {
				if v, ok := d[k].(float64); ok {
					return int(v)
				}
			}
		}
	}
	text := extractContentText(content)
	if m := reExitCode.FindStringSubmatch(text); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	if isError {
		return 1
	}
	return 0
}

var reFilePath = regexp.MustCompile(`(?:^|[\s"'(])([a-zA-Z0-9._/-]+\.(?:go|ts|tsx|js|jsx|py|rs|toml|yaml|yml|json|md|sql|sh))`)

func extractPathsFromText(text string) []string {
	matches := reFilePath.FindAllStringSubmatch(text, 12)
	var out []string
	for _, m := range matches {
		if len(m) == 2 && strings.Contains(m[1], "/") {
			out = append(out, m[1])
		}
	}
	return dedupStrings(out)
}

func normalizeTS(ts string) string {
	if ts == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ts
}

func ptrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
