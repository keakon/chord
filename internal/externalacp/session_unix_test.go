//go:build unix

package externalacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/keakon/chord/internal/externalsupervisor"
)

const (
	fakeAgentBinaryEnv = "EXTERNAL_ACP_FAKE_BINARY"
	fakeAgentModeEnv   = "EXTERNAL_ACP_FAKE_MODE"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == externalsupervisor.CommandName {
		os.Exit(externalsupervisor.Run(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func TestSessionCallsAndCancelCleanup(t *testing.T) {
	client := &testACPClient{updates: make(chan acp.SessionNotification, 1)}
	stderr := make(chan string, 1)
	session := startFakeSession(t, "rpc", client, func(line string) {
		stderr <- line
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := session.Initialize(ctx, acp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	authMethod := acp.AuthMethodId("test-method")
	authResponse, err := session.Authenticate(ctx, acp.AuthenticateRequest{MethodId: authMethod})
	if err != nil {
		t.Fatal(err)
	}
	if authResponse.Meta["receivedMethodId"] != string(authMethod) {
		t.Fatalf("Authenticate() response meta = %#v, want echoed method id", authResponse.Meta)
	}
	newSession, err := session.NewSession(ctx, acp.NewSessionRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if newSession.SessionId != acp.SessionId("fake-session") {
		t.Fatalf("NewSession() id = %q", newSession.SessionId)
	}
	if _, err := session.ResumeSession(ctx, acp.ResumeSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.LoadSession(ctx, acp.LoadSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Prompt(ctx, acp.PromptRequest{}); err != nil {
		t.Fatal(err)
	}
	select {
	case update := <-client.updates:
		if update.SessionId != acp.SessionId("fake-session") {
			t.Fatalf("session update id = %q", update.SessionId)
		}
		if update.Update.CurrentModeUpdate == nil {
			t.Fatalf("session update = %#v, want current mode update", update.Update)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for client callback")
	}
	select {
	case line := <-stderr:
		if line != "fake worker stderr" {
			t.Fatalf("stderr callback = %q", line)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for stderr callback")
	}
	if _, err := session.CloseSession(ctx, acp.CloseSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := session.Cancel(ctx, acp.CancelNotification{SessionId: newSession.SessionId}); err != nil {
		t.Fatal(err)
	}
	waitForSession(t, session)
	if !session.ProcessEnded() {
		t.Fatal("ProcessEnded() = false after cancellation")
	}
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after cancellation")
	}
	if err := session.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestDrainStderrBoundsLongLinesAndKeepsDraining(t *testing.T) {
	reader, writer := io.Pipe()
	session := &Session{stderr: reader, stderrDone: make(chan struct{})}
	lines := make(chan string, 2)
	go session.drainStderr(func(line string) { lines <- line })

	if _, err := io.WriteString(writer, strings.Repeat("x", 2*maxStderrLineBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "\nnext line\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case first := <-lines:
		if len(first) != maxStderrLineBytes {
			t.Fatalf("long stderr line length = %d, want %d", len(first), maxStderrLineBytes)
		}
		if !strings.HasSuffix(first, stderrLineTruncatedText) {
			t.Fatalf("long stderr line suffix = %q, want %q", first[len(first)-len(stderrLineTruncatedText):], stderrLineTruncatedText)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for bounded stderr line")
	}
	select {
	case second := <-lines:
		if second != "next line" {
			t.Fatalf("second stderr line = %q, want %q", second, "next line")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for stderr drain to continue after long line")
	}
	select {
	case <-session.stderrDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for stderr drain completion")
	}
}

func TestContextCancellationStopsProcess(t *testing.T) {
	session := startFakeSession(t, "hang-prompt", &testACPClient{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := session.Initialize(ctx, acp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.NewSession(ctx, acp.NewSessionRequest{}); err != nil {
		t.Fatal(err)
	}
	promptCtx, cancelPrompt := context.WithCancel(ctx)
	cancelPrompt()
	if _, err := session.Prompt(promptCtx, acp.PromptRequest{}); err == nil {
		t.Fatal("Prompt() succeeded with a canceled context")
	}
	waitForSession(t, session)
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after context cancellation")
	}
}

func TestAuthenticateContextCancellationStopsProcess(t *testing.T) {
	session := startFakeSession(t, "hang-auth", &testACPClient{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := session.Initialize(ctx, acp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}

	authCtx, cancelAuth := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancelAuth()
	_, err := session.Authenticate(authCtx, acp.AuthenticateRequest{MethodId: acp.AuthMethodId("test-method")})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Authenticate() error = %v, want context deadline exceeded", err)
	}
	waitForSession(t, session)
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after authenticate context cancellation")
	}
}

func TestProtocolDisconnectStopsProcess(t *testing.T) {
	session := startFakeSession(t, "disconnect", &testACPClient{}, nil)
	waitForSession(t, session)
	if !session.ProcessEnded() {
		t.Fatal("ProcessEnded() = false after protocol disconnect")
	}
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after protocol disconnect")
	}
}

func TestProcessExit(t *testing.T) {
	session := startFakeSession(t, "exit", &testACPClient{}, nil)
	waitForSession(t, session)
	if !session.ProcessEnded() {
		t.Fatal("ProcessEnded() = false after process exit")
	}
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after process exit")
	}
}

func TestProcessEndedRequiresGroupCleanupProof(t *testing.T) {
	session := startFakeSession(t, "exit", &testACPClient{}, nil)
	waitForSession(t, session)
	if !session.supervisor.Report().Reported {
		t.Fatal("supervisor did not report the worker leader exit")
	}

	session.groupGone = func() bool { return false }
	if session.TerminationProven() {
		t.Fatal("TerminationProven() = true without group cleanup proof")
	}
	if session.ProcessEnded() {
		t.Fatal("ProcessEnded() = true after leader exit without group cleanup proof")
	}
}

func TestForceCleanup(t *testing.T) {
	session := startFakeSession(t, "rpc", &testACPClient{}, nil)
	if err := session.ForceCleanup(); err != nil {
		t.Fatal(err)
	}
	if !session.TerminationProven() {
		t.Fatal("TerminationProven() = false after force cleanup")
	}
}

func TestStartFailureReportsSupervisorCleanup(t *testing.T) {
	client := &testACPClient{}
	_, err := Start(Config{
		Command:    filepath.Join(t.TempDir(), "missing-worker"),
		ReceiptDir: t.TempDir(),
		Client:     client,
	})
	if err == nil {
		t.Fatal("Start() succeeded with a missing command")
	}
	if proven, known := externalsupervisor.StartCleanupProven(err); !known || !proven {
		t.Fatalf("StartCleanupProven() = (%v, %v), want (true, true): %v", proven, known, err)
	}
}

type testACPClient struct {
	acp.Client
	updates chan acp.SessionNotification
}

func (c *testACPClient) SessionUpdate(_ context.Context, update acp.SessionNotification) error {
	if c.updates != nil {
		c.updates <- update
	}
	return nil
}

func startFakeSession(t *testing.T, mode string, client acp.Client, onStderr func(string)) *Session {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	command := filepath.Join(dir, "fake-agent")
	script := "#!/bin/sh\nexec \"$" + fakeAgentBinaryEnv + "\" -test.run=^TestFakeACPAgent$\n"
	if writeErr := os.WriteFile(command, []byte(script), 0o700); writeErr != nil {
		t.Fatal(writeErr)
	}

	session, err := Start(Config{
		Command: command,
		Args:    []string{"--agent", "sample-agent", "--sandbox", "--disable-telemetry"},
		Env: []string{
			fakeAgentBinaryEnv + "=" + binary,
			fakeAgentModeEnv + "=" + mode,
		},
		Dir:      dir,
		Client:   client,
		OnStderr: onStderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := session.Stop(); err != nil && !session.TerminationProven() {
			t.Errorf("Stop() during test cleanup: %v", err)
		}
		select {
		case <-session.Done():
		case <-ctx.Done():
			t.Error("timed out waiting for session cleanup")
		}
	})
	return session
}

func waitForSession(t *testing.T, session *Session) {
	t.Helper()
	select {
	case <-session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for session completion")
	}
}

func TestFakeACPAgent(t *testing.T) {
	mode := os.Getenv(fakeAgentModeEnv)
	if mode == "" {
		return
	}
	if mode == "disconnect" {
		_ = os.Stdout.Close()
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if mode == "exit" {
		os.Exit(0)
	}
	if mode == "hang-prompt" {
		fmt.Fprintln(os.Stderr, "fake worker stderr")
		fakeAgentLoop(true)
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, "fake worker stderr")
	fakeAgentLoop(false)
	os.Exit(0)
}

func fakeAgentLoop(hangPrompt bool) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		switch request.Method {
		case "initialize":
			writeFakeAgentResponse(request.ID, map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{},
			})
		case "authenticate":
			if os.Getenv(fakeAgentModeEnv) == "hang-auth" {
				continue
			}
			var params struct {
				MethodID string `json:"methodId"`
			}
			if err := json.Unmarshal(request.Params, &params); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			writeFakeAgentResponse(request.ID, map[string]any{
				"_meta": map[string]string{"receivedMethodId": params.MethodID},
			})
		case "session/new":
			writeFakeAgentResponse(request.ID, map[string]any{"sessionId": "fake-session"})
		case "session/resume", "session/load":
			writeFakeAgentResponse(request.ID, map[string]any{})
		case "session/prompt":
			if hangPrompt {
				continue
			}
			writeFakeAgentNotification("session/update", map[string]any{
				"sessionId": "fake-session",
				"update": map[string]any{
					"sessionUpdate": "current_mode_update",
					"currentModeId": "ask",
				},
			})
			writeFakeAgentResponse(request.ID, map[string]any{"stopReason": "end_turn"})
		case "session/close":
			writeFakeAgentResponse(request.ID, map[string]any{})
		case "session/cancel", "$/cancel_request":
		default:
			if request.ID != nil {
				writeFakeAgentResponse(request.ID, map[string]any{})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func writeFakeAgentResponse(id json.RawMessage, result any) {
	writeFakeAgentMessage(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeFakeAgentNotification(method string, params any) {
	writeFakeAgentMessage(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func writeFakeAgentMessage(message any) {
	if err := json.NewEncoder(os.Stdout).Encode(message); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func TestStartCommandRejectsInvalidArgumentsBeforeSpawn(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	command := filepath.Join(t.TempDir(), "worker")
	script := "#!/bin/sh\ntouch " + shellQuote(marker) + "\n"
	if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Start(Config{
		Command: command,
		Args:    []string{""},
		Client:  &testACPClient{},
	})
	if err == nil {
		t.Fatal("Start() accepted an empty launch argument")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker started before rejecting launch args: stat error = %v", err)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
