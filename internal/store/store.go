package store

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite_vec "github.com/asg017/sqlite-vec-go-bindings/cgo"
	_ "github.com/mattn/go-sqlite3"

	"github.com/bry-guy/mem/internal/prose"
)

var initVecOnce sync.Once

// Store manages the single SQLite WAL database (mem.db) and durable JSONL sidecar logs.
type Store struct {
	DB               *sql.DB
	HomeDir          string
	JudgmentsLogPath string
	ManifestsLogPath string
}

type Session struct {
	SessionID       string `json:"session_id"`
	Harness         string `json:"harness"` // "pi" | "claude" | "manual"
	ParentSessionID string `json:"parent_session_id,omitempty"`
	Repo            string `json:"repo"`
	Cwd             string `json:"cwd"`
	Branch          string `json:"branch"`
	Worktree        string `json:"worktree"`
	StartedAt       string `json:"started_at"`
	UpdatedAt       string `json:"updated_at"`
	SourcePath      string `json:"source_path"`
	SourceMtime     int64  `json:"source_mtime"`
	SourceSize      int64  `json:"source_size"`
	Origin          string `json:"origin,omitempty"` // host the session was synced from; "" = this machine
}

type ToolSummary struct {
	Name     string `json:"name"`
	Path     string `json:"path,omitempty"`
	IsError  bool   `json:"is_error,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

type Turn struct {
	RowID        int64         `json:"rowid,omitempty"`
	TurnID       string        `json:"turn_id"`
	SessionID    string        `json:"session_id"`
	Seq          int           `json:"seq"`
	ParentTurnID string        `json:"parent_turn_id,omitempty"`
	Role         string        `json:"role"` // "user" | "assistant"
	Timestamp    string        `json:"ts"`
	Text         string        `json:"text"`
	ProseText    string        `json:"prose_text"`
	ProseHash    string        `json:"prose_hash"`
	TouchedFiles []string      `json:"touched_files"`
	Tools        []ToolSummary `json:"tools"`
	LastExitCode *int          `json:"last_exit_code,omitempty"`
	TokenEst     int           `json:"token_est"`
	Repo         string        `json:"repo"`
	Branch       string        `json:"branch"`
	Worktree     string        `json:"worktree"`
}

type Judgment struct {
	SessionID   string             `json:"session_id"`
	TurnID      string             `json:"turn_id"`
	QuestionID  string             `json:"question_id"`
	ScalarValue float64            `json:"scalar_value"`
	Confidence  float64            `json:"confidence"`
	Probs       map[string]float64 `json:"probs"`
	Model       string             `json:"model"`
	SchemaHash  string             `json:"schema_hash"`
	JudgedAt    string             `json:"judged_at"`
}

// Manifest is the versioned declarative record at the tip of a unit of work.
// One canonical source of truth with two projections: Contract (human + agents) and Anchors (agents).
type Manifest struct {
	ManifestID string           `json:"manifest_id"`
	SessionID  string           `json:"session_id"`
	Revision   int              `json:"revision"`
	Status     string           `json:"status"` // DONE, DONE_ASSUMPTIONS, PARTIAL, PARKED, STOPPED, NEEDS_YOU, ACTIVE
	Repo       string           `json:"repo"`
	Branch     string           `json:"branch"`
	CreatedAt  string           `json:"created_at"`
	Contract   ManifestContract `json:"contract"`
	Anchors    ManifestAnchors  `json:"anchors"`
}

type ManifestContract struct {
	// Session state
	Goal      string `json:"goal"`
	Summary   string `json:"summary,omitempty"`
	WaitingOn string `json:"waiting_on,omitempty"`
	Question  string `json:"question,omitempty"` // legacy alias for WaitingOn

	// Optional handoff proof & scope
	ScopeIn       []string `json:"scope_in,omitempty"`
	ScopeOut      []string `json:"scope_out,omitempty"`
	Interfaces    []string `json:"interfaces,omitempty"`
	Decisions     []string `json:"decisions,omitempty"`
	ArchDecisions []string `json:"arch_decisions,omitempty"` // legacy alias for Decisions
	ComputeNotes  string   `json:"compute_notes,omitempty"`
	Assumptions   []string `json:"assumptions,omitempty"`
	EvidencePaths []string `json:"evidence_paths,omitempty"`
}

// AllDecisions returns Decisions merged with legacy ArchDecisions.
func (c ManifestContract) AllDecisions() []string {
	if len(c.ArchDecisions) == 0 {
		return c.Decisions
	}
	if len(c.Decisions) == 0 {
		return c.ArchDecisions
	}
	seen := make(map[string]bool, len(c.Decisions)+len(c.ArchDecisions))
	out := make([]string, 0, len(c.Decisions)+len(c.ArchDecisions))
	for _, list := range [][]string{c.Decisions, c.ArchDecisions} {
		for _, item := range list {
			if !seen[item] {
				seen[item] = true
				out = append(out, item)
			}
		}
	}
	return out
}

// WaitingText returns WaitingOn, falling back to legacy Question.
func (c ManifestContract) WaitingText() string {
	if strings.TrimSpace(c.WaitingOn) != "" {
		return strings.TrimSpace(c.WaitingOn)
	}
	return strings.TrimSpace(c.Question)
}

type VerifyCommand struct {
	Cmd      string `json:"cmd"`
	ExitCode int    `json:"exit_code"`
}

type ManifestAnchors struct {
	Branch         string          `json:"branch,omitempty"`
	Worktree       string          `json:"worktree,omitempty"`
	BaseSHA        string          `json:"base_sha,omitempty"`
	HeadSHA        string          `json:"head_sha,omitempty"`
	TouchedFiles   []string        `json:"touched_files,omitempty"`
	SharedSurfaces []string        `json:"shared_surfaces,omitempty"`
	VerifyCmds     []VerifyCommand `json:"verify_cmds,omitempty"`
	KeySymbols     []string        `json:"key_symbols,omitempty"`
	DeadEnds       []string        `json:"dead_ends,omitempty"`
}

type GitMerge struct {
	Repo       string `json:"repo"`
	BranchKind string `json:"branch_kind"` // "main" | "demo"
	SHA        string `json:"sha"`
	Timestamp  string `json:"ts"`
	Subject    string `json:"subject"`
}

type TelemetryEvent struct {
	EventType string         `json:"event_type"`
	Timestamp string         `json:"ts"`
	Repo      string         `json:"repo,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	TurnID    string         `json:"turn_id,omitempty"`
	ValueNum  float64        `json:"value_num"`
	Meta      map[string]any `json:"meta,omitempty"`
}

func Open(homeDir string) (*Store, error) {
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		return nil, fmt.Errorf("create mem home: %w", err)
	}
	initVecOnce.Do(func() {
		sqlite_vec.Auto()
	})

	dbPath := filepath.Join(homeDir, "mem.db")
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON&_synchronous=NORMAL", dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{
		DB:               db,
		HomeDir:          homeDir,
		JudgmentsLogPath: filepath.Join(homeDir, "judgments.jsonl"),
		ManifestsLogPath: filepath.Join(homeDir, "manifests.jsonl"),
	}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.DB == nil {
		return nil
	}
	return s.DB.Close()
}

func (s *Store) migrate() error {
	stmts := []string{
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id TEXT PRIMARY KEY,
			harness TEXT NOT NULL,
			parent_session_id TEXT,
			repo TEXT NOT NULL DEFAULT '',
			cwd TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			worktree TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			source_path TEXT NOT NULL DEFAULT '',
			source_mtime INTEGER NOT NULL DEFAULT 0,
			source_size INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_repo ON sessions(repo);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at DESC);`,
		`CREATE TABLE IF NOT EXISTS turns (
			turn_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			parent_turn_id TEXT,
			role TEXT NOT NULL,
			ts TEXT NOT NULL,
			text TEXT NOT NULL,
			prose_text TEXT NOT NULL DEFAULT '',
			prose_hash TEXT NOT NULL DEFAULT '',
			touched_files_json TEXT NOT NULL DEFAULT '[]',
			tools_json TEXT NOT NULL DEFAULT '[]',
			last_exit_code INTEGER,
			token_est INTEGER NOT NULL DEFAULT 0,
			repo TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			worktree TEXT NOT NULL DEFAULT '',
			FOREIGN KEY(session_id) REFERENCES sessions(session_id) ON DELETE CASCADE
		);`,
		`CREATE INDEX IF NOT EXISTS idx_turns_session_seq ON turns(session_id, seq);`,
		`CREATE INDEX IF NOT EXISTS idx_turns_repo_ts ON turns(repo, ts);`,
		`CREATE INDEX IF NOT EXISTS idx_turns_prose_hash ON turns(prose_hash);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS turns_fts USING fts5(
			turn_id UNINDEXED,
			session_id UNINDEXED,
			repo UNINDEXED,
			text,
			touched_files,
			tokenize = 'porter unicode61'
		);`,
		// vec_cache is persistent and NEVER dropped on mem rebuild.
		`CREATE TABLE IF NOT EXISTS vec_cache (
			content_hash TEXT NOT NULL,
			model_id TEXT NOT NULL,
			dims INTEGER NOT NULL,
			vec BLOB NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY(content_hash, model_id)
		);`,
		`CREATE TABLE IF NOT EXISTS auto_judge_scope (
			turn_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
			destination TEXT NOT NULL,
			eligible_at INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_auto_judge_recent ON auto_judge_scope(eligible_at, destination);`,
		`CREATE TABLE IF NOT EXISTS judgments (
			turn_id TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			question_id TEXT NOT NULL,
			scalar_value REAL NOT NULL,
			confidence REAL NOT NULL,
			probs_json TEXT NOT NULL,
			model TEXT NOT NULL,
			schema_hash TEXT NOT NULL,
			judged_at TEXT NOT NULL,
			PRIMARY KEY(turn_id, question_id, model, schema_hash)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_judgments_turn ON judgments(turn_id);`,
		`CREATE INDEX IF NOT EXISTS idx_judgments_q_val ON judgments(question_id, scalar_value DESC);`,
		`CREATE TABLE IF NOT EXISTS manifests (
			manifest_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			revision INTEGER NOT NULL,
			status TEXT NOT NULL,
			repo TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			contract_json TEXT NOT NULL,
			anchors_json TEXT NOT NULL,
			raw_json TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_manifests_session_rev ON manifests(session_id, revision DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_manifests_repo ON manifests(repo, created_at DESC);`,
		`CREATE TABLE IF NOT EXISTS telemetry (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type TEXT NOT NULL,
			ts TEXT NOT NULL,
			repo TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			turn_id TEXT NOT NULL DEFAULT '',
			value_num REAL NOT NULL DEFAULT 0,
			meta_json TEXT NOT NULL DEFAULT '{}'
		);`,
		`CREATE INDEX IF NOT EXISTS idx_telemetry_type_ts ON telemetry(event_type, ts);`,
		`CREATE TABLE IF NOT EXISTS git_merges (
			repo TEXT NOT NULL,
			branch_kind TEXT NOT NULL,
			sha TEXT NOT NULL,
			ts TEXT NOT NULL,
			subject TEXT NOT NULL DEFAULT '',
			PRIMARY KEY(repo, branch_kind, sha)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_git_merges_repo_ts ON git_merges(repo, branch_kind, ts);`,
		`CREATE TABLE IF NOT EXISTS eval_runs (
			run_id TEXT PRIMARY KEY,
			ran_at TEXT NOT NULL,
			label TEXT NOT NULL DEFAULT '',
			judge_model TEXT NOT NULL DEFAULT '',
			judge_schema_hash TEXT NOT NULL DEFAULT '',
			embed_model TEXT NOT NULL DEFAULT '',
			turns_hash TEXT NOT NULL DEFAULT '',
			queries_hash TEXT NOT NULL DEFAULT '',
			duration_ms INTEGER NOT NULL DEFAULT 0,
			report_json TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_eval_runs_ran_at ON eval_runs(ran_at DESC);`,
	}
	for _, stmt := range stmts {
		if _, err := s.DB.Exec(stmt); err != nil {
			return fmt.Errorf("migrate (%s): %w", stmt[:min(48, len(stmt))], err)
		}
	}
	return s.migrateSync()
}

func (s *Store) GetMeta(key string) (string, bool, error) {
	var v string
	err := s.DB.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *Store) SetMeta(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// vecLayout names how turns_vec keys its rows. A table built with another layout (or none recorded) is rebuilt.
const vecLayout = "chunk-repo-v2"

// DefaultMaxVecDist is the conservative fallback L2 distance cutoff when too few cached vectors exist to calibrate.
const DefaultMaxVecDist = 1.35

// ChunkID keys the vector of chunk i of a turn's prose (prose.Chunks) in turns_vec. Keys use the turn id, not the
// turns rowid, because re-ingesting a session gives its turns new rowids.
func ChunkID(turnID string, i int) string { return fmt.Sprintf("%s#%d", turnID, i) }

// EnsureVecTable creates turns_vec for the given model and dims, dropping a table built for another model, dims or
// layout, and reports whether it created one.
func (s *Store) EnsureVecTable(modelID string, dims int) (bool, error) {
	if dims <= 0 {
		return false, fmt.Errorf("invalid vector dims: %d", dims)
	}
	curDims, _, err := s.GetMeta("vec_dims")
	if err != nil {
		return false, err
	}
	curModel, _, err := s.GetMeta("vec_model")
	if err != nil {
		return false, err
	}
	wantDims := fmt.Sprintf("%d", dims)
	if curDims == wantDims && curModel == modelID && s.HasVecTable() {
		return false, nil
	}
	if _, err := s.DB.Exec(`DROP TABLE IF EXISTS turns_vec`); err != nil {
		return false, fmt.Errorf("drop turns_vec: %w", err)
	}
	// Partition by repo so repo-scoped search/radar scans only that repo's chunks, with chunk_size=64 to keep
	// per-repo storage compact and avoid large tombstone chunks.
	ddl := fmt.Sprintf(`CREATE VIRTUAL TABLE turns_vec USING vec0(chunk_id TEXT PRIMARY KEY, repo TEXT partition key, embedding float[%d], chunk_size=64)`, dims)
	if _, err := s.DB.Exec(ddl); err != nil {
		return false, fmt.Errorf("create turns_vec: %w", err)
	}
	for k, v := range map[string]string{"vec_dims": wantDims, "vec_model": modelID, "vec_layout": vecLayout} {
		if err := s.SetMeta(k, v); err != nil {
			return false, err
		}
	}
	_, _ = s.DB.Exec(`DELETE FROM meta WHERE key IN ('vec_dist_cutoff', 'vec_dist_cutoff_model')`)
	return true, nil
}

// HasVecTable reports whether turns_vec exists with the current layout.
func (s *Store) HasVecTable() bool {
	var name string
	err := s.DB.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='turns_vec'`).Scan(&name)
	if err != nil || name != "turns_vec" {
		return false
	}
	layout, _, err := s.GetMeta("vec_layout")
	return err == nil && layout == vecLayout
}

// ResetDerived clears rebuildable tables (sessions, turns, turns_fts, turns_vec, judgments, manifests)
// while preserving vec_cache and telemetry.
func (s *Store) ResetDerived() error {
	stmts := []string{
		`DELETE FROM turns_fts;`,
		`DROP TABLE IF EXISTS turns_vec;`,
		`DELETE FROM meta WHERE key IN ('vec_dims', 'vec_model', 'vec_layout');`,
		`DELETE FROM judgments;`,
		`DELETE FROM manifests;`,
		`DELETE FROM turns;`,
		`DELETE FROM sessions;`,
		// Synced rows are gone too, so forget what was applied; the next pull downloads them again.
		`DELETE FROM sync_applied;`,
	}
	for _, stmt := range stmts {
		if _, err := s.DB.Exec(stmt); err != nil {
			return fmt.Errorf("reset derived (%s): %w", stmt, err)
		}
	}
	return nil
}

// SessionUnchanged returns true if source_path is already ingested with matching mtime and size.
func (s *Store) SessionUnchanged(sourcePath string, mtime, size int64) (bool, error) {
	var prevMtime, prevSize int64
	err := s.DB.QueryRow(`SELECT source_mtime, source_size FROM sessions WHERE source_path = ?`, sourcePath).Scan(&prevMtime, &prevSize)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return prevMtime == mtime && prevSize == size, nil
}

// UpsertSessionAndTurns atomically replaces a session's turns and FTS entries.
func (s *Store) UpsertSessionAndTurns(sess Session, turns []Turn) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var parent any
	if sess.ParentSessionID != "" {
		parent = sess.ParentSessionID
	}
	_, err = tx.Exec(`
		INSERT INTO sessions(session_id, harness, parent_session_id, repo, cwd, branch, worktree, started_at, updated_at, source_path, source_mtime, source_size)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			harness=excluded.harness,
			parent_session_id=excluded.parent_session_id,
			repo=excluded.repo,
			cwd=excluded.cwd,
			branch=excluded.branch,
			worktree=excluded.worktree,
			started_at=excluded.started_at,
			updated_at=excluded.updated_at,
			source_path=excluded.source_path,
			source_mtime=excluded.source_mtime,
			source_size=excluded.source_size,
			origin=''
	`, sess.SessionID, sess.Harness, parent, sess.Repo, sess.Cwd, sess.Branch, sess.Worktree, sess.StartedAt, sess.UpdatedAt, sess.SourcePath, sess.SourceMtime, sess.SourceSize)
	if err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}

	if _, err := tx.Exec(`DELETE FROM turns_fts WHERE session_id = ?`, sess.SessionID); err != nil {
		return fmt.Errorf("delete fts: %w", err)
	}
	// A session handed over from another machine may hold synced turns this transcript lacks: keep those.
	if _, err := tx.Exec(`DELETE FROM turns WHERE session_id = ? AND origin = ''`, sess.SessionID); err != nil {
		return fmt.Errorf("delete turns: %w", err)
	}

	turnStmt, err := tx.Prepare(`
		INSERT OR REPLACE INTO turns(turn_id, session_id, seq, parent_turn_id, role, ts, text, prose_text, prose_hash, touched_files_json, tools_json, last_exit_code, token_est, repo, branch, worktree)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer turnStmt.Close()

	ftsStmt, err := tx.Prepare(`INSERT INTO turns_fts(turn_id, session_id, repo, text, touched_files) VALUES(?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ftsStmt.Close()

	for _, t := range turns {
		files := t.TouchedFiles
		if files == nil {
			files = []string{}
		}
		tools := t.Tools
		if tools == nil {
			tools = []ToolSummary{}
		}
		filesJSON, _ := json.Marshal(files)
		toolsJSON, _ := json.Marshal(tools)

		var parentTurn any
		if t.ParentTurnID != "" {
			parentTurn = t.ParentTurnID
		}
		var exitCode any
		if t.LastExitCode != nil {
			exitCode = *t.LastExitCode
		}
		if _, err := turnStmt.Exec(
			t.TurnID, t.SessionID, t.Seq, parentTurn, t.Role, t.Timestamp,
			t.Text, t.ProseText, t.ProseHash, string(filesJSON), string(toolsJSON),
			exitCode, t.TokenEst, t.Repo, t.Branch, t.Worktree,
		); err != nil {
			return fmt.Errorf("insert turn %s: %w", t.TurnID, err)
		}
		if _, err := ftsStmt.Exec(t.TurnID, t.SessionID, t.Repo, t.Text, strings.Join(files, " ")); err != nil {
			return fmt.Errorf("insert fts %s: %w", t.TurnID, err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO turns_fts(turn_id, session_id, repo, text, touched_files)
		SELECT turn_id, session_id, repo, text, touched_files_json FROM turns WHERE session_id = ? AND origin != ''`, sess.SessionID); err != nil {
		return fmt.Errorf("reindex synced turns: %w", err)
	}

	return tx.Commit()
}

func (s *Store) GetVecCache(contentHash, modelID string) ([]float32, bool, error) {
	var blob []byte
	var dims int
	err := s.DB.QueryRow(`SELECT vec, dims FROM vec_cache WHERE content_hash = ? AND model_id = ?`, contentHash, modelID).Scan(&blob, &dims)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return UnpackFloat32s(blob), true, nil
}

func (s *Store) PutVecCache(contentHash, modelID string, vec []float32) error {
	blob := PackFloat32s(vec)
	_, err := s.DB.Exec(`
		INSERT INTO vec_cache(content_hash, model_id, dims, vec, created_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(content_hash, model_id) DO UPDATE SET dims=excluded.dims, vec=excluded.vec
	`, contentHash, modelID, len(vec), blob, time.Now().UTC().Format(time.RFC3339))
	return err
}

// ReplaceTurnVecs sets each turn's chunk vectors in turns_vec, in order, and removes any chunks a turn had beyond its
// new count. Unchanged turns are skipped so repeated refreshes do not leave sqlite-vec chunk tombstones behind.
func (s *Store) ReplaceTurnVecs(byTurn map[string][][]float32) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	getRepo, err := tx.Prepare(`SELECT repo FROM turns WHERE turn_id = ?`)
	if err != nil {
		return err
	}
	defer getRepo.Close()
	getExisting, err := tx.Prepare(`SELECT repo, embedding FROM turns_vec WHERE chunk_id = ?`)
	if err != nil {
		return err
	}
	defer getExisting.Close()
	del, err := tx.Prepare(`DELETE FROM turns_vec WHERE chunk_id = ?`)
	if err != nil {
		return err
	}
	defer del.Close()
	ins, err := tx.Prepare(`INSERT INTO turns_vec(chunk_id, repo, embedding) VALUES(?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for turnID, vecs := range byTurn {
		var repo string
		_ = getRepo.QueryRow(turnID).Scan(&repo)
		packed := make([][]byte, len(vecs))
		for i, v := range vecs {
			packed[i] = PackFloat32s(v)
		}
		if turnVecsUnchanged(getExisting, turnID, repo, packed) {
			continue
		}
		for i := 0; ; i++ {
			r, err := del.Exec(ChunkID(turnID, i))
			if err != nil {
				return err
			}
			if n, err := r.RowsAffected(); err != nil || n == 0 {
				break
			}
		}
		for i, b := range packed {
			if _, err := ins.Exec(ChunkID(turnID, i), repo, b); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func turnVecsUnchanged(getExisting *sql.Stmt, turnID, repo string, packed [][]byte) bool {
	for i, want := range packed {
		var gotRepo string
		var gotBlob []byte
		if err := getExisting.QueryRow(ChunkID(turnID, i)).Scan(&gotRepo, &gotBlob); err != nil {
			return false
		}
		if gotRepo != repo || !bytes.Equal(gotBlob, want) {
			return false
		}
	}
	var extraRepo string
	var extraBlob []byte
	return getExisting.QueryRow(ChunkID(turnID, len(packed))).Scan(&extraRepo, &extraBlob) == sql.ErrNoRows
}

// HydrateVecFromCache rebuilds turns_vec for the given model from vec_cache without calling the embedder, and returns
// how many turns it indexed. A turn with any chunk missing from the cache is left out until it is embedded.
func (s *Store) HydrateVecFromCache(modelID string) (int, error) {
	var dims int
	err := s.DB.QueryRow(`SELECT dims FROM vec_cache WHERE model_id = ? LIMIT 1`, modelID).Scan(&dims)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := s.EnsureVecTable(modelID, dims); err != nil {
		return 0, err
	}
	rows, err := s.DB.Query(`SELECT turn_id, repo, text FROM turns WHERE prose_hash != ''`)
	if err != nil {
		return 0, err
	}
	type item struct {
		turnID string
		repo   string
		hashes []string
	}
	var items []item
	for rows.Next() {
		var turnID, repo, text string
		if err := rows.Scan(&turnID, &repo, &text); err != nil {
			_ = rows.Close()
			return 0, err
		}
		it := item{turnID: turnID, repo: repo}
		for _, c := range prose.Chunks(text) {
			it.hashes = append(it.hashes, prose.Hash(c))
		}
		items = append(items, it)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM turns_vec`); err != nil {
		return 0, err
	}
	get, err := tx.Prepare(`SELECT vec FROM vec_cache WHERE content_hash = ? AND model_id = ?`)
	if err != nil {
		return 0, err
	}
	defer get.Close()
	ins, err := tx.Prepare(`INSERT INTO turns_vec(chunk_id, repo, embedding) VALUES(?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer ins.Close()
	n := 0
	for _, it := range items {
		var blobs [][]byte
		for _, h := range it.hashes {
			var blob []byte
			if err := get.QueryRow(h, modelID).Scan(&blob); err == sql.ErrNoRows {
				break
			} else if err != nil {
				return 0, err
			}
			blobs = append(blobs, blob)
		}
		if len(blobs) == 0 || len(blobs) != len(it.hashes) {
			continue
		}
		for i, b := range blobs {
			if _, err := ins.Exec(ChunkID(it.turnID, i), it.repo, b); err != nil {
				return 0, err
			}
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	_, _ = s.CalibrateVecDistCutoff(modelID)
	return n, nil
}

// CalibrateVecDistCutoff estimates the median pairwise L2 distance between random cached vectors for modelID
// and caches 0.98 * median (clamped to [0.60, DefaultMaxVecDist]) in meta. When fewer than 50 vectors exist,
// it falls back to DefaultMaxVecDist without narrowing the cutoff.
func (s *Store) CalibrateVecDistCutoff(modelID string) (float64, error) {
	if modelID == "" {
		return DefaultMaxVecDist, nil
	}
	rows, err := s.DB.Query(`SELECT vec FROM vec_cache WHERE model_id = ? ORDER BY content_hash LIMIT 80`, modelID)
	if err != nil {
		return DefaultMaxVecDist, err
	}
	var vecs [][]float32
	for rows.Next() {
		var b []byte
		if rows.Scan(&b) == nil && len(b) >= 4 && len(b)%4 == 0 {
			vecs = append(vecs, UnpackFloat32s(b))
		}
	}
	_ = rows.Close()
	if len(vecs) < 50 {
		return DefaultMaxVecDist, nil
	}
	dists := make([]float64, 0, len(vecs)*(len(vecs)-1)/2)
	for i := range vecs {
		vi := vecs[i]
		for j := i + 1; j < len(vecs); j++ {
			vj := vecs[j]
			if len(vi) != len(vj) {
				continue
			}
			var sum float64
			for k := range vi {
				d := float64(vi[k] - vj[k])
				sum += d * d
			}
			dists = append(dists, math.Sqrt(sum))
		}
	}
	if len(dists) == 0 {
		return DefaultMaxVecDist, nil
	}
	sort.Float64s(dists)
	cutoff := 0.98 * dists[len(dists)/2]
	if cutoff < 0.60 {
		cutoff = 0.60
	}
	if cutoff > DefaultMaxVecDist {
		cutoff = DefaultMaxVecDist
	}
	_ = s.SetMeta("vec_dist_cutoff", fmt.Sprintf("%.4f", cutoff))
	_ = s.SetMeta("vec_dist_cutoff_model", modelID)
	return cutoff, nil
}

// VecDistCutoff returns the calibrated L2 distance cutoff for the active turns_vec model, computing and caching
// it once if absent.
func (s *Store) VecDistCutoff() float64 {
	model, _, err := s.GetMeta("vec_model")
	if err != nil || model == "" {
		return DefaultMaxVecDist
	}
	calModel, _, _ := s.GetMeta("vec_dist_cutoff_model")
	if calModel == model {
		if raw, ok, _ := s.GetMeta("vec_dist_cutoff"); ok {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
				return v
			}
		}
	}
	cutoff, err := s.CalibrateVecDistCutoff(model)
	if err != nil || cutoff <= 0 {
		return DefaultMaxVecDist
	}
	return cutoff
}

// PruneVecCache deletes vec_cache entries for models other than keepModel and reclaims space with VACUUM.
func (s *Store) PruneVecCache(keepModel string) (int64, error) {
	if keepModel == "" {
		return 0, fmt.Errorf("keepModel is required")
	}
	res, err := s.DB.Exec(`DELETE FROM vec_cache WHERE model_id != ?`, keepModel)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := s.DB.Exec(`VACUUM`); err != nil {
		return n, fmt.Errorf("vacuum: %w", err)
	}
	return n, nil
}

// AppendJudgments appends judgments to the immutable judgments.jsonl log AND upserts them into SQLite.
func (s *Store) AppendJudgments(items []Judgment, writeLog bool) error {
	if len(items) == 0 {
		return nil
	}
	if writeLog {
		f, err := os.OpenFile(s.JudgmentsLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("open judgments.jsonl: %w", err)
		}
		for _, j := range items {
			b, err := json.Marshal(j)
			if err != nil {
				_ = f.Close()
				return err
			}
			if _, err := f.Write(append(b, '\n')); err != nil {
				_ = f.Close()
				return err
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`
		INSERT INTO judgments(turn_id, session_id, question_id, scalar_value, confidence, probs_json, model, schema_hash, judged_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(turn_id, question_id, model, schema_hash) DO UPDATE SET
			scalar_value=excluded.scalar_value,
			confidence=excluded.confidence,
			probs_json=excluded.probs_json,
			judged_at=excluded.judged_at
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, j := range items {
		probsJSON, _ := json.Marshal(j.Probs)
		if _, err := stmt.Exec(j.TurnID, j.SessionID, j.QuestionID, j.ScalarValue, j.Confidence, string(probsJSON), j.Model, j.SchemaHash, j.JudgedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReplayJudgmentsLog reloads judgments.jsonl into the judgments table (used by mem rebuild).
func (s *Store) ReplayJudgmentsLog() (int, error) {
	f, err := os.Open(s.JudgmentsLogPath)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var batch []Judgment
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var j Judgment
		if err := json.Unmarshal([]byte(line), &j); err == nil {
			batch = append(batch, j)
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	if err := s.AppendJudgments(batch, false); err != nil {
		return 0, err
	}
	return len(batch), nil
}

// SaveManifest appends a versioned Manifest revision to manifests.jsonl and inserts it into SQLite.
func (s *Store) SaveManifest(m Manifest, writeLog bool) (Manifest, error) {
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if m.Revision <= 0 {
		var maxRev int
		_ = s.DB.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM manifests WHERE session_id = ?`, m.SessionID).Scan(&maxRev)
		m.Revision = maxRev + 1
	}
	if m.ManifestID == "" {
		m.ManifestID = fmt.Sprintf("%s:r%d", m.SessionID, m.Revision)
	}
	if m.Status == "" {
		m.Status = "ACTIVE"
	}

	contractJSON, _ := json.Marshal(m.Contract)
	anchorsJSON, _ := json.Marshal(m.Anchors)
	rawJSON, _ := json.Marshal(m)

	if writeLog {
		f, err := os.OpenFile(s.ManifestsLogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return m, fmt.Errorf("open manifests.jsonl: %w", err)
		}
		_, werr := f.Write(append(rawJSON, '\n'))
		cerr := f.Close()
		if werr != nil {
			return m, werr
		}
		if cerr != nil {
			return m, cerr
		}
	}

	_, err := s.DB.Exec(`
		INSERT INTO manifests(manifest_id, session_id, revision, status, repo, branch, created_at, contract_json, anchors_json, raw_json)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(manifest_id) DO UPDATE SET
			status=excluded.status,
			repo=excluded.repo,
			branch=excluded.branch,
			contract_json=excluded.contract_json,
			anchors_json=excluded.anchors_json,
			raw_json=excluded.raw_json
	`, m.ManifestID, m.SessionID, m.Revision, m.Status, m.Repo, m.Branch, m.CreatedAt, string(contractJSON), string(anchorsJSON), string(rawJSON))
	return m, err
}

func (s *Store) ReplayManifestsLog() (int, error) {
	f, err := os.Open(s.ManifestsLogPath)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()

	count := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m Manifest
		if err := json.Unmarshal([]byte(line), &m); err == nil {
			if _, err := s.SaveManifest(m, false); err != nil {
				return count, err
			}
			count++
		}
	}
	return count, sc.Err()
}

func (s *Store) LatestManifest(sessionID string) (*Manifest, error) {
	var raw string
	err := s.DB.QueryRow(`SELECT raw_json FROM manifests WHERE session_id = ? ORDER BY revision DESC LIMIT 1`, sessionID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *Store) RecordTelemetry(ev TelemetryEvent) error {
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	metaJSON := "{}"
	if ev.Meta != nil {
		if b, err := json.Marshal(ev.Meta); err == nil {
			metaJSON = string(b)
		}
	}
	_, err := s.DB.Exec(`
		INSERT INTO telemetry(event_type, ts, repo, session_id, turn_id, value_num, meta_json)
		VALUES(?, ?, ?, ?, ?, ?, ?)
	`, ev.EventType, ev.Timestamp, ev.Repo, ev.SessionID, ev.TurnID, ev.ValueNum, metaJSON)
	return err
}

func (s *Store) UpsertGitMerges(merges []GitMerge) error {
	if len(merges) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`
		INSERT INTO git_merges(repo, branch_kind, sha, ts, subject)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(repo, branch_kind, sha) DO UPDATE SET ts=excluded.ts, subject=excluded.subject
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, m := range merges {
		if _, err := stmt.Exec(m.Repo, m.BranchKind, m.SHA, m.Timestamp, m.Subject); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) GetTurn(turnID string) (*Turn, error) {
	row := s.DB.QueryRow(`
		SELECT rowid, turn_id, session_id, seq, COALESCE(parent_turn_id,''), role, ts, text, prose_text, prose_hash,
		       touched_files_json, tools_json, last_exit_code, token_est, repo, branch, worktree
		FROM turns WHERE turn_id = ?
	`, turnID)
	return scanTurn(row)
}

func (s *Store) GetSession(sessionID string) (*Session, error) {
	var sess Session
	var parent sql.NullString
	err := s.DB.QueryRow(`
		SELECT session_id, harness, parent_session_id, repo, cwd, branch, worktree, started_at, updated_at, source_path, source_mtime, source_size
		FROM sessions WHERE session_id = ?
	`, sessionID).Scan(&sess.SessionID, &sess.Harness, &parent, &sess.Repo, &sess.Cwd, &sess.Branch, &sess.Worktree, &sess.StartedAt, &sess.UpdatedAt, &sess.SourcePath, &sess.SourceMtime, &sess.SourceSize)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sess.ParentSessionID = parent.String
	return &sess, nil
}

type SessionOverview struct {
	Session
	TurnCount   int
	SignalCount int
	FirstPrompt string
}

// ListSessionOverviews returns recent sessions with turn counts, judged signal counts, and first user prompt preview.
func (s *Store) ListSessionOverviews(repo string, limit int) ([]SessionOverview, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `
		SELECT
			s.session_id, s.harness, s.parent_session_id, s.repo, s.cwd, s.branch, s.worktree,
			s.started_at, s.updated_at, s.source_path, s.source_mtime, s.source_size,
			(SELECT COUNT(*) FROM turns t WHERE t.session_id = s.session_id) AS turn_count,
			(SELECT COUNT(DISTINCT j.turn_id) FROM judgments j JOIN turns t ON t.turn_id = j.turn_id
			  WHERE t.session_id = s.session_id AND j.scalar_value >= 0.65) AS signal_count,
			COALESCE((SELECT substr(t.prose_text, 1, 200) FROM turns t
			  WHERE t.session_id = s.session_id AND t.role = 'user' AND trim(t.prose_text) != ''
			  ORDER BY t.seq ASC LIMIT 1), '') AS first_prompt
		FROM sessions s`
	var args []any
	if repo != "" {
		query += ` WHERE s.repo = ?`
		args = append(args, repo)
	}
	query += ` ORDER BY s.updated_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SessionOverview
	for rows.Next() {
		var ov SessionOverview
		var parent sql.NullString
		if err := rows.Scan(
			&ov.SessionID, &ov.Harness, &parent, &ov.Repo, &ov.Cwd, &ov.Branch, &ov.Worktree,
			&ov.StartedAt, &ov.UpdatedAt, &ov.SourcePath, &ov.SourceMtime, &ov.SourceSize,
			&ov.TurnCount, &ov.SignalCount, &ov.FirstPrompt,
		); err != nil {
			return nil, err
		}
		ov.ParentSessionID = parent.String
		out = append(out, ov)
	}
	return out, rows.Err()
}

// JSONList encodes values for "x NOT IN (SELECT value FROM json_each(?))".
func JSONList(values []string) string {
	b, _ := json.Marshal(append([]string{}, values...)) // strings always marshal
	return string(b)
}

// ListSessions returns the most recently updated sessions, leaving out those in hiddenRepos.
func (s *Store) ListSessions(repo string, limit int, hiddenRepos ...string) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT session_id, harness, parent_session_id, repo, cwd, branch, worktree, started_at, updated_at, source_path, source_mtime, source_size FROM sessions
		WHERE repo NOT IN (SELECT value FROM json_each(?))`
	args := []any{JSONList(hiddenRepos)}
	if repo != "" {
		query += ` AND repo = ?`
		args = append(args, repo)
	}
	query += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Session
	for rows.Next() {
		var sess Session
		var parent sql.NullString
		if err := rows.Scan(&sess.SessionID, &sess.Harness, &parent, &sess.Repo, &sess.Cwd, &sess.Branch, &sess.Worktree, &sess.StartedAt, &sess.UpdatedAt, &sess.SourcePath, &sess.SourceMtime, &sess.SourceSize); err != nil {
			return nil, err
		}
		sess.ParentSessionID = parent.String
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) GetTurnsWindow(sessionID string, seq, window int) ([]Turn, error) {
	lo := seq - window
	if lo < 0 {
		lo = 0
	}
	hi := seq + window
	rows, err := s.DB.Query(`
		SELECT rowid, turn_id, session_id, seq, COALESCE(parent_turn_id,''), role, ts, text, prose_text, prose_hash,
		       touched_files_json, tools_json, last_exit_code, token_est, repo, branch, worktree
		FROM turns
		WHERE session_id = ? AND seq BETWEEN ? AND ?
		ORDER BY seq ASC
	`, sessionID, lo, hi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTurns(rows)
}

func (s *Store) GetSessionTurns(sessionID string) ([]Turn, error) {
	rows, err := s.DB.Query(`
		SELECT rowid, turn_id, session_id, seq, COALESCE(parent_turn_id,''), role, ts, text, prose_text, prose_hash,
		       touched_files_json, tools_json, last_exit_code, token_est, repo, branch, worktree
		FROM turns WHERE session_id = ? ORDER BY seq ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTurns(rows)
}

func (s *Store) GetTurnJudgments(turnID string) ([]Judgment, error) {
	return s.GetTurnJudgmentsFiltered(turnID, "", "", "")
}

func (s *Store) GetTurnJudgmentsByModel(turnID, model string) ([]Judgment, error) {
	return s.GetTurnJudgmentsFiltered(turnID, model, "", "")
}

// GetTurnJudgmentsFiltered loads judgments for a turn and isolates to one schema version so v1/v2 scores never mix.
// If schemaSelector is non-empty (e.g. "2.0.0", "1.0.0", "legacy", or an exact schema_hash), only matching rows are kept.
// If schemaSelector is empty ("auto"), preferredSchema wins when present on this turn; otherwise the most recently judged schema wins.
func (s *Store) GetTurnJudgmentsFiltered(turnID, model, schemaSelector, preferredSchema string) ([]Judgment, error) {
	q := `SELECT turn_id, session_id, question_id, scalar_value, confidence, probs_json, model, schema_hash, judged_at FROM judgments WHERE turn_id = ?`
	args := []any{turnID}
	if model != "" {
		q += ` AND model = ?`
		args = append(args, model)
	}
	q += ` ORDER BY scalar_value DESC`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, err := scanJudgments(rows)
	if err != nil {
		return nil, err
	}
	return FilterJudgmentsBySchema(all, schemaSelector, preferredSchema), nil
}

// MatchesSchema checks whether a stored schema_hash matches a user-supplied selector:
// exact match, semver prefix ("2.0.0" matches "2.0.0:9c4e1a2b", "2" matches "2.*"),
// or "1.0.0"/"1"/"legacy" matching pre-semver hex hashes (no ":" separator).
func MatchesSchema(storedHash, selector string) bool {
	sel := strings.TrimSpace(selector)
	if sel == "" {
		return true
	}
	if storedHash == sel {
		return true
	}
	if strings.HasPrefix(storedHash, sel+":") || strings.HasPrefix(storedHash, sel+".") {
		return true
	}
	if (sel == "1.0.0" || sel == "1" || sel == "legacy") && !strings.Contains(storedHash, ":") {
		return true
	}
	return false
}

// FilterJudgmentsBySchema isolates a single turn's judgments to one schema_hash so different schema versions never mix.
func FilterJudgmentsBySchema(judgments []Judgment, selector, preferredSchema string) []Judgment {
	if len(judgments) == 0 {
		return judgments
	}
	sel := strings.TrimSpace(selector)
	candidates := judgments
	if sel != "" {
		var matched []Judgment
		for _, j := range judgments {
			if MatchesSchema(j.SchemaHash, sel) {
				matched = append(matched, j)
			}
		}
		if len(matched) == 0 {
			return nil
		}
		candidates = matched
	}

	// Pick one winning schema_hash among candidates: prefer preferredSchema when selector is empty, else newest JudgedAt.
	chosen := ""
	if sel == "" && preferredSchema != "" {
		for _, j := range candidates {
			if j.SchemaHash == preferredSchema {
				chosen = preferredSchema
				break
			}
		}
	}
	if chosen == "" {
		latestAt := ""
		for _, j := range candidates {
			if chosen == "" || j.JudgedAt > latestAt || (j.JudgedAt == latestAt && j.SchemaHash > chosen) {
				chosen = j.SchemaHash
				latestAt = j.JudgedAt
			}
		}
	}

	var out []Judgment
	for _, j := range candidates {
		if j.SchemaHash == chosen {
			out = append(out, j)
		}
	}
	return out
}

type EvalRunRecord struct {
	RunID           string `json:"run_id"`
	RanAt           string `json:"ran_at"`
	Label           string `json:"label"`
	JudgeModel      string `json:"judge_model"`
	JudgeSchemaHash string `json:"judge_schema_hash"`
	EmbedModel      string `json:"embed_model"`
	TurnsHash       string `json:"turns_hash"`
	QueriesHash     string `json:"queries_hash"`
	DurationMs      int64  `json:"duration_ms"`
	ReportJSON      string `json:"report_json"`
}

func (s *Store) SaveEvalRun(rec EvalRunRecord) error {
	_, err := s.DB.Exec(`
		INSERT INTO eval_runs(run_id, ran_at, label, judge_model, judge_schema_hash, embed_model, turns_hash, queries_hash, duration_ms, report_json)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET label=excluded.label, report_json=excluded.report_json
	`, rec.RunID, rec.RanAt, rec.Label, rec.JudgeModel, rec.JudgeSchemaHash, rec.EmbedModel, rec.TurnsHash, rec.QueriesHash, rec.DurationMs, rec.ReportJSON)
	return err
}

func (s *Store) ListEvalRuns(limit int) ([]EvalRunRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.DB.Query(`
		SELECT run_id, ran_at, label, judge_model, judge_schema_hash, embed_model, turns_hash, queries_hash, duration_ms, report_json
		FROM eval_runs ORDER BY ran_at DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EvalRunRecord
	for rows.Next() {
		var r EvalRunRecord
		if err := rows.Scan(&r.RunID, &r.RanAt, &r.Label, &r.JudgeModel, &r.JudgeSchemaHash, &r.EmbedModel, &r.TurnsHash, &r.QueriesHash, &r.DurationMs, &r.ReportJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetSessionJudgments(sessionID string) (map[string][]Judgment, error) {
	return s.GetSessionJudgmentsFiltered(sessionID, "", "")
}

func (s *Store) GetSessionJudgmentsFiltered(sessionID, schemaSelector, preferredSchema string) (map[string][]Judgment, error) {
	rows, err := s.DB.Query(`
		SELECT j.turn_id, j.session_id, j.question_id, j.scalar_value, j.confidence, j.probs_json, j.model, j.schema_hash, j.judged_at
		FROM judgments j
		JOIN turns t ON t.turn_id = j.turn_id
		WHERE t.session_id = ?
		ORDER BY t.seq ASC, j.scalar_value DESC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := scanJudgments(rows)
	if err != nil {
		return nil, err
	}
	raw := make(map[string][]Judgment)
	for _, j := range list {
		raw[j.TurnID] = append(raw[j.TurnID], j)
	}
	out := make(map[string][]Judgment, len(raw))
	for tid, js := range raw {
		if filtered := FilterJudgmentsBySchema(js, schemaSelector, preferredSchema); len(filtered) > 0 {
			out[tid] = filtered
		}
	}
	return out, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanTurn(row scanner) (*Turn, error) {
	var t Turn
	var filesJSON, toolsJSON string
	var exitCode sql.NullInt64
	err := row.Scan(
		&t.RowID, &t.TurnID, &t.SessionID, &t.Seq, &t.ParentTurnID, &t.Role, &t.Timestamp,
		&t.Text, &t.ProseText, &t.ProseHash, &filesJSON, &toolsJSON, &exitCode,
		&t.TokenEst, &t.Repo, &t.Branch, &t.Worktree,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(filesJSON), &t.TouchedFiles)
	_ = json.Unmarshal([]byte(toolsJSON), &t.Tools)
	if exitCode.Valid {
		v := int(exitCode.Int64)
		t.LastExitCode = &v
	}
	return &t, nil
}

func scanTurns(rows *sql.Rows) ([]Turn, error) {
	var out []Turn
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func scanJudgments(rows *sql.Rows) ([]Judgment, error) {
	var out []Judgment
	for rows.Next() {
		var j Judgment
		var probsJSON string
		if err := rows.Scan(&j.TurnID, &j.SessionID, &j.QuestionID, &j.ScalarValue, &j.Confidence, &probsJSON, &j.Model, &j.SchemaHash, &j.JudgedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(probsJSON), &j.Probs)
		out = append(out, j)
	}
	return out, rows.Err()
}

func PackFloat32s(v []float32) []byte {
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

func UnpackFloat32s(b []byte) []float32 {
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}
