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
	id := fs.String("session", "", "session to embed and optionally judge")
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
		_, st, err := openStore(home)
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
		_, err = stamp.WriteAt([]byte{1}, 0)
		return err
	})
	if err != nil || !enrich {
		return err
	}
	_, err = withRefreshLock(lock+".enrich", *final, func(_ *os.File) error {
		session := []string{"--session", *id}
		embedErr := cmdEmbed(session, home, false, out)
		if os.Getenv("MEM_AUTO_JUDGE") == "1" {
			return errors.Join(embedErr, cmdJudge(session, home, false, out, !*final))
		}
		return embedErr
	})
	return err
}
