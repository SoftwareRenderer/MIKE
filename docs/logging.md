# Logging

Every diagnostic MIKE writes, and the shape it writes it in. The rule is in `AGENTS.md → Project Contracts`; this
file holds the vocabulary, the level policy and what a test does to read a line back.

## What this owns

The `pkg/logging` package and every call site that writes a diagnostic. It does not own the flight recorder
or the ad-hoc probes, which `docs/testing.md` describes.

## What must stay true

- **Runtime diagnostics go through `pkg/logging`.** A `log.Printf` outside a test is a regression: an unstructured
  line has no `component`, so it is invisible to the grep that finds everything about one subsystem.
  Startup fatal exits in `main` use `log.Fatalf` before the serving cleanup path exists.
- **A `Serve()` error never uses `log.Fatalf`.** Log through `pkg/logging`, run signal cleanup, and exit 1.
- **`component` is one of the constants in `pkg/logging/logging.go`.** Copy an entry rather than inventing
  one, and name the subsystem a reader would grep for.
- **`task_id` and `project_id` are attributes**, lifted with `With` (`logging.TaskID`, `logging.ProjectID`,
  `logging.BuildID`), never text inside the message. One grep on `task_id=` then finds a whole run.
- **The level says who is affected, not how bad it sounds.** `Error` when the fault reaches a person, `Warn`
  when the run continued, `Info` for a state change worth keeping, `Debug` for chatter. A line is not raised
  to `Error` because the word "failed" is in it.
- **The `Infof`/`Warnf`/`Errorf`/`Debugf` forms are printf wrappers**, so `go vet` checks every call site's
  arguments. `logging.Info` takes no format string, and a message holding a `%` goes through `Infof`.

## Reading a line back in a test

A test captures with `logging.TestSink()` (`pkg/logging`). It returns a buffer and a `restore` func; defer
the restore, or the test leaves the shared log pointed at its own buffer for every test after it.
`log.SetOutput` captures nothing from this package, because the handler writes to its own writer, so a test
that reaches for it reads an empty buffer and proves nothing.

## Checking this

`go test ./pkg/logging/` fails when the package's own contract breaks. `make lint` is the gate for a
call site's format arguments: `go vet`'s printf analyzer does resolve the `f`-suffixed methods through
`logf` to `fmt.Sprintf`, so a mismatched verb is reported at the call site that wrote it.