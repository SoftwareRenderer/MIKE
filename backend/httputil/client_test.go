package httputil

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestClientRedirectPolicyIsWhatTheConstructorChose: one rule, two clients, decided by the constructor
// used. A client that follows a redirect has already reached a host nothing validated, so the
// single-attempt client must report the 3xx itself; the client behind a URL the server chose follows it.
func TestClientRedirectPolicyIsWhatTheConstructorChose(t *testing.T) {
	for _, tc := range []struct {
		name     string
		client   func(time.Duration) *http.Client
		followed bool
	}{
		{"NewClient follows", NewClient, true},
		{"NewSingleAttemptClient refuses", NewSingleAttemptClient, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const body = "arrived"
			var escapeHits int
			escapes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				escapeHits++
				_, _ = io.WriteString(w, body)
			}))
			defer escapes.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, escapes.URL, http.StatusFound)
			}))
			defer srv.Close()

			resp, err := tc.client(5 * time.Second).Get(srv.URL)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			got, _ := io.ReadAll(resp.Body)

			if tc.followed {
				if resp.StatusCode != http.StatusOK || string(got) != body {
					t.Errorf("status=%d body=%q, want 200 %q", resp.StatusCode, got, body)
				}
				if escapeHits != 1 {
					t.Errorf("the redirect target was contacted %d time(s), want 1", escapeHits)
				}
				return
			}
			// ErrUseLastResponse reports the redirect as the response, not as an error.
			if resp.StatusCode != http.StatusFound {
				t.Errorf("status = %d, want the 307 itself — a client that refused the redirect reports it", resp.StatusCode)
			}
			if loc := resp.Header.Get("Location"); loc != escapes.URL {
				t.Errorf("Location = %q, want %q", loc, escapes.URL)
			}
			if escapeHits != 0 {
				t.Errorf("redirect target contacted %d time(s)", escapeHits)
			}
		})
	}
}

// TestClientsShareOneTransport: one pool, one dial timeout, per-caller budgets preserved.
func TestClientsShareOneTransport(t *testing.T) {
	a := NewClient(time.Second)
	b := NewSingleAttemptClient(2 * time.Second)
	if a.Transport != b.Transport {
		t.Error("clients do not share a transport, so pooling is per call site again")
	}
	if a.Transport != sharedTransport {
		t.Error("a client bypassed sharedTransport")
	}
	if a.Timeout != time.Second || b.Timeout != 2*time.Second {
		t.Errorf("per-caller budgets were not preserved: %v / %v", a.Timeout, b.Timeout)
	}
	if sharedTransport.DialContext == nil {
		t.Error("sharedTransport has no DialContext, so connects use the OS TCP timeout")
	}
}

// A non-public address becomes reachable in one place, and only for the host a person typed: that
// exact host on loopback. Nothing else is admitted even when named.

func TestGrantedEgressClientReachesLoopbackForTheGrantedHost(t *testing.T) {
	reached := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	client := NewExtensionEgressClientGranting(5*time.Second, []string{"127.0.0.1"})
	resp, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("the granted loopback host was refused: %v", err)
	}
	defer resp.Body.Close()
	if !reached {
		t.Fatal("the request never arrived")
	}
}

func TestGrantedEgressClientRefusesLoopbackForAnyOtherHost(t *testing.T) {
	reached := false
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer upstream.Close()

	for _, tc := range []struct {
		name    string
		granted []string
	}{
		{"a different host", []string{"searx.test"}},
		// The grant matches the dial hostname, so loopback under another name is not named.
		{"another name for this machine", []string{"localhost"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewExtensionEgressClientGranting(5*time.Second, tc.granted)
			_, err := client.Get(upstream.URL)
			if err == nil {
				t.Fatal("loopback was reached without a grant for it")
			}
			if !errors.Is(err, ErrInternalAddress) {
				t.Errorf("err = %v, want the address refusal", err)
			}
			if reached {
				t.Error("the server was dialed despite the refusal")
			}
		})
	}
}

// TestGrantedEgressClientRefusesTheMetadataAddress: the exception is loopback only, not every host a person names.
func TestGrantedEgressClientRefusesTheMetadataAddress(t *testing.T) {
	client := NewExtensionEgressClientGranting(2*time.Second, []string{"169.254.169.254"})
	_, err := client.Get("http://169.254.169.254/latest/meta-data/")
	if err == nil {
		t.Fatal("the link-local metadata address was reached")
	}
	if !errors.Is(err, ErrInternalAddress) {
		t.Errorf("err = %v, want the address refusal", err)
	}
}

// TestGrantedEgressClientWithNoGrantsIsTheStrictClient checks that grants widen access per call.
// With no grants, the strict client stays unchanged.
func TestGrantedEgressClientWithNoGrantsIsTheStrictClient(t *testing.T) {
	if NewExtensionEgressClientGranting(time.Second, nil) == nil {
		t.Fatal("no client")
	}
	if NewExtensionEgressClientGranting(time.Second, nil).Transport != NewExtensionEgressClient(time.Second).Transport {
		t.Error("an ungranted call should share the strict transport rather than build another")
	}
	if NewExtensionEgressClientGranting(time.Second, []string{"x.test"}).Transport == NewExtensionEgressClient(time.Second).Transport {
		t.Error("a granted call must not share the strict pool — the address rule differs per call")
	}
}

// TestNewStreamClientIsUnboundedAndOnItsOwnPool: the two properties that make it the
// streaming client. No timeout, because a completion is finished by its last token and not
// by the clock; a pool of its own, because its keepalive floor must not become every
// extension's and every update check's keepalive policy.
func TestNewStreamClientIsUnboundedAndOnItsOwnPool(t *testing.T) {
	stream := NewStreamClient()
	if stream.Timeout != 0 {
		t.Errorf("Timeout = %v, want 0: a bounded client cannot carry a long completion", stream.Timeout)
	}
	if stream.Transport == sharedTransport {
		t.Error("the streaming client shares sharedTransport, so its keepalive floor reaches every other outbound call")
	}
	if stream.Transport == egressTransport {
		t.Error("the streaming client borrowed the egress pool, which refuses addresses it never needed to refuse")
	}
	if _, ok := stream.Transport.(*http.Transport); !ok {
		t.Errorf("Transport = %T, want an *http.Transport that can carry a keepalive config", stream.Transport)
	}
}
