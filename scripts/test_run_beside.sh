#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
runner="${repo_root}/scripts/run_beside.sh"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/chord-run-beside-test.XXXXXX")"
trap 'rm -rf "${tmp}"' EXIT

fail() {
	printf 'test_run_beside: %s\n' "$1" >&2
	if [[ -f "${tmp}/out" ]]; then cat "${tmp}/out" >&2; fi
	exit 1
}

run() {
	local status=0
	bash "${runner}" "$@" >"${tmp}/out" 2>&1 || status=$?
	printf '%s\n' "${status}"
}

[[ "$(run 'bg' 'true')" == 2 ]] || fail "missing separator was accepted"

status="$(run 'bg' 'echo background output' -- echo foreground output)"
[[ "${status}" == 0 ]] || fail "two passing commands exited ${status}"
grep -qx 'background output' "${tmp}/out" || fail "background output was not printed"
grep -qx 'foreground output' "${tmp}/out" || fail "foreground output was not printed"

status="$(run 'bg' 'echo background ran; exit 3' -- echo foreground ran)"
[[ "${status}" == 3 ]] || fail "background failure exited ${status}, want 3"
grep -qx 'foreground ran' "${tmp}/out" || fail "background failure skipped the foreground command"
grep -qF 'bg failed (exit 3)' "${tmp}/out" || fail "background failure was not reported"

status="$(run 'bg' 'sleep 0.2; echo background ran' -- bash -c 'exit 4')"
[[ "${status}" == 4 ]] || fail "foreground failure exited ${status}, want 4"
grep -qx 'background ran' "${tmp}/out" || fail "foreground failure dropped the background result"

# Terminating the runner must also stop the background command. A real
# interrupt reaches the foreground command directly, so stop it here as well.
bash "${runner}" 'bg' "echo \$\$ >'${tmp}/bg.pid'; exec sleep 30" -- \
	bash -c "echo \$\$ >'${tmp}/fg.pid'; exec sleep 30" >"${tmp}/out" 2>&1 &
runner_pid=$!
for _ in $(seq 100); do
	[[ -s "${tmp}/bg.pid" && -s "${tmp}/fg.pid" ]] && break
	sleep 0.05
done
[[ -s "${tmp}/bg.pid" && -s "${tmp}/fg.pid" ]] || fail "commands did not start"
kill -TERM "${runner_pid}" "$(cat "${tmp}/fg.pid")"
wait "${runner_pid}" 2>/dev/null || true
background_pid="$(cat "${tmp}/bg.pid")"
for _ in $(seq 100); do
	kill -0 "${background_pid}" 2>/dev/null || break
	sleep 0.05
done
if kill -0 "${background_pid}" 2>/dev/null; then
	kill -KILL "${background_pid}" 2>/dev/null || true
	fail "terminating the runner left the background command running"
fi

echo "test_run_beside: ok"
