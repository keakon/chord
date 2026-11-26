package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	"github.com/keakon/chord/internal/trust"
)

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
	for _, input := range inputs {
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
