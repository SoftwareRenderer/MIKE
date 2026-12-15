package server

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/go-webauthn/webauthn/protocol"

	"mike/backend/auth"
	"mike/backend/httputil"
	"mike/backend/store"
)

// The passkey surface. A pairing code authorizes a registration, the registration opens the session on the
// browser that completed it, and every later sign-in is an assertion. The code authenticates nothing unless
// the operator opens MIKE_ALLOW_PAIRING_LOGIN: docs/passkeys.md owns the rule and the exception.

const (
	// maxCeremonyBodyBytes bounds a ceremony request body. A real one — client data plus an attestation
	// object, or a signature — is a couple of kilobytes, and the verifier reads the body it is handed with
	// no bound of its own, so the bound goes on the reader here.
	maxCeremonyBodyBytes = 64 << 10

	// maxPasskeyNameLen is the device label's cap. It is a line in a settings list, not a document.
	maxPasskeyNameLen = 64

	// passkeyNameRefusal is the sentence a name outside that rule gets, at every route that takes one.
	passkeyNameRefusal = "name must be 1 to 64 characters"
)

// refusedBody answers a body that does not parse as a credential response: the browser sent something the
// ceremony cannot use, so it is refused as a failed ceremony, not with the parser's words.
func refusedBody(w http.ResponseWriter, operation string, err error) {
	refuseCeremony(w, operation, fmt.Errorf("%w: %v", auth.ErrCeremonyRefused, err))
}

// relyingHost is the (rpID, origin) pair this request's address implies. A credential is bound to it, so
// the same install reached at another name is a different set of passkeys.
func (s *Server) relyingHost(r *http.Request) (auth.RelyingHost, error) {
	return auth.NewRelyingHost(r.Host, requestIsHTTPS(r, s.settings.TrustProxy))
}

// refuseCeremony answers a ceremony that did not run. What the caller can act on — an expired ticket, an
// address that cannot carry passkeys, a signature that did not verify — gets MIKE's own sentence;
// everything else is a server fault and goes through the one place a status is chosen, with the cause left
// in the log rather than in the response.
func refuseCeremony(w http.ResponseWriter, operation string, err error) {
	switch {
	case errors.Is(err, auth.ErrTicket):
		JSONError(w, http.StatusUnauthorized, "the ceremony has expired; start it again")
	case errors.Is(err, auth.ErrNoPasskeyForHost):
		JSONError(w, http.StatusNotFound, "no passkey is registered for this address; pair this device with a code")
	case errors.Is(err, auth.ErrHostCannotHostPasskeys):
		JSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, auth.ErrCeremonyRefused):
		JSONError(w, http.StatusUnauthorized, "the passkey did not verify")
	case errors.Is(err, auth.ErrInvalidPairingCode):
		JSONError(w, http.StatusUnauthorized, err.Error())
	default:
		httputil.Fault(w, operation, err)
	}
}

// ceremonyRequestPayload is the envelope both ceremony halves are posted in. `response` is the browser's
// credential, verbatim: it is signed bytes, and a client that had to reshape it would be a client that
// could not complete the ceremony.
type ceremonyRequestPayload struct {
	Ticket   string         `json:"ticket"`
	Name     string         `json:"name"`
	Response jsontext.Value `json:"response"`
}

// decodeCeremonyRequest reads the envelope within the bound the verifier needs applied before its bytes
// are read. Whether the body has to carry the browser's credential is each ceremony half's own policy:
// a sign-in always needs one, and a registration needs one only while the pairing-login exception is
// closed — see refuseIncompleteCeremony().
func decodeCeremonyRequest(w http.ResponseWriter, r *http.Request) (ceremonyRequestPayload, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxCeremonyBodyBytes)
	var req ceremonyRequestPayload
	if !httputil.DecodeJSON(w, r, &req) {
		return req, false
	}
	if req.Ticket == "" {
		refuseIncompleteCeremony(w)
		return req, false
	}
	return req, true
}

// refuseIncompleteCeremony is the 400 both ceremony halves answer a body that cannot finish the
// ceremony it was posted to.
func refuseIncompleteCeremony(w http.ResponseWriter) {
	JSONError(w, http.StatusBadRequest, "ticket and response are required")
}

// hasResponse reports whether the body carries the browser's credential. A JSON null says the same thing
// as an absent field: there was no credential to send.
func (p ceremonyRequestPayload) hasResponse() bool {
	return len(p.Response) > 0 && string(p.Response) != "null"
}

// handlePasskeyRegisterBegin claims the pairing code without spending it: the ticket carries the claim,
// and the registration that lands spends the code. A browser that cannot run the ceremony — no prompt to
// show, no authenticator behind it — has therefore bought nothing: it can pair again with the same code,
// or finish this ticket without a credential (see `handlePasskeyRegisterFinish()`).
func (s *Server) handlePasskeyRegisterBegin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCeremonyBodyBytes)
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	// The host is checked before the code is claimed: a code burned by an address that cannot carry
	// passkeys would have to be minted again for nothing.
	host, err := s.relyingHost(r)
	if err != nil {
		refuseCeremony(w, "passkey registration", err)
		return
	}
	spendKey, err := s.pairing.Claim(req.Code)
	if err != nil {
		refuseCeremony(w, "passkey registration", err)
		return
	}
	options, ticket, err := s.passkeys.BeginRegistration(r.Context(), host, spendKey)
	if err != nil {
		refuseCeremony(w, "begin passkey registration", err)
		return
	}
	JSONResponse(w, http.StatusOK, map[string]any{"ticket": ticket, "options": options})
}

// handlePasskeyRegisterFinish is the proof that this browser holds a new key and that the person verified
// themselves to it, which is why the session is opened here — and it is where the pairing code is spent,
// so a ceremony that never reached this call has cost the install nothing.
//
// With MIKE_ALLOW_PAIRING_LOGIN open the same door answers a second way: a ticket with no credential is a
// browser that claimed its code at begin and could not create a passkey, and that code is what it signs in
// with. Closed, that body stays the 400 it was.
func (s *Server) handlePasskeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeCeremonyRequest(w, r)
	if !ok {
		return
	}
	if !req.hasResponse() && !s.settings.AllowPairingLogin {
		refuseIncompleteCeremony(w)
		return
	}
	host, err := s.relyingHost(r)
	if err != nil {
		refuseCeremony(w, "passkey registration", err)
		return
	}
	if !req.hasResponse() {
		if err := s.passkeys.PairingLogin(host, req.Ticket); err != nil {
			refuseCeremony(w, "pairing-code sign-in", err)
			return
		}
		s.openSession(w, r)
		return
	}
	name, ok := passkeyName(w, req.Name, r.UserAgent())
	if !ok {
		return
	}
	credential, err := protocol.ParseCredentialCreationResponseBytes(req.Response)
	if err != nil {
		refusedBody(w, "register passkey", err)
		return
	}
	if _, err := s.passkeys.FinishRegistration(r.Context(), host, req.Ticket, credential, name); err != nil {
		refuseCeremony(w, "register passkey", err)
		return
	}
	s.openSession(w, r)
}

// handlePasskeyAssertBegin asks for only this host's credentials, so a key unusable here is not offered.
func (s *Server) handlePasskeyAssertBegin(w http.ResponseWriter, r *http.Request) {
	host, err := s.relyingHost(r)
	if err != nil {
		refuseCeremony(w, "passkey sign-in", err)
		return
	}
	options, ticket, err := s.passkeys.BeginAssertion(r.Context(), host)
	if err != nil {
		refuseCeremony(w, "begin passkey sign-in", err)
		return
	}
	JSONResponse(w, http.StatusOK, map[string]any{"ticket": ticket, "options": options})
}

func (s *Server) handlePasskeyAssertFinish(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeCeremonyRequest(w, r)
	if !ok {
		return
	}
	// A sign-in is a credential or nothing: the pairing-code door belongs to registration alone.
	if !req.hasResponse() {
		refuseIncompleteCeremony(w)
		return
	}
	host, err := s.relyingHost(r)
	if err != nil {
		refuseCeremony(w, "passkey sign-in", err)
		return
	}
	assertion, err := protocol.ParseCredentialRequestResponseBytes(req.Response)
	if err != nil {
		refusedBody(w, "passkey sign-in", err)
		return
	}
	if _, err := s.passkeys.FinishAssertion(r.Context(), host, req.Ticket, assertion); err != nil {
		refuseCeremony(w, "passkey sign-in", err)
		return
	}
	s.openSession(w, r)
}

// openSession is the answer both ceremonies end with: a session cookie and the CSRF token the next write
// will need. A session is state this leaves behind, so the write runs detached and a tab closing halfway
// through does not decide whether the person is signed in (sideeffects.go).
func (s *Server) openSession(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := s.Detached()
	defer cancel()
	_, token, csrfToken, err := s.sessionMgr.StartSession(ctx, clientIP(r, s.settings.TrustProxy), r.UserAgent())
	if err != nil {
		httputil.Fault(w, "open session", err)
		return
	}
	s.setSessionCookie(w, r, token, sessionMaxAge)
	w.Header().Set("X-CSRF-Token", csrfToken)
	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handlePairingMint lets a signed-in device decide that another one may register. The code it gets back
// authorizes exactly that, and the name in the body says which device is being paired for.
func (s *Server) handlePairingMint(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireSession(w, r); !ok {
		return
	}
	// A mint with no body is a mint for no name.
	var req struct {
		Name string `json:"name"`
	}
	if !httputil.DecodeJSONOrEmpty(w, r, &req) {
		return
	}
	label := ""
	if strings.TrimSpace(req.Name) != "" {
		name, ok := cleanPasskeyName(req.Name)
		if !ok {
			JSONError(w, http.StatusBadRequest, passkeyNameRefusal)
			return
		}
		label = name
	}
	host, err := s.relyingHost(r)
	if err != nil {
		refuseCeremony(w, "pair a device", err)
		return
	}
	code, err := s.pairing.Mint(auth.DevicePairingTTL)
	if err != nil {
		if errors.Is(err, auth.ErrTooManyPairingCodes) {
			JSONError(w, http.StatusConflict, "too many pairing codes are waiting; revoke them and try again")
			return
		}
		httputil.Fault(w, "mint pairing code", err)
		return
	}
	url := auth.PairingURL(host.Origin, code.Code, label)
	qr, err := auth.PairingQRPNG(url)
	if err != nil {
		httputil.Fault(w, "render pairing code", err)
		return
	}
	JSONResponse(w, http.StatusOK, map[string]any{
		"code":       auth.FormatPairingCode(code.Code),
		"url":        url,
		"qr_png":     qr,
		"expires_at": code.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handlePairingRevoke stops every minted, unspent code; revoking a device is what deletes a passkey.
func (s *Server) handlePairingRevoke(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireSession(w, r); !ok {
		return
	}
	s.pairing.RevokeAll()
	JSONResponse(w, http.StatusOK, map[string]any{"revoked": true})
}

// passkeyResponse is one row of GET /api/auth/passkeys. The credential record — the key and the bytes
// that verify it — has no field here and gets none.
type passkeyResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	LastUsed  string `json:"last_used"`
}

func (s *Server) handlePasskeysList(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireSession(w, r); !ok {
		return
	}
	rows, err := s.store.ListPasskeys(r.Context())
	if err != nil {
		httputil.Fault(w, "list passkeys", err)
		return
	}
	out := make([]passkeyResponse, 0, len(rows))
	for _, row := range rows {
		out = append(out, passkeyResponse{
			ID:        row.CredentialID,
			Name:      row.Name,
			CreatedAt: formatAuthTime(row.CreatedAt),
			LastUsed:  formatAuthTime(row.LastUsedAt),
		})
	}
	JSONResponse(w, http.StatusOK, out)
}

// handlePasskeyRename writes the label alone; a pointer field leaves an absent half of the body alone.
func (s *Server) handlePasskeyRename(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireSession(w, r); !ok {
		return
	}
	var req struct {
		Name *string `json:"name"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	if req.Name == nil {
		JSONError(w, http.StatusBadRequest, "name is required")
		return
	}
	name, ok := cleanPasskeyName(*req.Name)
	if !ok {
		JSONError(w, http.StatusBadRequest, passkeyNameRefusal)
		return
	}
	ctx, cancel := s.Detached()
	defer cancel()
	renamed, err := s.store.RenamePasskey(ctx, r.PathValue("id"), name)
	if err != nil {
		httputil.Fault(w, "rename passkey", err)
		return
	}
	if !renamed {
		JSONError(w, http.StatusNotFound, "no passkey has that id")
		return
	}
	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handlePasskeyRevoke deletes one passkey, never the last: a server nobody can sign in to is repaired
// from the command line, not from the browser (store.ErrLastPasskey).
func (s *Server) handlePasskeyRevoke(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireSession(w, r); !ok {
		return
	}
	revoked, err := s.store.DeletePasskey(r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrLastPasskey):
		JSONError(w, http.StatusConflict, "this is the last passkey; pair another device first, or run mike --reset-passkeys")
		return
	case err != nil:
		httputil.Fault(w, "revoke passkey", err)
		return
	case !revoked:
		JSONError(w, http.StatusNotFound, "no passkey has that id")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// passkeyName is the label a freshly registered credential gets: what the person typed if they typed
// anything, and otherwise what the browser said it was.
func passkeyName(w http.ResponseWriter, typed, userAgent string) (string, bool) {
	if strings.TrimSpace(typed) == "" {
		return deviceLabel(userAgent), true
	}
	name, ok := cleanPasskeyName(typed)
	if !ok {
		JSONError(w, http.StatusBadRequest, passkeyNameRefusal)
		return "", false
	}
	return name, true
}

// cleanPasskeyName is the one rule for a device label: control characters out, whitespace collapsed, and
// between one and maxPasskeyNameLen characters. It is a list line, so a name that needs more is refused
// rather than silently cut — the person would not be able to find the row they meant.
func cleanPasskeyName(raw string) (string, bool) {
	collapsed := strings.Join(strings.FieldsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
	if collapsed == "" || len([]rune(collapsed)) > maxPasskeyNameLen {
		return "", false
	}
	return collapsed, true
}

// unknownDeviceName is what a device is called when its User-Agent said nothing readable.
const unknownDeviceName = "Unknown device"

// deviceLabel is what a person sees for a device they paired without naming. A stored row always says
// something, so the unreadable case gets a name of its own.
func deviceLabel(userAgent string) string {
	if name, ok := guessedDeviceLabel(userAgent); ok {
		return name
	}
	return unknownDeviceName
}

// guessedDeviceLabel reads a device's name off its User-Agent, and says whether it read one; the login
// form needs the false answer, so its field starts blank rather than with a placeholder.
//
// The product tokens are unreliable: a WebKit browser ends with `Safari/<engine version>` whatever it is,
// so that token is believed only when nothing else named the browser, and Safari's own release comes from
// its `Version/` token.
func guessedDeviceLabel(userAgent string) (string, bool) {
	platform := ""
	if start, end := strings.Index(userAgent, "("), strings.Index(userAgent, ")"); start >= 0 && end > start+1 {
		platform = strings.TrimSpace(strings.Split(userAgent[start+1:end], ";")[0])
	}
	agent, version, safariRelease := "", "", ""
	for _, field := range strings.Fields(userAgent) {
		product, value, found := strings.Cut(field, "/")
		if !found {
			continue
		}
		major, _, _ := strings.Cut(value, ".")
		switch product {
		case "Version":
			safariRelease = major
		case "Chrome", "HeadlessChrome", "CriOS", "FxiOS", "Firefox", "Edg", "OPR", "DuckDuckGo":
			agent, version = product, major
		case "Safari":
			if agent == "" {
				agent = product
			}
		}
	}
	switch {
	case agent == "":
		return platform, platform != ""
	case agent == "Safari" && safariRelease != "":
		version = safariRelease
	case agent == "Edg":
		agent = "Edge"
	case agent == "OPR":
		agent = "Opera"
	}
	if version == "" {
		return agent, true
	}
	if platform == "" {
		return agent + " " + version, true
	}
	return agent + " " + version + " · " + platform, true
}
