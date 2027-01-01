package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// changedSinceDiscoveryRecheck is the single failure message
// verifyProjectTrustInputs returns when the fingerprint of a fresh discovery
// differs from the captured inputs.
const changedSinceDiscoveryRecheck = "project configuration changed since discovery; restart chord to review it"

// newTrustVerifyFixture builds a project whose inputs cover every declaration
// kind the trust gate authorizes. The skill's main file is reached through a
// symlink into an outside directory so retarget mutations are possible, plus a
// plain skill for direct content edits.
func newTrustVerifyFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeProjectConfigForTrustTest(t, root, "mcp:\n  sample:\n    command: /bin/sample-fetcher\n")
	writeTrustDeclaration(t, filepath.Join(root, ".chord", "agents", "reviewer.yaml"), "name: reviewer\n")
	writeTrustDeclaration(t, filepath.Join(root, ".chord", "commands", "deploy.md"), "deploy the sample app\n")
	body := "---\nname: sample\ndescription: sample helper\n---\nbody\n"
	writeTrustSkill(t, filepath.Join(root, ".agents", "skills", "plain", "SKILL.md"), body)

	target := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "chord.yaml"), []byte("when_to_use: original guidance\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(root, ".chord", "skills", "sample")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "SKILL.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestVerifyProjectTrustInputsDetectsChangedDeclarations pins the single-
// discovery recheck: one fresh discovery re-reads and hashes every declaration,
// so any edit between authorization and verification — content, membership or
// symlink target — changes the fingerprint and is rejected, while an untouched
// project passes.
func TestVerifyProjectTrustInputsDetectsChangedDeclarations(t *testing.T) {
	mutations := map[string]func(t *testing.T, root string){
		"unchanged": func(t *testing.T, root string) {},
		"config changed": func(t *testing.T, root string) {
			writeProjectConfigForTrustTest(t, root, "mcp:\n  sample:\n    command: /bin/other-fetcher\n")
		},
		"agent changed": func(t *testing.T, root string) {
			writeTrustDeclaration(t, filepath.Join(root, ".chord", "agents", "reviewer.yaml"), "name: reviewer\nmode: changed\n")
		},
		"agent added": func(t *testing.T, root string) {
			writeTrustDeclaration(t, filepath.Join(root, ".chord", "agents", "extra.yaml"), "name: extra\n")
		},
		"command changed": func(t *testing.T, root string) {
			writeTrustDeclaration(t, filepath.Join(root, ".chord", "commands", "deploy.md"), "deploy something else\n")
		},
		"command added": func(t *testing.T, root string) {
			writeTrustDeclaration(t, filepath.Join(root, ".chord", "commands", "extra.md"), "extra step\n")
		},
		"command removed": func(t *testing.T, root string) { removePath(t, filepath.Join(root, ".chord", "commands", "deploy.md")) },
		"plain skill changed": func(t *testing.T, root string) {
			writeTrustSkill(t, filepath.Join(root, ".agents", "skills", "plain", "SKILL.md"), "---\nname: sample\ndescription: changed helper\n---\nbody\n")
		},
		"skill sidecar changed": func(t *testing.T, root string) {
			writeTrustDeclaration(t, outsideSkillTarget(t, root, "chord.yaml"), "when_to_use: changed guidance\n")
		},
		"skill sidecar added": func(t *testing.T, root string) {
			writeTrustDeclaration(t, outsideSkillTarget(t, root, "agent.yaml"), "context: inline\n")
		},
		"skill symlink retargeted": func(t *testing.T, root string) {
			declaration := filepath.Join(root, ".chord", "skills", "sample", "SKILL.md")
			replacement := filepath.Join(t.TempDir(), "SKILL.md")
			// Same bytes, different identity: the target path is part of the
			// fingerprint, so the recheck must still reject it.
			writeTrustDeclaration(t, replacement, "---\nname: sample\ndescription: sample helper\n---\nbody\n")
			removePath(t, declaration)
			if err := os.Symlink(replacement, declaration); err != nil {
				t.Fatal(err)
			}
		},
		"skill removed": func(t *testing.T, root string) { removePath(t, filepath.Join(root, ".chord", "skills", "sample")) },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			root := newTrustVerifyFixture(t)
			discovery, err := discoverProjectTrust(root, root, false)
			if err != nil {
				t.Fatalf("discoverProjectTrust: %v", err)
			}
			mutate(t, root)
			err = verifyProjectTrustInputs(discovery.Inputs, root, root, false)
			if name == "unchanged" {
				if err != nil {
					t.Fatalf("unchanged inputs failed the recheck: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), changedSinceDiscoveryRecheck) {
				t.Fatalf("mutation %q passed the recheck: %v", name, err)
			}
		})
	}
}

// TestVerifyProjectTrustInputsRejectsDanglingSkillDeclaration pins that a
// symlink target deleted after discovery surfaces as a recheck failure rather
// than silently passing.
func TestVerifyProjectTrustInputsRejectsDanglingSkillDeclaration(t *testing.T) {
	root := newTrustVerifyFixture(t)
	discovery, err := discoverProjectTrust(root, root, false)
	if err != nil {
		t.Fatal(err)
	}
	removePath(t, outsideSkillTarget(t, root, "SKILL.md"))
	if err := verifyProjectTrustInputs(discovery.Inputs, root, root, false); err == nil {
		t.Fatal("dangling skill declaration passed the recheck")
	}
}

// outsideSkillTarget returns the file behind the fixture's symlinked skill
// declaration.
func outsideSkillTarget(t *testing.T, root, name string) string {
	t.Helper()
	declaration := filepath.Join(root, ".chord", "skills", "sample", "SKILL.md")
	target, err := filepath.EvalSymlinks(declaration)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(filepath.Dir(target), name)
}

func removePath(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}
