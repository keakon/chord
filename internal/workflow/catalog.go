package workflow

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/trust"
)

type Candidate struct {
	Ref           string
	PendingReview bool
}

// Catalog discovers saved workflows; candidates grant no authority.
// ReadProject rechecks bytes against the startup decision before loading.
type Catalog struct {
	GlobalDir, ProjectRoot string
	ProjectHashes          map[string]string
	ReadProject            func(string) ([]byte, error)
	CheckProject           func() error
	ProjectSaveCommitted   func(string) error
	mu                     sync.RWMutex
	saveMu                 sync.Mutex
	entries                []Candidate
}

func (c *Catalog) projectDir() string {
	if c.ProjectRoot == "" {
		return ""
	}
	return SavedWorkflowDir(c.ProjectRoot)
}

func (c *Catalog) Refresh() error {
	var choices []Candidate
	projectDir := c.projectDir()
	for _, dir := range []string{c.GlobalDir, projectDir} {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			ref := c.FileRef(path)
			if ref == "" {
				continue
			}
			name := strings.TrimSuffix(entry.Name(), ".yaml")
			hash := c.ProjectHashes[name]
			project := dir == projectDir
			if !entry.Type().IsRegular() {
				// Keep previously authorized project symlinks available.
				if !project || hash == "" || entry.Type()&os.ModeSymlink == 0 {
					continue
				}
				info, err := os.Stat(path)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
			}
			pending := project
			if project && hash != "" {
				sum, err := trust.HashFile(path)
				pending = err != nil || sum != hash
			}
			choices = append(choices, Candidate{Ref: ref, PendingReview: pending})
		}
	}
	slices.SortFunc(choices, func(a, b Candidate) int { return cmp.Compare(a.Ref, b.Ref) })
	c.mu.Lock()
	c.entries = choices
	c.mu.Unlock()
	return nil
}

func (c *Catalog) Candidates() []Candidate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.entries)
}

func (c *Catalog) FileRef(path string) string {
	name, ok := strings.CutSuffix(filepath.Base(path), ".yaml")
	if !ok || validSavedName(name) != nil {
		return ""
	}
	switch filepath.Dir(path) {
	case c.GlobalDir:
		return "global:" + name
	case c.projectDir():
		return "project:" + name
	}
	return ""
}

func (c *Catalog) Path(scope, name string) (string, error) {
	if err := validSavedName(name); err != nil {
		return "", err
	}
	dir := c.GlobalDir
	switch scope {
	case "project":
		dir = c.projectDir()
	case "global":
	default:
		return "", fmt.Errorf("unknown workflow scope %q", scope)
	}
	if dir == "" {
		return "", fmt.Errorf("workflow scope %q is unavailable", scope)
	}
	return filepath.Join(dir, name+".yaml"), nil
}

func (c *Catalog) Load(ref string) (*Definition, error) {
	if err := c.Refresh(); err != nil {
		return nil, err
	}
	scope, name, qualified := strings.Cut(ref, ":")
	if !qualified {
		name = ref
		scope = ""
	}
	var matches []string
	for _, candidate := range c.Candidates() {
		s, n, _ := strings.Cut(candidate.Ref, ":")
		if n == name && (!qualified || scope == s) {
			matches = append(matches, candidate.Ref)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("unknown saved workflow %q", ref)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous workflow %q: select %s", name, strings.Join(matches, " or "))
	}
	scope, name, _ = strings.Cut(matches[0], ":")
	path, err := c.Path(scope, name)
	if err != nil {
		return nil, err
	}
	var data []byte
	if scope == "project" {
		if c.ReadProject == nil || c.ProjectHashes[name] == "" {
			return nil, fmt.Errorf("workflow %q requires project trust; restart chord to review it", ref)
		}
		data, err = c.ReadProject(path)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	return LoadSavedData(data)
}

func (c *Catalog) Save(scope, name string, def *Definition, overwrite bool) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	path, err := c.Path(scope, name)
	if err != nil {
		return err
	}
	opts := SaveOptions{Overwrite: overwrite}
	if scope == "project" {
		if c.CheckProject == nil {
			return fmt.Errorf("project workflow save requires project trust")
		}
		if err := c.CheckProject(); err != nil {
			return err
		}
		if err := Save(c.ProjectRoot, name, def, opts); err != nil {
			return err
		}
		if c.ProjectSaveCommitted != nil {
			if err := c.ProjectSaveCommitted(name); err != nil {
				return fmt.Errorf("workflow %q was saved, but project declarations changed during save: %w", name, err)
			}
		}
	} else if err := saveIn(filepath.Dir(path), name, def, opts); err != nil {
		return err
	}
	return c.Refresh()
}
