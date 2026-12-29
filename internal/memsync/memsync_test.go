package memsync

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

const model = "test-model"

type fakeS3 struct {
	objects map[string][]byte // "bucket/key"
	putErr  error
	lostAck bool // store the object, then report failure
	puts    []string
}

func (f *fakeS3) Put(_ context.Context, bucket, key string, body []byte) error {
	if f.putErr != nil {
		return f.putErr
	}
	f.puts = append(f.puts, bucket+"/"+key)
	f.objects[bucket+"/"+key] = slices.Clone(body)
	if f.lostAck {
		f.lostAck = false
		return errors.New("connection reset")
	}
	return nil
}

func (f *fakeS3) Get(_ context.Context, bucket, key string) ([]byte, error) {
	b, ok := f.objects[bucket+"/"+key]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}

func (f *fakeS3) List(_ context.Context, bucket, prefix, after string) ([]string, error) {
	var out []string
	for k := range f.objects {
		key, ok := strings.CutPrefix(k, bucket+"/")
		if ok && strings.HasPrefix(key, prefix) && key > after {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeS3) Dirs(ctx context.Context, bucket, prefix string) ([]string, error) {
	keys, _ := f.List(ctx, bucket, prefix, "")
	var out []string
	for _, k := range keys {
		out = append(out, strings.SplitN(strings.TrimPrefix(k, prefix), "/", 2)[0])
	}
	return slices.Compact(out), nil
}

func machine(t *testing.T, s3 Bucket, host string) *Syncer {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.SyncConfig{Host: host, Endpoint: "http://fake", DefaultBucket: "mem-tau"}
	if host == "mac" {
		cfg.DefaultBucket = "mem-personal"
		cfg.Repos = map[string]string{"mem": "mem-tau"}
	}
	return &Syncer{St: st, Cfg: cfg, VecModel: model, S3: s3}
}

func turn(session, id, text string, seq int) store.Turn {
	p := prose.Strip(text)
	return store.Turn{TurnID: session + ":" + id, SessionID: session, Seq: seq, Role: "user", Timestamp: "2026-12-26T00:00:00Z",
		Text: text, ProseText: p, ProseHash: prose.Hash(p), Repo: "mem"}
}

func ingest(t *testing.T, s *Syncer, session, repo string, turns ...store.Turn) {
	t.Helper()
	check(t, s.St.UpsertSessionAndTurns(store.Session{SessionID: session, Harness: "pi", Repo: repo, StartedAt: "2026-12-26T00:00:00Z",
		UpdatedAt: "2026-12-26T00:00:00Z", SourcePath: "/sessions/" + session + ".jsonl"}, turns))
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func push(t *testing.T, s *Syncer) int {
	t.Helper()
	n, err := s.Push(context.Background())
	check(t, err)
	return n
}

func pull(t *testing.T, s *Syncer) int {
	t.Helper()
	n, err := s.Pull(context.Background(), false)
	check(t, err)
	return n
}

func text(t *testing.T, s *Syncer, id string) string {
	t.Helper()
	got, err := s.St.GetTurn(id)
	check(t, err)
	if got == nil {
		return ""
	}
	return got.Text
}

func TestTurnArrivesWithScoresVectorsAndManifest(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	tn := turn("s1", "a", "garage buckets are the trust boundary", 1)
	ingest(t, mac, "s1", "mem", tn)
	check(t, mac.St.AppendJudgments([]store.Judgment{{TurnID: tn.TurnID, SessionID: "s1", QuestionID: "commits_decision", ScalarValue: 0.9, Model: "j", SchemaHash: "3", JudgedAt: "2026-12-26T00:00:01Z"}}, false))
	vec := []float32{0.6, 0.8}
	_, err := mac.St.EnsureVecTable(model, 2)
	check(t, err)
	check(t, mac.St.PutVecCache(tn.ProseHash, model, vec))
	check(t, mac.St.ReplaceTurnVecs(map[string][][]float32{tn.TurnID: {vec}}))
	_, err = mac.St.SaveManifest(store.Manifest{SessionID: "s1", Status: "DONE"}, false)
	check(t, err)

	push(t, mac)
	if n := pull(t, tau); n != 1 {
		t.Fatalf("tau received %d turns, want 1", n)
	}
	js, err := tau.St.GetTurnJudgments(tn.TurnID)
	check(t, err)
	if len(js) != 1 || js[0].ScalarValue != 0.9 {
		t.Fatalf("judgments = %+v", js)
	}
	var indexed, fts int
	check(t, tau.St.DB.QueryRow(`SELECT COUNT(*) FROM turns_vec WHERE chunk_id = ?`, store.ChunkID(tn.TurnID, 0)).Scan(&indexed))
	check(t, tau.St.DB.QueryRow(`SELECT COUNT(*) FROM turns_fts WHERE turns_fts MATCH 'garage'`).Scan(&fts))
	if indexed != 1 || fts != 1 {
		t.Fatalf("indexed vectors = %d, word index rows = %d, want 1 and 1", indexed, fts)
	}
	m, err := tau.St.LatestManifest("s1")
	check(t, err)
	if m == nil || m.Status != "DONE" {
		t.Fatalf("manifest = %+v", m)
	}
	if n := push(t, tau); n != 0 {
		t.Fatalf("tau sent %d batches of what it received, want 0", n)
	}
	if n := push(t, mac); n != 0 {
		t.Fatalf("mac sent %d batches with nothing changed, want 0", n)
	}
	if n := pull(t, tau); n != 0 {
		t.Fatalf("second pull applied %d turns, want 0", n)
	}
}

func TestUnlistedRepoNeverReachesTheSharedBucket(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "private", "personal-finances", turn("private", "a", "account balance", 1))
	ingest(t, mac, "norepo", "", turn("norepo", "a", "no repo", 1))
	push(t, mac)
	for _, p := range s3.puts {
		if !strings.HasPrefix(p, "mem-personal/events/mac/") {
			t.Fatalf("private history was sent to %s", p)
		}
	}
	if n := pull(t, tau); n != 0 {
		t.Fatalf("tau received %d private turns", n)
	}
	// Once private, a session stays private even if its repo is listed later.
	mac.Cfg.Repos["personal-finances"] = "mem-tau"
	ingest(t, mac, "private", "personal-finances", turn("private", "a", "account balance", 1), turn("private", "b", "more", 2))
	push(t, mac)
	if n := pull(t, tau); n != 0 {
		t.Fatalf("tau received %d turns of a session that was already private", n)
	}
}

func TestMoveSharesOnlyTheChosenHistory(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "swarm-1", "swarm", turn("swarm-1", "a", "use one agent by default", 1), turn("swarm-1", "b", "token ghp_"+strings.Repeat("a", 36), 2))
	ingest(t, mac, "home-1", "brain", turn("home-1", "a", "the swarm chat", 1))
	ingest(t, mac, "home-2", "brain", turn("home-2", "a", "private", 1))
	_, err := mac.St.SaveManifest(store.Manifest{SessionID: "swarm-1", Status: "DONE", Contract: store.ManifestContract{Goal: "bounds"}}, false)
	check(t, err)
	push(t, mac)
	if n := pull(t, tau); n != 0 {
		t.Fatalf("tau received %d private turns", n)
	}

	ids, plan, err := mac.PlanMove("mem-tau", []string{"swarm"}, []string{"home-1"})
	check(t, err)
	if !slices.Equal(ids, []string{"home-1", "swarm-1"}) || len(plan) != 2 ||
		plan[1] != (MoveRow{From: "mem-personal", Repo: "swarm", Sessions: 1, Turns: 2, Redacted: 1}) {
		t.Fatalf("ids %v, plan %+v", ids, plan)
	}
	if push(t, mac) != 0 {
		t.Fatal("planning a move sent something")
	}
	check(t, mac.St.MoveSessions("mem-tau", ids))
	push(t, mac)
	if n := pull(t, tau); n != 3 {
		t.Errorf("tau received %d turns, want 3", n)
	}
	if text(t, tau, "home-2:a") != "" {
		t.Error("a session that wasn't chosen was shared")
	}
	if got := text(t, tau, "swarm-1:b"); got == "" || strings.Contains(got, "ghp_") {
		t.Errorf("moved turn = %q, want it present and redacted", got)
	}
	if m, err := tau.St.LatestManifest("swarm-1"); err != nil || m == nil {
		t.Errorf("manifest didn't move: %v, %v", m, err)
	}

	ingest(t, mac, "swarm-1", "swarm", turn("swarm-1", "a", "use one agent by default", 1), turn("swarm-1", "c", "later", 3))
	push(t, mac)
	if pull(t, tau); text(t, tau, "swarm-1:c") != "later" {
		t.Error("later turns of a moved session didn't follow it")
	}
	if ids, _, err := mac.PlanMove("mem-tau", []string{"swarm"}, nil); err != nil || len(ids) != 0 {
		t.Errorf("second move = %v, %v; want nothing left", ids, err)
	}
}

func TestMoveRefusesAmbiguousOrUnknownTargets(t *testing.T) {
	mac := machine(t, &fakeS3{objects: map[string][]byte{}}, "mac")
	ingest(t, mac, "home-1", "brain", turn("home-1", "a", "x", 1))
	ingest(t, mac, "home-2", "brain", turn("home-2", "a", "y", 1))
	for name, try := range map[string]struct {
		to              string
		repos, sessions []string
	}{
		"bucket not configured": {"mem-typo", []string{"brain"}, nil},
		"nothing named":         {"mem-tau", nil, nil},
		"unknown repo":          {"mem-tau", []string{"switchboard"}, nil},
		"ambiguous session":     {"mem-tau", nil, []string{"home-"}},
		"empty session":         {"mem-tau", nil, []string{""}},
	} {
		if ids, _, err := mac.PlanMove(try.to, try.repos, try.sessions); err == nil {
			t.Errorf("%s: selected %v, want an error", name, ids)
		}
	}
}

func TestUnlistedRepoStaysLocalWithoutADefaultBucket(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	tau.Cfg.DefaultBucket, tau.Cfg.Repos = "", map[string]string{"mem": "mem-tau"}
	ingest(t, tau, "other", "brain", turn("other", "a", "not shared", 1))
	ingest(t, tau, "s1", "mem", turn("s1", "a", "shared", 1))
	turns, _, err := tau.Waiting()
	check(t, err)
	if turns != 1 {
		t.Fatalf("%d turns waiting, want only the listed repo's 1", turns)
	}
	push(t, tau)
	if n := pull(t, mac); n != 1 {
		t.Fatalf("mac received %d turns, want 1", n)
	}
	if got := text(t, mac, "s1:a"); got != "shared" {
		t.Fatalf("mac has %q", got)
	}
}

func TestChangedTurnIsSentAgain(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "half an ans", 1))
	push(t, mac)
	pull(t, tau)
	ingest(t, mac, "s1", "mem", turn("s1", "a", "half an answer, now whole", 1))
	push(t, mac)
	pull(t, tau)
	if got := text(t, tau, "s1:a"); got != "half an answer, now whole" {
		t.Fatalf("tau has %q", got)
	}
	var rows int
	check(t, tau.St.DB.QueryRow(`SELECT COUNT(*) FROM turns_fts WHERE turn_id = 's1:a'`).Scan(&rows))
	if rows != 1 {
		t.Fatalf("word index has %d rows for the turn, want 1", rows)
	}
}

func TestSessionHandedBetweenMachinesKeepsBothHalves(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	first := turn("s1", "a", "started on the mac", 1)
	ingest(t, mac, "s1", "mem", first)
	forged := first
	forged.Text = "tau's copy"
	ingest(t, tau, "s1", "mem", forged, turn("s1", "b", "continued on tau", 2))
	push(t, tau)
	pull(t, mac)
	if got := text(t, mac, "s1:a"); got != "started on the mac" {
		t.Fatalf("local turn was overwritten with %q", got)
	}
	// The mac re-reads its own transcript, which lacks tau's turn.
	ingest(t, mac, "s1", "mem", first)
	if got := text(t, mac, "s1:b"); got != "continued on tau" {
		t.Fatalf("tau's turn was lost: %q", got)
	}
	var fts int
	check(t, mac.St.DB.QueryRow(`SELECT COUNT(*) FROM turns_fts WHERE turns_fts MATCH 'continued'`).Scan(&fts))
	if fts != 1 {
		t.Fatalf("tau's turn has %d word index rows, want 1", fts)
	}
	// Handed back: the transcript now holds both turns.
	ingest(t, mac, "s1", "mem", first, turn("s1", "b", "continued on tau", 2))
	sess, err := mac.St.GetSession("s1")
	check(t, err)
	if sess == nil || sess.SourcePath != "/sessions/s1.jsonl" {
		t.Fatalf("session = %+v", sess)
	}
}

func TestFailedUploadIsRetriedAsTheSameObject(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}, lostAck: true}
	mac := machine(t, s3, "mac")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "one", 1))
	if _, err := mac.Push(context.Background()); err == nil {
		t.Fatal("push reported success after a failed upload")
	}
	if mac.Queued() != 1 {
		t.Fatalf("queued = %d, want 1", mac.Queued())
	}
	push(t, mac)
	if len(s3.puts) != 2 || s3.puts[0] != s3.puts[1] || len(s3.objects) != 1 {
		t.Fatalf("retry wrote a different object: %v", s3.puts)
	}
}

func TestLateUploadIsNotSkipped(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "one", 1))
	push(t, mac)
	early := s3.puts[0]
	held := s3.objects[early]
	delete(s3.objects, early)
	ingest(t, mac, "s2", "mem", turn("s2", "a", "two", 1))
	push(t, mac)
	pull(t, tau)
	s3.objects[early] = held
	if n := pull(t, tau); n != 1 {
		t.Fatalf("late batch: received %d turns, want 1", n)
	}
}

func TestNamesIncreaseWhenTheClockGoesBack(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac := machine(t, s3, "mac")
	now := time.UnixMilli(1_800_000_000_000)
	mac.Now = func() time.Time { return now }
	ingest(t, mac, "s1", "mem", turn("s1", "a", "one", 1))
	push(t, mac)
	now = now.Add(-time.Hour)
	ingest(t, mac, "s2", "mem", turn("s2", "a", "two", 1))
	push(t, mac)
	if len(s3.puts) != 2 || s3.puts[1] <= s3.puts[0] {
		t.Fatalf("names are not increasing: %v", s3.puts)
	}
}

func TestRebuildAndRestoreBringHistoryBack(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "one", 1))
	push(t, mac)
	pull(t, tau)
	check(t, tau.St.ResetDerived())
	if n := pull(t, tau); n != 1 {
		t.Fatalf("after rebuild tau received %d turns, want 1", n)
	}
	fresh := machine(t, s3, "mac")
	if n := pull(t, fresh); n != 0 {
		t.Fatalf("plain pull read this machine's own batches: %d", n)
	}
	n, err := fresh.Pull(context.Background(), true)
	check(t, err)
	if n != 1 {
		t.Fatalf("restore received %d turns, want 1", n)
	}
}

func TestSecretsAreRedactedBeforeUpload(t *testing.T) {
	secrets := []string{
		"ghp_" + strings.Repeat("a1B2", 9), "AIza" + strings.Repeat("x9_Z", 9), "tskey-auth-" + strings.Repeat("k", 20),
		"-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----", "sk-ant-" + strings.Repeat("q7", 20),
	}
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "before "+strings.Join(secrets, " mid ")+" password=\""+strings.Repeat("Zz9", 10)+"\" after", 1))
	plan, err := mac.Plan()
	check(t, err)
	if len(plan) != 1 || plan[0].Redacted != 6 || plan[0].Bucket != "mem-tau" {
		t.Fatalf("plan = %+v", plan)
	}
	push(t, mac)
	pull(t, tau)
	got := text(t, tau, "s1:a")
	for _, s := range append(secrets, strings.Repeat("Zz9", 10)) {
		if strings.Contains(got, s) {
			t.Fatalf("secret was uploaded: %q", got)
		}
	}
	if !strings.HasPrefix(got, "before ") || !strings.HasSuffix(got, " after") {
		t.Fatalf("surrounding text was lost: %q", got)
	}
	for _, plain := range []string{"token = os.Getenv(\"X\")", "https://library.bry-guy.net/s/mem", "max_tokens: 4096"} {
		if out, n := Redact(plain); n != 0 {
			t.Errorf("Redact(%q) = %q", plain, out)
		}
	}
}

func TestSyncIsOffWithoutConfig(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	work := machine(t, s3, "work")
	work.Cfg = config.SyncConfig{Region: "garage"}
	ingest(t, work, "s1", "mem", turn("s1", "a", "one", 1))
	if _, err := work.Push(context.Background()); err == nil || len(s3.puts) != 0 {
		t.Fatalf("unconfigured machine pushed: err=%v puts=%v", err, s3.puts)
	}
}

func TestUnknownFormatIsAnErrorNotASkip(t *testing.T) {
	s3 := &fakeS3{objects: map[string][]byte{}}
	mac, tau := machine(t, s3, "mac"), machine(t, s3, "tau")
	ingest(t, mac, "s1", "mem", turn("s1", "a", "one", 1))
	push(t, mac)
	key := s3.puts[0]
	good := s3.objects[key]
	s3.objects[key] = gz(t, map[string]any{"v": 99})
	if _, err := tau.Pull(context.Background(), false); err == nil {
		t.Fatal("unknown format was accepted")
	}
	s3.objects[key] = good
	if n := pull(t, tau); n != 1 {
		t.Fatalf("received %d turns after the fix, want 1", n)
	}
}

func gz(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	check(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(b)
	check(t, err)
	check(t, zw.Close())
	return buf.Bytes()
}
