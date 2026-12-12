#!/bin/sh
# changed-since.sh BASE PATH...: exits 0 when the working tree differs
# under any PATH from its merge base with BASE (committed, staged,
# unstaged or new untracked files), 1 when it does not. Without a merge
# base it says so and exits 0, so a check it guards runs rather than
# being skipped.
set -eu
base_ref=$1
shift
if ! base=$(git merge-base HEAD "$base_ref" 2>/dev/null); then
	echo "changed-since: no merge base with $base_ref, treating $* as changed" >&2
	exit 0
fi
if ! git diff --quiet "$base" -- "$@"; then
	exit 0
fi
[ -n "$(git ls-files -o --exclude-standard -- "$@")" ]
