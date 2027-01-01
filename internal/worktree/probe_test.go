package worktree

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/keakon/chord/internal/config"
)

// deepestListMatch derives the expected containment from the management view:
// the chord-managed worktree whose root is dir or contains it, deepest first.
func deepestListMatch(t *testing.T, ctx context.Context, repoRoot, dir string) *Info {
	t.Helper()
	infos, err := List(ctx, repoRoot, DefaultBranchPrefix)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	target, err := canonicalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var best *Info
	for i := range infos {
		if !dirContains(infos[i].Path, target) {
			continue
		}
		if best == nil || len(infos[i].Path) > len(best.Path) {
			best = &infos[i]
		}
	}
	if best == nil {
		t.Fatalf("no chord-managed worktree contains %s", dir)
	}
	return best
}

func TestProbeRepositoryMatchesIndividualProbes(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	repo := setupTestRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	pl := setupTestLocator(t)
	info, err := Create(ctx, CreateOptions{Name: "probe", RepoRoot: repo, PathLocator: pl})
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(info.Path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		dir  string
	}{{"main", repo}, {"subdir", sub}, {"worktree", info.Path}, {"nested", nested}} {
		dir := tc.dir
		t.Run(tc.name, func(t *testing.T) {
			probe, err := ProbeRepository(ctx, dir)
			if err != nil {
				t.Fatalf("ProbeRepository(%s): %v", dir, err)
			}
			if probe.Dir != dir {
				t.Errorf("Dir = %q, want %q", probe.Dir, dir)
			}
			wantBare, err := IsBareRepository(ctx, dir)
			if err != nil || probe.Bare != wantBare {
				t.Errorf("Bare = %v (err %v), want %v", probe.Bare, err, wantBare)
			}
			wantLinked, err := IsInsideLinkedWorktree(ctx, dir)
			if err != nil || probe.Linked != wantLinked {
				t.Errorf("Linked = %v (err %v), want %v", probe.Linked, err, wantLinked)
			}
			wantMain, err := GitMainRoot(ctx, dir)
			if err != nil || probe.MainRoot != wantMain {
				t.Errorf("MainRoot = %q (err %v), want %q", probe.MainRoot, err, wantMain)
			}
			wantCommon, err := GitCommonDir(ctx, dir)
			if err != nil || probe.CommonDir != wantCommon {
				t.Errorf("CommonDir = %q (err %v), want %q", probe.CommonDir, err, wantCommon)
			}
			if probe.Linked == (probe.GitDir == probe.CommonDir) {
				t.Errorf("GitDir %q and CommonDir %q disagree with Linked=%v", probe.GitDir, probe.CommonDir, probe.Linked)
			}
		})
	}

	// The probe-aware containment must resolve the same worktree as the
	// listing path for a linked worktree and its subdirectory.
	oldInfo := deepestListMatch(t, ctx, repo, nested)
	probe, err := ProbeRepository(ctx, nested)
	if err != nil {
		t.Fatal(err)
	}
	newInfo, err := probe.ResolveContaining(ctx, DefaultBranchPrefix)
	if err != nil {
		t.Fatalf("probe ResolveContaining: %v", err)
	}
	if newInfo.Name != oldInfo.Name || newInfo.Branch != oldInfo.Branch || newInfo.Path != oldInfo.Path ||
		newInfo.RepoRoot != oldInfo.RepoRoot || newInfo.RepoID != oldInfo.RepoID || newInfo.BaseSHA != oldInfo.BaseSHA {
		t.Fatalf("probe ResolveContaining = %+v, want %+v", newInfo, oldInfo)
	}

	// A main-checkout directory is not inside a chord-managed worktree.
	mainProbe, err := ProbeRepository(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mainProbe.ResolveContaining(ctx, DefaultBranchPrefix); err == nil {
		t.Fatal("main checkout resolved as a chord-managed worktree")
	}
}

func TestProbeRepositoryBareAndLinkedWorktreeOfBare(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	seed := setupTestRepo(t)
	bare := filepath.Join(t.TempDir(), "repo.git")
	runTestGit(t, seed, "clone", "-q", "--bare", seed, bare)
	runTestGit(t, bare, "config", "core.hooksPath", "")
	canonicalBare, err := config.CanonicalProjectRoot(bare)
	if err != nil {
		t.Fatal(err)
	}

	bareProbe, err := ProbeRepository(ctx, bare)
	if err != nil {
		t.Fatalf("ProbeRepository(bare): %v", err)
	}
	if !bareProbe.Bare || bareProbe.Linked || bareProbe.MainRoot != canonicalBare || bareProbe.CommonDir != canonicalBare {
		t.Fatalf("bare probe = %+v, want bare non-linked main root %s", bareProbe, canonicalBare)
	}

	linked := filepath.Join(t.TempDir(), "linked")
	runTestGit(t, bare, "worktree", "add", "-q", "-b", "chord/bare-wt", linked)
	linkedProbe, err := ProbeRepository(ctx, linked)
	if err != nil {
		t.Fatalf("ProbeRepository(linked): %v", err)
	}
	wantMain, err := GitMainRoot(ctx, linked)
	if err != nil || linkedProbe.MainRoot != wantMain || linkedProbe.MainRoot != canonicalBare {
		t.Fatalf("linked probe MainRoot = %q (err %v), want %q / %q", linkedProbe.MainRoot, err, wantMain, canonicalBare)
	}
	if !linkedProbe.Linked || linkedProbe.Bare {
		t.Fatalf("linked probe = %+v, want linked non-bare", linkedProbe)
	}
	oldInfo := deepestListMatch(t, ctx, canonicalBare, linked)
	newInfo, err := linkedProbe.ResolveContaining(ctx, DefaultBranchPrefix)
	if err != nil {
		t.Fatalf("probe ResolveContaining: %v", err)
	}
	if newInfo.Name != oldInfo.Name || newInfo.Path != oldInfo.Path || newInfo.RepoRoot != oldInfo.RepoRoot ||
		newInfo.RepoID != oldInfo.RepoID || newInfo.BaseSHA != oldInfo.BaseSHA {
		t.Fatalf("probe ResolveContaining = %+v, want %+v", newInfo, oldInfo)
	}
	if newInfo.RepoID != RepoIDFor(canonicalBare) {
		t.Fatalf("RepoID = %s, want %s", newInfo.RepoID, RepoIDFor(canonicalBare))
	}
}

func TestProbeRepositoryHandlesNewlineInGitPaths(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows paths cannot contain newlines")
	}
	ctx := context.Background()
	for _, suffix := range []string{"\ncheckout", "checkout\n"} {
		t.Run(suffix, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "main"+suffix)
			if err := os.Rename(setupTestRepo(t), repo); err != nil {
				t.Fatal(err)
			}
			linked := filepath.Join(t.TempDir(), "linked")
			runTestGit(t, repo, "worktree", "add", "-q", "-b", "sample", linked)
			canonicalRepo, err := config.CanonicalProjectRoot(repo)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				dir        string
				wantLinked bool
			}{{repo, false}, {linked, true}} {
				probe, err := ProbeRepository(ctx, tc.dir)
				if err != nil {
					t.Fatalf("ProbeRepository(%q): %v", tc.dir, err)
				}
				if probe.Linked != tc.wantLinked || probe.MainRoot != canonicalRepo {
					t.Errorf("ProbeRepository(%q) = %+v, want linked=%v main=%q", tc.dir, probe, tc.wantLinked, canonicalRepo)
				}
			}
		})
	}
}

func TestProbeRepositoryRejectsNilProbeContainment(t *testing.T) {
	var probe *RepoProbe
	if _, err := probe.ResolveContaining(context.Background(), ""); err == nil {
		t.Fatal("nil probe must fail containment resolution")
	}
}
