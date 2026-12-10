// Package registry reads and writes OCI registries: availability checks, verbatim copies,
// tag listings and tag deletions.
package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/prometheus/client_golang/prometheus"
)

// RequestsTotal counts the attempts kuik made on a source registry, one per credential tried.
// Every reader of a process registers it with RegisterMetrics. Deprecated in favour of
// HTTPRequestsTotal, kept unchanged since 3.0.0 shipped it.
var RequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kuik_registry_requests_total",
	Help: "Deprecated: use kuik_registry_http_requests_total, this series will be removed in a later minor release. " +
		"Requests kuik sent to a source registry, by operation (Check, Copy) and outcome " +
		"(Ok, or the reason that request produced: ManifestNotFound, Unauthorized, QuotaExceeded, Unreachable)",
}, []string{"registry", "operation", "result"})

// HTTPRequestsTotal counts the HTTP requests kuik sent to the host of a source registry: the
// requests a requestInterval spaces, retries and token requests to that host included.
var HTTPRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kuik_registry_http_requests_total",
	Help: "HTTP requests kuik sent to the host of a source registry, by operation (Check, Copy), request " +
		"(ping, manifest, blob, token, other) and code (2xx, 3xx, 4xx, 429, 5xx, or error when no response came back)",
}, []string{"registry", "operation", "request", "code"})

// RegisterMetrics registers RequestsTotal and HTTPRequestsTotal on registerer. Several
// readers of one process share the counters, so a registration already done is no error.
func RegisterMetrics(registerer prometheus.Registerer) error {
	for _, counter := range []prometheus.Collector{RequestsTotal, HTTPRequestsTotal} {
		if err := registerer.Register(counter); err != nil && !errors.As(err, &prometheus.AlreadyRegisteredError{}) {
			return err
		}
	}
	return nil
}

const resultOk = "Ok"

// The operations of RequestsTotal: a check, or a copy, its source check included.
const (
	operationCheck = "Check"
	operationCopy  = "Copy"
)

// retryStatusCodes overrides go-containerregistry's defaults, which retry 429 since
// v0.21.9. A rate limit must surface at once as QuotaExceeded: a transport-level retry
// would only spend more of an exhausted quota. The retries above the transport (a layer
// upload during a copy) are kept off a rate limit by retryPredicate.
var retryStatusCodes = []int{
	http.StatusRequestTimeout,
	http.StatusInternalServerError,
	http.StatusBadGateway,
	http.StatusServiceUnavailable,
	http.StatusGatewayTimeout,
	499, // nginx-specific, client closed request
	522, // Cloudflare-specific, connection timeout
}

// retryPredicate is go-containerregistry's default retry predicate, which retries whole
// operations such as a layer upload, except that a 429 is never retried: on a source blob
// read during the upload it would read that blob again. A 429 is what the reasons call
// QuotaExceeded; any other status keeps its retries, whatever its diagnostics say.
func retryPredicate(err error) bool {
	if TransportStatusCode(err) == http.StatusTooManyRequests {
		return false
	}
	// retry.IsTemporary, internal to go-containerregistry.
	temporary, ok := err.(interface{ Temporary() bool })
	if ok && temporary.Temporary() && !errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed)
}

// Endpoint is one reference kuik reads or writes, with what it takes to reach it.
type Endpoint struct {
	// Reference is an image reference for Check and a Copy source, a repository for a Copy
	// destination and ListTags, a tag for DeleteTag.
	Reference string
	// Insecure reaches the registry over plain HTTP.
	Insecure bool
	// Auth are the credentials to try, in order, until one answers. None means anonymous.
	Auth []authn.Authenticator
}

func (e Endpoint) nameOptions() []name.Option {
	if e.Insecure {
		return []name.Option{name.Insecure}
	}
	return nil
}

// Client talks to registries. One Client is safe for concurrent use: nothing a call
// observes is kept on it.
type Client struct {
	// router applies the TLS settings of each request host.
	router *tlsRouter
	// pacer spaces the source requests, nil for none.
	pacer *RequestPacer
}

// NewClient returns a Client that verifies every host against the system trust store until
// SetTLS says otherwise.
func NewClient() *Client {
	return newClient(clientOptions{})
}

func newClient(opts clientOptions) *Client {
	return &Client{router: newTLSRouter(opts)}
}

// WithTimeout bounds ctx by timeout, or leaves it unbounded when timeout is 0.
func WithTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeoutCause(ctx, timeout, fmt.Errorf("timed out after %v", timeout))
}

// noRetriesKey marks a context whose requests WithoutRetries keeps to one attempt.
type noRetriesKey struct{}

// WithoutRetries keeps every request made with ctx to a single attempt: go-containerregistry
// retries none of them, whatever it answers, the ping included, and a 5xx ends the walk
// through the credentials. The first failure is the answer, within the caller's deadline.
func WithoutRetries(ctx context.Context) context.Context {
	return context.WithValue(ctx, noRetriesKey{}, true)
}

// attempt is one try of an operation with one credential.
type attempt struct {
	auth    authn.Authenticator
	options []remote.Option
	headers *headerCapture
}

// stopAttempts marks an error no other credential can fix: try records it and stops.
type stopAttempts struct{ err error }

func (e *stopAttempts) Error() string { return e.err.Error() }

// tryThrough runs do once per credential of auths, in order, and stops at the first
// success, sending the requests through base. With no credential it runs do once,
// anonymously: anonymous is what is left when nothing else is declared, never a fallback
// after a refused credential. It returns the credential that answered, or the error of every
// attempt in order. The caller's context bounds the whole loop, and an error do marks with
// stopAttempts ends it.
func (c *Client) tryThrough(ctx context.Context, base http.RoundTripper, auths []authn.Authenticator,
	do func(attempt) error) (authn.Authenticator, []error) {
	auth, errs, _ := c.tryUntilStopped(ctx, base, auths, do)
	return auth, errs
}

// tryUntilStopped is tryThrough that also returns the error that ended the attempts, when
// do marked one with stopAttempts: that error decides the outcome, whatever came before it.
func (c *Client) tryUntilStopped(ctx context.Context, base http.RoundTripper, auths []authn.Authenticator,
	do func(attempt) error) (authn.Authenticator, []error, error) {
	if len(auths) == 0 {
		auths = []authn.Authenticator{authn.Anonymous}
	}
	_, noRetries := ctx.Value(noRetriesKey{}).(bool)
	var errs []error
	for _, auth := range auths {
		headers := &headerCapture{next: base}
		options := []remote.Option{
			remote.WithContext(ctx),
			remote.WithAuth(auth),
			remote.WithTransport(headers),
			remote.WithRetryStatusCodes(retryStatusCodes...),
			remote.WithRetryPredicate(retryPredicate),
		}
		if noRetries {
			// One step: the backoff gives up after the first attempt, before any sleep.
			options = append(options, remote.WithRetryBackoff(remote.Backoff{Steps: 1}))
		}
		err := do(attempt{auth: auth, headers: headers, options: options})
		if err == nil {
			return auth, nil, nil
		}
		if stop, ok := errors.AsType[*stopAttempts](err); ok {
			return nil, append(errs, stop.err), stop.err
		}
		errs = append(errs, err)
		// A 5xx is the registry's own failure, whatever the credential: with retries off,
		// trying the next credential would only be a retry by another name.
		if ctx.Err() != nil || noRetries && TransportStatusCode(err) >= http.StatusInternalServerError {
			break
		}
	}
	return nil, errs, nil
}

// registryLabel names the host of ref as kuik's configuration does: docker.io, not
// index.docker.io.
func registryLabel(ref name.Reference) string {
	return registryHostLabel(ref.Context().Registry)
}

// registryHostLabel is registryLabel of a registry.
func registryHostLabel(registry name.Registry) string {
	host := registry.RegistryStr()
	if host == name.DefaultRegistry {
		return dockerHubKey
	}
	return host
}

// TransportStatusCode extracts the HTTP status code of a registry transport error, wrapped
// or joined. It returns 0 when err is not a transport error.
func TransportStatusCode(err error) int {
	if transportErr, ok := errors.AsType[*transport.Error](err); ok {
		return transportErr.StatusCode
	}
	return 0
}
