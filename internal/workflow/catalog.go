package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Catalog's project entries come from the authorized startup snapshot, never a fresh
// directory walk. Loading rechecks the bytes against that same decision.
type Catalog struct {
	GlobalDir, ProjectDir string
	ProjectNames          []string
	ReadProject           func(string) ([]byte, error)
	CheckProject          func() error
	mu                    sync.RWMutex
	names                 []string
}

func (c *Catalog) Refresh() error {
	entries, err := os.ReadDir(c.GlobalDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var names []string
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".yaml")
		if ok && entry.Type().IsRegular() && validSavedName(name) == nil {
			names = append(names, "global:"+name)
		}
	}
	for _, name := range c.ProjectNames {
		if validSavedName(name) == nil {
			names = append(names, "project:"+name)
		}
	}
	slices.Sort(names)
	c.mu.Lock()
	c.names = names
	c.mu.Unlock()
	return nil
}

func (c *Catalog) Names() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.names)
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
	for _, candidate := range c.Names() {
		s, n, _ := strings.Cut(candidate, ":")
		if n == name && (!qualified || scope == s) {
			matches = append(matches, candidate)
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
		if err := c.CheckProject(); err != nil {
			return err
		}
	}
	if err := saveIn(filepath.Dir(path), name, def, SaveOptions{Overwrite: overwrite}); err != nil {
		return err
	}
	return c.Refresh()
}
