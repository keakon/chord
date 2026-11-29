package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/config"
)

func compareWorktreeRootHazard(base, applied *config.Config) (projectTrustHazard, bool) {
	before := strings.TrimSpace(base.Worktree.Root)
	after := strings.TrimSpace(applied.Worktree.Root)
	if before == "" && after == "" || before != "" && after != "" && filepath.Clean(before) == filepath.Clean(after) {
		return projectTrustHazard{}, false
	}
	return projectTrustHazard{
		Text: "changes the worktree creation root",
		Detail: fmt.Sprintf(
			"worktree creation root changes from %s to %s; this location also affects path permission matching",
			displayWorktreeRoot(before), displayWorktreeRoot(after),
		),
		Key: projectTrustHazardKey("worktree-root", cleanWorktreeRoot(after)),
	}, true
}

func cleanWorktreeRoot(root string) string {
	if root == "" {
		return ""
	}
	return filepath.Clean(root)
}

func displayWorktreeRoot(root string) string {
	if root == "" {
		return "the default state-directory location"
	}
	return fmt.Sprintf("%q", root)
}
