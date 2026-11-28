package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/takeover"
	"github.com/keakon/chord/internal/tools"
)

const takeoverProcessHelperEnv = "CHORD_TAKEOVER_TEST_PROCESS"
const takeoverProcessWorkspaceEnv = "CHORD_TAKEOVER_TEST_WORKSPACE"
const takeoverProcessToolsEnv = "CHORD_TAKEOVER_TEST_TOOLS"
const takeoverProcessDeadlineMode = "deadline"
const takeoverProcessDeadlineCall = "sample-deadline"
const takeoverProcessToolStarted = "tool-started"
const takeoverProcessArmDeadline = "arm-tool-deadline"

type takeoverProcessDeadlineTool struct{ tools.ReadTool }

func (t takeoverProcessDeadlineTool) WithBaseDir(string) tools.Tool { return t }

func (t takeoverProcessDeadlineTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	if err := os.WriteFile(filepath.Join(t.BaseDir, takeoverProcessToolStarted), nil, 0600); err != nil {
		return "", err
	}
	wait, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(t.BaseDir, takeoverProcessArmDeadline)); err == nil {
			break
		}
		select {
		case <-wait.Done():
			return "", fmt.Errorf("wait to arm tool deadline: %w", wait.Err())
		case <-ticker.C:
		}
	}
	toolCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	<-toolCtx.Done()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("parent context interrupted tool: %w", err)
	}
	return "", fmt.Errorf("sample tool deadline: %w", toolCtx.Err())
}

func takeoverSampleAttachment(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

type takeoverProcessProvider struct {
	noopProvider
	workspace string
	target    bool
	started   chan struct{}
	calls     atomic.Int64
}

func (p *takeoverProcessProvider) CompleteStream(ctx context.Context, _, _, _ string, msgs []message.Message, _ []message.ToolDefinition, _ int, _ llm.RequestTuning, callback llm.StreamCallback) (*message.Response, error) {
	count := p.calls.Add(1)
	name := "source-calls"
	if p.target {
		name = "target-calls"
	}
	if err := os.WriteFile(filepath.Join(p.workspace, name), fmt.Appendf(nil, "%d", count), 0600); err != nil {
		return nil, err
	}
	if !p.target && count == 1 {
		close(p.started)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(filepath.Join(p.workspace, "release-request")); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
			}
		}
	}
	if p.target {
		data, err := jsonx.Marshal(msgs)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(p.workspace, "target-request.json")
		if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
			return nil, err
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			return nil, err
		}
	}
	if callback != nil {
		callback(message.StreamDelta{Type: message.StreamDeltaText, Text: "Saved response."})
	}
	if !p.target && os.Getenv(takeoverProcessToolsEnv) == takeoverProcessDeadlineMode {
		return &message.Response{Content: "Saved response.", StopReason: "tool_use", ToolCalls: []message.ToolCall{
			{ID: takeoverProcessDeadlineCall, Name: tools.NameRead, Args: json.RawMessage(`{"path":"first.txt"}`)},
		}}, nil
	}
	if !p.target && os.Getenv(takeoverProcessToolsEnv) == "1" {
		return &message.Response{Content: "Saved response.", StopReason: "tool_use", ToolCalls: []message.ToolCall{
			{ID: "sample-first", Name: tools.NameRead, Args: json.RawMessage(`{"path":"first.txt"}`)},
			{ID: "sample-second", Name: tools.NameRead, Args: json.RawMessage(`{"path":"second.txt"}`)},
		}}, nil
	}
	return &message.Response{Content: "Saved response.", StopReason: "stop"}, nil
}

func takeoverProcessApp(t *testing.T, workspace string, target bool) (*AppContext, *takeoverProcessProvider) {
	t.Helper()
	loc, err := locateTakeover(context.Background(), workspace, "sample-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.sessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := recovery.AcquireSessionLock(loc.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	provider := &takeoverProcessProvider{workspace: workspace, target: target, started: make(chan struct{})}
	cfg := llm.NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeMessages, Models: map[string]config.ModelConfig{"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}, Modalities: &config.ModelModalities{Input: []string{"text", "image"}}}}}, []string{"test-key"})
	client := llm.NewClient(cfg, provider, "test-model", 1024, "")
	manager := ctxmgr.NewManager(8192, 0)
	registry := tools.NewRegistry()
	main := agent.NewMainAgent(ctx, client, manager, registry, &hook.NoopEngine{}, loc.sessionDir, "test-model", workspace, workspace, &config.Config{}, nil, mcp.ClientInfo{Name: "sample", Version: "test"})
	main.SetSessionLock(lock)
	main.InvalidateDirectoryInstructions()
	main.MarkSkillsReady()
	main.SetPendingMCPDiscovery(nil, "")
	if mode := os.Getenv(takeoverProcessToolsEnv); !target && mode != "" {
		read := tools.ReadTool{BaseDir: workspace}
		if mode == takeoverProcessDeadlineMode {
			registry.Register(takeoverProcessDeadlineTool{read})
		} else {
			registry.Register(read)
		}
		if err := main.AddOverlayRule(permission.Rule{Permission: tools.NameRead, Pattern: "*", Action: permission.ActionAllow}, permission.ScopeSession); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"first", "second"} {
			if err := os.WriteFile(filepath.Join(workspace, name+".txt"), []byte(name+" tool result"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if target {
		snapshot, err := recovery.NewRecoveryManager(loc.sessionDir).Recover()
		if err != nil {
			t.Fatal(err)
		}
		flagTakeoverExpectedIdentity = recovery.TakeoverCheckpointIdentity{TransferIdentity: snapshot.Pause.Identity, CheckpointID: snapshot.Pause.CheckpointID}
		if err := main.RestoreTakeoverAtStartup(flagTakeoverExpectedIdentity); err != nil {
			t.Fatal(err)
		}
	}
	ac := &AppContext{Ctx: ctx, Cancel: cancel, MainAgent: main, SessionLock: lock, SessionDir: loc.sessionDir, ContentRoot: workspace, WorkDir: workspace, Cfg: &config.Config{}, GlobalCfg: &config.Config{}, Registry: registry, LLMClient: client, CtxMgr: manager, PathLocator: &config.PathLocator{StateDir: loc.stateDir}, ProjectLocator: &config.ProjectLocator{CanonicalRoot: loc.workspace, ProjectSessionsDir: filepath.Dir(loc.sessionDir)}}
	return ac, provider
}

func runTakeoverProcessHelper(t *testing.T, mode string) {
	workspace := os.Getenv(takeoverProcessWorkspaceEnv)
	target := strings.HasPrefix(mode, "target-")
	kind := strings.TrimPrefix(strings.TrimPrefix(mode, "target-"), "source-")
	ac, provider := takeoverProcessApp(t, workspace, target)
	seedInput := func() {
		select {
		case <-provider.started:
		case <-ac.Ctx.Done():
			return
		case <-time.After(10 * time.Second):
			t.Error("source provider did not start")
			return
		}
		parts := []message.ContentPart{{Type: message.ContentPartText, Text: "Queued request."}}
		if kind == takeover.OwnerTUI {
			path := filepath.Join(workspace, "temporary.png")
			if err := os.WriteFile(path, takeoverSampleAttachment(t), 0600); err != nil {
				t.Error(err)
				return
			}
			parts = append(parts, message.ContentPart{Type: message.ContentPartImage, MimeType: "image/png", ImagePath: path})
		}
		if !ac.MainAgent.SubmitUserInput(agent.SubmitInput{OperationID: "sample-submit", DraftID: "sample-draft", Target: ac.MainAgent.InputDeliveryTarget(), DeliveryPolicy: recovery.InputDeliveryNextRequest, Parts: parts}) {
			t.Error("pending input rejected")
			return
		}
		if err := os.WriteFile(filepath.Join(workspace, "queued-input"), []byte("ready"), 0600); err != nil {
			t.Error(err)
		}
	}
	if !target {
		go seedInput()
	}
	if kind == takeover.OwnerGateway {
		flagGatewayManaged = true
		flagGatewayInstance = "binding-sample"
		if target {
			flagGatewayTransferID = "transfer-sample"
			flagGatewayCheckpointID = flagTakeoverExpectedIdentity.CheckpointID
		}
		err := runHeadlessWithDeps(headlessRunDeps{initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil }, createRuntime: func(ac *AppContext) (headlessRuntime, error) {
			go ac.MainAgent.Run(ac.Ctx)
			return runtimeHeadlessAdapter{rt: &Runtime{Agent: ac.MainAgent}}, nil
		}, stdin: os.Stdin, stdout: os.Stdout})
		if cliExitCode(err) == takeoverExitCode {
			os.Exit(takeoverExitCode)
		}
		if err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	go ac.MainAgent.Run(ac.Ctx)
	var endpoint *runtimeTakeover
	if !target {
		var err error
		endpoint, err = startRuntimeTakeover(ac, takeover.OwnerTUI)
		if err != nil {
			t.Fatal(err)
		}
		ac.MainAgent.SendUserMessage("Start the request.")
	}
	sessionTarget := ac.MainAgent.InputDeliveryTarget()
	if err := jsonx.Encode(os.Stdout, headlessEnvelope{Type: "ready", Payload: map[string]any{"session_id": "sample-session", "runtime_id": sessionTarget.RuntimeID, "session_epoch": sessionTarget.SessionEpoch}}); err != nil {
		t.Fatal(err)
	}
	if target {
		scanner := bufio.NewScanner(os.Stdin)
		if !scanner.Scan() {
			t.Fatal("missing TUI takeover activation")
		}
		var activation recovery.TakeoverActivation
		if err := json.Unmarshal(scanner.Bytes(), &activation); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(ac.Ctx, 5*time.Second)
		defer cancel()
		if err := ac.MainAgent.ConfirmSessionTakeover(ctx, activation); err != nil {
			t.Fatal(err)
		}
		if err := jsonx.Encode(os.Stdout, headlessEnvelope{Type: headlessTransferConfirmed, Payload: transferConfirmedAck{TakeoverActivation: activation}}); err != nil {
			t.Fatal(err)
		}
	}
	for event := range ac.MainAgent.Events() {
		if e, ok := event.(agent.ErrorEvent); ok {
			t.Fatal(e.Err)
		}
		if e, ok := event.(agent.SessionTransferEvent); ok && e.Status.State == recovery.SessionPauseSaved {
			if err := ac.MainAgent.ReleasePausedSession(e.Status.TransferID); err != nil {
				t.Fatal(err)
			}
			endpoint.close()
			ac.Close()
			os.Exit(takeoverExitCode)
		}
		if _, ok := event.(agent.AssistantMessageEvent); ok && target {
			if err := jsonx.Encode(os.Stdout, headlessEnvelope{Type: "completed", Payload: map[string]any{"calls": provider.calls.Load()}}); err != nil {
				t.Fatal(err)
			}
			ac.Close()
			os.Exit(0)
		}
	}
	t.Fatal("helper ended without transfer")
}

type takeoverChild struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   <-chan []byte
	scanErr chan error
	stderr  bytes.Buffer
}

func startTakeoverChild(t *testing.T, ctx context.Context, workspace, mode string) *takeoverChild {
	t.Helper()
	child := &takeoverChild{cmd: exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTakeoverProcessRoundTrip$", "-test.timeout=45s"), scanErr: make(chan error, 1)}
	child.cmd.Env = append(os.Environ(), takeoverProcessHelperEnv+"="+mode, takeoverProcessWorkspaceEnv+"="+workspace)
	var err error
	child.stdin, err = child.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.cmd.Stderr = &child.stderr
	lines := make(chan []byte, 256)
	child.lines = lines
	if err := child.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- append([]byte(nil), scanner.Bytes()...)
		}
		if err := scanner.Err(); err != nil {
			child.scanErr <- err
		}
	}()
	t.Cleanup(func() {
		_ = child.stdin.Close()
		if child.cmd.ProcessState == nil {
			_ = child.cmd.Process.Kill()
			_ = child.cmd.Wait()
		}
	})
	return child
}

func (c *takeoverChild) waitEnvelope(t *testing.T, ctx context.Context, want string) headlessEnvelope {
	t.Helper()
	for {
		select {
		case data, ok := <-c.lines:
			if !ok {
				select {
				case err := <-c.scanErr:
					t.Fatalf("read child output: %v", err)
				default:
				}
				t.Fatalf("child output ended awaiting %s: %s", want, c.stderr.String())
			}
			var env headlessEnvelope
			if err := json.Unmarshal(data, &env); err != nil {
				var output strings.Builder
				output.Write(data)
				for rest := range c.lines {
					output.WriteByte('\n')
					output.Write(rest)
				}
				t.Fatalf("non-JSON child stdout %q: %v", output.String(), err)
			}
			if env.Type == want {
				return env
			}
		case <-ctx.Done():
			t.Fatalf("timeout awaiting %s: %s", want, c.stderr.String())
		}
	}
}

func waitTakeoverMarker(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			entries, _ := os.ReadDir(filepath.Dir(path))
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			t.Fatalf("timeout awaiting %s; workspace files=%v", filepath.Base(path), names)
		}
	}
}

func setupTakeoverProcessTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("local session takeover requires macOS or Linux")
	}
	withTestStateDir(t)
	configText := "providers:\n  sample:\n    type: messages\n    models:\n      test-model: {}\nmodel_pools:\n  default: [sample/test-model]\n"
	if err := os.WriteFile(filepath.Join(flagConfigHome, "config.yaml"), []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	// Unix socket names have a small platform limit. Keep the endpoint root
	// short even when the Go test runner uses a deeply nested temp directory.
	endpointRoot, err := os.MkdirTemp("/tmp", "chord-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(endpointRoot) })
	flagStateDir = filepath.Join(endpointRoot, "state")
	flagSessionsDir = filepath.Join(flagStateDir, "sessions")
	t.Setenv("CHORD_STATE_DIR", flagStateDir)
	t.Setenv("CHORD_SESSIONS_DIR", flagSessionsDir)
	if err := os.MkdirAll(flagStateDir, 0700); err != nil {
		t.Fatal(err)
	}
}

func TestTakeoverProcessRoundTrip(t *testing.T) {
	if mode := os.Getenv(takeoverProcessHelperEnv); mode != "" {
		runTakeoverProcessHelper(t, mode)
		return
	}
	setupTakeoverProcessTest(t)
	t.Setenv(takeoverProcessToolsEnv, "1")
	for _, sourceKind := range []string{takeover.OwnerTUI, takeover.OwnerGateway} {
		t.Run(sourceKind, func(t *testing.T) {
			workspace, err := os.MkdirTemp("", "chord-takeover-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(workspace) })
			workspace, err = filepath.EvalSymlinks(workspace)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			source := startTakeoverChild(t, ctx, workspace, "source-"+sourceKind)
			source.waitEnvelope(t, ctx, "ready")
			if sourceKind == takeover.OwnerGateway {
				if _, err := io.WriteString(source.stdin, "{\"type\":\"send\",\"content\":\"Start the request.\",\"request_id\":\"request-sample\"}\n"); err != nil {
					t.Fatal(err)
				}
			}
			waitTakeoverMarker(t, ctx, filepath.Join(workspace, "queued-input"))
			loc, err := locateTakeover(ctx, workspace, "sample-session")
			if err != nil {
				t.Fatal(err)
			}
			targetKind := takeover.OwnerGateway
			if sourceKind == takeover.OwnerGateway {
				targetKind = takeover.OwnerTUI
			}
			result := make(chan struct {
				status recovery.SessionPauseStatus
				err    error
			}, 1)
			go func() {
				timeout := time.Duration(0)
				status, err := startTakeover(ctx, loc, "sample-session", "transfer-sample", targetKind, "binding-sample", &timeout)
				result <- struct {
					status recovery.SessionPauseStatus
					err    error
				}{status, err}
			}()
			if sourceKind == takeover.OwnerGateway {
				env := source.waitEnvelope(t, ctx, headlessTransferPreparing)
				data, _ := jsonx.Marshal(env.Payload)
				var status takeover.Status
				if err := json.Unmarshal(data, &status); err != nil {
					t.Fatal(err)
				}
				ack := transferPreparedAck{Type: headlessTransferPrepared, TransferIdentity: status.TransferIdentity, BindingInstanceID: "binding-sample", Accepted: true}
				if err := jsonx.Encode(source.stdin, ack); err != nil {
					t.Fatal(err)
				}
			}
			var status recovery.SessionPauseStatus
			select {
			case got := <-result:
				if got.err != nil {
					t.Fatal(got.err)
				}
				status = got.status
			case <-ctx.Done():
				t.Fatal("start coordinator timed out")
			}
			if status.State != recovery.SessionPauseDraining {
				t.Fatalf("accepted state=%s", status.State)
			}
			if lock, err := recovery.AcquireSessionLock(loc.sessionDir); err == nil {
				_ = lock.Release()
				t.Fatal("source released lock while its request was still running")
			}
			if data, err := os.ReadFile(filepath.Join(workspace, "source-calls")); err != nil || string(data) != "1" {
				t.Fatalf("source requests=%s err=%v", data, err)
			}
			if err := os.WriteFile(filepath.Join(workspace, "release-request"), []byte("ready"), 0600); err != nil {
				t.Fatal(err)
			}
			if sourceKind == takeover.OwnerGateway {
				source.waitEnvelope(t, ctx, headlessTransferReleased)
			}
			if err := source.cmd.Wait(); err == nil {
				t.Fatal("source did not use the transfer exit code")
			} else if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != takeoverExitCode {
				t.Fatalf("source exit=%v stderr=%s", err, source.stderr.String())
			}
			status, err = queryTakeover(ctx, loc, "sample-session", "transfer-sample")
			if err != nil || status.State != recovery.SessionPauseReleased {
				t.Fatalf("durable status=%#v err=%v", status, err)
			}
			manager := recovery.NewRecoveryManager(loc.sessionDir)
			snapshot, err := manager.Recover()
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Pause == nil || !snapshot.Pause.Paused || !snapshot.Pause.CheckpointComplete || len(snapshot.Pause.PendingInputs) != 0 || snapshot.Pause.InputDeliveryRevision == 0 || snapshot.Pause.ResumeMain == nil {
				t.Fatalf("pending checkpoint=%#v", snapshot.Pause)
			}
			transcript, err := manager.LoadMessages(identity.MainAgentID)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			outputs := map[string]int{}
			for _, msg := range transcript {
				found = found || msg.Content == "Saved response."
				if msg.Role == message.RoleTool {
					for _, name := range []string{"first", "second"} {
						if strings.Contains(msg.Content, name+" tool result") {
							outputs[name]++
						}
					}
				}
			}
			if !found || outputs["first"] != 1 || outputs["second"] != 1 {
				t.Fatalf("source did not persist the response and each tool result: response=%v results=%v", found, outputs)
			}
			if sourceKind == takeover.OwnerTUI {
				if err := os.Remove(filepath.Join(workspace, "temporary.png")); err != nil {
					t.Fatal(err)
				}
			}
			_ = manager.Close()
			target := startTakeoverChild(t, ctx, workspace, "target-"+targetKind)
			ready := target.waitEnvelope(t, ctx, "ready")
			if _, err := os.Stat(filepath.Join(workspace, "target-calls")); !os.IsNotExist(err) {
				t.Fatalf("paused target sent a model request: %v", err)
			}
			if lock, err := recovery.AcquireSessionLock(loc.sessionDir); err == nil {
				_ = lock.Release()
				t.Fatal("target did not acquire the unique session lock")
			}
			var targetIdentity struct {
				RuntimeID    string `json:"runtime_id"`
				SessionEpoch uint64 `json:"session_epoch"`
			}
			readyData, err := jsonx.Marshal(ready.Payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(readyData, &targetIdentity); err != nil || targetIdentity.RuntimeID == "" {
				t.Fatalf("invalid target identity: %s, error=%v", readyData, err)
			}
			activation := recovery.TakeoverActivation{
				TransferIdentity:   status.TransferIdentity,
				CheckpointID:       status.CheckpointID,
				TargetRuntimeID:    targetIdentity.RuntimeID,
				TargetSessionEpoch: targetIdentity.SessionEpoch,
			}
			if err := jsonx.Encode(target.stdin, struct {
				Type string `json:"type"`
				recovery.TakeoverActivation
			}{headlessTransferConfirm, activation}); err != nil {
				t.Fatal(err)
			}
			confirmed := target.waitEnvelope(t, ctx, headlessTransferConfirmed)
			ackData, err := jsonx.Marshal(confirmed.Payload)
			if err != nil {
				t.Fatal(err)
			}
			var ack transferConfirmedAck
			if err := json.Unmarshal(ackData, &ack); err != nil || ack.TakeoverActivation != activation || ack.Error != "" {
				t.Fatalf("target did not confirm activation: %s, error=%v", ackData, err)
			}
			waitTakeoverMarker(t, ctx, filepath.Join(workspace, "target-request.json"))
			data, err := os.ReadFile(filepath.Join(workspace, "target-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			var msgs []message.Message
			if err := json.Unmarshal(data, &msgs); err != nil {
				t.Fatal(err)
			}
			queued, attachments, results := 0, 0, 0
			for _, msg := range msgs {
				if msg.Content == "Queued request." {
					queued++
				}
				if msg.Role == message.RoleTool && (strings.Contains(msg.Content, "first tool result") || strings.Contains(msg.Content, "second tool result")) {
					results++
				}
				for _, part := range msg.Parts {
					if part.Type == message.ContentPartImage {
						attachments++
						payload := part.Data
						if len(payload) == 0 {
							payload, err = os.ReadFile(part.ImagePath)
						}
						if err != nil || !bytes.Equal(payload, takeoverSampleAttachment(t)) {
							t.Fatalf("restored attachment=%q err=%v", payload, err)
						}
					}
				}
			}
			if queued != 1 {
				t.Fatalf("queued input count=%d", queued)
			}
			if results != 2 {
				t.Fatalf("continued request tool results=%d, want 2", results)
			}
			if sourceKind == takeover.OwnerTUI && attachments != 1 {
				t.Fatalf("restored attachment count=%d", attachments)
			}
			if targetKind == takeover.OwnerGateway {
				target.stdin.Close()
			} else {
				target.waitEnvelope(t, ctx, "completed")
			}
			if err := target.cmd.Wait(); err != nil {
				t.Fatalf("target exit=%v stderr=%s", err, target.stderr.String())
			}
		})
	}
}

func TestTakeoverProcessObserverExpiresBeforeToolDeadline(t *testing.T) {
	setupTakeoverProcessTest(t)
	t.Setenv(takeoverProcessToolsEnv, takeoverProcessDeadlineMode)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	source := startTakeoverChild(t, ctx, workspace, "source-"+takeover.OwnerTUI)
	source.waitEnvelope(t, ctx, "ready")
	waitTakeoverMarker(t, ctx, filepath.Join(workspace, "queued-input"))
	if err := os.WriteFile(filepath.Join(workspace, "release-request"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitTakeoverMarker(t, ctx, filepath.Join(workspace, takeoverProcessToolStarted))
	loc, err := locateTakeover(ctx, workspace, "sample-session")
	if err != nil {
		t.Fatal(err)
	}
	timeout := 100 * time.Millisecond
	status, err := startTakeover(ctx, loc, "sample-session", "transfer-sample", takeover.OwnerGateway, "binding-sample", &timeout)
	if err != nil || status.State != recovery.SessionPauseDraining || !status.WaitExpired {
		t.Fatalf("observer result=%+v err=%v, want draining with wait expired", status, err)
	}
	live, err := queryTakeover(ctx, loc, status.SessionID, status.TransferID)
	if err != nil || live.State != recovery.SessionPauseDraining {
		t.Fatalf("source status after observer expired=%+v err=%v", live, err)
	}
	lock, err := recovery.AcquireExistingSessionLock(loc.sessionDir)
	if err == nil {
		_ = lock.Release()
	}
	held, ok := errors.AsType[*recovery.SessionLockedError](err)
	if !ok || held.PID != source.cmd.Process.Pid {
		t.Fatalf("source no longer holds the session lock: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, takeoverProcessArmDeadline), nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = source.cmd.Wait()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != takeoverExitCode {
		t.Fatalf("source exit=%v stderr=%s", err, source.stderr.String())
	}
	status, err = queryTakeover(ctx, loc, status.SessionID, status.TransferID)
	if err != nil || status.State != recovery.SessionPauseReleased {
		t.Fatalf("durable status=%+v err=%v", status, err)
	}
	lock, err = recovery.AcquireExistingSessionLock(loc.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	manager := recovery.NewRecoveryManager(loc.sessionDir)
	defer manager.Close()
	transcript, err := manager.LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatal(err)
	}
	results := 0
	for _, msg := range transcript {
		if msg.Role == message.RoleTool && msg.ToolCallID == takeoverProcessDeadlineCall {
			results++
			if msg.ToolStatus != message.ToolStatusError || !strings.Contains(msg.Content, "sample tool deadline: "+context.DeadlineExceeded.Error()) {
				t.Fatalf("unexpected durable tool outcome: %+v", msg)
			}
		}
	}
	if results != 1 {
		t.Fatalf("durable tool results=%d, want 1", results)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "source-calls")); err != nil || string(data) != "1" {
		t.Fatalf("source requests=%s err=%v", data, err)
	}
}
