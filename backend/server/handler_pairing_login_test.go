package server

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/startup"
	"mike/pkg/logging"
)

// The pairing-code sign-in (MIKE_ALLOW_PAIRING_LOGIN): the registration route asked for a session by a
// browser that holds the ticket begin issued for its code and has no credential to answer with.

// pairingLoginServer is a server whose operator opened the switch.
func pairingLoginServer(t *testing.T) *Server {
	t.Helper()
	return testServerWith(t, func(c *startup.Config) { c.AllowPairingLogin = true })
}

// beginPairing runs a browser's first half with a code of the test's choosing and returns what it is left
// holding when its authenticator fails: the ticket.
func beginPairing(t *testing.T, s *Server, code string) (ticket, challenge string, rr *httptest.ResponseRecorder) {
	t.Helper()
	return beginCeremony(t, s, "/api/auth/passkey/register/begin", map[string]string{"code": code}, plainCeremony)
}

// finishWithoutCredential posts the receipt and no credential response, which is the whole request.
func finishWithoutCredential(t *testing.T, s *Server, ticket string) *httptest.ResponseRecorder {
	t.Helper()
	return testResponse(t, s, ceremonyPost(t, "/api/auth/passkey/register/finish", map[string]any{"ticket": ticket}, plainCeremony))
}

// TestPairingCodeSignInIsClosedUntilTheOperatorOpensIt treats a body without a credential as a malformed
// ceremony while the switch is closed, and a malformed ceremony has spent nothing.
func TestPairingCodeSignInIsClosedUntilTheOperatorOpensIt(t *testing.T) {
	s := testServer(t)
	code := mintPairingCode(t, s)

	ticket, _, begun := beginPairing(t, s, code)
	if begun.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", begun.Code, begun.Body.String())
	}
	rr := finishWithoutCredential(t, s, ticket)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("a credential-less finish with the switch closed = %d; want 400: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Header().Get("Set-Cookie"), sessionCookieName+"=") {
		t.Errorf("the closed switch still opened a session: %q", rr.Header().Get("Set-Cookie"))
	}

	// Nothing was spent: the same code still buys the passkey it was typed for.
	liveTicket, liveChallenge, live := beginPairing(t, s, code)
	if live.Code != http.StatusOK {
		t.Fatalf("a refused sign-in spent the code: %d %s", live.Code, live.Body.String())
	}
	if finished := finishRegistrationWith(t, s, liveTicket, liveChallenge, "laptop"); finished.Code != http.StatusOK {
		t.Fatalf("register/finish: %d %s", finished.Code, finished.Body.String())
	}
	if rows, err := s.store.ListPasskeys(t.Context()); err != nil || len(rows) != 1 {
		t.Fatalf("passkeys = %v, %v; one passkey, written by the code the refused sign-in left alone", rows, err)
	}
}

// TestPairingCodeSignInOpensASessionAndSpendsTheCode signs in a browser that cannot make a passkey with a
// code typed once, and the session arrives. One code buys one thing, so the passkey it could have bought is
// gone with it.
func TestPairingCodeSignInOpensASessionAndSpendsTheCode(t *testing.T) {
	s := pairingLoginServer(t)
	code := mintPairingCode(t, s)
	buf, restore := logging.TestSink()
	defer restore()

	ticket, _, begun := beginPairing(t, s, code)
	if begun.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", begun.Code, begun.Body.String())
	}
	rr := finishWithoutCredential(t, s, ticket)
	if rr.Code != http.StatusOK {
		t.Fatalf("a credential-less finish with the switch open = %d; want 200: %s", rr.Code, rr.Body.String())
	}
	cookie := rr.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, sessionCookieName+"=") {
		t.Fatalf("no session cookie: %q", cookie)
	}
	if rr.Header().Get("X-CSRF-Token") == "" {
		t.Error("a sign-in opened a session with no CSRF token")
	}
	body := mustJSON[map[string]any](t, testResponse(t, s,
		withAuth(testRequest(http.MethodGet, "/api/auth/session", nil), cookie)).Body)
	if body["authenticated"] != true {
		t.Errorf("the pairing code did not open a session: %v", body)
	}
	if body["has_passkey"] != false {
		t.Errorf("the sign-in wrote a passkey: has_passkey = %v", body["has_passkey"])
	}
	if _, _, spent := beginPairing(t, s, code); spent.Code != http.StatusUnauthorized {
		t.Errorf("the code that opened a session still begins a registration: %d", spent.Code)
	}

	// The code is a credential until it is spent, so the line that records this sign-in keeps it out.
	found := false
	for _, line := range buf.Lines() {
		if strings.Contains(line, "pairing code") {
			found = true
			if strings.Contains(line, code) {
				t.Errorf("the pairing code was logged: %s", line)
			}
		}
	}
	if !found {
		t.Error("a session opened on a pairing code was not logged")
	}
}

// TestPairingCodeSignInRefusesAnotherCeremonysTicket answers at the registration route, which is the door: a
// ticket from the other ceremony is refused at it, and the refusal spends nothing.
func TestPairingCodeSignInRefusesAnotherCeremonysTicket(t *testing.T) {
	s := pairingLoginServer(t)
	registerTestPasskey(t, s)
	code := mintPairingCode(t, s)

	assertTicket, _, rr := beginCeremony(t, s, "/api/auth/passkey/assert/begin", nil, plainCeremony)
	if rr.Code != http.StatusOK {
		t.Fatalf("assert/begin: %d %s", rr.Code, rr.Body.String())
	}
	refused := finishWithoutCredential(t, s, assertTicket)
	if refused.Code != http.StatusUnauthorized {
		t.Fatalf("an assertion ticket at the registration door = %d; want 401: %s", refused.Code, refused.Body.String())
	}
	if _, _, live := beginPairing(t, s, code); live.Code != http.StatusOK {
		t.Errorf("a refused ticket spent a live code: %d", live.Code)
	}
}

// TestPairingCodeSignInLeavesTheCeremonyAlone keeps the ordinary pairing unchanged with the switch open: a
// credential response is verified and written.
func TestPairingCodeSignInLeavesTheCeremonyAlone(t *testing.T) {
	s := pairingLoginServer(t)

	credential, finished := registerPasskeyOver(t, s, "laptop", plainCeremony)
	if !strings.Contains(finished.Header().Get("Set-Cookie"), sessionCookieName+"=") {
		t.Fatalf("the ceremony lost its session: %q", finished.Header().Get("Set-Cookie"))
	}
	if rows, err := s.store.ListPasskeys(t.Context()); err != nil || len(rows) != 1 {
		t.Fatalf("passkeys = %v, %v", rows, err)
	}
	if rr := signInWithPasskey(t, s, credential, 1); rr.Code != http.StatusOK {
		t.Fatalf("assert/finish: %d %s", rr.Code, rr.Body.String())
	}
}

// TestPairingCodeSignInNeedsALiveTicket refuses a ticket that never was, on either side of the switch.
func TestPairingCodeSignInNeedsALiveTicket(t *testing.T) {
	s := pairingLoginServer(t)

	if rr := finishWithoutCredential(t, s, "forged"); rr.Code != http.StatusUnauthorized {
		t.Fatalf("a forged ticket = %d; want 401: %s", rr.Code, rr.Body.String())
	}
	if rr := testResponse(t, s, ceremonyPost(t, "/api/auth/passkey/register/finish", map[string]any{"ticket": ""}, plainCeremony)); rr.Code != http.StatusBadRequest {
		t.Fatalf("an empty ticket = %d; want 400: %s", rr.Code, rr.Body.String())
	}
	// The sign-in route still insists on its response.
	if rr := testResponse(t, s, ceremonyPost(t, "/api/auth/passkey/assert/finish", map[string]any{"ticket": "x"}, plainCeremony)); rr.Code != http.StatusBadRequest {
		t.Fatalf("an assertion without a response = %d; want 400: %s", rr.Code, rr.Body.String())
	}
}

// TestAuthSessionReportsThePairingCodeSwitch offers the code-only control of the login gate only where the
// server would honour it.
func TestAuthSessionReportsThePairingCodeSwitch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(*testing.T) *Server
		want  any
	}{
		{name: "closed", build: func(*testing.T) *Server { return testServer(t) }, want: false},
		{name: "open", build: func(*testing.T) *Server { return pairingLoginServer(t) }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.build(t)
			body := mustJSON[map[string]any](t, testResponse(t, s, testRequest(http.MethodGet, "/api/auth/session", nil)).Body)
			if body["pairing_login"] != tc.want {
				t.Errorf("pairing_login = %v; want %v", body["pairing_login"], tc.want)
			}
		})
	}
}

// TestPairingCodeSignInReadsANullResponseAsAbsence reads the credential field as raw JSON, so a client that
// says "no credential" with `null` means the same request as one that leaves the field out.
func TestPairingCodeSignInReadsANullResponseAsAbsence(t *testing.T) {
	s := pairingLoginServer(t)
	code := mintPairingCode(t, s)

	ticket, _, begun := beginPairing(t, s, code)
	if begun.Code != http.StatusOK {
		t.Fatalf("register/begin: %d %s", begun.Code, begun.Body.String())
	}
	rr := testResponse(t, s, ceremonyPost(t, "/api/auth/passkey/register/finish", map[string]any{
		"ticket": ticket, "response": jsontext.Value("null"),
	}, plainCeremony))
	if rr.Code != http.StatusOK {
		t.Fatalf("a null response = %d; want 200: %s", rr.Code, rr.Body.String())
	}
}
