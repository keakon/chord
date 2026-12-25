#!/usr/bin/env bash
# Print the CHANGELOG section of a release tag, for use as GitHub release notes.
#
#   scripts/release_notes.sh vX.Y.Z [CHANGELOG.md]
#
# The section starts at the first "## X.Y.Z" or "## vX.Y.Z" heading (anything
# after the version, such as the release date, is ignored) and ends before the
# next "## " heading. A missing or empty section fails, so a release never
# publishes without its notes.
#
# Release pages do not resolve repository-relative links, so set
# RELEASE_NOTES_LINK_BASE (for example https://github.com/OWNER/REPO/blob/vX.Y.Z)
# to rewrite "](./path" links against it. GitHub rejects release bodies over
# 125000 characters; the script fails before that so the workflow reports it.
set -euo pipefail

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "usage: $0 vX.Y.Z [changelog]" >&2
  exit 2
fi

tag="$1"
changelog="${2:-CHANGELOG.md}"

if [[ ! "$tag" =~ ^v([0-9]+\.[0-9]+\.[0-9]+)$ ]]; then
  echo "release_notes: expected a vX.Y.Z tag, got: $tag" >&2
  exit 2
fi
version="${BASH_REMATCH[1]}"

if [[ ! -r "$changelog" ]]; then
  echo "release_notes: cannot read $changelog" >&2
  exit 1
fi

notes="$(awk -v version="$version" '
  /^## / {
    if (found) exit
    heading = substr($0, 4)
    sub(/^v/, "", heading)
    if (substr(heading, 1, length(version)) == version) {
      rest = substr(heading, length(version) + 1)
      if (rest == "" || rest ~ /^[ \t]/) {
        found = 1
        next
      }
    }
    next
  }
  found {
    lines[++count] = $0
  }
  END {
    first = 1
    while (first <= count && lines[first] ~ /^[ \t]*$/) first++
    last = count
    while (last >= first && lines[last] ~ /^[ \t]*$/) last--
    for (i = first; i <= last; i++) print lines[i]
  }
' "$changelog")"

if [[ -z "$notes" ]]; then
  echo "release_notes: $changelog has no non-empty section for $version" >&2
  exit 1
fi

link_base="${RELEASE_NOTES_LINK_BASE:-}"
if [[ -n "$link_base" ]]; then
  notes="${notes//](.\//](${link_base%/}/}"
fi

max_chars=120000
if [[ ${#notes} -gt $max_chars ]]; then
  echo "release_notes: section for $version has ${#notes} characters, over the $max_chars limit" >&2
  exit 1
fi

printf '%s\n' "$notes"
