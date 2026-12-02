package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/externalacp"
	"github.com/keakon/chord/internal/externalclaude"
	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/message"
)

var startExternalACPSession = externalacp.Start

var errExternalACPNoResumeFollowup = errors.New("external ACP session does not support resume; delegate a new task")

var forceExternalACPProcessCleanup = func(session *externalacp.Session) error {
	return session.ForceCleanup()
}

type externalACPClient struct {
	worker *externalWorker
}

func (w *externalWorker) runAntigravityWorker() {
	defer w.doneOnce.Do(func() { close(w.done) })
	input := w.firstExternalInput()
	if strings.TrimSpace(input.ID) == "" {
		w.finishFailure(fmt.Errorf("external worker has no input to run"))
		return
	}
	if !w.resumeNext && !input.InstructionsIncluded {
		preparedInput, instructionErr := w.includeACPInstructionsForNewSession(input)
		if instructionErr != nil {
			if w.closing.Load() || w.ctx.Err() != nil {
				w.finishCancelledUnlessRequested()
				return
			}
			w.finishFailure(instructionErr)
			return
		}
		input = preparedInput
	}
	session, processEnded, err := w.startAntigravitySession(w.resumeNext)
	if err != nil {
		w.persistACPProcessEnded(nil, processEnded)
		if w.closing.Load() || w.ctx.Err() != nil {
			w.finishCancelledUnlessRequested()
			return
		}
		w.finishFailure(err)
		return
	}

	var resultText string
	var runErr error
	for {
		if w.closing.Load() || w.ctx.Err() != nil {
			break
		}
		w.beginExternalStreamSegment()
		if err = w.markACPInputStarted(input); err != nil {
			runErr = err
			break
		}
		w.emitExternalActivity(ActivityWaitingToken, "")
		w.setResultError(nil)
		response, promptErr := session.Prompt(w.ctx, acp.PromptRequest{
			SessionId: acp.SessionId(w.currentSessionID()),
			Prompt:    []acp.ContentBlock{acp.TextBlock(input.Content)},
		})
		text, flushErr := w.flushACPMessage()
		if flushErr != nil {
			runErr = flushErr
			break
		}
		if promptErr != nil {
			runErr = fmt.Errorf("external ACP prompt: %w", promptErr)
			break
		}
		if callbackErr := w.getResultError(); callbackErr != nil {
			runErr = callbackErr
			break
		}
		if response.StopReason != acp.StopReasonEndTurn {
			runErr = fmt.Errorf("external ACP prompt stopped with unsupported reason %q", response.StopReason)
			break
		}
		if text == "" {
			runErr = fmt.Errorf("external ACP prompt completed without an assistant message")
			break
		}
		w.resultText = text
		w.externalToolStateMu.Lock()
		unresolvedErr := w.settleUnresolvedExternalToolsLocked()
		w.externalToolStateMu.Unlock()
		if unresolvedErr != nil {
			runErr = unresolvedErr
			break
		}
		if err := w.finishACPInput(input); err != nil {
			runErr = err
			break
		}
		next, ok := w.nextACPInput()
		if !ok {
			resultText = text
			break
		}
		input = next
	}

	if err := w.stopAntigravitySession(session); err != nil && runErr == nil && resultText != "" {
		runErr = fmt.Errorf("stop external ACP session: %w", err)
	}
	w.externalToolStateMu.Lock()
	unresolvedErr := w.settleUnresolvedExternalToolsLocked()
	w.externalToolStateMu.Unlock()
	if runErr == nil && resultText != "" && unresolvedErr != nil {
		runErr = unresolvedErr
	}
	if w.closing.Load() || w.ctx.Err() != nil {
		if callbackErr := w.getResultError(); callbackErr != nil && !w.closePending.Load() && !w.cancelRequested.Load() {
			w.finishFailure(callbackErr)
		} else {
			w.finishCancelledUnlessRequested()
		}
		return
	}
	if runErr != nil {
		w.finishFailure(runErr)
		return
	}
	if resultText == "" {
		w.finishFailure(fmt.Errorf("external ACP worker exited without a completion report"))
		return
	}
	if err := w.validateExternalResultContract(resultText); err != nil {
		w.finishFailure(err)
		return
	}
	w.finishSuccess(resultText)
}

func (w *externalWorker) firstExternalInput() externalTaskInput {
	w.promptMu.Lock()
	defer w.promptMu.Unlock()
	for _, candidate := range w.inputs {
		if candidate.State == message.ToolRecoveryStateNotStarted || candidate.State == externalInputQueued {
			for i, queued := range w.promptQueue {
				if queued.ID == candidate.ID {
					w.promptQueue = append(w.promptQueue[:i], w.promptQueue[i+1:]...)
					break
				}
			}
			return candidate
		}
	}
	return externalTaskInput{}
}

func (w *externalWorker) nextACPInput() (externalTaskInput, bool) {
	w.promptMu.Lock()
	defer w.promptMu.Unlock()
	if len(w.promptQueue) == 0 {
		w.inputClosed = true
		return externalTaskInput{}, false
	}
	next := w.promptQueue[0]
	w.promptQueue = w.promptQueue[1:]
	return next, true
}

func (w *externalWorker) markACPInputStarted(input externalTaskInput) error {
	w.promptMu.Lock()
	defer w.promptMu.Unlock()
	found := false
	for i := range w.inputs {
		if w.inputs[i].ID == input.ID {
			w.inputs[i].State = message.ToolRecoveryStateOutcomeUnknown
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("external ACP input is no longer registered")
	}
	w.processEnded = false
	if err := w.persistExternalSessionLocked(); err != nil {
		return err
	}
	w.lastReplyMessageID = ""
	if input.Mailbox != nil {
		w.lastReplyMessageID = input.Mailbox.MessageID
	}
	return nil
}

func (w *externalWorker) finishACPInput(input externalTaskInput) error {
	w.promptMu.Lock()
	defer w.promptMu.Unlock()
	for i := range w.inputs {
		if w.inputs[i].ID == input.ID && w.inputs[i].State == message.ToolRecoveryStateOutcomeUnknown {
			w.inputs = append(w.inputs[:i], w.inputs[i+1:]...)
			return w.persistExternalSessionLocked()
		}
	}
	return fmt.Errorf("external ACP input outcome could not be settled")
}

func (w *externalWorker) includeACPInstructionsForNewSession(input externalTaskInput) (externalTaskInput, error) {
	prompt := w.acpUserPrompt(input.Content, true)
	if prompt == input.Content {
		return input, nil
	}
	input.Content = prompt
	input.InstructionsIncluded = true
	if err := w.replaceExternalUserMessage(input.ID, input.Content); err != nil {
		return input, err
	}
	w.promptMu.Lock()
	defer w.promptMu.Unlock()
	found := false
	for i := range w.inputs {
		if w.inputs[i].ID == input.ID {
			w.inputs[i].Content = input.Content
			w.inputs[i].InstructionsIncluded = true
			found = true
			break
		}
	}
	if !found {
		return input, fmt.Errorf("external ACP input is no longer pending")
	}
	if err := w.persistExternalSessionLocked(); err != nil {
		return input, fmt.Errorf("persist external ACP instructions: %w", err)
	}
	return input, nil
}

func (w *externalWorker) startAntigravitySession(resume bool) (session *externalacp.Session, processEnded bool, err error) {
	if w.parent == nil {
		return nil, true, fmt.Errorf("external worker has no parent agent")
	}
	w.stderrTail.reset()
	if err := w.preflightExternalCommand(); err != nil {
		return nil, true, err
	}
	if err := externalacp.ValidateLaunchArgs(w.backend.LaunchArgs); err != nil {
		return nil, true, fmt.Errorf("external ACP launch arguments: %w", err)
	}
	if err := externalacp.ValidateEnvironment(w.backend.Env); err != nil {
		return nil, true, fmt.Errorf("external ACP environment: %w", err)
	}
	sessionID := w.currentSessionID()
	if resume && (!w.currentSessionEstablished() || !w.currentACPResumeSupported() || sessionID == "") {
		return nil, true, fmt.Errorf("external ACP session cannot resume without an established resumable session")
	}
	w.promptMu.Lock()
	needsBaseline := w.baseline == nil
	w.promptMu.Unlock()
	if needsBaseline {
		w.baseline = captureExternalCheckoutBaseline(w.workDir)
	}
	w.parent.pruneExternalSupervisorReceipts()
	w.promptMu.Lock()
	runID, err := externalsupervisor.NewRunID()
	if err != nil {
		w.promptMu.Unlock()
		return nil, true, err
	}
	w.runID = runID
	w.processEnded = false
	err = w.persistExternalSessionLocked()
	w.promptMu.Unlock()
	if err != nil {
		return nil, true, err
	}

	env := externalacp.BuildEnvironment(os.Environ(), w.backend.Env)
	client := &externalACPClient{worker: w}
	started, err := startExternalACPSession(externalacp.Config{
		Command: w.backend.EffectiveCommand(),
		Args:    w.backend.LaunchArgs,
		Env:     env,
		Dir:     w.workDir,
		RunID:   runID, ReceiptDir: w.supervisorReceiptDir(),
		OnStderr: func(line string) {
			redacted := externalclaude.RedactDiagnosticEnvironment(line, env)
			w.stderrTail.add(redacted)
			log.Warnf("external ACP stderr instance=%v line=%v", w.instanceID, redacted)
		},
		Client: client,
	})
	if err != nil {
		cleanupProven, cleanupKnown := externalsupervisor.StartCleanupProven(err)
		return nil, !cleanupKnown || cleanupProven, fmt.Errorf("start external ACP agent: %w", err)
	}
	session = started
	w.sessionMu.Lock()
	w.acpSession = session
	w.acpClient = client
	w.sessionMu.Unlock()
	initialized := false
	defer func() {
		if initialized {
			return
		}
		_ = started.Stop()
		_ = started.Wait()
		processEnded = started.ProcessEnded()
		w.persistACPProcessEnded(started, processEnded)
	}()

	initCtx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	initialize, err := session.Initialize(initCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	})
	if err != nil {
		return nil, false, fmt.Errorf("initialize external ACP agent: %w", err)
	}
	authMethod, useExplicitAuth, err := externalACPAuthMethod(initialize.AuthMethods, env)
	if err != nil {
		return nil, false, err
	}
	if useExplicitAuth {
		if _, err := session.Authenticate(initCtx, acp.AuthenticateRequest{MethodId: authMethod}); err != nil {
			return nil, false, fmt.Errorf("authenticate external ACP agent with %q: %w", authMethod, err)
		}
	}
	resumeSupported := initialize.AgentCapabilities.SessionCapabilities.Resume != nil
	w.sessionMu.Lock()
	w.acpResumeSupported = resumeSupported
	w.acpCloseSupported = initialize.AgentCapabilities.SessionCapabilities.Close != nil
	w.sessionMu.Unlock()
	if resume {
		if !resumeSupported {
			return nil, false, fmt.Errorf("external ACP agent no longer advertises session resume")
		}
		_, err = session.ResumeSession(initCtx, acp.ResumeSessionRequest{
			SessionId: acp.SessionId(sessionID),
			Cwd:       w.workDir,
		})
		if err != nil {
			return nil, false, fmt.Errorf("resume external ACP session: %w", err)
		}
	} else {
		created, createErr := session.NewSession(initCtx, acp.NewSessionRequest{
			Cwd:        w.workDir,
			McpServers: []acp.McpServer{},
		})
		if createErr != nil {
			return nil, false, fmt.Errorf("create external ACP session: %w", createErr)
		}
		sessionID = string(created.SessionId)
		if sessionID == "" {
			return nil, false, fmt.Errorf("external ACP agent returned an empty session id")
		}
	}
	w.markACPSessionEstablished(sessionID, resumeSupported)
	initialized = true
	return session, false, nil
}

func (w *externalWorker) persistACPProcessEnded(session *externalacp.Session, ended bool) {
	w.promptMu.Lock()
	if session != nil {
		ended = session.ProcessEnded()
	}
	w.processEnded = ended
	err := w.persistExternalSessionLocked()
	w.promptMu.Unlock()
	if err != nil {
		w.persistence.markDegraded(err)
	}
}

func (w *externalWorker) acpUserPrompt(input string, includeInstructions bool) string {
	if !includeInstructions || w.agentDef == nil {
		return input
	}
	instructionParts := []string{
		strings.TrimSpace(w.agentDef.SystemPrompt),
		strings.TrimSpace(w.agentDef.PromptAppend),
	}
	if block := w.externalResultContractPromptBlock(); block != "" {
		instructionParts = append(instructionParts, block)
	}
	instructions := strings.TrimSpace(strings.Join(instructionParts, "\n\n"))
	if instructions == "" {
		return input
	}
	return "Agent instructions:\n" + instructions + "\n\n" + input
}

func externalACPAuthMethod(methods []acp.AuthMethod, env []string) (acp.AuthMethodId, bool, error) {
	apiKey := externalACPEnvValue(env, "GEMINI_API_KEY")
	project := externalACPEnvValue(env, "GOOGLE_CLOUD_PROJECT")
	location := externalACPEnvValue(env, "GOOGLE_CLOUD_LOCATION")
	if (project == "") != (location == "") {
		return "", false, fmt.Errorf("external ACP Agent Platform authentication requires both project and location")
	}
	useAgentPlatform := project != "" && location != ""
	if apiKey != "" && useAgentPlatform {
		return "", false, fmt.Errorf("external ACP authentication is ambiguous: both Gemini API key and Agent Platform credentials are configured")
	}
	var requested acp.AuthMethodId
	switch {
	case apiKey != "":
		requested = "gemini-api-key"
	case useAgentPlatform:
		requested = "agent-platform"
	default:
		// No explicit credentials configured. A stored subscription login may
		// hold an expired access token; requesting the consumer OAuth method
		// makes the agent refresh it instead of failing session creation with
		// auth_required.
		for _, method := range methods {
			if method.Agent != nil && method.Agent.Id == "oauth-personal" {
				return "oauth-personal", true, nil
			}
		}
		return "", false, nil
	}
	for _, method := range methods {
		if method.Agent != nil && method.Agent.Id == requested {
			return requested, true, nil
		}
	}
	return "", false, fmt.Errorf("external ACP agent did not advertise authentication method %q", requested)
}

func externalACPEnvValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range slices.Backward(env) {
		if value, ok := strings.CutPrefix(entry, prefix); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (w *externalWorker) stopAntigravitySession(session *externalacp.Session) error {
	if session == nil {
		return nil
	}
	var closeErr error
	if w.currentSessionEstablished() && w.acpCloseSupported {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, closeErr = session.CloseSession(ctx, acp.CloseSessionRequest{SessionId: acp.SessionId(w.currentSessionID())})
		cancel()
	}
	stopErr := session.Stop()
	waitErr := session.Wait()
	ended := session.ProcessEnded()
	w.persistACPProcessEnded(session, ended)
	if ended {
		return nil
	}
	return errors.Join(closeErr, stopErr, waitErr)
}

func (c *externalACPClient) SessionUpdate(ctx context.Context, notification acp.SessionNotification) error {
	if c == nil || c.worker == nil {
		return fmt.Errorf("external ACP worker is unavailable")
	}
	w := c.worker
	if string(notification.SessionId) != w.currentSessionID() {
		return fmt.Errorf("external ACP update session id does not match the active session")
	}
	update := notification.Update
	switch {
	case update.AgentMessageChunk != nil:
		if update.AgentMessageChunk.Content.Text == nil {
			return w.rejectACPUpdate(fmt.Errorf("external ACP message chunk is not text"))
		}
		if err := w.appendACPMessage(update.AgentMessageChunk.MessageId, update.AgentMessageChunk.Content.Text.Text); err != nil {
			return w.rejectACPUpdate(err)
		}
	case update.AgentThoughtChunk != nil:
		if update.AgentThoughtChunk.Content.Text == nil {
			return w.rejectACPUpdate(fmt.Errorf("external ACP thought chunk is not text"))
		}
	case update.UserMessageChunk != nil:
		if update.UserMessageChunk.Content.Text == nil {
			return w.rejectACPUpdate(fmt.Errorf("external ACP user message chunk is not text"))
		}
	case update.ToolCall != nil:
		if err := w.handleACPToolCall(update.ToolCall); err != nil {
			return w.rejectACPUpdate(err)
		}
	case update.ToolCallUpdate != nil:
		if err := w.handleACPToolCallUpdate(update.ToolCallUpdate); err != nil {
			return w.rejectACPUpdate(err)
		}
	case update.Plan != nil, update.PlanUpdate != nil, update.PlanRemoved != nil,
		update.AvailableCommandsUpdate != nil, update.CurrentModeUpdate != nil,
		update.SessionInfoUpdate != nil, update.UsageUpdate != nil:
		return nil
	default:
		return w.rejectACPUpdate(fmt.Errorf("unsupported external ACP session update"))
	}
	return nil
}

func (w *externalWorker) rejectACPUpdate(err error) error {
	w.setResultError(err)
	w.teardown()
	return err
}

func (w *externalWorker) appendACPMessage(messageID *acp.MessageId, text string) error {
	w.acpMessageMu.Lock()
	defer w.acpMessageMu.Unlock()
	id := ""
	if messageID != nil {
		id = string(*messageID)
	}
	if w.acpMessage.Len() > 0 && id != w.acpMessageID {
		if _, err := w.flushACPMessageLocked(); err != nil {
			return err
		}
	}
	w.acpMessageID = id
	w.streamMu.Lock()
	wasActive := w.streamActive
	w.streamActive = true
	turnID, requestSeq := w.streamIdentityLocked()
	w.streamMu.Unlock()
	if !wasActive {
		w.emitExternalActivity(ActivityStreaming, "")
	}
	w.acpMessage.WriteString(text)
	w.parent.emitToTUI(StreamTextEvent{Text: text, AgentID: w.instanceID, TurnID: turnID, RequestSeq: requestSeq})
	return nil
}

func (w *externalWorker) flushACPMessage() (string, error) {
	w.acpMessageMu.Lock()
	defer w.acpMessageMu.Unlock()
	return w.flushACPMessageLocked()
}

func (w *externalWorker) flushACPMessageLocked() (string, error) {
	text := strings.TrimSpace(w.acpMessage.String())
	w.acpMessage.Reset()
	w.acpMessageID = ""
	if text == "" {
		w.finishExternalStream()
		return "", nil
	}
	if err := w.persistExternalMessage(message.Message{Role: message.RoleAssistant, Content: text}); err != nil {
		w.finishExternalStream()
		return "", err
	}
	w.commitExternalStream(text)
	w.finishExternalStream()
	w.noteAssistantText(text)
	return text, nil
}

func (c *externalACPClient) CompleteElicitation(context.Context, acp.CompleteElicitationNotification) error {
	return fmt.Errorf("external ACP elicitation is unsupported")
}

func (c *externalACPClient) CreateElicitation(context.Context, acp.CreateElicitationRequest) (acp.CreateElicitationResponse, error) {
	return acp.CreateElicitationResponse{}, fmt.Errorf("external ACP elicitation is unsupported")
}

func (c *externalACPClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, fmt.Errorf("external ACP filesystem access is unsupported")
}

func (c *externalACPClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, fmt.Errorf("external ACP filesystem access is unsupported")
}

func (c *externalACPClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, fmt.Errorf("external ACP terminal access is unsupported")
}

func (c *externalACPClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, fmt.Errorf("external ACP terminal access is unsupported")
}

func (c *externalACPClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, fmt.Errorf("external ACP terminal access is unsupported")
}

func (c *externalACPClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, fmt.Errorf("external ACP terminal access is unsupported")
}

func (c *externalACPClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, fmt.Errorf("external ACP terminal access is unsupported")
}
