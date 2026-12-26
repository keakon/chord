package tui

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/identity"
)

const (
	osc7577MaxBytes = 2048
	osc7577MaxArgs  = 64
)

// ProgramResumeReporter registers the current session with an OSC 7577
// terminal. It reports only sessions that `chord resume` can reopen, and it
// clears its record when the current session stops being resumable, for
// example after /new. It is used only from the Bubble Tea update loop.
type ProgramResumeReporter struct {
	token       string
	sessionsDir string
	argvPrefix  []string
	argvSuffix  []string
	// reported identifies the session ID and cwd of the record this process
	// last registered; empty when it has no record.
	reported string
}

// NewProgramResumeReporter returns nil when token is not a valid OSC 7577
// token. sessionsDir is the project sessions directory that `chord resume`
// searches.
func NewProgramResumeReporter(token, sessionsDir string, argvPrefix, argvSuffix []string) *ProgramResumeReporter {
	if !validOSC7577Token(token) || !filepath.IsAbs(sessionsDir) {
		return nil
	}
	return &ProgramResumeReporter{
		token:       token,
		sessionsDir: sessionsDir,
		argvPrefix:  append([]string(nil), argvPrefix...),
		argvSuffix:  append([]string(nil), argvSuffix...),
	}
}

// Sync registers sessionID in cwd once the session is persisted, and clears a
// previous record when the current session cannot be resumed. A record that
// already matches is not sent again.
func (r *ProgramResumeReporter) Sync(pid int, sessionID, cwd string) tea.Cmd {
	if r == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !r.sessionResumable(sessionID) || !sessionWorkDirAvailable(cwd) {
		return r.clearRecord(pid)
	}
	key := sessionID + "\x00" + cwd
	if key == r.reported {
		return nil
	}
	argv := append([]string(nil), r.argvPrefix...)
	argv = append(argv, sessionID)
	argv = append(argv, r.argvSuffix...)
	sequence, err := osc7577Report(r.token, pid, time.Now(), argv, cwd)
	if err != nil {
		return r.clearRecord(pid)
	}
	r.reported = key
	return tea.Raw(sequence)
}

// Clear removes this process's record. Call it only when the user ends Chord;
// signal and terminal-loss exits must keep the record for the terminal.
func (r *ProgramResumeReporter) Clear(pid int) tea.Cmd {
	if r == nil {
		return nil
	}
	r.reported = ""
	sequence, err := osc7577Clear(r.token, pid, time.Now())
	if err != nil {
		return nil
	}
	return tea.Raw(sequence)
}

func (r *ProgramResumeReporter) clearRecord(pid int) tea.Cmd {
	if r.reported == "" {
		return nil
	}
	return r.Clear(pid)
}

// sessionWorkDirAvailable reports whether the recorded cwd still exists as a
// directory. Terminals that resume into cwd reject records whose directory is gone.
func sessionWorkDirAvailable(cwd string) bool {
	info, err := os.Stat(cwd)
	return err == nil && info.IsDir()
}

// sessionResumable mirrors the check `chord resume` applies: the session's
// main log exists and is not empty.
func (r *ProgramResumeReporter) sessionResumable(sessionID string) bool {
	if sessionID == "." || sessionID == ".." || filepath.Base(sessionID) != sessionID {
		return false
	}
	info, err := os.Stat(filepath.Join(r.sessionsDir, sessionID, identity.MainSessionLogFilename))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (m *Model) syncProgramResume() tea.Cmd {
	if m == nil || m.programResumeReporter == nil {
		return nil
	}
	return m.programResumeReporter.Sync(m.programResumePID, m.currentSessionID(), m.workingDir)
}

func (m *Model) quitProgramResume() tea.Cmd {
	if m == nil || m.programResumeReporter == nil {
		return tea.Quit
	}
	if clear := m.programResumeReporter.Clear(m.programResumePID); clear != nil {
		return tea.Sequence(clear, tea.Quit)
	}
	return tea.Quit
}

func validOSC7577Token(token string) bool {
	if len(token) < 22 || len(token) > 64 {
		return false
	}
	for _, c := range token {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func osc7577Report(token string, pid int, now time.Time, argv []string, cwd string) (string, error) {
	if !validOSC7577Token(token) {
		return "", fmt.Errorf("invalid OSC 7577 token")
	}
	if pid <= 0 || now.Unix() <= 0 {
		return "", fmt.Errorf("invalid OSC 7577 process identity or timestamp")
	}
	if len(argv) == 0 || len(argv) > osc7577MaxArgs {
		return "", fmt.Errorf("OSC 7577 argv must contain 1 to %d elements", osc7577MaxArgs)
	}
	if !validOSC7577Text(cwd) || !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("OSC 7577 cwd must be an absolute UTF-8 path without control characters")
	}
	if !validOSC7577Text(argv[0]) || !validOSC7577Program(argv[0]) {
		return "", fmt.Errorf("OSC 7577 argv[0] must be a bare command name or absolute path")
	}
	encodedArgs := make([]string, len(argv))
	for i, arg := range argv {
		if !validOSC7577Text(arg) || (i > 0 && strings.ContainsRune(arg, 0)) {
			return "", fmt.Errorf("OSC 7577 argv element %d contains invalid text", i)
		}
		encodedArgs[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	body := "pid=" + strconv.Itoa(pid) +
		":time=" + strconv.FormatInt(now.Unix(), 10) +
		":argv=" + strings.Join(encodedArgs, ",") +
		":cwd=" + base64.StdEncoding.EncodeToString([]byte(cwd))
	return osc7577SignedSequence(body, token)
}

func osc7577Clear(token string, pid int, now time.Time) (string, error) {
	if !validOSC7577Token(token) {
		return "", fmt.Errorf("invalid OSC 7577 token")
	}
	if pid <= 0 || now.Unix() <= 0 {
		return "", fmt.Errorf("invalid OSC 7577 process identity or timestamp")
	}
	body := "pid=" + strconv.Itoa(pid) +
		":time=" + strconv.FormatInt(now.Unix(), 10) +
		":clear=1"
	return osc7577SignedSequence(body, token)
}

func osc7577SignedSequence(body, token string) (string, error) {
	digest := sha256.Sum256([]byte(body + ":" + token))
	sequence := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(digest[:]) + "\x1b\\"
	if len(sequence) > osc7577MaxBytes {
		return "", fmt.Errorf("OSC 7577 report exceeds %d bytes", osc7577MaxBytes)
	}
	return sequence, nil
}

func validOSC7577Program(program string) bool {
	if program == "" {
		return false
	}
	if filepath.IsAbs(program) {
		return true
	}
	return !strings.HasPrefix(program, "-") && !strings.ContainsAny(program, `/\:`)
}

func CaptureProgramResumeToken() string {
	token := os.Getenv(identity.OSC7577TokenEnv)
	_ = os.Unsetenv(identity.OSC7577TokenEnv)
	return token
}

func validOSC7577Text(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x1f || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}
