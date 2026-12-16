package tools

import (
	"strings"
	"testing"
)

func TestGrepDescriptionsExplainGroupedAndOmittedContextOutput(t *testing.T) {
	if !strings.Contains((GrepTool{}).Description(), `@@ "path"`) {
		t.Fatal("GrepTool.Description does not document grouped paths")
	}
	parameters := (GrepTool{}).Parameters()
	properties, ok := parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties have unexpected type %T", parameters["properties"])
	}
	contextLines, ok := properties["context_lines"].(map[string]any)
	if !ok {
		t.Fatalf("context_lines has unexpected type %T", properties["context_lines"])
	}
	description, ok := contextLines["description"].(string)
	if !ok {
		t.Fatalf("context_lines description has unexpected type %T", contextLines["description"])
	}
	for _, want := range []string{`@@ "path"`, "`:line:text`", "`| -line-text`", "footer"} {
		if !strings.Contains(description, want) {
			t.Errorf("context_lines description is missing %q: %s", want, description)
		}
	}
}
