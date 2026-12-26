package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/memsync"
	"github.com/bry-guy/mem/internal/store"
)

const (
	syncAttemptKey = "sync_last_attempt"
	syncOKKey      = "sync_last_ok"
	syncErrorKey   = "sync_last_error"
	// readPullEvery and readPullTimeout bound the pull that search and brief make so results include other machines.
	readPullEvery   = 30 * time.Second
	readPullTimeout = time.Second
)

func cmdSync(args []string, globalHome string, globalJSON bool, out io.Writer) error {
	action := "both"
	if len(args) > 0 && (args[0] == "push" || args[0] == "pull" || args[0] == "status") {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	home := fs.String("home", globalHome, "mem data dir")
	asJSON := fs.Bool("json", globalJSON, "JSON output")
	dryRun := fs.Bool("dry-run", false, "push: show what would be sent to each bucket, without contacting the server")
	restore := fs.Bool("restore", false, "pull: also download this machine's own history, after losing mem.db and transcripts")
	timeout := fs.Duration("timeout", 30*time.Minute, "give up after this long")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: mem sync [push|pull|status] [flags]")
	}
	cfg, st, err := openStore(*home)
	if err != nil {
		return err
	}
	defer st.Close()

	if *dryRun {
		if action != "push" {
			return errors.New("--dry-run only applies to `mem sync push`")
		}
		plan, err := (&memsync.Syncer{St: st, Cfg: cfg.Sync, VecModel: cfg.Embedder.Model}).Plan()
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(out, plan)
		}
		fmt.Fprintf(out, "%-18s %-24s %9s %8s %9s\n", "BUCKET", "REPO", "SESSIONS", "TURNS", "REDACTED")
		for _, r := range plan {
			fmt.Fprintf(out, "%-18s %-24s %9d %8d %9d\n", r.Bucket, r.Repo, r.Sessions, r.Turns, r.Redacted)
		}
		return nil
	}
	if action == "status" {
		return syncStatus(cfg, st, *asJSON, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	res, _, err := runSync(ctx, cfg, st, action != "pull", action != "push", *restore, true)
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, res)
	}
	fmt.Fprintf(out, "Synced: %d batches uploaded, %d turns received.\n", res.BatchesUploaded, res.TurnsReceived)
	return nil
}

type syncResult struct {
	BatchesUploaded int `json:"batches_uploaded"`
	TurnsReceived   int `json:"turns_received"`
}

// runSync pushes and/or pulls under one lock per mem home, and records the outcome for `mem sync status`. It reports
// false when another process holds the lock and wait is false.
func runSync(ctx context.Context, cfg *config.Config, st *store.Store, push, pull, restore, wait bool) (syncResult, bool, error) {
	var res syncResult
	dir := filepath.Join(cfg.HomeDir, "sync")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, false, err
	}
	ran, err := withRefreshLock(filepath.Join(dir, "lock"), wait, func(*os.File) error {
		_ = st.SetMeta(syncAttemptKey, time.Now().UTC().Format(time.RFC3339))
		s3, err := memsync.NewS3(cfg.Sync)
		if err != nil {
			return err
		}
		s := &memsync.Syncer{St: st, Cfg: cfg.Sync, VecModel: cfg.Embedder.Model, S3: s3}
		var pushErr, pullErr error
		if push {
			res.BatchesUploaded, pushErr = s.Push(ctx)
		}
		if pull {
			res.TurnsReceived, pullErr = s.Pull(ctx, restore)
		}
		return errors.Join(pushErr, pullErr)
	})
	if ran || err != nil {
		if err != nil {
			_ = st.SetMeta(syncErrorKey, time.Now().UTC().Format(time.RFC3339)+" "+err.Error())
		} else {
			_ = st.SetMeta(syncErrorKey, "")
			_ = st.SetMeta(syncOKKey, time.Now().UTC().Format(time.RFC3339))
		}
	}
	return res, ran, err
}

// pullForRead briefly fetches other machines' turns before a read. Failures are recorded, never returned: local results
// are always available.
func pullForRead(cfg *config.Config, st *store.Store) {
	if !cfg.Sync.Enabled() {
		return
	}
	last, _, _ := st.GetMeta(syncAttemptKey)
	if t, err := time.Parse(time.RFC3339, last); err == nil && time.Since(t) < readPullEvery {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), readPullTimeout)
	defer cancel()
	_, _, _ = runSync(ctx, cfg, st, false, true, false, false)
}

// syncAfterRefresh shares what a refresh just stored. It does nothing unless sync is configured.
func syncAfterRefresh(home string, final bool) {
	cfg, st, err := openStore(home)
	if err != nil {
		return
	}
	defer st.Close()
	if !cfg.Sync.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _, _ = runSync(ctx, cfg, st, true, true, false, final)
}

func syncStatus(cfg *config.Config, st *store.Store, asJSON bool, out io.Writer) error {
	if !cfg.Sync.Enabled() {
		if asJSON {
			return writeJSON(out, map[string]any{"enabled": false})
		}
		fmt.Fprintln(out, "Sync is off on this machine.")
		return nil
	}
	turns, manifests, err := st.UnsyncedItems()
	if err != nil {
		return err
	}
	received, err := st.SyncedTurnCounts()
	if err != nil {
		return err
	}
	lastOK, _, _ := st.GetMeta(syncOKKey)
	lastErr, _, _ := st.GetMeta(syncErrorKey)
	queued := (&memsync.Syncer{St: st, Cfg: cfg.Sync}).Queued()
	if asJSON {
		return writeJSON(out, map[string]any{
			"enabled": true, "host": cfg.Sync.Host, "endpoint": cfg.Sync.Endpoint, "last_ok": lastOK, "last_error": lastErr,
			"turns_to_push": len(turns), "manifests_to_push": len(manifests), "batches_queued": queued, "turns_received": received,
		})
	}
	fmt.Fprintf(out, "Host %s -> %s\nLast good sync: %s\n", cfg.Sync.Host, cfg.Sync.Endpoint, orNever(lastOK))
	if lastErr != "" {
		fmt.Fprintf(out, "Last error: %s\n", lastErr)
	}
	fmt.Fprintf(out, "Waiting to send: %d turns, %d manifests, %d queued batches\n", len(turns), len(manifests), queued)
	for host, n := range received {
		fmt.Fprintf(out, "Received from %s: %d turns\n", host, n)
	}
	return nil
}

func orNever(s string) string {
	if s == "" {
		return "never"
	}
	return s
}
