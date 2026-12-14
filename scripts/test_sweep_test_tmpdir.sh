#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d /tmp/chord-sweep-test.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT
root="${tmp}/root"
mkdir -p "${root}"
sweep="${repo_root}/scripts/sweep_test_tmpdir.sh"

old_dir() {
	mkdir -p "$1"
	touch -t 202001010000 "$1"
}

old_file() {
	: >"$1"
	touch -t 202001010000 "$1"
}

assert_exists() {
	[[ -e "$1" ]] || {
		echo "expected path to exist: $1" >&2
		exit 1
	}
}

assert_missing() {
	[[ ! -e "$1" ]] || {
		echo "expected path to be removed: $1" >&2
		exit 1
	}
}

# Dry run must leave everything in place.
old_dir "${root}/chord-viewport-old"
mkdir "${root}/chord-viewport-recent"
dry_out="${tmp}/dry.out"
bash "${sweep}" --days 1 "${root}" >"${dry_out}"
[[ "$(cat "${dry_out}")" == *DRY-RUN* ]] || {
	echo "dry run did not announce itself" >&2
	exit 1
}
assert_exists "${root}/chord-viewport-old"
assert_exists "${root}/chord-viewport-recent"

# Protected, unmatched, recent, open, and live-gopls entries all survive.
old_dir "${root}/go-build-old"
old_dir "${root}/proxy-open"
old_file "${root}/gopls-daemon-$$.log"
old_dir "${root}/re"
old_dir "${root}/.fseventsd"
old_dir "${root}/chord-test-runs"
if command -v lsof >/dev/null 2>&1; then
	exec 9>"${root}/proxy-open/held"
fi
manifest="${tmp}/manifest.txt"
bash "${sweep}" --days 1 --manifest "${manifest}" "${root}" --apply >"${tmp}/apply.out"
assert_missing "${root}/chord-viewport-old"
assert_missing "${root}/go-build-old"
assert_exists "${root}/chord-viewport-recent"
assert_exists "${root}/gopls-daemon-$$.log"
assert_exists "${root}/re"
assert_exists "${root}/.fseventsd"
assert_exists "${root}/chord-test-runs"
if command -v lsof >/dev/null 2>&1; then
	assert_exists "${root}/proxy-open"
	exec 9>&-
fi
[[ "$(cat "${manifest}")" == *chord-viewport-old* ]] || {
	echo "manifest is missing a selected path" >&2
	exit 1
}
[[ "$(cat "${manifest}")" != *proxy-open* ]] || {
	echo "manifest contains an open path" >&2
	exit 1
}

# A custom pattern list replaces the built-in list.
patterns="${tmp}/patterns.txt"
printf '# comment\nmy-scratch-*\n' >"${patterns}"
old_dir "${root}/my-scratch-old"
bash "${sweep}" --days 1 --patterns-file "${patterns}" "${root}" --apply >/dev/null
assert_missing "${root}/my-scratch-old"

# Invalid arguments are rejected before touching the root.
for invalid in "--days 0" "--days abc" "--unknown-option"; do
	if bash -c "bash '${sweep}' ${invalid} '${root}'" >/dev/null 2>&1; then
		echo "invalid invocation was accepted: ${invalid}" >&2
		exit 1
	fi
done
if bash "${sweep}" relative-root >/dev/null 2>&1; then
	echo "relative root was accepted" >&2
	exit 1
fi
bash "${sweep}" --help >/dev/null

echo "sweep_test_tmpdir.sh tests passed"
