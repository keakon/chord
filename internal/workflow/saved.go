package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/keakon/chord/internal/privatefs"
)

// Saved workflows live under <projectRoot>/.chord/workflows/<name>.yaml.
// A name is a plain identifier: no separators, traversal or absolute paths.
func SavedWorkflowDir(projectRoot string) string {
	return filepath.Join(strings.TrimSpace(projectRoot), ".chord", "workflows")
}

func validSavedName(name string) error {
	name = strings.TrimSpace(name)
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

func savedWorkflowPath(projectRoot, name string) (string, error) {
	if err := validSavedName(name); err != nil {
		return "", err
	}
	return filepath.Join(SavedWorkflowDir(projectRoot), name+".yaml"), nil
}

// SavedWorkflowPath validates a name and returns its project-relative path.
// Callers must verify the path is covered by project trust before reading it.
func SavedWorkflowPath(projectRoot, name string) (string, error) {
	return savedWorkflowPath(projectRoot, name)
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
	if def == nil {
		return fmt.Errorf("workflow definition is nil")
	}
	path, err := savedWorkflowPath(projectRoot, name)
	if err != nil {
		return err
	}
	data, err := EncodeDefinition(def)
	if err != nil {
		return err
	}
	if !opts.Overwrite {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%w: %s", ErrSavedWorkflowExists, path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Canonical JSON is valid YAML 1.2. Saving in this form keeps one
	// representation for dynamic plans and saved workflows and makes the
	// round-trip exact; the .yaml extension preserves the user-facing contract.
	if err := privatefs.WriteFileAtomic(SavedWorkflowDir(projectRoot), path, data); err != nil {
		return fmt.Errorf("save workflow %q: %w", name, err)
	}
	return nil
}
