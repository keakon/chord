package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/trust"
)

func TestWorkflowCatalogScopesAndTrust(t *testing.T) {
	c := &Catalog{GlobalDir: t.TempDir(), ProjectRoot: t.TempDir(), ReadProject: os.ReadFile, CheckProject: func() error { return nil }}
	d := validDefinition(t)
	if err := c.Save("project", "review", d, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.projectDir(), "review.yaml")
	sum, err := trust.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c.ProjectHashes = map[string]string{"review": sum}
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
	if got := c.Candidates(); !slices.Equal(got, []Candidate{{Ref: "global:review"}, {Ref: "project:review"}}) {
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
	later := filepath.Join(c.projectDir(), "later.yaml")
	if err := os.WriteFile(later, []byte("not a definition"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Refresh(); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(c.Candidates(), Candidate{Ref: "project:later", PendingReview: true}) {
		t.Fatal("new project definition missing from completion after refresh")
	}
	if _, err := c.Load("later"); err == nil || !strings.Contains(err.Error(), "restart chord") {
		t.Fatalf("expected review request for undisclosed project file: %v", err)
	}
	if err := os.Remove(later); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got := c.Candidates(); !slices.Equal(got, []Candidate{{Ref: "global:review"}, {Ref: "project:review", PendingReview: true}}) {
		t.Fatal(got)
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
	c := &Catalog{ProjectRoot: dir, CheckProject: func() error { return nil }}
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- c.Save("project", "new", d, false) }()
	}
	created := 0
	deadline := time.After(5 * time.Second)
	for range cap(errs) {
		var err error
		select {
		case err = <-errs:
		case <-deadline:
			t.Fatal("concurrent saves did not finish")
		}
		if err == nil {
			created++
		} else if !errors.Is(err, ErrSavedWorkflowExists) {
			t.Fatal(err)
		}
	}
	if created != 1 {
		t.Fatalf("%d writers reported success", created)
	}
	data, err := os.ReadFile(filepath.Join(SavedWorkflowDir(dir), "new.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSavedData(data); err != nil {
		t.Fatal(err)
	}
}
