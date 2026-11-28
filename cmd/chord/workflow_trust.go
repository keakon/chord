package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/trust"
	"github.com/keakon/chord/internal/workflow"
)

func projectWorkflowsEnabled(global *config.Config) bool {
	return global != nil && global.Workflow.EnabledOrDefault()
}

func newWorkflowCatalog(configHome string, startup *initAppStartupPlan, policy projectTrustPolicy) *workflow.Catalog {
	catalog := &workflow.Catalog{GlobalDir: filepath.Join(configHome, "workflows")}
	plan := startup.TrustPlan
	if policy == projectTrustPolicySkipProject || (plan != nil && !plan.ApplyProject && plan.Notice != "") {
		return catalog
	}
	root, workDir := startup.ContentRoot, startup.WorkDir
	catalog.ProjectRoot = root
	if plan == nil || !plan.ApplyProject {
		if plan != nil && plan.Inputs.Empty() && plan.Notice == "" {
			inputs := plan.Inputs
			var mu sync.Mutex
			catalog.CheckProject = func() error {
				mu.Lock()
				defer mu.Unlock()
				if inputs.Empty() {
					return verifyEmptyProjectTrustInputs(root, workDir, true)
				}
				return verifyProjectTrustInputs(inputs, root, workDir, true)
			}
			catalog.ProjectSaveCommitted = func(name string) error {
				mu.Lock()
				defer mu.Unlock()
				current, err := discoverProjectTrust(root, workDir, true)
				if err != nil {
					return err
				}
				rel, err := filepath.Rel(root, filepath.Join(workflow.SavedWorkflowDir(root), name+".yaml"))
				if err != nil {
					return fmt.Errorf("resolve saved workflow path: %w", err)
				}
				rel = filepath.ToSlash(rel)
				if !hasWorkflowTrustInput(current.Inputs, root, rel) ||
					withoutWorkflowTrustInput(inputs, root, rel).Fingerprint() != withoutWorkflowTrustInput(current.Inputs, root, rel).Fingerprint() {
					return fmt.Errorf("unexpected project declaration change")
				}
				inputs = current.Inputs
				return nil
			}
		}
		return catalog
	}
	inputs := plan.Inputs
	canonical := canonicalProjectTrustRoot(root)
	catalog.ProjectHashes = make(map[string]string)
	for _, input := range inputs {
		if input.Root != canonical {
			continue
		}
		for _, f := range input.Files {
			path := filepath.Join(root, filepath.FromSlash(f.Path))
			if ref := catalog.FileRef(path); strings.HasPrefix(ref, "project:") {
				catalog.ProjectHashes[strings.TrimPrefix(ref, "project:")] = f.SHA256
			}
		}
	}
	catalog.CheckProject = func() error { return verifyProjectTrustInputs(inputs, root, workDir, true) }
	catalog.ReadProject = func(path string) ([]byte, error) {
		if err := catalog.CheckProject(); err != nil {
			return nil, err
		}
		return readTrustedWorkflowFile(inputs, root, path)
	}
	return catalog
}

func verifyEmptyProjectTrustInputs(contentRoot, workDir string, workflowsEnabled bool) error {
	current, err := discoverProjectTrust(contentRoot, workDir, workflowsEnabled)
	if err != nil {
		return fmt.Errorf("recheck project configuration: %w", err)
	}
	if !current.Inputs.Empty() {
		return fmt.Errorf("project configuration changed since discovery; restart chord to review it")
	}
	return nil
}

func hasWorkflowTrustInput(inputs trust.InputSet, root, path string) bool {
	root = canonicalProjectTrustRoot(root)
	for _, input := range inputs {
		if input.Root != root {
			continue
		}
		for _, file := range input.Files {
			if file.Path == path {
				return true
			}
		}
	}
	return false
}

func withoutWorkflowTrustInput(inputs trust.InputSet, root, path string) trust.InputSet {
	root = canonicalProjectTrustRoot(root)
	out := make(trust.InputSet, 0, len(inputs))
	for _, input := range inputs {
		files := make([]trust.FileHash, 0, len(input.Files))
		for _, file := range input.Files {
			if input.Root == root && file.Path == path {
				continue
			}
			files = append(files, file)
		}
		if len(files) > 0 {
			out = append(out, trust.Input{Root: input.Root, Files: files})
		}
	}
	return out
}

// workflowTrustCovers reports whether one saved workflow file is part of the
// authorized project declaration snapshot and still has the same bytes. It
// follows the same path/hash rules as the project trust gate, so a file added
// after the decision cannot be loaded by naming it.
func workflowTrustCovers(inputs trust.InputSet, contentRoot, path string, data []byte) bool {
	rel, err := filepath.Rel(contentRoot, path)
	if err != nil || rel == ".." || len(rel) > 2 && rel[:3] == ".."+string(filepath.Separator) {
		return false
	}
	rel = filepath.ToSlash(rel)
	sum := fmt.Sprintf("%x", sha256.Sum256(data))
	root := canonicalProjectTrustRoot(contentRoot)
	for _, input := range inputs {
		if input.Root != root {
			continue
		}
		for _, file := range input.Files {
			if file.Path == rel && file.SHA256 == sum {
				return true
			}
		}
	}
	return false
}

// readTrustedWorkflowFile re-reads a file and verifies it against the snapshot
// before returning its bytes, closing the check/use window for dynamic loads.
func readTrustedWorkflowFile(inputs trust.InputSet, contentRoot, path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !workflowTrustCovers(inputs, contentRoot, path, data) {
		return nil, fmt.Errorf("workflow file %s is not covered by the project trust decision", path)
	}
	return data, nil
}
