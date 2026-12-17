package tools

import (
	"strings"
	"testing"
)

func parameterDescription(t *testing.T, tool Tool, path ...string) string {
	t.Helper()
	params := tool.Parameters()
	current := any(params)
	for _, name := range path {
		obj, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("%s parameter path %v is not an object before %q", tool.Name(), path, name)
		}
		if name == "items" {
			current, ok = obj["items"]
			if !ok {
				t.Fatalf("%s parameter path %v missing items", tool.Name(), path)
			}
			continue
		}
		props, ok := obj["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s parameter path %v missing properties before %q", tool.Name(), path, name)
		}
		current, ok = props[name]
		if !ok {
			t.Fatalf("%s parameters missing property path %v", tool.Name(), path)
		}
	}
	prop, ok := current.(map[string]any)
	if !ok {
		t.Fatalf("%s parameter path %v is not an object", tool.Name(), path)
	}
	desc, ok := prop["description"].(string)
	if !ok {
		t.Fatalf("%s.%v description missing or not string", tool.Name(), path)
	}
	return desc
}

func TestToolParameterDescriptionsMentionDefaults(t *testing.T) {
	tests := []struct {
		name string
		tool Tool
		path []string
		want string
	}{
		{name: "read path lookup", tool: ReadTool{}, path: []string{"path"}, want: "Do not infer a file name from a package or directory name; when the path is uncertain, use glob or grep first to locate the symbol or actual file."},
		{name: "read offset", tool: ReadTool{}, path: []string{"offset"}, want: "Defaults to 1."},
		{name: "read limit", tool: ReadTool{}, path: []string{"limit"}, want: "Defaults to 2000."},
		{name: "glob path", tool: GlobTool{}, path: []string{"path"}, want: "Defaults to the session working directory."},
		{name: "grep paths", tool: GrepTool{}, path: []string{"paths"}, want: "Defaults to the session working directory when omitted."},
		{name: "edit replace all", tool: EditTool{}, path: []string{"replace_all"}, want: "Default is false."},
		{name: "shell workdir", tool: NewShellTool(""), path: []string{"workdir"}, want: "run in the current Working directory"},
		{name: "shell timeout", tool: NewShellTool(""), path: []string{"timeout_ms"}, want: "A foreground command defaults to 600000"},
		{name: "shell yield", tool: NewShellTool(""), path: []string{"yield_time_ms"}, want: "default 90000"},
		{name: "job output wait", tool: JobOutputTool{}, path: []string{"wait"}, want: "`none` (default)"},
		{name: "web fetch raw", tool: WebFetchTool{}, path: []string{"raw"}, want: "Default false."},
		{name: "web fetch timeout", tool: WebFetchTool{}, path: []string{"timeout_ms"}, want: "default 30000"},
		{name: "view image label", tool: NewViewImageTool(nil), path: []string{"label"}, want: "Defaults to the image filename."},
		{name: "save artifact type", tool: SaveArtifactTool{}, path: []string{"type"}, want: "Defaults to handoff_note."},
		{name: "save artifact mime type", tool: SaveArtifactTool{}, path: []string{"mime_type"}, want: "defaults to text/markdown"},
		{name: "save artifact mode", tool: SaveArtifactTool{}, path: []string{"mode"}, want: "default"},
		{name: "save artifact result type", tool: SaveArtifactTool{}, path: []string{"result_type"}, want: "given together with result"},
		{name: "save artifact result", tool: SaveArtifactTool{}, path: []string{"result"}, want: "given together with result_type"},
		{name: "question multiple", tool: NewQuestionTool(nil), path: []string{"questions", "items", "multiple"}, want: "Defaults to false."},
		{name: "apply patch", tool: ApplyPatchTool{}, path: []string{"patch"}, want: "Prefer paths relative to the session working directory"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			desc := parameterDescription(t, tc.tool, tc.path...)
			if !strings.Contains(desc, tc.want) {
				t.Fatalf("description = %q, want substring %q", desc, tc.want)
			}
		})
	}
}

func TestEditToolDescriptionSharesJSONArgumentGuidanceOnce(t *testing.T) {
	const guidance = "Send old_string and new_string as sibling string fields in the tool-call argument object; do not wrap them in a serialized JSON object. Treat each field's contents as literal source or replacement text—valid JSON source text remains literal; the tool-call argument format handles escaping once."

	desc := (EditTool{}).Description()
	if count := strings.Count(desc, guidance); count != 1 {
		t.Fatalf("EditTool description contains shared JSON argument guidance %d times, want 1", count)
	}
}

func TestEditToolStringFieldDescriptionsStayFieldSpecific(t *testing.T) {
	tests := []struct {
		name string
		path []string
		want string
	}{
		{
			name: "old string",
			path: []string{"old_string"},
			want: "Exact source text to replace, copied from read output without the READ_RESULT metadata line; preserve indentation, whitespace, and quotes.",
		},
		{
			name: "new string",
			path: []string{"new_string"},
			want: "The text to replace old_string with (must be different from old_string). Use an empty string to delete old_string; omit this field only when using edits. Ensure new_string preserves required indentation/newlines when needed.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parameterDescription(t, EditTool{}, tc.path...); got != tc.want {
				t.Fatalf("description = %q, want %q", got, tc.want)
			}
		})
	}
}
