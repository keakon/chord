//go:build unix

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/keakon/chord/internal/externalsupervisor"
)

type resolveResult struct {
	base            string
	identity        string
	sig             os.Signal
	cleanupProven   bool
	incompleteProof bool
}

func resolveTempDir(resolverPath, executable string, signals <-chan os.Signal, grace time.Duration, stderr *os.File) (resolveResult, error) {
	select {
	case sig := <-signals:
		return resolveResult{sig: sig, cleanupProven: true}, nil
	default:
	}
	cmd := exec.Command(resolverPath, "--runner", executable)
	raw, sig, runErr, cleanupErr := runTempHelper(cmd, signals, 0, grace, stderr)
	base, proof, framed := parseResolverOutput(raw)
	res := resolveResult{base: base, sig: sig, cleanupProven: cleanupErr == nil}
	if cleanupErr != nil {
		return res, cleanupErr
	}
	res.identity = proof
	// A path alone is a valid resolver result, but not ownership proof if the
	// resolver was stopped before it finished writing.
	res.incompleteProof = proof == "" && (framed || (runErr != nil && base != ""))
	if res.incompleteProof {
		return res, errors.New("private disk ownership proof is incomplete")
	}
	if sig != nil {
		return res, nil
	}
	return res, runErr
}

func parseResolverOutput(raw string) (base, proof string, framed bool) {
	path, identity, framed := strings.Cut(raw, "\x00")
	base = strings.TrimSuffix(path, "\n")
	if !framed || base == "" || strings.ContainsAny(path, "\r\n") {
		return base, "", framed
	}
	proof, ended := strings.CutSuffix(identity, "\n")
	if !ended || strings.ContainsRune(proof, '\x00') || strings.Count(proof, "\n") != 3 {
		return base, "", true
	}
	for line := range strings.SplitSeq(proof, "\n") {
		if strings.TrimSpace(line) == "" {
			return base, "", true
		}
	}
	return base, proof, true
}

func releaseOwnedTempDir(resolverPath, base, identity string, signals <-chan os.Signal, timeout, grace time.Duration, stderr *os.File) (os.Signal, error) {
	cmd := exec.Command(resolverPath, "--release-owned", base, identity)
	_, sig, runErr, cleanupErr := runTempHelper(cmd, signals, timeout, grace, stderr)
	if sig != nil {
		runErr = fmt.Errorf("interrupted by %s", sig)
	}
	return sig, errors.Join(runErr, cleanupErr)
}

// runTempHelper witnesses both output streams independently of exec.Cmd.Wait:
// a descendant outside the group can keep a pipe open after the leader exits.
func runTempHelper(cmd *exec.Cmd, signals <-chan os.Signal, timeout, grace time.Duration, stderr *os.File) (string, os.Signal, error, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", nil, err, nil
	}
	defer reader.Close()
	errReader, errWriter, err := os.Pipe()
	if err != nil {
		_ = writer.Close()
		return "", nil, err, nil
	}
	defer errReader.Close()
	cmd.Stdout = writer
	cmd.Stderr = errWriter
	externalsupervisor.ConfigureProcessGroup(cmd)
	err = cmd.Start()
	_ = writer.Close()
	_ = errWriter.Close()
	if err != nil {
		return "", nil, err, nil
	}
	pid, pgid, token, cleanupErr := externalsupervisor.ProcessIdentity(cmd)
	if cleanupErr != nil {
		// We still own the unreaped child, but cannot signal an unbound group.
		_ = cmd.Process.Kill()
	}
	type output struct {
		text []byte
		err  error
	}
	readDone := make(chan output, 1)
	go func() {
		text, err := io.ReadAll(reader)
		readDone <- output{text: text, err: err}
	}()
	diagnostics := io.Writer(io.Discard)
	if stderr != nil {
		diagnostics = stderr
	}
	stderrDone := make(chan error, 1)
	go copyOutput(diagnostics, errReader, stderrDone)
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	var out output
	var sig os.Signal
	var waitErr, stderrErr, timeoutErr error
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
wait:
	for cleanupErr == nil && (waitDone != nil || readDone != nil || stderrDone != nil) {
		select {
		case waitErr = <-waitDone:
			waitDone = nil
		case out = <-readDone:
			readDone = nil
		case stderrErr = <-stderrDone:
			stderrDone = nil
		case sig = <-signals:
			break wait
		case <-deadline:
			if timeout > 0 {
				timeoutErr = fmt.Errorf("timed out after %s", timeout)
			} else if waitDone != nil {
				timeoutErr = errors.New("resolver did not exit after closing stdout")
			}
			break wait
		}
		if deadline == nil && (waitDone == nil || readDone == nil) {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			deadline = timer.C
		}
	}
	if cleanupErr == nil {
		_, cleanupErr = externalsupervisor.TerminateGroup(pid, pgid, token, grace)
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
drain:
	for waitDone != nil || readDone != nil || stderrDone != nil {
		select {
		case waitErr = <-waitDone:
			waitDone = nil
		case out = <-readDone:
			readDone = nil
		case stderrErr = <-stderrDone:
			stderrDone = nil
		case <-timer.C:
			break drain
		}
	}
	if waitDone != nil {
		cleanupErr = errors.Join(cleanupErr, errors.New("temporary directory helper was not reaped"))
	}
	if readDone != nil {
		// Closing the pipe unblocks ReadAll and preserves any partial path,
		// but it is not evidence that the helper's writers closed.
		_ = reader.Close()
		out = <-readDone
		cleanupErr = errors.Join(cleanupErr, errors.New("stdout did not reach EOF"))
	}
	if stderrDone != nil {
		cleanupErr = errors.Join(cleanupErr, errors.New("stderr did not reach EOF"))
	}
	if out.err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("read stdout: %w", out.err))
	}
	if stderrErr != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("forward stderr: %w", stderrErr))
	}
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("process group %d cleanup is unproven: %w", pid, cleanupErr)
	}
	if timeoutErr != nil {
		waitErr = timeoutErr
	}
	return string(out.text), sig, waitErr, cleanupErr
}
