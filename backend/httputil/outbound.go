package httputil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"
)

// OutboundRequest is a request to an external URL. It says how the request is constructed: one
// attempt, using caller-provided headers, with the response read under the upstream size limit.
type OutboundRequest struct {
	Method string
	URL    string
	// Headers to include. A header the call does not need is omitted, not sent empty.
	Headers map[string]string
	// Request body. An empty ContentType is sent as application/json.
	Body        io.Reader
	ContentType string
	// Timeout, when zero, leaves only the context to bound the call.
	Timeout time.Duration
	// Hosts the operator explicitly allowed. A loopback address is dialled only for a host named here.
	GrantedHosts []string
}

type OutboundAnswer struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// DoOutbound makes one attempt at the URL. A redirect is not followed, because a
// credential would then reach a host nothing validated.
func DoOutbound(ctx context.Context, r OutboundRequest) (*OutboundAnswer, error) {
	return DoOutboundWith(ctx, NewExtensionEgressClientGranting(r.Timeout, r.GrantedHosts), r)
}

// DoOutboundWith makes the call with the given client, which sets the address rule and the redirect policy.
func DoOutboundWith(ctx context.Context, client *http.Client, r OutboundRequest) (*OutboundAnswer, error) {
	method := strings.ToUpper(strings.TrimSpace(r.Method))
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, r.URL, r.Body)
	if err != nil {
		return nil, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	contentType := r.ContentType
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := ReadUpstream(resp.Body)
	if err != nil {
		return nil, err
	}
	return &OutboundAnswer{StatusCode: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Body: body}, nil
}

func (a *OutboundAnswer) OK() bool          { return a.StatusCode >= 200 && a.StatusCode < 300 }
func (a *OutboundAnswer) RateLimited() bool { return a.StatusCode == http.StatusTooManyRequests }

// errDownloadTooLarge says a download went past its byte limit. It is unexported because no caller
// classifies it: the text rides in the chain to the log, and nothing branches on it.
var errDownloadTooLarge = errors.New("download exceeds its limit")

// DownloadToFileGranting streams one GET into dest with a client that dials the named
// hosts, and returns the byte count and the SHA256 digest of what arrived.
func DownloadToFileGranting(ctx context.Context, rawURL, dest string, limit int64, grantedHosts []string) (int64, string, error) {
	client := NewExtensionEgressClientGranting(0, grantedHosts)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, "", fmt.Errorf("%s answered %s", rawURL, resp.Status)
	}

	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hasher), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return 0, "", err
	}
	if n > limit {
		return 0, "", fmt.Errorf("%w: %s sent more than %d bytes", errDownloadTooLarge, rawURL, limit)
	}
	return n, hex.EncodeToString(hasher.Sum(nil)), nil
}

// RefusedForCredentials reports whether a status means the address was reached and refused the credential.
// It is these two statuses and nothing else: a 404 says the repository is not visible, which is not the
// credential's fault, and only these two are fixed by entering the credential again.
func RefusedForCredentials(status int) bool {
	return status == http.StatusForbidden || status == http.StatusUnauthorized
}

// RefusedForCredentials reports whether this answer's status refused the credential.
func (a *OutboundAnswer) RefusedForCredentials() bool {
	return RefusedForCredentials(a.StatusCode)
}

func (a *OutboundAnswer) IsJSON() bool { return IsJSONContentType(a.ContentType) }

// IsJSONContentType decides, in one place, whether a Content-Type names JSON.
func IsJSONContentType(raw string) bool {
	media, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	return media == "application/json" || strings.HasSuffix(media, "+json")
}
