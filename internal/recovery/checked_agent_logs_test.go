package recovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestListSubAgentIDsCheckedReportsEnumerationFailure(t *testing.T) {
	sessionDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sessionDir, "agents"), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile(agents): %v", err)
	}
	rm := NewRecoveryManager(sessionDir)
	defer rm.Close()

	if _, err := rm.ListSubAgentIDsChecked(); err == nil {
		t.Fatal("ListSubAgentIDsChecked succeeded for a non-directory agents path")
	}
}

func TestLoadMessagesStrictDistinguishesMalformedLinesFromTornTail(t *testing.T) {
	for _, tc := range []struct {
		name  string
		log   string
		write bool
		want  int // committed records; -1 means an error is required
	}{
		{name: "malformed line before a record", log: "not json\n{\"role\":\"user\",\"content\":\"after\"}\n", write: true, want: -1},
		{name: "malformed final line", log: "{\"role\":\"user\",\"content\":\"valid\"}\nnot json\n", write: true, want: -1},
		{name: "missing log", want: -1},
		{name: "torn tail", log: "{\"role\":\"user\",\"content\":\"valid\"}\n{\"role\":\"user\"", write: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionDir := t.TempDir()
			agentsDir := filepath.Join(sessionDir, "agents")
			if err := os.MkdirAll(agentsDir, 0o700); err != nil {
				t.Fatalf("MkdirAll(agents): %v", err)
			}
			if tc.write {
				if err := os.WriteFile(filepath.Join(agentsDir, "builder-1.jsonl"), []byte(tc.log), 0o600); err != nil {
					t.Fatalf("WriteFile(agent log): %v", err)
				}
			}
			rm := NewRecoveryManager(sessionDir)
			defer rm.Close()

			msgs, err := rm.LoadMessagesStrict("builder-1")
			if tc.want < 0 {
				if err == nil {
					t.Fatalf("LoadMessagesStrict = %d records, want an error", len(msgs))
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadMessagesStrict: %v", err)
			}
			if len(msgs) != tc.want {
				t.Fatalf("LoadMessagesStrict = %d records, want %d committed records", len(msgs), tc.want)
			}
		})
	}
}
