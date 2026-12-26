package gsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

const (
	commitTimesFile     = "commit-times.json"
	stalenessTmpPattern = "staleness-*"
	// stalenessTmpMaxAge is how old a leftover fetch dir must be before it is
	// removed, so that a fetch still running in another process keeps its own.
	stalenessTmpMaxAge = time.Hour
)

// commitTimes maps a commit hash to its committer time in unix seconds. A
// commit never changes, so an entry stays valid for as long as it is kept.
type commitTimes map[string]int64

// loadCommitTimes reads the remembered commit times. The file is a cache: when
// it is missing or unreadable the times are fetched again.
func loadCommitTimes(metaPath string) commitTimes {
	path := filepath.Join(metaPath, commitTimesFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("cannot read commit times, fetching them again", "path", path, "error", err)
		}
		return commitTimes{}
	}
	times := commitTimes{}
	if err := json.Unmarshal(data, &times); err != nil || times == nil {
		slog.Warn("cannot parse commit times, fetching them again", "path", path, "error", err)
		return commitTimes{}
	}
	return times
}

// save replaces the file by rename, so a process killed mid-write leaves the
// previous version in place.
func (c commitTimes) save(metaPath string) error {
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encoding commit times: %w", err)
	}
	tmp, err := os.CreateTemp(metaPath, commitTimesFile+".*")
	if err != nil {
		return fmt.Errorf("creating commit times: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return fmt.Errorf("writing commit times: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(metaPath, commitTimesFile)); err != nil {
		return fmt.Errorf("replacing commit times: %w", err)
	}
	return nil
}

// resolveCommitTimes returns the commit time of every ref's tip. Only tips not
// seen before are fetched, and only the given refs are remembered, so the file
// is bounded by the number of remote branches.
func resolveCommitTimes(ctx context.Context, metaPath, remoteURL string, auth transport.AuthMethod, refs []*plumbing.Reference) (commitTimes, error) {
	known := loadCommitTimes(metaPath)
	times := make(commitTimes, len(refs))
	var missing []*plumbing.Reference
	for _, ref := range refs {
		hash := ref.Hash().String()
		if when, ok := known[hash]; ok {
			times[hash] = when
			continue
		}
		missing = append(missing, ref)
	}
	if len(missing) == 0 {
		return times, nil
	}

	fetched, err := fetchCommitTimes(ctx, metaPath, remoteURL, auth, missing)
	if err != nil {
		return nil, err
	}
	maps.Copy(times, fetched)
	if err := times.save(metaPath); err != nil {
		slog.Warn("cannot remember commit times, the next sync fetches them again", "error", err)
	}
	return times, nil
}

// fetchCommitTimes fetches the ref tips with a single depth-1 fetch and reads
// their commit times. It uses a throwaway repo: go-git never repacks, so
// fetching into a permanent one adds a pack each time, and go-git loads the
// index of every pack into memory.
func fetchCommitTimes(ctx context.Context, metaPath, remoteURL string, auth transport.AuthMethod, refs []*plumbing.Reference) (commitTimes, error) {
	if err := os.MkdirAll(metaPath, defaultDirMode); err != nil {
		return nil, fmt.Errorf("creating %s: %w", metaPath, err)
	}
	dir, err := os.MkdirTemp(metaPath, stalenessTmpPattern)
	if err != nil {
		return nil, fmt.Errorf("creating staleness repo dir: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("cannot remove staleness repo", "dir", dir, "error", err)
		}
	}()

	repo, err := git.PlainInit(dir, true)
	if err != nil {
		return nil, fmt.Errorf("init staleness repo: %w", err)
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: RemoteOrigin, URLs: []string{remoteURL}}); err != nil {
		return nil, fmt.Errorf("creating remote: %w", err)
	}

	refSpecs := make([]gitconfig.RefSpec, len(refs))
	for i, ref := range refs {
		refSpecs[i] = gitconfig.RefSpec(fmt.Sprintf("+%s:%s", ref.Name(), ref.Name()))
	}
	err = repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: RemoteOrigin,
		RefSpecs:   refSpecs,
		Depth:      1,
		Auth:       auth,
		Tags:       git.NoTags,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil, fmt.Errorf("batch fetch for staleness: %w", err)
	}

	times := make(commitTimes, len(refs))
	for _, ref := range refs {
		commit, err := repo.CommitObject(ref.Hash())
		if err != nil {
			// The branch moved after it was listed. Leaving it out makes the
			// caller sync it.
			slog.Debug("no commit time for branch tip", "branch", ref.Name().Short(), "hash", ref.Hash(), "error", err)
			continue
		}
		times[ref.Hash().String()] = commit.Committer.When.Unix()
	}
	return times, nil
}

// cleanupStalenessLeftovers removes the resolver repo of gfetch v1.5.1 and
// older, which gained a pack on staleness fetches and was never cleaned, and
// fetch dirs left behind by a killed process.
func cleanupStalenessLeftovers(metaPath string) {
	resolver := filepath.Join(metaPath, git.GitDirName)
	if _, err := os.Stat(resolver); err == nil {
		slog.Info("removing resolver repo, it is no longer used", "path", resolver)
		if err := os.RemoveAll(resolver); err != nil {
			slog.Warn("cannot remove resolver repo", "path", resolver, "error", err)
		}
	}

	dirs, err := filepath.Glob(filepath.Join(metaPath, stalenessTmpPattern))
	if err != nil {
		return
	}
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil || time.Since(info.ModTime()) < stalenessTmpMaxAge {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("cannot remove leftover staleness repo", "dir", dir, "error", err)
		}
	}
}
