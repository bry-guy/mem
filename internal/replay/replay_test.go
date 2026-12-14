package replay

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bry-guy/mem/internal/prose"
	"github.com/bry-guy/mem/internal/store"
)

func TestPinnedReplayZeroTemporalLeakage(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return string(out)
	}

	runGit(nil, "init", "-b", "main")
	runGit(nil, "config", "user.email", "test@example.com")
	runGit(nil, "config", "user.name", "Test")

	_ = os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("v1\n"), 0o644)
	runGit(nil, "add", ".")
	runGit([]string{"GIT_AUTHOR_DATE=2026-12-01T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-01T10:00:00Z"}, "commit", "-m", "init")

	_ = os.WriteFile(filepath.Join(repoDir, "future.txt"), []byte("v2\n"), 0o644)
	runGit(nil, "add", ".")
	runGit([]string{"GIT_AUTHOR_DATE=2026-12-05T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-05T10:00:00Z"}, "commit", "-m", "feat: add future file")

	c2SHA, _ := gitOut(repoDir, "rev-parse", "HEAD")
	repoName := filepath.Base(repoDir)

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Insert one historical turn BEFORE commit 2 and one future turn AFTER commit 2.
	pOld := prose.Strip("Prior architectural constraint: always keep a.txt minimal")
	pNew := prose.Strip("Future turn after commit 2 that must NEVER leak into replay")
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s-old", Harness: "pi", Repo: repoName, StartedAt: "2026-12-02T10:00:00Z", UpdatedAt: "2026-12-02T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s-old:1", SessionID: "s-old", Seq: 1, Role: "user", Timestamp: "2026-12-02T10:00:00Z", Text: pOld, ProseText: pOld, ProseHash: prose.Hash(pOld), Repo: repoName},
	})
	_ = st.UpsertSessionAndTurns(store.Session{
		SessionID: "s-future", Harness: "pi", Repo: repoName, StartedAt: "2026-12-06T10:00:00Z", UpdatedAt: "2026-12-06T10:05:00Z",
	}, []store.Turn{
		{TurnID: "s-future:1", SessionID: "s-future", Seq: 1, Role: "user", Timestamp: "2026-12-06T10:00:00Z", Text: pNew, ProseText: pNew, ProseHash: prose.Hash(pNew), Repo: repoName},
	})

	// 1. Dry-run verification: worktree is pinned at parent (no future.txt), seeded DB excludes s-future.
	dry, err := Run(context.Background(), st, RunOptions{
		RepoDir:   repoDir,
		CommitSHA: c2SHA,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("dry replay: %v", err)
	}
	defer func() {
		_ = exec.Command("git", "-C", repoDir, "worktree", "remove", "--force", dry.Results[0].Worktree).Run()
		_ = os.RemoveAll(dry.WorkspaceDir)
	}()

	if dry.SeededTurns != 1 || dry.SeededSessions != 1 {
		t.Fatalf("expected exactly 1 seeded turn before cutoff, got sessions=%d turns=%d", dry.SeededSessions, dry.SeededTurns)
	}
	if _, err := os.Stat(filepath.Join(dry.Results[0].Worktree, "future.txt")); !os.IsNotExist(err) {
		t.Fatalf("future.txt leaked into pinned parent worktree!")
	}
	seededSt, err := store.Open(dry.Results[0].MemHome)
	if err != nil {
		t.Fatal(err)
	}
	if ft, _ := seededSt.GetTurn("s-future:1"); ft != nil {
		t.Fatalf("future turn leaked into seeded mem.db!")
	}
	_ = seededSt.Close()

	// 2. Live trial run with simple deterministic agent/verify commands.
	rep, err := Run(context.Background(), st, RunOptions{
		RepoDir:   repoDir,
		CommitSHA: c2SHA,
		AgentCmd:  "true",
		VerifyCmd: "test -f a.txt",
		Trials:    1,
	})
	if err != nil {
		t.Fatalf("live replay: %v", err)
	}
	if rep.AmnesiacPassRate != 1.0 || rep.SeededPassRate != 1.0 || len(rep.Results) != 2 {
		t.Fatalf("unexpected replay results: %+v", rep)
	}
}
