package main

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/ingest"
	"github.com/bry-guy/mem/internal/judge"
	"github.com/bry-guy/mem/internal/store"
)

func withRefreshLock(path string, final bool, fn func(*os.File) error) (bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	locked, err := lockRefreshFile(f, final)
	if err != nil || !locked {
		return false, err
	}
	return true, fn(f)
}

func cmdRefresh(args []string, home string, out io.Writer) error {
	fs := flag.NewFlagSet("refresh", flag.ContinueOnError)
	file := fs.String("file", "", "single JSONL transcript")
	id := fs.String("session", "", "session to embed and include in optional judge catch-up")
	final := fs.Bool("final", false, "wait for any current refresh and flush without throttling")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" || fs.NArg() != 0 {
		return errors.New("refresh requires --file PATH")
	}
	path, err := filepath.Abs(*file)
	if err != nil {
		return err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if home == "" {
		home = config.DefaultHome()
	}
	dir := filepath.Join(home, "refresh")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock := filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(path))))
	auto := os.Getenv("MEM_AUTO_JUDGE") == "1"
	var enrich bool
	_, err = withRefreshLock(lock, *final, func(stamp *os.File) error {
		info, err := stamp.Stat()
		if err != nil {
			return err
		}
		age := time.Since(info.ModTime())
		if !*final && info.Size() > 0 && age >= 0 && age < time.Minute {
			return nil
		}
		cfg, st, err := openStore(home)
		if err != nil {
			return err
		}
		defer st.Close()
		result, err := ingest.Run(st, ingest.Options{Single: path, NoGit: true})
		if err != nil {
			return err
		}
		if len(result.Errors) > 0 {
			return errors.New(result.Errors[0])
		}
		enrich = *id != ""
		if enrich && auto {
			if err := judge.MarkAutoTurns(st, *id, judge.AutoScope(cfg.Judge), *final); err != nil {
				return err
			}
		}
		if *final {
			syncGitMergesForSession(st, *id, path)
		}
		_, err = stamp.WriteAt([]byte{1}, 0)
		return err
	})
	if err != nil || !enrich {
		return err
	}
	// Share even when embedding or judging failed; the turn is sent again once they succeed.
	defer syncAfterRefresh(home, *final)
	_, err = withRefreshLock(lock+".enrich", *final, func(_ *os.File) error {
		session := []string{"--session", *id}
		embedErr := cmdEmbed(session, home, false, out)
		if auto {
			return errors.Join(embedErr, cmdJudge(nil, home, false, out, true))
		}
		return embedErr
	})
	return err
}

const gitMergeSyncInterval = time.Hour

// syncGitMergesForSession keeps git_merges fresh on settled refreshes without running git log on every turn.
func syncGitMergesForSession(st *store.Store, sessionID, sourcePath string) {
	var sess *store.Session
	if sessionID != "" {
		sess, _ = st.GetSession(sessionID)
	}
	if sess == nil && sourcePath != "" {
		var id string
		if st.DB.QueryRow(`SELECT session_id FROM sessions WHERE source_path = ?`, sourcePath).Scan(&id) == nil && id != "" {
			sess, _ = st.GetSession(id)
		}
	}
	if sess == nil || sess.Cwd == "" || sess.Repo == "" {
		return
	}
	metaKey := "git_merges_sync:" + sess.Repo
	if last, ok, _ := st.GetMeta(metaKey); ok {
		if t, err := time.Parse(time.RFC3339, last); err == nil && time.Since(t) < gitMergeSyncInterval {
			return
		}
	}
	if _, _, err := ingest.SyncRepoGitMerges(st, sess.Cwd); err == nil {
		_ = st.SetMeta(metaKey, time.Now().UTC().Format(time.RFC3339))
	}
}
