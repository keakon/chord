package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
)

func TestTranscriptWriteRecovery(t *testing.T) {
	a := newReadyTestMainAgent(t)
	sub := newControllableTestSubAgent(t, a, "worker-task")
	manager := a.recoveryManager()
	path := filepath.Join(a.SessionDir(), "agents", sub.instanceID+".jsonl")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	appendMessage := func(id, text string) error {
		t.Helper()
		msg := message.Message{Role: message.RoleUser, Content: text}
		result := make(chan error, 1)
		if id == sub.instanceID {
			sub.ctxMgr.Append(msg)
			barrier, ok := sub.persistMessageBarrier(msg, "test input")
			if !ok {
				t.Fatal("worker write rejected")
			}
			select {
			case err := <-barrier:
				return err
			case <-time.After(3 * time.Second):
				t.Fatal("worker barrier timed out")
			}
		}
		if !a.persistAsyncThrough(manager, id, msg, func(err error) { result <- err }) {
			t.Fatal("write rejected")
		}
		select {
		case err := <-result:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("write timed out")
			return nil
		}
	}
	if err := appendMessage(sub.instanceID, "first"); err == nil || sub.transcriptPersistenceHealthy() {
		t.Fatal("worker write should fail and degrade persistence")
	}
	sub.newTurn()
	if sub.transcriptPersistenceHealthy() || a.persist.strictError(manager) == nil {
		t.Fatal("failed checkpoint cleared the failure")
	}
	if err := sub.checkpointTranscript(); err == nil {
		t.Fatal("checkpoint should fail while the transcript path is a directory")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := appendMessage(sub.instanceID, "second"); err == nil {
		t.Fatal("worker appended past a missing message")
	}
	for _, id := range []string{identity.MainAgentID, "worker-2"} {
		if err := appendMessage(id, "independent"); err != nil {
			t.Errorf("%s blocked by another transcript: %v", id, err)
		}
	}
	if err := sub.checkpointTranscript(); err != nil {
		t.Fatalf("checkpoint did not recover the worker transcript: %v", err)
	}
	if err := appendMessage(sub.instanceID, "third"); err != nil {
		t.Fatalf("worker still blocked after checkpoint recovery: %v", err)
	}
	if !sub.transcriptPersistenceHealthy() || a.persist.strictError(manager) != nil {
		t.Fatal("successful checkpoint left persistence degraded")
	}
	rows, err := manager.LoadMessages(sub.instanceID)
	if err != nil || len(rows) != 3 || rows[0].Content != "first" || rows[1].Content != "second" || rows[2].Content != "third" {
		t.Fatalf("recovered messages = %+v, error = %v", rows, err)
	}
}

func TestSubAgentRecoversTranscriptBeforeNextTurn(t *testing.T) {
	for _, continued := range []bool{false, true} {
		name := "user input"
		if continued {
			name = "continue"
		}
		t.Run(name, func(t *testing.T) {
			a := newReadyTestMainAgent(t)
			sub := newControllableTestSubAgent(t, a, "worker-task")
			manager := a.recoveryManager()
			path := filepath.Join(a.SessionDir(), "agents", sub.instanceID+".jsonl")
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
			first := message.Message{Role: message.RoleUser, Content: "first"}
			sub.ctxMgr.Append(first)
			barrier, ok := sub.persistMessageBarrier(first, "test input")
			if !ok {
				t.Fatal("worker write rejected")
			}
			select {
			case err := <-barrier:
				if err == nil {
					t.Fatal("worker write should fail")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("worker barrier timed out")
			}
			if sub.transcriptPersistenceHealthy() {
				t.Fatal("failed worker write did not degrade persistence")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			provider := installRecordingSubProvider(t, sub, scriptedStreamCall{
				resp:             &message.Response{Content: "completed", StopReason: "stop"},
				holdAfterStreams: true,
			})
			provider.streamedCh = make(chan struct{})
			provider.releaseCh = make(chan struct{})
			defer close(provider.releaseCh)

			sub.startRunLoop()
			if continued {
				sub.continueWithContextAppends(false, false)
			} else if !sub.enqueueUserMessage(pendingUserMessage{Content: "second"}) {
				t.Fatal("worker input rejected")
			}
			waitForBlockingStreamProviderCalls(t, provider, 1)
			select {
			case <-provider.streamedCh:
			case <-time.After(3 * time.Second):
				t.Fatal("worker request did not reach the provider")
			}
			if !a.persist.flush() {
				t.Fatal("persistence barrier unavailable")
			}
			if !sub.transcriptPersistenceHealthy() || a.persist.strictError(manager) != nil {
				t.Fatal("next turn did not recover transcript persistence")
			}
			rows, err := manager.LoadMessages(sub.instanceID)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if !continued {
				want = 2
			}
			if len(rows) != want || rows[0].Content != "first" || (!continued && rows[1].Content != "second") {
				t.Fatalf("recovered messages = %+v, want %d messages", rows, want)
			}
		})
	}
}
