package httputil

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mike/pkg/logging"
)

// ReadLimit is the maximum size of a single frame from a client. If exceeded,
// the connection is closed.
const ReadLimit = 1 << 20

// AcceptWS upgrades an HTTP connection to a WebSocket. logTag names the socket in a
// refusal's log line, and ok is false when the upgrade wrote the answer.
//
// The Origin header is checked against the request host to prevent cross-site WebSocket
// hijacking. A request with no Origin is accepted: it comes from a non-browser client.
func AcceptWS(w http.ResponseWriter, r *http.Request, logTag string) (conn *websocket.Conn, ok bool) {
	if origin := r.Header.Get("Origin"); origin != "" && !sameOriginHost(origin, r.Host) {
		// The log names the Origin and the request host, so the operator can see the
		// mismatch.
		logging.For(logging.HTTP).Warnf("websocket handshake at %s refused: Origin %q is not the request host %q",
			logTag, origin, r.Host)
		http.Error(w, "cross-origin websocket request rejected", http.StatusForbidden)
		return nil, false
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		logging.For(logging.HTTP).Warnf("websocket accept error at %s: %v", logTag, err)
		return nil, false
	}
	c.SetReadLimit(ReadLimit)
	return c, true
}

// sameOriginHost reports whether the Origin header matches the request host. The scheme
// is ignored, and a port is part of the origin.
func sameOriginHost(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false // a malformed Origin is not a same-origin one
	}
	if strings.EqualFold(u.Host, host) {
		return true
	}
	oHost, oPort := splitHostPort(u.Host)
	rHost, rPort := splitHostPort(host)
	if !strings.EqualFold(oHost, rHost) || oHost == "" {
		return false
	}
	// A missing port stays missing: neither side is filled with its scheme's default.
	return oPort == rPort
}

// splitHostPort keeps the port text as written; an address without one yields "".
func splitHostPort(hostport string) (host, port string) {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport, ""
	}
	return h, p
}

// WriteTimeout is the maximum time allowed to deliver a single frame. An
// expired deadline closes the connection.
const WriteTimeout = 10 * time.Second

// WriteText writes one text frame under a deadline built from ctx and timeout.
func WriteText(ctx context.Context, conn *websocket.Conn, frame []byte, timeout time.Duration) error {
	writeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, frame)
}

const (
	// keepaliveInterval stays under the 30-60 s idle timeout a proxy or VPN enforces.
	keepaliveInterval = 27 * time.Second

	// keepaliveTimeout is the time to wait for a pong before the peer counts as dead.
	keepaliveTimeout = 10 * time.Second

	// KeepaliveFrame is the JSON payload sent as an application-level ping, so the
	// browser's connection timer is reset.
	KeepaliveFrame = `{"type":"ping"}`
)

// KeepaliveOption changes one aspect of the loop; see `WithAppFrame()`.
type KeepaliveOption func(*keepaliveOptions)

type keepaliveOptions struct {
	appFrame bool
}

// WithAppFrame sends an application-level ping (KeepaliveFrame) after each control ping.
func WithAppFrame() KeepaliveOption {
	return func(o *keepaliveOptions) { o.appFrame = true }
}

// Keepalive pings the connection in a separate goroutine. If a ping fails, onDead is
// called and the loop stops. The caller must be reading from the connection to process
// pongs.
//
// The goroutine the call starts is never joined: it runs until ctx is done or a ping fails,
// which is why onDead is the only way back to the caller.
//
// writeMu, when provided, keeps a control ping from racing another writer. TryLock is
// used so a ping never queues behind a slow write.
func Keepalive(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, onDead func(), opts ...KeepaliveOption) {
	keepalive(ctx, conn, keepaliveInterval, keepaliveTimeout, writeMu, onDead, opts...)
}

// keepalive is Keepalive with the timings injected, so tests need not wait 27 s.
func keepalive(ctx context.Context, conn *websocket.Conn, interval, timeout time.Duration, writeMu *sync.Mutex, onDead func(), opts ...KeepaliveOption) {
	var options keepaliveOptions
	for _, opt := range opts {
		opt(&options)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if writeMu != nil && !writeMu.TryLock() {
					continue
				}
				pingCtx, pingCancel := context.WithTimeout(ctx, timeout)
				err := conn.Ping(pingCtx)
				pingCancel()
				if err == nil && options.appFrame {
					// The control ping above decided liveness, so a failed application frame is a peer
					// already going away; the read loop ends that connection and nobody is left to tell.
					_ = WriteText(ctx, conn, []byte(KeepaliveFrame), WriteTimeout)
				}
				if writeMu != nil {
					writeMu.Unlock()
				}
				if err != nil {
					if onDead != nil {
						onDead()
					}
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}
