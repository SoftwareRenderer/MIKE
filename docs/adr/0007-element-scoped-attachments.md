# ADR-0007 — An element's teardown is an `{@attach}`; the component's own is an `$effect`

**Status:** accepted

**Rules that follow:** `AGENTS.md → Frontend`

## Abstract

Two lifetimes, so two mechanisms. A resource that exists while **one element** is in the DOM — an
observer, that element's own listener, a placement measurement, an extension slot injected into an
anchor — is an `{@attach}` written on that element. A resource that exists while **the component** is
alive — a window or document listener, a WebSocket, a registration, a store subscription — is an
`$effect` with a cleanup and a one-line comment naming which kind it is. `use:` is absent from the
templates; an action reused from elsewhere is folded at its one call site with `fromAction` from
`svelte/attachments`.

## Context

One mechanism served both lifetimes. Measured on the tree before this record with
`cd frontend && npm run check:effects` (2026-12-09): **45** `$effect` blocks returned a cleanup and
**153** did not; **4** `use:` action uses; **7** `$state(new Map/Set)` against **1**
`new SvelteMap`/`new SvelteSet`; **15** `class={` template literals.

The lifetimes differ where it matters. Svelte evaluates an attachment expression inside a managed
effect branch, so the attachment is torn down and re-run when the element leaves the DOM *or* when the
expression yields a different function; an `$effect` cleanup waits for the component's effect tree to
die. Pinning an element's resource to the component leaves an observer or a listener pointed at a node
that is gone while the component still believes it is watching. Pinning a component's resource to an
element does the reverse, and is measurably wrong when that element is an `{#if}` branch: the pairing
code's 2 s poll, attached to the row the `{#if}` shows, was torn down between two ticks and never
reached the second. `frontend/src/lib/components/ConfigModal/__tests__/passkeys-pairing-watch.unit.svelte.ts`
holds that measurement.

## Decision

**Element-scoped → `{@attach}`.** What the element owns is attached to it: a `ResizeObserver` or
`IntersectionObserver` over it, a listener for its own events, the rAF that places a dropdown relative
to it, the slot an extension injects into an anchor, the scroll listener on a scroller, the measure
that sizes it after mount. The attachment is a function of the element; its return value is the
teardown. `{@attach f}` passes `f`; `{@attach f()}` passes whatever `f` returned, which makes a
cleanup the attachment and silently stops the thing it was meant to keep alive.

**Component-scoped → `$effect`, with its kind named.** A listener on `window` or `document`, a
WebSocket, a service registration, a store subscription, a URL write queued in a rAF: the resource is
the component's, so its effect carries a one-line comment saying which kind it is. The comment is what
makes the next reader's judgement reviewable rather than guessed.

**Two element-shaped cases stay component-scoped, and say why.** The pairing poll stays, for the reason
above. So do the two window/document listeners gated on component state —
`frontend/src/lib/components/ConfigModal/PreferencesTab.svelte` and
`frontend/src/lib/components/ConfigModal/HelpIcon.svelte` — because the `touch` `matchMedia` read must
outlive the `{#if touch}` elements, so pinning either to one of them would tear down the very thing
that decides whether they render.

**An action is folded, not kept.** `use:` is gone; the last four uses were two actions on two elements
of `frontend/src/lib/components/DiffViewer.svelte`, and both now reach the template as
`{@attach fromAction(revealOnView, …)}` or as a plain attachment function. `svelte/attachments` (5.60.2)
ships `createAttachmentKey` and `fromAction`; `svelte` exports no `attach` runtime function, and
`{@attach}` is template syntax.

**The same pass aligned the rest of the top end, to the same test of "what is this value's real
shape".** A collection mutated in place is a `SvelteSet` or `SvelteMap` — membership is tracked per
key, so a reader wakes for the id it read and no other — and one that is only ever *assigned* is
`$state.raw`, which skips the proxy it never uses. `getOrInsertComputed` replaces get-test-create-set
where the map is already reactive; a non-reactive cache stays a plain `Map`, because per-key sources no
reader asks for are a cost and not an idiom. An expression-bodied `$derived.by` is a `$derived`. A
conditional class is a class object or array, never string surgery over a template literal.

## Consequences

**Measured, this is what changed.** After the pass, the same command reports **26** cleanup `$effect`
/ **150** plain / **0** `use:` / **12** `$state.raw` / **5** `new SvelteMap` or `new SvelteSet` / **0**
`$state(new Map/Set)` / **0** `class={`. Nineteen teardowns moved from the component's tree to the
element they belonged to, and the four remaining action uses folded.

**Twenty-six cleanup effects remain, and that is the answer rather than a leftover.** Each is a
component's own resource, or one of the named exceptions. `npm run check:effects` prints the seven
counts with the file behind each; it reports and does not gate, because the number that matters is
*which* effects remain, and only a reader can tell whether an effect's subject is an element.

**The split is a judgement the compiler cannot check.** Nothing in Svelte marks a teardown as
element-scoped, so the one-line comment is the artefact a reviewer reads. The trap the comment exists to
catch is the `{@attach f()}` form: with it, `ToolCall`'s elapsed clock froze after its first reading and
the card still looked right — all thirty other tests in
`frontend/src/lib/components/__tests__/tool-call.unit.svelte.ts` passed. `keeps the elapsed clock ticking
while the tool runs` in that file is the test that now catches it, and it fails on the `{@attach f()}`
spelling.

**`$state.raw` is a claim, not a style.** It is correct only while every write assigns a new
collection; one in-place mutation later and the reader goes quiet with no error. Each converted site
says it is replace-only, which is the sentence to delete if the site ever mutates.

**What would reopen this.** An attachment API that ran outside the element's branch — a component-scoped
mode, or an attachment that survives the node — would collapse the two kinds back into one. A change to
when `{@attach}` re-runs (today: a different function identity, or the element leaving the DOM) would
retune which of the exceptions can move. Both are measurable against the shipped runtime at
`node_modules/svelte/src/internal/client/dom/elements/attachments.js` rather than by argument.

**Re-measured by.** `cd frontend && npm run check:effects` for the counts, with `frontend/effects-count.py`
holding the classifier; `passkeys-pairing-watch.unit.svelte.ts` for the poll that must stay an effect;
`keeps the elapsed clock ticking while the tool runs` for the attachment shape. All three run in
`npm run test`, and `make check` runs that.
