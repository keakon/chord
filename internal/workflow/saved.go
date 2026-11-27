package workflow

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/keakon/chord/internal/privatefs"
)

// SavedWorkflowDir locates the project's saved workflow definitions.
// A name is a plain identifier: no separators, traversal or absolute paths.
func SavedWorkflowDir(projectRoot string) string {
	return filepath.Join(strings.TrimSpace(projectRoot), ".chord", "workflows")
}

func validSavedName(name string) error {
	if name == "" {
		return fmt.Errorf("workflow name is required")
	}
	if len(name) > MaxNodeIDLength {
		return fmt.Errorf("workflow name exceeds %d bytes", MaxNodeIDLength)
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("workflow name %q may only contain letters, digits, '_' and '-'", name)
	}
	return nil
}

// LoadSavedData parses a trusted workflow byte snapshot. It accepts both
// canonical JSON (what Save writes) and YAML saved workflows.
func LoadSavedData(data []byte) (*Definition, error) {
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
		return ParseJSON(trimmed)
	}
	return ParseYAML(data)
}

// SaveOptions controls the explicit user-confirmed save operation.
type SaveOptions struct {
	// Overwrite must be set deliberately when the target already exists.
	Overwrite bool
}

// ErrSavedWorkflowExists is returned when a save would overwrite a user file
// without explicit confirmation.
var ErrSavedWorkflowExists = errors.New("saved workflow already exists")

// Save persists a validated definition as YAML. It writes atomically and
// never overwrites an existing file unless Overwrite was explicitly requested.
func Save(projectRoot, name string, def *Definition, opts SaveOptions) error {
	projectRoot = filepath.Clean(strings.TrimSpace(projectRoot))
	info, err := os.Lstat(projectRoot)
	if err != nil {
		return fmt.Errorf("inspect workflow project: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("workflow project %q is not a real directory", projectRoot)
	}
	root, err := os.OpenRoot(projectRoot)
	if err != nil {
		return fmt.Errorf("open workflow project: %w", err)
	}
	defer root.Close()
	if err := verifySavedDirectory(root, info); err != nil {
		return err
	}
	chord, err := openSavedDirectory(root, ".chord")
	if err != nil {
		return err
	}
	defer chord.Close()
	workflows, err := openSavedDirectory(chord, "workflows")
	if err != nil {
		return err
	}
	defer workflows.Close()
	return writeSavedWorkflow(workflows, name, def, opts)
}

func saveIn(dir, name string, def *Definition, opts SaveOptions) error {
	if err := privatefs.EnsureDir(dir, dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open workflow directory: %w", err)
	}
	defer root.Close()
	return writeSavedWorkflow(root, name, def, opts)
}

func openSavedDirectory(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, privatefs.DirMode); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create workflow directory: %w", err)
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("inspect workflow directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workflow directory %q is not a real directory", filepath.Join(parent.Name(), name))
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("open workflow directory: %w", err)
	}
	if err := verifySavedDirectory(dir, info); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func verifySavedDirectory(dir *os.Root, info os.FileInfo) error {
	opened, err := dir.Stat(".")
	if err != nil {
		return fmt.Errorf("stat open workflow directory: %w", err)
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("workflow directory %q changed during open", dir.Name())
	}
	return nil
}

func writeSavedWorkflow(dir *os.Root, name string, def *Definition, opts SaveOptions) error {
	if def == nil {
		return fmt.Errorf("workflow definition is nil")
	}
	if err := validSavedName(name); err != nil {
		return err
	}
	path := name + ".yaml"
	if opts.Overwrite {
		if info, err := dir.Lstat(path); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("saved workflow %q is not a regular file", path)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect saved workflow: %w", err)
		}
	}
	// Canonical JSON is valid YAML 1.2. Both save modes publish the same
	// complete file without reopening the destination directory by path.
	data, err := EncodeDefinition(def)
	if err != nil {
		return err
	}
	tmp := ".workflow-" + rand.Text()
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privatefs.FileMode)
	if err != nil {
		return fmt.Errorf("create temporary workflow: %w", err)
	}
	defer dir.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return fmt.Errorf("write temporary workflow: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close temporary workflow: %w", closeErr)
	}
	if opts.Overwrite {
		if err := dir.Rename(tmp, path); err != nil {
			return fmt.Errorf("replace saved workflow: %w", err)
		}
	} else if err := dir.Link(tmp, path); errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w: %s", ErrSavedWorkflowExists, filepath.Join(dir.Name(), path))
	} else if err != nil {
		return fmt.Errorf("publish saved workflow: %w", err)
	}
	return nil
}
