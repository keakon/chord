#!/usr/bin/env bash
# Run one command in the background beside a foreground command and fail when
# either fails.
#
# Usage: scripts/run_beside.sh <label> <background command> -- <foreground command> [args...]
#
# The foreground command keeps the terminal: its output streams live and an
# interrupt reaches it directly. bash evaluates the background command with its
# output buffered, and prints that output as one block once it finishes, so the
# two outputs do not interleave mid-line. Both commands always run to
# completion, so one failure does not hide the other's result. Interrupting or
# terminating this script also terminates the background command.
set -euo pipefail

usage() {
	echo "usage: scripts/run_beside.sh <label> <background command> -- <foreground command> [args...]" >&2
	exit 2
}
(( $# >= 4 )) && [[ "$3" == -- ]] || usage
label="$1"
background="$2"
shift 3

log="$(mktemp "${TMPDIR:-/tmp}/chord-run-beside.XXXXXX")"
background_pid=""
cleanup() {
	if [[ -n "${background_pid}" ]] && kill -0 "${background_pid}" 2>/dev/null; then
		# The background job is a subshell waiting on the command, so stop the
		# command first; it would be reparented once the subshell exits.
		pkill -TERM -P "${background_pid}" 2>/dev/null || true
		kill -TERM "${background_pid}" 2>/dev/null || true
		wait "${background_pid}" 2>/dev/null || true
	fi
	rm -f "${log}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

echo "run-beside: running ${label} in the background; its output follows when it finishes"
(
	status=0
	bash -c "${background}" >"${log}" 2>&1 || status=$?
	cat "${log}"
	if (( status != 0 )); then
		echo "run-beside: ${label} failed (exit ${status})" >&2
	fi
	exit "${status}"
) &
background_pid=$!

foreground_status=0
"$@" || foreground_status=$?

background_status=0
wait "${background_pid}" || background_status=$?
background_pid=""

if (( foreground_status != 0 )); then
	exit "${foreground_status}"
fi
exit "${background_status}"
