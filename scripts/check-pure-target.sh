#!/bin/sh
# Checks that `make pure` catches a forbidden import in the loop: in a
# scratch copy of the working tree it passes as checked out, then fails once
# the loop imports time, and once it imports internal/config.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/pure-target.XXXXXX")
trap 'rm -rf "$scratch"' EXIT

cd "$root"
git ls-files -co --exclude-standard | grep -v '^web/' | rsync -a --files-from=- . "$scratch/"
mkdir -p "$scratch/bin"
probe="$scratch/internal/supervisor/loop/zz_purity_probe.go"

cd "$scratch"
if ! make --no-print-directory pure >"$scratch/out" 2>&1; then
	cat "$scratch/out" >&2
	echo "check-pure-target: make pure fails on the checked-out tree" >&2
	exit 1
fi

for imp in time github.com/padmk/portside/internal/config; do
	printf 'package loop\n\nimport _ "%s"\n' "$imp" >"$probe"
	if make --no-print-directory pure >"$scratch/out" 2>&1; then
		echo "check-pure-target: make pure passed with the loop importing $imp" >&2
		exit 1
	fi
	if ! grep -q "stays pure.*not $imp\$" "$scratch/out"; then
		cat "$scratch/out" >&2
		echo "check-pure-target: make pure failed without naming the import of $imp" >&2
		exit 1
	fi
	rm "$probe"
done
echo "check-pure-target: ok"
