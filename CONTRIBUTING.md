# Contributing to Chord

Thanks for your interest in contributing!

This repository is intended for open-source contributors. Development can be done with standard Go tooling.

## Prerequisites

- Go 1.27.5+
- Go quality tools:

```bash
go install golang.org/x/tools/cmd/goimports@latest
go install honnef.co/go/tools/cmd/staticcheck@latest
```

`make gopls-check` installs its own pinned gopls, so no manual gopls install is required for the gates.

## Build

```bash
go build ./...
make build
```

`go build ./...` checks that every package compiles; `make build` writes `./chord` with cgo disabled, `-trimpath`, and stripped symbols.
`make build-fast` is a separate entry point with the same build command and
output; it uses the same default Go temp route as `make build`. It does not
auto-select the memory-backed temp directory used by `make test-fast`. It
respects your OS temp setting: on Unix, an explicit `TMPDIR` chooses the parent
directory; on Windows, the inherited native `TMP`/`TEMP` pass through. Neither
command inspects physical media, so a temp directory you point at RAM stays in
use.

## Homebrew releases

Pushing a stable `vX.Y.Z` tag builds and publishes the release archives. The release
workflow reuses a successful push CI run for the tagged commit and runs CI itself only
when none exists, so push `main` and wait for its CI before pushing the tag. The release
notes are the tag's section of `CHANGELOG.md`, followed by GitHub's generated compare
link; a tag without a non-empty section fails before CI runs. After the
release job succeeds, `homebrew.yml` generates the formula from
`scripts/homebrew/chord.rb.erb` and the release's `SHA256SUMS`. It installs and tests
the candidate on macOS and Linux, on both ARM64 and x86_64, before committing it
directly to `keakon/homebrew-tap`'s `main` branch.

Set `HOMEBREW_TAP_TOKEN` in this repository to a fine-grained token with Contents
read/write access only to `keakon/homebrew-tap`. Pull requests permission is not
needed. The tap's branch rules must permit this identity to push to `main`.
Only the final publishing job uses this token.

To retry a tap update without rebuilding the release:

```bash
gh workflow run homebrew.yml --repo keakon/chord --ref main -f tag=v0.8.2
```

Replace the tag with the published stable version. Drafts, prereleases, older
releases, and versions already installed in the tap are skipped. Validation
failures leave the tap unchanged. A concurrent push fails without overwriting
remote changes; rerun the workflow to validate and publish against the new state.

Changes to formula installation or tests belong in the template and the tap's
current formula. Verify the generator and publishing behavior with:

```bash
ruby scripts/test_homebrew.rb
```

## Git Hooks Setup (Required)

After cloning the repository, enable commit hooks:

```bash
./scripts/setup-git-hooks.sh
```

This configures `core.hooksPath` to use `.githooks/` and ensures:

- `pre-commit` rejects staged paths ignored by the staged repository rules
- `pre-commit` automatically runs `goimports` and `gofmt` on staged `.go` files
- `pre-push` runs `make preflight` (formatting, dependency, vet, staticcheck, gopls, modernize, deadcode, and test gates) before pushing. Formatting and dependency checks run first; the static analysis gates then run in the background beside the tests, and their output is printed as one block when they finish. The test gate runs the `make test-fast` command without `GO_TESTFLAGS`, so it uses a memory-backed temp dir when one is available (see below). Its deadcode gate covers the host target; the other baselines are checked by CI. The hook looks at the commits the push adds. A push that adds none (for example a tag on a commit the remote already has) runs no checks. When the new commits change only documentation (the paths Go CI ignores) or repository tooling that no Go gate reads (`.github/`, `.githooks/`, `assets/`, and helper scripts other than the ones `make preflight` runs), the hook skips `make preflight`: documentation changes run `make docs-check`, `make docs-examples-check`, and markdownlint, script or hook changes run `make resource-scripts-check`, and workflow changes run `actionlint` when it is installed. Go files, `go.mod`, the `Makefile`, the deadcode baselines, and the scripts behind the Go gates keep the full gate. With the full gate, `make resource-scripts-check` runs only when the push changes `scripts/`, `.githooks/`, or the `Makefile`.

`pre-commit` refuses to format and re-stage a Go file that also has unstaged changes, because that would sweep hunks belonging to other work into the commit. When you deliberately want to commit only the staged hunks of such a file, pass the override on the command line for that one command:

```bash
CHORD_PARTIAL_STAGE_OK=1 git commit
```

The staged content is still checked: it must already match `goimports` + `gofmt` output. Do not export the variable into your shell — a permanently set override silently skips the re-stage protection for every later commit.

Verify the setup:

```bash
git config --get core.hooksPath  # should output: .githooks
```

**Why is this required?** Without proper hook configuration, code formatting won't be automatically applied, leading to CI failures and inconsistent formatting across commits.

## Recovering from a stale `index.lock`

Concurrent git writes, an interrupted commit, or a killed hook can leave `.git/index.lock` behind, after which every git write fails with "index.lock: File exists". Do not delete the lock by hand: a live process may still own it, and removing its lock corrupts the index.

```bash
scripts/git_index_lock.sh check   # print evidence and verdict; read-only
scripts/git_index_lock.sh clean   # remove the lock only when verdict is stale
```

`check` reports `absent`, `live`, `stale`, or `unknown` with the holder PIDs and lock age. `clean` refuses anything but `stale` and re-checks before unlinking. For read-only commands, `GIT_OPTIONAL_LOCKS=0 git status` avoids taking the index lock at all. Run `bash scripts/test_git_index_lock.sh` after changing the helper.

## Run

```bash
go run ./cmd/chord/
```

## Test

Before submitting a PR, run the same entry point CI uses locally:

```bash
make ci
# or, for the test/coverage job only:
scripts/check_ci_local.sh
```

The Makefile targets mirror CI and should be preferred over copying individual commands by hand. Useful focused targets:

```bash
make preflight     # Same Go gates as the pre-push hook; docs and script self-tests depend on changed paths.
make fmt-check
make deps-check
make vuln-check   # Reachable stdlib and dependency vulnerabilities (also in CI).
make test-cover    # CI requires total coverage >= 80.0%.
make race-fast     # Race gate through the managed cache runner without the automatic RAM temp resolver.
make race          # Same race gate and temp path via the CI entry script.
make stress        # Full lifecycle repetition and resource-leak checks.
make vet
make staticcheck
make gopls-check
make modernize-check
make deadcode-check
make docs-check
make docs-examples-check
```

### RAM disk policy

Use a RAM disk only for bounded, short-lived, reproducible temp/build scratch
that can be regenerated from the checkout, and only where end-to-end
measurements show a material gain. Keep persistent, reusable state on disk by
default: `GOCACHE`, `GOPLSCACHE`, `GOMODCACHE`, tool installations, and user
data. RAM-backed storage keeps consuming memory while it is mounted, so it can
aggravate memory pressure; spare mounted space is not a reason to move a cache
there. On the measured machine, a warm-cache A/B of gopls v0.24.0 with four
workers alternated three checks each with the cache on SSD and on a RAM disk.
All six checks passed; the SSD median was 18.31 s and the RAM median was
17.93 s, a 0.38 s (about 2.1%) difference that does not justify placing this
persistent cache in memory. System caching may affect the difference; treat it
as a local reference, not a prediction for other hardware or cold caches.

`make build` and `make build-fast` build through the same default temp route
selected by Go from the OS temp setting. They never call the automatic
`test-fast` RAM resolver and do not inspect physical media, so an explicitly
chosen temp directory may itself be RAM-backed. A comparison in separate copies
of the same `git archive HEAD` source snapshot, two runs each in alternating
order with a warm Go build cache, found no end-to-end gain from RAM scratch;
both produced byte-identical binaries. Cold builds were not measured, so this
local result does not establish cold-build performance.

The test temp tree described in
[Speeding up local test runs](#speeding-up-local-test-runs) is the only measured
exception: the suite's durable, fsync-heavy writes dominate wall time, and a
memory-backed `TMPDIR` removes that latency for the test code paths. The same
fsync calls and durability checks still execute, but this does not make the
underlying filesystem's persistence or semantics equivalent: temporary files
last only as long as the chosen memory-backed filesystem remains mounted, and
I/O errors, filesystem quirks, capacity limits, and `noexec` mounts can still
differ. Build scratch does not use this exception: `make build` and
`make build-fast` keep Go's default temp route under the OS temp setting, and
the warm-build A/B above found no end-to-end gain from RAM scratch. They do not
inspect physical media. Capacity checks and disk-backed fallback remain
required for the test temp tree used by `make test-fast`, which stays the only
measured exception. Any new RAM-disk use needs its own end-to-end measurement;
availability or a mounted volume alone does not justify it.

### Speeding up local test runs

The suite spends most of its wall time in durable persistence: every state write
fsyncs, which costs milliseconds on a real disk and does not scale with
parallelism. Running its temp dir on a memory-backed filesystem cuts that
latency while keeping the same code paths and the same durability checks
executing. `internal/agent`, the slowest package, drops from ~70s to ~20s.

Only `make test-fast` uses a memory-backed temp directory when one is available
and otherwise falls back to the default temp dir. `make build-fast` produces
the same release-style `chord` binary as `make build` from the same default
temp route; `make race-fast` keeps the managed cache runner but also uses the
default temp route. These targets do not call `scripts/test_tmpdir.sh` and do
not inspect physical media. They respect your OS temp setting: on Unix, an
explicit `TMPDIR` chooses the parent directory for managed work; on Windows,
the inherited native `TMP`/`TEMP` pass through. That location may itself be
RAM-backed:

```bash
make test-fast
make test-fast PKGS=./internal/agent
make test-fast PKGS=./internal/agent GO_TESTFLAGS="-run 'Compaction|Memory' -v"
make test-fast PKGS=./internal/analytics GO_TESTFLAGS="-run '^TestSpeedSampleScopeSeparatesSessionAndAgent$' -count=1"
```

`GO_TESTFLAGS` adds flags to the `go test` command of `make test` and
`make test-fast`. It accepts shell-quoted arguments, including regular
expressions with literal `$` anchors. `make preflight` (and so the pre-push
hook) clears both exported values and command-line assignments.

`scripts/test_tmpdir.sh` checks these locations in order:

1. `CHORD_TEST_TMPDIR`, for example `export CHORD_TEST_TMPDIR=/dev/shm`
2. `.chord/test-tmpdir`, an untracked repo-local file whose first non-comment line is the path
3. the platform default: `/dev/shm` on Linux, or a reused-or-created APFS RAM disk on macOS

On macOS, the helper reuses the managed `/Volumes/ChordTestRam` path only after
confirming it is a mountpoint. If it is absent or is an empty unmounted
directory, an attached volume matching the shared owner file is restored before
another disk is created. Nonempty or unverifiable paths are left untouched, and
an unmounted directory there without a matching attached volume blocks creation
of a new shared disk; only root can remove it. Custom paths are still used only when they already
exist; the helper never formats or mounts them. Linux only checks an existing
tmpfs and never runs mount or format commands. `scripts/test_tmpdir.sh --ensure` returns only a verified
memory-backed directory with writable, executable access and sufficient free
space; it never falls back to disk and is intended for shell wrappers that want
to prepare the managed macOS mount before starting Chord.

When the automatically selected RAM disk has less than 1 GiB free (or a
quarter of its capacity, whichever is smaller), the runner first tries to
reclaim its idle workspace there. If space is still low, it uses a writable,
executable temporary directory on a separate disk-backed filesystem with
enough free space. On macOS, the fallback skips RAM-backed APFS volumes even
when they are mounted separately.
This check does not override an explicitly configured, usable test directory
or reserve space for builds that start later.

Size it for Go's build scratch, not only the tests. `go test ./...` keeps its
work directory (`$TMPDIR/go-build*`, including each test binary) on the same
filesystem; with a warm Go build cache that peaks a few hundred MiB, but on a
cold cache the same run writes every compiled package archive into that
directory and can exceed 1 GiB. The tests' own temporary files are negligible.
The helper creates a 4 GiB RAM disk on macOS. Its backing memory grows as blocks
are written; deleting files frees filesystem space but does not necessarily
return that memory to the system. Repeated writes and deletes can therefore
leave `diskimages-helper` using much more memory than the remaining files.
A small disk fails with `no space left on device` while building.

On Unix, managed build and test commands create a
`chord-test-runs/run-<id>` directory for each command. The runner keeps that
run's supervision receipts and locks there. It normally sets `TMPDIR`, `TMP`, `TEMP`,
and `GOTMPDIR` to the stable shared work root `chord-test-runs/work`, so Go
test-result caching can reuse unchanged packages. If earlier runs cannot be
reaped, it uses a separate `work-isolated-<digest>` path derived from their run
IDs. That path stays stable while the unresolved set stays the same, and
changes if another run becomes unresolved; this preserves result caching
without sharing scratch with a possibly live old process. `make test-fast`
selects the memory-backed test temp tree as the base; the other managed
commands, including `make build`, `make build-fast`, and `make race-fast`, let
the runner's `os.TempDir()` choose the base from the caller's environment
(explicit `TMPDIR` when set, otherwise the platform default) and never invoke
the RAM resolver. No command inspects physical media, so that base may itself
be RAM-backed. The Go build cache stays separate.

Concurrent runs normally share the work root while keeping their own run
directories. The last run to exit removes the shared work root
when no other run directory remains. The isolated work roots are also swept
once no run directory remains. A later run recreates the shared root or
reuses the isolated path for the same unresolved run IDs. If the runner is
killed, its supervisor attempts to remove the run's records as soon as it
proves the process group exited and both output streams reached EOF. A busy
lock or failed cleanup leaves the records for a later startup or an explicit
reclamation command to retry. Work roots remain until every run is recorded
as exited or reclaimed.

On Windows, managed commands run directly. `--default-temp` preserves the
inherited `TMP`, `TEMP`, and `GOTMPDIR`. `make test-fast` sets `TMPDIR`, `TMP`,
`TEMP`, and `GOTMPDIR` only when `scripts/test_tmpdir.sh` selects a directory;
when it selects none, the native `TMP`/`TEMP` environment stays in effect.

To reclaim runner-owned work explicitly without starting tests, run:

```bash
bash scripts/run_tests.sh --reclaim-work
bash scripts/run_tests.sh --reclaim-work /absolute/path/to/test-temp-root
```

Without a path, the command uses an existing directory selected by
`scripts/test_tmpdir.sh --existing`; if none exists, it reports that there is
nothing to reclaim and exits successfully. An explicit path must be absolute.
The command invokes the runner's existing reclamation logic only. It does not
create or probe a RAM volume, eject a disk, start tests, or remove unowned or
unverified work. Recheck free space with `df -h <test-temp-root>` when needed.
It can reclaim proven orphan work from managed build and test runs under the
given root, including `build-fast`, `test-fast`, and `race-fast`; runs without
cleanup proof remain untouched.

Scratch written directly under the test temp directory by other producers
(gopls, test binaries, or a shell that exported `TMPDIR`) is not runner-owned
and is never touched by `--reclaim-work`. To inspect and optionally clear that
kind of leftover, use the companion sweep:

```bash
bash scripts/sweep_test_tmpdir.sh                         # dry run
bash scripts/sweep_test_tmpdir.sh --apply                 # remove selected entries
bash scripts/sweep_test_tmpdir.sh --days 3 --apply /absolute/test-temp-root
bash scripts/sweep_test_tmpdir.sh --patterns-file /path/to/globs --apply
```

Without a root it uses the directory selected by
`scripts/test_tmpdir.sh --existing`; an explicit root must be absolute. The
default selection is at least one day old and limited to a built-in set of
known scratch patterns; `--patterns-file` replaces that set with one shell glob
per line. Protected system and runner directories (`chord-test-runs`,
`.fseventsd`, `.Trashes`), entries still open by a process, and logs whose gopls
pid is alive are skipped. Each run prints the selection counts and a manifest
path. Dry-run never deletes; `--apply` removes in small verified batches and
stops on the first failure. Deleting scratch frees filesystem space, but the
volume's backing memory is released only when the disk is ejected.

The runner executable is built for the host and cached under
`GOCACHE/chord-test-runner` before the test workspace is created.
Each build ID has its own executable path, so concurrent worktrees keep using
the supervisor from the same build. A file lock protects each build while a
runner uses it. Cleanup keeps the most recently used build across all worktrees
and any builds still in use; it runs when a runner selects or releases a build.
The bootstrap compilation uses its private build directory for scratch space
before the runner can check the test volume. It is not supervised by the runner
it is building.

On Unix, project build and test commands share a build cache at
`~/Library/Caches/chord/build-cache/go-build` on macOS, or
`${XDG_CACHE_HOME:-$HOME/.cache}/chord/build-cache/go-build` on Linux.
This applies to `make test`, `test-fast`, `race`, `race-fast`, `test-cover`,
`stress`, and `bench-tui`, including their directly invoked scripts, and to
`make build`, `build-fast`, `vet`, `staticcheck`, `gopls-install`, `gopls-check`,
`modernize-check`, and `deadcode-check`.
They append `-trimpath` to the existing `GOFLAGS`, so identical sources and
compiler settings reuse compiled packages across worktrees. Race and coverage
builds still have separate artifacts. The first run warms this cache; raw Go
commands and editors continue using their configured cache.

The runner registers cache use before launching the command. After the last
user finishes, cleanup counts ordinary Go cache files and cached executable
directories. Above 8 GiB of logical file data, it removes the oldest entries
until at most 6 GiB remains. On macOS and Linux, it also starts eviction below
that budget when the cache's own filesystem has less than 1 GiB free or a
quarter of its capacity free, whichever is smaller. It checks actual free
space as it deletes and stops when the applicable targets are met or there
are no eligible entries left. File modification time approximates last use:
Go updates it at most once an hour. Active commands can temporarily exceed
the budget. Fuzz corpora, tool installations, and the separate module download
cache (`GOMODCACHE`) are left alone. The build cache normally lives on disk;
evicting entries there does not free space on a separate RAM disk.

At startup and when a run ends, the runner also removes usage records whose
owner no longer exists, then scans the idle cache when records were removed or
the cache volume is low on space.

Usage records survive a killed runner. Its supervisor releases them only after
proving command cleanup and then attempts cache eviction, even if the runner
has exited. An unproven cleanup retains its record under
`chord/build-cache/users`, blocks automatic cache eviction, and leaves later
builds usable. The runner reports its retained record's path when it exits.
A skipped trim can also mean another command is still running.
On macOS and Linux, usage records include the system boot identifier and the
run directory. Cleanup removes records from a different boot before checking
whether the cache is idle. Records with a missing, unreadable, or old-format
identity remain protected regardless of age; verify that no command uses them
before removing such a record manually.
Current-boot records are probed only through their recorded run directory. A
record stays protected while its `active.lock` is held or the directory is
missing. Without a supervisor receipt, an automatic cleanup releases the record
after one hour only if the recorded directory exists, is private, names its run,
and its `active.lock` is free. A receipt that does not prove cleanup keeps the
record protected for 72 hours and releases it only when its recorded process
group is proven gone; complete cleanup evidence releases it immediately.
Run `bash scripts/run_tests.sh --cache-status` to inspect logical cache size,
record boot state and age, and each recorded run's state. The size is
approximate while registered or unverified users may still be writing. This
read-only command does not probe or create the test temporary directory.
`bash scripts/run_tests.sh --cache-trim` explicitly applies the same idle-only
policy; it does not evict cache entries while any usage record remains. An
exited runner alone does not prove its descendants have stopped.
Run `bash scripts/run_tests.sh --cache-reap` after a supervisor stops unexpectedly.
For the current boot, the command only considers records older than ten minutes
whose recorded run directory exists and whose `active.lock` is free. It requires
a start receipt whose process group has exited; a final receipt also requires
proof that the output pipes closed. The command removes records from previous
boots regardless of age and trims the cache only when no usage records remain.
Do not point unrelated commands at this managed cache: they would bypass the
usage registry. The wrapper overrides `GOCACHE` and disables `GOCACHEPROG` for
its command tree. Existing default-cache data is left untouched.

The runner removes the run directory after the supervised process group exits
and its inherited output pipes close. This also
covers test failures, panics, timeouts, and cancellation with Ctrl-C or
SIGTERM. A separate supervisor continues teardown if the runner is killed.
Missing evidence or open output pipes leave the run directory in place with
a diagnostic. If the runner encounters an error reclaiming a previous run
at startup, it leaves the shared work root alone and sets all four temporary
directory variables to the `chord-test-runs/work-isolated-<digest>` path for
those unresolved runs. An existing work path that is not a private directory
owned by the current user stops the command before it starts. If removing the
work roots fails, the last run directory stays with its removal proof so a
later startup or `--reclaim-work` can retry. A busy lock alone leaves concurrent runs on the
shared path. A failure to clean up the current command makes an otherwise
successful command fail.

Tests must still use `t.TempDir()` and close resources through `t.Cleanup()`.
Processes that detach into another session must have their own shutdown
protocol: a process that also closes inherited output pipes cannot be tracked
through the supervised group or those pipes. Files written outside the test
workspace are the test's responsibility. Direct Go commands and non-Unix hosts
do not use this supervisor; interruption can skip their test cleanup.

The shared RAM disk stays mounted between runs. Automatic reclamation frees
space used by managed work while leaving the shared disk mounted. Files outside
the runner's managed directories are left alone; remove only expired scratch
with the sweep above after confirming its users have exited. Do not eject or
destroy the shared volume just to reclaim space: other agents may still be
using it. `scripts/test_tmpdir.sh --destroy` is reserved for a disk this helper
created and only after every user has stopped; the ownership check verifies
which disk the helper created, not whether other processes still need it. It
also ejects an attached-but-unmounted volume whose owner record still matches,
and refuses to eject a mismatched or unrecorded volume. The next
`make test-fast` restores that volume when it is still attached, or creates a
new disk when it is gone.

To create one yourself:

- **Linux**: `/dev/shm` is already a tmpfs, so `TMPDIR=/dev/shm` works — provided it allows executing files (Go runs the test binary from there) and has room; containers mount it `noexec` and only 64 MiB, so check with `findmnt /dev/shm` first. A dedicated tmpfs (`sudo mount -t tmpfs -o size=2g,exec tmpfs /mnt/ram`) is equivalent.
- **macOS**: `scripts/test_tmpdir.sh` reuses `/Volumes/ChordTestRam` only after confirming it is mounted and it has enough free space, is writable, and allows exec. Low space alone never triggers creation of another RAM disk. Both the Chord and chord-gateway helpers use the same owner record under `~/Library/Caches/chord-test-tmpdir`; the record stores the device, volume UUID, parent disk, and attached physical store. When the mount is absent or an empty unmounted directory and the record matches an attached volume that is not mounted (including its `ram://` image origin), the helper mounts that volume instead of attaching another disk: a plain `diskutil mount` lets Disk Arbitration recreate the absent path, because only root can create directories under `/Volumes`, and `diskutil mount -mountPoint` mounts over an existing empty directory. Nonempty or unverifiable paths are left untouched. If an unmounted directory remains at `/Volumes/ChordTestRam` with no owned volume to restore, the helper falls back to a disk temp directory instead of creating a disk that Disk Arbitration would mount elsewhere; once nothing uses it, remove it with `sudo rmdir /Volumes/ChordTestRam`. If mounting at an absent path fails, it verifies the volume still matches, ejects the stale owned volume, and only then creates a replacement; a failed mount over an existing directory leaves the volume attached and falls back, because the directory would block a replacement too; if ejecting fails or another volume appears, it falls back without attaching more disks. A shared lock under the owner directory serializes recovery, creation, and destruction across sessions. Stale-owner cleanup uses a second guard so concurrent reapers cannot move a replacement lock. A SIGKILL during stale-owner cleanup can leave the guard behind; after confirming no temp-dir helper is running, remove `test-tmpdir.lock.reaper` and any stale `test-tmpdir.lock` under the owner directory before retrying. `--destroy` ejects the recorded physical store only when the mounted or attached-unmounted volume still matches the first three fields and the store still backs the parent; a mount without a record is reused but left in place by `--destroy`, and a missing mount with no owner record is a no-op. When the disk just attached cannot be confirmed as the one at `/Volumes/ChordTestRam`, the helper leaves the shared mount untouched and switches to a private `/Volumes/ChordTestRam-<pid>-<random>` disk. It ejects the first disk it attached only if it can verify that the shared mount does not use it. Otherwise it leaves that disk attached and prints a manual `diskutil eject` command. If writing the owner record fails, the shared mount stays in use and the warning gives a manual command; `--destroy` refuses an unverified mount.

  `make test-fast` automatically releases only a private disk created and
  identified by that invocation, after confirming command cleanup and
  rechecking the disk identity. It does not eject a disk backing an inherited
  or fallback directory. If cleanup or identity cannot be confirmed, or the
  runner is killed, the private disk may stay mounted. Verify the disk and make
  sure its users have exited before running
  `scripts/test_tmpdir.sh --release <dir>`. This command never ejects the
  shared mount.

  Set `CHORD_TEST_PRIVATE_RAMDISK=1` to make a managed `make test-fast`
  invocation create its own private APFS RAM disk rather than reuse
  `CHORD_TEST_TMPDIR`, `.chord/test-tmpdir`, or the shared mount. The mode
  applies only on macOS through the managed test runner; direct calls to
  `scripts/test_tmpdir.sh` keep their existing selection.
  Creating a fresh disk for each invocation adds mount overhead and changes the
  temp path, which can reduce Go test-result cache hits. If creation or
  ownership verification fails, the runner selects a verified disk-backed
  fallback instead of inheriting a configured RAM directory. Automatic eject
  requires verified cleanup and disk identity; killing the foreground runner
  with `SIGKILL` does not guarantee that a private disk is ejected.

  For example, set the variable on a single command:

  ```bash
  CHORD_TEST_PRIVATE_RAMDISK=1 make test-fast
  ```

  To create a disk by hand:

  ```bash
  dev=$(hdiutil attach -nomount ram://8388608 | awk '{print $1}')
  diskutil erasevolume APFS ChordTestRam "$dev"   # APFS, not HFS+
  ```

  Use APFS: HFS+ timestamps have one-second granularity, which breaks tests that detect an external edit by mtime. A manually created disk has no owner record, so keep `$dev` and eject it with `diskutil eject "$dev"`; `scripts/test_tmpdir.sh --destroy` refuses to eject unverified mounts.

  The helper never formats or mounts a path set in `CHORD_TEST_TMPDIR`; it uses
  that directory as is, even when it is on disk. To put a RAM disk there, mount
  one at that path yourself:

  ```bash
  dev=$(hdiutil attach -nomount ram://8388608 | awk '{print $1; exit}')
  diskutil erasevolume APFS ChordTestRamCustom "$dev"
  vol=$(diskutil info /Volumes/ChordTestRamCustom | awk -F': *' '/Device Node/ {print $2; exit}')
  diskutil unmount "$vol"
  mkdir -p "$CHORD_TEST_TMPDIR"
  diskutil mount -mountPoint "$CHORD_TEST_TMPDIR" "$vol"
  ```

  `scripts/test_tmpdir.sh --destroy` does not manage that disk; after its users
  exit, eject it with `diskutil eject "$dev"`.

Run `scripts/test_tmpdir_ownership.sh` after changing the helper's ownership behavior.

- **Windows**: there is no built-in memory filesystem, and Go reads `TMP`/`TEMP`, not `TMPDIR`. Either install a RAM-disk tool and point `TMP`/`TEMP` at it, or point them at a fast SSD. `make test-fast` exports `TMPDIR`, `TMP`, `TEMP`, and `GOTMPDIR` together only when `scripts/test_tmpdir.sh` selects a directory, so the same path works under Git Bash; when it selects none, the native `TMP`/`TEMP` stay in effect.

Keep `TMPDIR`, `TMP`, `TEMP`, and `GOTMPDIR` scoped to test commands. Exporting them for the
shell that launches Chord also puts Chord's own temporary files and its
subprocesses' files on the test disk; `chord doctor config` warns when one of
these variables is inherited and points at the test RAM disk. Managed targets
set these variables for the command only; of the Makefile shortcuts, only
`make test-fast` selects the memory-backed test tree.

Any other test entry point can reuse the directory by prefixing the variable, for example:

```bash
TMPDIR=$(scripts/test_tmpdir.sh) make test-cover
```

`make gopls-check` installs the pinned `GOPLS_VERSION` once into the Go build cache, builds it for the host platform, and selects production, cgo, internal-test, and external-test files with `go list` for the current `GOOS`/`GOARCH`. Update `GOPLS_VERSION` in the Makefile deliberately when adopting a newer analyzer release; do not replace the pinned version with `@latest`, because new releases may add checks and fail the existing baseline. The gate fails on diagnostics even when gopls exits successfully, as well as on package-loading or tool failures. CI checks linux/amd64, darwin/arm64, and windows/amd64; other operating systems are outside this gate. To check another supported target locally, run `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 make gopls-check`. Python 3 is required to read the package metadata. Run `scripts/test_gopls_check.sh` after changing the gate.

`make modernize-check` runs the pinned `golang.org/x/tools/go/analysis/passes/modernize` command across production and test code. Update `MODERNIZE_VERSION` in the Makefile deliberately when adopting a newer analyzer release; do not replace the pinned version with `@latest`, because new releases may add checks and fail the existing baseline.

`make deadcode-check` compares the symbols that are unreachable from the production entry points against the baselines in `scripts/deadcode-baseline/`, one file per analyzed `GOOS/GOARCH`. CI checks every baseline — linux/amd64, windows/amd64, and darwin/arm64 — by pointing `GOOS`/`GOARCH` at each target from one runner; a local run analyzes the host platform unless the environment selects another. Reachability is a whole-program property, so the vet, staticcheck, and gopls gates stay silent on a symbol that only test code still references; `pre-push` runs this check for the host target, and `GOOS=windows GOARCH=amd64 make deadcode-check` covers another target. A new unreachable symbol fails the gate: remove it, or accept it in a dedicated commit. `CHORD_DEADCODE_UPDATE=1 scripts/check_deadcode.sh` edits the target's baseline in place: it keeps the comments and the order of existing entries, drops symbols that are no longer reported, and appends new ones under the `# --- unclassified: needs classification and reason ---` marker. The gate keeps failing until you move each of them into a group whose comment gives the classification and a reason. The update also warns about group comments left without symbols, so delete or rewrite those by hand. Removing symbols shrinks the baseline, so cleanup commits carry their own baseline updates.

`make race-fast` is the local default. It delegates to
`scripts/check_ci_race.sh`, the same entry point used by GitHub Actions, through
the managed cache runner. It uses the default temp route selected by Go from
the OS temp setting, not the memory-backed test tree selected by
`make test-fast`; it does not inspect physical media. In addition to
`go test -race`, that script rejects unexpected stderr and leaked runtime or
interactive output. You can pass a focused package set through `PKGS`, for
example:

```bash
make race-fast PKGS=./internal/tui
```

`make race` invokes the same script, so both use the same gate, managed cache
runner, and default temp route; only the Makefile entry point differs.

If your changes touch TUI performance-critical paths, also run the checks in [Performance-sensitive changes](#performance-sensitive-changes).

The ordinary takeover tests cover successful saves, retryable failures and resource
release with a small number of repetitions. `make stress` runs all 200 takeover
cycles, 100 listener start/stop cycles, and the high-volume concurrent recovery
writes under the race detector, using `scripts/check_ci_stress.sh` and the ordinary
race gate's output checks.
Both `make ci` and GitHub Actions include the full stress workload, with Actions
running it in a separate job. `CHORD_TEST_STRESS=1` also enables the full
workload when invoking the selected tests directly.

The LSP package runs real gopls round trips when `gopls` is installed. For a
focused check without starting language servers, use `go test -short ./internal/lsp`.
The ordinary test and CI commands keep these checks enabled; short mode is not
a substitute for complete verification before submitting changes.

The Pyright and upstream model catalog integration tests require explicit opt-in.
To run the real Pyright LSP integration test locally, install `pyright-langserver` and run:

```bash
CHORD_RUN_REAL_PYRIGHT_TESTS=1 go test ./internal/tools -run Pyright
```

To compare the embedded catalog with its pinned upstream tag, run the optional
model catalog integration test:

```bash
CHORD_RUN_MODELCATALOG_INTEGRATION_TESTS=1 go test ./internal/modelcatalog/refresh -run '^TestPinnedCatalogRepository$' -count=1
```

This clones the repository and tag recorded in the embedded snapshot into a
temporary directory. To use a local checkout, set
`CHORD_MODELCATALOG_TEST_CONFIG` to a YAML file containing `local_path`. Relative
paths resolve against that file's directory. An empty or absent local path
uses the recorded upstream; a nonexistent checkout also falls back to cloning
upstream. The test never modifies the configured checkout. A supplied config
file must exist and contain valid keys. Default unit tests create temporary
fixture repositories and require neither this config nor network access.
An existing checkout must contain the pinned tag; a missing tag fails rather
than silently falling back to network access. GitHub Actions provides the
manual **Model catalog integration** workflow for the upstream clone path;
normal push and pull request CI uses only the offline fixture tests.

```yaml
local_path: ./catalog-checkout
```

Pre-push checks a local chord-models checkout when one is present and prints a
non-blocking reminder if it has a newer catalog tag than the embedded snapshot.
The default location is a sibling `../chord-models`; set `CHORD_MODELS_DIR` for
another path. A missing or unrelated checkout is ignored. The check only sees
tags already fetched in that checkout, so fetch tags in chord-models to
discover newer releases. Run `make model-catalog-check` at any time, or set
`CHORD_SKIP_MODEL_CATALOG_CHECK=1` to silence the reminder.

#### Caching test results

`make test-fast` does not pass `-count=1`: `go test` caches each package's
result keyed by content, covering the sources of the package's dependency
graph, the environment variables the test reads through `os.Getenv`, and the
files it reads. With a stable `TMPDIR`, unchanged packages report `(cached)`
and Go reruns changed packages automatically. On an unchanged tree,
`internal/agent` drops from ~67s to ~3s. When a cleanup error forces a
per-run work directory, tests that read the temporary path can miss the cache.

To force every selected package to run again, use `make test`, which keeps
`-count=1`, or `make test-fast GO_TESTFLAGS=-count=1`. A flaky test
stays pinned to its cached result while its inputs are unchanged; CI always
runs cold and catches it there.

Tests that bypass `t.TempDir()` and call `os.TempDir()` directly must not use
fixed file names in the shared work root, which concurrent and consecutive
runs share.

## Performance-sensitive changes

LLM stream replay uses an explicit corpus directory. Point it at a session's
`dumps/llm` directory or a directory containing selected LLM dump JSON files:

```bash
CHORD_SSE_BENCH_DUMPS=/absolute/path/to/dumps/llm \
  bash scripts/run_tests.sh go test ./internal/llm -run '^$' \
  -bench '^BenchmarkSSEParseReplay$' -benchmem -benchtime=100ms -count=3
```

Without `CHORD_SSE_BENCH_DUMPS`, replay is skipped and fixed-fixture benchmarks
remain available. An explicit corpus that is missing, empty, malformed, or
cannot replay fails the benchmark. Keep private dump contents out of commits.

`./scripts/bench_tui_regression.sh` is the canonical validation entry point for TUI hot paths — it combines correctness tests, alloc guards, and the stable micro-benchmark set, and accepts two result files for a `benchstat` comparison:

```bash
./scripts/bench_tui_regression.sh
./scripts/bench_tui_regression.sh ./old.txt ./new.txt   # benchstat compare
```

For a quick focused loop while iterating on streaming or rendering, run the benchmarks closest to the path you are changing, for example:

```bash
go test ./internal/tui -run '^$' -bench 'BenchmarkStream.*|BenchmarkRender.*|BenchmarkModelViewCached' -benchmem -benchtime=1x
```

To make sure every TUI benchmark case completes without turning the check into a multi-minute stability run, use a single-iteration scan:

```bash
go test ./internal/tui -run '^$' -bench=Benchmark -benchmem -benchtime=1x -count=1
```

Do not use bare `go test ./internal/tui -bench=Benchmark -benchmem` as a routine check. Go will run the package tests first and then adapt every benchmark case toward roughly one second. This package also contains cold-render, spill-I/O, paced/sleep, and end-to-end benchmarks, so the unbounded command can take several minutes even when nothing is stuck.

For a broader but bounded comparison, start with:

```bash
CHORD_BENCH_FULL=1 CHORD_BENCH_TIME=100ms ./scripts/bench_tui_regression.sh
```

Raise `CHORD_BENCH_TIME` to `1s` or more only for release checks, benchstat-quality comparisons, or when the shorter run is too noisy. Keep benchmarks with real sleeps, I/O, large fixture construction, or expensive setup outside the default stable micro-benchmark set; the default smoke path should remain comfortably below one minute. The regression script keeps benchmarks whose per-round setup runs with the timer stopped in a separate paced group that always uses a fixed iteration count, so raising `CHORD_BENCH_TIME` never inflates their wall-clock cost; add new benchmarks of that shape to `PACED_BENCH_PATTERN` in the script rather than to the stable sets.

Growing-card and large-card window benchmarks also run once per case,
independently of `CHORD_BENCH_TIME`. Smoke covers 64 streaming paragraphs and
1,024-paragraph cards; full mode includes the 256-paragraph streaming and
8,192-paragraph card cases.

When benchmark results do not explain real CPU usage, collect a profile during the problematic interaction:

```bash
CHORD_PPROF_PORT=6060 chord
go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=15
```

Interpreting common hotspots:

- `bubbletea.(*Program).render`, terminal writes, or renderer cell output: redraws are too frequent, or stream events are too fragmented.
- Markdown / glamour / goldmark functions during active streaming: the cheap streaming path is being bypassed.
- Viewport measurement, line wrapping, or ANSI width functions: visible-window or line-count caches may be invalidating too often.
- Animation or status tick handlers while nothing changes: stale or duplicate tick chains may be running.

Tuning trade-offs to keep in mind: larger stream micro-batch windows reduce CPU but make text feel less immediate; longer flush cadence reduces redraws but makes streamed output chunkier; more aggressive cache retention improves redraw speed but increases memory, while more aggressive eviction does the opposite. Prefer the smallest change that fixes the measured bottleneck, and keep benchmarks close to the path being optimized.

## Where new files live

Use these rules when adding a new Chord file or directory:

1. Put it in the project root or `.chord/` when users should read or edit it, repository-relative links matter, or it should move with the project. State its Git policy explicitly; a hidden path is not automatically private.
2. Put it in the config home when it is user-owned configuration that applies across projects. Credentials belong here, never in a project directory.
3. Put it in the state directory when Chord owns durable machine state such as history, bookkeeping, locks, checkpoints, or registries. Losing state may lose history or require recovery work.
4. Put it in the cache directory only when deleting it cannot lose user-authored content or durable history and Chord can rebuild it from another source.

Some features need a split layout. Keep portable, human-readable project content in the project tree, but keep high-frequency bookkeeping, locks, and rebuildable indexes in state or cache. Do not duplicate the same authoritative content across layers; each file needs one clear source of truth.

## Scope & style

- Keep PRs small and focused
- Avoid unrelated refactors in the same PR
- When changing behavior, add or update unit/regression tests.
- If tests are impractical for a change, provide clear minimal verification steps in the PR.
- When changing user-facing behavior, CLI flags, configuration, workflows, or documented development commands, update the relevant docs.

## Documentation

- User-facing docs live under `docs/` as bilingual markdown (`*.md` for English, `*_CN.md` for Chinese). They remain readable on GitHub directly.
- A Starlight (Astro) site under `website/` renders the same markdown into the public docs site. Source of truth stays in `docs/`; the site is generated by `scripts/sync-docs.mjs`.

To preview doc changes locally:

```bash
cd website
npm install        # first time only
npm run dev        # http://localhost:4321/chord/
```

To run the docs workflow link check locally, install `lychee` and use the same
scan set as GitHub Actions:

```bash
brew install lychee  # macOS, first time only
lychee --no-progress --cache --max-cache-age 30d --max-concurrency 16 --accept 100..=103,200..=299,403,429,500..=599 --cache-exclude-status 429,500..=599 docs/ README.md README_CN.md CONTRIBUTING.md SECURITY.md CODE_OF_CONDUCT.md
```

`make docs-check` verifies docs consistency; it does not run the `lychee` link checker.

`npm run dev` syncs the source docs once at startup. After editing `docs/`, run `npm run sync` in another terminal under `website/`, or restart the dev server. Do **not** edit the generated `.md` files under `website/src/content/docs/` or its `zh/` directory; edit their sources in `docs/`. The two `index.mdx` landing pages are maintained by hand.

When you add a new top-level page under `docs/`, also list it in:

- `docs/index.md` and `docs/index_CN.md` (the per-section navigation),
- `website/astro.config.mjs` (the Starlight sidebar) — add an entry under the right group with both English label and `zh-CN` translation.

The docs site is automatically built and deployed by `.github/workflows/docs.yml` whenever `docs/`, `website/`, the docs sync/check scripts, or the README / CONTRIBUTING files change on `main`.

## Security

If you discover a security issue, please open a [GitHub security advisory](https://github.com/keakon/chord/security/advisories/new) with reproduction steps and impact details.
