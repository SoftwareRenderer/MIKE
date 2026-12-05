# Licensing

What MIKE is licensed under, what may be linked into it, and how the notices are regenerated when a
dependency changes. The rule lives in `AGENTS.md → Security`; this file holds the commands and what each
one over-claims about.

## What this owns

The license of the shipped artifact and of every extension's tree. It does not own the runtime image's
installed programs: podman, crun, runsc and git are separate executables a person installs, not dependencies
MIKE links, so their licences are not this file's subject.

## What must stay true

- MIKE is Apache-2.0, and linking it does not change a dependency's licence.
- **No GPL or AGPL dependency.** MPL-2.0 is fine, and an MPL-2.0 file is never modified by MIKE.
- An Apache-2.0 dependency carrying a `NOTICE` requires that content in ours. A dependency's header or
  `NOTICE` is never removed, from source or from the distributed artifact.
- A build-only dependency stays out of what ships: the rule is about what is compiled or bundled into the
  binaries, not about what `go.mod` lists.
- Each extension carries its own `LICENSE`, `NOTICE` and `THIRD_PARTY_NOTICES.md`.

## Regenerating the notices

Run these whenever a dependency is added, removed or upgraded:

```bash
go mod tidy
go list -deps -f '{{if .Module}}{{.Module.Path}}{{end}}' ./backend/... ./pkg/... . | sort -u
npx license-checker --production --summary
```

`go mod tidy` syncs `go.mod` to what the packages import. `go list -deps` over the Go scope is the Go side's
list of modules a compiled package reaches. `license-checker` reads `frontend/package.json`, so it is the
npm side. Every one of them **over**-claims against what ships: the Go list names modules the linker
drops, and the npm list names packages that never reach `frontend/dist`. Edit `THIRD_PARTY_NOTICES.md` and
`NOTICE` down to what the shipped binaries and the built SPA actually carry, rather than pasting either
output in.

## Checking this

`go list -deps -f '{{if .Module}}{{.Module.Path}}{{end}}' ./backend/... ./pkg/... . | sort -u` is the
measuring command: it re-lists the modules a change reaches, and a person reads the two notice files
against it. No gate makes that comparison, so nothing here goes red when a dependency is added and its
licence is left out.

`make package` is the one mechanical check: it refuses a tree with no `NOTICE` or no
`THIRD_PARTY_NOTICES.md`. It checks those files are there, never that their content matches the
dependency set.