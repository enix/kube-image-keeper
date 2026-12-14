package registry

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// headerCapture records the headers of the manifest responses of one attempt. It lives as
// long as that attempt, so concurrent calls on one Client never read each other's headers.
// It also records whether the attempt sent any request: one refused before it was sent is
// not a request kuik sent.
type headerCapture struct {
	next http.RoundTripper

	mu      sync.Mutex
	last    http.Header
	anySent bool
}

func (h *headerCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := h.next.RoundTrip(req)
	h.mu.Lock()
	defer h.mu.Unlock()
	if sent(err) {
		h.anySent = true
	}
	if resp != nil && strings.Contains(req.URL.Path, "/manifests/") {
		h.last = resp.Header.Clone()
	}
	return resp, err
}

// sent reports whether the attempt sent any request.
func (h *headerCapture) sent() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.anySent
}

func (h *headerCapture) headers() http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// countedTransport counts in HTTPRequestsTotal each request sent to the source host, as the
// pacer sees them: a request to another host (a blob redirected to a CDN, a token service
// elsewhere), one refused before it was sent, or one whose context was already done, which
// http.Transport never sends, is not counted.
type countedTransport struct {
	// host is the source host as tlsKey names it, to match the requests against.
	host string
	// registry and operation are the labels of the requests counted.
	registry  string
	operation string
	next      http.RoundTripper
}

func (t *countedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Err() != nil {
		return t.next.RoundTrip(req)
	}
	resp, err := t.next.RoundTrip(req)
	if sent(err) && reaches(req, t.host) {
		HTTPRequestsTotal.WithLabelValues(t.registry, t.operation, requestLabel(req), codeLabel(resp, err)).Inc()
	}
	return resp, err
}

// The repository is greedy: one of its own segments may be named manifests or blobs.
var (
	manifestPath = regexp.MustCompile(`^/v2/.+/manifests/[^/]+$`)
	blobPath     = regexp.MustCompile(`^/v2/.+/blobs/[^/]+$`)
)

// requestLabel names the step of the registry protocol a request belongs to, from its method
// and URL alone.
func requestLabel(req *http.Request) string {
	switch path := req.URL.Path; {
	case path == "/v2/":
		return "ping"
	case manifestPath.MatchString(path):
		return "manifest"
	case blobPath.MatchString(path):
		return "blob"
	case req.Method == http.MethodPost || req.URL.Query().Has("service"):
		return "token"
	default:
		return "other"
	}
}

// codeLabel groups the status of a response by its class, 429 kept apart as the rate-limit
// signal, and names a request that got no response error.
func codeLabel(resp *http.Response, err error) string {
	switch {
	case err != nil || resp == nil:
		return "error"
	case resp.StatusCode == http.StatusTooManyRequests:
		return strconv.Itoa(http.StatusTooManyRequests)
	default:
		return strconv.Itoa(resp.StatusCode/100) + "xx"
	}
}

// failureWatch records whether a request sent through it failed: no answer, or a status
// that is an error. Copy sends every source request through one, redirects to a blob store
// included, to tell a source failure from a destination one.
type failureWatch struct {
	next http.RoundTripper

	mu     sync.Mutex
	failed bool
	// sentFailure is a failure of a request that was sent, not refused before.
	sentFailure bool
}

func (f *failureWatch) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.next.RoundTrip(req)
	// A 401 is the start of an auth handshake, not a failure: a refused credential
	// surfaces as the error of the request that carried it.
	if err != nil || (resp.StatusCode >= 400 && resp.StatusCode != http.StatusUnauthorized) {
		f.mu.Lock()
		f.failed = true
		f.sentFailure = f.sentFailure || sent(err)
		f.mu.Unlock()
	}
	return resp, err
}

func (f *failureWatch) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed, f.sentFailure = false, false
}

// failedUnsent reports whether every failure seen was a request refused before it was sent.
func (f *failureWatch) failedUnsent() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed && !f.sentFailure
}

func (f *failureWatch) hasFailed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

// isRateLimited reports whether the rate-limit headers of a response say the quota is
// exhausted ("ratelimit-remaining: 0;w=...").
func isRateLimited(headers http.Header) bool {
	remaining := headers.Get("RateLimit-Remaining")
	return remaining == "0" || strings.HasPrefix(remaining, "0;")
}
