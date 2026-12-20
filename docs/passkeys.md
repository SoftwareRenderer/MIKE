# Passkeys — Login, Pairing, and the Reset

This document describes how the app handles authentication using WebAuthn: registration via pairing codes, sign-in via assertions, and the `--reset-passkeys` command.

## Overview

A **pairing code** authorizes a one-time registration. It does not authenticate a user or open a session. A session is only opened after a device's authenticator signs a challenge (assertion) or completes a registration ceremony.

## Security Invariants

- **Session Opening**: A session opens only after a completed registration or assertion ceremony, or — while
  the operator opens `MIKE_ALLOW_PAIRING_LOGIN` — on a pairing code spent without a credential at the
  registration route. No other route writes the session cookie.
- **Pairing Code Lifecycle**: One code equals one passkey, or one session where that switch is open. A code
  is spent when the passkey or the session is written. If registration fails, the code is restored.
- **Zero-Leakage**: Pairing codes are never logged, passed in query strings, or stored in environment variables. They are transmitted via URL fragments and kept in memory.
- **Host Pinning**: Credentials are bound to the Relying Party ID (rpID) and origin of the request. A key minted at `localhost` cannot be used at a proxy domain.
- **IP Refusal**: Bare IP addresses are refused as relying parties.
- **User Verification**: PIN or biometric verification is required for roaming keys.
- **Last Passkey Protection**: The last remaining passkey cannot be revoked from the browser to prevent lockout.
- **Reset Logic**: `--reset-passkeys` is a one-shot command that deletes all passkeys and sessions. It refuses to run if the server is active.
- **Ticket Isolation**: Ceremony state is passed between `begin` and `finish` requests using sealed tickets. A registration ticket cannot be used at a sign-in route.
- **Credential Updates**: The stored credential record is updated by every assertion (e.g., signature counter).
- **Privilege**: Pairing and passkey management require session authentication and CSRF protection; they are excluded from `tokenScope`.

- A pairing code authorizes one registration and authenticates nothing. `MIKE_ALLOW_PAIRING_LOGIN=1` is
  the one exception, and it spends the code on the session instead of on a credential.
- `--reset-passkeys` deletes passkeys *and* sessions. It refuses a data directory a running server holds,
  so a reset cannot race a live process.


## Implementation Details

### Ceremonies (`backend/auth/passkey.go`)
Handles the WebAuthn flow. It derives the `RelyingHost` (rpID, origin) from the request. Each request gets a unique `webauthn.Config` to prevent cross-host signature acceptance.

### Pairing Codes (`backend/auth/pairing.go`)
- **Minting**: Generates an 8-character code from a look-alike-free alphabet. Only the SHA-256 hash is stored.
- **Spending**: A code is "spent" (deleted) upon successful registration.
- **TTLs**: Different TTLs for boot-time and Settings-minted codes.
- **Rate Limiting**: Bound by `MIKE_LOGIN_RATE_LIMIT`.
- **Refusal Logging**: A wrong code answers 401 and leaves one `Warn` naming the route, the status and the address. The code is in no part of that line, per *Zero-Leakage*; `docs/api-contract.md → Errors` owns which level each refusal gets.

### Tickets (`backend/auth/ticket.go`)
Transports ceremony state between requests. Tickets are HMAC-SHA256 signed using `MIKE_ENCRYPTION_KEY` and have a limited TTL and payload size.

### Pairing-Code Sign-In (`MIKE_ALLOW_PAIRING_LOGIN`)
A passkey is the intended credential, and some browsers cannot make one: no `navigator.credentials`, a
connection the browser will not treat as secure, or an authenticator that refuses. The switch is the
operator's answer for those devices. Closed — the default — the two rules above are all there is.

`POST /api/auth/passkey/register/finish` then answers two questions. A body with a `response` is a
registration and is verified as one. A body with the ticket and no response asks for the session: the
handler calls `Passkeys.PairingLogin`, which opens the register-purpose ticket and spends the code that
ticket was sealed with, and the route ends in the same `openSession` a finished ceremony ends in.

The ticket is what makes the second question answerable:

- only `BeginRegistration` mints one, and only for a code `Claim` had already accepted;
- it is sealed for the registration purpose, so an assertion ticket is refused at this door;
- the code's `spendKey` is inside the HMAC, so the code a session opens on is the one that was typed.

With the switch closed that body stays the 400 it was. `handleAuthSession` answers `pairing_login`, and
`LoginModal` shows its second button only on that word. The form asks for it rather than falling back on its
own — a prompt the person dismissed says nothing about whether they want a session.

What the exception does not buy:

- **A bare IP address.** `handlePasskeyRegisterBegin` refuses the code there before claiming it, so no
  ticket exists to bring back. A hostname in `MIKE_ALLOWED_HOSTS` is the fix, as it is for `ErrHostCannotHostPasskeys`.
- **A second thing for one code.** `PairingLogin` spends before the session is written, so a session write
  that then fails costs one code and another mint. The reverse order would leave a live session behind for
  every ticket a guesser cannot open.
- **A weaker or a marked session.** It is an ordinary row in `sessions`, with the same 30 days and the same
  Revoke button: `docs/sessions.md` owns that listing.

`PairingLogin` logs one `Info` naming the relying party and that no ceremony ran. The code stays out of the
line.

### Presentation & UI
- **Pairing**: Codes are provided in URL fragments. The boot banner prints the code in a specific frame for
  terminal visibility, with one URL per authorized host — Host Pinning above means any name the operator
  pinned in `--allowed-hosts`/`MIKE_ALLOWED_HOSTS` is an address a person may pair at. With none configured
  the listen address stands in, resolved to `localhost` when it names no host. An authorized address is
  printed with the rest, and a warning names it. With several URLs on screen the banner says a passkey
  belongs to the address it was paired at.
- **QR Codes**: Settings provides a PNG QR code for pairing links.
- **Browser Flow**: `$lib/utils/login-flow.ts` manages the transition between the code field and passkey assertion.
- **Management**: `ConfigModal/PasskeysSection.svelte` allows renaming and revoking devices.
- **The pairing watch**: while a minted code is live, `ConfigModal/PasskeysSection.svelte` re-reads **both**
  credential lists, because a code is spent two ways and only one of them writes a passkey.
  `pairingArrival` (`$lib/utils/passkeys.ts`) reads the arrival out of the pair, and the passkey row decides,
  so one pairing announces once. The panel offering the link leaves with the announcement and the sessions
  list is re-read either way.
- **The row is watched, not the code**: `FinishRegistration` and `PairingLogin` spend a code before the row it
  pays for is written, and `undo` returns it when that write fails. A screen that asked the code whether it
  was live would drop the panel a moment before the list can show the pairing, or over a code that still
  works. The watch polls rather than listening: the app stream is subscribed by task and project and carries
  no credential frame (`docs/api-contract.md`).

### Storage (`backend/store/passkeys.go`)
Stores one row per device. `ResetPasskeys` deletes all records within a transaction.

### Service Worker & Public Access
`/sw-notifications.js` is public because the worker fetches it without a session.

## Verification

### Backend Tests
`go test ./backend/auth/ ./backend/store/ ./backend/server/` tests:
- Registration and assertion with real signatures.
- rpID scoping and user verification.
- Concurrent registration attempts.
- Ticket expiry and purpose validation.
- Atomic reset and route refusals.

`go test ./backend/server/ -run TestPairingCodeSignIn` holds the switch from both sides. Closed, a body with
no credential is the 400 it always was, and the code is left unspent. Open, it opens a session and spends the
code, so no passkey can be bought with it afterwards; the other ceremony's ticket is refused at the door.

### E2E & Frontend Tests
- `make test-e2e SPECS=login`: Verifies the full pairing and login flow.
- `make test-e2e SPECS=settings-passkeys`: Verifies device management and pairing. A device paired while the
  About tab is open appears in **both** credential sections with no reload and no Refresh click; that is the
  watch above, and it is the command that fails when it stops settling on its own.
- `passkeys-pairing.unit.ts` holds `pairingArrival`; `passkeys-pairing-watch.unit.svelte.ts` holds the panel
  leaving and the sibling list being re-read for each way a code is spent. The sign-in half lives only in
  the unit lane: `MIKE_ALLOW_PAIRING_LOGIN` is read once at startup, so global setup does not open it for a spec.
- `login-flow.unit.ts` & `app-shell.unit.svelte.ts`: Verify the browser-side flow. The login suite asserts which catalog key feeds which control, never the English the catalog owns (`docs/testing.md → A test names the catalog key, never the words`).
- `TestPairingBannerPrintsOneRowPerAuthorizedHost` and `TestBootPairingPrintsAPairingURLForEveryAuthorizedHost` hold the banner's URL rows. `TestBootPairingURLNamesAHostThatCanCarryACredential` holds which address each URL names.
