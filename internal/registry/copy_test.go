package registry

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/registry/registrytest"
)

// copyTag is the tag the copies of these specs push.
const copyTag = "v1_c"

func copyReason(err error) kuikv1alpha1.CopyFailureReason {
	if copyErr, ok := errors.AsType[*CopyError](err); ok {
		return copyErr.Reason
	}
	return ""
}

// twoCredentials returns two credentials a registry without authentication takes alike.
func twoCredentials() []authn.Authenticator {
	return []authn.Authenticator{&authn.Basic{Username: "one"}, &authn.Basic{Username: "two"}}
}

// registryError answers the matching requests with a 403 carrying code as its registry
// error code, the body a registry answers a refused request with.
func registryError(method, pathPart, code string) registrytest.Interceptor {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if (method != "" && r.Method != method) || !strings.Contains(r.URL.Path, pathPart) {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"code":"` + code + `","message":"refused"}]}`))
		return true
	}
}

var _ = Describe("Copy", func() {
	var (
		client   *Client
		src, dst *registrytest.Registry
	)

	BeforeEach(func() {
		client = NewClient()
		src = newRegistry()
		dst = newRegistry()
	})

	Context("on a multi-platform image", func() {
		It("pushes the upstream index with its digest unchanged", func() {
			digest := src.PushIndex("app:v1", registrytest.Index())

			copied, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			Expect(copied).To(Equal(digest))
			descriptor, err := dst.Head("mirror/app:" + copyTag)
			Expect(err).NotTo(HaveOccurred())
			Expect(descriptor.Digest).To(Equal(digest))
			Expect(descriptor.MediaType).To(Equal(types.OCIImageIndex))
		})
	})

	Context("on a single-platform image", func() {
		It("pushes the upstream manifest with its digest unchanged", func() {
			digest := src.Push("app:v1", registrytest.Image())

			copied, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			Expect(copied).To(Equal(digest))
			descriptor, err := dst.Head("mirror/app:" + copyTag)
			Expect(err).NotTo(HaveOccurred())
			Expect(descriptor.Digest).To(Equal(digest))
		})
	})

	Context("on a digest-pinned source", func() {
		It("copies the pinned digest even after the upstream tag moved", func() {
			pinned := src.Push("app:v1", registrytest.Image())
			src.Push("app:v1", registrytest.Image())

			copied, err := client.Copy(ctx, endpoint(src, "app:v1@"+pinned.String()), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			Expect(copied).To(Equal(pinned))
			descriptor, err := dst.Head("mirror/app:" + copyTag)
			Expect(err).NotTo(HaveOccurred())
			Expect(descriptor.Digest).To(Equal(pinned))
		})

		It("pushes the manifest under every tag it is given, anchor tag included", func() {
			pinned := src.Push("app:v1", registrytest.Image())
			anchor := "sha256-" + pinned.Hex + "_c"

			_, err := client.Copy(ctx, endpoint(src, "app@"+pinned.String()), endpoint(dst, "mirror/app"), []string{copyTag, anchor})

			Expect(err).NotTo(HaveOccurred())
			for _, tag := range []string{copyTag, anchor} {
				descriptor, err := dst.Head("mirror/app:" + tag)
				Expect(err).NotTo(HaveOccurred())
				Expect(descriptor.Digest).To(Equal(pinned))
			}
		})
	})

	Context("when the destination repository already holds the digest", func() {
		It("pushes the tags without uploading any blob", func() {
			img := registrytest.Image()
			digest := src.Push("app:v1", img)
			dst.Push("mirror/app:v1_other", img)
			dst.Reset()

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			Expect(dst.Requests("", "/blobs/")).To(BeEmpty())
			descriptor, err := dst.Head("mirror/app:" + copyTag)
			Expect(err).NotTo(HaveOccurred())
			Expect(descriptor.Digest).To(Equal(digest))
		})
	})

	Context("with credentials on both sides", func() {
		It("reads the source with its own credentials and writes the destination with its own", func() {
			src = newRegistry(registrytest.WithBasicAuth("source", "source-password"))
			dst = newRegistry(registrytest.WithBasicAuth("mirror", "mirror-password"))
			digest := src.Push("app:v1", registrytest.Image())

			_, err := client.Copy(ctx,
				endpoint(src, "app:v1", &authn.Basic{Username: "source", Password: "source-password"}),
				endpoint(dst, "mirror/app", &authn.Basic{Username: "mirror", Password: "mirror-password"}),
				[]string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			descriptor, err := dst.Head("mirror/app:" + copyTag)
			Expect(err).NotTo(HaveOccurred())
			Expect(descriptor.Digest).To(Equal(digest))
		})
	})

	DescribeTable("failure reason",
		func(setup func() (Endpoint, Endpoint), want kuikv1alpha1.CopyFailureReason) {
			source, destination := setup()

			_, err := client.Copy(ctx, source, destination, []string{copyTag})

			Expect(err).To(HaveOccurred())
			Expect(copyReason(err)).To(Equal(want))
		},
		Entry("is SourceNotFound on a 404 from the source", func() (Endpoint, Endpoint) {
			return endpoint(src, "app:missing"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopySourceNotFound),
		Entry("is SourceUnreachable when the source does not answer", func() (Endpoint, Endpoint) {
			return Endpoint{Reference: registrytest.ClosedHost() + "/app:v1", Insecure: true}, endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopySourceUnreachable),
		Entry("is DestinationUnreachable when the destination does not answer", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			return endpoint(src, "app:v1"), Endpoint{Reference: registrytest.ClosedHost() + "/mirror/app", Insecure: true}
		}, kuikv1alpha1.CopyDestinationUnreachable),
		Entry("is PushRejected when the destination refuses the manifest", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registrytest.Status(http.MethodPut, "/manifests/", http.StatusBadRequest, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyPushRejected),
		Entry("is Unauthorized on a 401 from the source", func() (Endpoint, Endpoint) {
			src = newRegistry(registrytest.WithBasicAuth(user, password))
			src.Push("app:v1", registrytest.Image())
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyUnauthorized),
		Entry("is Unauthorized on a 401 from the destination", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst = newRegistry(registrytest.WithBasicAuth(user, password))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyUnauthorized),
		Entry("is QuotaExceeded on a 429 from the source", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			src.Intercept(registrytest.Status("", "/manifests/", http.StatusTooManyRequests, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyQuotaExceeded),
		Entry("is SourceUnreachable on a 5xx from the source", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			src.Intercept(registrytest.Status("", "/manifests/", http.StatusNotImplemented, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopySourceUnreachable),
		Entry("is DestinationUnreachable on a 5xx from the destination", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registrytest.Status(http.MethodPut, "/manifests/", http.StatusNotImplemented, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyDestinationUnreachable),
		Entry("is PushRejected when the destination refuses a manifest write with DENIED", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registryError(http.MethodPut, "/manifests/", "DENIED"))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyPushRejected),
		Entry("is PushRejected when the destination refuses a blob upload with DENIED", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registryError(http.MethodPut, "/blobs/uploads/", "DENIED"))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyPushRejected),
		Entry("is Unauthorized when the destination refuses a write with UNAUTHORIZED", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registryError(http.MethodPut, "/manifests/", "UNAUTHORIZED"))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyUnauthorized),
		Entry("is Unauthorized when the source refuses a read with DENIED", func() (Endpoint, Endpoint) {
			src.Intercept(registryError("", "/manifests/", "DENIED"))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, kuikv1alpha1.CopyUnauthorized),
	)

	DescribeTable("failed side",
		func(setup func() (Endpoint, Endpoint), destination bool) {
			source, target := setup()

			_, err := client.Copy(ctx, source, target, []string{copyTag})

			copyErr, ok := errors.AsType[*CopyError](err)
			Expect(ok).To(BeTrue())
			Expect(copyErr.Destination).To(Equal(destination))
		},
		Entry("is the source on a 401 from the source", func() (Endpoint, Endpoint) {
			src = newRegistry(registrytest.WithBasicAuth(user, password))
			src.Push("app:v1", registrytest.Image())
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, false),
		Entry("is the destination on a 401 from the destination", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst = newRegistry(registrytest.WithBasicAuth(user, password))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, true),
		Entry("is the source on a 429 from the source", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			src.Intercept(registrytest.Status("", "/manifests/", http.StatusTooManyRequests, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, false),
		Entry("is the destination on a 429 from the destination", func() (Endpoint, Endpoint) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registrytest.Status(http.MethodPut, "/manifests/", http.StatusTooManyRequests, nil))
			return endpoint(src, "app:v1"), endpoint(dst, "mirror/app")
		}, true),
	)

	Context("when the source fails after its manifest was read", func() {
		It("attributes a failure on a blob redirected to another host to the source", func() {
			blobStore := registrytest.ClosedHost()
			src.Push("app:v1", registrytest.Image())
			src.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") {
					return false
				}
				http.Redirect(w, r, "http://"+blobStore+r.URL.Path, http.StatusTemporaryRedirect)
				return true
			})

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).To(HaveOccurred())
			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopySourceUnreachable))
		})

		It("stops trying destination credentials once the source has failed", func() {
			dead := registrytest.ClosedHost()
			src.Push("app:v1", registrytest.Image())
			src.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") {
					return false
				}
				http.Redirect(w, r, "http://"+dead+r.URL.Path, http.StatusTemporaryRedirect)
				return true
			})
			dst.Reset()

			_, err := client.Copy(ctx, endpoint(src, "app:v1"),
				endpoint(dst, "mirror/app", &authn.Basic{Username: "first"}, &authn.Basic{Username: "second"}),
				[]string{copyTag})

			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopySourceUnreachable))
			// Each destination attempt opens with a HEAD of the digest: one HEAD, one attempt.
			Expect(dst.Requests(http.MethodHead, "/manifests/sha256:")).To(HaveLen(1))
			Expect(dst.Requests(http.MethodPut, "/manifests/")).To(BeEmpty())
		})

		It("reports the source failure that ended the attempts, not an earlier destination refusal", func() {
			dead := registrytest.ClosedHost()
			src.Push("app:v1", registrytest.Image())
			src.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") {
					return false
				}
				http.Redirect(w, r, "http://"+dead+r.URL.Path, http.StatusTemporaryRedirect)
				return true
			})
			dst = newRegistry(registrytest.WithBasicAuth(user, password))

			_, err := client.Copy(ctx, endpoint(src, "app:v1"),
				endpoint(dst, "mirror/app", badCredential(), goodCredential()), []string{copyTag})

			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopySourceUnreachable))
			Expect(counted(src.Host(), "Copy", string(kuikv1alpha1.CheckUnreachable))).To(Equal(1.0))
		})

		It("reports SourceUnreachable and counts the failure in kuik_registry_requests_total", func() {
			src.Push("app:v1", registrytest.Image())
			src.Intercept(registrytest.Status(http.MethodGet, "/blobs/", http.StatusNotImplemented, nil))

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopySourceUnreachable))
			Expect(counted(src.Host(), "Copy", string(kuikv1alpha1.CheckUnreachable))).To(Equal(1.0))
		})

		It("reports QuotaExceeded on a 429 for a blob without requesting that blob again", func() {
			img := registrytest.Image()
			layers, err := img.Layers()
			Expect(err).NotTo(HaveOccurred())
			layer, err := layers[0].Digest()
			Expect(err).NotTo(HaveOccurred())
			src.Push("app:v1", img)
			src.Intercept(registrytest.Status(http.MethodGet, "/blobs/"+layer.String(), http.StatusTooManyRequests, nil))

			_, err = client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopyQuotaExceeded))
			Expect(src.Requests(http.MethodGet, "/blobs/"+layer.String())).To(HaveLen(1))
		})
	})

	DescribeTable("with several destination credentials",
		func(status int, tried int) {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registrytest.Status(http.MethodPut, "/manifests/", status, nil))
			dst.Reset()

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app", twoCredentials()...), []string{copyTag})

			Expect(err).To(HaveOccurred())
			// Each destination attempt opens with a HEAD of the digest: one HEAD, one attempt.
			Expect(dst.Requests(http.MethodHead, "/manifests/sha256:")).To(HaveLen(tried))
		},
		Entry("tries the next credential after a 401 from the destination", http.StatusUnauthorized, 2),
		Entry("tries the next credential after a 403 from the destination", http.StatusForbidden, 2),
		Entry("writes with the first credential only after a 400 from the destination", http.StatusBadRequest, 1),
		Entry("writes with the first credential only after a 429 from the destination", http.StatusTooManyRequests, 1),
		Entry("writes with the first credential only after a 5xx from the destination", http.StatusInternalServerError, 1),
	)

	It("writes with the first destination credential only when the destination does not answer", func() {
		src.Push("app:v1", registrytest.Image())
		dst.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/manifests/") {
				return false
			}
			// The connection drops with no answer.
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return true
		})
		dst.Reset()

		_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app", twoCredentials()...), []string{copyTag})

		Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopyDestinationUnreachable))
		Expect(dst.Requests(http.MethodHead, "/manifests/sha256:")).To(HaveLen(1))
	})

	Context("when the destination rate-limits a write", func() {
		It("reports QuotaExceeded on a 429 for a destination manifest PUT without sending it again", func() {
			src.Push("app:v1", registrytest.Image())
			dst.Intercept(registrytest.Status(http.MethodPut, "/manifests/", http.StatusTooManyRequests, nil))

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			copyErr, ok := errors.AsType[*CopyError](err)
			Expect(ok).To(BeTrue())
			Expect(copyErr.Reason).To(Equal(kuikv1alpha1.CopyQuotaExceeded))
			Expect(copyErr.Destination).To(BeTrue())
			Expect(dst.Requests(http.MethodPut, "/manifests/")).To(HaveLen(1))
		})
	})

	Context("kuik_registry_requests_total", func() {
		It("counts the source read under operation Copy and nothing for the destination", func() {
			src.Push("app:v1", registrytest.Image())

			_, err := client.Copy(ctx, endpoint(src, "app:v1"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(err).NotTo(HaveOccurred())
			Expect(counted(src.Host(), "Copy", "Ok")).To(Equal(1.0))
			Expect(countedFor(dst.Host())).To(BeZero())
		})

		It("counts a source 404 as ManifestNotFound, the side-agnostic reason", func() {
			_, err := client.Copy(ctx, endpoint(src, "app:missing"), endpoint(dst, "mirror/app"), []string{copyTag})

			Expect(copyReason(err)).To(Equal(kuikv1alpha1.CopySourceNotFound))
			Expect(counted(src.Host(), "Copy", string(kuikv1alpha1.CheckManifestNotFound))).To(Equal(1.0))
		})
	})
})
