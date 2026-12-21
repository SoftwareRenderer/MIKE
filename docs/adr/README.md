# Architectural Decision Records

A record of a decision: what was chosen, what it replaced, what it costs, and the command or test that re-measures it. Why this directory exists, and why a record is written when the choice is made, is ADR-0001.

`AGENTS.md` holds the rule, `docs/<subsystem>.md` holds the rule and the invariants that follow from
it, and this directory holds **why the rule is this shape**. A subsystem doc that catches itself
arguing — a measurement, a rejected alternative, a sentence in the past tense — is describing a decision
that was never written down: write the record now, while the alternatives are still known.

## What belongs here, and what does not

| Belongs | Does not belong |
|---|---|
| A choice between options someone would plausibly choose differently (a port vs. stdio, a hash vs. a position, `memory.max` vs. `memory.high`) | A rule with no plausible alternative ("never log the master password") — that is `AGENTS.md` |
| The measurement the decision rests on, with the command that re-runs it | The current list of variables, routes or files — that is a table of record in the subsystem doc, or generated |
| What the decision gives up, and the case that would reopen it | A work plan or a backlog: open one as `**Status:** proposed` |
| Why the plausible alternative does not work, argued from how the system behaves | A day-by-day account of what was tried and then reversed, in any document |
| — | A decision taken before this practice existed. Nobody remembers what was weighed then, so give the current reason in the subsystem doc instead (ADR-0001) |

## The shape

`NNNN-kebab-case.md`, numbered once and never reused. The next free number is the lowest one no file in this
directory carries — read the directory, do not trust a number written here, because a hand-kept counter goes
stale the first time a record is added or removed. Six parts, no more:

```markdown
# ADR-NNNN — The bridge gets no port inside the container

**Status:** accepted

**Rules that follow:** `docs/sandbox-bridge.md → Why the bridge never gets a port`

## Abstract
Two or three sentences: what was decided and what it changes. Enough that a reader can stop here.

## Context
What the tree looked like and what forced a choice. Two or three sentences.

## Decision
One paragraph, in the present tense, naming the mechanism.

## Consequences
What this makes cheap, what it makes impossible, and what would reopen it.
```

- **Title**: the heading and the file name carry the two halves between them. The file name states the
  decision, and it is the citable half — `scripts/docs-check.py` matches the path and reads no heading, and
  the name is written once alongside the number and kept. The heading may state why the record exists rather
  than what was chosen, for the reader who arrives by link and wants the purpose first. What stays put is the
  decision, in the file name and in the index row below; the heading is free prose and can be reworded at any
  time.
- **Status** is `accepted`, `proposed` (a decision not yet taken — this is where a plan lives),
  `superseded by NNNN`, or `deprecated`. A record describes the decision **as it stands**: what a later day
  learns replaces the sentence it made false, in the same section, rather than piling underneath it, so a
  reader is given one answer and not a transcript. What a record owes its reader is the present reason and the
  measurement behind it; the dates that stay are the ones still load-bearing. A new number is for a decision
  that abandons the old record's premise outright; until then, the record that owns the venue owns the change.
  That is the only history an ADR directory keeps on purpose.
- **Abstract** is the whole decision in two or three sentences, for the reader who needs the answer and
  not the argument. It states the choice and its effect; the reasoning belongs below it.
- **Evidence** is inline where it is short — a figure, a host, the date it was measured — and always
  carries the command or the test that re-measures it, so a reader on a different machine knows which
  half to distrust.
- A record names the rule or subsystem doc it grounds (`**Rules that follow:**`), and that is the usual
  extent of the linking: the doc states the rule and does not carry the argument or link the record. A
  reader who wants the reasoning comes to the index here. `scripts/docs-check.py` refuses a record that
  names no rule, and a superseded pointer that names nothing.
- Past tense, superseded paths and figures that a newer measurement will beat are welcome **here** and
  refused elsewhere; that is what the gate's limits on length and past-tense sentences enforce. Welcome is
  not the mode — a measurement reads in the past tense, a decision does not.

## Index

| # | Decision | Status |
|---|---|---|
| [0001](0001-key-decisions-are-recorded.md) | Key decisions get a numbered file, written when the choice is made and never backfilled | accepted |
| [0002](0002-image-builds-run-in-a-sandbox-container-over-a-commit-subtree.md) | An image build runs in a one-shot gVisor container with the project's own sandbox configuration, over a subtree of a pinned commit | accepted |
| [0003](0003-board-data-is-keyed-to-a-principal-and-the-deployment-surface-to-an-admin.md) | MIKE keys board data to an opaque principal and holds no user directory | proposed |
