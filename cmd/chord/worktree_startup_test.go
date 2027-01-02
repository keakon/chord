package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/testgit"
	"github.com/keakon/chord/internal/worktree"
)

// gitTestEnvForStartup pins git identity so commits work in CI.
var gitTestEnvForStartup = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_ASKPASS=",
	"GIT_AUTHOR_NAME=test",
	"GIT_AUTHOR_EMAIL=test@example.invalid",
	"GIT_COMMITTER_NAME=test",
	"GIT_COMMITTER_EMAIL=test@example.invalid",
}

func runStartupGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitTestEnvForStartup...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
}

func mustRunStartupGit(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitTestEnvForStartup...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return out
}

// writeStartupTestConfig writes a global config.yaml into the test config
// home so planInitAppStartup can resolve providers and storage paths.
func writeStartupTestConfig(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(os.Getenv("CHORD_CONFIG_HOME"), "config.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
}

func setupStartupRepo(t *testing.T) string {
	t.Helper()
	dir := testgit.NewRepository(t, map[string]string{"README.md": "hi\n"})
	canonical, err := config.CanonicalProjectRoot(dir)
	if err != nil {
		t.Fatalf("canonical: %v", err)
	}
	return canonical
}

// TestWorktreeSessionsShareRepositoryKey verifies the storage half of repo-scoped
// sessions: planning a session from inside a worktree resolves the repository
// content root's project key, so --continue there finds the sessions created in
// the main checkout.
func TestWorktreeSessionsShareRepositoryKey(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)
	// planInitAppStartup requires a readable global config.
	writeStartupTestConfig(t, "paths:\n  state_dir: "+flagStateDir+"\n  cache_dir: "+flagCacheDir+"\n  logs_dir: "+flagLogsDir+"\n  sessions_dir: "+flagSessionsDir+"\n")
	prepareStartupWorktreeForTest(t, context.Background(), "feat-shared")

	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	repoPL, err := pl.LocateProject(repo)
	if err != nil {
		t.Fatalf("LocateProject(repo): %v", err)
	}
	const sid = "01HXSHARED000000000001"
	sessionDir := filepath.Join(repoPL.ProjectSessionsDir, sid)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "main.jsonl"), []byte(`{"role":"user","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write main.jsonl: %v", err)
	}

	// Cwd is the worktree after prepareStartupWorktree.
	workDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	contentRoot := resolveContentRoot(context.Background(), workDir)
	if contentRoot != repo {
		t.Fatalf("resolveContentRoot from worktree = %s, want %s", contentRoot, repo)
	}

	plan, err := planInitAppStartup(contentRoot, workDir, trustOnceGate())
	if err != nil {
		t.Fatalf("planInitAppStartup: %v", err)
	}
	if plan.ProjectLocator.ProjectKey != repoPL.ProjectKey {
		t.Fatalf("worktree session key = %q, want the repository key %q", plan.ProjectLocator.ProjectKey, repoPL.ProjectKey)
	}

	sp, err := planSessionStartup(plan.ProjectLocator.ProjectSessionsDir, pl.StateDir, sessionStartupOptions{ContinueLatest: true})
	if err != nil {
		t.Fatalf("planSessionStartup: %v", err)
	}
	defer func() {
		if err := sp.SessionLock.Release(); err != nil {
			t.Errorf("release session lock: %v", err)
		}
	}()
	if sp.SessionDir != sessionDir {
		t.Errorf("--continue picked %s, want the repository session %s", sp.SessionDir, sessionDir)
	}
}

func TestStartupBranchPrefixUsesProjectOverride(t *testing.T) {
	setProjectTrustFlagsForTest(t, false, true)
	withTestStateDir(t)
	repo := setupStartupRepo(t)
	configHome := t.TempDir()
	t.Setenv("CHORD_CONFIG_HOME", configHome)
	if err := os.WriteFile(filepath.Join(configHome, "config.yaml"), []byte("worktree:\n  branch_prefix: global/\n"), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".chord"), 0o755); err != nil {
		t.Fatalf("mkdir project .chord: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".chord", "config.yaml"), []byte("worktree:\n  branch_prefix: project\n"), 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}
	chdirForTest(t, repo)

	got, _, err := startupBranchPrefix("local")
	if err != nil {
		t.Fatalf("startupBranchPrefix: %v", err)
	}
	if got != "project/" {
		t.Fatalf("startupBranchPrefix() = %q, want project/", got)
	}
}

func prepareStartupWorktreeForTest(t *testing.T, ctx context.Context, name string) *worktree.Info {
	t.Helper()
	var info *worktree.Info
	output, err := captureStderr(t, func() error {
		var createErr error
		info, _, createErr = prepareStartupWorktree(ctx, name, false, "local")
		return createErr
	})
	if err != nil {
		t.Fatalf("prepareStartupWorktree %q: %v", name, err)
	}
	if output != "" && !strings.Contains(output, "worktree") {
		t.Fatalf("unexpected worktree startup output = %q", output)
	}
	return info
}

func TestPrepareStartupWorktree_ChdirAndIndex(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-a")
	cwd, _ := os.Getwd()
	canonicalCwd, _ := config.CanonicalProjectRoot(cwd)
	if canonicalCwd != info.Path {
		t.Errorf("did not chdir into worktree: cwd=%s, want %s", canonicalCwd, info.Path)
	}
}

func TestPrepareStartupWorktree_AutoSlug(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	info := prepareStartupWorktreeForTest(t, context.Background(), "")
	if !strings.HasPrefix(info.Name, "task-") {
		t.Errorf("auto slug did not get task- prefix: %s", info.Name)
	}
}

// TestPrepareStartupWorktree_RecordsCLIOwner pins the creator identity of a
// worktree made by the command line. Without the record the worktree is
// anonymous: `chord worktree list` cannot name its creator after the repo index
// is dropped.
func TestPrepareStartupWorktree_RecordsCLIOwner(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-cli")
	owner, err := worktree.ReadOwner(context.Background(), info.Path)
	if err != nil {
		t.Fatalf("ReadOwner: %v", err)
	}
	if owner.Kind != worktree.OwnerKindCLI {
		t.Fatalf("owner = %+v, want a cli owner record", owner)
	}
	if owner.CreatedAt.IsZero() {
		t.Error("owner record should carry a creation time")
	}
	// The OWNER column reads the worktree's own git metadata, so it still names
	// the creator when the index is gone (entry == nil) or was rebuilt.
	if label := worktreeOwnerLabel(context.Background(), info.Path, nil); label != "cli" {
		t.Errorf("owner label = %q, want cli", label)
	}
}

func TestPrepareStartupWorktree_InvalidSlug(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	_, _, err := prepareStartupWorktree(context.Background(), "bad/name", false, "local")
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("expected slug validation error, got %v", err)
	}
}

func TestPrepareStartupWorktree_FailsOnBadGlobalConfig(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)
	t.Setenv("CHORD_CONFIG_HOME", flagConfigHome)
	// Malformed YAML prevents startup: the worktree path must surface the
	// parse error instead of proceeding with defaults.
	if err := os.WriteFile(filepath.Join(flagConfigHome, "config.yaml"), []byte("providers: [broken\n"), 0o644); err != nil {
		t.Fatalf("write malformed config: %v", err)
	}

	_, _, err := prepareStartupWorktree(context.Background(), "feat-bad-config", false, "local")
	if err == nil {
		t.Fatal("prepareStartupWorktree should fail for malformed global config")
	}
	if !strings.Contains(err.Error(), "parse config") {
		t.Fatalf("err = %v, want a config parse error", err)
	}
}

func TestWorktreeMetaForInfo_NilInputReturnsNil(t *testing.T) {
	if got := worktreeMetaForInfo(nil); got != nil {
		t.Errorf("nil input: got %+v, want nil", got)
	}
}

func TestResolveSessionWorktree_FindsInWorktree(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-a")

	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	// Sessions live under the repository content root key even when they ran
	// in a worktree; the worktree itself is recorded in the session metadata.
	mainPL, err := pl.LocateProject(info.RepoRoot)
	if err != nil {
		t.Fatalf("LocateProject: %v", err)
	}
	sid := "01HXXTESTSESSION0001"
	sessionDir := filepath.Join(pl.SessionsRoot, mainPL.ProjectKey, sid)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "main.jsonl"), []byte(`{"role":"user","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed main.jsonl: %v", err)
	}
	if err := recovery.SaveSessionMeta(sessionDir, recovery.SessionMeta{
		WorktreeName:   info.Name,
		WorktreeBranch: info.Branch,
		WorktreePath:   info.Path,
		RepoID:         info.RepoID,
		RepoRoot:       info.RepoRoot,
	}); err != nil {
		t.Fatalf("save meta: %v", err)
	}

	// Move cwd back to main repo to simulate "user runs chord resume <sid>" from main.
	chdirForTest(t, repo)

	got, err := resolveSessionWorktree(context.Background(), sid)
	if err != nil {
		t.Fatalf("resolveSessionWorktree: %v", err)
	}
	if got == nil || got.Worktree == nil {
		t.Fatalf("expected worktree resolution, got %+v", got)
	}
	if got.Worktree.Name != info.Name || got.Worktree.Path != info.Path {
		t.Errorf("resolved wrong worktree: got %+v, want name=%s path=%s", got.Worktree, info.Name, info.Path)
	}
	if got.ContentRoot != "" {
		t.Errorf("worktree session should not also carry a content root, got %q", got.ContentRoot)
	}
}

func TestResolveSessionWorktree_MainRepo(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	mainPL, err := pl.LocateProject(repo)
	if err != nil {
		t.Fatalf("LocateProject: %v", err)
	}
	sid := "01HXXMAINSESSION00001"
	sessionDir := filepath.Join(pl.SessionsRoot, mainPL.ProjectKey, sid)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "main.jsonl"), []byte(`{"role":"user","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A session stored under the content root key needs no worktree metadata:
	// resolution hands back the repository root itself.
	loc, err := resolveSessionWorktree(context.Background(), sid)
	if err != nil {
		t.Fatalf("resolveSessionWorktree: %v", err)
	}
	if loc == nil || loc.Worktree != nil {
		t.Errorf("main repo session resolved as worktree: %+v", loc)
	}
	if loc != nil && loc.ContentRoot != repo {
		t.Errorf("content root mismatch: got %s, want %s", loc.ContentRoot, repo)
	}
}

func TestResolveSessionWorktree_NotFound(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	_, err := resolveSessionWorktree(context.Background(), "01HXNOSUCHSESSION0000")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected not-found error, got %v", err)
	}
}

func TestResolveSessionWorktree_NonGitProject(t *testing.T) {
	withTestStateDir(t)
	project := t.TempDir()
	chdirForTest(t, project)

	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	projectPL, err := pl.LocateProject(project)
	if err != nil {
		t.Fatalf("LocateProject: %v", err)
	}
	sid := "01HXNONGITSESSION01"
	writeTestSessionMain(t, projectPL.ProjectSessionsDir, sid, `{"role":"user","content":"hi"}`+"\n")

	loc, err := resolveSessionWorktree(context.Background(), sid)
	if err != nil {
		t.Fatalf("resolveSessionWorktree: %v", err)
	}
	if loc == nil || loc.ContentRoot == "" || loc.Worktree != nil {
		t.Fatalf("expected non-git content root resolution, got %+v", loc)
	}
	canonicalProject, err := config.CanonicalProjectRoot(project)
	if err != nil {
		t.Fatalf("canonical project: %v", err)
	}
	if loc.ContentRoot != canonicalProject {
		t.Errorf("content root mismatch: got %s, want %s", loc.ContentRoot, canonicalProject)
	}
}

func TestResolveSessionWorktree_NonGitProjectNotFound(t *testing.T) {
	withTestStateDir(t)
	project := t.TempDir()
	chdirForTest(t, project)

	_, err := resolveSessionWorktree(context.Background(), "01HXNONGITNOSUCH01")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	if strings.Contains(err.Error(), "resolve git main root") || strings.Contains(err.Error(), "not a git repository") {
		t.Fatalf("non-git project should fall back to current project lookup, got %v", err)
	}
	if !strings.Contains(err.Error(), "not found in project") {
		t.Fatalf("expected project not-found error, got %v", err)
	}
}

// TestResolveSessionWorktree_FromInsideWorktree verifies that running
// `chord resume <main-sid>` from inside a worktree directory still reports
// the repository content root, so the resume command can chdir back to it
// instead of computing a worktree-local project key.
func TestResolveSessionWorktree_FromInsideWorktree(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	// prepareStartupWorktreeForTest chdirs into the new worktree, so the rest
	// of the test runs from inside it.
	prepareStartupWorktreeForTest(t, context.Background(), "feat-x")

	// Seed a session under the content root key, as a main-checkout session
	// would be stored.
	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	mainPL, err := pl.LocateProject(repo)
	if err != nil {
		t.Fatalf("LocateProject(main): %v", err)
	}
	sid := "01HXMAINFROMWT000001"
	sessionDir := filepath.Join(pl.SessionsRoot, mainPL.ProjectKey, sid)
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "main.jsonl"), []byte(`{"role":"user","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Cwd is currently the worktree (prepareStartupWorktree chdir'd).
	loc, err := resolveSessionWorktree(context.Background(), sid)
	if err != nil {
		t.Fatalf("resolveSessionWorktree from inside worktree: %v", err)
	}
	if loc == nil || loc.Worktree != nil {
		t.Fatalf("expected content root resolution, got %+v", loc)
	}
	if loc.ContentRoot != repo {
		t.Errorf("content root mismatch: got %s, want %s", loc.ContentRoot, repo)
	}
}

func startupWorktreeFromCwdForTest(t *testing.T, mode string) *worktree.Info {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	info, _ := startupWorktreeFromCwdProbe(context.Background(), cwd, probeContentRoot(context.Background(), cwd), mode)
	return info
}

// TestStartupWorktreeFromCwdBindsCheckout pins the plain `cd <checkout> &&
// chord` case: the checkout is detected as the session's binding without a flag
// naming it, so the session records where it works and another process can see
// it as a holder. The main checkout is not a worktree, so a plain start there
// binds nothing.
func TestStartupWorktreeFromCwdBindsCheckout(t *testing.T) {
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)

	// prepareStartupWorktree leaves the process inside the new checkout, which
	// is exactly the manual `cd <checkout>` case.
	info := prepareStartupWorktreeForTest(t, context.Background(), "feat-startup")

	got := startupWorktreeFromCwdForTest(t, "local")
	if got == nil || got.Name != info.Name || got.Path != info.Path {
		t.Fatalf("startupWorktreeFromCwdForTest = %+v, want the checkout just entered %+v", got, info)
	}

	// A subdirectory of the checkout still resolves to the checkout root: the
	// binding is the checkout, not the directory chord happened to be started
	// from.
	nested := filepath.Join(info.Path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	chdirForTest(t, nested)
	got = startupWorktreeFromCwdForTest(t, "local")
	if got == nil || got.Path != info.Path {
		t.Fatalf("startupWorktreeFromCwdForTest from a subdirectory = %+v, want %s", got, info.Path)
	}

	chdirForTest(t, repo)
	if got := startupWorktreeFromCwdForTest(t, "local"); got != nil {
		t.Fatalf("startupWorktreeFromCwdForTest in the main checkout = %+v, want nil", got)
	}
}

func TestStartupWorktreeBindsFreshSessionWithVerifiedConfig(t *testing.T) {
	for _, mode := range []string{"plain", "continue"} {
		t.Run(mode, func(t *testing.T) {
			cmd := newRootCmd()
			withTestStateDir(t)
			setProjectTrustFlagsForTest(t, false, true)
			repo := setupStartupRepo(t)
			chdirForTest(t, repo)
			writeStartupTestConfig(t, "worktree:\n  branch_prefix: global/\n")
			writeProjectConfigForTrustTest(t, repo, "worktree:\n  branch_prefix: project/\n")
			info := prepareStartupWorktreeForTest(t, t.Context(), "sample")
			nested := filepath.Join(info.Path, "nested")
			if err := os.Mkdir(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			chdirForTest(t, nested)

			prevInit, prevContinue := initAppRunner, flagContinueSession
			prevTakeover, prevResume := flagTakeoverSession, flagResumeSession
			prevExpected := flagTakeoverExpectedIdentity
			prevInfo, prevMeta, prevReason := flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason
			t.Cleanup(func() {
				initAppRunner, flagContinueSession = prevInit, prevContinue
				flagTakeoverSession, flagResumeSession = prevTakeover, prevResume
				flagTakeoverExpectedIdentity = prevExpected
				flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = prevInfo, prevMeta, prevReason
			})
			flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = nil, nil, ""
			flagTakeoverSession, flagResumeSession = "", ""
			flagTakeoverExpectedIdentity = recovery.TakeoverCheckpointIdentity{}
			flagContinueSession = mode == "continue"
			stop := errors.New("captured startup options")
			var opts sessionStartupOptions
			initAppRunner = func(_ bool, _ string, o sessionStartupOptions) (*AppContext, error) {
				opts = o
				return nil, stop
			}
			if err := runRoot(cmd, nil); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			if !opts.BindLaunchWorktree || opts.ProjectTrustDecision != nil || opts.NewSessionMeta != nil || flagWorktreeStartupInfo != nil {
				t.Fatalf("expected checkout detection after project verification, got %+v", opts)
			}
			plan, err := planInitAppStartup(repo, nested, trustOnceGate())
			if err != nil {
				t.Fatal(err)
			}
			ac := &AppContext{Ctx: t.Context()}
			applyInitAppStartupPlan(ac, plan)
			writeProjectConfigForTrustTest(t, repo, "worktree:\n  branch_prefix: other/\n")
			opts.bindLaunchWorktree(ac, nil)
			if got := activeWorktreeInfo(ac); got == nil || got.Path != info.Path || got.Branch != "project/sample" || flagWorktreeStartupReason != recovery.WorktreeSwitchStartup {
				t.Fatalf("startup checkout = %+v, reason = %q", got, flagWorktreeStartupReason)
			}
			session, err := planSessionStartup(ac.ProjectLocator.ProjectSessionsDir, ac.PathLocator.StateDir, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer session.SessionLock.Release()
			meta, err := recovery.LoadSessionMeta(session.SessionDir)
			if err != nil || meta.WorktreePath != info.Path || meta.WorktreeName != info.Name {
				t.Fatalf("session binding = %+v, err = %v", meta, err)
			}
		})
	}
}

// newContinueStartupSession sets up a repository with one chord-managed
// worktree and one session under the repository key, then leaves cwd at the
// repository root: the position `chord --continue` starts from, just as if the
// user had left the checkout before reopening the session.
func newContinueStartupSession(t *testing.T, name, sid string) (sessionDir string, info *worktree.Info) {
	t.Helper()
	repo := setupStartupRepo(t)
	withTestStateDir(t)
	chdirForTest(t, repo)
	info = prepareStartupWorktreeForTest(t, context.Background(), name)

	pl, err := startupPathLocator()
	if err != nil {
		t.Fatalf("startupPathLocator: %v", err)
	}
	repoPL, err := pl.LocateProject(repo)
	if err != nil {
		t.Fatalf("LocateProject: %v", err)
	}
	sessionDir = filepath.Join(repoPL.ProjectSessionsDir, sid)
	writeTestSessionMain(t, repoPL.ProjectSessionsDir, sid, `{"role":"user","content":"hi"}`+"\n")
	chdirForTest(t, repo)
	return sessionDir, info
}

func releaseContinueStartupPlan(t *testing.T, plan sessionStartupPlan) {
	t.Helper()
	if plan.SessionLock == nil {
		t.Fatal("--continue plan did not acquire a session lock")
	}
	t.Cleanup(func() {
		if err := plan.SessionLock.Release(); err != nil {
			t.Errorf("release session lock: %v", err)
		}
	})
}

// TestResolveContinueStartupEntersRecordedWorktree pins the binding half of
// --continue: the session it claims recorded the checkout it was working in,
// and planning --continue from the repository root resolves that checkout
// before the agent anchors its tool, git and LSP roots at the launch
// directory.
func TestResolveContinueStartupEntersRecordedWorktree(t *testing.T) {
	const sid = "01HXXCONTINUE0000001"
	sessionDir, info := newContinueStartupSession(t, "feat-continue", sid)
	if err := recovery.SaveSessionMeta(sessionDir, recovery.SessionMeta{
		WorktreeName:   info.Name,
		WorktreeBranch: info.Branch,
		WorktreePath:   info.Path,
		RepoID:         info.RepoID,
		RepoRoot:       info.RepoRoot,
	}); err != nil {
		t.Fatalf("save session meta: %v", err)
	}

	plan, wt, _, err := resolveContinueStartup(context.Background(), "local")
	if err != nil {
		t.Fatalf("resolveContinueStartup: %v", err)
	}
	releaseContinueStartupPlan(t, plan)
	if plan.SessionDir != sessionDir {
		t.Fatalf("--continue chose %s, want %s", plan.SessionDir, sessionDir)
	}
	if wt == nil {
		t.Fatal("--continue did not resolve the checkout the session recorded")
	}
	if wt.Name != info.Name || wt.Path != info.Path {
		t.Errorf("resolved checkout = %+v, want name=%s path=%s", wt, info.Name, info.Path)
	}
}

// TestResolveContinueStartupKeepsLaunchDirWithoutCheckout is the main-checkout
// case: a session that recorded no checkout keeps --continue in the launch
// directory instead of inventing one.
func TestResolveContinueStartupKeepsLaunchDirWithoutCheckout(t *testing.T) {
	const sid = "01HXXCONTINUE0000002"
	sessionDir, _ := newContinueStartupSession(t, "feat-continue-plain", sid)

	plan, wt, _, err := resolveContinueStartup(context.Background(), "local")
	if err != nil {
		t.Fatalf("resolveContinueStartup: %v", err)
	}
	releaseContinueStartupPlan(t, plan)
	if plan.SessionDir != sessionDir {
		t.Fatalf("--continue chose %s, want %s", plan.SessionDir, sessionDir)
	}
	if wt != nil {
		t.Fatalf("--continue resolved checkout %+v for a session that recorded none", wt)
	}
}

// TestResolveContinueStartupDropsGoneCheckout pins the other fallback: a
// recorded checkout that is no longer there is not entered, and the session
// record is cleared with a fallback boundary instead of keeping a claim on a
// path nothing is in.
func TestResolveContinueStartupDropsGoneCheckout(t *testing.T) {
	const sid = "01HXXCONTINUE0000003"
	sessionDir, info := newContinueStartupSession(t, "feat-continue-gone", sid)
	if err := recovery.SaveSessionMeta(sessionDir, recovery.SessionMeta{
		WorktreeName:   info.Name,
		WorktreeBranch: info.Branch,
		WorktreePath:   info.Path,
		RepoID:         info.RepoID,
		RepoRoot:       info.RepoRoot,
	}); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
	if err := os.RemoveAll(info.Path); err != nil {
		t.Fatalf("remove checkout: %v", err)
	}

	var plan sessionStartupPlan
	var wt *worktree.Info
	var resolveErr error
	warning, err := captureStderr(t, func() error {
		plan, wt, _, resolveErr = resolveContinueStartup(context.Background(), "local")
		return resolveErr
	})
	if err != nil {
		t.Fatalf("resolveContinueStartup: %v", err)
	}
	releaseContinueStartupPlan(t, plan)
	if plan.SessionDir != sessionDir {
		t.Fatalf("--continue chose %s, want %s", plan.SessionDir, sessionDir)
	}
	if wt != nil {
		t.Fatalf("--continue entered the gone checkout %+v", wt)
	}
	if !strings.Contains(warning, "no longer") {
		t.Errorf("gone checkout warning = %q, want it to say the checkout is gone", warning)
	}
	meta, err := recovery.LoadSessionMeta(sessionDir)
	if err != nil || meta == nil {
		t.Fatalf("load session meta: meta=%v err=%v", meta, err)
	}
	if meta.WorktreePath != "" || meta.WorktreeName != "" || meta.WorktreeBranch != "" {
		t.Errorf("session still records the gone checkout: %+v", meta)
	}
	if len(meta.WorktreeTimeline) == 0 {
		t.Fatal("gone checkout left no fallback boundary in the session record")
	}
	last := meta.WorktreeTimeline[len(meta.WorktreeTimeline)-1]
	if !last.Fallback || last.Reason != recovery.WorktreeSwitchResumeFallback || last.Path != info.Path {
		t.Errorf("fallback boundary = %+v, want a %s entry for %s", last, recovery.WorktreeSwitchResumeFallback, info.Path)
	}
}

// TestResolveContinueStartupAdoptsLaunchCheckoutWithoutARecord pins the other
// half of --continue: the claimed session recorded no checkout, but chord was
// launched from inside a checkout, so the continuation works there and has to
// record it. Without the binding another process cannot see this session as a
// holder of the checkout and could remove the directory it is working in.
func TestResolveContinueStartupAdoptsLaunchCheckoutWithoutARecord(t *testing.T) {
	const sid = "01HXXCONTINUE0000004"
	sessionDir, info := newContinueStartupSession(t, "feat-continue-launch", sid)
	chdirForTest(t, info.Path)

	plan, wt, _, err := resolveContinueStartup(context.Background(), "local")
	if err != nil {
		t.Fatalf("resolveContinueStartup: %v", err)
	}
	releaseContinueStartupPlan(t, plan)
	if plan.SessionDir != sessionDir {
		t.Fatalf("--continue chose %s, want %s", plan.SessionDir, sessionDir)
	}
	if wt == nil {
		t.Fatal("--continue did not adopt the checkout it was launched inside")
	}
	if wt.Name != info.Name || wt.Path != info.Path {
		t.Errorf("adopted checkout = %+v, want name=%s path=%s", wt, info.Name, info.Path)
	}
}

// TestResumeSessionWorktreeAdoptsLaunchCheckoutWithoutARecord pins --resume's
// half of the same rule, plus the main-checkout launch that must keep binding
// nothing: there is no checkout to adopt, so the session stays in the launch
// directory exactly as before.
func TestResumeSessionWorktreeAdoptsLaunchCheckoutWithoutARecord(t *testing.T) {
	const sid = "01HXXRESUME00000001"
	_, info := newContinueStartupSession(t, "feat-resume-launch", sid)
	chdirForTest(t, info.Path)

	got, _ := resumeSessionWorktree(context.Background(), sid, "local")
	if got == nil || got.Name != info.Name || got.Path != info.Path {
		t.Fatalf("--resume = %+v, want the checkout chord was launched inside name=%s path=%s", got, info.Name, info.Path)
	}

	chdirForTest(t, info.RepoRoot)
	if got, _ := resumeSessionWorktree(context.Background(), sid, "local"); got != nil {
		t.Fatalf("--resume bound checkout %+v for a main-checkout launch", got)
	}
}

// TestWorktreeCommandsRequireGit pins the CLI counterpart of the hidden
// worktree tools: every worktree entry point needs git, and refuses with a
// message naming the missing binary instead of a repository error.
func TestWorktreeCommandsRequireGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	withTestStateDir(t)
	t.Setenv("PATH", t.TempDir())

	if err := requireWorktreeGit(); !errors.Is(err, worktree.ErrGitUnavailable) {
		t.Fatalf("requireWorktreeGit error = %v, want ErrGitUnavailable", err)
	}
	if _, _, err := prepareStartupWorktree(context.Background(), "feat-nogit", false, "local"); !errors.Is(err, worktree.ErrGitUnavailable) {
		t.Fatalf("prepareStartupWorktree error = %v, want ErrGitUnavailable", err)
	}
	listCmd := newWorktreeCmd()
	listCmd.SetArgs([]string{"list"})
	if err := listCmd.Execute(); !errors.Is(err, worktree.ErrGitUnavailable) {
		t.Fatalf("`chord worktree list` error = %v, want ErrGitUnavailable", err)
	}
}

// TestResumeSessionWorktreePrefersRecordedCheckout pins that the launch
// checkout only fills a gap: a session that recorded a different checkout is
// resumed there, not in the checkout chord happened to start from.
func TestResumeSessionWorktreePrefersRecordedCheckout(t *testing.T) {
	const sid = "01HXXRESUME00000002"
	sessionDir, recorded := newContinueStartupSession(t, "feat-resume-recorded", sid)
	chdirForTest(t, recorded.RepoRoot)
	launched := prepareStartupWorktreeForTest(t, context.Background(), "feat-resume-other")
	if launched.Path == recorded.Path {
		t.Fatalf("test setup reused one checkout for both worktrees: %s", launched.Path)
	}
	if err := recovery.SaveSessionMeta(sessionDir, recovery.SessionMeta{
		WorktreeName:   recorded.Name,
		WorktreeBranch: recorded.Branch,
		WorktreePath:   recorded.Path,
		RepoID:         recorded.RepoID,
		RepoRoot:       recorded.RepoRoot,
	}); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
	chdirForTest(t, launched.Path)

	got, _ := resumeSessionWorktree(context.Background(), sid, "local")
	if got == nil || got.Path != recorded.Path {
		t.Fatalf("--resume = %+v, want the recorded checkout %s", got, recorded.Path)
	}
}
