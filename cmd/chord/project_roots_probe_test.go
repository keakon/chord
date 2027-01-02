package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/config"
)

// TestProbeContentRootScenarios pins what probeContentRoot reports for every
// repository topology startup passes through: the content root and the probe
// that produced it, so later steps reuse one git probe.
func TestProbeContentRootScenarios(t *testing.T) {
	ctx := context.Background()

	probe := probeContentRoot(ctx, "")
	if probe.contentRoot != "" || probe.repo != nil {
		t.Fatalf("probeContentRoot(\"\") = %+v, want empty", probe)
	}

	outside := t.TempDir()
	probe = probeContentRoot(ctx, outside)
	if probe.contentRoot != outside || probe.repo != nil {
		t.Fatalf("probeContentRoot outside git = %+v, want workDir %s without a probe", probe, outside)
	}

	bare := t.TempDir()
	runStartupGit(t, bare, "init", "-q", "--bare")
	canonicalBare, err := config.CanonicalProjectRoot(bare)
	if err != nil {
		t.Fatal(err)
	}
	probe = probeContentRoot(ctx, bare)
	if probe.contentRoot != bare || probe.repo == nil ||
		!probe.repo.Bare || probe.repo.Linked || probe.repo.MainRoot != canonicalBare {
		t.Fatalf("probeContentRoot(bare) = %+v, want workDir %s with a bare probe on %s", probe, bare, canonicalBare)
	}

	repo := setupStartupRepo(t)
	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	probe = probeContentRoot(ctx, sub)
	if probe.contentRoot != sub || probe.repo == nil ||
		probe.repo.Linked || probe.repo.Bare || probe.repo.MainRoot != repo {
		t.Fatalf("probeContentRoot(main subdir) = %+v, want the subdirectory itself with a non-linked probe on %s", probe, repo)
	}

	linked := filepath.Join(t.TempDir(), "wt")
	runStartupGit(t, repo, "worktree", "add", "-q", "-b", "chord/wtprobe", linked)
	probe = probeContentRoot(ctx, linked)
	if probe.contentRoot != repo || probe.repo == nil ||
		!probe.repo.Linked || probe.repo.MainRoot != repo {
		t.Fatalf("probeContentRoot(linked) = %+v, want the main root %s with a linked probe", probe, repo)
	}
	if got := resolveContentRoot(ctx, linked); got != probe.contentRoot {
		t.Fatalf("resolveContentRoot(%s) = %q, want the probed content root %q", linked, got, probe.contentRoot)
	}
	nested := filepath.Join(linked, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := probeContentRoot(ctx, nested).contentRoot; got != repo {
		t.Fatalf("probeContentRoot(worktree subdir) = %q, want the main root %q", got, repo)
	}
}

// TestStartupWorktreeFromCwdProbeMatchesDirectPath pins that the probe-carrying
// startup path binds the same checkout as startupWorktreeFromCwdProbe,
// including the main checkout binding nothing.
func TestStartupWorktreeFromCwdProbeMatchesDirectPath(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)
	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-probed")

	ctx := context.Background()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := startupWorktreeFromCwdProbe(ctx, cwd, probeContentRoot(ctx, cwd), "local")
	if got == nil || got.Name != info.Name || got.Path != info.Path {
		t.Fatalf("startupWorktreeFromCwdProbe = %+v, want the checkout just entered %+v", got, info)
	}
	if got.RepoID != info.RepoID || got.Branch != info.Branch {
		t.Fatalf("probe path metadata = %+v, want %+v", got, info)
	}

	chdirForTest(t, repo)
	if main, _ := startupWorktreeFromCwdProbe(ctx, repo, probeContentRoot(ctx, repo), "local"); main != nil {
		t.Fatalf("startupWorktreeFromCwdProbe in the main checkout = %+v, want nil", main)
	}
}

// TestBindLaunchWorktreeReusesProvidedProbe pins that bindLaunchWorktree binds
// the checkout through the caller's probe, and stops without a git probe
// instead of starting a new detection pass.
func TestBindLaunchWorktreeReusesProvidedProbe(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)
	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-bind")
	nested := filepath.Join(info.Path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	prevInfo, prevMeta, prevReason := flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason
	t.Cleanup(func() {
		flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = prevInfo, prevMeta, prevReason
	})
	flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = nil, nil, ""

	ac := &AppContext{Ctx: context.Background(), Cfg: &config.Config{}, WorkDir: nested}
	opts := sessionStartupOptions{BindLaunchWorktree: true}
	probe := probeContentRoot(context.Background(), nested)
	opts.bindLaunchWorktree(ac, &probe)
	if flagWorktreeStartupInfo == nil || flagWorktreeStartupInfo.Path != info.Path {
		t.Fatalf("probe reuse did not bind the checkout: %+v", flagWorktreeStartupInfo)
	}

	// Outside git the probe carries no repository, so binding stops without
	// another detection pass.
	flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = nil, nil, ""
	outsideProbe := probeContentRoot(context.Background(), t.TempDir())
	opts.bindLaunchWorktree(ac, &outsideProbe)
	if flagWorktreeStartupInfo != nil || flagWorktreeStartupReason != "" {
		t.Fatalf("bind outside git = info %+v reason %q, want nothing bound", flagWorktreeStartupInfo, flagWorktreeStartupReason)
	}
}
