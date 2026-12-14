package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestDoctorTempDirWarning(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantHit bool
	}{
		{
			name:    "shared RAM volume",
			env:     map[string]string{"TMPDIR": "/Volumes/ChordTestRam"},
			wantHit: true,
		},
		{
			name:    "private RAM volume",
			env:     map[string]string{"GOTMPDIR": "/Volumes/ChordTestRam-123-456"},
			wantHit: true,
		},
		{
			name:    "shared memory child",
			env:     map[string]string{"TMP": "/dev/shm/work"},
			wantHit: true,
		},
		{
			name: "ordinary temp dir",
			env:  map[string]string{"TMPDIR": "/tmp"},
		},
		{
			name: "similar volume name",
			env:  map[string]string{"TMPDIR": "/Volumes/ChordTestRamBackup"},
		},
		{
			name: "managed test runner",
			env: map[string]string{
				"TMPDIR":                   "/Volumes/ChordTestRam",
				"CHORD_TEST_RUNNER_ACTIVE": "1",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR", "CHORD_TEST_RUNNER_ACTIVE"} {
				t.Setenv(key, "")
			}
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			got := doctorTempDirWarning()
			if tc.wantHit && got == "" {
				t.Fatal("expected a warning, got none")
			}
			if !tc.wantHit && got != "" {
				t.Fatalf("unexpected warning: %q", got)
			}
		})
	}
}

func TestRunDoctorConfigReportsInheritedTempDir(t *testing.T) {
	setupDoctorConfigHome(t, "providers:\n  sample:\n    type: responses\n    models:\n      test-model:\n")
	t.Chdir(t.TempDir())
	t.Setenv("CHORD_TEST_RUNNER_ACTIVE", "")
	t.Setenv("TMPDIR", "/Volumes/ChordTestRam")

	var out bytes.Buffer
	if err := runDoctorConfig(context.Background(), doctorConfigOptions{Out: &out}); err != nil {
		t.Fatalf("runDoctorConfig: %v", err)
	}
	for _, want := range []string{"warning: TMPDIR=/Volumes/ChordTestRam", "config OK"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output = %q, want mention of %q", out.String(), want)
		}
	}
}
