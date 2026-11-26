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

// Candidate discovery grants no authority. ReadProject rechecks the bytes
// against the startup decision before they can become a definition.
type Catalog struct {
	GlobalDir, ProjectDir string
	ProjectHashes         map[string]string
	ReadProject           func(string) ([]byte, error)
	CheckProject          func() error
	mu                    sync.RWMutex
	entries               []Candidate
}

func (c *Catalog) Refresh() error {
	var choices []Candidate
	for _, dir := range []string{c.GlobalDir, c.ProjectDir} {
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
			project := dir == c.ProjectDir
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
	case c.ProjectDir:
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
		dir = c.ProjectDir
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
	path, err := c.Path(scope, name)
	if err != nil {
		return err
	}
	if scope == "project" {
		if c.CheckProject == nil {
			return fmt.Errorf("project workflow save requires project trust")
		}
		if err := c.CheckProject(); err != nil {
			return err
		}
	}
	if err := saveIn(filepath.Dir(path), name, def, SaveOptions{Overwrite: overwrite}); err != nil {
		return err
	}
	return c.Refresh()
}
