package toolefficiency

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tooloutput"
)

func lookupCall(id, name string) message.ToolCall {
	return message.ToolCall{ID: id, Name: name, Args: json.RawMessage(`{}`)}
}

func partialRead(path string, start, end, total int) ReadObservation {
	return ReadObservation{Path: path, Start: start, End: end, Total: total}
}

// dispatchSingleLookups simulates n dispatched rounds that each carry exactly
// one read call, consuming any produced note between rounds like the real
// dispatch→result loop does. Returns the last produced note.
func dispatchSingleLookups(t *testing.T, turn *State, n int, idPrefix string) string {
	t.Helper()
	note := ""
	for i := range n {
		call := lookupCall(fmt.Sprintf("%s-%d", idPrefix, i), toolname.Read)
		turn.Dispatch([]message.ToolCall{call}, false)
		note = turn.NoteResult(call.ID, false, ReadObservation{})
	}
	return note
}

// dispatchJobListResult simulates one dispatched round with exactly one
// job_list call and consumes its result evidence like the advisor does.
func dispatchJobListResult(turn *State, id string, empty bool) string {
	call := lookupCall(id, toolname.JobList)
	turn.Dispatch([]message.ToolCall{call}, false)
	return turn.NoteJobListResult(call.ID, empty)
}

func TestBatchingNoteFiresAfterStreak(t *testing.T) {
	turn := &State{}
	if note := dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm"); note != "" {
		t.Fatalf("streak below threshold produced note %q", note)
	}
	note := dispatchSingleLookups(t, turn, 1, "arm")
	if !strings.Contains(note, "Efficiency note") || !strings.Contains(note, "read-only lookup") {
		t.Fatalf("expected batching note at threshold, got %q", note)
	}
	if !strings.Contains(note, fmt.Sprintf("last %d responses", batchingNoteStreakThreshold)) {
		t.Fatalf("note should report the streak length, got %q", note)
	}
	if turn.consecutiveSingleLookupRounds != 0 {
		t.Fatalf("streak not reset after arming: %d", turn.consecutiveSingleLookupRounds)
	}
}

func TestBatchingStreakResetsOnBatchedOrNonLookupRounds(t *testing.T) {
	resets := [][]message.ToolCall{
		{lookupCall("a", toolname.Read), lookupCall("b", toolname.Grep)}, // batched round
		{lookupCall("c", toolname.Shell)},                                // mutating single call
		nil,                                                              // no tool calls
	}
	for i, calls := range resets {
		turn := &State{}
		dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm")
		turn.Dispatch(calls, false)
		if got := turn.consecutiveSingleLookupRounds; got != 0 {
			t.Fatalf("case %d: streak = %d, want 0", i, got)
		}
		if note := dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "again"); note != "" {
			t.Fatalf("case %d: streak should restart from zero, got note %q", i, note)
		}
	}
}

func TestForcedShapeRoundLeavesStreakUntouched(t *testing.T) {
	turn := &State{}
	dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm")
	turn.Dispatch([]message.ToolCall{lookupCall("forced", toolname.Read)}, true)
	if got := turn.consecutiveSingleLookupRounds; got != batchingNoteStreakThreshold-1 {
		t.Fatalf("forced round changed streak: %d", got)
	}
	if note := dispatchSingleLookups(t, turn, 1, "arm"); !strings.Contains(note, "Efficiency note") {
		t.Fatalf("expected note on next organic single round, got %q", note)
	}
}

func TestJobListNoteFiresOnThirdEmptySnapshot(t *testing.T) {
	turn := &State{}
	for i := 1; i < jobListNoteStreakThreshold; i++ {
		if note := dispatchJobListResult(turn, fmt.Sprintf("job-list-%d", i), true); note != "" {
			t.Fatalf("round %d fired early: %q", i, note)
		}
	}
	note := dispatchJobListResult(turn, "job-list-final", true)
	for _, want := range []string{
		"Runtime note appended by Chord",
		"Stop polling job_list",
		"only lists background shell jobs",
		"delivered through the mailbox automatically",
		"Continue independent work, or end the turn if none remains.",
	} {
		if !strings.Contains(note, want) {
			t.Fatalf("job_list note missing %q: %q", want, note)
		}
	}
	if turn.notesFired != 1 || !turn.jobListNoteFired {
		t.Fatalf("notes=%d fired=%v, want one consumed note", turn.notesFired, turn.jobListNoteFired)
	}
	if turn.jobListSeenCallIDs != nil {
		t.Fatalf("fired run kept dedup IDs: %v", turn.jobListSeenCallIDs)
	}

	// A fresh empty-query run in the same turn stays silent.
	for i := range jobListNoteStreakThreshold {
		if note := dispatchJobListResult(turn, fmt.Sprintf("again-%d", i), true); note != "" {
			t.Fatalf("job_list note fired twice: %q", note)
		}
	}
	if turn.jobListSeenCallIDs != nil {
		t.Fatalf("silent run recorded dedup IDs after the note: %v", turn.jobListSeenCallIDs)
	}
}

func TestJobListNoteStreakBreaksOnInterruption(t *testing.T) {
	interruptions := []struct {
		name      string
		interrupt func(*State)
	}{
		{"other tool", func(s *State) {
			s.Dispatch([]message.ToolCall{lookupCall("shell", toolname.Shell)}, false)
		}},
		{"multi-call batch", func(s *State) {
			s.Dispatch([]message.ToolCall{lookupCall("batch-list", toolname.JobList), lookupCall("batch-grep", toolname.Grep)}, false)
		}},
		{"non-empty result", func(s *State) {
			dispatchJobListResult(s, "busy", false)
		}},
		{"missing result", func(s *State) {
			// Dispatched but never reported, so the next dispatch restarts.
			s.Dispatch([]message.ToolCall{lookupCall("lost", toolname.JobList)}, false)
		}},
	}
	for _, tc := range interruptions {
		t.Run(tc.name, func(t *testing.T) {
			turn := &State{}
			for i := range jobListNoteStreakThreshold - 1 {
				dispatchJobListResult(turn, fmt.Sprintf("warm-%d", i), true)
			}
			tc.interrupt(turn)
			for i := range jobListNoteStreakThreshold - 1 {
				if note := dispatchJobListResult(turn, fmt.Sprintf("after-%d", i), true); note != "" {
					t.Fatalf("fired too early after %s: %q", tc.name, note)
				}
			}
			if note := dispatchJobListResult(turn, "after-final", true); !strings.Contains(note, "Stop polling job_list") {
				t.Fatalf("expected a note after a fresh run following %s, got %q", tc.name, note)
			}
		})
	}
}

func TestJobListNoteForcedShapeRoundDoesNotCount(t *testing.T) {
	turn := &State{}
	dispatchJobListResult(turn, "one", true)
	forced := lookupCall("forced", toolname.JobList)
	turn.Dispatch([]message.ToolCall{forced}, true)
	if note := turn.NoteJobListResult(forced.ID, true); note != "" {
		t.Fatalf("forced round produced a note: %q", note)
	}
	dispatchJobListResult(turn, "two", true)
	if note := dispatchJobListResult(turn, "three", true); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("forced round must not count toward the three normal rounds, got %q", note)
	}
}

func TestJobListNoteCallIDFiltersStaleAndDuplicateResults(t *testing.T) {
	turn := &State{}
	dispatchJobListResult(turn, "one", true)
	if note := turn.NoteJobListResult("one", true); note != "" {
		t.Fatalf("duplicate result fired a note: %q", note)
	}

	// A re-dispatched call ID is the same round and must not advance the run.
	dispatchJobListResult(turn, "one", true)
	if note := dispatchJobListResult(turn, "two", true); note != "" {
		t.Fatalf("re-dispatched call ID inflated the run: %q", note)
	}

	three := lookupCall("three", toolname.JobList)
	turn.Dispatch([]message.ToolCall{three}, false)
	if note := turn.NoteJobListResult("stale", false); note != "" {
		t.Fatalf("stale result produced a note: %q", note)
	}
	if note := turn.NoteJobListResult("two", true); note != "" {
		t.Fatalf("duplicate second result produced a note: %q", note)
	}
	if note := turn.NoteJobListResult(three.ID, true); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("matching third result did not fire the note: %q", note)
	}
	if note := turn.NoteJobListResult(three.ID, true); note != "" {
		t.Fatalf("duplicate third result fired twice: %q", note)
	}
}

func TestJobListNoteSharesPerTurnBudget(t *testing.T) {
	fillPartialReads := func(turn *State, notes int) {
		for p := range notes {
			path := fmt.Sprintf("pkg/file%d.go", p)
			for i := range partialReadNoteThreshold {
				turn.NoteResult(fmt.Sprintf("p%d-%d", p, i), false, partialRead(path, 1, 200, 940))
			}
		}
	}

	t.Run("job list uses the last slot", func(t *testing.T) {
		turn := &State{}
		fillPartialReads(turn, maxEfficiencyNotesPerTurn-1)
		for i := range jobListNoteStreakThreshold {
			note := dispatchJobListResult(turn, fmt.Sprintf("job-list-%d", i), true)
			if i < jobListNoteStreakThreshold-1 && note != "" {
				t.Fatalf("round %d fired early: %q", i, note)
			}
			if i == jobListNoteStreakThreshold-1 && !strings.Contains(note, "Stop polling job_list") {
				t.Fatalf("job_list should use the remaining note slot, got %q", note)
			}
		}
		if turn.notesFired != maxEfficiencyNotesPerTurn {
			t.Fatalf("notes=%d, want %d", turn.notesFired, maxEfficiencyNotesPerTurn)
		}
		path := "pkg/overflow.go"
		for i := range partialReadNoteThreshold {
			if note := turn.NoteResult(fmt.Sprintf("overflow-%d", i), false, partialRead(path, 1, 200, 940)); note != "" {
				t.Fatalf("exhausted budget still produced a note: %q", note)
			}
		}
	})

	t.Run("exhausted budget blocks the job list note", func(t *testing.T) {
		turn := &State{}
		fillPartialReads(turn, maxEfficiencyNotesPerTurn)
		for i := range jobListNoteStreakThreshold {
			if note := dispatchJobListResult(turn, fmt.Sprintf("job-list-%d", i), true); note != "" {
				t.Fatalf("exhausted budget produced a note: %q", note)
			}
		}
		if turn.jobListSeenCallIDs != nil {
			t.Fatalf("exhausted budget kept dedup IDs: %v", turn.jobListSeenCallIDs)
		}
	})
}

func TestBatchingNoteConsumedOnceAndCapped(t *testing.T) {
	turn := &State{}
	call := lookupCall("armed", toolname.Read)
	dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm")
	turn.Dispatch([]message.ToolCall{call}, false)
	if note := turn.NoteResult(call.ID, false, ReadObservation{}); note == "" {
		t.Fatal("expected first batching note")
	}
	if note := turn.NoteResult(call.ID, false, ReadObservation{}); note != "" {
		t.Fatalf("armed note should be one-shot, got %q", note)
	}

	if note := dispatchSingleLookups(t, turn, batchingNoteStreakThreshold, "second"); !strings.Contains(note, "Efficiency note") {
		t.Fatalf("expected second batching note, got %q", note)
	}
	// maxBatchingNotesPerTurn reached: further streaks stay silent.
	if note := dispatchSingleLookups(t, turn, batchingNoteStreakThreshold*3, "third"); note != "" {
		t.Fatalf("batching notes should be capped per turn, got %q", note)
	}
}

func TestBatchingNoteSkippedOnFailedResult(t *testing.T) {
	turn := &State{}
	call := lookupCall("armed", toolname.Read)
	dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm")
	turn.Dispatch([]message.ToolCall{call}, false)
	if note := turn.NoteResult(call.ID, true, ReadObservation{}); note != "" {
		t.Fatalf("failed result should not carry a note, got %q", note)
	}
	if turn.armedBatchingCallID != "" {
		t.Fatal("failed result should still consume the armed call ID")
	}
	if turn.batchingNotesFired != 0 {
		t.Fatalf("skipped note must not count toward the cap: %d", turn.batchingNotesFired)
	}
}

func TestStaleArmClearedByNextDispatch(t *testing.T) {
	turn := &State{}
	call := lookupCall("cancelled", toolname.Read)
	dispatchSingleLookups(t, turn, batchingNoteStreakThreshold-1, "warm")
	turn.Dispatch([]message.ToolCall{call}, false)
	// The armed round's result never arrives (cancelled); a new round dispatches.
	turn.Dispatch([]message.ToolCall{lookupCall("x", toolname.Shell)}, false)
	if note := turn.NoteResult(call.ID, false, ReadObservation{}); note != "" {
		t.Fatalf("stale arm must not fire after a newer dispatch, got %q", note)
	}
}

func TestPartialReadNoteFiresOnThirdWindowOncePerPath(t *testing.T) {
	turn := &State{}
	args := "pkg/big.go"
	for i := 1; i < partialReadNoteThreshold; i++ {
		if note := turn.NoteResult(fmt.Sprintf("r%d", i), false, partialRead(args, 1, 200, 940)); note != "" {
			t.Fatalf("window %d fired early: %q", i, note)
		}
	}
	note := turn.NoteResult("r-final", false, partialRead(args, 201, 400, 940))
	if !strings.Contains(note, fmt.Sprintf("partial read #%d of pkg/big.go", partialReadNoteThreshold)) {
		t.Fatalf("expected full-read note on window %d, got %q", partialReadNoteThreshold, note)
	}
	if !strings.Contains(note, "940 lines") {
		t.Fatalf("note should report the total line count, got %q", note)
	}
	if again := turn.NoteResult("r-extra", false, partialRead(args, 401, 600, 940)); again != "" {
		t.Fatalf("path should be noted at most once per turn, got %q", again)
	}
}

func TestBatchingNoteTakesPrecedenceAndKeepsPathEligible(t *testing.T) {
	turn := &State{}
	args := "pkg/central.go"
	// Warm the streak so it reaches the batching threshold exactly when the
	// path reaches its window threshold: unrelated lookups first, then two
	// partial windows of the path across single-lookup rounds.
	for i := range batchingNoteStreakThreshold - partialReadNoteThreshold {
		turn.Dispatch([]message.ToolCall{lookupCall(fmt.Sprintf("g%d", i), toolname.Grep)}, false)
		turn.NoteResult(fmt.Sprintf("g%d", i), false, ReadObservation{})
	}
	for i := range partialReadNoteThreshold - 1 {
		turn.Dispatch([]message.ToolCall{lookupCall(fmt.Sprintf("w%d", i), toolname.Read)}, false)
		turn.NoteResult(fmt.Sprintf("w%d", i), false, partialRead(args, 1, 200, 940))
	}
	// The next single round both completes the batching streak and is the
	// threshold-crossing partial window: only the batching note is emitted.
	armed := lookupCall("both", toolname.Read)
	turn.Dispatch([]message.ToolCall{armed}, false)
	note := turn.NoteResult(armed.ID, false, partialRead(args, 201, 400, 940))
	if !strings.Contains(note, "read-only lookup") {
		t.Fatalf("expected batching note to win, got %q", note)
	}
	// The path was not marked as noted, so the next window still advises.
	next := turn.NoteResult("after", false, partialRead(args, 401, 600, 940))
	if !strings.Contains(next, "partial read #") {
		t.Fatalf("expected deferred full-read note, got %q", next)
	}
}

func TestEfficiencyNotesTotalCapPerTurn(t *testing.T) {
	turn := &State{}
	fired := 0
	// Distinct paths each reach the partial-read threshold in sequence.
	for p := range maxEfficiencyNotesPerTurn + 2 {
		args := fmt.Sprintf("pkg/file%d.go", p)
		for i := range partialReadNoteThreshold {
			if note := turn.NoteResult(fmt.Sprintf("p%d-%d", p, i), false, partialRead(args, 1, 200, 940)); note != "" {
				fired++
			}
		}
	}
	if fired != maxEfficiencyNotesPerTurn {
		t.Fatalf("total notes per turn = %d, want %d", fired, maxEfficiencyNotesPerTurn)
	}
	// The cap also blocks arming new batching notes.
	dispatchSingleLookups(t, turn, batchingNoteStreakThreshold, "capped")
	if turn.armedBatchingCallID != "" {
		t.Fatal("total cap should block further arming")
	}
}

func TestPartialReadObservationsDoNotCountIneligibleWindows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		read   ReadObservation
		failed bool
	}{
		{"full read", partialRead("a.go", 1, 940, 940), false},
		{"near full remainder", partialRead("a.go", 2, 941, 941), false},
		{"file exceeds one read", partialRead("a.go", 1, 200, tooloutput.MaxOutputLines+500), false},
		{"budget truncated", ReadObservation{Path: "a.go", Start: 1, End: 200, Total: 940, Truncated: true}, false},
		{"no observation", ReadObservation{}, false},
		{"failed read", partialRead("a.go", 1, 200, 940), true},
		{"missing path", partialRead("", 1, 200, 940), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state State
			for i := range partialReadNoteThreshold * 2 {
				if note := state.NoteResult(fmt.Sprint(i), tc.failed, tc.read); note != "" {
					t.Fatalf("unexpected note: %q", note)
				}
			}
			if len(state.partialReadsByPath) != 0 {
				t.Fatalf("ineligible window counted: %v", state.partialReadsByPath)
			}
		})
	}
}

func TestNoteJobListRoundPreservesBatchingState(t *testing.T) {
	turn := &State{}
	for i := range batchingNoteStreakThreshold - 1 {
		call := lookupCall(fmt.Sprintf("lookup-%d", i), toolname.Read)
		turn.Dispatch([]message.ToolCall{call}, false)
		if note := turn.NoteResult(call.ID, false, ReadObservation{}); note != "" {
			t.Fatalf("lookup round %d fired early: %q", i, note)
		}
	}
	turn.NoteJobListRound(nil, false, false)
	call := lookupCall("lookup-final", toolname.Read)
	turn.Dispatch([]message.ToolCall{call}, false)
	if note := turn.NoteResult(call.ID, false, ReadObservation{}); !strings.Contains(note, "read-only lookup") {
		t.Fatalf("NoteJobListRound broke the batching streak: %q", note)
	}

	partial := &State{}
	for i := range partialReadNoteThreshold - 1 {
		if note := partial.NoteResult(fmt.Sprintf("p%d", i), false, partialRead("pkg/sample.go", 1, 200, 940)); note != "" {
			t.Fatalf("partial read %d fired early: %q", i, note)
		}
	}
	partial.NoteJobListRound(nil, false, false)
	if note := partial.NoteResult("p-final", false, partialRead("pkg/sample.go", 201, 400, 940)); !strings.Contains(note, "partial read #") {
		t.Fatalf("NoteJobListRound broke the partial-read state: %q", note)
	}
}

func TestNoteJobListRoundClassification(t *testing.T) {
	assertFreshRun := func(t *testing.T, turn *State) {
		t.Helper()
		for i := range jobListNoteStreakThreshold - 1 {
			if note := dispatchJobListResult(turn, fmt.Sprintf("fresh-%d", i), true); note != "" {
				t.Fatalf("fresh round %d fired early: %q", i, note)
			}
		}
		if note := dispatchJobListResult(turn, "fresh-final", true); !strings.Contains(note, "Stop polling job_list") {
			t.Fatalf("expected note after a fresh run, got %q", note)
		}
	}
	warmTwo := func(t *testing.T) *State {
		t.Helper()
		turn := &State{}
		for i := range jobListNoteStreakThreshold - 1 {
			if note := dispatchJobListResult(turn, fmt.Sprintf("warm-%d", i), true); note != "" {
				t.Fatalf("warm round %d fired early: %q", i, note)
			}
		}
		return turn
	}

	t.Run("single dispatched job_list continues", func(t *testing.T) {
		turn := warmTwo(t)
		turn.NoteJobListRound([]message.ToolCall{lookupCall("next", toolname.JobList)}, true, false)
		if note := dispatchJobListResult(turn, "third", true); !strings.Contains(note, "Stop polling job_list") {
			t.Fatalf("dispatched job_list round broke the run: %q", note)
		}
	})

	for _, tc := range []struct {
		name       string
		calls      []message.ToolCall
		dispatched bool
	}{
		{"empty calls", nil, true},
		{"mixed batch", []message.ToolCall{lookupCall("a", toolname.JobList), lookupCall("b", toolname.Grep)}, true},
		{"other tool", []message.ToolCall{lookupCall("a", toolname.Read)}, true},
		{"missing call ID", []message.ToolCall{{Name: toolname.JobList}}, true},
		{"not dispatched", []message.ToolCall{lookupCall("a", toolname.JobList)}, false},
	} {
		t.Run(tc.name+" breaks run", func(t *testing.T) {
			turn := warmTwo(t)
			turn.NoteJobListRound(tc.calls, tc.dispatched, false)
			assertFreshRun(t, turn)
		})
	}

	t.Run("forced round leaves run untouched", func(t *testing.T) {
		turn := warmTwo(t)
		turn.NoteJobListRound([]message.ToolCall{lookupCall("a", toolname.Read)}, false, true)
		if note := dispatchJobListResult(turn, "third", true); !strings.Contains(note, "Stop polling job_list") {
			t.Fatalf("forced round broke the run: %q", note)
		}
	})

	t.Run("forced round does not count", func(t *testing.T) {
		turn := &State{}
		if note := dispatchJobListResult(turn, "one", true); note != "" {
			t.Fatalf("first round fired early: %q", note)
		}
		turn.NoteJobListRound([]message.ToolCall{lookupCall("forced", toolname.JobList)}, true, true)
		if note := dispatchJobListResult(turn, "two", true); note != "" {
			t.Fatalf("forced round counted toward the run: %q", note)
		}
		if note := dispatchJobListResult(turn, "three", true); !strings.Contains(note, "Stop polling job_list") {
			t.Fatalf("expected third organic round to fire, got %q", note)
		}
	})

	t.Run("interruption does not reset fired flag", func(t *testing.T) {
		turn := warmTwo(t)
		turn.NoteJobListRound(nil, false, false)
		for i := range jobListNoteStreakThreshold - 1 {
			dispatchJobListResult(turn, fmt.Sprintf("silent-%d", i), true)
		}
		if note := dispatchJobListResult(turn, "silent-final", true); !strings.Contains(note, "Stop polling job_list") {
			t.Fatalf("expected first fired note, got %q", note)
		}
		turn.NoteJobListRound(nil, false, false)
		for i := range jobListNoteStreakThreshold {
			if note := dispatchJobListResult(turn, fmt.Sprintf("again-%d", i), true); note != "" {
				t.Fatalf("fired note repeated after interruption: %q", note)
			}
		}
	})

	t.Run("nil receiver", func(t *testing.T) {
		var state *State
		state.NoteJobListRound(nil, false, false)
		state.NoteJobListRound(nil, true, true)
	})
}

func TestConcurrentResultsShareTurnNoteBudget(t *testing.T) {
	var state State
	var notes atomic.Int32
	var workers sync.WaitGroup
	for pathIndex := range maxEfficiencyNotesPerTurn * 4 {
		workers.Go(func() {
			read := partialRead(fmt.Sprintf("pkg/file%d.go", pathIndex), 1, 200, 940)
			for i := range partialReadNoteThreshold {
				if state.NoteResult(fmt.Sprintf("%d-%d", pathIndex, i), false, read) != "" {
					notes.Add(1)
				}
			}
		})
	}
	workers.Wait()
	if notes.Load() != int32(maxEfficiencyNotesPerTurn) || state.notesFired != maxEfficiencyNotesPerTurn {
		t.Fatalf("notes=%d state=%d, want %d", notes.Load(), state.notesFired, maxEfficiencyNotesPerTurn)
	}
}
