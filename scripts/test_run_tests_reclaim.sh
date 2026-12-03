#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d /tmp/chord-run-tests-reclaim.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/repo"
sandbox="$(cd "$tmp/repo" && pwd -P)"
mkdir -p "$sandbox/scripts" "$sandbox/cmd/test-runner" "$sandbox/.chord" "$sandbox/relative-work" "$tmp/bin" "$tmp/gocache"
cp "$repo_root/scripts/run_tests.sh" "$repo_root/scripts/test_tmpdir.sh" "$sandbox/scripts/"
unset CHORD_TEST_TMPDIR CHORD_TEST_RUNNER_ACTIVE

cat >"$tmp/fake-runner" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" >"$FAKE_RUNNER_ARGS"
exit "${FAKE_RUNNER_EXIT:-0}"
EOF
cat >"$tmp/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$FAKE_GO_LOG"
case "$1" in
	env)
		case "$2" in
			GOFLAGS) printf '%s\n' "${FAKE_GOFLAGS:-}" ;;
			GOHOSTOS) printf '%s\n' "${FAKE_GOHOSTOS:-linux}" ;;
			GOHOSTARCH) printf '%s\n' "${FAKE_GOHOSTARCH:-arm64}" ;;
			GOCACHE) printf '%s\n' "$FAKE_GOCACHE" ;;
			*) exit 2 ;;
		esac
		;;
	build)
		output=""
		while [[ $# -gt 0 ]]; do
			if [[ "$1" == -o ]]; then
				output="$2"
				shift 2
			else
				shift
			fi
		done
		[[ -n "$output" ]] || exit 2
		cp "$FAKE_RUNNER" "$output"
		chmod +x "$output"
		;;
	tool)
		[[ "$2" == buildid ]] || exit 2
		printf 'fake-build-id\n'
		;;
	*)
		exit 2
		;;
esac
EOF
cat >"$tmp/bin/uname" <<'EOF'
#!/usr/bin/env bash
printf 'FreeBSD\n'
EOF
cat >"$tmp/bin/child-command" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$@" >"$FAKE_CHILD_ARGS"
printf '%s\n' "${GOTMPDIR:-unset}" >"$FAKE_CHILD_GOTMPDIR"
EOF
chmod +x "$tmp/fake-runner" "$tmp/bin/go" "$tmp/bin/uname" "$tmp/bin/child-command"

export FAKE_GO_LOG="$tmp/go.log"
export FAKE_RUNNER_ARGS="$tmp/runner.args"
export FAKE_RUNNER="$tmp/fake-runner"
export FAKE_GOCACHE="$tmp/gocache"
export FAKE_CHILD_ARGS="$tmp/child.args"
export FAKE_CHILD_GOTMPDIR="$tmp/child.gotmpdir"
: >"$FAKE_GO_LOG"

run_reclaim() (
	cd "$sandbox"
	PATH="$tmp/bin:$PATH" CHORD_GO="$tmp/bin/go" bash ./scripts/run_tests.sh "$@"
)

recipes="$(make -n -C "$repo_root" GO=go build-fast race-fast test-fast)"
grep -qF 'scripts/run_tests.sh --isolated-build-temp go build' <<<"$recipes" || {
	echo "build-fast does not select isolated build scratch" >&2
	exit 1
}
grep -qF 'scripts/run_tests.sh --isolated-build-temp ./scripts/check_ci_race.sh' <<<"$recipes" || {
	echo "race-fast does not select isolated build scratch" >&2
	exit 1
}
grep -qF 'scripts/run_tests.sh go test ' <<<"$recipes" || {
	echo "test-fast lost the stable-temp runner path" >&2
	exit 1
}
if grep -qF 'scripts/run_tests.sh --isolated-build-temp go test ' <<<"$recipes"; then
	echo "test-fast unexpectedly selects isolated build scratch" >&2
	exit 1
fi

assert_no_bootstrap_dirs() {
	local leftovers
	leftovers="$(find "$FAKE_GOCACHE" -name '.build.*' -print)"
	[[ -z "$leftovers" ]] || {
		echo "reclaim command left bootstrap directories behind: $leftovers" >&2
		exit 1
	}
}

if run_reclaim --reclaim-work relative >"$tmp/invalid.out" 2>"$tmp/invalid.err"; then
	echo "relative reclamation root was accepted" >&2
	exit 1
else
	[[ "$?" == 2 ]] || { echo "relative root did not return usage status 2" >&2; exit 1; }
fi
if run_reclaim --reclaim-work /tmp/base /tmp/extra >"$tmp/extra.out" 2>"$tmp/extra.err"; then
	echo "extra reclamation argument was accepted" >&2
	exit 1
else
	[[ "$?" == 2 ]] || { echo "extra arguments did not return usage status 2" >&2; exit 1; }
fi
[[ ! -s "$FAKE_GO_LOG" ]] || { echo "invalid arguments reached Go before validation" >&2; exit 1; }

reclaim_base="$tmp/explicit-base"
mkdir -p "$reclaim_base"
if ! CHORD_TEST_RUNNER_ACTIVE=1 run_reclaim --reclaim-work "$reclaim_base" \
	>"$tmp/explicit.out" 2>"$tmp/explicit.err"; then
	echo "explicit reclamation failed inside the managed runner" >&2
	cat "$tmp/explicit.err" >&2
	exit 1
fi
[[ "$(cat "$FAKE_RUNNER_ARGS")" == $'--reclaim-work\n'"$reclaim_base" ]] || {
	echo "explicit reclamation did not reach test-runner with the selected absolute root" >&2
	exit 1
}
assert_no_bootstrap_dirs

if FAKE_RUNNER_EXIT=7 run_reclaim --reclaim-work "$reclaim_base" \
	>"$tmp/failure.out" 2>"$tmp/failure.err"; then
	echo "reclamation failure was reported as success" >&2
	exit 1
else
	[[ "$?" == 7 ]] || { echo "reclamation failure status was not propagated" >&2; exit 1; }
fi
assert_no_bootstrap_dirs

printf 'relative-work\n' >"$sandbox/.chord/test-tmpdir"
: >"$FAKE_GO_LOG"
if ! CHORD_TEST_RUNNER_ACTIVE=1 run_reclaim --reclaim-work \
	>"$tmp/configured.out" 2>"$tmp/configured.err"; then
	echo "reclamation from an existing relative config path failed" >&2
	cat "$tmp/configured.err" >&2
	exit 1
fi
[[ "$(cat "$FAKE_RUNNER_ARGS")" == $'--reclaim-work\n'"$sandbox/relative-work" ]] || {
	echo "relative configured path was not converted to an absolute root" >&2
	cat "$FAKE_RUNNER_ARGS" >&2
	exit 1
}
assert_no_bootstrap_dirs

rm -f "$sandbox/.chord/test-tmpdir" "$FAKE_RUNNER_ARGS"
: >"$FAKE_GO_LOG"
if ! CHORD_TEST_RUNNER_ACTIVE=1 run_reclaim --reclaim-work \
	>"$tmp/empty.out" 2>"$tmp/empty.err"; then
	echo "missing existing temp directory was not a successful no-op" >&2
	cat "$tmp/empty.err" >&2
	exit 1
fi
grep -qF 'no existing test temp directory; nothing to reclaim' "$tmp/empty.out" || {
	echo "missing temp directory was not reported" >&2
	cat "$tmp/empty.out" >&2
	exit 1
}
[[ ! -e "$FAKE_RUNNER_ARGS" ]] || { echo "no-op reclamation started test-runner" >&2; exit 1; }
if grep -q '^build ' "$FAKE_GO_LOG"; then
	echo "no-op reclamation compiled the runner" >&2
	exit 1
fi
assert_no_bootstrap_dirs

: >"$FAKE_GO_LOG"
if FAKE_GOHOSTOS=windows run_reclaim --reclaim-work "$reclaim_base" \
	>"$tmp/windows.out" 2>"$tmp/windows.err"; then
	echo "Windows reclamation was accepted" >&2
	exit 1
else
	[[ "$?" == 2 ]] || { echo "non-Unix reclamation did not return status 2" >&2; exit 1; }
fi
grep -qF 'work reclamation is supported on Unix hosts only' "$tmp/windows.err" || {
	echo "non-Unix rejection was not explicit" >&2
	cat "$tmp/windows.err" >&2
	exit 1
}
if grep -q '^build ' "$FAKE_GO_LOG"; then
	echo "non-Unix rejection compiled the runner" >&2
	exit 1
fi

shared_gotmpdir="$tmp/shared-work"
: >"$FAKE_GO_LOG"
if ! CHORD_TEST_RUNNER_ACTIVE=1 GOTMPDIR="$shared_gotmpdir" run_reclaim \
	--isolated-build-temp --default-temp "$tmp/bin/child-command" nested \
	>"$tmp/nested.out" 2>"$tmp/nested.err"; then
	echo "nested isolated-build-temp invocation failed" >&2
	cat "$tmp/nested.err" >&2
	exit 1
fi
[[ "$(cat "$FAKE_CHILD_ARGS")" == nested &&
	"$(cat "$FAKE_CHILD_GOTMPDIR")" == "$shared_gotmpdir" &&
	! -s "$FAKE_GO_LOG" ]] || {
	echo "nested invocation changed the inherited temp environment or reached Go" >&2
	exit 1
}

: >"$FAKE_GO_LOG"
if ! FAKE_GOHOSTOS=windows GOTMPDIR="$shared_gotmpdir" run_reclaim \
	--isolated-build-temp --default-temp "$tmp/bin/child-command" windows \
	>"$tmp/non-unix.out" 2>"$tmp/non-unix.err"; then
	echo "non-Unix isolated-build-temp invocation failed" >&2
	cat "$tmp/non-unix.err" >&2
	exit 1
fi
[[ "$(cat "$FAKE_CHILD_ARGS")" == windows &&
	"$(cat "$FAKE_CHILD_GOTMPDIR")" == "$shared_gotmpdir" ]] || {
	echo "non-Unix invocation passed the internal flag to its command or changed GOTMPDIR" >&2
	exit 1
}
if grep -q '^build ' "$FAKE_GO_LOG"; then
	echo "non-Unix isolated-build-temp invocation compiled the runner" >&2
	exit 1
fi

: >"$FAKE_RUNNER_ARGS"
if ! run_reclaim --isolated-build-temp "$tmp/bin/child-command" unix \
	>"$tmp/unix.out" 2>"$tmp/unix.err"; then
	echo "Unix isolated-build-temp invocation failed" >&2
	cat "$tmp/unix.err" >&2
	exit 1
fi
[[ "$(sed -n '1p' "$FAKE_RUNNER_ARGS")" == --cache-runner &&
	"$(sed -n '4p' "$FAKE_RUNNER_ARGS")" == --isolated-build-temp &&
	"$(sed -n '5p' "$FAKE_RUNNER_ARGS")" == "$tmp/bin/child-command" &&
	"$(sed -n '6p' "$FAKE_RUNNER_ARGS")" == unix ]] || {
	echo "Unix wrapper did not pass the isolated-build-temp option to test-runner" >&2
	cat "$FAKE_RUNNER_ARGS" >&2
	exit 1
}

echo "run_tests.sh reclamation wrapper tests passed"
