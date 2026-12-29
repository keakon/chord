#!/usr/bin/env bash
# Run goimports on existing tracked and non-ignored untracked Go files.
set -euo pipefail

if (( $# == 0 )); then
  echo "Usage: $0 <goimports command> [arguments...]" >&2
  exit 2
fi

paths=$(mktemp "${TMPDIR:-/tmp}/chord-goimports.XXXXXX")
trap 'rm -f "$paths"' EXIT

# Finish enumeration before invoking the formatter so Git errors fail closed.
git ls-files -z --cached --others --exclude-standard -- '*.go' > "$paths"
files=()
while IFS= read -r -d '' path; do
  if [[ -f "$path" ]]; then
    files+=("./$path")
  fi
done < "$paths"

# An empty selection must not make goimports read from stdin.
# goimports spends about 4 ms of CPU per file, so a single process over the
# whole tree takes several seconds. Small batches across every CPU keep the
# result identical: each file is still handled exactly once, -w rewrites
# distinct files, and -l prints one short line per file, which a pipe writes
# atomically.
if (( ${#files[@]} > 0 )); then
  jobs="$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)"
  [[ "$jobs" =~ ^[1-9][0-9]*$ ]] || jobs=1
  printf '%s\0' "${files[@]}" | xargs -0 -P "$jobs" -n 50 "$@"
fi
