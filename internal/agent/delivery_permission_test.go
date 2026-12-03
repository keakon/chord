package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func TestPresentPermissionAggregatesEveryTarget(t *testing.T) {
	// Present resolves symlinks, so use the same canonical root for path rules.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"allow.md", "deny.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("text"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := json.RawMessage(`{"files":[{"path":"allow.md"},{"path":"deny.md"}]}`)
	rules := permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}, {Permission: tools.NamePresent, Pattern: "deny.md", Action: permission.ActionDeny}}
	result := evaluateToolPermissionInDir(rules, tools.NamePresent, args, permission.PathScope{Cwd: root})
	if result.Action != permission.ActionDeny {
		t.Fatalf("partial denial ignored: %#v", result)
	}
	rules[1].Action = permission.ActionAsk
	result = evaluateToolPermissionInDir(rules, tools.NamePresent, args, permission.PathScope{Cwd: root})
	if result.Action != permission.ActionAsk || len(result.NeedsApprovalPaths) != 1 {
		t.Fatalf("ask was not aggregated: %#v", result)
	}
	rules = permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionDeny}, {Permission: tools.NameRead, Pattern: "*", Action: permission.ActionAllow}}
	result = evaluateToolPermissionInDir(rules, tools.NamePresent, args, permission.PathScope{Cwd: root})
	if result.Action != permission.ActionDeny {
		t.Fatal("read permission authorized present")
	}
}

func TestPresentPermissionUsesConfiguredRulesForChordPaths(t *testing.T) {
	// Present resolves symlinks, so use the same canonical root for path rules.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"report.md", ".chord/notes/task.md", ".chord/plans/20260101-slug.md"} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("text"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scope := permission.PathScope{Cwd: root}
	allowAll := permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	for _, tc := range []struct {
		name string
		args json.RawMessage
	}{
		{"ordinary file", json.RawMessage(`{"files":[{"path":"report.md"}]}`)},
		{"notes", json.RawMessage(`{"files":[{"path":".chord/notes/task.md"}]}`)},
		{"plans", json.RawMessage(`{"files":[{"path":".chord/plans/20260101-slug.md"}]}`)},
		{"mixed batch", json.RawMessage(`{"files":[{"path":"report.md"},{"path":".chord/notes/task.md"}]}`)},
	} {
		if result := evaluateToolPermissionInDir(allowAll, tools.NamePresent, tc.args, scope); result.Action != permission.ActionAllow {
			t.Fatalf("%s: action = %q, want allow: %#v", tc.name, result.Action, result)
		}
	}
	denyNotes := permission.Ruleset{
		{Permission: "*", Pattern: "*", Action: permission.ActionAllow},
		{Permission: tools.NamePresent, Pattern: ".chord/notes/*", Action: permission.ActionDeny},
	}
	notes := json.RawMessage(`{"files":[{"path":".chord/notes/task.md"}]}`)
	if result := evaluateToolPermissionInDir(denyNotes, tools.NamePresent, notes, scope); result.Action != permission.ActionDeny {
		t.Fatalf("configured deny was ignored for .chord path: %#v", result)
	}
}
