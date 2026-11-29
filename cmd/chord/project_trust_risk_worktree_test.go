package main

import "testing"

func TestRiskProjectWorktreeRootRequiresTrust(t *testing.T) {
	for _, tc := range []struct {
		name    string
		global  string
		project string
		detail  string
	}{
		{
			name:    "external root",
			project: "worktree: {root: /Users/shared-checkouts}\n",
			detail:  `worktree creation root changes from the default state-directory location to "/Users/shared-checkouts"; this location also affects path permission matching`,
		},
		{
			name:    "remove configured root",
			global:  "worktree: {root: /tmp/chord-checkouts}\n",
			project: "worktree: {root: \"\"}\n",
			detail:  `worktree creation root changes from "/tmp/chord-checkouts" to the default state-directory location; this location also affects path permission matching`,
		},
		{
			name:    "same normalized root",
			global:  "worktree: {root: /tmp/chord-checkouts}\n",
			project: "worktree: {root: /tmp/./chord-checkouts}\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			risk := checkProjectRiskGate(t, tc.global, tc.project, tc.detail != "")
			if tc.detail != "" {
				assertProjectRiskDetail(t, risk, "changes the worktree creation root", tc.detail)
			}
		})
	}
}
