package registry

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	testingclock "k8s.io/utils/clock/testing"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/registry/registrytest"
)

// The code labels of kuik_registry_http_requests_total the specs read most.
const (
	code2xx = "2xx"
	code4xx = "4xx"
)

var _ = Describe("kuik_registry_http_requests_total", func() {
	var (
		client    *Client
		ca        *registrytest.CA
		tlsHosts  map[string]TLSHost
		dockerHub string
	)

	BeforeEach(func() {
		dockerHub = ""
		client = newClient(clientOptions{dial: testDial(&dockerHub)})
		ca = registrytest.NewCA()
		tlsHosts = map[string]TLSHost{}
	})

	// serve starts an HTTPS registry under dnsName holding app:v1, trusted by the client, and
	// returns it with its host. Over HTTPS, go-containerregistry sends no plain-HTTP ping.
	serve := func(dnsName string) (*registrytest.Registry, string) {
		GinkgoHelper()
		reg := newRegistry(registrytest.WithTLS(ca.Certificate(dnsName)))
		reg.Push("app:v1", registrytest.Image())
		reg.Reset()
		host := dnsName + ":" + reg.Port()
		tlsHosts[host] = bundleOf(ca)
		client.SetTLS(tlsHosts)
		return reg, host
	}

	// sent counts the requests reg received.
	sent := func(reg *registrytest.Registry) float64 {
		return float64(len(reg.Requests("", "")))
	}

	copyFrom := func(host string, dst Endpoint) {
		GinkgoHelper()
		_, err := client.Copy(ctx, Endpoint{Reference: host + "/app:v1"}, dst, []string{copyTag})
		Expect(err).NotTo(HaveOccurred())
	}

	DescribeTable("counts the answer of a source request under its status group",
		func(interceptor registrytest.Interceptor, want map[string]float64) {
			reg, host := serve("registry-a.test")
			reg.Intercept(interceptor)

			bounded, cancel := WithTimeout(WithoutRetries(ctx), 5*time.Second)
			defer cancel()
			_, _ = client.Check(bounded, Endpoint{Reference: host + "/app:v1"})

			Expect(httpCounted(host, "Check")).To(Equal(want))
		},
		Entry("2xx on a 200", nil, map[string]float64{code2xx: 2}),
		Entry("3xx on a redirect to the source host, then the redirected request",
			registrytest.Interceptor(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.Contains(r.URL.Path, "/manifests/") || r.URL.Query().Has("hop") {
					return false
				}
				http.Redirect(w, r, "https://"+r.Host+r.URL.Path+"?hop=1", http.StatusTemporaryRedirect)
				return true
			}), map[string]float64{code2xx: 2, "3xx": 1}),
		Entry("4xx on a 404",
			registrytest.Status(http.MethodHead, "/manifests/", http.StatusNotFound, nil),
			map[string]float64{code2xx: 1, code4xx: 1}),
		Entry("429 apart from 4xx on a 429",
			registrytest.Status(http.MethodHead, "/manifests/", http.StatusTooManyRequests, nil),
			map[string]float64{code2xx: 1, "429": 1}),
		Entry("5xx on a 503",
			registrytest.Status(http.MethodHead, "/manifests/", http.StatusServiceUnavailable, nil),
			map[string]float64{code2xx: 1, "5xx": 1}),
		Entry("error when the connection closes without an answer",
			registrytest.Interceptor(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.Contains(r.URL.Path, "/manifests/") {
					return false
				}
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return true
			}), map[string]float64{code2xx: 1, "error": 1}),
	)

	Context("on a copy", func() {
		It("counts every request the source received, the successful blob reads included", func() {
			src, host := serve("registry-a.test")

			copyFrom(host, endpoint(newRegistry(), "mirror/app"))

			Expect(src.Requests(http.MethodGet, "/blobs/")).NotTo(BeEmpty())
			Expect(httpCounted(host, "Copy")).To(Equal(map[string]float64{code2xx: sent(src)}))
		})

		It("counts the redirect of a blob to another host, not the request to that host", func() {
			src, host := serve("registry-a.test")
			cdn, cdnHost := serve("cdn.test")
			// The CDN serves the blobs of the source image.
			img := registrytest.Image()
			src.Push("app:v1", img)
			cdn.Push("app:v1", img)
			src.Reset()
			cdn.Reset()
			src.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") {
					return false
				}
				http.Redirect(w, r, "https://"+cdnHost+r.URL.Path, http.StatusTemporaryRedirect)
				return true
			})

			copyFrom(host, endpoint(newRegistry(), "mirror/app"))

			redirected := float64(len(src.Requests(http.MethodGet, "/blobs/")))
			Expect(redirected).To(BeNumerically(">", 0))
			Expect(cdn.Requests(http.MethodGet, "/blobs/")).To(HaveLen(int(redirected)))
			Expect(httpCounted(host, "Copy")).To(Equal(map[string]float64{code2xx: sent(src) - redirected, "3xx": redirected}))
			Expect(httpCountedFor(cdnHost)).To(BeZero())
		})

		It("counts nothing for the mirror destination", func() {
			_, host := serve("registry-a.test")
			dst, dstHost := serve("mirror.test")

			copyFrom(host, Endpoint{Reference: dstHost + "/mirror/app"})
			_, err := client.CheckDestination(ctx, Endpoint{Reference: dstHost + "/mirror/app:" + copyTag})
			Expect(err).NotTo(HaveOccurred())

			Expect(dst.Requests("", "")).NotTo(BeEmpty())
			Expect(httpCountedFor(host)).To(BeNumerically(">", 0))
			Expect(httpCountedFor(dstHost)).To(BeZero())
		})
	})

	Context("on a token service", func() {
		It("counts a token request to the source host", func() {
			reg, host := serve("registry-a.test")
			reg.Intercept(bearerChallenge(host))

			_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
			Expect(err).NotTo(HaveOccurred())

			Expect(reg.Requests(http.MethodGet, tokenPath)).To(HaveLen(1))
			// The ping is refused for want of a token, the token and the HEAD answer.
			Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code4xx: 1, code2xx: 2}))
		})

		It("does not count a token request to another host", func() {
			var tokens atomic.Int64
			service := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tokens.Add(1)
				_, _ = fmt.Fprint(w, `{"token":"test-token"}`)
			}))
			service.TLS = &tls.Config{Certificates: []tls.Certificate{ca.Certificate("auth.test")}}
			service.StartTLS()
			DeferCleanup(service.Close)
			_, port, _ := net.SplitHostPort(strings.TrimPrefix(service.URL, "https://"))
			authHost := "auth.test:" + port
			tlsHosts[authHost] = bundleOf(ca)
			reg, host := serve("registry-a.test")
			reg.Intercept(bearerChallenge(authHost))

			_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
			Expect(err).NotTo(HaveOccurred())

			Expect(tokens.Load()).To(Equal(int64(1)))
			Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code4xx: 1, code2xx: 1}))
			Expect(httpCountedFor(authHost)).To(BeZero())
		})
	})

	It("counts each try of a retried request", func() {
		reg, host := serve("registry-a.test")
		var failed atomic.Bool
		reg.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodHead || !strings.Contains(r.URL.Path, "/manifests/") || failed.Swap(true) {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		})

		_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())

		Expect(reg.Requests(http.MethodHead, "/manifests/")).To(HaveLen(2))
		Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code2xx: sent(reg) - 1, "5xx": 1}))
	})

	It("counts nothing for a request still waiting for the requestInterval when its timeout ends", func() {
		clk := testingclock.NewFakeClock(time.Now())
		client.SetRequestPacer(NewRequestPacer(clk, func(string) time.Duration { return time.Hour }))
		reg, host := serve("registry-a.test")

		bounded, cancel := WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		_, err := client.Check(bounded, Endpoint{Reference: host + "/app:v1"})

		Expect(checkReason(err)).To(Equal(kuikv1alpha1.CheckUnreachable))
		// The ping leaves at once, the HEAD waits an hour and gives up.
		Expect(reg.Requests(http.MethodHead, "/manifests/")).To(BeEmpty())
		Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code2xx: 1}))
	})

	It("counts nothing for a request refused before it was sent", func() {
		reg, host := serve("registry-a.test")
		tlsHosts[host] = unusable
		client.SetTLS(tlsHosts)

		_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).To(HaveOccurred())
		Expect(reg.Requests("", "")).To(BeEmpty())
		Expect(httpCountedFor(host)).To(BeZero())

		By("counting the requests once the CA is usable")
		tlsHosts[host] = bundleOf(ca)
		client.SetTLS(tlsHosts)
		_, err = client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code2xx: 2}))
	})

	It("counts nothing for a request whose context was done before it was sent", func() {
		reg, host := serve("registry-a.test")
		done, cancel := context.WithCancel(ctx)
		cancel()

		_, err := client.Check(done, Endpoint{Reference: host + "/app:v1"})

		Expect(err).To(HaveOccurred())
		Expect(reg.Requests("", "")).To(BeEmpty())
		Expect(httpCountedFor(host)).To(BeZero())
	})

	It("counts the requests to Docker Hub under docker.io", func() {
		hub := newRegistry(registrytest.WithTLS(ca.Certificate("index.docker.io")))
		hub.Push("library/app:v1", registrytest.Image())
		dockerHub = hub.Host()
		client.SetTLS(map[string]TLSHost{"docker.io": bundleOf(ca)})

		_, err := client.Check(ctx, Endpoint{Reference: "docker.io/library/app:v1"})
		Expect(err).NotTo(HaveOccurred())

		Expect(httpCounted("docker.io", "Check")).To(Equal(map[string]float64{code2xx: 2}))
		Expect(httpCountedFor("index.docker.io")).To(BeZero())
	})

	It("counts the requests to a host whose requestInterval is 0", func() {
		client.SetRequestPacer(NewRequestPacer(testingclock.NewFakeClock(time.Now()), func(string) time.Duration { return 0 }))
		_, host := serve("registry-a.test")

		_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())

		Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code2xx: 2}))
	})

	It("counts Check under operation Check, and CheckCopySource and Copy under operation Copy", func() {
		src, host := serve("registry-a.test")

		_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())
		checked := sent(src)
		_, err = client.CheckCopySource(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())
		copyFrom(host, endpoint(newRegistry(), "mirror/app"))

		Expect(httpCounted(host, "Check")).To(Equal(map[string]float64{code2xx: checked}))
		Expect(httpCounted(host, "Copy")).To(Equal(map[string]float64{code2xx: sent(src) - checked}))
	})

	It("leaves kuik_registry_requests_total at one per attempt while it counts each HTTP request", func() {
		src, host := serve("registry-a.test")
		src.Intercept(bearerChallenge(host))

		_, err := client.Check(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())
		_, err = client.CheckCopySource(ctx, Endpoint{Reference: host + "/app:v1"})
		Expect(err).NotTo(HaveOccurred())
		copyFrom(host, endpoint(newRegistry(), "mirror/app"))

		Expect(counted(host, "Check", "Ok")).To(Equal(1.0))
		Expect(counted(host, "Copy", "Ok")).To(Equal(2.0))
		Expect(countedFor(host)).To(Equal(3.0))
		Expect(httpCountedFor(host)).To(Equal(sent(src)))
	})
})
