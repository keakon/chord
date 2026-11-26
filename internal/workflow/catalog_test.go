package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkflowCatalogScopesAndTrust(t *testing.T) {
	c := &Catalog{GlobalDir: t.TempDir(), ProjectDir: t.TempDir(), ProjectNames: []string{"review"}, ReadProject: os.ReadFile, CheckProject: func() error { return nil }}
	d := validDefinition(t)
	if err := c.Save("project", "review", d, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load("review"); err != nil {
		t.Fatal(err)
	}
	d.Name = "global-review"
	if err := c.Save("global", "review", d, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load("review"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("collision: %v", err)
	}
	if got := c.Names(); !slices.Equal(got, []string{"global:review", "project:review"}) {
		t.Fatal(got)
	}
	for _, scope := range []string{"project", "global"} {
		res, err := c.Load(scope + ":review")
		if err != nil {
			t.Fatal(err)
		}
		if (res.Name == "global-review") != (scope == "global") {
			t.Fatalf("wrong scope %s: %s", scope, res.Name)
		}
	}
	if err := c.Save("project", "later", d, false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load("later"); err == nil {
		t.Fatal("loaded an undisclosed project file")
	}
	c.ReadProject = func(string) ([]byte, error) { return nil, os.ErrPermission }
	if _, err := c.Load("project:review"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("trust failure: %v", err)
	}
	if _, err := c.Path("local", "review"); err == nil {
		t.Fatal("unknown scope accepted")
	}
	if _, err := c.Path("global", "../escape"); err == nil {
		t.Fatal("invalid name accepted")
	}
}

func TestWorkflowConcurrentCreateNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	d := validDefinition(t)
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- saveIn(dir, "new", d, SaveOptions{}) }()
	}
	created := 0
	for range cap(errs) {
		err := <-errs
		if err == nil {
			created++
		} else if !errors.Is(err, ErrSavedWorkflowExists) {
			t.Fatal(err)
		}
	}
	if created != 1 {
		t.Fatalf("%d writers reported success", created)
	}
	data, err := os.ReadFile(filepath.Join(dir, "new.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSavedData(data); err != nil {
		t.Fatal(err)
	}
}
