# ADR-0003 — Support core functionality for other products and platforms

**Status:** proposed

**Rules that follow:** `AGENTS.md → Security`, `docs/api-contract.md → Who may call a route at all`,
`docs/api-contract.md → Child rows under a task path`

## Abstract

MIKE holds no directory of people. **The platform** — a separate product that embeds this engine and whose
design is not MIKE's to shape — resolves a **principal**, which MIKE carries opaquely, keys board rows to, and
asks the platform once, at the edge, what it may do. Providers, the MCP
registry, extensions, sandbox configuration, the release routes and every stored secret are set by an
**admin**, per tenant; a member sees the shape of that surface without choosing it, and sees no stored secret
in it at all — a secret is written and never read back. Because the platform's users both own
separate projects and share project boards, access to a shared project is a grant the platform writes into
that tenant's file, so authorization on a request path never leaves MIKE's own data or waits on a call out.
The change to the engine is the smallest one that lets its primitives carry a multi-user board, so MIKE
stays the engine and the platform stays outside it.

## Context

Every credential and data structure states one operator. `operatorHandle` is a constant, so a passkey
belongs to the install rather than to a person and a finished ceremony resolves to "the operator".
`SessionMiddleware` puts a session id in the context and nothing else, so no handler can ask who is asking.
`passkeys`, `sessions` and `api_tokens` hold no column naming a person. One `config` table serves the
deployment surface and the person's preferences out of one `PUT /api/config`. The app stream fans a
project's frames out to whoever is connected. The task's runtime objects — one executor, one worktree lock,
one terminal, one LSP workspace — are keyed by task and project, which is sound precisely because one
person drives them.

Standalone MIKE will stay that way: one install, one operator, one boot pairing code. The many-user case is
a separate product that embeds this engine, and it already owns identity, provisioning, quotas and the
admin console. What it needs from MIKE is a board that can say whose a row is and who may reach it, not a
second place to manage people.

Neither side's hand is in the other's design. The platform's screens, workflows and decisions are not MIKE's
to make, and MIKE's contribution to it is what MIKE publishes: capabilities it can call, packages it can
import, interfaces it can implement. Two names are fixed for this record and the docs that follow it, because
the tree already spends one of them twice. **The platform** is that product. **The host** keeps the meaning
the rest of this tree gives it — the machine the engine runs on, which hands every image in and cannot see a
guest write — and says nothing about who built the software above it.

So the change is bounded by what the primitives cannot already say, and nothing more: a resolver that names
the caller once at the edge, opaque id columns on the rows that need them, one grant row the platform writes,
one audit table MIKE records. No login screen, no role table, no people picker, no callback to the platform on
the
request path. Stopping there is the decision rather than a shortcut taken for speed, for two reasons. One
codebase and one upgrade path, with standalone and embedded being the same binary behind different resolvers,
means a platform release cannot fork the engine and an engine release cannot break a tenant's directory. And
an engine that consumes a principal instead of minting one can be embedded by any host that already holds
one, each bringing its own credential rather than a copy of this platform's assumptions.

## Decision

**MIKE keeps no user table.** There is no `users` row, no role column on a person, no `status` field, and no
profile data. Identity is proven by the platform: standalone MIKE keeps its passkey stack as the
single-operator default, and the embedded engine is handed a `Principal{ID, TenantID}` by the platform's own
credential. MIKE validates nothing about an id it is given, joins nothing against it, and renders no name
from it.

**Board rows carry opaque ids.** `tasks.owner`, `task_messages.author`, the claim row's owner and the cost
attribution each hold a `TEXT` id the platform minted. They carry no foreign key, because the table they would
point at is in another product's database. A row whose id the platform later retires stays exactly as readable
as it was, which is the correct behaviour for history.

**Two authorization homes, and no third.**

| Read shape | Where the check lives | Refusal |
|---|---|---|
| one row named by id | resource resolution, the shape `messageInTask` already holds | 404, the answer a row of another task already gets |
| a list of rows | the store query, which takes the caller's scope as an argument | the row is never read |

The predicate lives in the query rather than the handler so a handler written next month cannot forget it.
Route classification is default-deny in the direction `tokenScope` already fails: a route registered with no
role recorded loses its access rather than keeping it.

**Access to a shared project is a grant the platform writes.** A member's right to see and act on a project
is a row in that tenant's file — id, project, role word, nothing else — and the only writer is the platform's
admin surface. MIKE's own UI never edits it. Two alternatives were weighed and both lose. Asking the platform on
every request puts a network round trip under the request path and makes the list predicate impossible to
express in SQL, which is the whole reason the predicate is in the query. Keeping MIKE's own copy of who the
people are creates a second directory that drifts, and drift here is not cosmetic: a person the platform has
deactivated who still reads as active in MIKE's copy is a live credential. The grant table avoids that
because it has exactly one writer and the write *is* the grant — it is a projection, not a parallel
authority — and because revocation of a grant also drops the sessions, preview tokens and stream
subscriptions that grant was carrying.

**A shared board makes a shared task real, so a task gains an initiator and a version.** One card is
initiated by one person and carries one branch, which records who started it rather than who may use it: any
member of the board may send a message, start or stop a run, commit, and attach to that task's terminal,
because a board people work together on has to behave like one surface rather than a queue behind an
approval. Nothing is gated on ownership, and no lease or takeover is modelled. What the row does need is a
version, so a status change, a move and a rename are compare-and-set rather than last-writer-wins — harmless
with one reader, the main collision with anyone able to act. The cost of a turn is attributed to whoever sent
the message that caused it, so spend traces to real usage rather than to whoever happened to open the card.
Where two members wait on one task's worktree lock, the wait notice names the other person instead of naming
a lock domain.

**A commit is authored by the principal whose click made it.** The admin provisions a git identity with
the grant, and a member never chooses their own: an identity a member can edit is an identity anyone can be
framed with, and the commit is the one artifact that leaves the tenant and outlives every row. The author half
names the principal who caused the commit and the committer half names the engine, which is what lets `git log`
tell a commit MIKE made on someone's behalf from one typed by a person. Who caused it is one question with one
answer, shared with cost:
the clicker for commit-and-done, the sender of the message that caused the turn for a commit made during a run,
and whoever pressed start when no message caused it. The project's own pair stays beneath the principal's as
the answer for a commit no principal caused, which keeps the existing ladder of principal, project, server,
repository.

**How much that author is worth depends on whether the project is sandboxed, and the record says which case it
is describing.** A sandboxed task's container gets the worktree read-write and the project's `.git` directory
read-only, with the worktree's git pointer pinned read-only over it, so refs, objects and the index cannot be
written from inside and MIKE's git path is the only writer — there, the author is MIKE's statement made from a
position of exclusivity, and a member in the task terminal cannot forge one either. An unsandboxed task's bash
tool runs on the host in the worktree as MIKE's own user, so it can commit under any name it types, and there
the author is a record and not proof: nothing in this tree signs a commit, so the audit row stays the control.
A commit owed to a principal with no provisioned identity is refused rather than made under the project's pair,
because an artifact that outlives the database is the wrong place to guess.

**The transcript stays two-party; several people is a property of who typed, not of what the model sees.** A member's message enters the same `user` lane it occupies today, and the provider request, the conversation window and the compaction summary are unchanged — `prompts/summarize.tmpl` still asks what *the user* is trying to accomplish, and that stays true. The author is written at the edge into a column the model never reads, and it earns its place by three jobs the transcript cannot do without: rendering someone else's turn as someone else's, showing whose rows an edit or a regenerate is about to truncate, and carrying the attribution nobody should reconstruct from a conversation. The column guards those routes by making them visible rather than by refusing them, because on a shared board anyone may act. Telling the model there are several people was rejected: it hands the agent an arbitration job it is not equipped for, and the disagreement it would arbitrate is better settled by a compare-and-set that refuses a stale write and a trail that names who acted than argued in prose.

**Capabilities travel with the payload, and they describe the admin plane only.** Whether this caller may
change the model a task runs on, install or enable an extension, edit sandbox configuration, or reach an
update route is answered by the server with the payload, so the component hides the affordance rather than
disabling it — the admin decides those things, and a member should never see a control that will be refused.
Board actions are deliberately absent from that list, the terminal included: a capability on a board action
would be a gate wearing a different name. `docs/locking.md → Watched Waits` is the pattern for telling
someone why a control is quiet. Expanded rows, drafts, multi-selection and sort order stay client-local per
viewer, so sharing a board never shares a viewport.

**Branch policy is the platform's; branch creation stays MIKE's.** A member's work landing on its own branch needs no new concept in the engine — a task already names one branch and a forked thread already names another — so the platform chooses which branch a member's work belongs on and MIKE remains the only thing that creates one. Two rules make that safe rather than accidental: a reference no row names is garbage-collected, because the branch collector preserves exactly what the task and thread rows name, and a ref written into a live checkout from outside this process races the merge, worktree and stash locks silently. Naming policy out, mechanism in.

**Three config planes.** The deployment surface — providers and their sealed keys, the MCP registry,
extension install and enablement, sandbox configuration, the update routes and every `MIKE_*` switch — is
admin-only and lives per tenant. A project's sandbox shape is admin-set and member-readable, so a member sees
what a task's container will be and does not choose it, and so does the git identity the admin provisioned for
them. The personal
preferences move to per-principal rows, which splits `PUT /api/config` into an admin write and a
preferences write a member holds for themselves.

**A stored secret is written and never read back.** A provider key, a project's git credential, an MCP header
and an extension's configuration are sealed on the way in and answered by a marker on the way out: the project
row carries `github_token_set` and nothing else, a masked placeholder stands where a key is being edited, and
an MCP header is never echoed in a body. Sealing binds a purpose and a record, so a token sealed for one
project's row does not open under another's or under a provider's. This is not a member-only rule. No member
of a tenant reads a secret; no tenant reads another's, the rows being in another file and the values sealed;
and the admin who owns the write gets no read either, so changing a secret means entering it again. Two limits
sit beside the claim rather than under it. Whoever holds `MIKE_ENCRYPTION_KEY` and a tenant's file opens that
tenant's secrets, because each tenant's box derives from that one key, which is the open question about
cryptographic separation rather than a settled one. And an admin who chooses both a provider's key and its base
URL decides where the key travels when it is used, so what this record promises is that nobody reads a secret
back, not that an admin cannot cause one to leave. `docs/storage.md → What seals a project's token` owns the
mechanism.

**State the trust boundary rather than implying it.** MIKE trusts the principal it is handed. Whoever can
mint a principal owns that tenant's board, and that is the boundary this decision draws rather than hides.
An admin of a tenant can read every row of board data in it and can reach the host's container runtime through
a project's sandbox configuration, so nothing here is confidentiality from the admin — with the one exception
the paragraph above holds, that even they read a stored secret as a marker rather than a value. What this
record is, is authorization between members, and an audit trail that says which principal did what.

## Consequences

**Cheaper than a directory, and cheaper to migrate.** Standalone MIKE keeps exactly the credential path it
has. No identity migration exists in the upgrade, because MIKE never held identities to move. The passkey
stack becomes one implementation behind a resolver rather than being rewritten. What the engine takes on in
exchange is a resolver interface and a few columns, which is the whole cost side of the trade: the next host
embeds the same binary by supplying its own resolver and gets this board behaviour for free, without carrying
this platform's user model — the difference between an engine that is reused and a product that is copied.

**With nothing gated, attribution is the only control, and the transcript cannot be it.** Two members who disagree arrive as one person changing their mind and the later message wins, and no action is refused, so a record of who did what is not a feature sitting alongside the behaviour — it is what makes the behaviour survivable. The transcript is disqualified twice over: it is deliberately blind to who spoke, and it records no authorisation. So attribution is taken at the edge for every consequential action, into an append-only trail that the deletion of a card cannot take with it, and onto the commit as its author, which survives a squash, an amend and a cherry-pick where a trailer would not.

**The terminal is the shared surface that leaves no row, so it is the one the trail most needs.** One PTY per
task key, broadcast to every attached client, so two members who open the same card share one shell and their
typing interleaves in it. A shell changes nothing the board can see afterwards — no message, no commit, no file
— so unless the attach itself is recorded, the one action that can reach the project's checkout leaves no
attribution behind, and outside a sandbox it can fabricate someone else's author too. The trail therefore
records attach and detach with the principal and the instant; how the view warns someone they are not alone in
there is the task's to decide, not this record's.

**The platform owes MIKE two things, and both are requirements rather than courtesies.** A principal must be
resolvable to a display name by the platform, because a row holding only an id cannot render "who wrote this
turn", and an id that does not resolve renders as the id rather than as a guess. And revocation must reach
MIKE: dropping a grant has to end the sessions, the preview tokens and the
stream subscriptions that grant was carrying, or removal is a page refresh away from being undone.

**An ask MIKE cannot enforce is a hope, and MIKE cannot enforce anything it has no say in.** That is the
working condition of providing a product to someone else's product: the platform's behaviour is not MIKE's to
change, so every requirement above has to live in something MIKE publishes and checks at its own edge rather
than in a sentence a reader is asked to trust. The two that do are the resolver the platform's credential feeds and
the grant table whose only writer is the platform's admin surface, and each fails closed — an unresolvable
principal renders as its id rather than as someone guessed, and a grant set that did not sync is detected on
open rather than believed. What this record asks of the platform that is not in one of those interfaces is a
wish, and the answer to a wish is to move the ask into an interface or drop it. Publishing an interface is
itself part of the boundary rather than a formality: `go.mod` declares `module mike`, which no other module can
resolve on its own, so today importing the engine means vendoring or a `replace`, and a consumer that cannot
resolve the package cannot implement the interfaces.

**The grant table is a projection and must be treated as one.** One writer, a sync stamp on each tenant so a
half-applied grant set is detectable, and a reconciliation that runs on open. A second writer anywhere —
MIKE's own settings screen is the likely offender — reintroduces exactly the drift this decision exists to
avoid.

**Declined, and why.** *A local fallback directory MIKE uses when embedded* is declined: when MIKE's copy and
the platform's copy disagree there is no answer to which one wins, and the failure is a credential that should
have died. *A per-request authorization callback* is declined for the request-path dependency and the loss of
SQL-expressible filtering. *Keeping preferences in the single `config` table* is declined because a shared
board means two people with different keyboard shortcuts and model defaults read one row.

**What this record does not hold.** The mechanics — which call site threads a principal, which component
becomes per tenant, how a view warns someone that another pair of hands is in the same shell. Those belong to
the task that changes the code, because a record carrying them gets edited in one place and not the other, and
the reader is left with two answers. This record holds the decision, the refusals, what it costs and what
re-measures it.

**What would reopen this.** MIKE shipping its own hosted multi-user UI would need the directory it now
refuses, and would have to answer who wins when two directories disagree. Tenants that must be
cryptographically separated change the key story, since a per-tenant database yields a per-tenant salt but
every key still derives from one `MIKE_ENCRYPTION_KEY`. And two people genuinely *co-driving* one card —
one shell and one worktree between them, which an ungated terminal makes reachable rather than theoretical —
needs a merge story for that worktree that this record does not attempt.

**Re-measured by.** `make check`. The families that hold this record: the two-tenant fixture and the cross-row
refusal tests in `backend/server`, which a cross-principal refusal joins; the route-classification table beside
`TestTokenScopeIsTheApprovedSet`; and `backend/store/project_secrets_test.go` with
`backend/config/resolve_api_key_test.go`, which hold that a secret answers as a marker or a mask and never as
its value. Four claims belong to this record alone and need a test each: an audit trail that outlives the card
it describes, a commit authored by the principal who caused it, a stale task version refused rather than
overwritten, and a terminal attach that names who attached.
