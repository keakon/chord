package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/workflow"
)

const sampleProjectWorkflow = `{"version":1,"name":"sample","nodes":[{"id":"read","agent":"reviewer","prompt":"Inspect the sample."}]}`

func TestProjectWorkflowDiscoveryRequiresGlobalOptIn(t *testing.T) {
	t.Setenv("CHORD_STATE_DIR", t.TempDir())
	root := t.TempDir()
	writeProjectConfigForTrustTest(t, root, "workflow:\n  enabled: true\n")
	path := workflow.SavedWorkflowDir(root)
	if err := os.WriteFile(path, []byte(sampleProjectWorkflow), 0o600); err != nil {
		t.Fatal(err)
	}
	writeGlobalConfigForTrustTest(t)
	globalPath := globalConfigPathForTrustTest(t)
	plan, _, err := failClosedGate().resolve(globalPath, nil, root, root)
	if err != nil || !plan.LowRisk {
		t.Fatalf("disabled workflow directory affected startup: plan=%+v, err=%v", plan, err)
	}
	if verifyErr := verifyProjectTrustInputs(plan.Inputs, root, root, false); verifyErr != nil {
		t.Fatalf("disabled workflow directory affected trust recheck: %v", verifyErr)
	}
	status, err := inspectProjectTrustStatus(root, root, globalPath)
	if err != nil || slices.ContainsFunc(status.Sources, func(source projectTrustSource) bool {
		return strings.HasPrefix(source.File, ".chord/workflows")
	}) {
		t.Fatalf("disabled workflow directory affected doctor: status=%+v, err=%v", status, err)
	}
	enabled := []byte("workflow:\n  enabled: true\n")
	if _, _, err := failClosedGate().resolve(globalPath, enabled, root, root); err == nil || !strings.Contains(err.Error(), "read workflow directory") {
		t.Fatalf("enabled gate did not inspect workflow directory: %v", err)
	}
}

func TestProjectWorkflowTrustRechecksLaunchDirectory(t *testing.T) {
	t.Setenv("CHORD_STATE_DIR", t.TempDir())
	root := t.TempDir()
	workDir := filepath.Join(root, "src")
	skill := filepath.Join(workDir, ".agents", "skills", "sample", "SKILL.md")
	path := filepath.Join(workflow.SavedWorkflowDir(root), "sample.yaml")
	for file, contents := range map[string]string{
		path:  sampleProjectWorkflow,
		skill: "---\nname: sample\ndescription: Sample guidance\n---\nInspect the source.\n",
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configHome := writeGlobalConfigForTrustTest(t)
	globalPath := globalConfigPathForTrustTest(t)
	enabled := []byte("workflow:\n  enabled: true\n")
	if err := os.WriteFile(globalPath, enabled, 0o600); err != nil {
		t.Fatal(err)
	}
	// A saved workflow is guidance over existing roles: it applies low-risk,
	// and the catalog still binds it to the bytes discovered at startup.
	gate := failClosedGate()
	plan, _, err := gate.resolve(globalPath, enabled, root, workDir)
	if err != nil || !plan.ApplyProject || !plan.LowRisk {
		t.Fatalf("saved workflow must apply low-risk: plan=%+v, err=%v", plan, err)
	}
	catalog := newWorkflowCatalog(configHome, &initAppStartupPlan{ContentRoot: root, WorkDir: workDir, TrustPlan: plan}, gate.policy)
	if candidates := catalog.Candidates(); len(candidates) != 0 {
		t.Fatalf("catalog listed workflows before refresh: %+v", candidates)
	}
	if err := catalog.Refresh(); err != nil {
		t.Fatal(err)
	}
	if candidates := catalog.Candidates(); len(candidates) != 1 || candidates[0].PendingReview {
		t.Fatalf("startup-discovered workflow must not be pending review: %+v", candidates)
	}
	def, err := catalog.Load("project:sample")
	if err != nil || def.Name != "sample" {
		t.Fatalf("load unchanged workflow: definition=%+v, err=%v", def, err)
	}
	if err := os.WriteFile(skill, []byte("---\nname: sample\ndescription: Changed guidance\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Load("project:sample"); err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("load after project inputs changed: %v", err)
	}
	if err := catalog.Save("project", "another", def, false); err == nil || !strings.Contains(err.Error(), "changed since discovery") {
		t.Fatalf("save after project inputs changed: %v", err)
	}
}

func TestEmptyProjectCanSaveWorkflowWithoutTrustingItForLoad(t *testing.T) {
	t.Setenv("CHORD_STATE_DIR", t.TempDir())
	root := t.TempDir()
	configHome := writeGlobalConfigForTrustTest(t)
	globalPath := globalConfigPathForTrustTest(t)
	enabled := []byte("workflow:\n  enabled: true\n")
	if err := os.WriteFile(globalPath, enabled, 0o600); err != nil {
		t.Fatal(err)
	}
	plan, _, err := failClosedGate().resolve(globalPath, enabled, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ApplyProject || !plan.Inputs.Empty() || plan.Notice != "" {
		t.Fatalf("empty project plan = %+v", plan)
	}

	catalog := newWorkflowCatalog(configHome, &initAppStartupPlan{
		ContentRoot: root,
		WorkDir:     root,
		TrustPlan:   plan,
	}, projectTrustPolicyFailClosed)
	def, err := workflow.ParseJSON([]byte(sampleProjectWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if err := catalog.Save("project", name, def, false); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
	}
	if _, err := catalog.Load("project:first"); err == nil || !strings.Contains(err.Error(), "restart chord") {
		t.Fatalf("new workflow was treated as trusted for loading: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(root, ".chord", "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".chord", "agents", "external.yaml"), []byte("name: external\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Save("project", "third", def, false); err == nil || !strings.Contains(err.Error(), "project configuration changed since discovery") {
		t.Fatalf("save after an external declaration change = %v", err)
	}
}
