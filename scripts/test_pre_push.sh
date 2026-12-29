#!/usr/bin/env bash
set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
hook="$repo_root/.githooks/pre-push"
# The hook delegates to a Makefile target; the stub make below would accept any
# target name, so verify the real target exists before exercising the hook.
grep -q '^preflight:' "$repo_root/Makefile" || {
  echo "Makefile has no preflight target for the pre-push hook" >&2
  exit 1
}
unset $(git rev-parse --local-env-vars)
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_CONFIG_NOSYSTEM=1

test_root=$(mktemp -d "${TMPDIR:-/tmp}/chord-pre-push-test.XXXXXX")
trap 'rm -rf "$test_root"' EXIT
fixture="$test_root/repo"
git init -q "$fixture"
git -C "$fixture" config user.name test
git -C "$fixture" config user.email test@example.invalid
printf base > "$fixture/tracked.txt"
git -C "$fixture" add tracked.txt
git -C "$fixture" commit -qm initial
printf changed > "$fixture/tracked.txt"
git -C "$fixture" commit -qam update
git -C "$fixture" worktree add -qb hook-test "$test_root/worktree"

mkdir "$test_root/bin"
cat > "$test_root/bin/make" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$CHORD_HOOK_TEST_MAKE_LOG"
if [[ ! -d "$CHORD_HOOK_TEST_FOREIGN_REPO" ]]; then
  git init -q --bare "$CHORD_HOOK_TEST_FOREIGN_REPO"
fi
[[ $(git --git-dir="$CHORD_HOOK_TEST_FOREIGN_REPO" rev-parse --is-bare-repository) == true ]]
SH
chmod +x "$test_root/bin/make"

for checkout in "$fixture" "$test_root/worktree"; do
  git_dir=$(git -C "$checkout" rev-parse --absolute-git-dir)
  foreign_repo="$test_root/$(basename "$checkout").git"
  make_log="$test_root/$(basename "$checkout").make.log"
  : > "$make_log"
  if ! output=$(cd "$checkout" && \
    GIT_DIR="$git_dir" GIT_WORK_TREE="$checkout" GIT_INDEX_FILE="$git_dir/index" \
    CHORD_HOOK_TEST_FOREIGN_REPO="$foreign_repo" CHORD_HOOK_TEST_MAKE_LOG="$make_log" \
    PATH="$test_root/bin:$PATH" "$hook" </dev/null 2>&1); then
    printf 'pre-push failed in hook environment:\n%s\n' "$output" >&2
    exit 1
  fi
  [[ $(git -C "$checkout" config --get core.bare) == false ]] || {
    echo "pre-push changed repository core.bare" >&2
    exit 1
  }
  [[ -z $(git -C "$checkout" status --porcelain) ]] || {
    echo "pre-push changed the checkout or index" >&2
    exit 1
  }
  grep -qx "preflight" "$make_log" || {
    echo "pre-push hook did not run the preflight gate" >&2
    exit 1
  }
  # Without stdin refs the changed paths are unknown, so every gate runs.
  grep -qx "resource-scripts-check" "$make_log" || {
    echo "pre-push hook with unknown changed paths skipped resource-scripts-check" >&2
    exit 1
  }
done

# A release-tag fast path is allowed only when the release script provides
# the exact CI-verified SHA and every pushed ref is that lightweight tag.
release_tag="v1.2.3"
git -C "$fixture" tag "$release_tag"
release_sha=$(git -C "$fixture" rev-parse "refs/tags/$release_tag^{commit}")
zero_sha=0000000000000000000000000000000000000000
release_make_log="$test_root/release-tag.make.log"
release_foreign_repo="$test_root/release-tag.git"

run_release_hook() {
  local verified_sha="$1"
  shift
  : > "$release_make_log"
  if [[ -n "$verified_sha" ]]; then
    (cd "$fixture" && printf '%s\n' "$@" | \
      CHORD_RELEASE_CI_VERIFIED_SHA="$verified_sha" \
      CHORD_HOOK_TEST_FOREIGN_REPO="$release_foreign_repo" \
      CHORD_HOOK_TEST_MAKE_LOG="$release_make_log" \
      PATH="$test_root/bin:$PATH" "$hook" origin ssh://example.invalid/repo.git)
  else
    (cd "$fixture" && printf '%s\n' "$@" | \
      CHORD_HOOK_TEST_FOREIGN_REPO="$release_foreign_repo" \
      CHORD_HOOK_TEST_MAKE_LOG="$release_make_log" \
      PATH="$test_root/bin:$PATH" "$hook" origin ssh://example.invalid/repo.git)
  fi
}

output=$(run_release_hook "$release_sha" \
  "refs/tags/$release_tag $release_sha refs/tags/$release_tag $zero_sha")
[[ "$output" == *"skipping duplicate checks for release tag"* ]] || {
  printf 'verified release tag did not skip duplicate checks:\n%s\n' "$output" >&2
  exit 1
}
[[ ! -s "$release_make_log" ]] || {
  echo "verified release tag unexpectedly invoked make" >&2
  exit 1
}

# A mismatched SHA or an ordinary tag push must run the regular checks.
output=$(run_release_hook "1111111111111111111111111111111111111111" \
  "refs/tags/$release_tag $release_sha refs/tags/$release_tag $zero_sha")
[[ "$output" == *"running lightweight checks"* && -s "$release_make_log" ]] || {
  printf 'mismatched release SHA skipped checks:\n%s\n' "$output" >&2
  exit 1
}

output=$(run_release_hook "" \
  "refs/tags/$release_tag $release_sha refs/tags/$release_tag $zero_sha")
[[ "$output" == *"running lightweight checks"* && -s "$release_make_log" ]] || {
  printf 'ordinary tag push skipped checks:\n%s\n' "$output" >&2
  exit 1
}

# Mixed branch/tag pushes must not use the release-tag fast path.
output=$(run_release_hook "$release_sha" \
  "refs/tags/$release_tag $release_sha refs/tags/$release_tag $zero_sha" \
  "refs/heads/main $release_sha refs/heads/main $zero_sha")
[[ "$output" == *"running lightweight checks"* && -s "$release_make_log" ]] || {
  printf 'mixed branch/tag push skipped checks:\n%s\n' "$output" >&2
  exit 1
}

# A push whose new commits touch only documentation skips the Go gates but
# still runs the docs checks; any other path keeps the full gate.
cat > "$test_root/bin/npx" <<'SH'
#!/usr/bin/env bash
printf 'npx %s\n' "$*" >> "$CHORD_HOOK_TEST_MAKE_LOG"
SH
chmod +x "$test_root/bin/npx"

base_sha=$(git -C "$fixture" rev-parse HEAD)
mkdir -p "$fixture/docs"
printf '# Guide\n' > "$fixture/docs/guide.md"
printf '# Changes\n' > "$fixture/CHANGELOG.md"
git -C "$fixture" add docs/guide.md CHANGELOG.md
git -C "$fixture" commit -qm docs
docs_sha=$(git -C "$fixture" rev-parse HEAD)
printf 'package main\n' > "$fixture/main.go"
git -C "$fixture" add main.go
git -C "$fixture" commit -qm code
code_sha=$(git -C "$fixture" rev-parse HEAD)

output=$(run_release_hook "" \
  "refs/heads/main $docs_sha refs/heads/main $base_sha")
[[ "$output" == *"no Go-relevant changes"* ]] || {
  printf 'docs-only push did not skip the Go gates:\n%s\n' "$output" >&2
  exit 1
}
if grep -qx "preflight" "$release_make_log"; then
  echo "docs-only push unexpectedly ran preflight" >&2
  exit 1
fi
for expected in docs-check docs-examples-check "npx -y markdownlint-cli2"; do
  grep -qx "$expected" "$release_make_log" || {
    printf 'docs-only push did not run %s\n' "$expected" >&2
    exit 1
  }
done
if grep -qx "resource-scripts-check" "$release_make_log"; then
  echo "docs-only push unexpectedly ran resource-scripts-check" >&2
  exit 1
fi

output=$(run_release_hook "" \
  "refs/heads/main $code_sha refs/heads/main $base_sha")
grep -qx "preflight" "$release_make_log" || {
  printf 'mixed docs/code push skipped preflight:\n%s\n' "$output" >&2
  exit 1
}
grep -qx "docs-check" "$release_make_log" || {
  printf 'mixed docs/code push skipped docs checks:\n%s\n' "$output" >&2
  exit 1
}

output=$(run_release_hook "" \
  "refs/heads/main $code_sha refs/heads/main $docs_sha")
grep -qx "preflight" "$release_make_log" || {
  printf 'code-only push skipped preflight:\n%s\n' "$output" >&2
  exit 1
}
if grep -qx "resource-scripts-check" "$release_make_log"; then
  echo "code-only push unexpectedly ran resource-scripts-check" >&2
  exit 1
fi

# A remote SHA that is not available locally cannot be diffed safely.
output=$(run_release_hook "" \
  "refs/heads/main $docs_sha refs/heads/main 2222222222222222222222222222222222222222")
grep -qx "preflight" "$release_make_log" || {
  printf 'unknown remote SHA skipped preflight:\n%s\n' "$output" >&2
  exit 1
}

# Tooling outside the Go gates runs only its own checks.
git -C "$fixture" checkout -q "$docs_sha"
mkdir -p "$fixture/scripts" "$fixture/.github/workflows"
printf '#!/usr/bin/env bash\n' > "$fixture/scripts/helper.sh"
printf 'name: test\n' > "$fixture/.github/workflows/test.yml"
git -C "$fixture" add scripts/helper.sh .github/workflows/test.yml
git -C "$fixture" commit -qm tooling
tooling_sha=$(git -C "$fixture" rev-parse HEAD)
output=$(run_release_hook "" \
  "refs/heads/main $tooling_sha refs/heads/main $docs_sha")
[[ "$output" == *"no Go-relevant changes"* ]] || {
  printf 'tooling-only push did not skip the Go gates:\n%s\n' "$output" >&2
  exit 1
}
grep -qx "resource-scripts-check" "$release_make_log" || {
  echo "tooling-only push skipped resource-scripts-check" >&2
  exit 1
}
for unexpected in preflight docs-check; do
  if grep -qx "$unexpected" "$release_make_log"; then
    printf 'tooling-only push unexpectedly ran %s\n' "$unexpected" >&2
    exit 1
  fi
done

# Scripts that the Go gates run, and the Makefile, keep the full gate.
for go_path in scripts/run_tests.sh scripts/run_beside.sh scripts/deadcode-baseline/linux-amd64.txt Makefile; do
  git -C "$fixture" checkout -q "$tooling_sha"
  mkdir -p "$fixture/$(dirname "$go_path")"
  printf 'changed\n' > "$fixture/$go_path"
  git -C "$fixture" add "$go_path"
  git -C "$fixture" commit -qm "change $go_path"
  go_sha=$(git -C "$fixture" rev-parse HEAD)
  output=$(run_release_hook "" \
    "refs/heads/main $go_sha refs/heads/main $tooling_sha")
  grep -qx "preflight" "$release_make_log" || {
    printf '%s change skipped preflight:\n%s\n' "$go_path" "$output" >&2
    exit 1
  }
  grep -qx "resource-scripts-check" "$release_make_log" || {
    printf '%s change skipped resource-scripts-check:\n%s\n' "$go_path" "$output" >&2
    exit 1
  }
done

# A push that adds no commits (here, a tag on a commit the remote already
# has) has nothing new to check.
git -C "$fixture" checkout -q "$tooling_sha"
remote_repo="$test_root/remote.git"
git init -q --bare "$remote_repo"
git -C "$fixture" remote add origin "$remote_repo"
git -C "$fixture" push -q --no-verify origin "$tooling_sha:refs/heads/main"
git -C "$fixture" fetch -q origin
git -C "$fixture" tag v9.9.9 "$tooling_sha"
output=$(run_release_hook "" \
  "refs/tags/v9.9.9 $tooling_sha refs/tags/v9.9.9 $zero_sha")
[[ "$output" == *"no new commits to push"* && ! -s "$release_make_log" ]] || {
  printf 'push without new commits ran checks:\n%s\n' "$output" >&2
  exit 1
}

echo "pre-push hook environment, release-tag, and gate selection checks passed"
