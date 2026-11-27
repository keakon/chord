package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveAndLoadSavedWorkflowRoundTrip(t *testing.T) {
	root := t.TempDir()
	def, err := ParseJSON([]byte(twoNodeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(root, "review", def, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(SavedWorkflowDir(root), "review.yaml"))
	if err != nil {
		t.Fatalf("read saved workflow: %v", err)
	}
	loaded, err := LoadSavedData(data)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := Validate(loaded, testOptions()); err != nil {
		t.Fatalf("Validate saved: %v", err)
	}
	first, _ := EncodeDefinition(def)
	second, _ := EncodeDefinition(loaded)
	if string(first) != string(second) {
		t.Fatalf("saved round-trip changed definition:\n%s\n%s", first, second)
	}
}

func TestSaveRefusesOverwriteWithoutConfirmation(t *testing.T) {
	root := t.TempDir()
	def, err := ParseJSON([]byte(twoNodeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(root, "review", def, SaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := Save(root, "review", def, SaveOptions{}); !errors.Is(err, ErrSavedWorkflowExists) {
		t.Fatalf("second Save error = %v, want ErrSavedWorkflowExists", err)
	}
	if err := Save(root, "review", def, SaveOptions{Overwrite: true}); err != nil {
		t.Fatalf("confirmed overwrite: %v", err)
	}
}

func TestSavedWorkflowRejectsTraversalName(t *testing.T) {
	root := t.TempDir()
	def := validDefinition(t)
	for _, name := range []string{"../escape", "nested/name", "/absolute", ""} {
		if err := Save(root, name, def, SaveOptions{}); err == nil {
			t.Fatalf("Save(%q) accepted an invalid name", name)
		}
	}
}

func TestLoadSavedDataAcceptsHumanAuthoredYAML(t *testing.T) {
	def, err := LoadSavedData([]byte(twoNodeYAML))
	if err != nil {
		t.Fatalf("LoadSavedData YAML: %v", err)
	}
	if def.Name != "review" || len(def.Nodes) != 2 {
		t.Fatalf("unexpected definition: %+v", def)
	}
}

func TestLoadSavedDataRejectsUnknownField(t *testing.T) {
	raw := []byte("version: 1\nname: bad\nnodes: []\nextra: 1\n")
	if _, err := LoadSavedData(raw); err == nil || !strings.Contains(err.Error(), "field") {
		t.Fatalf("LoadSavedData error = %v, want unknown field", err)
	}
}

func TestSaveProjectRejectsSymlinkDirectory(t *testing.T) {
	for _, component := range []string{".chord", ".chord/workflows"} {
		t.Run(component, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			link := filepath.Join(root, filepath.FromSlash(component))
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			catalog := &Catalog{ProjectRoot: root, CheckProject: func() error { return nil }}
			for _, overwrite := range []bool{false, true} {
				if err := catalog.Save("project", "sample", validDefinition(t), overwrite); err == nil || !strings.Contains(err.Error(), "not a real directory") {
					t.Fatalf("save (overwrite=%v) through symbolic link: %v", overwrite, err)
				}
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("unexpected writes outside project: %v, %v", entries, err)
			}
		})
	}
}
