package tui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
)

func TestOSC7577ReportProtocolVector(t *testing.T) {
	const token = "dummy-token-replace-me"
	now := time.Unix(1795543200, 0)
	argv := []string{"chord", "resume", "session-123"}
	cwd := "/home/example/project"
	got, err := osc7577Report(token, 74877, now, argv, cwd)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("pid=74877:time=1795543200:argv=%s,%s,%s:cwd=%s",
		base64.StdEncoding.EncodeToString([]byte(argv[0])),
		base64.StdEncoding.EncodeToString([]byte(argv[1])),
		base64.StdEncoding.EncodeToString([]byte(argv[2])),
		base64.StdEncoding.EncodeToString([]byte(cwd)))
	digest := sha256.Sum256([]byte(body + ":" + token))
	want := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(digest[:]) + "\x1b\\"
	if got != want {
		t.Fatalf("osc7577Report() = %q, want %q", got, want)
	}
}

func TestOSC7577ClearProtocolVector(t *testing.T) {
	const token = "dummy-token-replace-me"
	got, err := osc7577Clear(token, 74877, time.Unix(1795543200, 0))
	if err != nil {
		t.Fatal(err)
	}
	body := "pid=74877:time=1795543200:clear=1"
	digest := sha256.Sum256([]byte(body + ":" + token))
	want := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(digest[:]) + "\x1b\\"
	if got != want {
		t.Fatalf("osc7577Clear() = %q, want %q", got, want)
	}
}

func TestOSC7577ReportValidation(t *testing.T) {
	const token = "dummy-token-replace-me"
	now := time.Unix(1795543200, 0)
	valid := func() ([]string, string) { return []string{"chord", "resume", "session-1"}, "/tmp/project" }
	tests := []struct {
		name  string
		token string
		pid   int
		args  func() []string
		cwd   func() string
	}{
		{name: "token too short", token: "short"},
		{name: "token contains invalid byte", token: "dummy-token-replace-me!"},
		{name: "invalid pid", token: token, pid: 0},
		{name: "invalid argv count", token: token, pid: 1, args: func() []string { return nil }},
		{name: "too many argv", token: token, pid: 1, args: func() []string { return make([]string, osc7577MaxArgs+1) }},
		{name: "empty program", token: token, pid: 1, args: func() []string { return []string{""} }},
		{name: "relative program path", token: token, pid: 1, args: func() []string { return []string{"./chord"} }},
		{name: "program option", token: token, pid: 1, args: func() []string { return []string{"-chord"} }},
		{name: "argv control character", token: token, pid: 1, args: func() []string { return []string{"chord", "bad\narg"} }},
		{name: "relative cwd", token: token, pid: 1, cwd: func() string { return "project" }},
		{name: "cwd control character", token: token, pid: 1, cwd: func() string { return "/tmp/bad\npath" }},
		{name: "oversize report", token: token, pid: 1, args: func() []string { return []string{"chord", strings.Repeat("a", 4096)} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args, cwd := valid()
			if tt.args != nil {
				args = tt.args()
			}
			if tt.cwd != nil {
				cwd = tt.cwd()
			}
			if _, err := osc7577Report(tt.token, tt.pid, now, args, cwd); err == nil {
				t.Fatal("osc7577Report() succeeded, want validation error")
			}
		})
	}
}

const testProgramResumeToken = "dummy-token-replace-me"

// newTestProgramResumeSessions returns a project sessions directory holding a
// persisted log for each listed session.
func newTestProgramResumeSessions(t *testing.T, persisted ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, sid := range persisted {
		writeTestProgramResumeLog(t, dir, sid)
	}
	return dir
}

func writeTestProgramResumeLog(t *testing.T, sessionsDir, sid string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sessionsDir, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, sid, identity.MainSessionLogFilename), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func programResumeRaw(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		t.Fatal("command is nil, want an OSC 7577 sequence")
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("command message is not tea.RawMsg")
	}
	return fmt.Sprint(raw.Msg)
}

func TestProgramResumeReporterCommands(t *testing.T) {
	sessions := newTestProgramResumeSessions(t, "session-1")
	workDir := t.TempDir()
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, []string{"--skip-project-config"})
	if reporter == nil {
		t.Fatal("NewProgramResumeReporter returned nil for valid token")
	}
	if report := programResumeRaw(t, reporter.Sync(74877, "session-1", workDir)); !strings.Contains(report, "7577;pid=74877:") {
		t.Fatalf("report sequence = %q", report)
	}
	if clear := programResumeRaw(t, reporter.Clear(74877)); !strings.Contains(clear, ":clear=1:mac=") {
		t.Fatalf("clear sequence = %q", clear)
	}
	if NewProgramResumeReporter("invalid", sessions, nil, nil) != nil {
		t.Fatal("NewProgramResumeReporter accepted invalid token")
	}
	if NewProgramResumeReporter(testProgramResumeToken, "relative", nil, nil) != nil {
		t.Fatal("NewProgramResumeReporter accepted a relative sessions directory")
	}
	if NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord"}, nil).Sync(74877, "", workDir) != nil {
		t.Fatal("Sync returned a command without a session id")
	}
}

func TestProgramResumeReporterSkipsUnpersistedSessions(t *testing.T) {
	sessions := newTestProgramResumeSessions(t)
	if err := os.MkdirAll(filepath.Join(sessions, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, "empty", identity.MainSessionLogFilename), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, nil)
	workDir := t.TempDir()
	for _, sid := range []string{"missing", "empty", "..", "nested/session"} {
		if reporter.Sync(74877, sid, workDir) != nil {
			t.Fatalf("Sync(%q) reported a session that chord resume cannot open", sid)
		}
	}
}

func TestProgramResumeReporterTracksRecordLifecycle(t *testing.T) {
	sessions := newTestProgramResumeSessions(t, "session-1")
	workDir := t.TempDir()
	worktreeDir := t.TempDir()
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, nil)

	programResumeRaw(t, reporter.Sync(74877, "session-1", workDir))
	if reporter.Sync(74877, "session-1", workDir) != nil {
		t.Fatal("Sync resent an unchanged record")
	}
	if report := programResumeRaw(t, reporter.Sync(74877, "session-1", worktreeDir)); !strings.Contains(report, base64.StdEncoding.EncodeToString([]byte(worktreeDir))) {
		t.Fatalf("cwd change report = %q, want the new cwd", report)
	}

	// /new switches to a session without a log yet: the old record would
	// reopen the wrong session, so it is cleared.
	if clear := programResumeRaw(t, reporter.Sync(74877, "session-2", workDir)); !strings.Contains(clear, ":clear=1:mac=") {
		t.Fatalf("unpersisted switch = %q, want clear", clear)
	}
	if reporter.Sync(74877, "session-2", workDir) != nil {
		t.Fatal("Sync cleared again without a record")
	}

	writeTestProgramResumeLog(t, sessions, "session-2")
	if report := programResumeRaw(t, reporter.Sync(74877, "session-2", workDir)); !strings.Contains(report, base64.StdEncoding.EncodeToString([]byte("session-2"))) {
		t.Fatalf("persisted session report = %q, want session-2", report)
	}
}

func TestProgramResumeReporterDoesNotReportMissingWorkDir(t *testing.T) {
	sessions := newTestProgramResumeSessions(t, "session-1")
	baseDir := t.TempDir()
	workDir := filepath.Join(baseDir, "checkout")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, nil)

	if cmd := reporter.Sync(74877, "session-1", filepath.Join(baseDir, "absent")); cmd != nil {
		t.Fatal("Sync reported a cwd that does not exist")
	}
	programResumeRaw(t, reporter.Sync(74877, "session-1", workDir))
	if err := os.RemoveAll(workDir); err != nil {
		t.Fatal(err)
	}
	if clear := programResumeRaw(t, reporter.Sync(74877, "session-1", workDir)); !strings.Contains(clear, ":clear=1:mac=") {
		t.Fatalf("removed cwd sync = %q, want clear of the stale record", clear)
	}
	if reporter.reported != "" {
		t.Fatalf("reporter still tracks %q after clearing removed cwd", reporter.reported)
	}
}

func TestCaptureProgramResumeTokenUnsetsEnvironment(t *testing.T) {
	t.Setenv(identity.OSC7577TokenEnv, "dummy-token-replace-me")
	if got := CaptureProgramResumeToken(); got != "dummy-token-replace-me" {
		t.Fatalf("CaptureProgramResumeToken() = %q", got)
	}
	if _, ok := os.LookupEnv(identity.OSC7577TokenEnv); ok {
		t.Fatal("OSC7577_TOKEN remains in the process environment")
	}
}

func TestProgramResumeReporterUsesCurrentSessionAndWorkDir(t *testing.T) {
	backend := &sessionControlAgent{sessionSummary: &agent.SessionSummary{ID: "session-1"}}
	model := NewModelWithSize(backend, 80, 24)
	t.Cleanup(func() { _ = model.Close() })
	sessions := newTestProgramResumeSessions(t, "session-1")
	model.SetProgramResumeReporter(NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, []string{"--config-home", "/sample/config"}))
	workDir := t.TempDir()
	model.workingDir = workDir

	cmd := model.syncProgramResume()
	if cmd == nil {
		t.Fatal("syncProgramResume returned nil for a persisted session")
	}
	raw, ok := cmd().(tea.RawMsg)
	report := fmt.Sprint(raw.Msg)
	if !ok || !strings.Contains(report, base64.StdEncoding.EncodeToString([]byte("session-1"))) ||
		!strings.Contains(report, base64.StdEncoding.EncodeToString([]byte(workDir))) {
		t.Fatalf("report command = %#v, want current session and workdir", raw)
	}
	_, afterArgv, _ := strings.Cut(report, ":argv=")
	argv, _, _ := strings.Cut(afterArgv, ":cwd=")
	decoded := make([]string, 0, 4)
	for encoded := range strings.SplitSeq(argv, ",") {
		arg, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("decode argv element: %v", err)
		}
		decoded = append(decoded, string(arg))
	}
	wantArgv := []string{"chord", "resume", "session-1", "--config-home", "/sample/config"}
	if !reflect.DeepEqual(decoded, wantArgv) {
		t.Fatalf("reported argv = %#v, want %#v", decoded, wantArgv)
	}
	backend.sessionSummary = nil
	if clear := programResumeRaw(t, model.syncProgramResume()); !strings.Contains(clear, ":clear=1:mac=") {
		t.Fatalf("sync without a current session = %q, want clear of the earlier record", clear)
	}
}

func runProgramResumeExitSequence(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	msg := cmd()
	if msg == nil {
		t.Fatal("quit command returned nil")
	}
	sequence := reflect.ValueOf(msg)
	if sequence.Kind() != reflect.Slice || sequence.Len() != 2 {
		t.Fatalf("quit command message = %T, want a two-command sequence", msg)
	}
	messages := make([]tea.Msg, sequence.Len())
	for i := 0; i < sequence.Len(); i++ {
		command, ok := reflect.TypeAssert[tea.Cmd](sequence.Index(i))
		if !ok {
			t.Fatalf("sequence item %d = %T, want tea.Cmd", i, sequence.Index(i).Interface())
		}
		messages[i] = command()
	}
	return messages
}

func TestProgramResumeReporterClearRunsBeforeQuit(t *testing.T) {
	reporter := NewProgramResumeReporter(testProgramResumeToken, t.TempDir(), []string{"chord", "resume"}, nil)
	model := NewModelWithSize(nil, 80, 24)
	t.Cleanup(func() { _ = model.Close() })
	model.SetProgramResumeReporter(reporter)
	messages := runProgramResumeExitSequence(t, model.quitProgramResume())
	if _, ok := messages[0].(tea.RawMsg); !ok {
		t.Fatal("first sequence command did not produce the clear OSC")
	}
	if _, ok := messages[1].(tea.QuitMsg); !ok {
		t.Fatal("second sequence command did not quit")
	}
}

func TestProgramResumeExplicitQuitClearsBeforeQuit(t *testing.T) {
	model := NewModelWithSize(nil, 80, 24)
	t.Cleanup(func() { _ = model.Close() })
	model.mode = ModeNormal
	model.SetProgramResumeReporter(NewProgramResumeReporter(testProgramResumeToken, t.TempDir(), []string{"chord", "resume"}, nil))

	model.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'q'}))
	messages := runProgramResumeExitSequence(t, model.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'q'})))
	clearIndex, quitIndex := -1, -1
	for i, msg := range messages {
		switch msg := msg.(type) {
		case tea.RawMsg:
			if sequence, ok := msg.Msg.(string); ok && strings.Contains(sequence, ":clear=1:mac=") {
				clearIndex = i
			}
		case tea.QuitMsg:
			quitIndex = i
		}
	}
	if clearIndex < 0 || quitIndex <= clearIndex {
		t.Fatalf("explicit quit messages = %#v, want OSC clear before tea.Quit", messages)
	}
}

func TestProgramResumeReconnectSyncsUpdatedSessionAndWorkDir(t *testing.T) {
	sessions := newTestProgramResumeSessions(t, "session-2")
	workDir := t.TempDir()
	model := NewModelWithSize(nil, 80, 24)
	t.Cleanup(func() { _ = model.Close() })
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, nil)
	model.SetProgramResumeReporter(reporter)
	model.programResumePID = 74877
	model.workingDir = t.TempDir()
	backend := &sessionControlAgent{
		events:         make(chan agent.AgentEvent, 1),
		sessionSummary: &agent.SessionSummary{ID: "session-2"},
		workDir:        workDir,
	}

	_ = model.handleReconnected(reconnectedMsg{agent: backend})

	if want := "session-2\x00" + workDir; reporter.reported != want {
		t.Fatalf("reconnected resume record = %q, want %q", reporter.reported, want)
	}
}

func TestMainSessionPersistedSyncsOnlyCurrentEpoch(t *testing.T) {
	sessions := newTestProgramResumeSessions(t, "session-1")
	workDir := t.TempDir()
	backend := &sessionControlAgent{sessionSummary: &agent.SessionSummary{ID: "session-1"}}
	model := NewModelWithSize(backend, 80, 24)
	t.Cleanup(func() { _ = model.Close() })
	reporter := NewProgramResumeReporter(testProgramResumeToken, sessions, []string{"chord", "resume"}, nil)
	model.SetProgramResumeReporter(reporter)
	model.programResumePID = 74877
	model.workingDir = workDir

	model.handleAgentEvent(agentEventMsg{event: agent.SessionRestoredEvent{Epoch: 2}})
	if model.agentSessionEpoch != 2 {
		t.Fatalf("agentSessionEpoch = %d, want 2", model.agentSessionEpoch)
	}
	model.handleAgentEvent(agentEventMsg{event: agent.MainSessionPersistedEvent{Epoch: 1}})
	if reporter.reported != "" {
		t.Fatalf("stale epoch event registered %q", reporter.reported)
	}
	model.handleAgentEvent(agentEventMsg{event: agent.MainSessionPersistedEvent{Epoch: 2}})
	if want := "session-1\x00" + workDir; reporter.reported != want {
		t.Fatalf("persisted resume record = %q, want %q", reporter.reported, want)
	}

	reporter.reported = ""
	model.quitting = true
	model.handleAgentEvent(agentEventMsg{event: agent.MainSessionPersistedEvent{Epoch: 2}})
	if reporter.reported != "" {
		t.Fatalf("event after quit registered %q", reporter.reported)
	}
}
