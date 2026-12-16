//go:build unix

// test-runner owns temporary files for one local build or test command.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/keakon/chord/internal/buildcache"
	"github.com/keakon/chord/internal/externalsupervisor"
)

const (
	cleanupGrace       = 2 * time.Second
	releaseTimeout     = 10 * time.Second
	tempResolver       = "./scripts/test_tmpdir.sh"
	reclaimWorkCommand = "--reclaim-work"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == externalsupervisor.CommandName {
		os.Exit(supervise(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == cacheRunnerFlag {
		os.Exit(runCached(os.Args[2:]))
	}
	os.Exit(runMain(os.Args[1:], ""))
}

func runMain(args []string, executable string) (code int) {
	stopSIGPIPE := watchSIGPIPE()
	defer stopSIGPIPE()
	if len(args) > 0 && args[0] == reclaimWorkCommand {
		if len(args) != 2 || !filepath.IsAbs(args[1]) {
			fmt.Fprintf(os.Stderr, "usage: test-runner %s <absolute-test-temp-root>\n", reclaimWorkCommand)
			return 2
		}
		if err := reclaimExistingWork(args[1], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "test-runner: reclaim test workspace:", err)
			return 1
		}
		return 0
	}
	if len(args) > 0 && (args[0] == cacheStatusCommand || args[0] == cacheTrimCommand || args[0] == cacheReapCommand) {
		return runCacheCommand(args[0], args[1:], os.Stdout, os.Stderr)
	}
	defaultTemp := len(args) > 0 && args[0] == "--default-temp"
	if defaultTemp {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: test-runner command [args...]")
		return 2
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	cleaned := true // No test workspace exists yet.
	var interrupted bool
	var base, identity string
	defer func() {
		if !interrupted {
			select {
			case sig := <-signals:
				interrupted = true
				if code == 0 {
					code = signalCode(sig)
				}
			default:
			}
		}
		if !cleaned || identity == "" {
			return
		}
		timeout := releaseTimeout
		if interrupted {
			timeout = cleanupGrace
		}
		sig, err := releaseOwnedTempDir(tempResolver, base, identity, signals, timeout, cleanupGrace, os.Stderr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "test-runner: release temporary disk %s: %v\n", base, err)
		}
		if code == 0 {
			if sig == nil {
				select {
				case sig = <-signals:
				default:
				}
			}
			if sig != nil {
				code = signalCode(sig)
			} else if err != nil {
				code = 1
			}
		}
	}()
	if !defaultTemp {
		if executable == "" {
			var err error
			executable, err = os.Executable()
			if err != nil {
				fmt.Fprintln(os.Stderr, "test-runner: locate executable:", err)
				return 1
			}
		}
		res, err := resolveTempDir(tempResolver, executable, signals, cleanupGrace, os.Stderr)
		base, identity = res.base, res.identity
		if err != nil {
			if !res.cleanupProven || res.incompleteProof {
				retained := base
				if retained == "" {
					retained = "temporary disk"
				}
				fmt.Fprintf(os.Stderr, "test-runner: retained %s: %v; verify the mount and its users before releasing it manually\n", retained, err)
			} else {
				fmt.Fprintln(os.Stderr, "test-runner: resolve temporary directory:", err)
			}
		}
		if res.sig != nil {
			interrupted = true
			return signalCode(res.sig)
		}
		if err != nil {
			return 1
		}
	}
	select {
	case sig := <-signals:
		interrupted = true
		return signalCode(sig)
	default:
	}
	if base == "" {
		// The default-temp route uses Go's default base: an explicit TMPDIR
		// selects it, and the runner never inspects physical media. A resolver
		// with no selection falls back to the same base.
		base = os.TempDir()
	}
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "test-runner: resolve cache directory:", err)
		return 1
	}
	code, cleaned, interrupted = runCommand(base, filepath.Join(cacheBase, "chord", "build-cache"), executable, args, signals, os.Stdout, os.Stderr)
	return code
}

func runCommand(base, cacheRoot, executable string, args []string, signals <-chan os.Signal, stdout, stderr io.Writer) (code int, cleaned, interrupted bool) {
	diagnostics := &epipeRecorder{writer: stderr}
	run, err := newRun(base, diagnostics)
	if err != nil {
		fmt.Fprintln(stderr, "test-runner:", err)
		return 1, false, false
	}
	defer run.lock.Close()
	if diagnostics.broken {
		return signalCode(syscall.SIGPIPE), run.remove() == nil, false
	}
	work := run.work
	cache, err := buildcache.Open(cacheRoot)
	if err != nil {
		fmt.Fprintln(stderr, "test-runner:", err)
		return 1, run.remove() == nil, false
	}
	result, err := cache.TrimAtStartupWithOwnerProbe(cacheOwnerGone)
	if err != nil || result.Scanned || result.Reaped > 0 {
		reportCacheTrimResult(result, err, diagnostics)
	}
	if diagnostics.broken {
		return signalCode(syscall.SIGPIPE), run.remove() == nil, false
	}
	if err := cache.Begin(run.id, run.dir); err != nil {
		fmt.Fprintln(stderr, "test-runner:", err)
		return 1, run.remove() == nil, false
	}
	trimOnReturn := true
	defer func() {
		record := filepath.Join(cacheRoot, "users", run.id)
		if _, err := os.Lstat(record); err == nil {
			fmt.Fprintf(stderr, "test-runner: retained cache usage record %s; automatic eviction remains blocked until cleanup is proven or the recorded run is reclaimed; verify command cleanup before removing the record\n", record)
		}
		if trimOnReturn {
			trimBuildCache(cache, stderr)
		}
	}()
	remove := func() bool {
		if err := cache.End(run.id); err != nil {
			fmt.Fprintln(stderr, "test-runner:", err)
			return false
		}
		if removeErr := run.remove(); removeErr != nil {
			fmt.Fprintln(stderr, "test-runner: workspace cleanup failed:", removeErr)
			return false
		}
		return true
	}
	select {
	case sig := <-signals:
		return signalCode(sig), remove(), true
	default:
	}
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			fmt.Fprintln(stderr, "test-runner: locate executable:", err)
			return 1, remove(), false
		}
	}
	if _, err := fmt.Fprintf(stdout, "test-runner: TMPDIR=%s\n", work); err != nil && errors.Is(err, syscall.EPIPE) {
		return signalCode(syscall.SIGPIPE), remove(), false
	}
	sup, err := externalsupervisor.Start(externalsupervisor.Config{
		Command: []string{executable, externalsupervisor.CommandName, run.dir, run.id, cacheRoot},
		RunID:   run.id, ReceiptDir: run.dir, KillGrace: cleanupGrace,
		Child: externalsupervisor.ChildSpec{
			Command: args[0], Args: args[1:], Env: testEnvironment(work, cache.Dir()),
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "test-runner: start command:", err)
		if _, known := externalsupervisor.StartCleanupProven(err); !known {
			return 1, remove(), false
		}
		receipt, receiptErr := externalsupervisor.LoadReceipt(run.dir, run.id)
		if run.ready() == nil || (receiptErr == nil && !receipt.ProcessStarted && receipt.Cleanup.Proven) {
			return 1, remove(), false
		}
		fmt.Fprintf(stderr, "test-runner: retained %s: command cleanup is unproven\n", run.dir)
		return 1, false, false
	}
	// Tests are noninteractive. Keeping stdin open can leave a child waiting
	// forever for input that make will never supply.
	_ = sup.Stdin().Close()
	drained := make(chan error, 2)
	go copyOutput(stdout, sup.Stdout(), drained)
	go copyOutput(stderr, sup.Stderr(), drained)
	waited := make(chan error, 1)
	go func() { waited <- sup.Wait() }()
	select {
	case err = <-waited:
	case sig := <-signals:
		interrupted = true
		code = signalCode(sig)
		err = sup.Stop(time.Millisecond)
		<-waited
	}
	if err != nil {
		err = errors.Join(err, sup.Stop(time.Millisecond))
	}
	report := sup.Report()
	if code == 0 {
		code = report.ExitCode
		if report.ExitSignal != 0 {
			code = 128 + report.ExitSignal
		}
	}
	timer := time.NewTimer(cleanupGrace)
	defer timer.Stop()
	for range 2 {
		select {
		case copyErr := <-drained:
			err = errors.Join(err, copyErr)
		case <-timer.C:
			_ = sup.Stdout().Close()
			_ = sup.Stderr().Close()
			err = errors.Join(err, errors.New("output streams did not close"))
			goto finished
		}
	}
finished:
	if err != nil {
		fmt.Fprintln(stderr, "test-runner:", err)
		if code == 0 {
			code = 1
		}
	}
	// The supervisor adapter records both group termination and output EOF.
	// A group receipt alone cannot exclude a descendant in another session.
	if err := run.ready(); err != nil {
		fmt.Fprintf(stderr, "test-runner: retained %s: %v\n", run.dir, err)
		if code == 0 {
			code = 1
		}
		return code, false, interrupted
	}
	// A successful supervisor exit includes its cache scan. Retry here when
	// cancellation or a failed launch may have interrupted that scan.
	trimOnReturn = err != nil
	cleaned = remove()
	if !cleaned && code == 0 {
		code = 1
	}
	return code, cleaned, interrupted
}

// watchSIGPIPE keeps a broken output consumer from terminating the runner
// before it releases the current run. The subscription covers the whole
// caller, including deferred cleanup, and leaves managed children with the
// default SIGPIPE disposition.
func watchSIGPIPE() func() {
	sigpipe := make(chan os.Signal, 1)
	signal.Notify(sigpipe, syscall.SIGPIPE)
	return func() { signal.Stop(sigpipe) }
}

// epipeRecorder marks an EPIPE from synchronous startup diagnostics.
type epipeRecorder struct {
	writer io.Writer
	broken bool
}

func (w *epipeRecorder) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if errors.Is(err, syscall.EPIPE) {
		w.broken = true
	}
	return n, err
}

func copyOutput(dst io.Writer, src io.ReadCloser, done chan<- error) {
	_, err := io.Copy(dst, src)
	if err != nil {
		// A broken output consumer must not prevent the child from exiting.
		_, _ = io.Copy(io.Discard, src)
	}
	_ = src.Close()
	done <- err
}

func signalCode(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

func testEnvironment(work, cacheDir string) []string {
	env := os.Environ()
	for key, value := range map[string]string{
		"TMPDIR": work, "TMP": work, "TEMP": work, "GOTMPDIR": work,
		"GOCACHE": cacheDir, "GOCACHEPROG": "", "CHORD_TEST_RUNNER_ACTIVE": "1",
	} {
		env = slices.DeleteFunc(env, func(entry string) bool {
			return strings.HasPrefix(entry, key+"=")
		})
		env = append(env, key+"="+value)
	}
	return env
}

func trimBuildCache(cache *buildcache.Cache, diagnostics io.Writer) {
	result, err := cache.TrimWithOwnerProbe(cacheOwnerGone)
	reportCacheTrimResult(result, err, diagnostics)
}

func reportCacheTrimResult(result buildcache.Result, err error, diagnostics io.Writer) {
	if err != nil {
		fmt.Fprintln(diagnostics, "test-runner: cache cleanup:", err)
	}
	switch {
	case result.RegistryBusy:
		return
	case result.Users > 0:
		fmt.Fprintf(diagnostics, "test-runner: cache trim skipped: %d registered cache user(s)\n", result.Users)
	case result.Removed > 0:
		fmt.Fprintf(diagnostics, "test-runner: removed %.2f GiB of cache entries (%d entries), %.2f GiB retained\n",
			float64(result.Before-result.After)/(1<<30), result.Removed, float64(result.After)/(1<<30))
	}
	if result.Reaped > 0 {
		fmt.Fprintf(diagnostics, "test-runner: removed %d stale build cache usage record(s)\n", result.Reaped)
	}
	if result.OverBudget {
		fmt.Fprintln(diagnostics, "test-runner: cache remains over budget after cleanup")
	}
	if result.LowSpace {
		fmt.Fprintln(diagnostics, "test-runner:", cacheVolumeLow)
	}
}
