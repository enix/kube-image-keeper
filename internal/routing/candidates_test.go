package routing

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/imagepath"
)

var _ = Describe("Candidates", func() {
	Context("selecting the resources", func() {
		It("applies a resource with neither podSelector nor namespaceSelector to every pod", func() {
			index := NewIndex(alternatives(library(onFailure)), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(ContainElement(ecrNginx))
		})

		It("skips a resource whose podSelector does not match the labels of the pod", func() {
			cr := library(onFailure)
			cr.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}}
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx}))
		})

		It("skips a resource whose namespaceSelector does not match the labels of the pod's namespace", func() {
			cr := library(onFailure)
			cr.Spec.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "b"}}
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx}))
		})

		It("offers nothing but the original when no resource applies", func() {
			result := NewIndex(nil, nil).Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{dockerNginx}))
			Expect(result.Offering).To(BeEmpty())
		})
	})

	Context("matching an ImageAlternative", func() {
		It("offers the other entries of a repository list with the tag of the image", func() {
			cr := alternative("acme", onFailure, repository("quay.io/acme/foo"), repository("docker.io/acme-org/foo"))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request("quay.io/acme/foo:latest"), options))).
				To(Equal([]string{"quay.io/acme/foo:latest", "docker.io/acme-org/foo:latest"}))
		})

		It("offers the other entries of a repositoryGroup list with the remainder below the group", func() {
			cr := alternative("acme", onFailure, group("quay.io/acme/foo"), group("docker.io/acme-org/foo"))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request("quay.io/acme/foo/bar/oni:latest"), options))).
				To(Equal([]string{"quay.io/acme/foo/bar/oni:latest", "docker.io/acme-org/foo/bar/oni:latest"}))
		})

		It("matches the image once normalised", func() {
			index := NewIndex(alternatives(library(onFailure)), nil)
			Expect(references(index.Candidates(request("nginx"), options))).To(ContainElement("public.ecr.aws/docker/library/nginx:latest"))
		})

		It("carries the remainder of the most specific entry when several entries of one resource match", func() {
			cr := alternative("acme", onFailure, group("quay.io/acme/foo"), group("quay.io/acme"), group("ghcr.io/mirror"))
			index := NewIndex(alternatives(cr), nil)
			refs := references(index.Candidates(request("quay.io/acme/foo/bar:v1"), options))
			Expect(refs).To(ContainElement("ghcr.io/mirror/bar:v1"))
			Expect(refs).NotTo(ContainElement("ghcr.io/mirror/foo/bar:v1"))
		})

		It("does not apply a resource none of whose entries matches the image", func() {
			cr := alternative("acme", onFailure, repository("quay.io/acme/foo"), repository("docker.io/acme-org/foo"))
			result := NewIndex(alternatives(cr), nil).Candidates(request("quay.io/acme/foo-bar:latest"), options)
			Expect(references(result)).To(Equal([]string{"quay.io/acme/foo-bar:latest"}))
			Expect(result.Offering).To(BeEmpty())
		})

		It("merges the entries of overlapping resources instead of letting one shadow the other", func() {
			broad := alternative("broad", onFailure, group("quay.io/acme"), group("ghcr.io/acme"))
			narrow := alternative("narrow", onFailure, repository("quay.io/acme/foo"), repository("docker.io/acme/foo"))
			index := NewIndex(alternatives(broad, narrow), nil)
			Expect(references(index.Candidates(request("quay.io/acme/foo:v1"), options))).
				To(ContainElements("ghcr.io/acme/foo:v1", "docker.io/acme/foo:v1"))
		})
	})

	Context("ordering", func() {
		// docs/v3/spec.md, "Candidate ordering": mirror M, alternatives ecr, gcr and docker.io,
		// the pod's original being docker.io.
		DescribeTable("merges the bands of both kinds around the original",
			func(mirrorPolicy, alternativePolicy string, want []string) {
				index := NewIndex(alternatives(library(alternativePolicy)), mirrors(prodMirror(mirrorPolicy)))
				Expect(references(index.Candidates(request(nginx), options))).To(Equal(tableReferences(want)))
			},
			Entry("OnFailure mirror, OnFailure alternative", onFailure, onFailure, []string{dockerIO, ecr, gcr, mirror}),
			Entry("OnFailure mirror, Always alternative", onFailure, always, []string{ecr, gcr, dockerIO, mirror}),
			Entry("Always mirror, OnFailure alternative", always, onFailure, []string{mirror, dockerIO, ecr, gcr}),
			Entry("Always mirror, Always alternative", always, always, []string{mirror, ecr, gcr, dockerIO}),
		)

		It("puts the original once, at the pivot, whatever its position in alternatives", func() {
			cr := alternative("library", always, group(dockerLibrary), group(ecrLibrary), group(gcrLibrary))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{ecrNginx, gcrNginx, dockerNginx}))
		})

		It("keeps the declared order of a resource's entries within its band", func() {
			cr := alternative("library", onFailure, group(gcrLibrary), group(ecrLibrary), group(dockerLibrary))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, gcrNginx, ecrNginx}))
		})

		It("sorts the resources of one kind and one policy by name", func() {
			b := alternative("b", onFailure, group(dockerLibrary), group("quay.io/b"))
			a := alternative("a", onFailure, group(dockerLibrary), group("quay.io/a"))
			index := NewIndex(alternatives(b, a), nil)
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{dockerNginx, "quay.io/a/nginx:1.27", "quay.io/b/nginx:1.27"}))
		})
	})

	Context("with an entry marked unavailable", func() {
		It("applies a resource whose only matching entry is marked unavailable", func() {
			cr := alternative("library", onFailure, unavailable(group(dockerLibrary)), group(ecrLibrary))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(ContainElement(ecrNginx))
		})

		It("offers no candidate for an entry marked unavailable", func() {
			cr := alternative("library", onFailure, group(dockerLibrary), unavailable(group(ecrLibrary)), group(gcrLibrary))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, gcrNginx}))
		})

		It("demotes the original to the end of the list when it matches an entry marked unavailable", func() {
			cr := alternative("library", onFailure, unavailable(group(dockerLibrary)), group(ecrLibrary), group(gcrLibrary))
			index := NewIndex(alternatives(cr), mirrors(prodMirror(onFailure)))
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{ecrNginx, gcrNginx, mirrorNginx, dockerNginx}))
		})

		It("demotes the original when the entry marked unavailable is not the most specific one it matches", func() {
			cr := alternative("acme", onFailure, unavailable(group("quay.io/acme")), group("quay.io/acme/foo"), group("ghcr.io/acme"))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request("quay.io/acme/foo/bar:v1"), options))).
				To(Equal([]string{"ghcr.io/acme/bar:v1", "quay.io/acme/foo/bar:v1"}))
		})

		It("demotes the original when only a later duplicate of its entry is marked unavailable", func() {
			cr := alternative("library", onFailure, group(dockerLibrary), unavailable(group(dockerLibrary)), group(ecrLibrary))
			index := NewIndex(alternatives(cr), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{ecrNginx, dockerNginx}))
		})
	})

	Context("with an ImageMirror", func() {
		It("offers one candidate, the destination reference of the original", func() {
			index := NewIndex(nil, mirrors(prodMirror(onFailure)))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, mirrorNginx}))
		})

		It("offers none under rewritePolicy None", func() {
			index := NewIndex(nil, mirrors(prodMirror(string(kuikv1alpha1.RewritePolicyNone))))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx}))
		})

		It("offers none for an image matching excludeImages", func() {
			m := prodMirror(onFailure)
			m.Spec.ExcludeImages = []string{"docker.io/library/**"}
			index := NewIndex(nil, mirrors(m))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx}))
		})

		It("offers none for an image already under its own destination.path", func() {
			index := NewIndex(nil, mirrors(prodMirror(onFailure)))
			Expect(references(index.Candidates(request(mirrorNginx), options))).To(Equal([]string{mirrorNginx}))
		})

		It("offers none while the ImageMirror is being deleted, so that no new pod delays its deletion", func() {
			m := prodMirror(onFailure)
			deleting := metav1.Now()
			m.DeletionTimestamp = &deleting
			index := NewIndex(nil, mirrors(m))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx}))
		})
	})

	Context("with an ImageMirror under rewritePolicy Required", func() {
		It("offers its candidate alone, leaving the original out", func() {
			result := NewIndex(nil, mirrors(prodMirror(required))).Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{mirrorNginx}))
			Expect(result.Required).NotTo(BeNil())
			Expect(result.Required.Reference).To(Equal(mirrorNginx))
			Expect(result.Required.Policy).To(Equal(kuikv1alpha1.RewritePolicyRequired))
		})

		DescribeTable("keeps the alternatives behind its candidate, without the original",
			func(alternativePolicy string) {
				index := NewIndex(alternatives(library(alternativePolicy)), mirrors(prodMirror(required)))
				Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{mirrorNginx, ecrNginx, gcrNginx}))
			},
			Entry("OnFailure alternative", onFailure),
			Entry("Always alternative", always),
		)

		It("leaves out an alternative candidate that produces the original's own reference", func() {
			// The first entry is the match, so its duplicate is offered, and rewrites nginx to
			// itself.
			dup := alternative("dup", onFailure, group(dockerLibrary), group(dockerLibrary))
			index := NewIndex(alternatives(dup), mirrors(prodMirror(required)))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{mirrorNginx}))
		})

		It("leaves the original out when an entry marked unavailable would demote it", func() {
			gone := alternative("gone", onFailure, group(ecrLibrary), unavailable(group(dockerLibrary)))
			index := NewIndex(alternatives(gone), mirrors(prodMirror(required)))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{mirrorNginx, ecrNginx}))
		})

		It("keeps its candidate first for a container with imagePullPolicy Always", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(prodMirror(required)))
			Expect(references(index.Candidates(pullAlways(request(nginx)), options))).
				To(Equal([]string{mirrorNginx, ecrNginx, gcrNginx}))
		})

		It("puts its candidate ahead of an Always mirror, both in the first band sorted by name", func() {
			index := NewIndex(nil, mirrors(otherMirror("archive", always), prodMirror(required)))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{archiveNginx, mirrorNginx}))
		})

		It("keeps the original for an image matching its excludeImages", func() {
			m := prodMirror(required)
			m.Spec.ExcludeImages = []string{"docker.io/library/**"}
			result := NewIndex(nil, mirrors(m)).Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{dockerNginx}))
			Expect(result.Required).To(BeNil())
		})

		It("keeps its policy and stays the required candidate when its copy is reported failed", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(failedCopies(prodMirror(required), dockerNginx)))
			result := index.Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{ecrNginx, gcrNginx, mirrorNginx}))
			Expect(candidate(result, mirrorNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyRequired))
			Expect(result.Required.Reference).To(Equal(mirrorNginx))
		})

		It("keeps its candidate to place when an Always mirror with the same destination deduplicates it away", func() {
			// Sorted by name, the Always mirror comes first and keeps the shared reference.
			shared := prodMirror(always)
			shared.Name = "a-shared"
			result := NewIndex(nil, mirrors(shared, prodMirror(required))).Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{mirrorNginx}))
			Expect(result.Required).NotTo(BeNil())
			Expect(result.Required.Reference).To(Equal(mirrorNginx))
			Expect(*result.Required.Resource).To(Equal(Resource{Kind: KindImageMirror, Name: prodMirrorName}))
			Expect(result.Required.Policy).To(Equal(kuikv1alpha1.RewritePolicyRequired))
		})

		It("reports no required candidate under the other policies", func() {
			for _, policy := range []string{onFailure, always} {
				result := NewIndex(nil, mirrors(prodMirror(policy))).Candidates(request(nginx), options)
				Expect(result.Required).To(BeNil(), "under %s", policy)
			}
		})
	})

	Context("for a container with imagePullPolicy Always", func() {
		It("moves an Always ImageMirror candidate to the OnFailure mirror band", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(prodMirror(always)))
			Expect(references(index.Candidates(pullAlways(request(nginx)), options))).
				To(Equal([]string{dockerNginx, ecrNginx, gcrNginx, mirrorNginx}))
		})

		It("leaves an Always ImageAlternative in its band", func() {
			index := NewIndex(alternatives(library(always)), nil)
			Expect(references(index.Candidates(pullAlways(request(nginx)), options))).
				To(Equal([]string{ecrNginx, gcrNginx, dockerNginx}))
		})

		It("keeps an Always ImageMirror in its band when demoteMirrorWithPullPolicyAlways is false", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(prodMirror(always)))
			opts := options
			opts.DemoteMirrorWithPullPolicyAlways = false
			Expect(references(index.Candidates(pullAlways(request(nginx)), opts))).
				To(Equal([]string{mirrorNginx, dockerNginx, ecrNginx, gcrNginx}))
		})
	})

	Context("known failures", func() {
		It("moves the original to the end of the list when a monitor reports its reference unavailable", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(prodMirror(onFailure)), monitor(dockerNginx))
			Expect(references(index.Candidates(request(dockerNginx), options))).
				To(Equal([]string{ecrNginx, gcrNginx, mirrorNginx, dockerNginx}))
		})

		It("moves the original to the end of the list when a monitor whose podSelector does not select the pod reports it unavailable", func() {
			m := monitor(dockerNginx)
			m.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "batch"}}
			index := NewIndex(alternatives(library(onFailure)), nil, m)
			Expect(references(index.Candidates(request(dockerNginx), options))).To(Equal([]string{ecrNginx, gcrNginx, dockerNginx}))
		})

		It("matches a short pod image against the canonical reference a status lists", func() {
			index := NewIndex(alternatives(library(onFailure)), nil, monitor("docker.io/library/nginx:latest"))
			Expect(references(index.Candidates(request("nginx"), options))).To(Equal([]string{
				"public.ecr.aws/docker/library/nginx:latest",
				"mirror.gcr.io/library/nginx:latest",
				"docker.io/library/nginx:latest",
			}))
		})

		It("matches a status ref written in short form against the pod image", func() {
			index := NewIndex(alternatives(library(onFailure)), nil, monitor(nginx))
			Expect(references(index.Candidates(request(dockerNginx), options))).To(Equal([]string{ecrNginx, gcrNginx, dockerNginx}))
		})

		It("reports each demoted candidate with the resource whose status lists it, the first monitor by name", func() {
			zeta := monitor(dockerNginx)
			zeta.Name = "zeta"
			alpha := monitor(dockerNginx)
			alpha.Name = "alpha"
			index := NewIndex(alternatives(library(onFailure)), mirrors(failedCopies(prodMirror(always), dockerNginx)), zeta, alpha)
			// Matched by field name: the test commit builds before Demotion exists.
			Expect(index.Candidates(request(nginx), options)).To(HaveField("Demoted", HaveExactElements(
				And(HaveField("Candidate", mirrorNginx), HaveField("ReportedBy", Resource{Kind: KindImageMirror, Name: prodMirrorName})),
				And(HaveField("Candidate", dockerNginx), HaveField("ReportedBy", Resource{Kind: "ImageMonitor", Name: "alpha"})),
			)))
		})

		It("demotes the original a monitor reports even when an Always alternative entry produces the same reference", func() {
			// The other docker.io entry produces the original's reference, with the same config:
			// deduplication keeps it at the head of the Always band, in place of the original.
			cr := alternative("library", always, group(dockerLibrary), group(dockerLibrary), group(ecrLibrary))
			index := NewIndex(alternatives(cr), nil, monitor(dockerNginx))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{ecrNginx, dockerNginx}))
		})

		It("keeps the candidate of a mirror in place when another mirror with the same destination reports the copy failed", func() {
			first := prodMirror(always)
			first.Name = "team-a"
			second := prodMirror(always)
			second.Name = "team-b"
			index := NewIndex(nil, mirrors(first, failedCopies(second, dockerNginx)))
			result := index.Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{mirrorNginx, dockerNginx}))
			// Matched by field name: the test commit builds before Demotion exists.
			Expect(result).To(HaveField("Demoted", BeEmpty()))
		})

		It("keeps the candidate of an ImageMirror in place when the copy it reports failed is a resync of a tag it lists in driftedImages", func() {
			m := failedCopies(prodMirror(always), dockerNginx)
			m.Status.DriftedImages = []kuikv1alpha1.MirrorDriftedImage{{Ref: dockerNginx, UpstreamDigest: "sha256:new", CopiedDigest: "sha256:old"}}
			index := NewIndex(nil, mirrors(m))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{mirrorNginx, dockerNginx}))
		})

		It("records a demoted Always mirror as OnFailure", func() {
			result := NewIndex(nil, mirrors(failedCopies(prodMirror(always), dockerNginx))).Candidates(request(nginx), options)
			Expect(candidate(result, mirrorNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyOnFailure))
		})

		It("moves the candidate of an Always ImageMirror behind the original when that mirror reports the copy of the origin failed", func() {
			index := NewIndex(nil, mirrors(failedCopies(prodMirror(always), dockerNginx)))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, mirrorNginx}))
		})

		It("leaves the candidate of another Always ImageMirror of the same origin in place", func() {
			archive := otherMirror("archive", always)
			index := NewIndex(nil, mirrors(failedCopies(archive, dockerNginx), prodMirror(always)))
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{mirrorNginx, dockerNginx, archiveNginx}))
		})

		It("keeps the relative order of the demoted candidates and of the others", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(failedCopies(prodMirror(always), dockerNginx)),
				monitor(dockerNginx))
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{ecrNginx, gcrNginx, mirrorNginx, dockerNginx}))
		})

		It("places a known failure after an original demoted by an unavailable entry", func() {
			cr := alternative("library", onFailure, unavailable(group(dockerLibrary)), group(ecrLibrary), group(gcrLibrary))
			index := NewIndex(alternatives(cr), mirrors(failedCopies(prodMirror(always), dockerNginx)))
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{ecrNginx, gcrNginx, dockerNginx, mirrorNginx}))
		})

		It("does not demote an alternative candidate whose reference a monitor reports unavailable as an origin", func() {
			// The monitor reports both references, each the origin of some pod: only the
			// original of this pod moves.
			cr := alternative("acme", onFailure, repository("quay.io/acme/foo"), repository("docker.io/acme/foo"))
			index := NewIndex(alternatives(cr), nil, monitor("quay.io/acme/foo:v1", "docker.io/acme/foo:v1"))
			Expect(references(index.Candidates(request("quay.io/acme/foo:v1"), options))).
				To(Equal([]string{"docker.io/acme/foo:v1", "quay.io/acme/foo:v1"}))
		})

		It("moves an alternative candidate to the end of the list when a monitor reports it unavailable via its ImageAlternative", func() {
			index := NewIndex(alternatives(library(onFailure)), nil, unavailableAlternative(monitor(), ecrNginx, dockerNginx, libraryName))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, gcrNginx, ecrNginx}))
		})

		It("leaves an alternative candidate in place when the monitor reports the same reference via another ImageAlternative", func() {
			// acme offers the ecr reference with its own credential, so both candidates are kept.
			authenticated := group(ecrLibrary)
			authenticated.Auth = secretAuth("ecr-creds")
			acme := alternative("acme", onFailure, group(dockerLibrary), authenticated)
			index := NewIndex(alternatives(library(onFailure), acme), nil, unavailableAlternative(monitor(), ecrNginx, dockerNginx, libraryName))
			result := index.Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{dockerNginx, ecrNginx, gcrNginx, ecrNginx}))
			Expect(result.Candidates[1].Resource).To(Equal(&Resource{Kind: KindImageAlternative, Name: "acme"}))
			Expect(result.Candidates[3].Resource).To(Equal(&Resource{Kind: KindImageAlternative, Name: libraryName}))
		})

		It("demotes an alternative whatever origin the monitor reported it for", func() {
			// The monitor met the ecr reference as an alternative of a pod running the gcr one.
			index := NewIndex(alternatives(library(onFailure)), nil, unavailableAlternative(monitor(), ecrNginx, gcrNginx, libraryName))
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, gcrNginx, ecrNginx}))
		})

		It("matches an alternative reference a status writes in short form", func() {
			cr := alternative("acme", onFailure, repository("quay.io/acme/foo"), repository("docker.io/library/foo"), repository("ghcr.io/acme/foo"))
			index := NewIndex(alternatives(cr), nil, unavailableAlternative(monitor(), "foo:v1", "quay.io/acme/foo:v1", "acme"))
			Expect(references(index.Candidates(request("quay.io/acme/foo:v1"), options))).
				To(Equal([]string{"quay.io/acme/foo:v1", "ghcr.io/acme/foo:v1", "docker.io/library/foo:v1"}))
		})

		It("demotes an alternative rewritten through a bare docker.io group that a status writes in short form", func() {
			// The docker.io group carries no library segment: the rewrite of ghcr.io/acme/nginx
			// gets it, while a status written before the library segment was added lists
			// docker.io/nginx.
			cr := alternative("acme", onFailure, group("ghcr.io/acme"), group("docker.io"), group("quay.io/acme"))
			index := NewIndex(alternatives(cr), nil, unavailableAlternative(monitor(), "docker.io/nginx:1", "ghcr.io/acme/nginx:1", "acme"))
			Expect(references(index.Candidates(request("ghcr.io/acme/nginx:1"), options))).
				To(Equal([]string{"ghcr.io/acme/nginx:1", "quay.io/acme/nginx:1", "docker.io/library/nginx:1"}))
		})

		It("reports a demoted alternative with the monitor that lists it, the first by name", func() {
			// audit sorts first but lists the reference via another ImageAlternative.
			audit := unavailableAlternative(monitor(), ecrNginx, dockerNginx, "acme")
			audit.Name = "audit"
			web := unavailableAlternative(monitor(), ecrNginx, dockerNginx, libraryName)
			billing := unavailableAlternative(monitor(), ecrNginx, dockerNginx, libraryName)
			billing.Name = "billing"
			index := NewIndex(alternatives(library(onFailure)), nil, web, audit, billing)
			Expect(index.Candidates(request(nginx), options).Demoted).To(Equal([]Demotion{
				{Candidate: ecrNginx, ReportedBy: Resource{Kind: KindImageMonitor, Name: "billing"}},
			}))
		})

		It("records a demoted Always alternative as OnFailure", func() {
			index := NewIndex(alternatives(library(always)), nil, unavailableAlternative(monitor(), ecrNginx, dockerNginx, libraryName))
			Expect(candidate(index.Candidates(request(nginx), options), ecrNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyOnFailure))
		})

		It("leaves the order unchanged when nothing is known to fail", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(failedCopies(prodMirror(always), "docker.io/library/redis:8")),
				monitor("docker.io/library/nginx:1.26"))
			Expect(references(index.Candidates(request(nginx), options))).
				To(Equal([]string{mirrorNginx, dockerNginx, ecrNginx, gcrNginx}))
		})

		It("leaves the order unchanged when demoteKnownFailures is false", func() {
			index := NewIndex(alternatives(library(onFailure)), mirrors(failedCopies(prodMirror(always), dockerNginx)),
				monitor(dockerNginx))
			declared := []string{mirrorNginx, dockerNginx, ecrNginx, gcrNginx}
			Expect(references(index.Candidates(request(nginx), options))).NotTo(Equal(declared))
			opts := options
			opts.DemoteKnownFailures = false
			Expect(references(index.Candidates(request(nginx), opts))).To(Equal(declared))
		})
	})

	Context("the config each candidate is probed with", func() {
		It("carries the auth and insecure of the alternative entry that produced it", func() {
			entry := group(ecrLibrary)
			entry.Auth = secretAuth("ecr-creds")
			entry.Insecure = true
			index := NewIndex(alternatives(alternative("library", onFailure, group(dockerLibrary), entry)), nil)
			Expect(candidate(index.Candidates(request(nginx), options), ecrNginx).Config).
				To(Equal(Config{Auth: secretAuth("ecr-creds"), Insecure: true}))
		})

		It("carries destination.pull and destination.insecure for a mirror candidate", func() {
			m := prodMirror(onFailure)
			m.Spec.Destination.Pull = &kuikv1alpha1.DestinationCredentials{Auth: *secretAuth("mirror-read")}
			m.Spec.Destination.Insecure = true
			index := NewIndex(nil, mirrors(m))
			Expect(candidate(index.Candidates(request(nginx), options), mirrorNginx).Config).
				To(Equal(Config{Auth: secretAuth("mirror-read"), Insecure: true}))
		})

		// The kubelet pulls the original with no entry credential: the pod keeps no record, so
		// nothing is injected for it.
		It("carries no entry auth for the original", func() {
			entry := group(dockerLibrary)
			entry.Auth = secretAuth("dockerhub-creds")
			index := NewIndex(alternatives(alternative("library", onFailure, entry, group(ecrLibrary))), nil)
			Expect(candidate(index.Candidates(request(nginx), options), dockerNginx).Config.Auth).To(BeNil())
		})

		Context("the original's transport", func() {
			// original is the config of the original candidate of nginx under crs.
			original := func(crs ...kuikv1alpha1.ImageAlternative) Config {
				GinkgoHelper()
				return candidate(NewIndex(crs, nil).Candidates(request(nginx), options), dockerNginx).Config
			}

			It("carries the insecure of the most specific entry the original matches, never its auth", func() {
				entry := insecure(group(dockerLibrary))
				entry.Auth = secretAuth("dockerhub-creds")
				Expect(original(alternative(libraryName, onFailure, entry, group(ecrLibrary)))).
					To(Equal(Config{Insecure: true}))
			})

			It("carries insecure when any ImageAlternative's most specific entry matching the original declares it", func() {
				secure := alternative("a", onFailure, group(dockerLibrary), group(ecrLibrary))
				declaring := alternative("b", onFailure, insecure(group(dockerLibrary)), group(gcrLibrary))
				Expect(original(secure, declaring).Insecure).To(BeTrue())
				Expect(original(declaring, secure).Insecure).To(BeTrue())
			})

			It("takes no insecure from a less specific entry of an ImageAlternative whose most specific match is secure", func() {
				cr := alternative(libraryName, onFailure, insecure(group(dockerIO)), group(dockerLibrary), group(ecrLibrary))
				Expect(original(cr).Insecure).To(BeFalse())
				By("taking it from that entry for an image it is the most specific match of")
				result := NewIndex(alternatives(cr), nil).Candidates(request("docker.io/acme/app:v1"), options)
				Expect(candidate(result, "docker.io/acme/app:v1").Config.Insecure).To(BeTrue())
			})

			It("takes no insecure from an ImageAlternative whose selectors leave the pod out", func() {
				cr := alternative(libraryName, onFailure, insecure(group(dockerLibrary)), group(ecrLibrary))
				cr.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{podLabel: "api"}}
				Expect(original(cr).Insecure).To(BeFalse())
				By("taking it once the selectors apply to the pod")
				cr.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{podLabel: podLabelValue}}
				Expect(original(cr).Insecure).To(BeTrue())
			})

			It("takes no insecure from a matching entry marked unavailable", func() {
				Expect(original(alternative(libraryName, onFailure, unavailable(insecure(group(dockerLibrary))), group(ecrLibrary))).
					Insecure).To(BeFalse())
				By("taking it from the same entry once it is no longer marked unavailable")
				Expect(original(alternative(libraryName, onFailure, insecure(group(dockerLibrary)), group(ecrLibrary))).
					Insecure).To(BeTrue())
			})
		})
	})

	Context("deduplication", func() {
		It("keeps the first occurrence of a reference offered twice with the same config", func() {
			a := alternative("a", onFailure, group(dockerLibrary), group(ecrLibrary))
			b := alternative("b", onFailure, group(dockerLibrary), group(ecrLibrary))
			result := NewIndex(alternatives(b, a), nil).Candidates(request(nginx), options)
			Expect(references(result)).To(Equal([]string{dockerNginx, ecrNginx}))
			Expect(candidate(result, ecrNginx).Resource).To(Equal(&Resource{Kind: KindImageAlternative, Name: "a"}))
		})

		It("offers once an image one resource rewrites through the bare docker.io group and another names in full", func() {
			hub := alternative("hub", onFailure, group("mirror.gcr.io"), group(dockerIO))
			nginxOnly := alternative("nginx", onFailure, repository("mirror.gcr.io/nginx"), repository("docker.io/library/nginx"))
			index := NewIndex(alternatives(hub, nginxOnly), nil)
			Expect(references(index.Candidates(request("mirror.gcr.io/nginx:1.27"), options))).
				To(Equal([]string{"mirror.gcr.io/nginx:1.27", dockerNginx}))
		})

		It("keeps both occurrences of a reference offered with different configs", func() {
			authenticated := group(ecrLibrary)
			authenticated.Auth = secretAuth("ecr-creds")
			a := alternative("a", onFailure, group(dockerLibrary), group(ecrLibrary))
			b := alternative("b", onFailure, group(dockerLibrary), authenticated)
			index := NewIndex(alternatives(a, b), nil)
			Expect(references(index.Candidates(request(nginx), options))).To(Equal([]string{dockerNginx, ecrNginx, ecrNginx}))
		})
	})

	Context("attribution", func() {
		It("attributes each candidate to the resource that offered it and to the policy of its band", func() {
			result := NewIndex(alternatives(library(always)), mirrors(prodMirror(onFailure))).Candidates(request(nginx), options)
			Expect(candidate(result, ecrNginx).Resource).To(Equal(&Resource{Kind: KindImageAlternative, Name: "library"}))
			Expect(candidate(result, ecrNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyAlways))
			Expect(candidate(result, mirrorNginx).Resource).To(Equal(&Resource{Kind: KindImageMirror, Name: prodMirrorName}))
			Expect(candidate(result, mirrorNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyOnFailure))
			Expect(candidate(result, dockerNginx).Resource).To(BeNil())
		})

		It("attributes a demoted Always ImageMirror candidate the OnFailure policy", func() {
			result := NewIndex(nil, mirrors(prodMirror(always))).Candidates(pullAlways(request(nginx)), options)
			Expect(candidate(result, mirrorNginx).Policy).To(Equal(kuikv1alpha1.RewritePolicyOnFailure))
		})

		It("lists every resource that offered a candidate", func() {
			archive := prodMirror(string(kuikv1alpha1.RewritePolicyNone))
			archive.Name = "archive"
			index := NewIndex(alternatives(library(onFailure)), mirrors(prodMirror(onFailure), archive))
			Expect(index.Candidates(request(nginx), options).Offering).To(ConsistOf(
				Resource{Kind: KindImageAlternative, Name: "library"},
				Resource{Kind: KindImageMirror, Name: prodMirrorName},
			))
		})
	})
})

// Fixtures of the ordering table: the rewrite policies and the candidates, named as the
// spec's table names them.
const (
	always    = "Always"
	onFailure = "OnFailure"
	required  = "Required"
	dockerIO  = "docker.io"
	ecr       = "ecr"
	gcr       = "gcr"
	mirror    = "M"
)

// The repository groups of walkthrough 01, the image every spec routes by default, and the
// references it is routed to.
const (
	dockerLibrary = "docker.io/library"
	ecrLibrary    = "public.ecr.aws/docker/library"
	gcrLibrary    = "mirror.gcr.io/library"

	nginx       = "nginx:1.27"
	dockerNginx = "docker.io/library/nginx:1.27"
	ecrNginx    = "public.ecr.aws/docker/library/nginx:1.27"
	gcrNginx    = "mirror.gcr.io/library/nginx:1.27"
	mirrorNginx = "registry.tld/mirror/docker.io/library/nginx:1.27_cluster-a"
	// archiveNginx is the reference otherMirror("archive", ...) serves nginx at.
	archiveNginx = "registry.tld/archive/docker.io/library/nginx:1.27_cluster-a"

	prodMirrorName = "prod-mirror"
	// libraryName names the ImageAlternative library builds.
	libraryName = "library"
)

// options are the global config settings every spec uses, the defaults of the spec.
var options = Options{ClusterID: "cluster-a", DemoteMirrorWithPullPolicyAlways: true, DemoteKnownFailures: true}

// tableReferences maps the names of the ordering table to their references.
func tableReferences(names []string) []string {
	byName := map[string]string{dockerIO: dockerNginx, ecr: ecrNginx, gcr: gcrNginx, mirror: mirrorNginx}
	refs := make([]string, 0, len(names))
	for _, n := range names {
		refs = append(refs, byName[n])
	}
	return refs
}

// The label request gives its pod.
const (
	podLabel      = "app"
	podLabelValue = "web"
)

// request is a container of image with imagePullPolicy IfNotPresent, in a labelled pod and
// namespace.
func request(image string) Request {
	GinkgoHelper()
	ref, err := imagepath.Parse(image)
	Expect(err).NotTo(HaveOccurred())
	return Request{
		Image:           ref,
		PullPolicy:      corev1.PullIfNotPresent,
		PodLabels:       map[string]string{podLabel: podLabelValue},
		NamespaceLabels: map[string]string{"team": "a"},
	}
}

// pullAlways sets imagePullPolicy Always on req.
func pullAlways(req Request) Request {
	req.PullPolicy = corev1.PullAlways
	return req
}

// library is walkthrough 01's ImageAlternative under policy: ecr, gcr, then docker.io.
func library(policy string) kuikv1alpha1.ImageAlternative {
	return alternative(libraryName, policy, group(ecrLibrary), group(gcrLibrary), group(dockerLibrary))
}

func alternative(name, policy string, entries ...kuikv1alpha1.Alternative) kuikv1alpha1.ImageAlternative {
	return kuikv1alpha1.ImageAlternative{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: kuikv1alpha1.ImageAlternativeSpec{
			RewritePolicy: kuikv1alpha1.RewritePolicy(policy),
			Alternatives:  entries,
		},
	}
}

// prodMirror is an ImageMirror under policy with destination registry.tld/mirror/.
func prodMirror(policy string) kuikv1alpha1.ImageMirror {
	return kuikv1alpha1.ImageMirror{
		ObjectMeta: metav1.ObjectMeta{Name: prodMirrorName},
		Spec: kuikv1alpha1.ImageMirrorSpec{
			RewritePolicy: kuikv1alpha1.RewritePolicy(policy),
			Destination:   kuikv1alpha1.MirrorDestination{Path: "registry.tld/mirror/"},
		},
	}
}

// otherMirror is an ImageMirror named name under policy with destination
// registry.tld/<name>/.
func otherMirror(name, policy string) kuikv1alpha1.ImageMirror {
	m := prodMirror(policy)
	m.Name = name
	m.Spec.Destination.Path = "registry.tld/" + name + "/"
	return m
}

// failedCopies makes m report the copies of origins failed in status.failedImageCopies.
func failedCopies(m kuikv1alpha1.ImageMirror, origins ...string) kuikv1alpha1.ImageMirror {
	for _, o := range origins {
		m.Status.FailedImageCopies = append(m.Status.FailedImageCopies,
			kuikv1alpha1.FailedImageCopy{Ref: o, Reason: kuikv1alpha1.CopySourceUnreachable})
	}
	return m
}

// monitor is an ImageMonitor reporting refs in status.unavailableImages.
func monitor(refs ...string) kuikv1alpha1.ImageMonitor {
	m := kuikv1alpha1.ImageMonitor{ObjectMeta: metav1.ObjectMeta{Name: "web"}}
	for _, r := range refs {
		m.Status.UnavailableImages = append(m.Status.UnavailableImages,
			kuikv1alpha1.UnavailableImage{Ref: r, Reason: kuikv1alpha1.CheckManifestNotFound})
	}
	return m
}

// unavailableAlternative makes m report ref, an alternative of derivedFrom offered by the
// ImageAlternative named alternative, in status.unavailableAlternatives.
func unavailableAlternative(m kuikv1alpha1.ImageMonitor, ref, derivedFrom, alternative string) kuikv1alpha1.ImageMonitor {
	m.Status.UnavailableAlternatives = append(m.Status.UnavailableAlternatives, kuikv1alpha1.UnavailableAlternative{
		Ref:         ref,
		DerivedFrom: derivedFrom,
		Via:         KindImageAlternative + "/" + alternative,
		Reason:      kuikv1alpha1.CheckManifestNotFound,
	})
	return m
}

func alternatives(crs ...kuikv1alpha1.ImageAlternative) []kuikv1alpha1.ImageAlternative { return crs }

func mirrors(crs ...kuikv1alpha1.ImageMirror) []kuikv1alpha1.ImageMirror { return crs }

func repository(path string) kuikv1alpha1.Alternative {
	return kuikv1alpha1.Alternative{Repository: path}
}

func group(path string) kuikv1alpha1.Alternative {
	return kuikv1alpha1.Alternative{RepositoryGroup: path}
}

func unavailable(entry kuikv1alpha1.Alternative) kuikv1alpha1.Alternative {
	entry.Unavailable = true
	return entry
}

func insecure(entry kuikv1alpha1.Alternative) kuikv1alpha1.Alternative {
	entry.Insecure = true
	return entry
}

func secretAuth(name string) *kuikv1alpha1.Auth {
	return &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{Name: name}}
}

// references lists the references of a candidate list, in order.
func references(result Result) []string {
	refs := make([]string, 0, len(result.Candidates))
	for _, c := range result.Candidates {
		refs = append(refs, c.Reference)
	}
	return refs
}

// candidate returns the first candidate of result with reference ref.
func candidate(result Result, ref string) Candidate {
	GinkgoHelper()
	for _, c := range result.Candidates {
		if c.Reference == ref {
			return c
		}
	}
	Fail("no candidate " + ref)
	return Candidate{}
}
