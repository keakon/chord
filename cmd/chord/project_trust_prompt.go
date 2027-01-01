package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/keakon/chord/internal/config"
)

// promptProjectTrustAuthorization is the interactive disclosure and consent
// step for project-level configuration. It reuses the setup wizard's
// terminal handling so it can run before the TUI program owns the screen.
// There is no default consent: an empty answer re-prompts, EOF and errors
// never authorize.
func promptProjectTrustAuthorization(discovery *projectTrustDiscovery, contentRoot string) (bool, error) {
	termIO, err := openSetupTerminal(SetupWizardOptions{})
	if err != nil {
		return false, fmt.Errorf("project configuration needs authorization but no interactive terminal is available: %w", err)
	}
	defer func() {
		if termIO.closer != nil {
			_ = termIO.closer()
		}
	}()
	return promptProjectTrustOnTerminal(termIO, discovery, contentRoot)
}

func promptProjectTrustOnTerminal(termIO *setupTerminal, discovery *projectTrustDiscovery, contentRoot string) (bool, error) {
	out := termIO.out
	if out == nil {
		out = io.Discard
	}

	renderProjectTrustAuthorization(out, discovery, contentRoot)

	allowed := map[byte]struct{}{'1': {}, '2': {}}
	invalidMessage := "Enter 1 or 2."
	if !discovery.TrustOnce {
		allowed['3'] = struct{}{}
		invalidMessage = "Enter 1, 2, or 3."
	}

	for {
		// Single-key fast path on real terminals: keys submit without Enter.
		// Esc is ignored here (unlike the setup wizard).
		value, handled, err := withSingleKeyTerminal(termIO, func(reader *bufio.Reader, w io.Writer) (string, error) {
			if _, err := fmt.Fprint(w, "Choice: "); err != nil {
				return "", err
			}
			return selectChoiceBySingleKey(reader, w, "Choice: ", allowed, 0, invalidMessage, false, func(timeout time.Duration) (bool, error) {
				return waitSetupInput(termIO.in, timeout)
			})
		})
		if handled {
			if err != nil {
				if errors.Is(err, io.EOF) {
					// EOF is a cancellation, never an authorization.
					return false, nil
				}
				return false, err
			}
			switch value {
			case "1":
				return true, nil
			case "2":
				return false, nil
			case "3":
				if !discovery.TrustOnce {
					discovery.TrustOnce = true
					return true, nil
				}
				fmt.Fprintln(out, invalidMessage)
			}
		}

		// Line-based fallback: piped input, tests, and terminals without raw mode.
		line, err := promptLine(termIO, "Choice: ")
		if err != nil {
			if errors.Is(err, io.EOF) {
				// EOF is a cancellation, never an authorization.
				return false, nil
			}
			return false, err
		}
		switch strings.TrimSpace(line) {
		case "1":
			return true, nil
		case "2":
			return false, nil
		case "3":
			if !discovery.TrustOnce {
				discovery.TrustOnce = true
				return true, nil
			}
			fmt.Fprintln(out, invalidMessage)
		default:
			fmt.Fprintln(out, invalidMessage)
		}
	}
}

func renderProjectTrustAuthorization(out io.Writer, discovery *projectTrustDiscovery, contentRoot string) {
	fmt.Fprintln(out, "Project configuration changes that need your approval:")
	var files []string
	byFile := make(map[string][]projectTrustHazard)
	if discovery.Risk != nil {
		for _, hazard := range discovery.Risk.Hazards {
			if _, ok := byFile[hazard.Path]; !ok {
				files = append(files, hazard.Path)
			}
			byFile[hazard.Path] = append(byFile[hazard.Path], hazard)
		}
		if discovery.Risk.Unreadable {
			files = append(files, "")
			byFile[""] = append(byFile[""], projectTrustHazard{
				Text: "Some declarations could not be read and may hide changes",
			})
		}
	}
	for _, path := range files {
		display := "project declarations"
		if path != "" {
			display = projectTrustDisplayPath(path, contentRoot)
		}
		fmt.Fprintf(out, "  %s\n", projectTrustDisplayText(display))
		for _, hazard := range byFile[path] {
			fmt.Fprintf(out, "    - %s\n", projectTrustDisplayText(hazard.display()))
		}
	}
	fmt.Fprintln(out, "\nApply only if you trust this project's configuration.")
	if discovery.TrustOnce {
		fmt.Fprintln(out, "  1) Apply for this run only")
		fmt.Fprintln(out, "     Load these declarations now without saving an authorization.")
		fmt.Fprintln(out, "  2) Skip project configuration for this run")
		fmt.Fprintln(out, "     Use global settings only; project agents, commands, skills, and workflows will not load.")
		return
	}
	fmt.Fprintln(out, "  1) Apply and remember")
	fmt.Fprintln(out, "     Load all declarations now; ask again only for new or changed high-risk declarations.")
	fmt.Fprintln(out, "  2) Skip project configuration for this run")
	fmt.Fprintln(out, "     Use global settings only; project agents, commands, skills, and workflows will not load.")
	fmt.Fprintln(out, "  3) Apply for this run only")
	fmt.Fprintln(out, "     Load all declarations now without saving an authorization.")
}

// projectTrustStatus describes the authorization state of one project root
// for doctor output.
type projectTrustStatus struct {
	ContentRoot string
	Canonical   string
	State       string // "no project inputs", "authorized", "not authorized"
	Fingerprint string
	GrantedAt   string
	StorePath   string
	Sources     []projectTrustSource
}

// inspectProjectTrustStatus re-runs static discovery and compares the
// fingerprint against the trust store. Read-only; used by doctor config.
func inspectProjectTrustStatus(contentRoot, workDir, globalConfigPath string) (*projectTrustStatus, error) {
	globalData, readErr := os.ReadFile(globalConfigPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read global config: %w", readErr)
	}
	resolved, err := config.LoadRuntimeConfigData(globalConfigPath, globalData, "", nil)
	if err != nil {
		return nil, err
	}
	discovery, err := discoverProjectTrust(contentRoot, workDir, projectWorkflowsEnabled(resolved.Global))
	if err != nil {
		return nil, err
	}
	status := &projectTrustStatus{
		ContentRoot: contentRoot,
		Canonical:   canonicalProjectTrustRoot(contentRoot),
		Sources:     append(discovery.Sources, skillDisclosureSources(discovery.SkillEntries)...),
	}
	if discovery.Inputs.Empty() {
		status.State = "no project inputs"
		return status, nil
	}
	status.Fingerprint = shortProjectTrustFingerprint(discovery.Inputs.Fingerprint())
	storePath, hasRecord, record, err := loadProjectTrustRecord(resolved.Global, contentRoot)
	if err != nil {
		return nil, err
	}
	status.StorePath = storePath
	if hasRecord && record.Fingerprint == discovery.Inputs.Fingerprint() {
		status.State = "authorized"
		status.GrantedAt = formatProjectTrustTime(record.GrantedAtNs)
		return status, nil
	}

	// A hazard-free delta starts without an authorization record. Report that
	// accurately instead of showing a project that runs as "not authorized".
	risk, err := assessProjectTrustRisk(globalConfigPath, globalData, contentRoot, discovery)
	if err != nil {
		return nil, err
	}
	if !risk.requiresTrust() {
		status.State = "applied (low-risk, no confirmation required)"
		return status, nil
	}
	if hasRecord && !risk.Unreadable && len(risk.pendingHazards(record.ApprovedHazards)) == 0 {
		status.State = "authorized (declarations changed; high-risk changes already approved)"
		status.GrantedAt = formatProjectTrustTime(record.GrantedAtNs)
		return status, nil
	}
	if hasRecord {
		status.State = "not authorized (configuration changed since authorization)"
	} else {
		status.State = "not authorized"
	}
	return status, nil
}

func shortProjectTrustFingerprint(fingerprint string) string {
	if len(fingerprint) > 12 {
		return fingerprint[:12]
	}
	return fingerprint
}

func formatProjectTrustTime(unixNano int64) string {
	if unixNano <= 0 {
		return ""
	}
	return time.Unix(0, unixNano).Format("2006-01-02 15:04:05")
}
