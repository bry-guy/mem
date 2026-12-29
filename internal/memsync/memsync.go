// Package memsync shares the Ledger between machines through S3-compatible buckets. Each machine appends immutable
// batches under events/<host>/ and reads what the others wrote; mem.db itself is never uploaded.
package memsync

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/store"
)

const (
	formatVersion = 1
	batchTurns    = 100
	batchBytes    = 8 << 20 // before compression
	maxBatchBytes = 512 << 20
	keyPrefix     = "events/"
	keySuffix     = ".jsonl.gz"
	// lookback re-lists recent keys on every pull, for an upload that reached the server after a later one.
	lookback = 15 * time.Minute
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type Syncer struct {
	St       *store.Store
	Cfg      config.SyncConfig
	VecModel string
	S3       Bucket
	Now      func() time.Time
}

type record struct {
	Version  int             `json:"v,omitempty"`
	Session  *store.Session  `json:"session,omitempty"`
	Turn     json.RawMessage `json:"synced_turn,omitempty"`
	Manifest *store.Manifest `json:"manifest,omitempty"`
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func validate(cfg config.SyncConfig) error {
	if !cfg.Enabled() {
		return errors.New("sync is not configured: set sync.host, sync.endpoint and sync.default_bucket or sync.repos in config.json")
	}
	if !validName.MatchString(cfg.Host) {
		return fmt.Errorf("sync.host %q must be lowercase letters, digits and dashes", cfg.Host)
	}
	for _, b := range buckets(cfg) {
		if !validName.MatchString(b) {
			return fmt.Errorf("sync bucket %q is not a valid name", b)
		}
	}
	return nil
}

func buckets(cfg config.SyncConfig) []string {
	out := slices.Clone(cfg.Pull)
	if cfg.DefaultBucket != "" {
		out = append(out, cfg.DefaultBucket)
	}
	for _, b := range cfg.Repos {
		if b != "" {
			out = append(out, b)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// PlanRow counts what a push would send from one repo to one bucket.
type PlanRow struct {
	Bucket   string `json:"bucket"`
	Repo     string `json:"repo"`
	Sessions int    `json:"sessions"`
	Turns    int    `json:"turns"`
	Redacted int    `json:"redacted"`
}

type work struct{ turns, manifests []store.SyncState }

// pending groups unsynced items by bucket. A session stays in the bucket it was first pushed to. Sessions with no bucket
// are left out.
func (s *Syncer) pending() (map[string]*work, error) {
	routes, err := s.St.SyncRoutes()
	if err != nil {
		return nil, err
	}
	turns, manifests, err := s.St.UnsyncedItems()
	if err != nil {
		return nil, err
	}
	out := map[string]*work{}
	target := func(it store.SyncState) *work {
		b, ok := routes[it.SessionID]
		if !ok {
			if b, ok = s.Cfg.Repos[it.Repo]; !ok {
				b = s.Cfg.DefaultBucket
			}
			routes[it.SessionID] = b
		}
		if b == "" {
			return &work{}
		}
		if out[b] == nil {
			out[b] = &work{}
		}
		return out[b]
	}
	for _, it := range turns {
		w := target(it)
		w.turns = append(w.turns, it)
	}
	for _, it := range manifests {
		w := target(it)
		w.manifests = append(w.manifests, it)
	}
	return out, nil
}

// Waiting counts the turns and manifests the next Push would send.
func (s *Syncer) Waiting() (turns, manifests int, err error) {
	byBucket, err := s.pending()
	for _, w := range byBucket {
		turns += len(w.turns)
		manifests += len(w.manifests)
	}
	return turns, manifests, err
}

// Plan reports what Push would send, without contacting the server.
func (s *Syncer) Plan() ([]PlanRow, error) {
	if err := validate(s.Cfg); err != nil {
		return nil, err
	}
	byBucket, err := s.pending()
	if err != nil {
		return nil, err
	}
	rows := map[[2]string]*PlanRow{}
	seen := map[string]bool{}
	for bucket, w := range byBucket {
		for _, it := range w.turns {
			k := [2]string{bucket, it.Repo}
			if rows[k] == nil {
				rows[k] = &PlanRow{Bucket: bucket, Repo: it.Repo}
			}
			r := rows[k]
			r.Turns++
			if !seen[it.SessionID] {
				seen[it.SessionID] = true
				r.Sessions++
			}
			t, err := s.St.GetTurn(it.ID)
			if err != nil {
				return nil, err
			}
			if t != nil {
				r.Redacted += redactTurn(t)
			}
		}
	}
	out := make([]PlanRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bucket != out[j].Bucket {
			return out[i].Bucket < out[j].Bucket
		}
		return out[i].Turns > out[j].Turns
	})
	return out, nil
}

// MoveRow counts what a move would send from one repo that is in one bucket now. From is "" for sessions never pushed.
type MoveRow struct {
	From     string `json:"from"`
	Repo     string `json:"repo"`
	Sessions int    `json:"sessions"`
	Turns    int    `json:"turns"`
	Redacted int    `json:"redacted"`
}

// PlanMove selects this machine's sessions by repo or session id (or unique id prefix) that aren't in bucket to yet.
func (s *Syncer) PlanMove(to string, repos, sessions []string) (ids []string, plan []MoveRow, err error) {
	if err := validate(s.Cfg); err != nil {
		return nil, nil, err
	}
	if !slices.Contains(buckets(s.Cfg), to) {
		return nil, nil, fmt.Errorf("bucket %q is not in this machine's sync config (have %s)", to, strings.Join(buckets(s.Cfg), ", "))
	}
	if len(repos) == 0 && len(sessions) == 0 {
		return nil, nil, errors.New("name at least one repo or session to move")
	}
	local, err := s.St.LocalSessionRepos()
	if err != nil {
		return nil, nil, err
	}
	routes, err := s.St.SyncRoutes()
	if err != nil {
		return nil, nil, err
	}
	picked := map[string]bool{}
	pick := func(what string, match func(id, repo string) bool) (n int, err error) {
		for id, repo := range local {
			if match(id, repo) {
				picked[id] = true
				n++
			}
		}
		if n == 0 {
			return 0, fmt.Errorf("no session on this machine matches %s", what)
		}
		return n, nil
	}
	for _, r := range repos {
		if _, err := pick("repo "+strconv.Quote(r), func(_, repo string) bool { return repo == r }); err != nil {
			return nil, nil, err
		}
	}
	for _, want := range sessions {
		if _, ok := local[want]; ok {
			picked[want] = true
			continue
		}
		n, err := pick("session "+strconv.Quote(want), func(id, _ string) bool { return want != "" && strings.HasPrefix(id, want) })
		if err != nil {
			return nil, nil, err
		}
		if n > 1 {
			return nil, nil, fmt.Errorf("session %q matches %d sessions; use more of the id", want, n)
		}
	}

	rows := map[[2]string]*MoveRow{}
	for _, id := range sortedKeys(picked) {
		if routes[id] == to {
			continue
		}
		ids = append(ids, id)
		k := [2]string{routes[id], local[id]}
		if rows[k] == nil {
			rows[k] = &MoveRow{From: routes[id], Repo: local[id]}
		}
		turns, err := s.St.GetSessionTurns(id)
		if err != nil {
			return nil, nil, err
		}
		rows[k].Sessions++
		rows[k].Turns += len(turns)
		for i := range turns {
			rows[k].Redacted += redactTurn(&turns[i])
		}
	}
	for _, r := range rows {
		plan = append(plan, *r)
	}
	sort.Slice(plan, func(i, j int) bool {
		if plan[i].Repo != plan[j].Repo {
			return plan[i].Repo < plan[j].Repo
		}
		return plan[i].From < plan[j].From
	})
	return ids, plan, nil
}

// Push queues changed items as batch files on disk, then uploads the queue in order. A batch keeps its name and bytes
// until it is uploaded, so retrying after an unclear failure can only write the same object again.
func (s *Syncer) Push(ctx context.Context) (sent int, err error) {
	if err := validate(s.Cfg); err != nil {
		return 0, err
	}
	if n, err := s.flush(ctx); err != nil {
		return n, err
	}
	byBucket, err := s.pending()
	if err != nil {
		return 0, err
	}
	for _, bucket := range sortedKeys(byBucket) {
		w := byBucket[bucket]
		for len(w.turns) > 0 || len(w.manifests) > 0 {
			if err := s.queue(bucket, w); err != nil {
				return sent, err
			}
			n, err := s.flush(ctx)
			sent += n
			if err != nil {
				return sent, err
			}
		}
	}
	return sent, nil
}

func (s *Syncer) outbox(bucket string) string {
	return filepath.Join(s.St.HomeDir, "sync", "outbox", bucket)
}

// queue moves one batch of w into bucket's outbox.
func (s *Syncer) queue(bucket string, w *work) error {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	size := 0
	write := func(r record) error {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		size += len(b) + 1
		_, err = zw.Write(append(b, '\n'))
		return err
	}
	if err := write(record{Version: formatVersion}); err != nil {
		return err
	}
	sessions := map[string]bool{}
	addSession := func(id string) error {
		if sessions[id] {
			return nil
		}
		sessions[id] = true
		sess, err := s.St.GetSession(id)
		if err != nil || sess == nil {
			return err
		}
		return write(record{Session: sess})
	}

	var done []store.SyncState
	for len(w.turns) > 0 && len(done) < batchTurns && size < batchBytes {
		it := w.turns[0]
		w.turns = w.turns[1:]
		done = append(done, it)
		t, err := s.St.LoadSyncedTurn(it.ID, s.VecModel)
		if err != nil {
			return err
		}
		if t == nil { // re-ingested away since it was listed
			continue
		}
		redactTurn(&t.Turn)
		if err := addSession(it.SessionID); err != nil {
			return err
		}
		raw, err := json.Marshal(t)
		if err != nil {
			return err
		}
		if err := write(record{Turn: raw}); err != nil {
			return err
		}
	}
	for len(w.turns) == 0 && len(w.manifests) > 0 && len(done) < batchTurns && size < batchBytes {
		it := w.manifests[0]
		w.manifests = w.manifests[1:]
		done = append(done, it)
		m, err := s.St.GetManifest(strings.TrimPrefix(it.ID, "manifest:"))
		if err != nil {
			return err
		}
		if m == nil {
			continue
		}
		if m, err = redactManifest(m); err != nil {
			return err
		}
		if err := addSession(it.SessionID); err != nil {
			return err
		}
		if err := write(record{Manifest: m}); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}

	seq, err := s.nextSeq(bucket)
	if err != nil {
		return err
	}
	dir := s.outbox(bucket)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := filepath.Join(dir, seq+keySuffix)
	if err := writeFileSync(name, buf.Bytes()); err != nil {
		return err
	}
	return s.St.MarkPushed(bucket, done)
}

func redactManifest(m *store.Manifest) (*store.Manifest, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	clean, n := Redact(string(b))
	if n == 0 {
		return m, nil
	}
	var out store.Manifest
	if err := json.Unmarshal([]byte(clean), &out); err != nil {
		return nil, fmt.Errorf("redact manifest %s: %w", m.ManifestID, err)
	}
	return &out, nil
}

// nextSeq names batches by time, and always after the previous one even if the clock went back.
func (s *Syncer) nextSeq(bucket string) (string, error) {
	metaKey := "sync_seq:" + bucket
	prev, _, err := s.St.GetMeta(metaKey)
	if err != nil {
		return "", err
	}
	last, _ := strconv.ParseInt(prev, 10, 64)
	seq := fmt.Sprintf("%013d", max(s.now().UnixMilli(), last+1))
	return seq, s.St.SetMeta(metaKey, seq)
}

func writeFileSync(name string, b []byte) error {
	f, err := os.OpenFile(name+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

func (s *Syncer) flush(ctx context.Context) (int, error) {
	sent := 0
	for _, bucket := range s.outboxBuckets() {
		files, err := filepath.Glob(filepath.Join(s.outbox(bucket), "*"+keySuffix))
		if err != nil {
			return sent, err
		}
		sort.Strings(files)
		for _, f := range files {
			body, err := os.ReadFile(f)
			if err != nil {
				return sent, err
			}
			key := keyPrefix + s.Cfg.Host + "/" + filepath.Base(f)
			if err := s.S3.Put(ctx, bucket, key, body); err != nil {
				return sent, fmt.Errorf("upload %s/%s: %w", bucket, key, err)
			}
			if err := os.Remove(f); err != nil {
				return sent, err
			}
			sent++
		}
	}
	return sent, nil
}

func (s *Syncer) outboxBuckets() []string {
	entries, _ := os.ReadDir(filepath.Join(s.St.HomeDir, "sync", "outbox"))
	var out []string
	for _, e := range entries {
		if e.IsDir() && validName.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

// Queued counts batches waiting to upload.
func (s *Syncer) Queued() int {
	n := 0
	for _, b := range s.outboxBuckets() {
		files, _ := filepath.Glob(filepath.Join(s.outbox(b), "*"+keySuffix))
		n += len(files)
	}
	return n
}

// Pull applies batches other machines wrote. With restore it also reads this machine's own, for a lost mem home.
func (s *Syncer) Pull(ctx context.Context, restore bool) (turns int, err error) {
	if err := validate(s.Cfg); err != nil {
		return 0, err
	}
	var errs []error
	for _, bucket := range buckets(s.Cfg) {
		n, err := s.pullBucket(ctx, bucket, restore)
		turns += n
		if err != nil {
			errs = append(errs, fmt.Errorf("pull %s: %w", bucket, err))
		}
	}
	return turns, errors.Join(errs...)
}

func (s *Syncer) pullBucket(ctx context.Context, bucket string, restore bool) (int, error) {
	hosts, err := s.S3.Dirs(ctx, bucket, keyPrefix)
	if err != nil {
		return 0, err
	}
	turns := 0
	for _, host := range hosts {
		if !validName.MatchString(host) || (host == s.Cfg.Host && !restore) {
			continue
		}
		prefix := keyPrefix + host + "/"
		cursor, err := s.St.SyncCursor(bucket, prefix)
		if err != nil {
			return turns, err
		}
		keys, err := s.S3.List(ctx, bucket, prefix, rewind(cursor, prefix))
		if err != nil {
			return turns, err
		}
		for _, key := range keys {
			if !strings.HasSuffix(key, keySuffix) {
				continue
			}
			if done, err := s.St.SyncApplied(bucket, key); err != nil {
				return turns, err
			} else if done {
				continue
			}
			body, err := s.S3.Get(ctx, bucket, key)
			if err != nil {
				return turns, fmt.Errorf("download %s: %w", key, err)
			}
			batch, err := decode(body)
			if err != nil {
				return turns, fmt.Errorf("read %s: %w", key, err)
			}
			n, err := s.St.ApplySynced(bucket, key, host, s.VecModel, batch)
			if err != nil {
				return turns, fmt.Errorf("apply %s: %w", key, err)
			}
			turns += n
		}
	}
	return turns, nil
}

// rewind returns the key to list after: cursor moved back by lookback.
func rewind(cursor, prefix string) string {
	ms, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(cursor, prefix), keySuffix), 10, 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s%013d", prefix, max(0, ms-lookback.Milliseconds()))
}

func decode(body []byte) (store.SyncBatch, error) {
	var b store.SyncBatch
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return b, err
	}
	dec := json.NewDecoder(bufio.NewReader(io.LimitReader(zr, maxBatchBytes)))
	for first := true; ; first = false {
		var r record
		if err := dec.Decode(&r); err == io.EOF && !first {
			return b, nil
		} else if err != nil {
			return b, err
		}
		if first && r.Version != formatVersion {
			return b, fmt.Errorf("batch format %d is not supported by this mem (wants %d); update mem", r.Version, formatVersion)
		}
		if r.Session != nil {
			b.Sessions = append(b.Sessions, *r.Session)
		}
		if r.Turn != nil {
			var t store.SyncedTurn
			if err := json.Unmarshal(r.Turn, &t); err != nil {
				return b, err
			}
			b.Turns = append(b.Turns, t)
		}
		if r.Manifest != nil {
			b.Manifests = append(b.Manifests, *r.Manifest)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
