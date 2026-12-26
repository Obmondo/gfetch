package gsync

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/obmondo/gfetch/pkg/config"
)

const (
	testStaleBranch = "stale-one"
	testStaleAge    = 7 * 24 * time.Hour
)

// initRemoteWithStaleBranch creates a bare remote with a fresh default branch
// and one branch whose only commit is 30 days old. Returns the stale tip.
func initRemoteWithStaleBranch(t *testing.T, bareDir string) plumbing.Hash {
	t.Helper()
	_, work, dir := initBareWithSeedWorktree(t, bareDir, MainBranch)
	wt, err := work.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	var tip plumbing.Hash
	for _, c := range []struct {
		branch string
		when   time.Time
	}{
		{testStaleBranch, time.Now().Add(-30 * 24 * time.Hour)},
		{MainBranch, time.Now()},
	} {
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(c.branch), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add("README.md"); err != nil {
			t.Fatal(err)
		}
		sig := &object.Signature{Name: DefaultTestName, Email: DefaultTestEmail, When: c.when}
		hash, err := wt.Commit(c.branch, &git.CommitOptions{Author: sig, Committer: sig})
		if err != nil {
			t.Fatal(err)
		}
		if c.branch == testStaleBranch {
			tip = hash
		}
		spec := gitconfig.RefSpec("+refs/heads/" + c.branch + ":refs/heads/" + c.branch)
		if err := work.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(c.branch), hash)); err != nil {
			t.Fatal(err)
		}
		if err := work.Push(&git.PushOptions{RefSpecs: []gitconfig.RefSpec{spec}}); err != nil {
			t.Fatal(err)
		}
	}
	return tip
}

func stalenessTestRepo(t *testing.T, url string) *config.RepoConfig {
	t.Helper()
	patterns := []config.Pattern{{Raw: "*"}}
	if err := patterns[0].Compile(); err != nil {
		t.Fatal(err)
	}
	openvox := true
	return &config.RepoConfig{
		LocalPath: filepath.Join(t.TempDir(), "envs"), Branches: patterns, OpenVox: &openvox,
		Name: DefaultTestName,
		URL:  url,
	}
}

func syncStalenessTestRepo(t *testing.T, repo *config.RepoConfig) Result {
	t.Helper()
	res := New().SyncRepo(context.Background(), repo, SyncOptions{Prune: true, PruneStale: true, StaleAge: testStaleAge})
	if res.Err != nil {
		t.Fatalf("sync: %v", res.Err)
	}
	if len(res.BranchesFailed) != 0 {
		t.Fatalf("branches failed: %v", res.BranchesFailed)
	}
	if _, err := os.Stat(filepath.Join(repo.LocalPath, SanitizeName(MainBranch), "README.md")); err != nil {
		t.Fatalf("default branch is not checked out: %v", err)
	}
	return res
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()
	if _, err := os.Stat(path); (err == nil) != want {
		t.Errorf("%s: exists = %v, want %v (err: %v)", path, err == nil, want, err)
	}
}

func assertNoStalenessRepo(t *testing.T, metaPath string) {
	t.Helper()
	assertExists(t, filepath.Join(metaPath, git.GitDirName), false)
	left, err := filepath.Glob(filepath.Join(metaPath, stalenessTmpPattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("staleness fetch left %v behind", left)
	}
}

func TestSyncRepo_OpenVoxStalenessKeepsNoObjects(t *testing.T) {
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	tip := initRemoteWithStaleBranch(t, bareDir)
	repo := stalenessTestRepo(t, bareDir)
	metaPath := filepath.Join(repo.LocalPath, metaDir)
	staleDir := filepath.Join(repo.LocalPath, SanitizeName(testStaleBranch))

	for range 2 {
		syncStalenessTestRepo(t, repo)
		assertExists(t, staleDir, false)
		assertNoStalenessRepo(t, metaPath)
	}
	if _, ok := loadCommitTimes(metaPath)[tip.String()]; !ok {
		t.Fatal("commit time of the stale tip was not remembered")
	}

	// A remembered time is used instead of a fetch: with a recent one the
	// branch counts as active.
	if err := (commitTimes{tip.String(): time.Now().Unix()}).save(metaPath); err != nil {
		t.Fatal(err)
	}
	if res := syncStalenessTestRepo(t, repo); !slices.Contains(res.BranchesSynced, testStaleBranch) {
		t.Errorf("synced %v, want %s to count as active", res.BranchesSynced, testStaleBranch)
	}
}

func TestSyncRepo_OpenVoxRemovesOldResolverRepo(t *testing.T) {
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	initRemoteWithStaleBranch(t, bareDir)
	repo := stalenessTestRepo(t, bareDir)
	metaPath := filepath.Join(repo.LocalPath, metaDir)
	syncStalenessTestRepo(t, repo)

	if _, err := git.PlainInit(metaPath, false); err != nil {
		t.Fatal(err)
	}
	syncStalenessTestRepo(t, repo)

	assertNoStalenessRepo(t, metaPath)
	assertExists(t, filepath.Join(metaPath, "cache.git"), true)
}

func TestResolveCommitTimes(t *testing.T) {
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	tip := initRemoteWithStaleBranch(t, bareDir)
	ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName(testStaleBranch), tip)
	moved := plumbing.NewHashReference(ref.Name(), plumbing.NewHash("1111111111111111111111111111111111111111"))

	tests := []struct {
		name string
		file string
		ref  *plumbing.Reference
		want bool
	}{
		{"no file", "", ref, true},
		{"corrupt file", "{", ref, true},
		{"null file", "null", ref, true},
		{"forgets other commits", `{"2222222222222222222222222222222222222222":1}`, ref, true},
		{"branch moved after listing", "", moved, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metaPath := t.TempDir()
			if tt.file != "" {
				if err := os.WriteFile(filepath.Join(metaPath, commitTimesFile), []byte(tt.file), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := resolveCommitTimes(context.Background(), metaPath, bareDir, nil, []*plumbing.Reference{tt.ref}); err != nil {
				t.Fatal(err)
			}
			got := loadCommitTimes(metaPath)
			when, ok := got[tt.ref.Hash().String()]
			if ok != tt.want {
				t.Fatalf("remembered = %v, want %v", ok, tt.want)
			}
			if ok && time.Since(time.Unix(when, 0)) < testStaleAge {
				t.Errorf("commit time %v is not the committer date", time.Unix(when, 0))
			}
			if len(got) > 1 {
				t.Errorf("kept commits that are not remote tips: %v", got)
			}
		})
	}
}

func TestCleanupStalenessLeftovers_KeepsRunningFetch(t *testing.T) {
	metaPath := t.TempDir()
	running := filepath.Join(metaPath, "staleness-running")
	killed := filepath.Join(metaPath, "staleness-killed")
	for _, dir := range []string{running, killed} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * stalenessTmpMaxAge)
	if err := os.Chtimes(killed, old, old); err != nil {
		t.Fatal(err)
	}

	cleanupStalenessLeftovers(metaPath)

	assertExists(t, running, true)
	assertExists(t, killed, false)
}
