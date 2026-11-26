package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadTrusted is the test equivalent of cmd/chord's trust-gated loader: it
// resolves a safe path, reads the bytes and hands them to the same parser.
func loadTrusted(t *testing.T, root, name string) (*Definition, error) {
	t.Helper()
	path, err := SavedWorkflowPath(root, name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return LoadSavedData(data)
}

func TestSaveAndLoadSavedWorkflowRoundTrip(t *testing.T) {
	root := t.TempDir()
	def, err := ParseJSON([]byte(twoNodeJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(root, "review", def, SaveOptions{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := loadTrusted(t, root, "review")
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
	for _, name := range []string{"../escape", "nested/name", "/absolute", ""} {
		if _, err := SavedWorkflowPath(root, name); err == nil {
			t.Fatalf("SavedWorkflowPath(%q) accepted an invalid name", name)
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

func TestSaveUsesProjectWorkflowDirectory(t *testing.T) {
	root := t.TempDir()
	path, err := SavedWorkflowPath(root, "review")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != SavedWorkflowDir(root) {
		t.Fatalf("saved workflow path %q escapes %q", path, SavedWorkflowDir(root))
	}
}
