#!/usr/bin/env bash
# The frontend unit lane, in one place: `make test-frontend`, `make test-frontend-diff` and `npm test`
# all come through here, so there is one command to correct when the lane moves.
#
#   scripts/run-unit.sh [extra bun test flags...]
#
# The files are named explicitly because Bun's own discovery matches only `.test`/`.spec`, and the
# lane's are `*.unit.ts` / `*.unit.svelte.ts`. `bunfig.toml` sets `root = "src"`, which is what keeps a
# bare `bun test` in this directory off the Playwright specs under `tests/e2e/`.
#
# The three flags are flags and not `bunfig.toml` keys because Bun accepts unknown keys there and then
# ignores them, which turns a dropped setting into a red or slow lane with no explanation:
#
#   --conditions=browser  Svelte's exports map otherwise resolves to its server build and every mounted
#                         component dies on `lifecycle_function_unavailable`.
#   --parallel=N          Without it the run is serial: 105 s against 33 s for the lane on 8 workers.
#   --isolate             Each file gets a fresh global object. Without it, one file's globals are
#                         another's setup, and the failures move around with the worker count.
set -uo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

bun_bin="${BUN:-bun}"
if ! command -v "$bun_bin" >/dev/null 2>&1; then
    echo "run-unit.sh: no bun on PATH — install it, or set BUN=/path/to/bun" >&2
    exit 1
fi

exec "$bun_bin" test --conditions=browser --parallel=8 --isolate "$@" \
    $(find src -name '*.unit.ts' -o -name '*.unit.svelte.ts' | sed 's|^|./|' | sort)
