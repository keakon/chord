package agent

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/recovery"
)

// SubSessionPauseCapture is produced by the owning loop, never by its parent.
type SubSessionPauseCapture struct {
	TaskID        string
	PendingInputs []pendingUserMessage
	LLMInFlight   bool
	ToolInFlight  int
	Interrupted   bool
}

type subPauseCaptureRequest struct {
	result chan SubSessionPauseCapture
	drain  bool
}

func (s *SubAgent) sessionExecutionGate() *executiongate.Gate {
	if s == nil || s.parent == nil {
		return nil
	}
	return s.parent.sessionExecutionGate()
}
func (s *SubAgent) sessionExecutionPaused() bool { return s.sessionExecutionGate().Snapshot().Paused }

func clonePauseInput(input pendingUserMessage) pendingUserMessage {
	input.Parts = cloneContentParts(input.Parts)
	if input.Mailbox != nil {
		meta := *input.Mailbox
		input.Mailbox = &meta
	}
	return input
}

func (s *SubAgent) assignPauseInputIdentity(input *pendingUserMessage) {
	if input.InputID != "" {
		return
	}
	if s.inputRuntimeID == "" {
		s.inputRuntimeID = rand.Text()
	}
	s.inputSequence++
	input.AcceptedOrder = s.inputSequence
	input.InputID = fmt.Sprintf("%s:%s:%d", s.inputRuntimeID, s.taskID, s.inputSequence)
	input.Revision = 1
	input.Stage = recovery.PendingInputStageQueued
}

func (s *SubAgent) pauseInputAlreadyAppended(id string) bool {
	if id == "" {
		return false
	}
	for _, msg := range s.ctxMgr.Snapshot() {
		if msg.InputID == id {
			return true
		}
	}
	return false
}

func (s *SubAgent) CaptureSessionPause(ctx context.Context) (SubSessionPauseCapture, error) {
	if !s.sessionExecutionPaused() {
		return SubSessionPauseCapture{}, fmt.Errorf("session execution is not paused")
	}
	req := &subPauseCaptureRequest{result: make(chan SubSessionPauseCapture, 1)}
	select {
	case s.continueCh <- continueMsg{pauseCapture: req}:
	case <-ctx.Done():
		return SubSessionPauseCapture{}, ctx.Err()
	case <-s.done:
		return SubSessionPauseCapture{}, fmt.Errorf("sub-agent loop is stopped")
	}
	select {
	case result := <-req.result:
		return result, nil
	case <-ctx.Done():
		return SubSessionPauseCapture{}, ctx.Err()
	case <-s.done:
		return SubSessionPauseCapture{}, fmt.Errorf("sub-agent loop is stopped")
	}
}

// StopAfterSessionPause retires an already drained owner without cancellation.
func (s *SubAgent) StopAfterSessionPause(ctx context.Context) error {
	result := make(chan error, 1)
	select {
	case s.continueCh <- continueMsg{stopPaused: result}:
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-result:
		if err != nil {
			return err
		}
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SubAgent) handleSessionPauseControl(msg continueMsg) bool {
	if msg.pauseSpecDone {
		s.pauseSpecDrained = true
		s.trySessionPauseCaptures()
		return true
	}
	if msg.pauseCapture != nil {
		if msg.pauseCapture.drain && !s.pauseSpecStarted {
			s.pauseSpecStarted = true
			var executor *StreamingToolExecutor
			if s.turn != nil {
				executor = s.turn.streamingToolExec
			}
			go func() {
				_ = executor.WaitForSessionPause(s.parentCtx)
				select {
				case s.continueCh <- continueMsg{pauseSpecDone: true}:
				case <-s.parentCtx.Done():
				}
			}()
		}
		s.pauseCaptures = append(s.pauseCaptures, msg.pauseCapture)
		s.trySessionPauseCaptures()
		return true
	}
	if msg.stopPaused != nil {
		if !s.sessionExecutionPaused() || s.llmRequestInFlight.Load() || (s.turn != nil && s.turn.PendingToolCalls.Load() != 0) || len(s.promotedToolQueue) != 0 {
			msg.stopPaused <- fmt.Errorf("sub-agent has not drained")
			return true
		}
		s.pauseStopped = true
		msg.stopPaused <- nil
		return true
	}
	if s.sessionExecutionPaused() && !msg.cancelCurrentTurn {
		return true
	}
	return false
}

func (s *SubAgent) DrainSessionPause(ctx context.Context) (SubSessionPauseCapture, error) {
	if !s.sessionExecutionPaused() {
		return SubSessionPauseCapture{}, fmt.Errorf("session execution is not paused")
	}
	req := &subPauseCaptureRequest{result: make(chan SubSessionPauseCapture, 1), drain: true}
	select {
	case s.continueCh <- continueMsg{pauseCapture: req}:
	case <-ctx.Done():
		return SubSessionPauseCapture{}, ctx.Err()
	case <-s.done:
		return SubSessionPauseCapture{}, fmt.Errorf("sub-agent loop is stopped")
	}
	select {
	case capture := <-req.result:
		return capture, nil
	case <-ctx.Done():
		return SubSessionPauseCapture{}, ctx.Err()
	case <-s.done:
		return SubSessionPauseCapture{}, fmt.Errorf("sub-agent loop is stopped")
	}
}

func (s *SubAgent) closePauseContextAdmission() {
	s.ctxAppendQueueMu.Lock()
	s.pauseContextClosed = true
	s.ctxAppendQueueMu.Unlock()
}

func (s *SubAgent) trySessionPauseCaptures() {
	if len(s.pauseCaptures) == 0 {
		return
	}
	if s.llmRequestInFlight.Load() && !s.pauseRequestStarted.Load() {
		return
	}
	s.inputQueueMu.Lock()
	if s.inputQueueReservedMessages != 0 {
		s.inputQueueMu.Unlock()
		return
	}
	s.pauseInputs = append(s.pauseInputs, s.takePendingUserMessagesLocked()...)
	s.inputQueueMu.Unlock()
	s.ctxAppendQueueMu.Lock()
	for {
		select {
		case msg := <-s.ctxAppendCh:
			s.pauseContextAppends = append(s.pauseContextAppends, msg)
		default:
			goto drained
		}
	}
drained:
	s.pauseContextAppends = append(s.pauseContextAppends, s.ctxAppendOverflow...)
	s.ctxAppendOverflow = nil
	s.ctxAppendBytes = 0
	s.ctxAppendQueueMu.Unlock()
	capture := SubSessionPauseCapture{TaskID: s.taskID, LLMInFlight: s.llmRequestInFlight.Load()}
	if s.turn != nil {
		capture.ToolInFlight = int(s.turn.PendingToolCalls.Load())
		capture.Interrupted = s.turn.Ctx.Err() != nil
	}
	inputs := append([]pendingUserMessage(nil), s.pauseInputs...)
	s.inputQueueMu.Lock()
	inputs = append(inputs, s.restoredPauseInputs...)
	s.inputQueueMu.Unlock()
	if !s.pauseRequestStarted.Load() {
		inputs = append(inputs, s.stagedPauseInputs...)
	}
	seen := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		if input.InputID != "" && seen[input.InputID] {
			continue
		}
		seen[input.InputID] = true
		capture.PendingInputs = append(capture.PendingInputs, clonePauseInput(input))
	}
	sort.SliceStable(capture.PendingInputs, func(i, j int) bool {
		return capture.PendingInputs[i].AcceptedOrder < capture.PendingInputs[j].AcceptedOrder
	})
	for index, msg := range s.pauseContextAppends {
		s.inputQueueMu.Lock()
		input := pendingUserMessage{InputID: msg.InputID, Content: msg.Content, Parts: msg.Parts, Kind: msg.Kind, Mailbox: msg.Mailbox, MailboxAckID: msg.MailboxAckID, ContextOnly: true, Revision: 1, Stage: recovery.PendingInputStageQueued}
		if s.pauseContextSequences == nil {
			s.pauseContextSequences = make(map[string]int64)
		}
		if input.InputID == "" {
			s.assignPauseInputIdentity(&input)
			msg.InputID = input.InputID
			s.pauseContextAppends[index] = msg
			s.pauseContextSequences[input.InputID] = input.AcceptedOrder
		}
		if s.pauseContextSequences[input.InputID] == 0 {
			s.inputSequence++
			s.pauseContextSequences[input.InputID] = s.inputSequence
		}
		input.AcceptedOrder = s.pauseContextSequences[input.InputID]
		s.inputQueueMu.Unlock()
		capture.PendingInputs = append(capture.PendingInputs, clonePauseInput(input))
	}
	sort.SliceStable(capture.PendingInputs, func(i, j int) bool {
		return capture.PendingInputs[i].AcceptedOrder < capture.PendingInputs[j].AcceptedOrder
	})

	remaining := s.pauseCaptures[:0]
	for _, req := range s.pauseCaptures {
		if req.drain && (!s.pauseSpecDrained || capture.LLMInFlight || capture.ToolInFlight != 0 || len(s.promotedToolQueue) != 0) {
			remaining = append(remaining, req)
			continue
		}
		req.result <- capture
	}
	s.pauseCaptures = remaining
}

// RestorePauseInputs installs durable pending input without starting execution.
func (s *SubAgent) RestorePauseInputs(inputs []pendingUserMessage) {
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	for _, input := range inputs {
		input = clonePauseInput(input)
		duplicate := false
		for i, existing := range s.restoredPauseInputs {
			if input.InputID != "" && existing.InputID == input.InputID {
				if input.Revision > existing.Revision {
					s.restoredPauseInputs[i] = input
				}
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		if input.AcceptedOrder > s.inputSequence {
			s.inputSequence = input.AcceptedOrder
		}
		s.restoredPauseInputs = append(s.restoredPauseInputs, input)
	}
	sort.SliceStable(s.restoredPauseInputs, func(i, j int) bool {
		return s.restoredPauseInputs[i].AcceptedOrder < s.restoredPauseInputs[j].AcceptedOrder
	})
}

func (s *SubAgent) consumeRestoredPauseInputs() {
	s.inputQueueMu.Lock()
	pending := s.restoredPauseInputs
	s.restoredPauseInputs = nil
	s.inputQueueMu.Unlock()
	for _, input := range pending {
		// The retained context appends already belong to this ordered queue.
		// Draining the live channel here would put newer rows between them.
		s.appendPendingUserMessage(input)
	}
}
