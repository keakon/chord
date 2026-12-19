package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type openedArtifactFile struct {
	file         *os.File
	roots        []*os.Root
	info         os.FileInfo
	parentPath   string
	parentInfo   os.FileInfo
	sessionPath  string
	sessionInfo  os.FileInfo
	artifactPath string
	artifactInfo os.FileInfo
	targetPath   string
	resolvedPath string
}

func (f *openedArtifactFile) Close() error {
	if f == nil {
		return nil
	}
	var err error
	if f.file != nil {
		err = f.file.Close()
	}
	for _, v := range slices.Backward(f.roots) {
		if closeErr := v.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}

func (f *openedArtifactFile) verifyStable() error {
	if f == nil || f.file == nil || f.info == nil {
		return fmt.Errorf("artifact file is unavailable")
	}
	if err := verifyArtifactFileStable(f.file, f.info); err != nil {
		return err
	}
	for _, item := range []struct {
		name string
		path string
		info os.FileInfo
	}{
		{name: "configured project sessions directory", path: f.parentPath, info: f.parentInfo},
		{name: "active session directory", path: f.sessionPath, info: f.sessionInfo},
		{name: "artifact root", path: f.artifactPath, info: f.artifactInfo},
	} {
		current, err := os.Lstat(item.path)
		if err != nil {
			return fmt.Errorf("verify %s: %w", item.name, err)
		}
		if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(item.info, current) {
			return fmt.Errorf("%s was replaced", item.name)
		}
	}
	if current, err := os.Stat(f.targetPath); err != nil {
		return fmt.Errorf("verify artifact path: %w", err)
	} else if !os.SameFile(f.info, current) {
		return fmt.Errorf("artifact path was replaced")
	}
	return nil
}

func verifyArtifactFileStable(file *os.File, before os.FileInfo) error {
	if file == nil || before == nil {
		return fmt.Errorf("artifact file is unavailable")
	}
	after, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat artifact after read: %w", err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		return fmt.Errorf("artifact changed during read")
	}
	return nil
}

func hashArtifactFile(file *os.File, size int64) (string, error) {
	if file == nil || size < 0 {
		return "", fmt.Errorf("artifact file is unavailable")
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(file, 0, size)); err != nil {
		return "", fmt.Errorf("hash artifact: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openArtifactFile(projectSessionsDir, sessionDir, relPath string) (*openedArtifactFile, error) {
	if !artifactReadRootSupported() {
		return nil, fmt.Errorf("artifact root identity checks are unavailable on this platform")
	}
	projectSessionsDir = strings.TrimSpace(projectSessionsDir)
	sessionDir = strings.TrimSpace(sessionDir)
	if projectSessionsDir == "" {
		return nil, fmt.Errorf("configured project sessions directory is unavailable")
	}
	if sessionDir == "" {
		return nil, fmt.Errorf("session directory is unavailable")
	}
	rootName, err := artifactRootName(relPath)
	if err != nil {
		return nil, err
	}
	parentPath := filepath.Clean(projectSessionsDir)
	sessionPath := filepath.Clean(sessionDir)
	sessionID := filepath.Base(sessionPath)
	if !validArtifactSessionID(sessionID) {
		return nil, fmt.Errorf("session directory has an invalid session ID")
	}
	if sessionPath != filepath.Join(parentPath, sessionID) {
		return nil, fmt.Errorf("session directory is not a direct child of the configured project sessions directory")
	}
	parentInfo, err := os.Lstat(parentPath)
	if err != nil {
		return nil, fmt.Errorf("stat configured project sessions directory: %w", err)
	}
	if !parentInfo.IsDir() {
		return nil, fmt.Errorf("configured project sessions directory is not a directory")
	}
	parentRoot, err := os.OpenRoot(parentPath)
	if err != nil {
		return nil, fmt.Errorf("open configured project sessions directory: %w", err)
	}
	openedParent, err := parentRoot.Stat(".")
	if err != nil || !os.SameFile(parentInfo, openedParent) {
		_ = parentRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("stat opened project sessions directory: %w", err)
		}
		return nil, fmt.Errorf("configured project sessions directory was replaced")
	}

	sessionInfo, err := parentRoot.Lstat(sessionID)
	if err != nil {
		_ = parentRoot.Close()
		return nil, fmt.Errorf("stat active session directory: %w", err)
	}
	if sessionInfo.Mode()&os.ModeSymlink != 0 || !sessionInfo.IsDir() {
		_ = parentRoot.Close()
		return nil, fmt.Errorf("active session directory must be a real directory")
	}
	sessionRoot, err := parentRoot.OpenRoot(sessionID)
	if err != nil {
		_ = parentRoot.Close()
		return nil, fmt.Errorf("open active session directory: %w", err)
	}
	openedSession, err := sessionRoot.Stat(".")
	if err != nil || !os.SameFile(sessionInfo, openedSession) {
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("stat opened active session directory: %w", err)
		}
		return nil, fmt.Errorf("active session directory was replaced")
	}

	artifactInfo, err := sessionRoot.Lstat(rootName)
	if err != nil {
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("stat artifact root: %w", err)
	}
	if artifactInfo.Mode()&os.ModeSymlink != 0 || !artifactInfo.IsDir() {
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("artifact root must be a real directory")
	}
	artifactRoot, err := sessionRoot.OpenRoot(rootName)
	if err != nil {
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("open artifact root: %w", err)
	}
	openedArtifactRoot, err := artifactRoot.Stat(".")
	if err != nil || !os.SameFile(artifactInfo, openedArtifactRoot) {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("stat opened artifact root: %w", err)
		}
		return nil, fmt.Errorf("artifact root was replaced")
	}

	resolved, err := ResolveSessionArtifactPath(sessionPath, relPath)
	if err != nil {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, err
	}
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Join(sessionPath, rootName))
	if err != nil {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("resolve artifact root: %w", err)
	}
	targetRel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || targetRel == "." || targetRel == ".." || strings.HasPrefix(targetRel, ".."+string(filepath.Separator)) || filepath.IsAbs(targetRel) {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("artifact path escapes artifact root")
	}
	targetInfo, err := artifactRoot.Stat(targetRel)
	if err != nil {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("stat artifact: %w", err)
	}
	if !targetInfo.Mode().IsRegular() {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("artifact target is not a regular file")
	}
	f, err := artifactRoot.OpenFile(targetRel, artifactReadOpenFlags, 0)
	if err != nil {
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		return nil, fmt.Errorf("open artifact: %w", err)
	}
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(targetInfo, openedInfo) {
		_ = f.Close()
		_ = artifactRoot.Close()
		_ = sessionRoot.Close()
		_ = parentRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("stat opened artifact: %w", err)
		}
		return nil, fmt.Errorf("artifact file was replaced")
	}
	return &openedArtifactFile{
		file:         f,
		roots:        []*os.Root{parentRoot, sessionRoot, artifactRoot},
		info:         openedInfo,
		parentPath:   parentPath,
		parentInfo:   parentInfo,
		sessionPath:  sessionPath,
		sessionInfo:  sessionInfo,
		artifactPath: filepath.Join(sessionPath, rootName),
		artifactInfo: artifactInfo,
		targetPath:   filepath.Join(sessionPath, filepath.FromSlash(relPath)),
		resolvedPath: resolved,
	}, nil
}

func artifactRootName(relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" {
		return "", fmt.Errorf("artifact path is required")
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("artifact path must be session-relative")
	}
	clean := filepath.Clean(filepath.FromSlash(relPath))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact path escapes session directory")
	}
	rootName, _, _ := strings.Cut(clean, string(filepath.Separator))
	if rootName != "artifacts" && rootName != "images" {
		return "", fmt.Errorf("artifact path must be under artifacts/ or images/")
	}
	return rootName, nil
}

func validArtifactSessionID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\\`) && !strings.HasSuffix(id, ".deleting")
}
