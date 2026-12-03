package server

import (
	"net/http"

	"mike/pkg/logging"
)

const (
	sessionCookieName = "PHPSESSID"
	sessionMaxAge     = 30 * 24 * 3600 // 30 days in seconds
)

// Nothing in the session cookie comes from a variable. Its Secure flag in particular has no variable:
// a flag an operator has to know about is a flag that is off during the deployment it is for.

// handleAuthLogout ends the session and clears its cookie.
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {

	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		JSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	if _, _, err := s.sessionMgr.Validate(r.Context(), cookie.Value); err != nil {
		JSONError(w, http.StatusUnauthorized, "invalid session")
		return
	}

	// A logout runs detached like a login: a cancelled delete leaves the session live.
	ctx, cancel := s.Detached()
	defer cancel()
	_ = s.sessionMgr.Logout(ctx, cookie.Value)
	s.clearSessionCookie(w, r)
	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleAuthSession answers the login gate's opening questions. Whether this install holds any passkey
// is the login form's branch between "sign in" and "type the code", and nothing else about a credential
// is answered here.
func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{}
	// A store fault leaves the field out rather than guessing: a form that does not know shows the
	// sign-in branch, and the ceremony it starts answers for itself.
	if has, err := s.passkeys.HasPasskeys(r.Context()); err == nil {
		body["has_passkey"] = has
	} else {
		logging.For(logging.Auth).Warnf("cannot tell the login form whether this install has a passkey: %v", err)
	}
	// The login gate offers the CA download only when this route would answer one — the same answer the
	// download itself and the /api/config row read.
	body["tls_ca_available"] = s.localCAvailable()
	// The device name comes from the same reading of the user agent that the passkey ceremony makes.
	if name, ok := guessedDeviceLabel(r.UserAgent()); ok {
		body["device_name"] = name
	}
	// The login gate offers its pairing-code button only when this says yes.
	body["pairing_login"] = s.settings.AllowPairingLogin

	cookie, err := r.Cookie(sessionCookieName)
	if err == nil && s.sessionMgr != nil {
		if _, csrfToken, err := s.sessionMgr.Validate(r.Context(), cookie.Value); err == nil {
			body["authenticated"] = true
			body["csrf_token"] = csrfToken
			JSONResponse(w, http.StatusOK, body)
			return
		}
	}

	body["authenticated"] = false
	JSONResponse(w, http.StatusOK, body)
}

// sessionCookie is the SESSION cookie with its secure flags. The Secure flag is decided per request
// (see `requestIsHTTPS()`), never once at boot: the same server answers cleartext on loopback for
// development and HTTPS behind a proxy, and a boot-time answer is wrong for one of them.
func (s *Server) sessionCookie(r *http.Request, token string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   requestIsHTTPS(r, s.settings.TrustProxy),
	}
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, s.sessionCookie(r, token, maxAge))
}

// clearSessionCookie removes the SESSION cookie. It must be written with the Secure flag it was set
// with, or the browser keeps the cookie it already has and a logout leaves a live session in the jar.
func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, s.sessionCookie(r, "", -1))
}
