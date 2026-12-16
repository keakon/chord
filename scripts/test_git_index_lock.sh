#!/usr/bin/env bash
# Tests for scripts/git_index_lock.sh. Every case uses a temp directory and a
# fake lsof where needed, so no real worktree lock or process is touched.
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
tool="$repo_root/scripts/git_index_lock.sh"

work=$(mktemp -d "${TMPDIR:-/tmp}/chord-lock-test.XXXXXX")
trap 'rm -rf -- "$work"' EXIT

fail() {
  printf 'test_git_index_lock: FAIL: %s\n' "$*" >&2
  exit 1
}

run_check() { # lock-path [env-prefix...]
  local lock=$1
  shift
  env "$@" "$tool" check "$lock" 2>&1
}

assert_verdict() { # output verdict
  [[ "$1" == *"verdict=$2"* ]] || fail "expected verdict=$2, got:\n$1"
}

# 1. No lock: check reports absent and clean is a no-op.
lock="$work/absent.lock"
out=$(run_check "$lock") || fail "check on absent lock should exit 0"
assert_verdict "$out" absent
out=$(env "$tool" clean "$lock" 2>&1) || fail "clean on absent lock should exit 0"
[[ "$out" == *"nothing to clean"* ]] || fail "unexpected absent-clean output: $out"

# 2. Fresh lock: live, and clean must refuse without deleting.
lock="$work/fresh.lock"
: >"$lock"
out=$(run_check "$lock") && fail "check on fresh lock should exit 1"
assert_verdict "$out" live
out=$(env "$tool" clean "$lock" 2>&1) && fail "clean on fresh lock should refuse"
[[ -e "$lock" ]] || fail "clean deleted a fresh lock"
[[ "$out" == *"refusing to remove a live lock"* ]] || fail "unexpected live-clean output: $out"

# 3. Old lock with no holder: stale, and clean removes it.
lock="$work/stale.lock"
: >"$lock"
touch -t 202601010000.00 "$lock"
out=$(run_check "$lock") || fail "check on stale lock should exit 0"
assert_verdict "$out" stale
out=$(env "$tool" clean "$lock" 2>&1) || fail "clean on stale lock should succeed: $out"
[[ ! -e "$lock" ]] || fail "clean did not remove stale lock"
[[ "$out" == *"removed stale lock"* ]] || fail "unexpected stale-clean output: $out"

# 4. Held lock (fake lsof reports a PID): live even when old; clean refuses.
fake_bin="$work/fakebin-holder"
mkdir -p "$fake_bin"
cat >"$fake_bin/lsof" <<'EOF'
#!/usr/bin/env bash
printf '4242\n'
EOF
chmod +x "$fake_bin/lsof"
lock="$work/held.lock"
: >"$lock"
touch -t 202601010000.00 "$lock"
out=$(PATH="$fake_bin:$PATH" "$tool" check "$lock" 2>&1) && fail "held lock should exit 1"
assert_verdict "$out" live
[[ "$out" == *"holders=1"* ]] || fail "held lock should report one holder: $out"
out=$(PATH="$fake_bin:$PATH" "$tool" clean "$lock" 2>&1) && fail "clean on held lock should refuse"
[[ -e "$lock" ]] || fail "clean deleted a held lock"

# 5. lsof error: unknown, fail-closed; clean refuses.
fake_bin="$work/fakebin-error"
mkdir -p "$fake_bin"
cat >"$fake_bin/lsof" <<'EOF'
#!/usr/bin/env bash
printf 'lsof: backend unavailable\n' >&2
exit 1
EOF
chmod +x "$fake_bin/lsof"
lock="$work/lsof-error.lock"
: >"$lock"
touch -t 202601010000.00 "$lock"
out=$(PATH="$fake_bin:$PATH" "$tool" check "$lock" 2>&1) && fail "lsof error should exit 1"
assert_verdict "$out" unknown
[[ "$out" == *"lsof error"* ]] || fail "lsof error should be reported: $out"
out=$(PATH="$fake_bin:$PATH" "$tool" clean "$lock" 2>&1) && fail "clean on lsof error should refuse"
[[ -e "$lock" ]] || fail "clean deleted a lock with unknown holder"

# 6. Symlink lock: unknown; clean refuses.
lock="$work/symlink.lock"
ln -s "$work/absent.lock" "$lock"
out=$(run_check "$lock") && fail "symlink lock should exit 1"
assert_verdict "$out" unknown
out=$(env "$tool" clean "$lock" 2>&1) && fail "clean on symlink lock should refuse"
[[ -L "$lock" ]] || fail "clean removed a symlink lock"

# 7. Threshold override: a fresh lock becomes stale with a zero threshold.
lock="$work/threshold.lock"
: >"$lock"
out=$(run_check "$lock") && fail "fresh lock should be live at default threshold"
assert_verdict "$out" live
out=$(run_check "$lock" CHORD_LOCK_STALE_AGE=0) || fail "fresh lock should be stale at zero threshold"
assert_verdict "$out" stale
out=$(env CHORD_LOCK_STALE_AGE=abc "$tool" check "$lock" 2>&1) && fail "invalid threshold should fail"
[[ "$out" == *"must be an integer"* ]] || fail "unexpected threshold error: $out"
rm -f "$lock"

# 8. Explicit path works from outside any git worktree.
out=$(cd / && "$tool" check "$work/absent.lock" 2>&1) || fail "explicit path should work outside a repo"
assert_verdict "$out" absent

# 9. Usage errors.
out=$("$tool" bogus 2>&1) && fail "unknown mode should fail"
[[ "$out" == *"unknown mode"* ]] || fail "unexpected mode error: $out"
out=$("$tool" check "$work/a" "$work/b" 2>&1) && fail "extra args should fail"
[[ "$out" == *"too many arguments"* ]] || fail "unexpected arg error: $out"

echo "git index lock checks passed"
