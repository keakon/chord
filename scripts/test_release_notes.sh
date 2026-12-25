#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/release_notes.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/chord-release-notes-test.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT

fail() {
  printf 'test_release_notes: %s\n' "$*" >&2
  exit 1
}

cat > "$test_root/CHANGELOG.md" <<'EOF'
# Changelog

## Unreleased

### Fixes

- Unreleased entry.

## 1.2.10 - 2026-02-01

- Wrong version with a shared prefix.

## 1.2.1 - 2026-01-01

### Features

- Feature entry.

### Fixes

- Fix entry.


## 1.2.0 - 2025-12-01

- Older entry.

## 1.1.0 - 2025-11-01

EOF

expected=$'### Features\n\n- Feature entry.\n\n### Fixes\n\n- Fix entry.'
actual="$("$script" v1.2.1 "$test_root/CHANGELOG.md")"
[[ "$actual" == "$expected" ]] || fail "unexpected section for v1.2.1:"$'\n'"$actual"

actual="$("$script" v1.2.10 "$test_root/CHANGELOG.md")"
[[ "$actual" == "- Wrong version with a shared prefix." ]] || fail "unexpected section for v1.2.10: $actual"

# Headings that carry the v prefix and an en dash before the date also match.
cat > "$test_root/CHANGELOG_V.md" <<'EOF'
# Changelog

## v0.4.0 – 2026-12-25

- Prefixed heading entry.

## v0.3.4 – 2026-10-27

- Previous entry.
EOF
actual="$("$script" v0.4.0 "$test_root/CHANGELOG_V.md")"
[[ "$actual" == "- Prefixed heading entry." ]] || fail "unexpected section for prefixed heading: $actual"

cat > "$test_root/CHANGELOG_LINKS.md" <<'EOF'
## 2.0.0 - 2026-03-01

- See [the guide](./docs/guide.md#setup), [the site](https://example.invalid/x), and [notes](#local).
EOF
actual="$(RELEASE_NOTES_LINK_BASE=https://example.invalid/repo/blob/v2.0.0/ "$script" v2.0.0 "$test_root/CHANGELOG_LINKS.md")"
[[ "$actual" == "- See [the guide](https://example.invalid/repo/blob/v2.0.0/docs/guide.md#setup), [the site](https://example.invalid/x), and [notes](#local)." ]] ||
  fail "relative links were not rewritten: $actual"
actual="$("$script" v2.0.0 "$test_root/CHANGELOG_LINKS.md")"
[[ "$actual" == *"](./docs/guide.md#setup)"* ]] || fail "links changed without a link base: $actual"

{
  echo "## 3.0.0 - 2026-04-01"
  echo
  head -c 130000 /dev/zero | tr '\0' 'x'
  echo
} > "$test_root/CHANGELOG_LARGE.md"
if "$script" v3.0.0 "$test_root/CHANGELOG_LARGE.md" >/dev/null 2>&1; then
  fail "oversized section did not fail"
fi

if "$script" v1.1.0 "$test_root/CHANGELOG.md" >/dev/null 2>&1; then
  fail "empty section did not fail"
fi
if "$script" v9.9.9 "$test_root/CHANGELOG.md" >/dev/null 2>&1; then
  fail "missing section did not fail"
fi
if "$script" v1.2.1-rc.1 "$test_root/CHANGELOG.md" >/dev/null 2>&1; then
  fail "non-release tag did not fail"
fi
if "$script" v1.2.1 "$test_root/missing.md" >/dev/null 2>&1; then
  fail "missing changelog did not fail"
fi

echo "release notes script tests passed"
