//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/keakon/chord/internal/externalsupervisor"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case externalsupervisor.CommandName:
			os.Exit(supervise(os.Args[2:]))
		case "runner-main-fixture":
			os.Exit(runMain(os.Args[2:], ""))
		case cacheRunnerFlag:
			os.Exit(runCached(os.Args[2:]))
		case "runner-fixture":
			signals := make(chan os.Signal, 2)
			signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
			stopSIGPIPE := watchSIGPIPE()
			code, _, _ := runCommand(os.Args[2], filepath.Join(os.Args[2], "cache"), "", os.Args[3:], signals, os.Stdout, os.Stderr)
			stopSIGPIPE()
			os.Exit(code)
		case "trap-term-fixture":
			terms := make(chan os.Signal, 1)
			signal.Notify(terms, syscall.SIGTERM)
			if err := os.WriteFile(os.Args[2], []byte("ready"), 0o600); err != nil {
				os.Exit(1)
			}
			<-terms
			if err := os.WriteFile(os.Args[3], []byte("term"), 0o600); err != nil {
				os.Exit(1)
			}
			time.Sleep(20 * time.Second)
			os.Exit(0)
		case "child-fixture":
			os.Exit(childFixture(os.Args[2:]))
		case "runner-cache-fixture":
			_, use, err := cacheRunner(os.Args[2], os.Args[3], os.Args[4])
			if err != nil {
				os.Exit(1)
			}
			if err := os.WriteFile(os.Args[5], []byte("ready"), 0o600); err != nil {
				os.Exit(1)
			}
			time.Sleep(20 * time.Second)
			_ = use.Close()
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func childFixture(args []string) int {
	work := os.TempDir()
	if err := os.WriteFile(filepath.Join(work, "payload"), []byte("sample"), 0o600); err != nil {
		panic(err)
	}
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"} {
		if os.Getenv(key) != work {
			panic("temporary environment mismatch: " + key)
		}
	}
	switch args[0] {
	case "success":
		fmt.Println("sample output")
		fmt.Fprintln(os.Stderr, "sample error output")
		return 0
	case "failure":
		return 7
	case "stderr":
		code, err := strconv.Atoi(args[2])
		if err != nil {
			panic(err)
		}
		fmt.Println("sample output")
		// Keep the default SIGPIPE disposition: if the runner stops draining,
		// these writes kill the child before it marks completion.
		chunk := bytes.Repeat([]byte("e"), 32<<10)
		for range 32 {
			if n, err := os.Stderr.Write(chunk); err != nil || n != len(chunk) {
				panic("stderr write did not complete")
			}
		}
		if err := os.WriteFile(args[1], []byte("completed"), 0o600); err != nil {
			panic(err)
		}
		return code
	case "panic":
		panic("sample panic")
	case "hold":
		if err := os.WriteFile(args[1], []byte(work), 0o600); err != nil {
			panic(err)
		}
		time.Sleep(20 * time.Second)
		return 0
	case "escaped":
		if _, err := syscall.Setsid(); err != nil {
			panic(err)
		}
		if err := os.WriteFile(args[1], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			panic(err)
		}
		time.Sleep(20 * time.Second)
		return 0
	case "spawn-escaped":
		cmd := exec.Command(os.Args[0], "child-fixture", "escaped", args[1])
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(args[1]); err == nil {
				return 0
			}
			time.Sleep(time.Millisecond)
		}
		panic("escaped child did not start")
	}
	return 2
}

func TestCommandCleanup(t *testing.T) {
	for _, tc := range []struct {
		mode string
		code int
	}{
		{"success", 0},
		{"failure", 7},
		{"panic", 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			base := t.TempDir()
			cmd := runnerCommand(t, base, os.Args[0], "child-fixture", tc.mode)
			output, err := cmd.CombinedOutput()
			if got := commandCode(err); got != tc.code {
				t.Fatalf("exit = %d, want %d: %s", got, tc.code, output)
			}
			assertNoRuns(t, base)
			if tc.mode == "success" && (!bytes.Contains(output, []byte("sample output")) || !bytes.Contains(output, []byte("sample error output"))) {
				t.Fatalf("lost child output: %s", output)
			}
		})
	}
}

func TestRunMainUsesDefaultTempForBuildScratch(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "chosen-temp")
	if err := os.Mkdir(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "resolver-ran")
	resolver := `#!/bin/sh
set -eu
printf '%s\n' used > "$TEST_RESOLVER_MARKER"
printf '%s\n' /unused
`
	if err := os.WriteFile(filepath.Join(dir, tempResolver), []byte(resolver), 0o700); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "runner-main-fixture", "--default-temp", executable, "child-fixture", "success")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TMPDIR="+base, "HOME="+dir, "XDG_CACHE_HOME="+filepath.Join(dir, "cache"), "TEST_RESOLVER_MARKER="+marker)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unexpected exit: %v: %s", err, output)
	}
	want := "test-runner: TMPDIR=" + filepath.Join(base, runsDirectory, workDirectory)
	if !bytes.Contains(output, []byte(want)) {
		t.Fatalf("output %q does not report the default work root %q", output, want)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default-temp invoked the RAM temp resolver: %v", err)
	}
	assertNoRunFiles(t, base)
}

func TestManagedEnvironmentKeepsTestFastTempStable(t *testing.T) {
	base := t.TempDir()
	first, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer first.lock.Close()
	second, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer second.lock.Close()
	cache := filepath.Join(base, "cache")
	for _, key := range []string{"TMPDIR", "TMP", "TEMP", "GOTMPDIR"} {
		want := first.work
		for _, run := range []*testRun{first, second} {
			env := testEnvironment(run.work, cache)
			var got string
			for _, entry := range env {
				if value, ok := strings.CutPrefix(entry, key+"="); ok {
					got = value
					break
				}
			}
			if got != want {
				t.Fatalf("%s = %q, want stable shared work %q", key, got, want)
			}
		}
	}
}

func TestTemporaryDiskReleaseRequiresCreationAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         string
		owned        bool
		blockRun     bool
		failRelease  bool
		brokenStderr bool
		wantRelease  bool
		wantExitCode int
	}{
		{name: "inherited-looking-like-private", mode: "success"},
		{name: "created-and-cleaned", mode: "success", owned: true, wantRelease: true},
		{name: "child-failed-but-cleaned", mode: "failure", owned: true, failRelease: true, wantRelease: true, wantExitCode: 7},
		{name: "release-failure", mode: "success", owned: true, failRelease: true, wantRelease: true, wantExitCode: 1},
		{name: "broken-stderr-release-failure", mode: "failure", owned: true, failRelease: true, brokenStderr: true, wantRelease: true, wantExitCode: 7},
		{name: "workspace-unverified", mode: "success", owned: true, blockRun: true, wantExitCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "ChordTestRam-123-456")
			if err := os.Mkdir(base, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.blockRun {
				if err := os.WriteFile(filepath.Join(base, runsDirectory), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
set -eu
case "$1" in
	--runner)
		[ "$#" -eq 2 ]
		if [ -n "$TEST_IDENTITY" ]; then
			printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"
		else
			printf '%s\n' "$TEST_BASE"
		fi
		;;
	--release-owned)
		printf '%s\n' "$@" > "$TEST_RELEASE_LOG"
		for run in "$TEST_BASE/chord-test-runs"/run-*; do
			[ ! -e "$run" ] || exit 2
		done
		[ -z "$TEST_RELEASE_FAIL" ]
		;;
	*)
		printf '%s\n' "$@" > "$TEST_RELEASE_LOG"
		exit 2
		;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, tempResolver), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			var identity, failRelease string
			if tc.owned {
				identity = "/dev/disk43s1\n00000000-0000-4000-8000-000000000042\ndisk43\ndisk42"
			}
			if tc.failRelease {
				failRelease = "1"
			}
			log := filepath.Join(dir, "release.log")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			args := []string{"runner-main-fixture", os.Args[0], "child-fixture", tc.mode}
			var gate *startGate
			if tc.brokenStderr {
				gate = newStartGate(t)
				args = append([]string{"runner-main-fixture"}, gate.wrap(os.Args[0], "child-fixture", tc.mode)...)
			}
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
				"TEST_BASE="+base, "TEST_IDENTITY="+identity, "TEST_RELEASE_LOG="+log, "TEST_RELEASE_FAIL="+failRelease)
			cmd.WaitDelay = cleanupGrace
			var output []byte
			var err error
			if gate != nil {
				output, err = gate.runBrokenStderr(t, cmd, nil)
			} else {
				output, err = cmd.CombinedOutput()
			}
			if got := commandCode(err); got != tc.wantExitCode {
				t.Fatalf("exit = %d, want %d: %s", got, tc.wantExitCode, output)
			}
			if !tc.blockRun {
				assertNoRunFiles(t, base)
			}
			calls, err := os.ReadFile(log)
			if !tc.wantRelease {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected release call: %q (%v)", calls, err)
				}
				return
			}
			if want := "--release-owned\n" + base + "\n" + identity + "\n"; err != nil || string(calls) != want {
				t.Fatalf("release arguments = %q (%v), want %q", calls, err, want)
			}
		})
	}
}

func TestResolverProcessGroupSignals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sig        syscall.Signal
		ignoreTERM bool
	}{
		{name: "SIGINT", sig: syscall.SIGINT},
		{name: "SIGTERM", sig: syscall.SIGTERM},
		{name: "SIGHUP", sig: syscall.SIGHUP},
		{name: "SIGTERM-escalates-to-SIGKILL", sig: syscall.SIGTERM, ignoreTERM: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			childPIDFile := filepath.Join(dir, "child.pid")
			readyFile := filepath.Join(dir, "ready")
			releaseLog := filepath.Join(dir, "release.log")
			script := `#!/bin/sh
set -eu
case "$1" in
	--runner)
		"$TEST_BIN" child-fixture hold "$TEST_CHILD_READY" &
		child_pid=$!
		printf '%s\n' "$child_pid" > "$TEST_CHILD_PID"
		printf 'ready\n' > "$TEST_READY"
		wait "$child_pid"
		;;
	--release-owned)
		printf '%s\n' "$@" > "$TEST_RELEASE_LOG"
		;;
	*)
		exit 2
		;;
esac
`
			if tc.ignoreTERM {
				script = `#!/bin/sh
set -eu
trap '' TERM
"$TEST_BIN" trap-term-fixture "$TEST_CHILD_READY" "$TEST_CHILD_TERM" &
child_pid=$!
printf '%s\n' "$child_pid" > "$TEST_CHILD_PID"
printf 'ready\n' > "$TEST_READY"
while :; do
	sleep 0.1
done
`
			}
			if err := os.WriteFile(filepath.Join(dir, tempResolver), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "runner-main-fixture", os.Args[0], "child-fixture", "success")
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.WaitDelay = cleanupGrace
			cmd.Env = append(os.Environ(),
				"HOME="+dir,
				"XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
				"TEST_BIN="+os.Args[0],
				"TEST_CHILD_PID="+childPIDFile,
				"TEST_CHILD_READY="+filepath.Join(dir, "child.ready"),
				"TEST_CHILD_TERM="+filepath.Join(dir, "child.term"),
				"TEST_READY="+readyFile,
				"TEST_RELEASE_LOG="+releaseLog,
			)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			startCommand(t, cmd)
			awaitFile(t, readyFile)
			awaitFile(t, filepath.Join(dir, "child.ready"))
			childPIDData := awaitFile(t, childPIDFile)
			childPID, err := strconv.Atoi(strings.TrimSpace(string(childPIDData)))
			if err != nil {
				t.Fatalf("parse child pid %q: %v", childPIDData, err)
			}
			t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			err = waitCommand(t, cmd)
			if got := commandCode(err); got != 128+int(tc.sig) {
				t.Fatalf("exit = %d, want %d (%v): %s", got, 128+int(tc.sig), err, output.String())
			}
			awaitProcessTerminated(t, childPID)
			if _, statErr := os.Stat(releaseLog); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unexpected release call after interrupted resolver: %v", statErr)
			}
		})
	}
}

func TestResolveTempDirCancellationAndDrain(t *testing.T) {
	const validIdentity = "/dev/disk43s1\n00000000-0000-4000-8000-000000000042\ndisk43\ndisk42"
	const emitProof = `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"
`
	const startEscaped = `"$TEST_BIN" child-fixture escaped "$TEST_ESCAPED"`
	const waitEscaped = `while [ ! -s "$TEST_ESCAPED" ]; do sleep 0.01; done
`
	const escape = startEscaped + " &\n" + waitEscaped
	const block = `printf '%s\n' "$$" > "$TEST_PID"
exec sleep 30
`
	for _, tc := range []struct {
		name          string
		body          string
		beforeStart   bool
		signal        syscall.Signal
		wantProof     bool
		wantUnproven  bool
		wantPartial   bool
		wantErrorText string
	}{
		{
			name:        "pending-signal-skips-resolver",
			body:        block,
			beforeStart: true,
			signal:      syscall.SIGINT,
		},
		{
			name:      "normal-exit-carries-ownership-proof",
			body:      emitProof,
			wantProof: true,
		},
		{
			name:          "escape-retains-proof-on-cancellation",
			body:          emitProof + escape + block,
			signal:        syscall.SIGTERM,
			wantUnproven:  true,
			wantErrorText: "stdout did not reach EOF",
		},
		{
			name:          "escape-holds-stdout-after-resolver-exit",
			body:          emitProof + escape,
			wantUnproven:  true,
			wantErrorText: "stdout did not reach EOF",
		},
		{
			name:          "escape-holds-only-stderr-after-resolver-exit",
			body:          emitProof + startEscaped + " >/dev/null &\n" + waitEscaped,
			wantUnproven:  true,
			wantErrorText: "stderr did not reach EOF",
		},
		{
			name:          "resolver-stalls-after-closing-stdout",
			body:          emitProof + "exec >&-\n" + block,
			wantProof:     true,
			wantErrorText: "resolver did not exit after closing stdout",
		},
		{
			name:          "partial-path-is-not-ownership-proof",
			body:          "printf '%s' \"$TEST_BASE\"\n" + block,
			signal:        syscall.SIGINT,
			wantPartial:   true,
			wantErrorText: "ownership proof is incomplete",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "ChordTestRam-123-456")
			pidFile := filepath.Join(dir, "resolver.pid")
			escapedPIDFile := filepath.Join(dir, "escaped.pid")
			resolver := filepath.Join(dir, "resolver.sh")
			if err := os.WriteFile(resolver, []byte("#!/bin/sh\nset -eu\n"+tc.body), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TEST_BIN", os.Args[0])
			t.Setenv("TEST_BASE", base)
			t.Setenv("TEST_IDENTITY", validIdentity)
			t.Setenv("TEST_PID", pidFile)
			t.Setenv("TEST_ESCAPED", escapedPIDFile)
			t.Cleanup(func() {
				for _, file := range []string{pidFile, escapedPIDFile} {
					if data, err := os.ReadFile(file); err == nil {
						if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil && pid > 0 {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					}
				}
			})

			signals := make(chan os.Signal, 2)
			if tc.beforeStart {
				signals <- tc.signal
			}
			type result struct {
				res resolveResult
				err error
			}
			done := make(chan result, 1)
			go func() {
				res, err := resolveTempDir(resolver, "/unused", signals, 250*time.Millisecond, nil)
				done <- result{res: res, err: err}
			}()

			if tc.signal != 0 && !tc.beforeStart {
				awaitFile(t, pidFile)
				signals <- tc.signal
			}

			var got result
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("resolveTempDir blocked unboundedly")
			}

			if (tc.wantErrorText == "" && got.err != nil) ||
				(tc.wantErrorText != "" && (got.err == nil || !strings.Contains(got.err.Error(), tc.wantErrorText))) {
				t.Fatalf("error = %v, want %q", got.err, tc.wantErrorText)
			}
			var wantSig os.Signal
			if tc.signal != 0 {
				wantSig = tc.signal
			}
			want := resolveResult{base: base, sig: wantSig, cleanupProven: !tc.wantUnproven, incompleteProof: tc.wantPartial}
			if tc.beforeStart {
				want.base = ""
				if _, err := os.Stat(pidFile); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("resolver started despite pending signal: %v", err)
				}
			}
			if tc.wantProof {
				want.identity = validIdentity
			}
			if got.res != want {
				t.Fatalf("resolveTempDir = %+v, want %+v", got.res, want)
			}
		})
	}
}

func TestRunMainResolverAndReleaseSignalMatrix(t *testing.T) {
	const validIdentity = "/dev/disk43s1\n00000000-0000-4000-8000-000000000042\ndisk43\ndisk42"
	for _, tc := range []struct {
		name               string
		resolverPrint      string
		blockResolver      bool
		childMode          string
		blockRelease       bool
		firstSig           syscall.Signal
		firstSigAt         string // "resolver", "command", "release"
		secondSig          syscall.Signal
		wantExitCode       int
		wantRelease        bool
		wantCommandSkipped bool
		wantOutputSubstrs  []string
	}{
		{
			name:          "signal-after-resolver-completion-releases-owned-disk",
			resolverPrint: `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			childMode:     "hold",
			firstSig:      syscall.SIGTERM,
			firstSigAt:    "command",
			wantExitCode:  128 + int(syscall.SIGTERM),
			wantRelease:   true,
		},
		{
			name:               "signal-during-resolver-with-complete-proof-sigint",
			resolverPrint:      `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			blockResolver:      true,
			childMode:          "hold",
			firstSig:           syscall.SIGINT,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGINT),
			wantRelease:        true,
			wantCommandSkipped: true,
		},
		{
			name:               "signal-during-resolver-with-complete-proof-sigterm",
			resolverPrint:      `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			blockResolver:      true,
			childMode:          "hold",
			firstSig:           syscall.SIGTERM,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGTERM),
			wantRelease:        true,
			wantCommandSkipped: true,
		},
		{
			name:               "signal-during-resolver-with-path-only-no-nul-retains",
			resolverPrint:      `printf '%s\n' "$TEST_BASE"`,
			blockResolver:      true,
			childMode:          "success",
			firstSig:           syscall.SIGTERM,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGTERM),
			wantCommandSkipped: true,
			wantOutputSubstrs:  []string{"retained ", "incomplete"},
		},
		{
			name:               "signal-during-resolver-with-nul-without-proof-lines-retains",
			resolverPrint:      `printf '%s\000' "$TEST_BASE"`,
			blockResolver:      true,
			childMode:          "success",
			firstSig:           syscall.SIGTERM,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGTERM),
			wantCommandSkipped: true,
			wantOutputSubstrs:  []string{"retained ", "incomplete"},
		},
		{
			name:               "signal-during-resolver-with-truncated-proof-lines-retains",
			resolverPrint:      `printf '%s\000/dev/disk43s1\n00000000-0000-4000-8000-000000000042\n' "$TEST_BASE"`,
			blockResolver:      true,
			childMode:          "success",
			firstSig:           syscall.SIGTERM,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGTERM),
			wantCommandSkipped: true,
			wantOutputSubstrs:  []string{"retained ", "incomplete"},
		},
		{
			name:               "signal-during-resolver-with-missing-trailing-newline-retains",
			resolverPrint:      `printf '%s\000/dev/disk43s1\n00000000-0000-4000-8000-000000000042\ndisk43\ndisk42' "$TEST_BASE"`,
			blockResolver:      true,
			childMode:          "success",
			firstSig:           syscall.SIGTERM,
			firstSigAt:         "resolver",
			wantExitCode:       128 + int(syscall.SIGTERM),
			wantCommandSkipped: true,
			wantOutputSubstrs:  []string{"retained ", "incomplete"},
		},
		{
			name:              "first-signal-during-release-preserves-nonzero-command-exit-code",
			resolverPrint:     `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			childMode:         "failure",
			blockRelease:      true,
			firstSig:          syscall.SIGTERM,
			firstSigAt:        "release",
			wantExitCode:      7,
			wantRelease:       true,
			wantOutputSubstrs: []string{"release temporary disk ", "interrupted"},
		},
		{
			name:              "second-signal-during-cancelled-release-preserves-first-signal-code",
			resolverPrint:     `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			childMode:         "hold",
			blockRelease:      true,
			firstSig:          syscall.SIGINT,
			firstSigAt:        "command",
			secondSig:         syscall.SIGTERM,
			wantExitCode:      128 + int(syscall.SIGINT),
			wantRelease:       true,
			wantOutputSubstrs: []string{"release temporary disk ", "interrupted"},
		},
		{
			name:              "first-signal-during-successful-command-release-returns-signal-code",
			resolverPrint:     `printf '%s\000%s\n' "$TEST_BASE" "$TEST_IDENTITY"`,
			childMode:         "success",
			blockRelease:      true,
			firstSig:          syscall.SIGTERM,
			firstSigAt:        "release",
			wantExitCode:      128 + int(syscall.SIGTERM),
			wantRelease:       true,
			wantOutputSubstrs: []string{"release temporary disk ", "interrupted"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "ChordTestRam-123-456")
			if err := os.Mkdir(base, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			resolverReady := filepath.Join(dir, "resolver.ready")
			commandReady := filepath.Join(dir, "command.ready")
			releaseReady := filepath.Join(dir, "release.ready")
			releaseLog := filepath.Join(dir, "release.log")

			resolverTail := ""
			if tc.blockResolver {
				resolverTail = "\n\t\tprintf 'ready\\n' > \"$TEST_RESOLVER_READY\"\n\t\texec sleep 30"
			}
			releaseTail := ""
			if tc.blockRelease {
				releaseTail = "\n\t\tprintf 'ready\\n' > \"$TEST_RELEASE_READY\"\n\t\texec sleep 30"
			}
			script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
	--runner)
		%s%s
		;;
	--release-owned|--release)
		printf '%%s\n' "$@" > "$TEST_RELEASE_LOG"%s
		;;
	*)
		exit 2
		;;
esac
`, tc.resolverPrint, resolverTail, releaseTail)
			if err := os.WriteFile(filepath.Join(dir, tempResolver), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			childArgs := []string{"runner-main-fixture", os.Args[0], "child-fixture", tc.childMode}
			if tc.childMode == "hold" {
				childArgs = append(childArgs, commandReady)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], childArgs...)
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.WaitDelay = cleanupGrace
			cmd.Env = append(os.Environ(),
				"HOME="+dir,
				"XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
				"TEST_BASE="+base,
				"TEST_IDENTITY="+validIdentity,
				"TEST_RESOLVER_READY="+resolverReady,
				"TEST_RELEASE_READY="+releaseReady,
				"TEST_RELEASE_LOG="+releaseLog,
			)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			startCommand(t, cmd)

			switch tc.firstSigAt {
			case "resolver":
				awaitFile(t, resolverReady)
			case "command":
				awaitFile(t, commandReady)
			case "release":
				awaitFile(t, releaseReady)
			}
			if err := cmd.Process.Signal(tc.firstSig); err != nil {
				t.Fatal(err)
			}
			if tc.secondSig != 0 {
				awaitFile(t, releaseReady)
				if err := cmd.Process.Signal(tc.secondSig); err != nil {
					t.Fatal(err)
				}
			}

			err := waitCommand(t, cmd)
			if got := commandCode(err); got != tc.wantExitCode {
				t.Fatalf("exit = %d, want %d (%v): %s", got, tc.wantExitCode, err, output.String())
			}
			if tc.wantCommandSkipped {
				if _, err := os.Stat(commandReady); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("test command ran despite signal during resolver: %v", err)
				}
			} else {
				assertNoRunFiles(t, base)
			}
			calls, readErr := os.ReadFile(releaseLog)
			if !tc.wantRelease {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("unexpected release call: %q (%v)", calls, readErr)
				}
			} else if want := "--release-owned\n" + base + "\n" + validIdentity + "\n"; readErr != nil || string(calls) != want {
				t.Fatalf("release arguments = %q (%v), want %q", calls, readErr, want)
			}
			for _, sub := range tc.wantOutputSubstrs {
				if !strings.Contains(output.String(), sub) {
					t.Fatalf("output %q missing substring %q", output.String(), sub)
				}
			}
			if len(tc.wantOutputSubstrs) > 0 && !strings.Contains(output.String(), base) {
				t.Fatalf("output %q missing base path %q", output.String(), base)
			}
		})
	}
}

func TestReleaseOwnedTempDir(t *testing.T) {
	const validIdentity = "/dev/disk43s1\n00000000-0000-4000-8000-000000000042\ndisk43\ndisk42"
	for _, tc := range []struct {
		name       string
		sendSig    os.Signal
		ignoreTERM bool
		timeout    time.Duration
		grace      time.Duration
		wantSig    os.Signal
		wantErrSub string
	}{
		{
			// The timeout also covers the fixture's own startup, which must
			// finish before the test can observe it; under a loaded host that
			// startup alone can take more than a couple of seconds.
			name:       "timeout-escalates-to-sigkill",
			ignoreTERM: true,
			timeout:    5 * time.Second,
			grace:      50 * time.Millisecond,
			wantErrSub: "timed out",
		},
		{
			name:       "signal-cancels-and-terminates-group",
			sendSig:    syscall.SIGINT,
			timeout:    5 * time.Second,
			grace:      50 * time.Millisecond,
			wantSig:    syscall.SIGINT,
			wantErrSub: "interrupted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "ChordTestRam-123-456")
			childPIDFile := filepath.Join(dir, "release-child.pid")
			childReady := filepath.Join(dir, "release-child.ready")
			readyFile := filepath.Join(dir, "release-ready")
			resolver := filepath.Join(dir, "resolver.sh")

			// The fixture asserts the isolated temporary environment that
			// testEnvironment normally injects. Mirror it here so the script
			// does not depend on which temp variables the host shell exports.
			envPrelude := `TMPDIR="${TMPDIR:-/tmp}"
export TMPDIR TMP="$TMPDIR" TEMP="$TMPDIR" GOTMPDIR="$TMPDIR"
`
			script := fmt.Sprintf(`#!/bin/sh
set -eu
%s%q child-fixture hold %q &
printf '%%s\n' "$!" > %q
printf 'ready\n' > %q
wait
`, envPrelude, os.Args[0], childReady, childPIDFile, readyFile)
			if tc.ignoreTERM {
				script = fmt.Sprintf(`#!/bin/sh
set -eu
trap '' TERM
%s%q trap-term-fixture %q %q &
printf '%%s\n' "$!" > %q
printf 'ready\n' > %q
while :; do
	sleep 0.05
done
`, envPrelude, os.Args[0], childReady, filepath.Join(dir, "child.term"), childPIDFile, readyFile)
			}
			if err := os.WriteFile(resolver, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			signals := make(chan os.Signal, 2)
			type outcome struct {
				sig os.Signal
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				sig, err := releaseOwnedTempDir(resolver, base, validIdentity, signals, tc.timeout, tc.grace, nil)
				done <- outcome{sig: sig, err: err}
			}()
			awaitFile(t, readyFile)
			awaitFile(t, childReady)
			childPID, err := strconv.Atoi(strings.TrimSpace(string(awaitFile(t, childPIDFile))))
			if err != nil {
				t.Fatalf("parse child pid: %v", err)
			}
			t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })
			if tc.sendSig != nil {
				signals <- tc.sendSig
			}
			select {
			case got := <-done:
				if got.sig != tc.wantSig || got.err == nil || !strings.Contains(got.err.Error(), tc.wantErrSub) {
					t.Fatalf("releaseOwnedTempDir = (%v, %v), want (%v, *%q*)", got.sig, got.err, tc.wantSig, tc.wantErrSub)
				}
			case <-time.After(tc.timeout + tc.grace + 5*time.Second):
				t.Fatal("releaseOwnedTempDir blocked unboundedly")
			}
			awaitProcessTerminated(t, childPID)
		})
	}
}

func awaitProcessTerminated(t *testing.T, pid int) {
	t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || processIsZombie(pid) {
			return
		}
		select {
		case <-timeout.C:
			t.Fatalf("process %d did not terminate", pid)
		case <-ticker.C:
		}
	}
}

// processIsZombie handles minimal Linux container PID 1 implementations that
// do not reap reparented orphan children: once a process reaches state Z its
// descriptors and execution have ended even though kill(pid, 0) has not become
// ESRCH yet. Production cleanup checks intentionally stay fail-closed.
func processIsZombie(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return false
	}
	fields := strings.Fields(string(data[end+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func TestLaunchFailureCleansDirectory(t *testing.T) {
	base := t.TempDir()
	cmd := runnerCommand(t, base, filepath.Join(base, "missing"))
	output, err := cmd.CombinedOutput()
	if commandCode(err) != 1 {
		t.Fatalf("unexpected exit: %v: %s", err, output)
	}
	assertNoRuns(t, base)
}

func TestReapDeletionFailureKeepsDirectoryAndRunsCommand(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	base := t.TempDir()
	id, err := externalsupervisor.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, runsDirectory, "run-"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Proven cleanup evidence plus an unremovable directory: recovery must
	// report the stale run without failing the new command, and the next run
	// retries once the directory is writable again. While the stale directory
	// remains, the shared work root sweep stays skipped.
	receipt := externalsupervisor.Receipt{Version: 2, RunID: id, Cleanup: externalsupervisor.Cleanup{Proven: true}}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, readyFile), []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, activeLock), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	blocked := runnerCommand(t, base, os.Args[0], "child-fixture", "success")
	blockedOutput, err := blocked.CombinedOutput()
	if err != nil {
		t.Fatalf("reap deletion failure blocked the run: %v: %s", err, blockedOutput)
	}
	assertRetainedPreviousRun(t, string(blockedOutput), dir, "remove test run")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("stale run disappeared: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	last := runnerCommand(t, base, os.Args[0], "child-fixture", "success")
	if output, err := last.CombinedOutput(); err != nil {
		t.Fatalf("recovery failed: %v: %s", err, output)
	}
	assertNoRuns(t, base)
}

func TestSignalsCleanDirectory(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			base := t.TempDir()
			marker := filepath.Join(t.TempDir(), "ready")
			cmd := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", marker)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			startCommand(t, cmd)
			awaitFile(t, marker)
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			err := waitCommand(t, cmd)
			if commandCode(err) != 128+int(sig) {
				t.Fatalf("exit: %v: %s", err, output.String())
			}
			assertNoRuns(t, base)
		})
	}
}

// A broken stdout during the startup banner is a preparation failure: the
// command must not start, and the run directory plus cache record must be
// released instead of leaving a SIGPIPE-terminated runner behind.
func TestStartupBrokenStdoutAbortsBeforeCommand(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(t.TempDir(), "started")
	cmd := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", marker)
	cmd.Stdout = brokenPipeWriter(t)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	startCommand(t, cmd)
	err := waitCommand(t, cmd)
	if got := commandCode(err); got != signalCode(syscall.SIGPIPE) {
		t.Fatalf("exit = %d, want %d: %s", got, signalCode(syscall.SIGPIPE), diagnostics.String())
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command ran despite broken startup stdout: %v", statErr)
	}
	assertNoRuns(t, base)
}

// Setup diagnostics share stderr with command output. A broken stderr while
// reporting a previous run with no cleanup receipt must abort before the
// command starts, but the previous run and shared work it mentions stay put.
func TestStartupBrokenStderrRetainsPreviousRun(t *testing.T) {
	base := t.TempDir()
	stale, err := newRun(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := stale.lock.Close(); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(stale.work, "historical-payload")
	if err := os.WriteFile(shared, []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "started")
	cmd := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", marker)
	cmd.Stderr = brokenPipeWriter(t)
	var output bytes.Buffer
	cmd.Stdout = &output
	startCommand(t, cmd)
	err = waitCommand(t, cmd)
	if got := commandCode(err); got != signalCode(syscall.SIGPIPE) {
		t.Fatalf("exit = %d, want %d: %s", got, signalCode(syscall.SIGPIPE), output.String())
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command ran despite broken startup stderr: %v", statErr)
	}
	for _, path := range []string{stale.dir, filepath.Join(stale.dir, activeLock), shared} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("startup failure removed %s: %v", path, statErr)
		}
	}
	entries, err := os.ReadDir(filepath.Join(base, runsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == registryLock || entry.Name() == workDirectory ||
			strings.HasPrefix(entry.Name(), isolatedWorkPrefix) || entry.Name() == filepath.Base(stale.dir) {
			continue
		}
		t.Errorf("leftover after startup failure: %s", entry.Name())
	}
	if users, err := os.ReadDir(filepath.Join(base, "cache", "users")); err == nil {
		if len(users) != 0 {
			t.Fatalf("cache usage records retained after startup failure: %v", users)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Once the command is running, a broken stderr must only fail output
// delivery: copyOutput keeps draining so the child can finish with its own
// exit code, and cleanup still succeeds.
func TestBrokenStderrAfterStartDrainsAndCleans(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{name: "success", code: 0},
		{name: "failure", code: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			marker := filepath.Join(t.TempDir(), "completed")
			gate := newStartGate(t)
			cmd := runnerCommand(t, base, gate.wrap(os.Args[0], "child-fixture", "stderr", marker, strconv.Itoa(tc.code))...)
			output, err := gate.runBrokenStderr(t, cmd, nil)
			got := commandCode(err)
			if tc.code == 0 {
				if got == 0 || got == -1 {
					t.Fatalf("successful command exited with code %d after its stderr broke: %s", got, output)
				}
			} else if got != tc.code {
				t.Fatalf("exit = %d, want %d: %s", got, tc.code, output)
			}
			if data, readErr := os.ReadFile(marker); readErr != nil || string(data) != "completed" {
				t.Fatalf("command did not finish after broken stderr: %v (%q)", readErr, data)
			}
			if !bytes.Contains(output, []byte("sample output")) {
				t.Fatalf("command output was lost: %s", output)
			}
			assertNoRuns(t, base)
		})
	}
}

// The managed child must keep the default SIGPIPE disposition even though the
// runner listens for SIGPIPE to drain broken output. A child that signals
// itself must die from SIGPIPE before it creates its marker.
func TestManagedChildKeepsSIGPIPEDisposition(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(t.TempDir(), "survived")
	cmd := runnerCommand(t, base, "/bin/sh", "-c", `kill -s PIPE "$$"
printf survived > "$1"`, "sample-child", marker)
	var output, diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &diagnostics
	startCommand(t, cmd)
	err := waitCommand(t, cmd)
	if got := commandCode(err); got != signalCode(syscall.SIGPIPE) {
		t.Fatalf("exit = %d, want %d: %s", got, signalCode(syscall.SIGPIPE), diagnostics.String())
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("child survived SIGPIPE: %v: %s", statErr, diagnostics.String())
	}
	assertNoRuns(t, base)
}

// The cached runner releases its build after runMain has stopped its SIGPIPE
// watcher. A broken stderr while reporting a failed release must not replace
// the child's status with SIGPIPE.
func TestCachedRunnerKeepsChildStatusAfterBrokenReleaseDiagnostic(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission failure requires a non-root user")
	}
	dir := t.TempDir()
	runBase := filepath.Join(dir, "run-base")
	if err := os.Mkdir(runBase, 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	cacheRoot := filepath.Join(cacheBase, "chord", "build-cache")

	runnerRoot := filepath.Join(dir, "gocache", "chord-test-runner", "sample-host")
	if err := os.MkdirAll(runnerRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	buildDir, err := os.MkdirTemp(runnerRoot, ".build.")
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cachedExecutable := filepath.Join(buildDir, runnerBinary)
	copyExecutable(t, executable, cachedExecutable)

	gate := newStartGate(t)
	cmd := exec.CommandContext(t.Context(), cachedExecutable, append([]string{cacheRunnerFlag, runnerRoot, "sample", "--default-temp"}, gate.wrap("/bin/sh", "-c", "exit 7")...)...)
	cmd.Env = append(os.Environ(), "TMPDIR="+runBase)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 10 * time.Second
	oldBuild := filepath.Join(runnerRoot, "old")
	output, err := gate.runBrokenStderr(t, cmd, func() {
		// A successful release would prune this older unused build. Its survival
		// proves releaseRunner failed at the inaccessible registry lock.
		if err := os.Mkdir(oldBuild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oldBuild, runnerBinary), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-24 * time.Hour)
		if err := os.Chtimes(oldBuild, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		lockPath := filepath.Join(runnerRoot, registryLock)
		if err := os.Chmod(lockPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })
		if lock, err := os.Open(lockPath); err == nil {
			_ = lock.Close()
			t.Fatalf("runner registry lock remains accessible after chmod")
		}
	})
	if got := commandCode(err); got != 7 {
		t.Fatalf("cached runner exit = %d, want child status 7; release diagnostic must not kill the runner: %s", got, output)
	}
	if _, err := os.Stat(oldBuild); err != nil {
		t.Fatalf("release unexpectedly pruned an unused build after its lock failed: %v", err)
	}
	if users, err := os.ReadDir(filepath.Join(cacheRoot, "users")); err == nil {
		if len(users) != 0 {
			t.Fatalf("cache usage records retained: %v", users)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	assertNoRunFiles(t, runBase)
}

func TestKilledRunnerReclaimsWorkspaceWithoutTouchingActiveRun(t *testing.T) {
	base := t.TempDir()
	markers := t.TempDir()
	first := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", filepath.Join(markers, "first"))
	startCommand(t, first)
	_ = string(awaitFile(t, filepath.Join(markers, "first")))
	// The work root is shared, so the child's marker no longer identifies the
	// run directory: capture it while first's run is the only one in the root.
	runDir := onlyRunDir(t, base)
	second := runnerCommand(t, base, os.Args[0], "child-fixture", "hold", filepath.Join(markers, "second"))
	startCommand(t, second)
	secondWork := string(awaitFile(t, filepath.Join(markers, "second")))
	if err := syscall.Kill(-first.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = waitCommand(t, first)
	awaitPathRemoval(t, runDir)
	assertCacheUsers(t, base, 1)
	if _, err := os.Stat(filepath.Join(secondWork, "payload")); err != nil {
		t.Fatalf("active run was changed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(onlyRunDir(t, base), "build")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("active run gained isolated build scratch")
	}
	_ = second.Process.Signal(syscall.SIGTERM)
	_ = waitCommand(t, second)
	assertNoRuns(t, base)
}

func TestEscapedWriterRetainsDirectory(t *testing.T) {
	base := t.TempDir()
	marker := filepath.Join(t.TempDir(), "escaped")
	cmd := runnerCommand(t, base, os.Args[0], "child-fixture", "spawn-escaped", marker)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	startCommand(t, cmd)
	pid, err := strconv.Atoi(string(awaitFile(t, marker)))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if err = waitCommand(t, cmd); commandCode(err) != 1 {
		t.Fatalf("escaped writer accepted: %v: %s", err, output.String())
	}
	entries, err := os.ReadDir(filepath.Join(base, runsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	var dir string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "run-") {
			dir = filepath.Join(base, runsDirectory, e.Name())
		}
	}
	if dir == "" || !strings.Contains(output.String(), "retained") {
		t.Fatalf("missing retained directory diagnostic: %s", output.String())
	}
	record := filepath.Join(base, "cache", "users", strings.TrimPrefix(filepath.Base(dir), "run-"))
	if !strings.Contains(output.String(), record) || !strings.Contains(output.String(), "verify command cleanup before removing the record") {
		t.Fatalf("missing cache usage recovery diagnostic: %s", output.String())
	}
	if _, err := os.Stat(filepath.Join(dir, readyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("escaped writer produced cleanup proof: %v", err)
	}
	old := time.Now().Add(-reapObservationWindow - time.Minute)
	if err := os.Chtimes(record, old, old); err != nil {
		t.Fatal(err)
	}
	entry := largeCacheEntry(t, base)
	output.Reset()
	if code := runCacheCommandAt(cacheReapCommand, filepath.Join(base, "cache"), &output, &output); code != 0 {
		t.Fatalf("cache reap exit = %d: %s", code, output.String())
	}
	for _, path := range []string{record, entry} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("cache reap removed state used by an escaped writer: %v: %s", err, output.String())
		}
	}
	// Even after acquiring its lock, another run must preserve this unknown.
	next := runnerCommand(t, base, os.Args[0], "child-fixture", "success")
	if output, err := next.CombinedOutput(); err != nil {
		t.Fatalf("next run failed: %v: %s", err, output)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("unproven run removed: %v", err)
	}
	work := filepath.Join(base, runsDirectory, isolatedWorkName([]string{strings.TrimPrefix(filepath.Base(dir), "run-")}))
	if _, err := os.Stat(filepath.Join(work, "payload")); err != nil {
		t.Fatalf("unproven writer lost its work: %v", err)
	}
	assertCacheUsers(t, base, 1)
}

func TestTimeoutCleanup(t *testing.T) {
	base := t.TempDir()
	cmd := runnerCommand(t, base, os.Args[0], "-test.run=^TestTimeoutFixture$", "-test.timeout=100ms")
	cmd.Env = append(os.Environ(), "CHORD_RUNNER_TIMEOUT_FIXTURE=1")
	output, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("test timed out")) {
		t.Fatalf("timeout was not exercised: %v: %s", err, output)
	}
	assertNoRuns(t, base)
}

func TestTimeoutFixture(t *testing.T) {
	if os.Getenv("CHORD_RUNNER_TIMEOUT_FIXTURE") != "1" {
		return
	}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "sample"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-t.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("timeout did not fire")
	}
}

func copyExecutable(t *testing.T, source, target string) {
	t.Helper()
	src, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
}

func runnerCommand(t *testing.T, base string, args ...string) *exec.Cmd {
	t.Helper()
	argv := append([]string{"runner-fixture", base}, args...)
	cmd := exec.CommandContext(t.Context(), os.Args[0], argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func startCommand(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
}

// brokenPipeWriter returns a pipe write end whose reader is already closed,
// matching a consumer that exited before the runner wrote to it.
func brokenPipeWriter(t *testing.T) *os.File {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return writer
}

// gatedCommand marks the child as started, waits for the gate release, then
// execs the command arguments that follow the marker and FIFO paths.
const gatedCommand = `set -eu
printf 'started\n' > "$1"
read -r _ < "$2"
shift 2
exec "$@"`

// startGate synchronizes a broken stderr with a running child: the child
// reports the start marker and then blocks until the test releases the FIFO,
// so the test can break stderr only after startup diagnostics are done.
type startGate struct {
	started string
	fifo    string
	writer  *os.File
}

func newStartGate(t *testing.T) *startGate {
	t.Helper()
	dir := t.TempDir()
	gate := &startGate{started: filepath.Join(dir, "started"), fifo: filepath.Join(dir, "release")}
	if err := syscall.Mkfifo(gate.fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Hold both FIFO ends so neither the child's read open nor the test's
	// write open can block, even if the child exits before the handshake.
	reader, err := os.OpenFile(gate.fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	gate.writer, err = os.OpenFile(gate.fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = gate.writer.Close()
	})
	return gate
}

// wrap substitutes a command with one that reports the start marker, waits
// for the release, then execs the original command.
func (g *startGate) wrap(args ...string) []string {
	return append([]string{"/bin/sh", "-c", gatedCommand, "gated", g.started, g.fifo}, args...)
}

func (g *startGate) awaitStarted(t *testing.T) {
	t.Helper()
	if data := awaitFile(t, g.started); string(data) != "started\n" {
		t.Fatalf("start marker = %q", data)
	}
}

func (g *startGate) release(t *testing.T) {
	t.Helper()
	if _, err := g.writer.WriteString("release\n"); err != nil {
		t.Fatal(err)
	}
}

// runBrokenStderr starts cmd with an open stderr pipe, breaks the pipe once
// the gated child runs, releases the child, and returns its stdout. Every
// path after a successful start reaps the command exactly once: failures run
// the deferred kill and bounded wait, so no unreaped runner is left behind.
func (g *startGate) runBrokenStderr(t *testing.T, cmd *exec.Cmd, afterStarted func()) ([]byte, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = reader.Close()
		_ = writer.Close()
	})
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = writer
	startCommand(t, cmd)
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	waitHandled := false
	defer func() {
		if waitHandled {
			return
		}
		_ = cmd.Process.Kill()
		select {
		case <-waited:
		case <-time.After(15 * time.Second):
		}
	}()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	g.awaitStarted(t)
	if afterStarted != nil {
		afterStarted()
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	g.release(t)
	select {
	case err := <-waited:
		waitHandled = true
		return output.Bytes(), err
	case <-time.After(15 * time.Second):
		waitHandled = true
		_ = cmd.Process.Kill()
		select {
		case <-waited:
		case <-time.After(15 * time.Second):
		}
		t.Fatal("runner did not finish")
		return nil, nil
	}
}

func waitCommand(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("runner did not finish")
		return nil
	}
}

func awaitFile(t *testing.T, path string) []byte {
	t.Helper()
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return data
		}
		select {
		case <-timeout.C:
			t.Fatalf("file did not appear: %s", path)
		case <-ticker.C:
		}
	}
}

func awaitPathRemoval(t *testing.T, path string) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		select {
		case <-deadline.C:
			t.Fatalf("path was not removed: %s", path)
		case <-ticker.C:
		}
	}
}

func commandCode(err error) int {
	if err == nil {
		return 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	return -1
}

func assertNoRuns(t *testing.T, base string) {
	t.Helper()
	assertCacheUsers(t, base, 0)
	assertNoRunFiles(t, base)
}

func assertNoRunFiles(t *testing.T, base string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(base, runsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == registryLock {
			continue
		}
		t.Errorf("leftover: %s", e.Name())
	}
}

// onlyRunDir returns the single run directory in the test run root.
func onlyRunDir(t *testing.T, base string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(base, runsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	var dir string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "run-") {
			continue
		}
		if dir != "" {
			t.Fatalf("multiple run directories: %s, %s", dir, e.Name())
		}
		dir = filepath.Join(base, runsDirectory, e.Name())
	}
	if dir == "" {
		t.Fatal("no run directory found")
	}
	return dir
}

// assertRetainedPreviousRun requires the stale-directory diagnostic for one
// previous run: the historical prefix, that directory's path, and the reason.
func assertRetainedPreviousRun(t *testing.T, output, dir, reason string) {
	t.Helper()
	const prefix = "test-runner: previous run directory retained; continuing setup: "
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, prefix+dir+": ") && strings.Contains(line, reason) {
			return
		}
	}
	t.Fatalf("missing retained previous run diagnostic for %s (reason %q): %s", dir, reason, output)
}

func TestRunLockAndUnknownRecords(t *testing.T) {
	base := t.TempDir()
	var diagnostics bytes.Buffer
	first, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	// A held lock means the owner may still be running: the directory is
	// skipped silently, and a missing receipt alone must not warn.
	if strings.Contains(diagnostics.String(), "previous run directory retained") {
		t.Fatalf("held locks reported as retained previous runs: %s", diagnostics.String())
	}
	_ = second.lock.Close()
	_ = first.lock.Close()
	third, err := newRun(base, &diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	defer third.lock.Close()
	for _, dir := range []string{first.dir, second.dir} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("unknown run removed: %v", err)
		}
		assertRetainedPreviousRun(t, diagnostics.String(), dir, "read process cleanup receipt")
	}
	if strings.Count(diagnostics.String(), "previous run directory retained") != 2 {
		t.Fatalf("unknown states were not reported: %s", diagnostics.String())
	}
}

// A previous run directory without a cleanup receipt is retained while the new
// command proceeds; the command's own result follows its existing rules.
func TestMissingReceiptRunRetainedAcrossCommandResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(base string) []string
		code int
	}{
		{"success", func(string) []string { return []string{os.Args[0], "child-fixture", "success"} }, 0},
		{"command failure", func(string) []string { return []string{os.Args[0], "child-fixture", "failure"} }, 7},
		{"launch failure", func(base string) []string { return []string{filepath.Join(base, "missing")} }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			stale, err := newRun(base, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if err := stale.lock.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := runnerCommand(t, base, tc.args(base)...)
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			startCommand(t, cmd)
			err = waitCommand(t, cmd)
			if got := commandCode(err); got != tc.code {
				t.Fatalf("exit = %d, want %d: %s", got, tc.code, output.String())
			}
			assertRetainedPreviousRun(t, output.String(), stale.dir, "read process cleanup receipt")
			if _, err := os.Stat(stale.dir); err != nil {
				t.Fatalf("missing-receipt run removed: %v", err)
			}
			if _, err := os.Stat(filepath.Join(stale.work, "payload")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("new command left its payload in the retained workspace: %v", err)
			}
			// The current command kept its own cleanup rules: the stale run
			// and its stable isolated work root remain beside the registry lock.
			assertCacheUsers(t, base, 0)
			entries, err := os.ReadDir(filepath.Join(base, runsDirectory))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() == registryLock || entry.Name() == workDirectory ||
					strings.HasPrefix(entry.Name(), isolatedWorkPrefix) || entry.Name() == filepath.Base(stale.dir) {
					continue
				}
				t.Errorf("leftover: %s", entry.Name())
			}
		})
	}
}

func TestRefusesSharedOrSymlinkRoot(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		t.Run(strconv.FormatBool(symlink), func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, runsDirectory)
			if symlink {
				if err := os.Symlink(t.TempDir(), root); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := newRun(base, io.Discard); err == nil {
				t.Fatal("accepted unsafe root")
			}
		})
	}
}
