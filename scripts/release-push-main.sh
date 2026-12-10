#!/usr/bin/env bash
# Push the release candidate to origin/main: the magi-staging stage gate (NERV, mode "script").
#
# NERV runs this with NERV_REPO_DIR (the checkout to push from) and NERV_CANDIDATE_SHA (the commit
# the release is for). The candidate has to be on the local main already: this script publishes
# main, it does not move it. When origin/main already contains the candidate there is nothing to
# do, and a rerun of the gate passes without pushing again.
#
# Exit 0 = the candidate is on origin/main; anything else = the gate failed, with the reason on stderr.
set -euo pipefail

fail() { printf "release-push-main: %s\n" "$*" >&2; exit 1; }

: "${NERV_REPO_DIR:?NERV_REPO_DIR is not set (the checkout to push from)}"
: "${NERV_CANDIDATE_SHA:?NERV_CANDIDATE_SHA is not set (the commit this release is for)}"
remote="${RELEASE_PUSH_REMOTE:-origin}"
branch=main

cd "$NERV_REPO_DIR" || fail "cannot enter $NERV_REPO_DIR"
git rev-parse --git-dir >/dev/null 2>&1 || fail "$NERV_REPO_DIR is not a git checkout"

sha=$(git rev-parse --verify --quiet "${NERV_CANDIDATE_SHA}^{commit}") ||
  fail "candidate $NERV_CANDIDATE_SHA is not a commit in this checkout"
git rev-parse --verify --quiet "refs/heads/$branch" >/dev/null || fail "there is no local $branch"

# The candidate must already be on the local main: a release is cut from main, never from a side
# branch that happens to be checked out.
if ! git merge-base --is-ancestor "$sha" "refs/heads/$branch"; then
  fail "candidate $sha is not on local $branch; integrate it into $branch first"
fi

# Ask the remote what its main is now, not the possibly stale remote-tracking ref.
git fetch --quiet "$remote" "+refs/heads/$branch:refs/remotes/$remote/$branch" ||
  fail "could not fetch $branch from $remote"

if git merge-base --is-ancestor "$sha" "refs/remotes/$remote/$branch"; then
  printf "release-push-main: %s is already on %s/%s; nothing to push\n" "$sha" "$remote" "$branch"
  exit 0
fi

# A non-fast-forward is refused by the remote, which is the right answer: this gate never forces.
git push "$remote" "refs/heads/$branch:refs/heads/$branch" || fail "push of $branch to $remote was refused"
printf "release-push-main: pushed %s to %s/%s (candidate %s)\n" "$(git rev-parse --short "refs/heads/$branch")" "$remote" "$branch" "$sha"
