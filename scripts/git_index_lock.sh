#!/usr/bin/env bash
# Diagnose and safely reclaim a stale .git/index.lock.
#
# A leftover index.lock blocks every git write in the worktree. It is safe to
# remove only when no process still holds the file AND the lock is old enough
# that an in-flight git command cannot own it. Removing a live lock corrupts
# the index, so every uncertain case is refused.
#
# Usage:
#   git_index_lock.sh check [lock-path]   # read-only diagnosis
#   git_index_lock.sh clean [lock-path]   # delete only when verdict=stale
#
# With no lock-path, resolve the current worktree's index.lock. Exit codes:
#   check: 0 absent/stale, 1 live/unknown, 2 usage or environment error
#   clean: 0 absent or removed, 1 refused, 2 usage or environment error
#
# CHORD_LOCK_STALE_AGE overrides the staleness threshold in seconds (default
# 30). It is a test hook; production should keep the conservative default.

set -uo pipefail

usage() {
	cat <<'EOF'
Usage:
  git_index_lock.sh check [lock-path]
  git_index_lock.sh clean [lock-path]

check: print evidence and a verdict (absent|live|stale|unknown).
clean: delete the lock only when the verdict is stale; refuse otherwise.
Default lock-path is the current worktree's index.lock.

Environment:
  CHORD_LOCK_STALE_AGE   minimum age in seconds before a lock is stale (default 30)
EOF
}

fail() {
	printf 'git_index_lock: %s\n' "$*" >&2
	exit 2
}

mode="${1:-}"
case "$mode" in
check | clean) ;;
-h | --help)
	usage
	exit 0
	;;
*) fail "unknown mode: $mode (expected check or clean)" ;;
esac
shift

if (($# > 1)); then
	fail "too many arguments"
fi

lock_path=""
if (($# == 1)); then
	lock_path="$1"
else
	git rev-parse --is-inside-work-tree >/dev/null 2>&1 ||
		fail "not inside a git worktree; pass an explicit lock path"
	lock_path="$(git rev-parse --path-format=absolute --git-path index.lock)" ||
		fail "cannot resolve index.lock path"
fi
[[ -n "$lock_path" ]] || fail "empty lock path"

stale_age="${CHORD_LOCK_STALE_AGE:-30}"
[[ "$stale_age" =~ ^[0-9]+$ ]] || fail "CHORD_LOCK_STALE_AGE must be an integer"

# mtime_s prints a file's modification time in epoch seconds, portably across
# BSD (stat -f) and GNU (stat -c) stat implementations.
mtime_s() {
	local value
	if value="$(stat -f %m -- "$1" 2>/dev/null)"; then
		printf '%s\n' "$value"
	else
		stat -c %Y -- "$1"
	fi
}

# write_git_pids lists PIDs of git processes running an index-writing command.
# Informational only: lsof against the exact lock file is the authoritative
# holder check. A git command in another worktree must not veto cleanup here.
write_git_pids() {
	ps -axo pid=,comm=,args= 2>/dev/null |
		awk '$2 == "git" && $0 ~ /(add|commit|reset|rebase|merge|checkout|worktree|update-index|stash|apply|am|cherry-pick|revert|gc|clean|rm|mv|restore|switch|pull|fetch|tag|note)[[:space:]]/ {print $1}'
}

# diagnose prints key=value evidence lines and stores the verdict in VERDICT.
diagnose() {
	VERDICT=""
	REASON=""
	local holders="" holder_count=0 mtime=0 now=0 age=0 writers=""
	local lsof_err_file lsof_err
	EVIDENCE=""

	if [[ -L "$lock_path" ]]; then
		VERDICT="unknown"
		REASON="lock path is a symlink"
	elif [[ ! -e "$lock_path" ]]; then
		VERDICT="absent"
		EVIDENCE="lock=$lock_path
verdict=absent
reason=no lock file present
holders=0
holder_pids=
age_seconds=0
threshold_seconds=$stale_age
index_writing_git_pids=
"
		return 0
	elif [[ ! -f "$lock_path" ]]; then
		VERDICT="unknown"
		REASON="lock path is not a regular file"
	else
		if ! command -v lsof >/dev/null 2>&1; then
			VERDICT="unknown"
			REASON="lsof unavailable; cannot verify holder"
		else
			# Capture lsof stderr separately: an error (permission, broken
			# backend) must be fail-closed, not read as "no holder".
			lsof_err_file="$(mktemp "${TMPDIR:-/tmp}/chord-lsof-err.XXXXXX")" ||
				fail "cannot create temp file for lsof stderr"
			holders="$(lsof -nP -t -- "$lock_path" 2>"$lsof_err_file" || true)"
			lsof_err="$(cat "$lsof_err_file")"
			rm -f -- "$lsof_err_file"
			if [[ -n "$lsof_err" ]]; then
				VERDICT="unknown"
				REASON="lsof error: $lsof_err"
			else
				if [[ -n "$holders" ]]; then
					holder_count="$(printf '%s\n' "$holders" | grep -c .)"
				fi
				mtime="$(mtime_s "$lock_path")" || fail "cannot stat lock mtime"
				now="$(date +%s)"
				age=$((now - mtime))
				if ((age < 0)); then
					age=0
				fi
				if ((holder_count > 0)); then
					VERDICT="live"
					REASON="lock is held by PID(s) $holders"
				elif ((age < stale_age)); then
					VERDICT="live"
					REASON="lock is ${age}s old, younger than the ${stale_age}s threshold"
				else
					VERDICT="stale"
					REASON="no holder and ${age}s old"
				fi
			fi
		fi
	fi

	writers="$(write_git_pids || true)"
	EVIDENCE="lock=$lock_path
verdict=$VERDICT
reason=$REASON
holders=$holder_count
holder_pids=${holders//$'\n'/,}
age_seconds=$age
threshold_seconds=$stale_age
index_writing_git_pids=${writers//$'\n'/,}
"
}

diagnose
printf '%s\n' "$EVIDENCE"

case "$mode" in
check)
	case "$VERDICT" in
	absent | stale) exit 0 ;;
	*) exit 1 ;;
	esac
	;;
clean)
	case "$VERDICT" in
	absent)
		printf 'git_index_lock: nothing to clean\n'
		exit 0
		;;
	stale) ;;
	*)
		printf 'git_index_lock: refusing to remove a %s lock: %s\n' "$VERDICT" "$REASON" >&2
		exit 1
		;;
	esac

	# Re-check before unlink: another process may have taken the lock (or the
	# file may have been replaced) between diagnosis and deletion. A new holder
	# cannot open an existing lock via O_EXCL, but verifying mtime catches a
	# delete-and-recreate race.
	old_mtime="$(mtime_s "$lock_path")" || fail "cannot stat lock mtime before removal"
	diagnose
	if [[ "$VERDICT" != "stale" ]]; then
		printf 'git_index_lock: lock changed during clean (%s); refusing\n' "$VERDICT" >&2
		exit 1
	fi
	new_mtime="$(mtime_s "$lock_path")" || fail "cannot stat lock mtime before removal"
	if [[ "$new_mtime" != "$old_mtime" ]]; then
		printf 'git_index_lock: lock mtime changed during clean; refusing\n' >&2
		exit 1
	fi

	rm -f -- "$lock_path" || fail "failed to remove $lock_path"
	if [[ -e "$lock_path" ]]; then
		fail "lock still present after removal"
	fi
	printf 'git_index_lock: removed stale lock %s\n' "$lock_path"
	exit 0
	;;
esac
