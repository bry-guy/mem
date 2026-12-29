package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/prose"
)

// SyncedTurn is one turn with everything derived from it, so another machine can use it without judging or embedding.
type SyncedTurn struct {
	Turn      Turn       `json:"turn"`
	Judgments []Judgment `json:"judgments,omitempty"`
	VecModel  string     `json:"vec_model,omitempty"`
	Vecs      [][]byte   `json:"vecs,omitempty"` // little-endian float32, one per prose.Chunks(turn.text), in order
}

// SyncBatch is the content of one synced object.
type SyncBatch struct {
	Sessions  []Session
	Turns     []SyncedTurn
	Manifests []Manifest
}

// SyncState describes a local turn or manifest as it is now. Fingerprint changes whenever the item must be sent again.
type SyncState struct {
	ID, SessionID, Repo, Fingerprint string
}

func (s *Store) migrateSync() error {
	for _, table := range []string{"sessions", "turns", "manifests"} {
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'origin'`, table).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := s.DB.Exec(`ALTER TABLE ` + table + ` ADD COLUMN origin TEXT NOT NULL DEFAULT ''`); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") { // another mem process added it first
			return fmt.Errorf("add %s.origin: %w", table, err)
		}
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS sync_pushed (id TEXT PRIMARY KEY, fingerprint TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sync_route (session_id TEXT PRIMARY KEY, bucket TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sync_applied (bucket TEXT NOT NULL, key TEXT NOT NULL, applied_at TEXT NOT NULL, PRIMARY KEY(bucket, key))`,
	} {
		if _, err := s.DB.Exec(stmt); err != nil {
			return fmt.Errorf("migrate sync: %w", err)
		}
	}
	return nil
}

// UnsyncedItems returns this machine's turns and manifests that changed since they were last pushed, oldest first.
func (s *Store) UnsyncedItems() (turns, manifests []SyncState, err error) {
	hasVec := map[string]bool{}
	vecModel, _, err := s.GetMeta("vec_model")
	if err != nil {
		return nil, nil, err
	}
	if s.HasVecTable() {
		ids, err := s.strings(`SELECT chunk_id FROM turns_vec`)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range ids {
			if turnID, ok := strings.CutSuffix(id, "#0"); ok {
				hasVec[turnID] = true
			}
		}
	}
	turns, err = s.syncStates(`
		SELECT t.turn_id, t.session_id, s.repo,
		       t.prose_hash || '|' || octet_length(t.text) || '|' || t.seq || '|' || COALESCE(t.last_exit_code, '') || '|' || COALESCE(j.sig, ''),
		       COALESCE(p.fingerprint, '')
		FROM turns t
		JOIN sessions s ON s.session_id = t.session_id
		LEFT JOIN (SELECT turn_id, COUNT(*) || '|' || MAX(judged_at) AS sig FROM judgments GROUP BY turn_id) j ON j.turn_id = t.turn_id
		LEFT JOIN sync_pushed p ON p.id = t.turn_id
		WHERE t.origin = '' AND s.origin = ''
		ORDER BY t.ts, t.session_id, t.seq`, func(id string) string {
		if hasVec[id] {
			return "|" + vecModel
		}
		return ""
	})
	if err != nil {
		return nil, nil, err
	}
	manifests, err = s.syncStates(`
		SELECT 'manifest:' || m.manifest_id, m.session_id, s.repo, m.status || '|' || m.created_at || '|' || octet_length(m.raw_json), COALESCE(p.fingerprint, '')
		FROM manifests m
		JOIN sessions s ON s.session_id = m.session_id AND s.origin = ''
		LEFT JOIN sync_pushed p ON p.id = 'manifest:' || m.manifest_id
		WHERE m.origin = ''
		ORDER BY m.created_at`, func(string) string { return "" })
	return turns, manifests, err
}

func (s *Store) syncStates(query string, suffix func(id string) string) ([]SyncState, error) {
	rows, err := s.DB.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncState
	for rows.Next() {
		var it SyncState
		var pushed string
		if err := rows.Scan(&it.ID, &it.SessionID, &it.Repo, &it.Fingerprint, &pushed); err != nil {
			return nil, err
		}
		it.Fingerprint += suffix(it.ID)
		if it.Fingerprint != pushed {
			out = append(out, it)
		}
	}
	return out, rows.Err()
}

func (s *Store) strings(query string, args ...any) ([]string, error) {
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SyncRoutes returns the bucket each already-pushed session went to.
func (s *Store) SyncRoutes() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT session_id, bucket FROM sync_route`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, bucket string
		if err := rows.Scan(&id, &bucket); err != nil {
			return nil, err
		}
		out[id] = bucket
	}
	return out, rows.Err()
}

// MarkPushed records that items are queued for bucket and fixes their sessions to it.
func (s *Store) MarkPushed(bucket string, items []SyncState) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, it := range items {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO sync_pushed(id, fingerprint) VALUES(?, ?)`, it.ID, it.Fingerprint); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO sync_route(session_id, bucket) VALUES(?, ?)`, it.SessionID, bucket); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LocalSessionRepos returns the repo of every session that belongs to this machine.
func (s *Store) LocalSessionRepos() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT session_id, repo FROM sessions WHERE origin = ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, repo string
		if err := rows.Scan(&id, &repo); err != nil {
			return nil, err
		}
		out[id] = repo
	}
	return out, rows.Err()
}

// MoveSessions fixes sessions to bucket and forgets that their items were pushed, so the next push sends all of them.
func (s *Store) MoveSessions(bucket string, sessionIDs []string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range sessionIDs {
		for _, stmt := range []string{
			`DELETE FROM sync_pushed WHERE id IN (SELECT turn_id FROM turns WHERE session_id = ?)`,
			`DELETE FROM sync_pushed WHERE id IN (SELECT 'manifest:' || manifest_id FROM manifests WHERE session_id = ?)`,
		} {
			if _, err := tx.Exec(stmt, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO sync_route(session_id, bucket) VALUES(?, ?)`, id, bucket); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadSyncedTurn returns a turn with its judgments and, when every chunk is cached, its vectors.
func (s *Store) LoadSyncedTurn(turnID, vecModel string) (*SyncedTurn, error) {
	t, err := s.GetTurn(turnID)
	if err != nil || t == nil {
		return nil, err
	}
	t.RowID = 0
	out := &SyncedTurn{Turn: *t}
	rows, err := s.DB.Query(`SELECT turn_id, session_id, question_id, scalar_value, confidence, probs_json, model, schema_hash, judged_at
		FROM judgments WHERE turn_id = ? ORDER BY model, schema_hash, question_id`, turnID)
	if err != nil {
		return nil, err
	}
	out.Judgments, err = scanJudgments(rows)
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	for _, c := range prose.Chunks(t.Text) {
		v, ok, err := s.GetVecCache(prose.Hash(c), vecModel)
		if err != nil {
			return nil, err
		}
		if !ok {
			return out, nil
		}
		out.Vecs = append(out.Vecs, PackFloat32s(v))
	}
	if len(out.Vecs) > 0 {
		out.VecModel = vecModel
	}
	return out, nil
}

// GetManifest returns one manifest revision, or nil.
func (s *Store) GetManifest(id string) (*Manifest, error) {
	var raw string
	if err := s.DB.QueryRow(`SELECT raw_json FROM manifests WHERE manifest_id = ?`, id).Scan(&raw); err == sql.ErrNoRows {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var m Manifest
	return &m, json.Unmarshal([]byte(raw), &m)
}

// SyncCursor returns the greatest key applied from prefix in bucket, or "".
func (s *Store) SyncCursor(bucket, prefix string) (string, error) {
	var key sql.NullString
	err := s.DB.QueryRow(`SELECT MAX(key) FROM sync_applied WHERE bucket = ? AND key >= ? AND key < ?`, bucket, prefix, prefix+"\uffff").Scan(&key)
	return key.String, err
}

func (s *Store) SyncApplied(bucket, key string) (bool, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM sync_applied WHERE bucket = ? AND key = ?`, bucket, key).Scan(&n)
	return n > 0, err
}

// ApplySynced stores a batch written by host and records its key, all in one transaction. It never changes a session,
// turn, judgment or manifest that belongs to this machine. Vectors made by a model other than vecModel are dropped.
func (s *Store) ApplySynced(bucket, key, host, vecModel string, b SyncBatch) (int, error) {
	for _, t := range b.Turns { // vec0's DDL can't run inside the transaction below
		if t.VecModel == vecModel && len(t.Vecs) > 0 && !s.HasVecTable() {
			recreated, err := s.EnsureVecTable(vecModel, len(t.Vecs[0])/4)
			if err != nil {
				return 0, err
			}
			if recreated {
				_, _ = s.HydrateVecFromCache(vecModel)
			}
			break
		}
	}
	hasVec := s.HasVecTable()
	curModel, _, err := s.GetMeta("vec_model")
	if err != nil {
		return 0, err
	}
	curDims, _, err := s.GetMeta("vec_dims")
	if err != nil {
		return 0, err
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, v := range b.Sessions {
		if _, err := tx.Exec(`
			INSERT INTO sessions(session_id, harness, parent_session_id, repo, cwd, branch, worktree, started_at, updated_at, source_path, origin)
			VALUES(?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET
				repo=excluded.repo, cwd=excluded.cwd, branch=excluded.branch, worktree=excluded.worktree,
				updated_at=excluded.updated_at, source_path=excluded.source_path, origin=excluded.origin
			WHERE sessions.origin != ''`,
			v.SessionID, v.Harness, v.ParentSessionID, v.Repo, v.Cwd, v.Branch, v.Worktree, v.StartedAt, v.UpdatedAt,
			host+":"+v.SourcePath, host); err != nil {
			return 0, fmt.Errorf("sync session %s: %w", v.SessionID, err)
		}
	}

	applied := 0
	for _, st := range b.Turns {
		t := st.Turn
		var origin, oldText string
		err := tx.QueryRow(`SELECT origin, text FROM turns WHERE turn_id = ?`, t.TurnID).Scan(&origin, &oldText)
		isNew := err == sql.ErrNoRows
		switch {
		case err == nil && origin == "":
			continue
		case err != nil && !isNew:
			return 0, err
		}
		if t.TouchedFiles == nil {
			t.TouchedFiles = []string{}
		}
		if t.Tools == nil {
			t.Tools = []ToolSummary{}
		}
		files, _ := json.Marshal(t.TouchedFiles)
		tools, _ := json.Marshal(t.Tools)
		var exit any
		if t.LastExitCode != nil {
			exit = *t.LastExitCode
		}
		if _, err := tx.Exec(`
			INSERT OR REPLACE INTO turns(turn_id, session_id, seq, parent_turn_id, role, ts, text, prose_text, prose_hash, touched_files_json, tools_json, last_exit_code, token_est, repo, branch, worktree, origin)
			VALUES(?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.TurnID, t.SessionID, t.Seq, t.ParentTurnID, t.Role, t.Timestamp, t.Text, t.ProseText, t.ProseHash,
			string(files), string(tools), exit, t.TokenEst, t.Repo, t.Branch, t.Worktree, host); err != nil {
			return 0, fmt.Errorf("sync turn %s: %w", t.TurnID, err)
		}
		// turns_fts has no index on turn_id, so a delete reads all of it. Most resends only add judgments or vectors.
		if !isNew && oldText != t.Text {
			if _, err := tx.Exec(`DELETE FROM turns_fts WHERE turn_id = ?`, t.TurnID); err != nil {
				return 0, err
			}
		}
		if isNew || oldText != t.Text {
			if _, err := tx.Exec(`INSERT INTO turns_fts(turn_id, session_id, repo, text, touched_files) VALUES(?, ?, ?, ?, ?)`,
				t.TurnID, t.SessionID, t.Repo, t.Text, strings.Join(t.TouchedFiles, " ")); err != nil {
				return 0, err
			}
		}
		for _, j := range st.Judgments {
			probs, _ := json.Marshal(j.Probs)
			if _, err := tx.Exec(`INSERT OR REPLACE INTO judgments(turn_id, session_id, question_id, scalar_value, confidence, probs_json, model, schema_hash, judged_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`, t.TurnID, t.SessionID, j.QuestionID, j.ScalarValue, j.Confidence, string(probs), j.Model, j.SchemaHash, j.JudgedAt); err != nil {
				return 0, err
			}
		}
		if err := applyVecs(tx, st, vecModel, curModel, curDims, hasVec); err != nil {
			return 0, fmt.Errorf("sync vectors %s: %w", t.TurnID, err)
		}
		applied++
	}

	for _, m := range b.Manifests {
		contract, _ := json.Marshal(m.Contract)
		anchors, _ := json.Marshal(m.Anchors)
		raw, _ := json.Marshal(m)
		if _, err := tx.Exec(`
			INSERT INTO manifests(manifest_id, session_id, revision, status, repo, branch, created_at, contract_json, anchors_json, raw_json, origin)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(manifest_id) DO UPDATE SET status=excluded.status, contract_json=excluded.contract_json,
				anchors_json=excluded.anchors_json, raw_json=excluded.raw_json
			WHERE manifests.origin != ''`,
			m.ManifestID, m.SessionID, m.Revision, m.Status, m.Repo, m.Branch, m.CreatedAt, string(contract), string(anchors), string(raw), host); err != nil {
			return 0, fmt.Errorf("sync manifest %s: %w", m.ManifestID, err)
		}
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO sync_applied(bucket, key, applied_at) VALUES(?, ?, ?)`, bucket, key, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return 0, err
	}
	return applied, tx.Commit()
}

func applyVecs(tx *sql.Tx, st SyncedTurn, vecModel, curModel, curDims string, hasVec bool) error {
	chunks := prose.Chunks(st.Turn.Text)
	if st.VecModel != vecModel || len(st.Vecs) == 0 || len(st.Vecs) != len(chunks) {
		return nil
	}
	indexable := hasVec && curModel == vecModel
	now := time.Now().UTC().Format(time.RFC3339)
	for i, blob := range st.Vecs {
		if len(blob) == 0 || len(blob)%4 != 0 {
			return nil
		}
		if fmt.Sprint(len(blob)/4) != curDims {
			indexable = false
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO vec_cache(content_hash, model_id, dims, vec, created_at) VALUES(?, ?, ?, ?, ?)`,
			prose.Hash(chunks[i]), vecModel, len(blob)/4, blob, now); err != nil {
			return err
		}
	}
	if !indexable {
		return nil
	}
	getExisting, err := tx.Prepare(`SELECT repo, embedding FROM turns_vec WHERE chunk_id = ?`)
	if err != nil {
		return err
	}
	defer getExisting.Close()
	if turnVecsUnchanged(getExisting, st.Turn.TurnID, st.Turn.Repo, st.Vecs) {
		return nil
	}
	for i := 0; ; i++ {
		r, err := tx.Exec(`DELETE FROM turns_vec WHERE chunk_id = ?`, ChunkID(st.Turn.TurnID, i))
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			break
		}
	}
	for i, blob := range st.Vecs {
		if _, err := tx.Exec(`INSERT INTO turns_vec(chunk_id, repo, embedding) VALUES(?, ?, ?)`, ChunkID(st.Turn.TurnID, i), st.Turn.Repo, blob); err != nil {
			return err
		}
	}
	return nil
}

// SyncedTurnCounts returns how many turns came from each other machine.
func (s *Store) SyncedTurnCounts() (map[string]int, error) {
	rows, err := s.DB.Query(`SELECT origin, COUNT(*) FROM turns WHERE origin != '' GROUP BY origin`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var host string
		var n int
		if err := rows.Scan(&host, &n); err != nil {
			return nil, err
		}
		out[host] = n
	}
	return out, rows.Err()
}
