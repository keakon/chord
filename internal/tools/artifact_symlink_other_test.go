//go:build !windows

package tools

func artifactSymlinkCreationSkippable(error) bool { return false }
