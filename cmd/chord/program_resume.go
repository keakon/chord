package main

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/tui"
)

var capturedProgramResumeToken string

func captureProgramResumeToken() {
	capturedProgramResumeToken = tui.CaptureProgramResumeToken()
}

// newProgramResumeReporter returns nil unless the terminal supplied a token,
// `chord` on PATH is this executable, and the resume arguments can reproduce
// the current configuration.
//
// --skip-project-config is carried because resuming without it could apply a
// project configuration the user chose to ignore. The flag variable is only
// ever set from the command line. --yolo and --trust-project-config are never
// carried: a resume the user did not type must not gain those permissions.
func newProgramResumeReporter(ac *AppContext) *tui.ProgramResumeReporter {
	if capturedProgramResumeToken == "" || ac == nil || ac.ProjectLocator == nil || !chordCommandOnPath() {
		return nil
	}
	configArgs, ok := programResumeCommand(ac, flagSkipProjectConfig)
	if !ok {
		return nil
	}
	return tui.NewProgramResumeReporter(capturedProgramResumeToken, ac.ProjectLocator.ProjectSessionsDir, []string{"chord", "resume"}, configArgs)
}

func programResumeCommand(ac *AppContext, skipProjectConfig bool) ([]string, bool) {
	if ac == nil || ac.PathLocator == nil {
		return nil, false
	}

	var args []string
	paths := []struct {
		name  string
		value string
	}{
		{"config-home", ac.PathLocator.ConfigHome},
		{"state-dir", ac.PathLocator.StateDir},
		{"sessions-dir", ac.PathLocator.SessionsRoot},
		{"cache-dir", ac.PathLocator.CacheDir},
		{"logs-dir", ac.PathLocator.LogsDir},
	}
	for _, path := range paths {
		if path.value == "" || !filepath.IsAbs(path.value) {
			return nil, false
		}
		args = append(args, "--"+path.name, path.value)
	}
	if apiBase := strings.TrimSpace(flagAPIBase); apiBase != "" {
		if !safeProgramResumeAPIBase(apiBase) {
			return nil, false
		}
		args = append(args, "--api-base", apiBase)
	}
	if skipProjectConfig {
		args = append(args, "--skip-project-config")
	}
	return args, true
}

func safeProgramResumeAPIBase(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	return true
}

func chordCommandOnPath() bool {
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	pathCommand, err := exec.LookPath("chord")
	if err != nil {
		return false
	}
	executableInfo, err := os.Stat(executable)
	if err != nil {
		return false
	}
	pathInfo, err := os.Stat(pathCommand)
	return err == nil && os.SameFile(executableInfo, pathInfo)
}
