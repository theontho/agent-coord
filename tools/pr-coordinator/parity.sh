#!/usr/bin/env bash
# Run the CLI tests against the Python reference and the Go port, then diff
# their normalized transcripts (argv, exit status, stdout, stderr per command).
# Usage: ./parity.sh [go test -run REGEX]   (default: all tests)
# Exit status is nonzero when any transcript differs or a test fails on
# either implementation.
set -uo pipefail
cd "$(dirname "$0")"
run=${1:-.}
out=$(mktemp -d "${TMPDIR:-/tmp}/pr-coord-parity.XXXXXX")
status=0
for impl in python go; do
  if ! PR_COORD_IMPL=$impl PR_COORD_TRANSCRIPT=$out/$impl go test -count=1 -run "$run" . >"$out/$impl.log" 2>&1; then
    echo "tests failed against $impl (see $out/$impl.log)"
    grep -E '^(--- FAIL|FAIL|ok)' "$out/$impl.log" | head -40
    status=1
  fi
done
if ! diff -ru "$out/python" "$out/go" >"$out/diff.txt"; then
  echo "transcripts differ:"
  cat "$out/diff.txt"
  status=1
else
  echo "parity: $(ls "$out/go" 2>/dev/null | wc -l | tr -d ' ') transcripts identical"
fi
echo "artifacts: $out"
exit $status
