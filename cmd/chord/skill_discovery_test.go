package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"testing"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/keakon/chord/internal/skill"
)

// writeSkillDeclarationFile writes a neutral skill declaration at a slash
// separated path below root.
func writeSkillDeclarationFile(t *testing.T, root, rel string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---\nname: sample\ndescription: sample helper\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// doublestarSkillMatches returns the sorted matches of the pattern the skill
// discovery used before projectSkillDeclarationPaths took over.
func doublestarSkillMatches(t *testing.T, root string) []string {
	t.Helper()
	matches, err := doublestar.Glob(os.DirFS(root), "**/SKILL.md")
	if err != nil {
		t.Fatalf("doublestar.Glob: %v", err)
	}
	sort.Strings(matches)
	return matches
}

func compareDeclarationPathSets(t *testing.T, root string) {
	t.Helper()
	got := projectSkillDeclarationPaths(root)
	want := doublestarSkillMatches(t, root)
	if !slices.Equal(got, want) {
		t.Fatalf("projectSkillDeclarationPaths(%s) = %v, want doublestar %v", root, got, want)
	}
}

// TestProjectSkillDeclarationPathsMatchesDoublestar pins the traversal
// semantics projectSkillDeclarationPaths took over from
// doublestar.Glob(os.DirFS(dir), "**/SKILL.md"): the root and hidden
// directories are traversed, directory symlinks are followed, any entry named
// SKILL.md is reported (including directories and dangling symlinks), and a
// directory named SKILL.md is still searched below.
func TestProjectSkillDeclarationPathsMatchesDoublestar(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{
		"SKILL.md",
		"plain/SKILL.md",
		"plain/nested/SKILL.md",
		".hidden/SKILL.md",
		"deep/a/b/SKILL.md",
		"declared-dir/SKILL.md/inner/SKILL.md",
	} {
		writeSkillDeclarationFile(t, root, rel)
	}
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		writeSkillDeclarationFile(t, outside, "SKILL.md")
		writeSkillDeclarationFile(t, outside, "sub/SKILL.md")
		for link, target := range map[string]string{
			"linked":     outside,  // absolute target
			"chain":      "linked", // symlink to a symlinked directory
			"skill-link": "plain",  // directory symlink with declarations below
		} {
			targetPath := target
			if filepath.IsAbs(targetPath) {
				var err error
				targetPath, err = filepath.EvalSymlinks(targetPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(targetPath, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
		}
		// A symlink named SKILL.md pointing at a directory, and a dangling
		// symlink named SKILL.md: both are reported without being skipped.
		if err := os.MkdirAll(filepath.Join(root, "decl-symlink"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "plain"), filepath.Join(root, "decl-symlink", "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "dangling"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing.md", filepath.Join(root, "dangling", "SKILL.md")); err != nil {
			t.Fatal(err)
		}
	}
	compareDeclarationPathSets(t, root)
}

// TestProjectSkillDeclarationPathsIgnoresUnreadableDir pins that a directory
// read error is skipped, not fatal: the readable declarations still load.
func TestProjectSkillDeclarationPathsIgnoresUnreadableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
	root := t.TempDir()
	writeSkillDeclarationFile(t, root, "plain/SKILL.md")
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSkillDeclarationFile(t, root, "locked/SKILL.md")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o755) }()
	compareDeclarationPathSets(t, root)
}

// TestProjectSkillDeclarationPathsMissingRootReturnsNothing pins the missing
// directory behavior: no matches and no error, as the doublestar ErrNotExist
// branch did.
func TestProjectSkillDeclarationPathsMissingRootReturnsNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	if got := projectSkillDeclarationPaths(missing); got != nil {
		t.Fatalf("projectSkillDeclarationPaths(%s) = %v, want nil", missing, got)
	}
	var budget int64 = 1 << 20
	snapshots, err := readProjectSkillSnapshotsWithResolver(SkillDir{Path: missing}, &budget, newSkillSnapshotPathResolver())
	if err != nil || snapshots != nil {
		t.Fatalf("readProjectSkillSnapshots on a missing dir = %+v, %v", snapshots, err)
	}
}

// TestSkillSnapshotPathResolverMatchesEvalSymlinks pins the caching symlink
// resolver to filepath.EvalSymlinks semantics: the resolved path is identical
// for regular files, relative and absolute symlinks, chained directory
// symlinks and dangling links, and errors agree.
func TestSkillSnapshotPathResolverMatchesEvalSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(real, "SKILL.md")
	if err := os.WriteFile(main, []byte("body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	side := filepath.Join(real, "chord.yaml")
	if err := os.WriteFile(side, []byte("when_to_use: guidance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("SKILL.md", filepath.Join(real, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("alias.md", filepath.Join(real, "alias2.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "chord.yaml"), filepath.Join(root, "abs.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("linked", filepath.Join(root, "chain")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.md", filepath.Join(real, "dangling.md")); err != nil {
		t.Fatal(err)
	}

	paths := []string{
		main,
		side,
		filepath.Join(real, "alias.md"),
		filepath.Join(real, "alias2.md"),
		filepath.Join(root, "abs.md"),
		filepath.Join(root, "linked", "SKILL.md"),
		filepath.Join(root, "linked", "alias2.md"),
		filepath.Join(root, "chain", "chord.yaml"),
		filepath.Join(root, "chain", "dangling.md"),
		filepath.Join(real, "dangling.md"),
		filepath.Join(root, "missing.md"),
		filepath.Join(root, "linked", "missing.md"),
	}
	resolver := newSkillSnapshotPathResolver()
	for _, path := range paths {
		want, wantErr := filepath.EvalSymlinks(path)
		got, gotErr := resolver.resolve(path)
		if (wantErr == nil) != (gotErr == nil) {
			t.Errorf("resolve(%s) error = %v, want EvalSymlinks error %v", path, gotErr, wantErr)
			continue
		}
		if wantErr == nil && got != want {
			t.Errorf("resolve(%s) = %q, want %q", path, got, want)
		}
	}
}

// TestReadSnapshotWithResolverMatchesReadSnapshot pins the snapshot reader to
// produce identical declarations whether resolution uses filepath.EvalSymlinks
// directly, a nil resolver (the documented fallback) or the caching resolver.
func TestReadSnapshotWithResolverMatchesReadSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: sample\ndescription: sample helper\n---\nbody\n"
	for name, data := range map[string]string{
		"SKILL.md":   body,
		"chord.yaml": "when_to_use: guidance\n",
		"agent.yaml": "context: inline\n",
	} {
		if err := os.WriteFile(filepath.Join(target, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("target", filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "linked", "SKILL.md")

	viaEval, err := skill.ReadSnapshot(path, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	resolver := newSkillSnapshotPathResolver()
	for name, snapshot := range map[string]*skill.Snapshot{
		"nil resolver":     mustReadSnapshot(t, path, os.ReadFile, nil),
		"caching resolver": mustReadSnapshot(t, path, os.ReadFile, resolver.resolve),
	} {
		if len(snapshot.Files) != len(viaEval.Files) {
			t.Fatalf("%s: files = %d, want %d", name, len(snapshot.Files), len(viaEval.Files))
		}
		for i := range viaEval.Files {
			want, got := viaEval.Files[i], snapshot.Files[i]
			if want.Path != got.Path || want.Target != got.Target || string(want.Data) != string(got.Data) {
				t.Fatalf("%s: declaration %d = %+v, want %+v", name, i, got, want)
			}
		}
	}

	// A dangling sidecar fails the same way with the caching resolver as with
	// filepath.EvalSymlinks.
	if err := os.Remove(filepath.Join(target, "agent.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.yaml", filepath.Join(target, "agent.yaml")); err != nil {
		t.Fatal(err)
	}
	_, evalErr := skill.ReadSnapshot(path, os.ReadFile)
	_, cacheErr := skill.ReadSnapshotWithResolver(path, os.ReadFile, newSkillSnapshotPathResolver().resolve)
	if evalErr == nil || cacheErr == nil {
		t.Fatalf("dangling sidecar: eval error %v, cached error %v", evalErr, cacheErr)
	}
}

func mustReadSnapshot(t *testing.T, path string, readFile func(string) ([]byte, error), resolve func(string) (string, error)) *skill.Snapshot {
	t.Helper()
	snapshot, err := skill.ReadSnapshotWithResolver(path, readFile, resolve)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}
