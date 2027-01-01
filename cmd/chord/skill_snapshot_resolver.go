package main

import (
	"os"
	"path/filepath"
)

// skillSnapshotPathResolver resolves symlinks for one project trust discovery
// pass, reusing resolved directory prefixes across declarations under the same
// tree. It is not safe for concurrent use and must not be reused across scans.
type skillSnapshotPathResolver struct {
	dirs map[string]string
}

func newSkillSnapshotPathResolver() *skillSnapshotPathResolver {
	return &skillSnapshotPathResolver{dirs: make(map[string]string)}
}

// resolve mirrors filepath.EvalSymlinks for the absolute, clean declaration
// paths produced by skill snapshot reads.
func (r *skillSnapshotPathResolver) resolve(path string) (string, error) {
	if r == nil || !filepath.IsAbs(path) {
		return filepath.EvalSymlinks(path)
	}
	dir, name := filepath.Split(path)
	if name == "" {
		return filepath.EvalSymlinks(path)
	}
	resolvedDir, err := r.resolveDir(filepath.Clean(dir))
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(resolvedDir, name)
	info, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return candidate, nil
	}
	target, err := os.Readlink(candidate)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(resolvedDir, target)
	}
	return filepath.EvalSymlinks(target)
}

func (r *skillSnapshotPathResolver) resolveDir(dir string) (string, error) {
	if resolved, ok := r.dirs[dir]; ok {
		return resolved, nil
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		r.dirs[dir] = resolved
		return resolved, nil
	}
	resolvedParent, err := r.resolveDir(parent)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(resolvedParent, filepath.Base(dir))
	info, err := os.Lstat(candidate)
	if err != nil {
		return "", err
	}
	resolved := candidate
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(candidate)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(resolvedParent, target)
		}
		resolved, err = filepath.EvalSymlinks(target)
		if err != nil {
			return "", err
		}
	}
	r.dirs[dir] = resolved
	if _, ok := r.dirs[resolved]; !ok {
		r.dirs[resolved] = resolved
	}
	return resolved, nil
}
