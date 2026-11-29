package permission

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/toolname"
)

func TestRulesetMayAllowAndAllowsAll(t *testing.T) {
	parse := func(text string) Ruleset {
		t.Helper()
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(text), &node); err != nil {
			t.Fatal(err)
		}
		return ParsePermission(node.Content[0])
	}
	for _, tc := range []struct {
		name      string
		rules     string
		tool      string
		mayAllow  bool
		allowsAll bool
	}{
		{"wildcard allow", `"*": allow`, toolname.Shell, true, true},
		{"wildcard allow with ask on tool", "\"*\": allow\ndelete: ask", toolname.Delete, false, false},
		{"tool allow overrides earlier deny", "\"*\": deny\nshell: allow", toolname.Shell, true, true},
		{"later wildcard deny hides allow", "shell: allow\n\"*\": deny", toolname.Shell, false, false},
		{"narrow allow over ask", "shell:\n  \"*\": ask\n  \"go test *\": allow", toolname.Shell, true, false},
		{"narrow deny after allow", "shell:\n  \"*\": allow\n  \"rm *\": deny", toolname.Shell, true, false},
		{"no rule", `read: allow`, toolname.Write, false, false},
		{"path allow", "write:\n  \"docs/*\": allow", toolname.Write, true, false},
		{"edit rule reaches apply_patch", `edit: allow`, toolname.ApplyPatch, true, true},
		{"apply_patch ask restricts edit", "\"*\": allow\napply_patch: ask", toolname.Edit, true, false},
		{"edit allow under wildcard deny", "edit: allow\n\"*\": deny", toolname.Edit, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := parse(tc.rules)
			if got := rules.MayAllow(tc.tool); got != tc.mayAllow {
				t.Fatalf("MayAllow=%v, want %v", got, tc.mayAllow)
			}
			if got := rules.AllowsAll(tc.tool); got != tc.allowsAll {
				t.Fatalf("AllowsAll=%v, want %v", got, tc.allowsAll)
			}
			// Both answers must be sound against concrete evaluation.
			for _, arg := range []string{"", "*", "file.md", "docs/file.md", "go test ./...", "rm -rf build", "git status; echo ok"} {
				action := rules.Evaluate(tc.tool, arg)
				if action == ActionAllow && !tc.mayAllow {
					t.Fatalf("%s %q is allowed but MayAllow=false", tc.tool, arg)
				}
				if action != ActionAllow && tc.allowsAll {
					t.Fatalf("%s %q is %s but AllowsAll=true", tc.tool, arg, action)
				}
			}
		})
	}
}
