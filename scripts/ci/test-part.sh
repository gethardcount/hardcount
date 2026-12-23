#!/usr/bin/env bash
# Prints the packages of one part of the database tests, one per line. CI
# splits the suite so its parts run at the same time, each on its own
# Postgres.
#
#   scripts/ci/test-part.sh 1
#
# Parts 1 and 2 are named here, to take about as long as part 3. Part 3 is
# every other package, so a new package is always in one.
set -euo pipefail

PART1="internal/invoice internal/platform/leader"
PART2="internal/api internal/platform/migrate internal/user"

module="$(go list -m)"
paths() { for p in $1; do echo "$module/$p"; done; }

case "${1:-}" in
  1) paths "$PART1" ;;
  2) paths "$PART2" ;;
  3)
    all="$(go list ./...)"
    grep -vxF -f <(paths "$PART1 $PART2") <<<"$all"
    ;;
  *) echo "usage: scripts/ci/test-part.sh 1|2|3" >&2; exit 2 ;;
esac
