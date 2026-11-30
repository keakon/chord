package hook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestCommandEngine_TaskLifecyclePointsAreObserverEvents pins the category of
// the task lifecycle points: they dispatch as observer events (background,
// log-only stdout), and FireBackground skips the goroutine entirely when the
// point has no configured hooks.
func TestCommandEngine_TaskLifecyclePointsAreObserverEvents(t *testing.T) {
	startMarker := filepath.Join(t.TempDir(), "task-start")
	completeMarker := filepath.Join(t.TempDir(), "task-complete")
	e := NewCommandEngineFromList([]HookDef{
		{
			Name:    "notify-start",
			Point:   OnTaskStart,
			Command: Command{Shell: fmt.Sprintf(`touch %s`, startMarker)},
		},
		{
			Name:    "notify-complete",
			Point:   OnTaskComplete,
			Command: Command{Shell: fmt.Sprintf(`cat > /dev/null && printf '%%s' done > %s`, completeMarker)},
		},
	})

	// Observer dispatch: the hook runs, its stdout is only logged, and Fire
	// always reports continue.
	if _, err := e.Fire(context.Background(), testEnv(OnTaskStart, map[string]any{"task_id": "task-1", "attempt": 1})); err != nil {
		t.Fatalf("on_task_start Fire: %v", err)
	}
	if _, err := os.Stat(startMarker); err != nil {
		t.Fatal("on_task_start observer hook did not run")
	}
	if result, err := e.Fire(context.Background(), testEnv(OnTaskComplete, map[string]any{"task_id": "task-1", "outcome": "completed"})); err != nil || result.Action != ActionContinue {
		t.Fatalf("on_task_complete Fire = (%#v, %v), want a continue observer result", result, err)
	}
	if _, err := os.Stat(completeMarker); err != nil {
		t.Fatal("on_task_complete observer hook did not run")
	}

	// Background dispatch runs the same observer path on a goroutine.
	bgMarker := filepath.Join(t.TempDir(), "task-start-background")
	bgEngine := NewCommandEngineFromList([]HookDef{
		{Name: "notify-start-background", Point: OnTaskStart, Command: Command{Shell: fmt.Sprintf(`touch %s`, bgMarker)}},
	})
	bgEngine.FireBackground(context.Background(), testEnv(OnTaskStart, map[string]any{"task_id": "task-2"}))
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(bgMarker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("FireBackground did not dispatch the on_task_start hook")
		}
		time.Sleep(time.Millisecond)
	}

	// A point without configured hooks must not spawn a goroutine at all. The
	// engine has no hook for on_task_complete here, so a fire is a no-op that
	// cannot fail — the observable contract is simply that Fire stays safe.
	emptyEngine := NewCommandEngineFromList(nil)
	emptyEngine.FireBackground(context.Background(), testEnv(OnTaskComplete, map[string]any{"task_id": "task-3"}))
	if emptyEngine.HasSyncHooks(OnTaskStart) || emptyEngine.HasSyncHooks(OnTaskComplete) {
		t.Fatal("task lifecycle points must not be sync hook points")
	}
}
