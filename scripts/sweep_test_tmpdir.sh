#!/usr/bin/env bash
# Sweep expired, unowned scratch from a test temp directory.
#
# The managed runner reclaims only its own chord-test-runs workspace. Other
# producers (gopls, test binaries, shells that exported TMPDIR) write directly
# under the same root, and --reclaim-work deliberately leaves those files
# alone. This helper removes only entries matching an explicit pattern list
# that are at least N days old, after checking that no process has them open.
#
# Dry-run is the default; --apply performs the deletion.
#
# Usage:
#   scripts/sweep_test_tmpdir.sh [<test-temp-root>] [--days N] [--apply]
#       [--manifest PATH] [--patterns-file PATH]

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

usage() {
	cat <<'EOF'
Usage: scripts/sweep_test_tmpdir.sh [<test-temp-root>] [options]

  --days N           only entries at least N full days old (default: 1)
  --apply            remove the selected entries; without it, only report
  --manifest PATH    write the selected paths to PATH
  --patterns-file F  use one shell glob per line instead of the built-in list
  -h, --help         show this help

The default root comes from scripts/test_tmpdir.sh --existing. Entries that are
open, belong to a live gopls pid, protected, or unmatched are never selected.
EOF
}

die() {
	printf 'error: %s\n' "$*" >&2
	exit 2
}

root=""
days=1
apply=0
manifest=""
patterns_file=""

while (($#)); do
	case "$1" in
		--apply)
			apply=1
			;;
		--days)
			(($# >= 2)) || die "--days requires a value"
			days="$2"
			shift
			;;
		--manifest)
			(($# >= 2)) || die "--manifest requires a value"
			manifest="$2"
			shift
			;;
		--patterns-file)
			(($# >= 2)) || die "--patterns-file requires a value"
			patterns_file="$2"
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		--)
			shift
			break
			;;
		-*)
			die "unknown option: $1"
			;;
		*)
			[[ -z "${root}" ]] || die "only one test temp root may be given"
			root="$1"
			;;
	esac
	shift
done
(($# == 0)) || die "unexpected argument: $1"
[[ "${days}" =~ ^[0-9]+$ ]] || die "--days must be a positive integer"
((days >= 1)) || die "--days must be at least 1"

if [[ -z "${root}" ]]; then
	root="$("${script_dir}/test_tmpdir.sh" --existing)" || die "cannot resolve an existing test temp directory"
fi
[[ -n "${root}" ]] || die "no existing test temp directory; pass a root explicitly"
[[ "${root}" == /* ]] || die "test temp root must be an absolute path"
[[ "${root}" != "/" ]] || die "refusing to sweep /"
[[ -d "${root}" ]] || die "test temp root is not a directory: ${root}"
[[ -w "${root}" ]] || die "test temp root is not writable: ${root}"

patterns=(
	'chord-viewport-*'
	'chord-gateway-tests-*'
	'ch-cmd-*'
	'gopls-tempmod*'
	'gopls-misc-test-counters*'
	'go-build*'
	'TemporaryDirectory.*'
	'proxy-*'
	'uv-*.lock'
	'tsx-*'
	'gopls-daemon-*.log'
)
protected=('.DS_Store' '.Trashes' '.fseventsd' 'chord-test-runs')

if [[ -n "${patterns_file}" ]]; then
	[[ -r "${patterns_file}" ]] || die "patterns file is not readable: ${patterns_file}"
	patterns=()
	while IFS= read -r line || [[ -n "${line}" ]]; do
		line="${line%$'\r'}"
		[[ -z "${line//[[:space:]]/}" || "${line}" =~ ^[[:space:]]*# ]] && continue
		patterns+=("${line}")
	done <"${patterns_file}"
	((${#patterns[@]} > 0)) || die "patterns file has no patterns: ${patterns_file}"
fi

# Collect the top-level names that currently have an open file. A name is
# skipped even when only a nested file is open, which is conservative but keeps
# a live process from losing its scratch mid-run.
open_names=()
if command -v lsof >/dev/null 2>&1; then
	while IFS= read -r line; do
		[[ "${line}" == *"${root}"/* ]] || continue
		path="${line##* }"
		[[ "${path}" == "${root}"/* ]] || continue
		relative="${path#"${root}"/}"
		name="${relative%%/*}"
		[[ -n "${name}" ]] || continue
		found=0
		if ((${#open_names[@]} > 0)); then
			for known in "${open_names[@]}"; do
				if [[ "${known}" == "${name}" ]]; then
					found=1
					break
				fi
			done
		fi
		((found == 0)) && open_names+=("${name}")
	done < <(lsof -nP +f -- "${root}" 2>/dev/null || true)
elif ((apply == 1)); then
	die "lsof is required for --apply so open scratch is never removed"
else
	printf 'warning: lsof is unavailable; open-file protection skipped in dry run\n' >&2
fi

candidates=()
skipped_open=0
skipped_live=0
skipped_unmatched=0
while IFS= read -r -d '' path; do
	name="${path##*/}"

	is_protected=0
	for value in "${protected[@]}"; do
		if [[ "${name}" == "${value}" ]]; then
			is_protected=1
			break
		fi
	done
	((is_protected == 0)) || continue
	[[ -L "${path}" ]] && continue

	matched=0
	for value in "${patterns[@]}"; do
		if [[ "${name}" == ${value} ]]; then
			matched=1
			break
		fi
	done
	if ((matched == 0)); then
		skipped_unmatched=$((skipped_unmatched + 1))
		continue
	fi

	found=0
	if ((${#open_names[@]} > 0)); then
		for value in "${open_names[@]}"; do
			if [[ "${value}" == "${name}" ]]; then
				found=1
				break
			fi
		done
	fi
	if ((found == 1)); then
		skipped_open=$((skipped_open + 1))
		continue
	fi

	if [[ "${name}" =~ ^gopls-daemon-([0-9]+)\.log$ ]]; then
		pid="${BASH_REMATCH[1]}"
		if kill -0 "${pid}" 2>/dev/null; then
			skipped_live=$((skipped_live + 1))
			continue
		fi
	fi

	candidates+=("${path}")
done < <(find "${root}" -mindepth 1 -maxdepth 1 -mtime "+$((days - 1))" -print0)

if [[ -z "${manifest}" ]]; then
	sweep_tmp="$(mktemp -d /tmp/chord-tmp-sweep.XXXXXX)"
	manifest="${sweep_tmp}/manifest.txt"
else
	mkdir -p "$(dirname "${manifest}")"
fi
: >"${manifest}"
for path in "${candidates[@]}"; do
	printf '%s\n' "${path}" >>"${manifest}"
done

printf 'test temp root: %s\n' "${root}"
printf 'age: at least %d day(s); patterns: %d\n' "${days}" "${#patterns[@]}"
printf 'selected: %d; skipped: open=%d live-gopls=%d unmatched=%d\n' \
	"${#candidates[@]}" "${skipped_open}" "${skipped_live}" "${skipped_unmatched}"
printf 'manifest: %s\n' "${manifest}"

if ((apply == 0)); then
	printf 'DRY-RUN: nothing removed; pass --apply to delete the selected entries\n'
	exit 0
fi

removed=0
failed=0
for ((i = 0; i < ${#candidates[@]}; i += 10)); do
	batch=("${candidates[@]:i:10}")
	for path in "${batch[@]}"; do
		if [[ -d "${path}" && ! -L "${path}" ]]; then
			if ! rm -rf -- "${path}"; then
				printf 'error: cannot remove %s\n' "${path}" >&2
				failed=$((failed + 1))
			fi
		elif ! rm -f -- "${path}"; then
			printf 'error: cannot remove %s\n' "${path}" >&2
			failed=$((failed + 1))
		fi
	done
	for path in "${batch[@]}"; do
		if [[ -e "${path}" || -L "${path}" ]]; then
			printf 'error: still present after removal: %s\n' "${path}" >&2
			failed=$((failed + 1))
		fi
	done
	if ((failed > 0)); then
		die "sweep aborted after ${removed} entr(ies); see the manifest for the remaining work"
	fi
	removed=$((removed + ${#batch[@]}))
done

printf 'removed %d entr(ies)\n' "${removed}"
