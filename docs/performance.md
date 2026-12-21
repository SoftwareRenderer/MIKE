# Performance is a measured number, not an opinion

The lane owns the question "did the tree get slower". It answers it with numbers frozen in a baseline
and re-measured on demand, so a cost is argued about with a figure rather than a feeling.

## What this owns

`scripts/perfprobe` runs the lane and compares it against `scripts/perfprobe/baseline.json`.
`backend/server/perf_bench_test.go` holds the scenarios. Neither runs a container, an LLM or a real
agent turn: the lane measures the server's own request path, stream and watchers, and says nothing about
sandbox start-up or model latency, which belong to `make sandbox-probe` and to a task's own timing.

The scenarios are the work a person actually does:

| Scenario | What it costs |
|---|---|
| `PerfRequestMix` | one round of everything the board sends, compressed |
| `PerfMessageWindow` | one 25-row window of a thread, with the tool-result work it implies |
| `PerfThreadPaging` | the page older than the window the client holds |
| `PerfBoardAndTaskList` | the board and the list, on the busiest project |
| `PerfGitPanel` | status, branches, log and diff — each shells out to git |
| `PerfCompressed` / `PerfUncompressed` | the same mix with and without brotli; the gap is the compressor |
| `PerfStreamFanout` | one broadcast to the clients a subscribed board keeps open |
| `PerfFileWatch` | one keystroke: a write lands, the watcher wakes git, the board is told |

## What must stay true

- **A scenario measures the path, not the seed.** The board is built once per process and every
  scenario reads it; nothing in a measured loop creates its own fixture.
- **A request goes through the chain a browser uses.** CORS, session, CSRF and compression sit in front
  of every measured route, in the order the listener installs them.
- **One session serves the lane.** A login per request would measure the passkey ceremony.
- **The baseline records the board it was frozen against.** A fixture board and the synthetic one cost
  different things, so `perfprobe` refuses to compare one against the other.
- **A baseline is graded only against the bytes of the board it was frozen from.** A data directory is a
  live thing: the server writes it while the lane reads it, so two extractions minutes apart seed
  different threads. The fixture's SHA-256 rides in the baseline, and a run whose board differs is
  refused before it measures anything rather than graded into a false FAIL.
- **A baseline belongs to a machine.** Numbers from a 16-core host and a 2-core host are not the same
  claim; the host that runs the gate is the host that freezes the baseline.
- **The lane is inert in the normal suite.** `go test` runs no benchmark, and seeding starts only when a
  scenario asks.
- **Conversation text never lands in the tree.** A fixture is written under the output directory, and
  the baseline holds numbers only.
- **A row the handler rewrites answers as the same bytes every time.** The message window rewrites two
  kinds of row on the way out: a `write_file` call's file body, and a long tool output. A rewrite that
  ordered its members as a Go map orders them answers one unmoved conversation with different bytes on
  every read, so the ETag above never matches and a reopened task refetches the thread.
  `rewriteToolJSON()` copies the members it does not change.
  `TestARewrittenWindowIsAnsweredFromARevalidatableCopy` reads one window five times and fails on the
  first byte that moved.
- **A fast path may only answer when it is sure.** `toolNameOf()` and `outputMayBeTruncated()` decide
  what the window decodes. Each is pinned against the decode it stands for: the two fuzz targets in
  `handler_message_probe_test.go` fail on a name the decode would not have given, or on an output
  `toolresult.Truncate` would cut that the prefilter waved through.

## What the lane has already found

These came out of `make perf-profile` against a seeded board, not out of a reading of the code. Each is
named with what it measured, because the next reader should be able to check it.

- **The compressor was the route.** One brotli writer costs about 5.5 MB of hash table and ring buffer
  to make for a 200 KB body — 43% of everything the message window allocated, in one place — and reusing
  one costs 18 KB. `compress.go` keeps a free list per window width up to a 1 MiB window and leaves the
  wider ones to allocate, because a pooled writer holds its window's memory until the collector empties
  the pool. The message window went from 4.71 MB to 1.11 MB and from 4,089 to 2,885 allocations per read.
  `PerfUncompressed`, which this change cannot touch, moved on the tool work below and not on this —
  which is what the pair of scenarios is for.
- **Deciding which tool ran should not read the tool's arguments.** An `edit_file` call carries a file's
  new contents under `args`, and the window decoded the whole blob — twice per row — to ask which tool it
  was. The walk stops at the member it wants; the alloc profile's third and fourth entries after the
  compressor went with it.
- **A tool result is not decoded to find out that it does not need decoding.** `outputMayBeTruncated()`
  reads a blob's length and its `\n` escapes and declines the whole decode for a row too short to cut.
  This one is insurance rather than a win on the frozen board. With the prefilter turned off the message
  window measured 1.00 MB, inside the run's own spread, because that board's outputs are long enough that
  the prefilter seldom gets to decline anything. It costs a length check, and it buys the decode back on a
  board of short results.

Attributing a cost to a change means turning the change off and measuring, not reading the profile and
agreeing. Each row below is the cheapest of five repetitions of `BenchmarkPerfMessageWindow` on the frozen
fixture with one fast path disabled by hand:

| the fast path turned off | B/op | allocs/op | ns/op |
|---|---|---|---|
| none — as shipped | 1.05 MB | 2,883 | 2.38 ms |
| the brotli free list | 4.30 MB | 2,946 | 2.89 ms |
| the member walk for the tool name | 1.83 MB | 3,998 | 2.72 ms |
| the truncation prefilter | 1.00 MB | 2,892 | 2.31 ms |
| all three | 4.70 MB | 4,086 | 2.94 ms |

The compressor and the member walk are where the bytes were: with all three off, one read costs 4.5x the
bytes and 1,203 more allocations than it does as shipped. The prefilter changed nothing on this board,
which is why it carries a fuzz target rather than a benchmark win.
- **A profile that recorded nothing must fail, not print nothing.** `pprof.Lookup("alloc_space")` is not
  a registered profile — it returns nil, and `_ = p.WriteTo(f, 0)` wrote an empty file and called that a
  result. The lane asks for `"allocs"` (the cumulative one; `"heap"` answers only what is still live, and
  a request path that drops every body keeps nothing) and fails when a written profile is empty.

## How it is held

`perfEnvironment` builds one `perfEnv` behind a mutex and a recorded failure, so a bad seed fails the
first scenario with its real reason and repeats that reason afterwards instead of cascading. `TestMain`
owns the shared board's lifetime, because the first scenario to finish must not close what the last one
still reads.

Seeding has two sources. `perfBuild` writes the shape from a fixed seed when nothing is named, so a
machine with no data directory still produces comparable numbers. `--fixture-from` reads a real data
directory through SQLite in read-only mode, keeps the newest 250 rows of the busiest tasks, and writes
the JSONL that `PERF_FIXTURE` reads back verbatim. Roles, tool mix and payload sizes come out of the
database rather than out of an imagination, which matters: a guessed mix made the tool-result redaction
look four times cheaper than it is.

`measure` runs `go test -bench` with `-count` repetitions and `-benchmem`; `parseBench` takes the
cheapest repetition of each scenario — for the clock and for the allocator both — and reports the
coefficient of variation of ns/op as `Spread`. A spread over `-noise` prints as untrustworthy rather
than as a win. `compare` fails a scenario that exceeds `-max-slower` in time, `-max-grow` in allocations or
`-max-bytes` in bytes per operation, and passes a scenario the baseline has never seen: new work cannot
be a regression against itself. Allocations are the sharp instrument — a request that builds one more
struct per row shows up there at once — so it carries the tight threshold, 10%. Bytes are the coarse one
and carry 25%.

The cheapest repetition, not the median, because bytes are not the deterministic quantity they look
like. What a request allocates depends on what the buffers it borrowed were last used for: the JSON
encoder pools its encode buffers and the brotli free list is emptied by the collector. Five repetitions of
the message window on the frozen fixture measured between 0.96 MB and 1.15 MB per read, which is 20% above
its own floor. That spread is wider than the threshold a regression has to clear. The allocation *count*
never moved further than 0.2% from 2,882. The floor is what the code needs; the rest is buffer history,
and the byte threshold is what forgives it.

Nothing in the fixture may depend on the clock or on randomness for the same reason. The project
directories under the lane's data directory are named after the project rather than by `os.MkdirTemp`,
because a project's id is the basename of its path. A random id made every row of the board a different
number of bytes between two runs of the same command, and a payload that changes length changes how many
doublings the response pays for.

## Checking this

`make perf` fails when a scenario crosses its threshold, and `make perf-update` re-freezes the baseline
after an intentional change. The lane is deliberately outside `make check`: it is slow, and its numbers
belong to the machine that runs it. Its own tests are inside, next to the other gates' self-tests.
`make test-perfprobe` tests the gate itself: the parser, the
estimator, the thresholds and the baseline file, in both directions. The gate is worthless if its parser
drops a column, so that is the first thing it pins.

```bash
make perf                                  # compare against scripts/perfprobe/baseline.json
make perf DATA_DIR=~/data                  # measure against a real board
make perf-update DATA_DIR=~/data           # freeze those numbers as the expectation
make perf-profile PROFILE=cpu              # pprof files under /tmp/mike-perf
make test-perfprobe                        # the gate's own tests
```

Read a profile with `go tool pprof -top /tmp/mike-perf/cpu-PerfRequestMix.out`, and read a `cpu-*` one
with an allocation profile beside it before believing a name at the top: `pprof`'s allocation sampling is
what a `PROFILE=alloc` run turns up to 1 in 1 byte, which puts the runtime's own bookkeeping on top of
the CPU profile. A live server answers
the same questions from its own pprof endpoint, and from the flight recorder the server writes into its
data directory, which `go tool trace -http=:8080` opens. A number that moves between runs is a
load-sensitivity problem, not a result: **`docs/testing.md → Tests that fail only under load`**.
