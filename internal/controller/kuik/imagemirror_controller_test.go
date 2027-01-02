package kuik

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/auth"
	"github.com/enix/kube-image-keeper/internal/config"
	"github.com/enix/kube-image-keeper/internal/imagepath"
	kuikregistry "github.com/enix/kube-image-keeper/internal/registry"
	"github.com/enix/kube-image-keeper/internal/registry/pacing"
	"github.com/enix/kube-image-keeper/internal/registry/registrytest"
	"github.com/enix/kube-image-keeper/internal/routing"
	"github.com/enix/kube-image-keeper/internal/routing/podrecord"
	"github.com/enix/kube-image-keeper/internal/status/condition"
	"github.com/enix/kube-image-keeper/internal/status/imagemetrics"
)

var _ = Describe("ImageMirror Controller", func() {
	var h *mirrorHarness
	BeforeEach(func() {
		h = newMirrorHarness()
	})

	withCredentials := func(manage, pull string) func(*kuikv1alpha1.ImageMirror) {
		return func(im *kuikv1alpha1.ImageMirror) {
			im.Spec.Destination.Manage = secretAuth(manage)
			im.Spec.Destination.Pull = secretAuth(pull)
		}
	}
	notReadyGauge := func(reason string) (float64, bool) {
		return gauge(h.metrics, "kuik_resource_not_ready", map[string]string{
			labelKind: routing.KindImageMirror, labelName: h.name, "reason": reason,
		})
	}

	Describe("Ready", func() {
		It("sets Ready True with reason IsReady for a mirror whose manage and pull secretRefs resolve", func() {
			manage, pull := unique("manage"), unique("pull")
			createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
			createSecret(installNamespace, pull, corev1.SecretTypeDockerConfigJson)
			h.mirror(withCredentials(manage, pull))
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
		})

		It("sets Ready False with reason SecretNotFound for a manage secretRef naming an absent Secret", func() {
			pull := unique("pull")
			createSecret(installNamespace, pull, corev1.SecretTypeDockerConfigJson)
			h.mirror(withCredentials(unique("missing"), pull))
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonSecretNotFound))
		})

		It("sets Ready False with reason SecretMalformed for a pull secretRef naming a Secret that is not a dockerconfigjson", func() {
			manage, pull := unique("manage"), unique("opaque")
			createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
			createSecret(installNamespace, pull, corev1.SecretTypeOpaque)
			h.mirror(withCredentials(manage, pull))
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonSecretMalformed))
		})

		It("sets Ready False with reason InvalidConfig for a selector that does not parse", func() {
			h.mirror(func(im *kuikv1alpha1.ImageMirror) {
				im.Spec.PodSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: appContainer, Operator: "Bogus", Values: []string{"web"}},
				}}
			})
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonInvalidConfig))
		})

		It("sets Ready False with reason RegistryDeleteUnsupported once the destination refuses a tag deletion, and stops deleting there", func() {
			h.mirror(withRetention(0))
			h.orphan("old", "v1_"+mirrorClusterID)
			h.orphan("older", "v1_"+mirrorClusterID)
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
			h.reconcile()

			h.pass()
			h.reconcile()
			ready := h.condition(kuikv1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			Expect(h.destination.Requests(http.MethodDelete, "/manifests/")).To(HaveLen(1))
		})

		It("emits ResourceNotReady on the mirror and exports kuik_resource_not_ready while Ready is False", func() {
			h.mirror(withCredentials(unique("missing"), unique("missing")))
			h.reconcile()
			events := h.recorder.withReason(condition.EventResourceNotReady)
			Expect(events).To(HaveLen(1))
			Expect(events[0].regarding.(*kuikv1alpha1.ImageMirror).Name).To(Equal(h.name))
			v, ok := notReadyGauge(kuikv1alpha1.ReasonSecretNotFound)
			Expect(ok).To(BeTrue())
			Expect(v).To(Equal(1.0))
		})

		It("sets Ready back to IsReady, emits ResourceReady and removes kuik_resource_not_ready once the cause is fixed", func() {
			manage, pull := unique("manage"), unique("pull")
			createSecret(installNamespace, pull, corev1.SecretTypeDockerConfigJson)
			h.mirror(withCredentials(manage, pull))
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

			createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
			h.reconcile()
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			Expect(h.recorder.withReason(condition.EventResourceReady)).To(HaveLen(1))
			_, ok := notReadyGauge(kuikv1alpha1.ReasonSecretNotFound)
			Expect(ok).To(BeFalse())
		})
		Context("with a destination credential that cannot be read", func() {
			var src *registrytest.Registry
			BeforeEach(func() {
				src = h.source()
				src.Push("acme/app:v1", registrytest.Image())
				src.Reset()
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			})

			It("keeps copying while only the pull secretRef cannot be read", func() {
				manage := unique("manage")
				createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
				h.mirror(withCredentials(manage, unique("missing")))
				h.reconcile()
				h.window()

				Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
			})

			It("copies nothing while the manage secretRef cannot be read", func() {
				pull := unique("pull")
				createSecret(installNamespace, pull, corev1.SecretTypeDockerConfigJson)
				h.mirror(withCredentials(unique("missing"), pull))
				h.reconcile()
				h.window()

				Consistently(func() []registrytest.Request { return src.Requests("", "/manifests/") }).Should(BeEmpty())
				Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
			})
		})

		It("leaves Ready True when the copy of one image fails", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(func() []kuikv1alpha1.FailedImageCopy {
				h.reconcile()
				return h.status().FailedImageCopies
			}).Should(HaveLen(1))
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		})
	})

	Describe("the desired state", func() {
		It("copies the images of the live pods its podSelector and namespaceSelector select, and only those", func() {
			src := h.source()
			for _, repository := range []string{"acme/app", "acme/other", "acme/done"} {
				src.Push(repository+":v1", registrytest.Image())
			}
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			unselected := unique("ns")
			createNamespace(unselected, nil)
			createPod(unselected, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/other:v1"})
			done := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/done:v1"})
			setPhase(done, corev1.PodSucceeded)
			h.mirror()

			for range 3 {
				h.reconcile()
				h.window()
			}
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Consistently(h.copied(destinationTag(src, "acme/other"))).ShouldNot(Succeed())
			Expect(h.copied(destinationTag(src, "acme/done"))()).NotTo(Succeed())
		})

		It("lets a reference go once its pods are Succeeded or Failed, starting its retention", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror()
			h.copyAll(1)

			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(ConsistOf(And(
				HaveField("Ref", h.destination.Host()+"/"+destinationTag(src, "acme/job")),
				HaveField("Origin", src.Host()+"/acme/job:v1"),
				HaveField("UnusedSince.Time", BeTemporally("~", h.clock.Now(), time.Second)),
			)))
		})

		It("never copies the images of static pods", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			src.Push("acme/static:v1", registrytest.Image())
			ns := h.namespace()
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			staticPod(ns, src.Host()+"/acme/static:v1")
			h.mirror()

			for range 2 {
				h.reconcile()
				h.window()
			}
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Consistently(h.copied(destinationTag(src, "acme/static"))).ShouldNot(Succeed())
		})
		It("keeps the origin of a rewritten pod out of pendingDeletion while the pod runs the mirror copy", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			ns := h.namespace()
			first := createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.copyAll(1)

			// The next pod is routed to the copy, and the first one goes.
			mirrored := h.destination.Host() + "/" + destinationTag(src, "acme/app")
			createPod(ns, unique("pod"), container{name: appContainer, image: mirrored, rewrite: &podrecord.Rewrite{
				By: routing.KindImageMirror + "/" + h.name, Origin: src.Host() + "/acme/app:v1", RewrittenTo: mirrored,
				Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
			}})
			Expect(k8sClient.Delete(ctx, first)).To(Succeed())
			h.reconcile()
			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
		})
	})

	Describe("copying", func() {
		It("copies a reference on a copy window of its origin host", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()

			Consistently(h.copied(destinationTag(src, "acme/app"))).ShouldNot(Succeed())
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
		})

		It("counts as Idle on its host the copy window taken by a reference already copied", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Eventually(h.scheduler.InFlight).Should(BeZero())

			// No reconcile dropped the reference from its queue: the next window takes it again.
			src.Reset()
			h.window()
			Eventually(func() float64 { return h.copyWindows(src, "Idle") }).Should(Equal(1.0))
			Expect(h.copyWindows(src, "Copied")).To(Equal(1.0))
			Expect(src.Requests("", "/manifests/")).To(BeEmpty())
		})

		It("counts as Idle on its host the copy window taken by a reference of a mirror deleted since its queue was set", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			src.Reset()

			// The finalizer holds the mirror, and no reconcile dropped its queue yet.
			Expect(k8sClient.Delete(ctx, &kuikv1alpha1.ImageMirror{ObjectMeta: metav1.ObjectMeta{Name: h.name}})).To(Succeed())
			h.window()
			Eventually(func() float64 { return h.copyWindows(src, "Idle") }).Should(Equal(1.0))
			Expect(h.copyWindows(src, "Copied")).To(BeZero())
			Expect(src.Requests("", "/manifests/")).To(BeEmpty())
		})

		It("writes to a destination that requires its manage credential", func() {
			h.destination = h.source(registrytest.WithBasicAuth("writer", "s3cr3t"))
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(func(im *kuikv1alpha1.ImageMirror) {
				im.Spec.Destination.Manage = &kuikv1alpha1.DestinationCredentials{Auth: kuikv1alpha1.Auth{
					SecretRef: &kuikv1alpha1.SecretReference{Name: createCredentials(h.destination.Host(), "writer", "s3cr3t")},
				}}
			})
			h.reconcile()

			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
		})

		It("records the repository in status.repositories before the first push into it", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(func() []string { return h.status().Repositories }).Should(ContainElement(h.destinationRepository(src, "acme/app")))
			Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
		})

		It("pushes the origin-derived tag of a tagged reference, plus the anchor of a pinned one, and the anchor alone without a tag", func() {
			src := h.source()
			app := src.Push("acme/app:v1", registrytest.Image())
			tool := src.Push("acme/tool:v2", registrytest.Image())
			createPod(h.namespace(), unique("pod"),
				container{name: "tagged", image: src.Host() + "/acme/app:v1"},
				container{name: "pinned", image: src.Host() + "/acme/app:v1@" + app.String()},
				container{name: "digest", image: src.Host() + "/acme/tool@" + tool.String()},
			)
			h.mirror()
			// A window opening while the previous copy still runs is lost: each copy writes
			// its manifest before the next window.
			for copies := range 3 {
				h.reconcile()
				h.window()
				Eventually(func() int {
					return len(h.destination.Requests(http.MethodPut, "/manifests/"))
				}).Should(BeNumerically(">", copies))
			}

			anchor := func(d v1.Hash) string { return "sha256-" + d.Hex + "_" + mirrorClusterID }
			tags := func(repository string) func() []string {
				return func() []string {
					listed, _ := kuikregistry.NewClient().ListTags(ctx, kuikregistry.Endpoint{
						Reference: h.destinationRepository(src, repository), Insecure: true,
					})
					return listed
				}
			}
			Eventually(tags("acme/app")).Should(ConsistOf("v1_"+mirrorClusterID, anchor(app)))
			Eventually(tags("acme/tool")).Should(ConsistOf(anchor(tool)))
		})
		It("skips a reference whose repository is inventoried and which the destination holds", func() {
			src := h.source()
			image := registrytest.Image()
			src.Push("acme/app:v1", image)
			h.destination.Push(destinationTag(src, "acme/app"), image)
			src.Reset()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			im.Status.Repositories = []string{h.destinationRepository(src, "acme/app")}
			Expect(k8sClient.Status().Update(ctx, &im)).To(Succeed())

			h.reconcile()
			h.window()
			Consistently(func() []registrytest.Request { return src.Requests("", "/manifests/") }).Should(BeEmpty())
		})

		It("performs a re-copy before the initial copies still pending", func() {
			src := h.source()
			src.Push("acme/zzz:v1", registrytest.Image())
			src.Push("acme/aaa:v1", registrytest.Image())
			ns := h.namespace()
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/zzz:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/zzz"))).Should(Succeed())
			h.reconcile()

			h.deleteManifest(destinationTag(src, "acme/zzz"))
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/aaa:v1"})
			h.pass()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/zzz"))).Should(Succeed())
			Expect(h.copied(destinationTag(src, "acme/aaa"))()).NotTo(Succeed())
		})
		Context("with initial copies the queue already started on", func() {
			// reads counts the manifest requests reg received for acme/<repository>.
			reads := func(reg *registrytest.Registry, repository string) func() int {
				return func() int { return len(reg.Requests("", "/acme/"+repository+"/manifests/")) }
			}
			// failing waits until the copy of ref failed, reported in the status.
			failing := func(ref string) {
				GinkgoHelper()
				Eventually(func() []kuikv1alpha1.FailedImageCopy {
					h.reconcile()
					return h.status().FailedImageCopies
				}).Should(ContainElement(HaveField("Ref", ref)))
			}
			// startQueue copies src's acme/app:v1, then queues acme/aaa:v1 and acme/bbb:v1 from
			// pool, which lacks them so that they stay owed, and returns the namespace.
			startQueue := func(src, pool *registrytest.Registry) {
				GinkgoHelper()
				src.Push("acme/app:v1", registrytest.Image())
				ns := h.namespace()
				createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror()
				h.reconcile()
				h.window()
				Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
				h.reconcile()
				createPod(ns, unique("pod"),
					container{name: "aaa", image: pool.Host() + "/acme/aaa:v1"},
					container{name: "bbb", image: pool.Host() + "/acme/bbb:v1"},
				)
				h.reconcile()
			}

			It("performs a re-copy at the next copy window, ahead of the initial copies the queue already started on, and emits ImageRecopied", func() {
				src := h.source()
				startQueue(src, src)
				h.deleteManifest(destinationTag(src, "acme/app"))
				// The pass opens a window too: it starts the queue on aaa.
				h.pass()
				failing(src.Host() + "/acme/aaa:v1")
				aaa, bbb := reads(src, "aaa")(), reads(src, "bbb")()

				// Each window waits for the end of its copy: a window opened once the re-copy
				// landed would hand it to an initial copy.
				Eventually(func() error {
					h.window()
					h.settle()
					return h.copied(destinationTag(src, "acme/app"))()
				}).Should(Succeed())
				Expect(reads(src, "aaa")()).To(Equal(aaa))
				Expect(reads(src, "bbb")()).To(Equal(bbb))
				Eventually(func() []recordedEvent { return h.recorder.withReason("ImageRecopied") }).Should(HaveLen(1))
			})

			It("keeps the priority of a re-copy that falls back to an alternative, in the queue of that alternative's host", func() {
				origin, alternative := h.source(), h.source()
				alternative.Push("acme/app:v1", registrytest.Image())
				h.alternativeTo(appEntry(origin), appEntry(alternative))
				startQueue(origin, alternative)
				h.deleteManifest(destinationTag(origin, "acme/app"))
				// The origin stops serving, with a status the client does not retry. Closing it
				// would free its port for the next registry started on the machine.
				origin.Intercept(registrytest.Status("", "/", http.StatusNotImplemented, nil))
				h.pass()
				failing(alternative.Host() + "/acme/aaa:v1")

				// The origin fails to answer the re-copy, while the alternative's queue moves
				// on to bbb. The origin's queue goes once the re-copy left it.
				h.window()
				Eventually(func() bool {
					h.reconcile()
					return h.queued(origin)
				}).Should(BeFalse())
				failing(alternative.Host() + "/acme/bbb:v1")
				aaa, bbb := reads(alternative, "aaa")(), reads(alternative, "bbb")()

				// Each window waits for the end of its copy: a window opened once the re-copy
				// landed would hand it to an initial copy.
				Eventually(func() error {
					h.window()
					h.settle()
					return h.copied(destinationTag(origin, "acme/app"))()
				}).Should(Succeed())
				Expect(reads(alternative, "aaa")()).To(Equal(aaa))
				Expect(reads(alternative, "bbb")()).To(Equal(bbb))
			})

			It("gives no priority to writing back a tag of this cluster over a manifest still present", func() {
				src := h.source()
				startQueue(src, src)
				h.deleteTag(destinationTag(src, "acme/app"))
				h.pass()
				failing(src.Host() + "/acme/aaa:v1")
				bbb := reads(src, "bbb")()

				Eventually(func() int {
					h.window()
					return reads(src, "bbb")()
				}).Should(BeNumerically(">", bbb))
				Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
			})

			It("gives a re-copy no more priority once a lap over its sources on several hosts failed", func() {
				origin, lacking := h.source(), h.source()
				h.alternativeTo(appEntry(origin), appEntry(lacking))
				startQueue(origin, origin)
				h.deleteManifest(destinationTag(origin, "acme/app"))
				origin.Intercept(registrytest.Status("", "/acme/app/manifests/", http.StatusTooManyRequests, nil))
				h.pass()
				failing(origin.Host() + "/acme/aaa:v1")

				// The first lap: the origin refuses the re-copy, the alternative lacks it.
				h.fallBack(lacking)
				h.window()
				failing(origin.Host() + "/acme/app:v1")
				app := reads(origin, "app")()
				initial := func() int { return reads(origin, "aaa")() + reads(origin, "bbb")() }
				before := initial()

				h.window()
				Eventually(initial).Should(BeNumerically(">", before))
				Expect(reads(origin, "app")()).To(Equal(app))
			})
		})
		It("emits ImageCopied on the first copy of an image", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(func() []recordedEvent { return h.recorder.withReason("ImageCopied") }).Should(HaveLen(1))
			event := h.recorder.withReason("ImageCopied")[0]
			Expect(event.regarding.(*kuikv1alpha1.ImageMirror).Name).To(Equal(h.name))
			Expect(event.eventType).To(Equal(corev1.EventTypeNormal))
		})
	})

	Describe("choosing the source", func() {
		It("reads the origin first, before an ImageAlternative with rewritePolicy Always covering the image", func() {
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			alternative.Push("acme/app:v1", registrytest.Image())
			alternative.Reset()
			h.alwaysAlternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(alternative.Requests("", "/manifests/")).To(BeEmpty())
		})

		It("reads an origin the entry it matches declares insecure over plain HTTP, even when its host has a tls entry", func() {
			// The alternative holds nothing: only the origin can feed the copy.
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			h.withTLS(origin)
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("reads an origin over plain HTTP when the ImageAlternative declaring it insecure applies to one of the pods declaring it only", func() {
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			h.withTLS(origin)
			Expect(k8sClient.Create(ctx, &kuikv1alpha1.ImageAlternative{
				ObjectMeta: metav1.ObjectMeta{Name: unique("ia")},
				Spec: kuikv1alpha1.ImageAlternativeSpec{
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"transport": "http"}},
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: h.name}},
					Alternatives:      []kuikv1alpha1.Alternative{appEntry(origin), appEntry(alternative)},
				},
			})).To(Succeed())
			ns := h.namespace()
			// The pod the ImageAlternative leaves out comes first by name.
			for _, pod := range []struct {
				name   string
				labels map[string]string
			}{{"a-" + unique("pod"), nil}, {"b-" + unique("pod"), map[string]string{"transport": "http"}}} {
				Expect(k8sClient.Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: pod.name, Namespace: ns, Labels: pod.labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: appContainer, Image: origin.Host() + "/acme/app:v1"}}},
				})).To(Succeed())
			}
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("reads an origin declared insecure for one of the pods declaring it only with the pull secrets of that pod, never with those of the others", func() {
			const password, other = "s3cr3t", "other"
			origin, alternative := h.source(registrytest.WithBasicAuth(registryUser, password)), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			var otherSent atomic.Bool
			origin.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if _, sent, ok := r.BasicAuth(); ok && sent == other {
					otherSent.Store(true)
				}
				return false
			})
			h.withTLS(origin)
			selected := map[string]string{"credentials": "selected"}
			Expect(k8sClient.Create(ctx, &kuikv1alpha1.ImageAlternative{
				ObjectMeta: metav1.ObjectMeta{Name: unique("ia")},
				Spec: kuikv1alpha1.ImageAlternativeSpec{
					PodSelector:       &metav1.LabelSelector{MatchLabels: selected},
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: h.name}},
					Alternatives:      []kuikv1alpha1.Alternative{appEntry(origin), appEntry(alternative)},
				},
			})).To(Succeed())
			ns := h.namespace()
			// The pod the ImageAlternative leaves out comes first by name, with a pull secret of
			// its own.
			for _, pod := range []struct {
				name     string
				labels   map[string]string
				password string
			}{{"a-" + unique("pod"), nil, other}, {"b-" + unique("pod"), selected, password}} {
				Expect(k8sClient.Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: pod.name, Namespace: ns, Labels: pod.labels},
					Spec: corev1.PodSpec{
						Containers:       []corev1.Container{{Name: appContainer, Image: origin.Host() + "/acme/app:v1"}},
						ImagePullSecrets: []corev1.LocalObjectReference{{Name: pullSecret(ns, origin.Host(), pod.password)}},
					},
				})).To(Succeed())
			}
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(otherSent.Load()).To(BeFalse())
		})

		It("reads an origin it failed to read over HTTPS again, over plain HTTP, once the entry it matches is declared insecure", func() {
			// The alternative holds nothing: only the origin can feed the copy.
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			h.withTLS(origin)
			secure := appEntry(origin)
			secure.Insecure = false
			name := h.alternativeTo(secure, appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()
			h.fallBack(alternative)

			var ia kuikv1alpha1.ImageAlternative
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &ia)).To(Succeed())
			ia.Spec.Alternatives[0].Insecure = true
			Expect(k8sClient.Update(ctx, &ia)).To(Succeed())
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("reads an origin declared insecure with the pull secrets of the pod declaring it, never with the auth of the entry it matches", func() {
			const password = "s3cr3t"
			origin, alternative := h.source(registrytest.WithBasicAuth(registryUser, password)), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			origin.Push("acme/tool:v1", registrytest.Image())
			h.withTLS(origin)
			entry := kuikv1alpha1.Alternative{RepositoryGroup: origin.Host() + "/acme", Insecure: true}
			entry.Auth = &secretAuth(createCredentials(origin.Host(), registryUser, password)).Auth
			h.alternativeTo(entry, kuikv1alpha1.Alternative{RepositoryGroup: alternative.Host() + "/acme", Insecure: true})
			ns := h.namespace()
			// app is declared by a pod with no pull secret, tool by one whose pull secret the origin
			// accepts.
			createPod(ns, unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			withSecret := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: unique("pod"), Namespace: ns},
				Spec: corev1.PodSpec{
					Containers:       []corev1.Container{{Name: appContainer, Image: origin.Host() + "/acme/tool:v1"}},
					ImagePullSecrets: []corev1.LocalObjectReference{{Name: pullSecret(ns, origin.Host(), password)}},
				},
			}
			Expect(k8sClient.Create(ctx, withSecret)).To(Succeed())
			h.mirror()

			Eventually(func() bool {
				h.reconcile()
				h.window()
				return h.copied(destinationTag(origin, "acme/tool"))() == nil && slices.ContainsFunc(h.status().FailedImageCopies,
					func(e kuikv1alpha1.FailedImageCopy) bool { return e.Ref == origin.Host()+"/acme/app:v1" })
			}).WithTimeout(30 * time.Second).WithPolling(50 * time.Millisecond).Should(BeTrue())
			Expect(h.copied(destinationTag(origin, "acme/app"))()).NotTo(Succeed())
		})

		It("reads an origin declared insecure with its fallbackAuth credential over plain HTTP", func() {
			const password = "s3cr3t"
			origin := h.source(registrytest.WithBasicAuth(registryUser, password))
			origin.Push("acme/app:v1", registrytest.Image())
			h.config.FallbackAuth = []auth.FallbackAuthEntry{{
				RepositoryGroup: origin.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(origin.Host(), registryUser, password)},
			}}
			h.withTLS(origin)
			h.alternativeTo(appEntry(origin), kuikv1alpha1.Alternative{Repository: "never-read.invalid/acme/app", Insecure: true})
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("reads the alternatives after the origin in the order the ImageAlternative declares them, skipping the ones marked unavailable", func() {
			origin, first, dead, second := h.source(), h.source(), h.source(), h.source()
			dead.Push("acme/app:v1", registrytest.Image())
			dead.Reset()
			second.Push("acme/app:v1", registrytest.Image())
			second.Reset()
			marked := appEntry(dead)
			marked.Unavailable = true
			h.alwaysAlternativeTo(appEntry(origin), appEntry(first), marked, appEntry(second))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()
			read := func(reg *registrytest.Registry) func() []registrytest.Request {
				return func() []registrytest.Request { return reg.Requests("", "/manifests/") }
			}

			h.fallBack(first)
			Expect(read(origin)()).NotTo(BeEmpty())
			Expect(read(first)()).To(BeEmpty())
			Expect(read(second)()).To(BeEmpty())

			h.fallBack(second)
			Expect(read(first)()).NotTo(BeEmpty())
			Expect(read(second)()).To(BeEmpty())

			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(read(dead)()).To(BeEmpty())
		})

		It("tries last an origin matching an alternative marked unavailable, after an ImageAlternative with rewritePolicy Always", func() {
			origin, alive := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			origin.Reset()
			alive.Push("acme/app:v1", registrytest.Image())
			marked := appEntry(origin)
			marked.Unavailable = true
			h.alwaysAlternativeTo(marked, appEntry(alive))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			for range 2 {
				h.reconcile()
				h.window()
			}
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(origin.Requests("", "/manifests/")).To(BeEmpty())
		})
		It("moves to the next source, on a window of its host, when a source answers the availability check but fails the copy", func() {
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			origin.Intercept(registrytest.Status(http.MethodGet, "/blobs/", http.StatusTooManyRequests, nil))
			alternative.Push("acme/app:v1", registrytest.Image())
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(alternative)
			Expect(origin.Requests(http.MethodGet, "/blobs/")).NotTo(BeEmpty())
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("keeps the source, and reads it again on its next window, when the destination fails the copy", func() {
			origin, alternative := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			alternative.Push("acme/app:v1", registrytest.Image())
			alternative.Reset()
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(func() []kuikv1alpha1.FailedImageCopy {
				h.reconcile()
				return h.status().FailedImageCopies
			}).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopyPushRejected)))

			acceptPushes(h.destination)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(alternative.Requests("", "/manifests/")).To(BeEmpty())
		})
		It("reads an ImageAlternative covering the image when the origin does not answer, for a first copy and a re-copy alike, and writes to the destination derived from the origin", func() {
			origin, alternative := h.source(), h.source()
			alternative.Push("acme/app:v1", registrytest.Image())
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(alternative)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			h.reconcile()

			h.deleteManifest(destinationTag(origin, "acme/app"))
			h.pass()
			h.fallBack(alternative)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})
		It("reads a private alternative with its own credentials when the origin does not answer", func() {
			origin := h.source()
			private := h.source(registrytest.WithBasicAuth("mirror", "s3cr3t"))
			private.Push("acme/app:v1", registrytest.Image())
			entry := appEntry(private)
			entry.Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{Name: createCredentials(private.Host(), "mirror", "s3cr3t")}}
			h.alternativeTo(appEntry(origin), entry)
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(private)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("skips the alternatives marked unavailable", func() {
			origin, dead, alive := h.source(), h.source(), h.source()
			dead.Push("acme/app:v1", registrytest.Image())
			dead.Reset()
			alive.Push("acme/app:v1", registrytest.Image())
			marked := appEntry(dead)
			marked.Unavailable = true
			h.alternativeTo(appEntry(origin), marked, appEntry(alive))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(alive)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(dead.Requests("", "/manifests/")).To(BeEmpty())
		})

		It("tries last an origin matching an alternative marked unavailable", func() {
			origin, alive := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			origin.Reset()
			alive.Push("acme/app:v1", registrytest.Image())
			marked := appEntry(origin)
			marked.Unavailable = true
			h.alternativeTo(marked, appEntry(alive))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			for range 2 {
				h.reconcile()
				h.window()
			}
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			Expect(origin.Requests("", "/manifests/")).To(BeEmpty())
		})

		Context("with an image declared by two pods an ImageAlternative may select apart", func() {
			scoped := func(name string, podLabels map[string]string, entries ...kuikv1alpha1.Alternative) {
				Expect(k8sClient.Create(ctx, &kuikv1alpha1.ImageAlternative{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec: kuikv1alpha1.ImageAlternativeSpec{
						PodSelector:       &metav1.LabelSelector{MatchLabels: podLabels},
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: h.name}},
						Alternatives:      entries,
					},
				})).To(Succeed())
			}
			declare := func(ns, name string, podLabels map[string]string, image string, secrets ...corev1.LocalObjectReference) {
				Expect(k8sClient.Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: podLabels},
					Spec: corev1.PodSpec{
						Containers:       []corev1.Container{{Name: appContainer, Image: image}},
						ImagePullSecrets: secrets,
					},
				})).To(Succeed())
			}
			first, second := map[string]string{"group": "first"}, map[string]string{"group": "second"}

			It("reads an ImageAlternative applying to one of the pods only when the origin does not answer", func() {
				origin, alternative := h.source(), h.source()
				alternative.Push("acme/app:v1", registrytest.Image())
				scoped(unique("ia"), second, appEntry(origin), appEntry(alternative))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				h.fallBack(alternative)
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			})

			It("reads the ImageAlternatives of every pod in the order of their names, whichever pod each selects", func() {
				origin, lacking, holding := h.source(), h.source(), h.source()
				holding.Push("acme/app:v1", registrytest.Image())
				scoped("a-"+unique("ia"), second, appEntry(origin), appEntry(lacking))
				scoped("b-"+unique("ia"), first, appEntry(origin), appEntry(holding))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				h.fallBack(lacking)
				h.fallBack(holding)
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
				Expect(lacking.Requests("", "/manifests/")).NotTo(BeEmpty())
			})

			It("reads a private alternative with the pull secrets of the pod its ImageAlternative selects", func() {
				const password, other = "s3cr3t", "other"
				origin := h.source()
				private := h.source(registrytest.WithBasicAuth(registryUser, password))
				private.Push("acme/app:v1", registrytest.Image())
				scoped(unique("ia"), second, appEntry(origin), appEntry(private))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image, corev1.LocalObjectReference{Name: pullSecret(ns, private.Host(), other)})
				declare(ns, "b-"+unique("pod"), second, image, corev1.LocalObjectReference{Name: pullSecret(ns, private.Host(), password)})
				h.mirror()

				h.fallBack(private)
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			})

			It("reads a private alternative several ImageAlternatives offer with the pull secrets of a pod each selects", func() {
				const password = "s3cr3t"
				origin := h.source()
				private := h.source(registrytest.WithBasicAuth(registryUser, password))
				private.Push("acme/app:v1", registrytest.Image())
				scoped("a-"+unique("ia"), second, appEntry(origin), appEntry(private))
				scoped("b-"+unique("ia"), first, appEntry(origin), appEntry(private))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image, corev1.LocalObjectReference{Name: pullSecret(ns, private.Host(), password)})
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				h.fallBack(private)
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			})

			It("reads an alternative one ImageAlternative offers although another one marks it unavailable", func() {
				origin, alternative := h.source(), h.source()
				alternative.Push("acme/app:v1", registrytest.Image())
				scoped("a-"+unique("ia"), second,
					kuikv1alpha1.Alternative{RepositoryGroup: origin.Host(), Insecure: true},
					kuikv1alpha1.Alternative{RepositoryGroup: alternative.Host(), Insecure: true},
					kuikv1alpha1.Alternative{RepositoryGroup: alternative.Host() + "/acme", Unavailable: true})
				scoped("b-"+unique("ia"), first, appEntry(origin), appEntry(alternative))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				h.fallBack(alternative)
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			})

			It("reads an alternative over HTTP without the pull secrets of a pod it is offered to over HTTPS only", func() {
				const password = "s3cr3t"
				origin := h.source()
				private := h.source(registrytest.WithBasicAuth(registryUser, password))
				private.Push("acme/app:v1", registrytest.Image())
				private.Reset()
				secure := appEntry(private)
				secure.Insecure = false
				scoped("a-"+unique("ia"), first, appEntry(origin), appEntry(private), secure)
				scoped("b-"+unique("ia"), second, appEntry(origin), secure)
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image, corev1.LocalObjectReference{Name: pullSecret(ns, private.Host(), password)})
				h.mirror()

				h.fallBack(private)
				h.window()

				requests := func() []registrytest.Request { return private.Requests("", "") }
				Eventually(requests).ShouldNot(BeEmpty())
				Consistently(requests).WithTimeout(200 * time.Millisecond).ShouldNot(ContainElement(HaveField("Authorized", true)))
			})

			It("still reads an origin an ImageAlternative lists both as unavailable and as an alternative", func() {
				origin := h.source()
				origin.Push("acme/app:v1", registrytest.Image())
				available := kuikv1alpha1.Alternative{Repository: origin.Host() + "/acme/app"}
				marked := available
				marked.Unavailable = true
				scoped(unique("ia"), second, marked, available)
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				h.reconcile()
				h.window()

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			})

			It("tries last an origin an entry marked unavailable for one of the pods only matches", func() {
				origin, alive := h.source(), h.source()
				origin.Push("acme/app:v1", registrytest.Image())
				origin.Reset()
				alive.Push("acme/app:v1", registrytest.Image())
				marked := appEntry(origin)
				marked.Unavailable = true
				scoped(unique("ia"), second, marked, appEntry(alive))
				ns, image := h.namespace(), origin.Host()+"/acme/app:v1"
				declare(ns, "a-"+unique("pod"), first, image)
				declare(ns, "b-"+unique("pod"), second, image)
				h.mirror()

				for range 2 {
					h.reconcile()
					h.window()
				}

				Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
				Expect(origin.Requests("", "/manifests/")).To(BeEmpty())
			})
		})

		It("spends a copy window of the alternative's host, not the origin's, on a copy that alternative serves", func() {
			origin, alternative := h.source(), h.source()
			alternative.Push("acme/app:v1", registrytest.Image())
			slow := mirrorConfig()
			slow.Registries.Hosts = map[string]config.RegistryPacing{alternative.Host(): {Copy: &config.Window{
				Interval: &config.Duration{Duration: 5 * time.Minute}, Timeout: &config.Duration{},
			}}}
			h.scheduler.SetConfig(slow)
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(alternative)
			h.clock.Step(3 * time.Minute)
			Consistently(h.copied(destinationTag(origin, "acme/app"))).ShouldNot(Succeed())
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
		})

		It("counts the copy window of an origin that does not answer as Failed on its host, and the window of the alternative that serves the copy as Copied on its own", func() {
			origin, alternative := h.source(), h.source()
			alternative.Push("acme/app:v1", registrytest.Image())
			h.alternativeTo(appEntry(origin), appEntry(alternative))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(alternative)
			h.window()
			Eventually(h.copied(destinationTag(origin, "acme/app"))).Should(Succeed())
			// Counted once the scheduler recorded the end of the copy, after the copier returned.
			Eventually(h.scheduler.InFlight).Should(BeZero())

			Expect(h.copyWindows(origin, "Failed")).To(Equal(1.0))
			Expect(h.copyWindows(origin, "Copied")).To(BeZero())
			Expect(h.copyWindows(alternative, "Copied")).To(Equal(1.0))
			Expect(h.copyWindows(alternative, "Failed")).To(BeZero())
		})
	})

	Describe("copy failures", func() {
		var src *registrytest.Registry
		// failingCopy makes the copy of src's acme/app:v1 fail at its first window.
		failingCopy := func() {
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			h.window()
		}
		failures := func() []kuikv1alpha1.FailedImageCopy {
			h.reconcile()
			return h.status().FailedImageCopies
		}

		It("records the reason of a failed copy in failedImageCopies, since stamped once and lastAttempt refreshed on each retry", func() {
			failingCopy()
			Eventually(failures).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopyPushRejected)))
			first := h.status().FailedImageCopies[0]

			h.window()
			Eventually(func() time.Time {
				return failures()[0].LastAttempt.Time
			}).Should(BeTemporally(">", first.LastAttempt.Time))
			Expect(h.status().FailedImageCopies[0].Since).To(Equal(first.Since))
			Expect(first.Ref).To(Equal(src.Host() + "/acme/app:v1"))
		})

		DescribeTable("skips the status write of a reconcile that observed nothing new while a copy keeps failing",
			func(fail func(), reason kuikv1alpha1.CopyFailureReason) {
				var writes atomic.Int32
				h.withStatusWrites(&writes)
				fail()
				Eventually(failures).Should(ConsistOf(HaveField("Reason", reason)))

				writes.Store(0)
				h.reconcile()
				Expect(writes.Load()).To(BeZero())
			},
			Entry("on the destination side", func() { failingCopy() }, kuikv1alpha1.CopyPushRejected),
			Entry("on the source side, once every candidate failed", func() {
				gone := h.source()
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
				h.mirror()
				h.reconcile()
				h.window()
			}, kuikv1alpha1.CopySourceNotFound),
		)

		It("records SourceNotFound when no source answers, and emits ImageUnrecoverable", func() {
			gone := h.source()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(failures).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopySourceNotFound)))
			events := h.recorder.withReason("ImageUnrecoverable")
			Expect(events).To(HaveLen(1))
			Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
		})

		It("records the reason of the source failure, not SourceNotFound, when a source fails to answer, and emits no ImageUnrecoverable", func() {
			broken := registrytest.ClosedHost()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: broken + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(failures).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopySourceUnreachable)))
			Expect(h.recorder.withReason("ImageUnrecoverable")).To(BeEmpty())
		})

		It("records the failure of an origin that does not answer over an alternative that lacks the manifest, naming the origin", func() {
			origin := registrytest.ClosedHost()
			lacking := h.source()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin + "/acme/app:v1"})
			h.alternativeTo(kuikv1alpha1.Alternative{Repository: origin + "/acme/app", Insecure: true}, appEntry(lacking))
			h.mirror()
			h.fallBack(lacking)
			h.window()

			Eventually(failures).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopySourceUnreachable)))
			_, ok := gauge(h.metrics, "kuik_image_copy_failed", map[string]string{
				labelKind: routing.KindImageMirror, labelName: h.name, labelImage: origin + "/acme/app:v1",
				labelRegistry: origin, labelReason: string(kuikv1alpha1.CopySourceUnreachable),
			})
			Expect(ok).To(BeTrue())
			Expect(h.recorder.withReason("ImageUnrecoverable")).To(BeEmpty())
		})

		It("records the reason of a source that answered the availability check then failed the copy, once every source was tried, and counts no missingSource when the last source lacks the manifest", func() {
			origin, lacking := h.source(), h.source()
			origin.Push("acme/app:v1", registrytest.Image())
			origin.Intercept(registrytest.Status(http.MethodGet, "/blobs/", http.StatusTooManyRequests, nil))
			h.alternativeTo(appEntry(origin), appEntry(lacking))
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/acme/app:v1"})
			h.mirror()

			h.fallBack(lacking)
			Expect(failures()).To(BeEmpty())

			h.window()
			Eventually(failures).Should(ConsistOf(HaveField("Reason", kuikv1alpha1.CopyQuotaExceeded)))
			Expect(h.status().Images.Copy.MissingSource).To(BeZero())
			Expect(h.recorder.withReason("ImageUnrecoverable")).To(BeEmpty())
		})

		It("removes the failedImageCopies entry once the copy succeeds", func() {
			failingCopy()
			Eventually(failures).Should(HaveLen(1))

			acceptPushes(h.destination)
			h.window()
			Eventually(failures).Should(BeEmpty())
		})

		It("emits ImageCopyFailed coalesced per reason over the failures of a pass", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			src.Push("acme/tool:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"),
				container{name: "app", image: src.Host() + "/acme/app:v1"},
				container{name: "tool", image: src.Host() + "/acme/tool:v1"},
			)
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			// One copy per window, and a window opening while a copy still runs is lost: open
			// windows until both images failed, with no reconcile in between.
			pushed := func(repository string) bool {
				return len(h.destination.Requests(http.MethodPut, "/acme/"+repository+"/manifests/")) > 0
			}
			Eventually(func() bool {
				h.window()
				return pushed("app") && pushed("tool")
			}).Should(BeTrue())

			h.reconcile()
			events := h.recorder.withReason("ImageCopyFailed")
			Expect(events).To(HaveLen(1))
			Expect(events[0].note).To(ContainSubstring("2 images under " + src.Host() + "/acme/"))
		})

		It("retries a failed copy on a later copy window", func() {
			failingCopy()
			Eventually(failures).Should(HaveLen(1))

			acceptPushes(h.destination)
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
		})

		Context("when a copy keeps failing", func() {
			// repository is read by no other spec: a request of another spec that reaches a
			// source, on a port a closed registry freed, is not counted as an attempt.
			var repository string
			BeforeEach(func() { repository = "acme/" + unique("app") })

			// attempts opens the windows from to to, reconciling before each, and checks that
			// each source received the manifest HEAD of repository:v1 an attempt opens with at
			// the windows of want, one list per source, each attempt over before the next
			// window. The sources received no other HEAD of it.
			attempts := func(from, to int, sources []*registrytest.Registry, want ...[]int) {
				GinkgoHelper()
				counts := func() []int {
					got := make([]int, 0, len(sources))
					for _, src := range sources {
						got = append(got, checked(src, repository)())
					}
					return got
				}
				expected := make([]int, len(want))
				for w := from; w <= to; w++ {
					h.reconcile()
					h.window()
					for i, windows := range want {
						expected[i] = len(slices.DeleteFunc(slices.Clone(windows), func(at int) bool { return at > w }))
					}
					// The window is open and what it started is over, its end recorded by the
					// scheduler: no other request can reach a source before the next window, and
					// the clock moves only then, so the backoff of a failure is dated in its window.
					h.settle()
					Expect(counts()).To(Equal(expected), "after window %d", w)
				}
			}
			// failingSource returns a source of repository:v1, which a pod of the mirror under
			// test runs, whose every copy the destination refuses.
			failingSource := func(mutate ...func(*kuikv1alpha1.ImageMirror)) (*registrytest.Registry, *corev1.Pod) {
				src := h.source()
				src.Push(repository+":v1", registrytest.Image())
				src.Reset()
				pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/" + repository + ":v1"})
				rejectPushes(h.destination)
				h.mirror(mutate...)
				return src, pod
			}

			It("waits twice as long before each new attempt when the destination refuses the copy, and refreshes lastAttempt only on an attempt", func() {
				src, _ := failingSource()
				lastAttempt := func() time.Time {
					list := failures()
					Expect(list).To(ConsistOf(HaveField("Reason", kuikv1alpha1.CopyPushRejected)))
					return list[0].LastAttempt.Time
				}
				// The failure at window 1 waits 1 window, at 2 waits 2: window 3 is passed over.
				// The scheduler's own specs pin the doubling beyond.
				want := []int{1, 2, 4}

				attempts(1, 1, []*registrytest.Registry{src}, want)
				first := lastAttempt()
				attempts(2, 2, []*registrytest.Registry{src}, want)
				second := lastAttempt()
				Expect(second).To(BeTemporally(">", first))
				attempts(3, 3, []*registrytest.Registry{src}, want)
				Expect(lastAttempt()).To(Equal(second))
				attempts(4, 4, []*registrytest.Registry{src}, want)
				Expect(lastAttempt()).To(BeTemporally(">", second))
			})

			It("waits twice as long before each new lap over the sources when every source fails", func() {
				origin, alternative := h.source(), h.source()
				entry := func(reg *registrytest.Registry) kuikv1alpha1.Alternative {
					return kuikv1alpha1.Alternative{Repository: reg.Host() + "/" + repository, Insecure: true}
				}
				h.alternativeTo(entry(origin), entry(alternative))
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: origin.Host() + "/" + repository + ":v1"})
				h.mirror()

				// Each lap reads the origin, then the alternative at the next window, where it
				// fails: the lap ending at window 2 waits 1 window, at 4 waits 2, at 7 waits 4.
				attempts(1, 11, []*registrytest.Registry{origin, alternative}, []int{1, 3, 6, 11}, []int{2, 4, 7})
				Expect(failures()).To(ConsistOf(HaveField("Reason", kuikv1alpha1.CopySourceNotFound)))
			})

			It("copies the image at its next window once it is no longer desired and becomes desired again", func() {
				// Without cleanup, an image no pod runs is no longer desired at once: no retention
				// holds it.
				disabled := false
				src, pod := failingSource(func(im *kuikv1alpha1.ImageMirror) {
					im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: &disabled}
				})
				// Failures at windows 1 and 2: the image waits until window 4.
				attempts(1, 2, []*registrytest.Registry{src}, []int{1, 2})

				deletePod(pod)
				h.reconcile()
				acceptPushes(h.destination)
				createPod(pod.Namespace, unique("pod"), container{name: appContainer, image: src.Host() + "/" + repository + ":v1"})
				h.reconcile()
				h.window()
				Eventually(h.copied(destinationTag(src, repository))).Should(Succeed())
			})
		})
	})

	Describe("the self-check", func() {
		var src *registrytest.Registry
		// copiedApp copies src's acme/app:v1 to the destination through one window.
		copiedApp := func() {
			GinkgoHelper()
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
		}
		destinationHeads := func() int {
			return len(h.destination.Requests(http.MethodHead, "/manifests/"))
		}

		It("runs a first pass at startup, then once per mirror.destinationScan.interval", func() {
			src := h.source()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			Expect(destinationHeads()).To(BeNumerically(">", 0))
			h.destination.Reset()

			h.reconcile()
			Expect(destinationHeads()).To(BeZero())
			h.pass()
			h.reconcile()
			Expect(destinationHeads()).To(BeNumerically(">", 0))
		})

		It("stamps selfChecked at the end of a full pass and exports kuik_mirror_self_checked_timestamp_seconds", func() {
			h.mirror()
			h.reconcile()

			Expect(h.status().SelfChecked).NotTo(BeNil())
			Expect(h.status().SelfChecked.Time).To(BeTemporally("~", h.clock.Now(), time.Second))
			v, ok := gauge(h.metrics, "kuik_mirror_self_checked_timestamp_seconds", map[string]string{labelKind: routing.KindImageMirror, labelName: h.name})
			Expect(ok).To(BeTrue())
			Expect(v).To(BeNumerically("~", float64(h.clock.Now().Unix()), 1))
		})

		It("exports kuik_mirror_self_checked_timestamp_seconds from status.selfChecked after a restart whose first pass is interrupted", func() {
			copiedApp()
			h.reconcile()
			before := h.status().SelfChecked
			Expect(before).NotTo(BeNil())

			h.restart()
			h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
			h.reconcile()

			Expect(h.status().SelfChecked).To(Equal(before))
			v, ok := gauge(h.metrics, "kuik_mirror_self_checked_timestamp_seconds", map[string]string{labelKind: routing.KindImageMirror, labelName: h.name})
			Expect(ok).To(BeTrue())
			Expect(v).To(BeNumerically("==", float64(before.Unix())))
		})

		It("leaves selfChecked as it was when a pass is interrupted", func() {
			copiedApp()
			h.reconcile()
			before := h.status().SelfChecked

			h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
			h.pass()
			h.reconcile()
			Expect(h.status().SelfChecked).To(Equal(before))
		})

		Describe("when a pass is interrupted", func() {
			// interruptedFirstPass starts a mirror whose first pass fails at the first manifest
			// HEAD, and returns the HEADs the destination received by then.
			interruptedFirstPass := func() int {
				GinkgoHelper()
				src := h.source()
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror()
				h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
				h.reconcile()
				Expect(destinationHeads()).To(BeNumerically(">", 0))
				Expect(h.status().SelfChecked).To(BeNil())
				return destinationHeads()
			}

			It("does not read the destination again before mirror.destinationScan.interval elapses", func() {
				heads := interruptedFirstPass()

				h.reconcile()
				Expect(destinationHeads()).To(Equal(heads))
			})

			It("runs the pass again once mirror.destinationScan.interval has elapsed", func() {
				heads := interruptedFirstPass()

				h.pass()
				h.reconcile()
				Expect(destinationHeads()).To(BeNumerically(">", heads))
			})

			It("runs the pass again at once once the ImageMirror spec changes", func() {
				heads := interruptedFirstPass()

				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				im.Spec.ExcludeImages = []string{"example.com/excluded"}
				Expect(k8sClient.Update(ctx, &im)).To(Succeed())
				h.reconcile()
				Expect(destinationHeads()).To(BeNumerically(">", heads))
			})

			It("copies into a repository this process recorded once the destination answers again, without waiting for the next pass", func() {
				src := h.source()
				src.Push("acme/app:v1", registrytest.Image())
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror()
				h.destination.Intercept(registrytest.Status("", "/", http.StatusInternalServerError, nil))
				h.reconcile()
				Expect(h.status().SelfChecked).To(BeNil())
				// The copy records its repository before it fails to push.
				h.window()
				Eventually(func() []kuikv1alpha1.FailedImageCopy {
					h.reconcile()
					return h.status().FailedImageCopies
				}).WithTimeout(30 * time.Second).Should(HaveLen(1))
				Expect(h.status().Repositories).To(ContainElement(h.destinationRepository(src, "acme/app")))

				acceptPushes(h.destination)
				// 10 windows are 10 minutes, well before the interrupted pass runs again.
				windows := 0
				Eventually(func() error {
					if windows == 10 {
						return StopTrying("not copied within 10 copy windows")
					}
					windows++
					h.reconcile()
					h.window()
					return h.copied(destinationTag(src, "acme/app"))()
				}).WithTimeout(time.Minute).WithPolling(100 * time.Millisecond).Should(Succeed())
			})
		})

		It("re-copies a manifest missing from the destination and emits ImageRecopied", func() {
			copiedApp()
			h.reconcile()
			h.deleteManifest(destinationTag(src, "acme/app"))

			h.pass()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			// The copy writes its tags before it announces them.
			Eventually(func() []recordedEvent { return h.recorder.withReason("ImageRecopied") }).Should(HaveLen(1))
			Expect(h.recorder.withReason("ImageRecopied")[0].eventType).To(Equal(corev1.EventTypeWarning))
		})

		It("writes back a tag of this cluster missing while the manifest is present, without moving a blob", func() {
			copiedApp()
			h.reconcile()
			h.deleteTag(destinationTag(src, "acme/app"))
			h.destination.Reset()

			h.pass()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Expect(h.destination.Requests(http.MethodPost, "/blobs/uploads/")).To(BeEmpty())
			Expect(h.recorder.withReason("ImageRecopied")).To(BeEmpty())
		})

		It("sets DestinationOutOfSync True with reason MissingImages while a desired reference is missing, and removes it once complete", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			outOfSync := h.condition(kuikv1alpha1.ConditionDestinationOutOfSync)
			Expect(outOfSync).NotTo(BeNil())
			Expect(outOfSync.Status).To(Equal(metav1.ConditionTrue))
			Expect(outOfSync.Reason).To(Equal(kuikv1alpha1.ReasonMissingImages))

			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Eventually(func() *metav1.Condition {
				h.reconcile()
				return h.condition(kuikv1alpha1.ConditionDestinationOutOfSync)
			}).Should(BeNil())
		})

		It("exports kuik_registry_interval_seconds with operation Scan for its destination host, through the scheduler's collector", func() {
			h.mirror()
			h.reconcile()

			scheduling := prometheus.NewRegistry()
			scheduling.MustRegister(h.scheduler.Collector())
			v, ok := gauge(scheduling, "kuik_registry_interval_seconds", map[string]string{labelRegistry: h.destination.Host(), "operation": "Scan"})
			Expect(ok).To(BeTrue())
			Expect(v).To(Equal(time.Hour.Seconds()))
		})

		It("drops the Scan series of its destination host while it cannot write there", func() {
			h.mirror()
			h.reconcile()
			Expect(h.scanned()).To(BeTrue())

			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			im.Spec.Destination.Manage = secretAuth(unique("missing"))
			Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			h.reconcile()
			Expect(h.scanned()).To(BeFalse())
		})
	})

	Describe("drift", func() {
		var src *registrytest.Registry
		// mirrored creates the mirror with mutate, a pod running the images of repositories at
		// tag v1 of src, and copies them all.
		mirrored := func(mutate func(*kuikv1alpha1.ImageMirror), repositories ...string) {
			GinkgoHelper()
			src = h.source()
			containers := make([]container, 0, len(repositories))
			for i, repository := range repositories {
				src.Push(repository+":v1", registrytest.Image())
				containers = append(containers, container{name: fmt.Sprintf("c%d", i), image: src.Host() + "/" + repository + ":v1"})
			}
			createPod(h.namespace(), unique("pod"), containers...)
			h.mirror(mutate)
			h.copyAll(len(repositories))
			src.Reset()
		}
		// drifted moves the upstream tag acme/app:v1 of src to a new image and returns it.
		drifted := func() v1.Hash {
			return src.Push("acme/app:v1", registrytest.Image())
		}
		// checkWindow runs one check window and waits for its HEAD on acme/app:v1.
		checkWindow := func() {
			GinkgoHelper()
			before := checked(src, "acme/app")()
			h.window()
			Eventually(checked(src, "acme/app")).Should(BeNumerically(">", before))
			h.reconcile()
		}
		destinationDigest := func(ref string) string {
			GinkgoHelper()
			descriptor, err := h.destination.Head(ref)
			Expect(err).NotTo(HaveOccurred())
			return descriptor.Digest.String()
		}

		It("re-reads no upstream tag and reports no checks.registries under driftPolicy Ignore", func() {
			mirrored(withDrift(kuikv1alpha1.DriftPolicyIgnore), "acme/app")
			for range 3 {
				h.window()
				h.reconcile()
			}
			Consistently(checked(src, "acme/app")).Should(BeZero())
			Expect(h.status().Checks).To(BeNil())
		})

		It("re-reads the copied tags of each source host on a ring of that host under Warn or Sync", func() {
			mirrored(withDrift(kuikv1alpha1.DriftPolicyWarn), "acme/app")
			checkWindow()
			Expect(h.status().Checks).NotTo(BeNil())
			Expect(h.status().Checks.Registries).To(ConsistOf(HaveField("Registry", src.Host())))
		})

		It("puts no reference pinned without a tag on a ring, never in driftedImages nor drifted", func() {
			src = h.source()
			digest := src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app@" + digest.String()})
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			h.copyAll(1)
			drifted()
			src.Reset()

			for range 3 {
				h.window()
				h.reconcile()
			}
			Consistently(func() []registrytest.Request { return src.Requests(http.MethodHead, "/manifests/") }).Should(BeEmpty())
			Expect(h.status().DriftedImages).To(BeEmpty())
			Expect(h.status().Images.Copy.Drifted).To(BeZero())
		})

		It("persists the ring cursor in checks.registries and resumes from it", func() {
			// Copied under Ignore, so that no ring turns during the copies: the ring Warn starts
			// has no cursor and reads the first tag in lexicographic order.
			mirrored(withDrift(kuikv1alpha1.DriftPolicyIgnore), "acme/app", "acme/tool")
			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			im.Spec.DriftPolicy = kuikv1alpha1.DriftPolicyWarn
			Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			h.reconcile()
			checkWindow()
			Expect(checked(src, "acme/tool")()).To(BeZero())
			Expect(h.status().Checks.Registries).To(ConsistOf(HaveField("Cursor", src.Host()+"/acme/app:v1")))

			// A new process: its own scheduler, its first windows a full interval away.
			h.stop()
			restarted := pacing.New(h.clock, h.config)
			restartedCtx, stop := context.WithCancel(ctx)
			DeferCleanup(stop)
			go func() { _ = restarted.Start(restartedCtx) }()
			h.scheduler = restarted
			var err error
			h.reconciler, err = NewImageMirrorReconciler(k8sClient, k8sClient.Scheme(), ImageMirrorOptions{
				APIReader: k8sClient, ClusterResourceNamespace: installNamespace, Recorder: h.recorder,
				Registerer: prometheus.NewRegistry(), Scheduler: restarted, Registry: kuikregistry.NewClient(),
				Config: h.config, ClusterID: mirrorClusterID, Clock: h.clock,
			})
			Expect(err).NotTo(HaveOccurred())
			h.reconciler.Elected(h.clock.Now())
			h.reconcile()
			src.Reset()

			h.window()
			Eventually(checked(src, "acme/tool")).Should(Equal(1))
			Expect(checked(src, "acme/app")()).To(BeZero())
		})

		It("reports each ring's size, cycleStarted and cycleDuration in checks.registries and as the kuik_check_* series", func() {
			mirrored(withDrift(kuikv1alpha1.DriftPolicyWarn), "acme/app")
			Eventually(func() *metav1.Duration {
				checkWindow()
				registries := h.status().Checks.Registries
				if len(registries) == 0 {
					return nil
				}
				return registries[0].CycleDuration
			}).ShouldNot(BeNil())

			ring := h.status().Checks.Registries[0]
			Expect(ring.Images).To(Equal(int32(1)))
			Expect(ring.CycleStarted).NotTo(BeNil())
			scheduling := prometheus.NewRegistry()
			scheduling.MustRegister(h.scheduler.Collector())
			labels := map[string]string{labelKind: routing.KindImageMirror, labelName: h.name, labelRegistry: src.Host()}
			size, ok := gauge(scheduling, "kuik_check_ring_images", labels)
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(1.0))
			_, ok = gauge(scheduling, "kuik_check_cycle_duration_seconds", labels)
			Expect(ok).To(BeTrue())
		})

		It("re-reads an origin the entry it matches declares insecure over plain HTTP, even when its host has a tls entry", func() {
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			h.withTLS(src)
			h.alternativeTo(appEntry(src), kuikv1alpha1.Alternative{Repository: "never-read.invalid/acme/app", Insecure: true})
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			h.copyAll(1)
			src.Reset()
			upstream := drifted()

			checkWindow()
			Expect(h.status().DriftedImages).To(ConsistOf(HaveField("UpstreamDigest", upstream.String())))
		})

		It("reports a moved upstream digest in driftedImages and emits CopyOutOfDate under Warn, leaving the copy as it is", func() {
			mirrored(withDrift(kuikv1alpha1.DriftPolicyWarn), "acme/app")
			copiedDigest := destinationDigest(destinationTag(src, "acme/app"))
			upstream := drifted()

			checkWindow()
			Expect(h.status().DriftedImages).To(ConsistOf(And(
				HaveField("Ref", src.Host()+"/acme/app:v1"),
				HaveField("UpstreamDigest", upstream.String()),
				HaveField("CopiedDigest", copiedDigest),
			)))
			events := h.recorder.withReason("CopyOutOfDate")
			Expect(events).To(HaveLen(1))
			Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
			h.window()
			h.reconcile()
			Expect(destinationDigest(destinationTag(src, "acme/app"))).To(Equal(copiedDigest))
		})

		It("re-pushes the upstream's new digest, repoints the tag and emits ImageResynced under Sync", func() {
			mirrored(withDrift(kuikv1alpha1.DriftPolicySync), "acme/app")
			upstream := drifted()

			checkWindow()
			h.window()
			Eventually(func() string { return destinationDigest(destinationTag(src, "acme/app")) }).Should(Equal(upstream.String()))
			Eventually(func() []recordedEvent { return h.recorder.withReason("ImageResynced") }).Should(HaveLen(1))
			Expect(h.recorder.withReason("ImageResynced")[0].eventType).To(Equal(corev1.EventTypeNormal))
		})

		It("keeps the anchor of a pinned digest when Sync repoints its tag", func() {
			src = h.source()
			pinned := src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"),
				container{name: "tagged", image: src.Host() + "/acme/app:v1"},
				container{name: "pinned", image: src.Host() + "/acme/app:v1@" + pinned.String()},
			)
			h.mirror(withDrift(kuikv1alpha1.DriftPolicySync))
			h.copyAll(2)
			src.Reset()
			upstream := drifted()

			checkWindow()
			h.window()
			Eventually(func() string { return destinationDigest(destinationTag(src, "acme/app")) }).Should(Equal(upstream.String()))
			anchor := strings.TrimSuffix(destinationTag(src, "acme/app"), "v1_"+mirrorClusterID) + "sha256-" + pinned.Hex + "_" + mirrorClusterID
			Expect(destinationDigest(anchor)).To(Equal(pinned.String()))
		})

		It("removes the driftedImages entry once the copy matches the upstream again", func() {
			src = h.source()
			original := registrytest.Image()
			src.Push("acme/app:v1", original)
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			h.copyAll(1)
			src.Reset()
			drifted()
			checkWindow()
			Expect(h.status().DriftedImages).To(HaveLen(1))

			// The upstream tag moves back onto the copied image.
			src.Push("acme/app:v1", original)
			Eventually(func() []kuikv1alpha1.MirrorDriftedImage {
				checkWindow()
				return h.status().DriftedImages
			}).Should(BeEmpty())
		})
	})

	Describe("cleanup", func() {
		own := "v1_" + mirrorClusterID

		It("emits OrphanTagFound once when the sweep finds a tag of this cluster the desired state does not expect", func() {
			h.mirror()
			h.orphan("old", own)
			h.reconcile()
			h.pass()
			h.reconcile()

			events := h.recorder.withReason("OrphanTagFound")
			Expect(events).To(HaveLen(1))
			Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
			Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Origin", "")))
		})

		It("removes a tag from the destination once its retention elapsed, leaving the other clusters' tags, and emits ImageDeleted", func() {
			h.mirror(withRetention(90 * time.Minute))
			ref := h.orphan("old", own, "v1_cluster-b")
			h.reconcile()

			h.pass()
			h.reconcile()
			Expect(h.copied(ref)()).To(Succeed())
			h.pass()
			h.reconcile()
			Expect(h.copied(ref)()).NotTo(Succeed())
			Expect(h.copied("mirror/quay.io/acme/old:v1_cluster-b")()).To(Succeed())
			Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(1))
			Expect(h.status().PendingDeletion).To(BeEmpty())
		})

		It("copies a reference again when a pod starts using it after cleanup deleted its retained tag", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			ns := h.namespace()
			pod := createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror(withRetention(0))
			h.copyAll(1)
			destination := destinationTag(src, "acme/job")
			Expect(h.copied(destination)()).To(Succeed())

			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()
			Expect(h.status().PendingDeletion).NotTo(BeEmpty())

			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.copied(destination)()).NotTo(Succeed())

			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.reconcile()
			h.window()
			Eventually(h.copied(destination)).Should(Succeed())
			// The tag reaches the destination before the copy emits its event.
			Eventually(func() []recordedEvent { return h.recorder.withReason("ImageCopied") }).Should(HaveLen(2))
			Expect(h.recorder.withReason("ImageRecopied")).To(BeEmpty())
		})

		It("records no orphan, deletes nothing and retires no repository in a pass where the destination does not answer", func() {
			h.mirror(withRetention(0))
			h.orphan("old", own)
			h.orphan("theirs", "v1_cluster-b")
			before := h.status().Repositories
			h.destination.Intercept(registrytest.Status(http.MethodGet, "/tags/list", http.StatusInternalServerError, nil))

			h.reconcile()
			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.status().Repositories).To(ConsistOf(before))
			Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
		})

		It("keeps pendingDeletion as it was in a pass where the destination does not answer", func() {
			h.mirror()
			h.orphan("old", own)
			h.reconcile()
			h.pass()
			h.reconcile()
			before := h.status().PendingDeletion
			Expect(before).To(HaveLen(1))

			h.destination.Intercept(registrytest.Status(http.MethodGet, "/tags/list", http.StatusInternalServerError, nil))
			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(Equal(before))
		})

		It("records the release of a reference with its origin on the next reconcile when the status write of its release lost a race", func() {
			var conflict atomic.Bool
			h.withStatusConflict(&conflict)
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror()
			h.copyAll(1)

			setPhase(pod, corev1.PodSucceeded)
			conflict.Store(true)
			h.reconcile()
			Expect(conflict.Load()).To(BeFalse())
			h.reconcile()
			Expect(h.status().PendingDeletion).To(ContainElement(HaveField("Origin", src.Host()+"/acme/job:v1")))

			h.pass()
			h.reconcile()
			Expect(h.recorder.withReason("OrphanTagFound")).To(BeEmpty())
		})

		It("re-copies a retained reference missing from the destination", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror()
			h.copyAll(1)
			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()
			Expect(h.status().PendingDeletion).NotTo(BeEmpty())

			h.deleteManifest(destinationTag(src, "acme/job"))
			h.pass()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/job"))).Should(Succeed())
		})

		Context("whose origin an ImageAlternative applying to its pods declares insecure", func() {
			var src *registrytest.Registry
			var alternative string

			// retained copies acme/job:v1 of src, which only plain HTTP reaches, for a pod the
			// ImageAlternative applies to, then lets the pod end: the reference is retained, and no
			// selector of the ImageAlternative matches it any more.
			retained := func() {
				GinkgoHelper()
				src = h.source()
				src.Push("acme/job:v1", registrytest.Image())
				h.withTLS(src)
				alternative = h.alternativeTo(kuikv1alpha1.Alternative{RepositoryGroup: src.Host() + "/acme", Insecure: true},
					kuikv1alpha1.Alternative{RepositoryGroup: "never-read.invalid/acme", Insecure: true})
				pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
				h.mirror()
				h.copyAll(1)
				setPhase(pod, corev1.PodSucceeded)
				h.reconcile()
				Expect(h.status().PendingDeletion).To(ContainElement(HaveField("Origin", src.Host()+"/acme/job:v1")))
			}

			// lost deletes the copy from the destination and lets a pass find it lost, then opens
			// the window of its re-copy.
			lost := func() {
				GinkgoHelper()
				h.deleteManifest(destinationTag(src, "acme/job"))
				h.pass()
				h.reconcile()
				h.window()
			}

			It("re-copies a retained reference missing from the destination over plain HTTP", func() {
				retained()
				lost()
				Eventually(h.copied(destinationTag(src, "acme/job"))).Should(Succeed())
			})

			It("re-copies a retained reference over plain HTTP after a restart, from an ImageAlternative whose selectors match no pod", func() {
				retained()
				h.restart()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.copied(destinationTag(src, "acme/job"))()).To(Succeed())

				lost()
				Eventually(h.copied(destinationTag(src, "acme/job"))).Should(Succeed())
			})

			It("re-copies a retained reference over HTTPS once no ImageAlternative declares its origin insecure", func() {
				retained()
				var ia kuikv1alpha1.ImageAlternative
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: alternative}, &ia)).To(Succeed())
				ia.Spec.Alternatives[0].Insecure = false
				Expect(k8sClient.Update(ctx, &ia)).To(Succeed())
				h.reconcile()

				lost()
				Eventually(func() []kuikv1alpha1.FailedImageCopy {
					h.reconcile()
					return h.status().FailedImageCopies
				}).Should(ContainElement(HaveField("Ref", src.Host()+"/acme/job:v1")))
				Expect(h.copied(destinationTag(src, "acme/job"))()).NotTo(Succeed())
			})
		})

		It("copies no more a reference whose retention elapsed while its tag was missing from the destination", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror(withRetention(30 * time.Minute))
			h.copyAll(1)
			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()
			Expect(h.status().PendingDeletion).NotTo(BeEmpty())

			h.deleteManifest(destinationTag(src, "acme/job"))
			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			h.window()
			Consistently(h.copied(destinationTag(src, "acme/job"))).WithTimeout(time.Second).ShouldNot(Succeed())
		})

		It("copies no more, and reports no failing copy of, the image of a pod a narrowed selector drops while its copy fails", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			rejectPushes(h.destination)
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(func() []kuikv1alpha1.FailedImageCopy {
				h.reconcile()
				return h.status().FailedImageCopies
			}).Should(HaveLen(1))

			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			im.Spec.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: h.name, "tier": "kept"}}
			Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.status().FailedImageCopies).To(BeEmpty())

			acceptPushes(h.destination)
			for range 3 {
				h.window()
				h.reconcile()
			}
			Consistently(h.copied(destinationTag(src, "acme/app"))).WithTimeout(time.Second).ShouldNot(Succeed())
		})

		// failedCopies reconciles and returns the failedImageCopies of the mirror.
		failedCopies := func() []kuikv1alpha1.FailedImageCopy {
			h.reconcile()
			return h.status().FailedImageCopies
		}

		It("holds nothing in pendingDeletion for an image never copied whose last pod goes while a sweep deleting by digest waits for a copy, in a repository listed before the first pass", func() {
			src, gone := h.source(), h.source()
			src.Push("acme/app:v1", registrytest.Image())
			ns := h.namespace()
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			pod := createPod(ns, unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
			h.mirror(withRetention(0), withDeleteByDigest)
			h.orphan("old", own)
			// As a previous process left it: the repository is listed, the copy was never made.
			h.inventory(h.destinationRepository(gone, "acme/gone"))
			entered, release := h.holdPushes(0)
			h.reconcile()
			h.window()
			Eventually(entered).Should(BeClosed())
			Eventually(failedCopies).Should(HaveLen(1))

			// The sweep waits for the copy running to delete the orphan by digest.
			h.pass()
			h.reconcile()
			Expect(h.digestDeletes()).To(BeEmpty())

			deletePod(pod)
			release()
			Eventually(h.copiesEnded).Should(BeTrue())
			h.reconcile()
			Expect(h.status().PendingDeletion).NotTo(ContainElement(HaveField("Origin", gone.Host()+"/acme/gone:v1")))
			Expect(h.status().Images.Copy.Unavailable).To(BeZero())
		})

		It("holds nothing in pendingDeletion for an image whose copy failed once its last pod goes: it leaves failedImageCopies, tracked and retained, unavailable is back to 0 and DestinationOutOfSync no longer True", func() {
			gone := h.source()
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(failedCopies).Should(HaveLen(1))
			Expect(h.status().Images.Copy.Unavailable).To(Equal(int32(1)))
			Expect(meta.IsStatusConditionTrue(h.status().Conditions, kuikv1alpha1.ConditionDestinationOutOfSync)).To(BeTrue())

			deletePod(pod)
			h.reconcile()
			status := h.status()
			Expect(status.PendingDeletion).To(BeEmpty())
			Expect(status.FailedImageCopies).To(BeEmpty())
			Expect(status.Images.Copy.Tracked).To(BeZero())
			Expect(status.Images.Copy.Retained).To(BeZero())
			Expect(status.Images.Copy.Unavailable).To(BeZero())
			Expect(meta.IsStatusConditionTrue(status.Conditions, kuikv1alpha1.ConditionDestinationOutOfSync)).To(BeFalse())
		})

		It("records nothing for an image whose last pod went while its copy ran, when that copy fails", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			entered, release := h.holdPushes(http.StatusBadRequest)
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(entered).Should(BeClosed())

			deletePod(pod)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())

			release()
			Eventually(h.copiesEnded).Should(BeTrue())
			h.reconcile()
			status := h.status()
			Expect(status.PendingDeletion).To(BeEmpty())
			Expect(status.FailedImageCopies).To(BeEmpty())
			Expect(status.Images.Copy.Tracked).To(BeZero())
			Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
		})

		It("copies an image never copied when its last pod went once a pod runs it again", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			rejectPushes(h.destination)
			ns := h.namespace()
			pod := createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(failedCopies).Should(HaveLen(1))

			deletePod(pod)
			h.reconcile()
			acceptPushes(h.destination)
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Eventually(h.copiesEnded).Should(BeTrue())
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.status().Images.Copy.Unavailable).To(BeZero())
		})

		It("sends no DELETE for an image never copied once the retention elapsed after its last pod went, and leaves Ready True", func() {
			gone := h.source()
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
			h.mirror(withRetention(0))
			// As a registry answers the DELETE of a tag in a repository it does not know.
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
			h.reconcile()
			h.window()
			Eventually(failedCopies).Should(HaveLen(1))

			deletePod(pod)
			h.reconcile()
			h.pass()
			h.reconcile()
			Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
			Expect(h.recorder.withReason("ImageDeletionFailed")).To(BeEmpty())
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		})

		It("records the tags of an image whose last pod went while its copy ran, with its origin, once that copy ends", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			entered, release := h.holdPushes(0)
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(entered).Should(BeClosed())

			deletePod(pod)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())

			h.step(30 * time.Second)
			release()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			Eventually(h.copiesEnded).Should(BeTrue())
			h.reconcile()
			recorded := And(
				HaveField("Ref", h.destination.Host()+"/"+destinationTag(src, "acme/app")),
				HaveField("Origin", src.Host()+"/acme/app:v1"),
				HaveField("UnusedSince.Time", BeTemporally("~", h.clock.Now(), time.Second)),
			)
			Expect(h.status().PendingDeletion).To(ConsistOf(recorded))
			Expect(h.status().Images.Copy.Retained).To(Equal(int32(1)))
			Expect(h.status().Images.Copy.Unavailable).To(BeZero())

			// The sweep finds a tag it already holds with its origin: no orphan.
			unusedSince := h.status().PendingDeletion[0].UnusedSince
			h.pass()
			h.reconcile()
			Expect(h.recorder.withReason("OrphanTagFound")).To(BeEmpty())
			Expect(h.status().PendingDeletion).To(ConsistOf(And(
				HaveField("Origin", src.Host()+"/acme/app:v1"),
				HaveField("UnusedSince", unusedSince),
			)))
		})

		It("records, with its origin, the tag of an image the sweep found as an orphan whose pod goes before its copy lands and before the next pass, and emits no second OrphanTagFound", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			// A past copy left the tag: the first sweep finds it as an orphan.
			h.destination.Push(destinationTag(src, "acme/app"), registrytest.Image())
			h.mirror()
			h.inventory(h.destinationRepository(src, "acme/app"))
			h.reconcile()
			Expect(h.recorder.withReason("OrphanTagFound")).To(HaveLen(1))
			Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Origin", BeEmpty())))

			entered, release := h.holdPushes(0)
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			h.window()
			Eventually(entered).Should(BeClosed())

			deletePod(pod)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(ConsistOf(And(
				HaveField("Ref", h.destination.Host()+"/"+destinationTag(src, "acme/app")),
				HaveField("Origin", src.Host()+"/acme/app:v1"),
			)))

			release()
			Eventually(h.copiesEnded).Should(BeTrue())
			h.pass()
			h.reconcile()
			Expect(h.recorder.withReason("OrphanTagFound")).To(HaveLen(1))
			Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Origin", src.Host()+"/acme/app:v1")))
		})

		It("records nothing for a pinned image never copied whose last pod goes, when the sweep found its tag as an orphan at another digest", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			// A past copy left the tag at another digest: the first sweep finds it as an orphan.
			h.destination.Push(destinationTag(src, "acme/app"), registrytest.Image())
			// A digest the source does not hold: its copy never succeeds.
			pinned, err := registrytest.Image().Digest()
			Expect(err).NotTo(HaveOccurred())
			h.mirror()
			h.inventory(h.destinationRepository(src, "acme/app"))
			h.reconcile()
			Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Origin", BeEmpty())))

			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1@" + pinned.String()})
			h.reconcile()
			h.window()
			Eventually(failedCopies).Should(HaveLen(1))

			deletePod(pod)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
		})

		It("counts a due tag as deleted, emitting ImageDeleted and leaving Ready True, when the destination answers its DELETE 400 with the error code NAME_UNKNOWN", func() {
			h.mirror(withRetention(0))
			ref := h.orphan("old", own)
			h.destination.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete || !strings.Contains(r.URL.Path, "/manifests/") {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`))
				return true
			})
			h.reconcile()

			h.pass()
			h.reconcile()
			Expect(h.destination.Requests(http.MethodDelete, "/manifests/")).To(HaveLen(1))
			events := h.recorder.withReason("ImageDeleted")
			Expect(events).To(HaveLen(1))
			Expect(events[0].note).To(ContainSubstring(h.destination.Host() + "/" + ref))
			Expect(h.recorder.withReason("ImageDeletionFailed")).To(BeEmpty())
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		})

		It("never copies an image whose last pod went before its copy, and holds nothing in pendingDeletion for it", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror()
			h.reconcile()

			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			for range 3 {
				h.window()
				h.reconcile()
			}
			Consistently(h.copied(destinationTag(src, "acme/job"))).WithTimeout(time.Second).ShouldNot(Succeed())
			Expect(src.Requests(http.MethodGet, "/manifests/")).To(BeEmpty())
		})

		It("emits ImageDeletionFailed when the destination refuses a deletion", func() {
			h.mirror(withRetention(0))
			ref := h.orphan("old", own)
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusInternalServerError, nil))
			h.reconcile()

			h.pass()
			h.reconcile()
			events := h.recorder.withReason("ImageDeletionFailed")
			Expect(events).To(HaveLen(1))
			Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
			Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+ref)))
		})

		DescribeTable("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnsupported when the destination refuses a tag deletion as unsupported",
			func(code int) {
				h.mirror(withRetention(0))
				ref := h.orphan("old", own)
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", code, nil))
				h.reconcile()

				h.pass()
				h.reconcile()
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
				Expect(events[0].note).To(ContainSubstring(h.destination.Host() + "/" + ref))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			},
			Entry("400 Bad Request", http.StatusBadRequest),
			Entry("405 Method Not Allowed", http.StatusMethodNotAllowed),
		)

		DescribeTable("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnauthorized when the destination refuses the credential of a tag deletion",
			func(code int) {
				h.mirror(withRetention(0))
				ref := h.orphan("old", own)
				h.destination.Intercept(answerDeletion(code, deniedBody))
				h.reconcile()

				h.pass()
				h.reconcile()
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
				Expect(events[0].note).To(ContainSubstring(h.destination.Host() + "/" + ref))
				Expect(events[0].note).To(ContainSubstring(fmt.Sprintf("HTTP %d", code)))
				Expect(events[0].note).To(ContainSubstring(deniedMessage))
				Expect(events[0].note).To(ContainSubstring("may lack the right to delete"))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
				Expect(ready.Message).To(ContainSubstring(fmt.Sprintf("HTTP %d", code)))
				Expect(ready.Message).To(ContainSubstring("may lack the right to delete"))
				Expect(ready.Message).NotTo(ContainSubstring("DENIED"))
				Expect(ready.Message).NotTo(ContainSubstring("deleteByDigest"))
				Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+ref)))
				v, ok := notReadyGauge(kuikv1alpha1.ReasonRegistryDeleteUnauthorized)
				Expect(ok).To(BeTrue())
				Expect(v).To(Equal(1.0))
			},
			Entry("401 Unauthorized", http.StatusUnauthorized),
			Entry("403 Forbidden", http.StatusForbidden),
		)

		It("sets Ready False with reason RegistryDeleteUnsupported when the destination refuses one manage credential and answers 405 to another", func() {
			h.mirror(withRetention(0), func(im *kuikv1alpha1.ImageMirror) {
				im.Spec.Destination.Manage = secretAuth(createTwoCredentials(h.destination.Host()))
			})
			h.orphan("old", own)
			h.destination.Intercept(answerDeletionOf(map[string]int{"reader": http.StatusForbidden, "legacy": http.StatusMethodNotAllowed}, deniedBody))
			h.reconcile()

			h.pass()
			h.reconcile()
			Expect(h.destination.Requests(http.MethodDelete, "")).To(HaveLen(2))
			events := h.recorder.withReason("ImageDeletionFailed")
			Expect(events).To(HaveLen(1))
			Expect(events[0].note).To(ContainSubstring("HTTP 405"))
			ready := h.condition(kuikv1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
		})

		It("carries the HTTP status and the registry's error message in ImageDeletionFailed when the destination refuses a tag deletion as unsupported", func() {
			h.mirror(withRetention(0))
			h.orphan("old", own)
			h.destination.Intercept(answerDeletion(http.StatusMethodNotAllowed, `{"errors":[{"code":"UNSUPPORTED","message":"the operation is unsupported"}]}`))
			h.reconcile()

			h.pass()
			h.reconcile()
			events := h.recorder.withReason("ImageDeletionFailed")
			Expect(events).To(HaveLen(1))
			Expect(events[0].note).To(ContainSubstring("HTTP 405"))
			Expect(events[0].note).To(ContainSubstring("UNSUPPORTED: the operation is unsupported"))
			Expect(events[0].note).NotTo(ContainSubstring("may lack the right to delete"))
		})

		It("cuts the registry's error message at 256 bytes in ImageDeletionFailed, never inside a character, and ends it with an ellipsis", func() {
			h.mirror(withRetention(0))
			h.orphan("old", own)
			// "DENIED: " and 247 letters are 255 bytes: the cut at 256 falls inside the "é".
			kept := strings.Repeat("a", 247)
			h.destination.Intercept(answerDeletion(http.StatusForbidden, `{"errors":[{"code":"DENIED","message":"`+kept+`é and what follows"}]}`))
			h.reconcile()

			h.pass()
			h.reconcile()
			events := h.recorder.withReason("ImageDeletionFailed")
			Expect(events).To(HaveLen(1))
			Expect(events[0].note).To(HaveSuffix("The registry answered: DENIED: " + kept + "..."))
			Expect(utf8.ValidString(events[0].note)).To(BeTrue())
		})

		Context("once the destination refused the credential of a deletion", func() {
			deletes := func() []registrytest.Request {
				return h.destination.Requests(http.MethodDelete, "")
			}
			// refuse makes the destination refuse the credential of every deletion, runs the pass
			// that meets the first refusal, and returns the RequeueAfter of that reconcile.
			refuse := func() time.Duration {
				GinkgoHelper()
				h.destination.Intercept(answerDeletion(http.StatusForbidden, deniedBody))
				h.reconcile()
				h.pass()
				result := h.reconcile()
				Expect(deletes()).To(HaveLen(1))
				return result.RequeueAfter
			}

			It("tries a single deletion 10 seconds after the refusal, doubling the wait after each refused try, up to 5 minutes", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				wait := refuse()
				expected := 10 * time.Second
				for try := 2; try <= 8; try++ {
					Expect(wait).To(Equal(expected), "wait before try %d", try)
					h.clock.Step(expected - time.Second)
					h.reconcile()
					Expect(deletes()).To(HaveLen(try-1), "a DELETE before try %d", try)
					h.clock.Step(time.Second)
					wait = h.reconcile().RequeueAfter
					Expect(deletes()).To(HaveLen(try), "no DELETE at try %d", try)
					expected = min(2*expected, 5*time.Minute)
				}
				Expect(wait).To(Equal(5 * time.Minute))
			})

			It("emits no ImageDeletionFailed again at the refused tries that follow, Ready staying False with reason RegistryDeleteUnauthorized", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				h.clock.Step(10 * time.Second)
				h.reconcile()
				h.clock.Step(20 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(3))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
			})

			It("deletes every due tag and sets Ready back to True once a try is accepted", func() {
				h.mirror(withRetention(0))
				ref := h.orphan("old", own)
				next := h.orphan("older", own)
				refuse()
				Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))

				acceptPushes(h.destination)
				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(h.copied(ref)()).NotTo(Succeed())
				Expect(h.copied(next)()).NotTo(Succeed())
				Expect(h.status().PendingDeletion).To(BeEmpty())
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
			})

			It("sets Ready back to True, before any new try, once a pod runs again the last tag pending deletion the destination refused", func() {
				src := h.source()
				src.Push("acme/job:v1", registrytest.Image())
				image := container{name: appContainer, image: src.Host() + "/acme/job:v1"}
				pod := createPod(h.namespace(), unique("pod"), image)
				h.mirror(withRetention(0))
				h.copyAll(1)
				setPhase(pod, corev1.PodSucceeded)
				h.reconcile()
				Expect(h.status().PendingDeletion).NotTo(BeEmpty())
				refuse()
				Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))

				createPod(h.namespace(), unique("pod"), image)
				h.reconcile()
				Expect(h.status().PendingDeletion).To(BeEmpty())
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				Expect(deletes()).To(HaveLen(1))
			})

			It("emits ImageDeletionFailed again, takes the reason RegistryDeleteUnsupported and waits 10 seconds again when a try is then refused as unsupported", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))

				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				h.clock.Step(20 * time.Second)
				wait := h.reconcile().RequeueAfter
				Expect(deletes()).To(HaveLen(3))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
				Expect(wait).To(Equal(10 * time.Second))
			})

			It("tries at its first pass after a restart without emitting ImageDeletionFailed again, Ready unchanged", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				before := h.condition(kuikv1alpha1.ConditionReady)

				h.restart()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
				Expect(ready).To(Equal(before))
			})
		})

		Context("once the destination refused a deletion as unsupported", func() {
			deletes := func() []registrytest.Request {
				return h.destination.Requests(http.MethodDelete, "")
			}
			// refuse makes the destination refuse every deletion as unsupported, runs the pass
			// that meets the first refusal, and returns the RequeueAfter of that reconcile.
			refuse := func() time.Duration {
				GinkgoHelper()
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				h.reconcile()
				h.pass()
				result := h.reconcile()
				Expect(deletes()).To(HaveLen(1))
				return result.RequeueAfter
			}
			accept := func() {
				h.destination.Intercept(func(http.ResponseWriter, *http.Request) bool { return false })
			}
			// changeSpec makes a new generation of the mirror, excluding an image it never copies.
			changeSpec := func() {
				GinkgoHelper()
				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				im.Spec.ExcludeImages = []string{"example.com/excluded"}
				Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			}

			It("tries a single deletion 10 seconds after the refusal, without waiting for the next destination pass", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				Expect(refuse()).To(Equal(10 * time.Second))

				h.clock.Step(9 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(1))
				h.clock.Step(time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
			})

			It("sends no DELETE at a destination pass that comes before its next try", func() {
				h.mirror(withRetention(0))
				ref := h.orphan("old", own)
				refuse()
				listed := len(h.destination.Requests(http.MethodGet, "/tags/list"))
				pending := h.status().PendingDeletion

				h.passNow()
				h.reconcile()
				Expect(h.destination.Requests(http.MethodGet, "/tags/list")).To(HaveLen(listed + 1))
				Expect(deletes()).To(HaveLen(1))
				Expect(h.status().PendingDeletion).To(Equal(pending))
				Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+ref)))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			})

			It("doubles the wait after each refused try, up to 1 hour", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				wait := refuse()
				expected := 10 * time.Second
				for try := 2; try <= 12; try++ {
					Expect(wait).To(Equal(expected), "wait before try %d", try)
					h.clock.Step(expected - time.Second)
					h.reconcile()
					Expect(deletes()).To(HaveLen(try-1), "a DELETE before try %d", try)
					h.clock.Step(time.Second)
					wait = h.reconcile().RequeueAfter
					Expect(deletes()).To(HaveLen(try), "no DELETE at try %d", try)
					expected = min(2*expected, time.Hour)
				}
				Expect(wait).To(Equal(time.Hour))
			})

			It("tries one due tag per try, and none of the others while that try is refused", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				next := h.orphan("older", own)
				refuse()

				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				h.clock.Step(20 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(3))
				Expect(deletes()[1].Path).To(Equal(deletes()[2].Path))
				Expect(h.copied(next)()).To(Succeed())
				Expect(h.status().PendingDeletion).To(HaveLen(2))
			})

			It("emits no ImageDeletionFailed again at the refused tries that follow, Ready staying False with reason RegistryDeleteUnsupported", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				h.clock.Step(10 * time.Second)
				h.reconcile()
				h.clock.Step(20 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(3))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			})

			It("deletes every due tag once a try is accepted, emitting ImageDeleted for each", func() {
				h.mirror(withRetention(0))
				ref := h.orphan("old", own)
				next := h.orphan("older", own)
				refuse()

				accept()
				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(h.copied(ref)()).NotTo(Succeed())
				Expect(h.copied(next)()).NotTo(Succeed())
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(2))
				Expect(h.status().PendingDeletion).To(BeEmpty())
			})

			It("sets Ready back to True and emits ResourceReady once a try is accepted", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))
				before := len(h.recorder.withReason(condition.EventResourceReady))

				accept()
				h.clock.Step(10 * time.Second)
				h.reconcile()
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
				Expect(h.recorder.withReason(condition.EventResourceReady)).To(HaveLen(before + 1))
			})

			It("emits ImageDeletionFailed and waits 10 seconds again when a refusal follows an accepted try", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				h.clock.Step(10 * time.Second)
				h.reconcile()
				accept()
				h.clock.Step(20 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(3))
				Expect(h.status().PendingDeletion).To(BeEmpty())

				// Found at one pass, newer is due at the next one.
				h.orphan("newer", own)
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				h.pass()
				h.reconcile()
				Expect(deletes()).To(HaveLen(3))
				h.pass()
				wait := h.reconcile().RequeueAfter
				Expect(deletes()).To(HaveLen(4))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
				Expect(wait).To(Equal(10 * time.Second))
				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(5))
			})

			It("tries at once when the spec of the ImageMirror changes", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				h.clock.Step(10 * time.Second)
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))

				changeSpec()
				wait := h.reconcile().RequeueAfter
				Expect(deletes()).To(HaveLen(3))
				Expect(wait).To(Equal(10 * time.Second))
			})

			It("emits ImageDeletionFailed again at the first refusal after cleanup is disabled then enabled again", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()
				setCleanup := func(enabled bool) {
					GinkgoHelper()
					var im kuikv1alpha1.ImageMirror
					Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
					im.Spec.Cleanup.Enabled = new(enabled)
					Expect(k8sClient.Update(ctx, &im)).To(Succeed())
				}
				setCleanup(false)
				h.reconcile()
				setCleanup(true)
				h.reconcile()

				// Disabled, the mirror held no pendingDeletion: old is found again, then due.
				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
			})

			It("tries at its first pass after a restart without emitting ImageDeletionFailed again", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				h.restart()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			})

			It("emits ImageDeletionFailed at the first refusal after a restart when deleteByDigest changed since the refusal Ready reports", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				// The reconciler is down while deleteByDigest is set: Ready still reports a refused
				// tag deletion.
				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				im.Spec.Cleanup.DeleteByDigest = new(true)
				Expect(k8sClient.Update(ctx, &im)).To(Succeed())
				h.restart()
				h.reconcile()
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
			})

			It("emits ImageDeletionFailed at the first tag refusal after a restart when deleteByDigest was disabled since a manifest refusal", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				h.orphan("old", own)
				refuse()
				Expect(h.digestDeletes()).To(HaveLen(1))

				// The reconciler is down while deleteByDigest is unset: Ready still reports a
				// refused manifest deletion.
				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				im.Spec.Cleanup.DeleteByDigest = new(false)
				Expect(k8sClient.Update(ctx, &im)).To(Succeed())
				h.restart()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
			})

			It("emits ImageDeletionFailed at the first refusal after a restart when the spec changed since the refusal Ready reports", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				// The reconciler is down while the spec changes.
				changeSpec()
				h.restart()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
			})

			It("sets Ready back to True after a restart when nothing is pending deletion, despite a refusal Ready still reports", func() {
				h.mirror(withRetention(0))
				h.reconcile()
				// The status write of an accepted deletion was lost: Ready still reports the refusal
				// before it, and nothing is pending deletion.
				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				meta.SetStatusCondition(&im.Status.Conditions, metav1.Condition{
					Type:    kuikv1alpha1.ConditionReady,
					Status:  metav1.ConditionFalse,
					Reason:  kuikv1alpha1.ReasonRegistryDeleteUnsupported,
					Message: "the destination refuses tag deletion: cleanup cannot make progress",
				})
				Expect(k8sClient.Status().Update(ctx, &im)).To(Succeed())
				Expect(h.status().PendingDeletion).To(BeEmpty())

				h.restart()
				h.reconcile()
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			})

			It("emits ImageDeletionFailed at the first refusal after the spec of the ImageMirror changes", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				// destination.path is immutable: any other change starts a new series.
				changeSpec()
				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(2))
			})

			It("makes its next try at once when the refused pass took longer than the wait", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				// The destination refuses every deletion, and holds the listing of the pass until
				// release.
				entered, released := make(chan struct{}), make(chan struct{})
				var enter, done sync.Once
				release := func() { done.Do(func() { close(released) }) }
				DeferCleanup(release)
				var holding atomic.Bool
				h.destination.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
					if holding.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tags/list") {
						enter.Do(func() { close(entered) })
						<-released
						return false
					}
					if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/manifests/") {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return true
					}
					return false
				})
				h.reconcile()

				holding.Store(true)
				h.pass()
				results := make(chan time.Duration, 1)
				go func() {
					defer GinkgoRecover()
					result, err := h.reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: h.name}})
					Expect(err).NotTo(HaveOccurred())
					results <- result.RequeueAfter
				}()
				Eventually(entered).Should(BeClosed())
				h.clock.Step(11 * time.Second)
				holding.Store(false)
				release()
				var wait time.Duration
				Eventually(results).Should(Receive(&wait))
				Expect(deletes()).To(HaveLen(1))
				Expect(wait).To(BeNumerically(">", 0))
				Expect(wait).To(BeNumerically("<", time.Second))

				h.reconcile()
				Expect(deletes()).To(HaveLen(2))
			})

			It("waits for its next try after a try the destination does not answer, as after a refused one", func() {
				h.mirror(withRetention(0))
				h.orphan("old", own)
				refuse()

				h.destination.Intercept(registrytest.Status(http.MethodGet, "/tags/list", http.StatusInternalServerError, nil))
				h.clock.Step(10 * time.Second)
				wait := h.reconcile().RequeueAfter
				listed := len(h.destination.Requests(http.MethodGet, "/tags/list"))
				Expect(wait).To(Equal(20 * time.Second))
				Expect(deletes()).To(HaveLen(1))

				h.clock.Step(time.Second)
				h.reconcile()
				Expect(h.destination.Requests(http.MethodGet, "/tags/list")).To(HaveLen(listed))
				Expect(deletes()).To(HaveLen(1))
			})
		})

		It("deletes nothing and holds nothing in pendingDeletion when cleanup is disabled", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror(func(im *kuikv1alpha1.ImageMirror) {
				disabled := false
				im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: &disabled}
			})
			h.orphan("old", own)
			h.copyAll(1)
			setPhase(pod, corev1.PodFailed)

			h.reconcile()
			h.pass()
			h.reconcile()
			h.pass()
			h.reconcile()
			Expect(h.status().PendingDeletion).To(BeEmpty())
			Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
		})

		It("names cleanup.deleteByDigest in the Ready message while the destination refuses tag deletion", func() {
			h.mirror(withRetention(0))
			h.orphan("old", own)
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
			h.reconcile()

			h.pass()
			h.reconcile()
			ready := h.condition(kuikv1alpha1.ConditionReady)
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			Expect(ready.Message).To(ContainSubstring("cleanup.deleteByDigest: true"))
		})

		It("sends no manifest HEAD for the tag it deletes when deleteByDigest is false", func() {
			h.mirror(withRetention(0))
			ref := h.orphan("old", own)
			h.destination.Reset()
			h.reconcile()

			h.pass()
			h.reconcile()
			Expect(h.tagHeads(ref)).To(BeEmpty())
			Expect(h.digestDeletes()).To(BeEmpty())
			Expect(h.copied(ref)()).NotTo(Succeed())
		})

		Context("with cleanup.deleteByDigest", func() {
			// liveCopy copies acme/app:v1 of a source for a running pod, then writes the tag
			// old_<clusterID> of the same manifest next to it, as a past copy left it. It returns
			// the pod, the destination tag of the copy and the old tag, relative to the destination.
			liveCopy := func(mutate ...func(*kuikv1alpha1.ImageMirror)) (*corev1.Pod, string, string) {
				GinkgoHelper()
				src := h.source()
				img := registrytest.Image()
				src.Push("acme/app:v1", img)
				pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror(mutate...)
				h.copyAll(1)
				copied := destinationTag(src, "acme/app")
				repository, _, _ := strings.Cut(copied, ":v1_")
				old := repository + ":old_" + mirrorClusterID
				h.destination.Push(old, img)
				return pod, copied, old
			}

			It("deletes the manifest of a tag whose retention elapsed by its digest on a destination refusing tag deletion, and emits ImageDeleted", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				manifest := h.manifestOf(ref)
				h.destination.Intercept(refuseTagDeletion(http.StatusBadRequest))
				h.reconcile()

				h.pass()
				h.reconcile()
				Expect(h.manifestGone(manifest)).To(BeTrue())
				Expect(h.copied(ref)()).NotTo(Succeed())
				Expect(h.destination.Requests(http.MethodDelete, "")).To(Equal(h.digestDeletes()))
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(BeEmpty())
				Expect(h.status().PendingDeletion).To(BeEmpty())
			})

			It("counts a tag already gone from the destination as deleted, sending no DELETE, and emits ImageDeleted", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				h.reconcile()
				Expect(h.status().PendingDeletion).To(HaveLen(1))
				h.deleteTag(ref)
				h.destination.Reset()

				h.pass()
				h.reconcile()
				Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(1))
				Expect(h.status().PendingDeletion).To(BeEmpty())
			})

			It("keeps a tag whose manifest another tag of this cluster the live references expect shares, its unusedSince unchanged, with no ImageDeletionFailed, no OrphanTagFound again and Ready left True", func() {
				_, copied, old := liveCopy(withRetention(0), withDeleteByDigest)
				h.pass()
				h.reconcile()
				recorded := h.status().PendingDeletion
				Expect(recorded).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+old)))

				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.copied(old)()).To(Succeed())
				Expect(h.copied(copied)()).To(Succeed())
				Expect(h.status().PendingDeletion).To(Equal(recorded))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(BeEmpty())
				Expect(h.recorder.withReason("OrphanTagFound")).To(HaveLen(1))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			})

			It("keeps a tag whose manifest a tag of this cluster still waiting out its retention shares", func() {
				pod, copied, old := liveCopy(withRetention(90*time.Minute), withDeleteByDigest)
				h.pass()
				h.reconcile()
				// One pass later the copy loses its pod: old is due a pass before it.
				h.pass()
				setPhase(pod, corev1.PodSucceeded)
				h.reconcile()
				Expect(h.status().PendingDeletion).To(HaveLen(2))

				h.pass()
				h.reconcile()
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.copied(old)()).To(Succeed())
				Expect(h.copied(copied)()).To(Succeed())
				Expect(h.status().PendingDeletion).To(ContainElement(HaveField("Ref", h.destination.Host()+"/"+old)))
			})

			It("deletes a kept tag at the first pass after the tag sharing its manifest leaves the expected set, under a retention of 0", func() {
				pod, copied, old := liveCopy(withRetention(0), withDeleteByDigest)
				manifest := h.manifestOf(old)
				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.copied(old)()).To(Succeed())

				setPhase(pod, corev1.PodSucceeded)
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.manifestGone(manifest)).To(BeTrue())
				Expect(h.copied(old)()).NotTo(Succeed())
				Expect(h.copied(copied)()).NotTo(Succeed())
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(2))
				Expect(h.status().PendingDeletion).To(BeEmpty())
			})

			It("deletes the manifest a tag of another cluster shares, which neither holds the deletion nor survives it", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own, "v1_cluster-b")
				manifest := h.manifestOf(ref)
				h.reconcile()

				h.pass()
				h.reconcile()
				Expect(h.manifestGone(manifest)).To(BeTrue())
				Expect(h.copied("mirror/quay.io/acme/old:v1_cluster-b")()).NotTo(Succeed())
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(1))
			})

			It("deletes the shared manifest of tags of this cluster all due in the same pass, and emits ImageDeleted for each tag", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own, "v2_"+mirrorClusterID)
				manifest := h.manifestOf(ref)
				h.reconcile()

				h.pass()
				h.reconcile()
				Expect(h.manifestGone(manifest)).To(BeTrue())
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.recorder.withReason("ImageDeleted")).To(HaveLen(2))
				Expect(h.status().PendingDeletion).To(BeEmpty())
			})

			It("sends no manifest HEAD for its tags in a pass where no deletion is due", func() {
				h.mirror(withDeleteByDigest)
				ref := h.orphan("old", own)
				h.destination.Reset()
				h.reconcile()
				h.pass()
				h.reconcile()

				Expect(h.status().PendingDeletion).To(HaveLen(1))
				Expect(h.tagHeads(ref)).To(BeEmpty())
			})

			It("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnsupported, naming manifest deletion, when the destination refuses the manifest deletion as unsupported, and stops deleting there", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				next := h.orphan("older", own)
				h.destination.Reset()
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				h.reconcile()

				h.pass()
				h.reconcile()
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
				Expect(events[0].note).To(ContainSubstring(h.destination.Host() + "/" + ref))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
				Expect(ready.Message).To(ContainSubstring("manifest deletion"))
				Expect(ready.Message).NotTo(ContainSubstring("deleteByDigest"))
				Expect(h.destination.Requests(http.MethodDelete, "")).To(HaveLen(1))
				Expect(h.tagHeads(next)).To(BeEmpty())
			})

			It("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnauthorized, naming manifest deletion, when the destination refuses the credential of the manifest deletion, and stops deleting there", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				next := h.orphan("older", own)
				h.destination.Reset()
				h.destination.Intercept(answerDeletion(http.StatusForbidden, deniedBody))
				h.reconcile()

				h.pass()
				h.reconcile()
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].note).To(ContainSubstring(h.destination.Host() + "/" + ref))
				Expect(events[0].note).To(ContainSubstring("HTTP 403"))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
				Expect(ready.Message).To(ContainSubstring("manifest deletion"))
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.tagHeads(next)).To(BeEmpty())
			})

			It("waits for its next try the same way once the destination refused the manifest deletion as unsupported", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				h.orphan("old", own)
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				h.reconcile()
				h.pass()
				wait := h.reconcile().RequeueAfter
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(wait).To(Equal(10 * time.Second))

				h.passNow()
				h.reconcile()
				Expect(h.digestDeletes()).To(HaveLen(1))
				h.clock.Step(10 * time.Second)
				wait = h.reconcile().RequeueAfter
				Expect(h.digestDeletes()).To(HaveLen(2))
				Expect(wait).To(Equal(20 * time.Second))
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			})

			It("makes its due try once the copies of the mirror running end, without counting the held try as refused", func() {
				src := h.source()
				src.Push("acme/app:v1", registrytest.Image())
				src.Push("acme/app:v2", registrytest.Image())
				ns := h.namespace()
				createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror(withRetention(0), withDeleteByDigest)
				h.orphan("old", own)
				h.copyAll(1)

				// The destination refuses manifest deletion, and holds the next copy until release.
				entered, released := make(chan struct{}), make(chan struct{})
				var enter, done sync.Once
				release := func() { done.Do(func() { close(released) }) }
				DeferCleanup(release)
				h.destination.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
						enter.Do(func() { close(entered) })
						<-released
						return false
					}
					if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/manifests/") {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return true
					}
					return false
				})
				h.pass()
				h.reconcile()
				Expect(h.digestDeletes()).To(HaveLen(1))

				// The copy of v2 runs when the next try is due: the try waits for it.
				createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v2"})
				h.reconcile()
				h.window()
				Eventually(entered).Should(BeClosed())
				h.reconcile()
				Expect(h.digestDeletes()).To(HaveLen(1))

				release()
				var wait time.Duration
				Eventually(func() int {
					wait = h.reconcile().RequeueAfter
					return len(h.digestDeletes())
				}).Should(Equal(2))
				// The held try counted for nothing: the try made is the second one.
				Expect(wait).To(Equal(20 * time.Second))
			})

			It("emits ImageDeletionFailed, keeps the entry in pendingDeletion and leaves Ready True when the manifest deletion fails with a 5xx", func() {
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/sha256:", http.StatusInternalServerError, nil))
				h.reconcile()

				h.pass()
				h.reconcile()
				Expect(h.digestDeletes()).NotTo(BeEmpty())
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+ref)))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			})

			It("emits ImageDeletionFailed, keeps the entry in pendingDeletion and leaves Ready True when the HEAD of a guard tag fails", func() {
				h.mirror(withRetention(90*time.Minute), withDeleteByDigest)
				ref := h.orphan("old", own)
				h.reconcile()
				// A tag found a pass later, waiting out its retention when old is due.
				repository, _, _ := strings.Cut(ref, ":")
				newer := repository + ":newer_" + mirrorClusterID
				h.destination.Push(newer, registrytest.Image())
				h.destination.Reset()
				h.pass()
				h.reconcile()
				h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/newer_", http.StatusInternalServerError, nil))

				h.pass()
				h.reconcile()
				Expect(h.tagHeads(newer)).NotTo(BeEmpty())
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.copied(ref)()).To(Succeed())
				Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
				Expect(h.status().PendingDeletion).To(ContainElement(HaveField("Ref", h.destination.Host()+"/"+ref)))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			})

			It("sends no HEAD and no DELETE while cleanup is disabled", func() {
				h.mirror(func(im *kuikv1alpha1.ImageMirror) {
					im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: new(false), DeleteByDigest: new(true)}
				})
				ref := h.orphan("old", own)
				h.destination.Reset()
				h.reconcile()
				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()

				Expect(h.tagHeads(ref)).To(BeEmpty())
				Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
			})

			It("holds its deletions while a copy of the mirror runs, then makes them once that copy ends, without another pass", func() {
				src := h.source()
				src.Push("acme/app:v1", registrytest.Image())
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.mirror(withRetention(0), withDeleteByDigest)
				ref := h.orphan("old", own)
				manifest := h.manifestOf(ref)
				entered, release := h.blockOn(http.MethodPut, "/manifests/")
				h.reconcile()
				h.window()
				Eventually(entered).Should(BeClosed())

				h.pass()
				h.reconcile()
				Expect(h.copied(ref)()).To(Succeed())
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.status().PendingDeletion).To(ContainElement(HaveField("Ref", h.destination.Host()+"/"+ref)))

				release()
				Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
				Eventually(func() bool {
					h.reconcile()
					return h.manifestGone(manifest)
				}).Should(BeTrue())
				Expect(h.status().PendingDeletion).NotTo(ContainElement(HaveField("Ref", h.destination.Host()+"/"+ref)))
			})

			It("keeps a due tag sharing its manifest with an expected tag not copied yet, whose copy then uploads no blob", func() {
				_, copied, old := liveCopy(withRetention(0), withDeleteByDigest)
				h.pass()
				h.reconcile()
				Expect(h.status().PendingDeletion).To(ConsistOf(HaveField("Ref", h.destination.Host()+"/"+old)))
				// The tag of the copy goes, its manifest stays: the mirror knows its digest.
				h.deleteTag(copied)

				// old is due from now on, while no window is: the tag waits to be written back.
				h.clock.Step(30 * time.Second)
				h.destination.Reset()
				h.passNow()
				h.reconcile()
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.copied(old)()).To(Succeed())

				h.clock.Step(30 * time.Second)
				Eventually(h.copied(copied)).Should(Succeed())
				Expect(h.destination.Requests(http.MethodPost, "/blobs/uploads/")).To(BeEmpty())
			})

			It("reads the tag two expected references share at different digests rather than trusting either, and keeps a due tag sharing its manifest", func() {
				src := h.source()
				current, older := registrytest.Image(), registrytest.Image()
				src.Push("acme/app:v1", current)
				pinned := src.Push("acme/app:older", older)
				h.mirror(withRetention(0), withDeleteByDigest)
				repository := strings.TrimSuffix(destinationTag(src, "acme/app"), ":v1_"+mirrorClusterID)
				// Another cluster holds the older manifest: the pinned reference is there, never copied.
				h.destination.Push(repository+":v1_cluster-b", older)
				h.inventory(h.destinationRepository(src, "acme/app"))
				ns := h.namespace()
				createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1@" + pinned.String()})
				h.copyAll(1)
				copied := destinationTag(src, "acme/app")
				currentDigest, err := current.Digest()
				Expect(err).NotTo(HaveOccurred())
				Expect(h.destination.Head(copied)).To(HaveField("Digest", currentDigest))

				old := repository + ":old_" + mirrorClusterID
				h.destination.Push(old, current)
				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.digestDeletes()).To(BeEmpty())
				Expect(h.copied(copied)()).To(Succeed())
				Expect(h.copied(old)()).To(Succeed())
			})

			It("sets Ready back to True once deleteByDigest is set after a refused tag deletion, its only due tag kept by the guard", func() {
				_, _, old := liveCopy(withRetention(0))
				h.destination.Intercept(refuseTagDeletion(http.StatusBadRequest))
				h.pass()
				h.reconcile()
				h.pass()
				h.reconcile()
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionFalse))

				var im kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
				im.Spec.Cleanup.DeleteByDigest = new(true)
				Expect(k8sClient.Update(ctx, &im)).To(Succeed())
				h.pass()
				h.reconcile()
				Expect(h.copied(old)()).To(Succeed())
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
			})

			It("starts no copy of the mirror while it deletes by digest", func() {
				src := h.source()
				src.Push("acme/app:v1", registrytest.Image())
				h.mirror(withRetention(0), withDeleteByDigest)
				h.orphan("old", own)
				h.reconcile()
				// old is due from now on, while neither a destination pass nor a copy window is: a
				// window opening now could start the copy before the deletion.
				h.clock.Step(30 * time.Second)
				createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
				h.reconcile()
				Expect(h.digestDeletes()).To(BeEmpty())

				entered, release := h.blockOn(http.MethodDelete, "/manifests/sha256:")
				h.passNow()
				swept := make(chan struct{})
				go func() {
					defer GinkgoRecover()
					defer close(swept)
					h.reconcile()
				}()
				Eventually(entered).Should(BeClosed())
				h.window()
				Consistently(h.copied(destinationTag(src, "acme/app"))).WithTimeout(time.Second).ShouldNot(Succeed())

				release()
				Eventually(swept).Should(BeClosed())
				h.reconcile()
				h.window()
				Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
			})
		})
	})

	Describe("its finalizer", func() {
		// stored reads the mirror as the API server stores it: a typed read would parse
		// retention and hide how it is written.
		stored := func() *unstructured.Unstructured {
			GinkgoHelper()
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(kuikv1alpha1.GroupVersion.WithKind(routing.KindImageMirror))
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, obj)).To(Succeed())
			return obj
		}
		retention := func(obj *unstructured.Unstructured) string {
			GinkgoHelper()
			value, found, err := unstructured.NestedString(obj.Object, "spec", "cleanup", "retention")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			return value
		}

		It("adds its finalizer without rewriting the spec: generation and cleanup.retention stay as written", func() {
			h.mirror()
			before := stored()
			Expect(retention(before)).To(Equal("168h"))

			h.reconcile()
			after := stored()
			Expect(after.GetFinalizers()).To(ContainElement(mirrorFinalizer))
			Expect(after.GetGeneration()).To(Equal(before.GetGeneration()))
			Expect(retention(after)).To(Equal("168h"))
		})

		It("releases its finalizer without rewriting the spec: generation and cleanup.retention stay as written", func() {
			const hold = "test.kuik.enix.io/hold"
			h.mirror()
			h.reconcile()
			// A second finalizer keeps the mirror readable once kuik releases its own.
			held := stored()
			original := held.DeepCopy()
			held.SetFinalizers(append(held.GetFinalizers(), hold))
			Expect(k8sClient.Patch(ctx, held, client.MergeFrom(original))).To(Succeed())
			DeferCleanup(func() {
				obj := stored()
				original := obj.DeepCopy()
				obj.SetFinalizers(nil)
				Expect(k8sClient.Patch(ctx, obj, client.MergeFrom(original))).To(Succeed())
			})
			Expect(k8sClient.Delete(ctx, &kuikv1alpha1.ImageMirror{ObjectMeta: metav1.ObjectMeta{Name: h.name}})).To(Succeed())
			before := stored()
			Expect(before.GetFinalizers()).To(ContainElement(mirrorFinalizer))

			h.reconcile()
			after := stored()
			Expect(after.GetFinalizers()).To(ConsistOf(hold))
			Expect(after.GetGeneration()).To(Equal(before.GetGeneration()))
			Expect(retention(after)).To(Equal("168h"))
		})
	})

	Describe("deleting the ImageMirror", func() {
		var (
			src      *registrytest.Registry
			ns       string
			mirrored string
		)
		// routedToCopy copies acme/app:v1 of src, then runs a pod routed to the copy.
		routedToCopy := func(mutate ...func(*kuikv1alpha1.ImageMirror)) *corev1.Pod {
			GinkgoHelper()
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			ns = h.namespace()
			first := createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(mutate...)
			h.copyAll(1)
			Expect(k8sClient.Delete(ctx, first)).To(Succeed())
			mirrored = h.destination.Host() + "/" + destinationTag(src, "acme/app")
			return createPod(ns, unique("pod"), container{name: appContainer, image: mirrored, rewrite: &podrecord.Rewrite{
				By: routing.KindImageMirror + "/" + h.name, Origin: src.Host() + "/acme/app:v1", RewrittenTo: mirrored,
				Policy: string(kuikv1alpha1.RewritePolicyAlways),
			}})
		}
		deleteMirror := func() {
			GinkgoHelper()
			Expect(k8sClient.Delete(ctx, &kuikv1alpha1.ImageMirror{ObjectMeta: metav1.ObjectMeta{Name: h.name}})).To(Succeed())
		}
		gone := func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &kuikv1alpha1.ImageMirror{})
			return apierrors.IsNotFound(err)
		}

		It("copies no image it owed before its deletion while its finalizer holds it", func() {
			routedToCopy()
			src.Push("acme/tool:v1", registrytest.Image())
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/tool:v1"})
			h.reconcile()
			// A destination refusing tag deletion holds the mirror.
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
			deleteMirror()

			h.reconcile()
			Expect(gone()).To(BeFalse())
			for range 3 {
				h.window()
				Consistently(h.copied(destinationTag(src, "acme/tool"))).WithTimeout(time.Second).ShouldNot(Succeed())
			}
		})

		It("waits for a copy still running when it is deleted, then deletes the tag that copy wrote", func() {
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			// The copy holds on its manifest push until released.
			entered, release := make(chan struct{}), make(chan struct{})
			var enter, done sync.Once
			unblock := func() { done.Do(func() { close(release) }) }
			DeferCleanup(unblock)
			h.destination.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") {
					enter.Do(func() { close(entered) })
					<-release
				}
				return false
			})
			h.mirror()
			h.reconcile()
			h.window()
			Eventually(entered).Should(BeClosed())

			deleteMirror()
			h.reconcile()
			Expect(gone()).To(BeFalse())
			blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
			Expect(blocked).NotTo(BeNil())
			Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
			Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonCopiesInFlight))
			unblock()
			Eventually(func() bool {
				h.reconcile()
				return gone()
			}).Should(BeTrue())
			Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
		})

		Context("while live pods run its copies", func() {
			// moreCopies runs n more pods on the copy routedToCopy made, and returns them.
			moreCopies := func(n int) []*corev1.Pod {
				GinkgoHelper()
				pods := make([]*corev1.Pod, 0, n)
				for range n {
					pods = append(pods, createPod(ns, unique("pod"), container{name: appContainer, image: mirrored}))
				}
				return pods
			}
			// held returns the lines of logs that report the hold.
			held := func(lines []map[string]any) []map[string]any {
				var found []map[string]any
				for _, line := range lines {
					if line["msg"] == msgHeldWaitingForPods {
						found = append(found, line)
					}
				}
				return found
			}

			It("holds its finalizer and deletes nothing while a live pod pulling its copy IfNotPresent runs one of its destination references", func() {
				pod := routedToCopy()
				Expect(pod.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeFalse())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
			})

			It("a mirror held by its finalizer after a restart exports the gauge from status.selfChecked", func() {
				pod := routedToCopy()
				h.reconcile()
				before := h.status().SelfChecked
				Expect(before).NotTo(BeNil())
				deleteMirror()

				h.restart()
				h.reconcile()
				Expect(gone()).To(BeFalse())
				selfChecked := map[string]string{labelKind: routing.KindImageMirror, labelName: h.name}
				v, ok := gauge(h.metrics, "kuik_mirror_self_checked_timestamp_seconds", selfChecked)
				Expect(ok).To(BeTrue())
				Expect(v).To(BeNumerically("==", float64(before.Unix())))

				// Released, the mirror leaves no series behind.
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				Eventually(func() bool {
					h.reconcile()
					return gone()
				}).Should(BeTrue())
				_, ok = gauge(h.metrics, "kuik_mirror_self_checked_timestamp_seconds", selfChecked)
				Expect(ok).To(BeFalse())
			})

			It("sets DeletionBlocked True with reason PodsRunningCopies, naming how many live pods hold it and up to 5 of them, and leaves Ready as it was", func() {
				pods := append([]*corev1.Pod{routedToCopy()}, moreCopies(5)...)
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeFalse())
				blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
				Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonPodsRunningCopies))
				Expect(blocked.Message).To(HavePrefix("6 live pods "))
				Expect(blocked.Message).To(ContainSubstring("pull Secret"))
				Expect(blocked.Message).To(ContainSubstring("rollout restart"))
				named := 0
				for _, pod := range pods {
					if strings.Contains(blocked.Message, pod.Namespace+"/"+pod.Name) {
						named++
					}
				}
				Expect(named).To(Equal(5))
				Expect(h.condition(kuikv1alpha1.ConditionReady).Status).To(Equal(metav1.ConditionTrue))
				Expect(h.recorder.withReason(condition.EventResourceNotReady)).To(BeEmpty())
			})

			It("gives DeletionBlocked the reason of the next hold once the pods are gone", func() {
				pod := routedToCopy()
				deleteMirror()
				h.reconcile()
				Expect(h.condition(kuikv1alpha1.ConditionDeletionBlocked)).To(HaveField("Reason", kuikv1alpha1.ReasonPodsRunningCopies))

				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
				h.reconcile()
				Expect(gone()).To(BeFalse())
				blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
				Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonDestinationRefusedDeletion))
			})

			It("emits a Normal WaitingForPods event naming the count when the hold starts and when the count changes, not at each try", func() {
				routedToCopy()
				other := moreCopies(1)[0]
				deleteMirror()

				h.reconcile()
				h.reconcile()
				events := h.recorder.withReason("WaitingForPods")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeNormal))
				Expect(events[0].note).To(HavePrefix("2 live pods "))
				Expect(events[0].note).To(ContainSubstring("pull Secret"))

				Expect(k8sClient.Delete(ctx, other)).To(Succeed())
				h.reconcile()
				events = h.recorder.withReason("WaitingForPods")
				Expect(events).To(HaveLen(2))
				Expect(events[1].note).To(HavePrefix("1 live pod "))
				Expect(gone()).To(BeFalse())
			})

			It("logs at Info when the hold starts or its count changes, with the count and up to 5 pods, not at each try", func() {
				routedToCopy()
				others := moreCopies(5)
				deleteMirror()

				lines := held(h.reconcileLogged())
				Expect(lines).To(HaveLen(1))
				Expect(lines[0]).To(HaveKeyWithValue("level", "info"))
				Expect(lines[0]).To(HaveKeyWithValue("count", 6.0))
				Expect(lines[0]).To(HaveKeyWithValue("pods", HaveLen(5)))

				Expect(held(h.reconcileLogged())).To(BeEmpty())

				Expect(k8sClient.Delete(ctx, others[0])).To(Succeed())
				lines = held(h.reconcileLogged())
				Expect(lines).To(HaveLen(1))
				Expect(lines[0]).To(HaveKeyWithValue("count", 5.0))
			})

			It("announces the hold again neither by event nor by log after a restart while the count is unchanged", func() {
				routedToCopy()
				deleteMirror()
				h.reconcile()
				Expect(h.recorder.withReason("WaitingForPods")).To(HaveLen(1))

				h.restart()
				Expect(held(h.reconcileLogged())).To(BeEmpty())
				Expect(h.recorder.withReason("WaitingForPods")).To(HaveLen(1))
				Expect(gone()).To(BeFalse())
			})

			It("deletes the tags of this cluster, leaving the other clusters' tags, once no pod runs one of its destination references, then releases its finalizer", func() {
				pod := routedToCopy()
				h.destination.Push(strings.TrimSuffix(destinationTag(src, "acme/app"), mirrorClusterID)+"cluster-b", registrytest.Image())
				deleteMirror()
				h.reconcile()
				Expect(gone()).To(BeFalse())

				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.reconcile()
				Expect(gone()).To(BeTrue())
				Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
				Expect(h.copied(strings.TrimSuffix(destinationTag(src, "acme/app"), mirrorClusterID) + "cluster-b")()).To(Succeed())
			})

			It("releases its finalizer without deleting anything when cleanup is disabled, once no pod runs one of its destination references", func() {
				pod := routedToCopy(func(im *kuikv1alpha1.ImageMirror) {
					disabled := false
					im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: &disabled}
				})
				deleteMirror()
				h.reconcile()
				Expect(gone()).To(BeFalse())

				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.reconcile()
				Expect(gone()).To(BeTrue())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
			})

			It("is woken by an event of a pod it does not select once deleted, since such a pod may run its copies", func() {
				h.mirror()
				h.reconcile()
				deleteMirror()
				outside := unique("ns")
				createNamespace(outside, nil)
				pod := createPod(outside, unique("pod"), container{name: appContainer, image: h.destination.Host() + "/mirror/acme/app:v1"})

				Expect(h.reconciler.mirrorsSelecting(ctx, pod)).To(ContainElement(reconcile.Request{NamespacedName: types.NamespacedName{Name: h.name}}))
			})
		})

		It("holds its finalizer while the manage secretRef cannot be read, with DeletionBlocked True and reason ManageCredentialUnreadable", func() {
			manage := unique("manage")
			createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
			pod := routedToCopy(func(im *kuikv1alpha1.ImageMirror) { im.Spec.Destination.Manage = secretAuth(manage) })
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: manage}})).To(Succeed())
			deleteMirror()

			h.reconcile()
			Expect(gone()).To(BeFalse())
			Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
			blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
			Expect(blocked).NotTo(BeNil())
			Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
			Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonManageCredentialUnreadable))
			Expect(blocked.Message).To(ContainSubstring(manage))
		})

		DescribeTable("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnsupported, once in its status, while the destination refuses its tag deletion as unsupported",
			func(code int) {
				pod := routedToCopy()
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", code, nil))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeFalse())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
				Expect(events[0].note).To(ContainSubstring(mirrored))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
				Expect(ready.Message).To(ContainSubstring("cleanup.enabled: false"))
				blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
				Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonDestinationRefusedDeletion))
				Expect(blocked.Message).To(ContainSubstring("cleanup.enabled: false"))
				Expect(h.recorder.withReason(condition.EventResourceNotReady)).To(HaveLen(1))
				v, ok := notReadyGauge(kuikv1alpha1.ReasonRegistryDeleteUnsupported)
				Expect(ok).To(BeTrue())
				Expect(v).To(Equal(1.0))

				var held kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &held)).To(Succeed())
				h.reconcile()
				Expect(gone()).To(BeFalse())
				var again kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &again)).To(Succeed())
				Expect(again.ResourceVersion).To(Equal(held.ResourceVersion))
				Expect(h.recorder.withReason(condition.EventResourceNotReady)).To(HaveLen(1))
			},
			Entry("400 Bad Request", http.StatusBadRequest),
			Entry("405 Method Not Allowed", http.StatusMethodNotAllowed),
		)

		DescribeTable("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnauthorized, once in its status, while the destination refuses the credential of its tag deletion",
			func(code int) {
				pod := routedToCopy()
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Intercept(answerDeletion(code, deniedBody))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeFalse())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].eventType).To(Equal(corev1.EventTypeWarning))
				Expect(events[0].note).To(ContainSubstring(mirrored))
				Expect(events[0].note).To(ContainSubstring(fmt.Sprintf("HTTP %d", code)))
				Expect(events[0].note).To(ContainSubstring(deniedMessage))
				Expect(events[0].note).To(ContainSubstring("may lack the right to delete"))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
				Expect(ready.Message).To(ContainSubstring(fmt.Sprintf("HTTP %d", code)))
				Expect(ready.Message).To(ContainSubstring("cleanup.enabled: false"))
				Expect(ready.Message).NotTo(ContainSubstring("DENIED"))
				Expect(ready.Message).NotTo(ContainSubstring("deleteByDigest"))
				blocked := h.condition(kuikv1alpha1.ConditionDeletionBlocked)
				Expect(blocked).NotTo(BeNil())
				Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
				Expect(blocked.Reason).To(Equal(kuikv1alpha1.ReasonDestinationRefusedDeletion))
				Expect(blocked.Message).To(Equal(ready.Message))
				Expect(h.recorder.withReason(condition.EventResourceNotReady)).To(HaveLen(1))
				v, ok := notReadyGauge(kuikv1alpha1.ReasonRegistryDeleteUnauthorized)
				Expect(ok).To(BeTrue())
				Expect(v).To(Equal(1.0))

				var held kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &held)).To(Succeed())
				h.reconcile()
				Expect(gone()).To(BeFalse())
				var again kuikv1alpha1.ImageMirror
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &again)).To(Succeed())
				Expect(again.ResourceVersion).To(Equal(held.ResourceVersion))
				Expect(h.recorder.withReason(condition.EventResourceNotReady)).To(HaveLen(1))
			},
			Entry("401 Unauthorized", http.StatusUnauthorized),
			Entry("403 Forbidden", http.StatusForbidden),
		)

		It("tries again within 5 minutes while the destination refuses the credential of its tag deletion, and releases its finalizer once the destination accepts it", func() {
			pod := routedToCopy()
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			h.destination.Intercept(answerDeletion(http.StatusForbidden, deniedBody))
			deleteMirror()

			var wait time.Duration
			for range 8 {
				wait = h.reconcile().RequeueAfter
			}
			Expect(gone()).To(BeFalse())
			Expect(wait).To(Equal(5 * time.Minute))

			acceptPushes(h.destination)
			h.reconcile()
			Expect(gone()).To(BeTrue())
			Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
		})

		It("sets Ready False with reason RegistryDeleteUnauthorized, naming manifest deletion, while the destination refuses the credential of the manifest deletion of a deleted mirror", func() {
			pod := routedToCopy(withDeleteByDigest)
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			h.destination.Intercept(answerDeletion(http.StatusForbidden, deniedBody))
			deleteMirror()

			h.reconcile()
			Expect(gone()).To(BeFalse())
			Expect(h.recorder.withReason("ImageDeletionFailed")).To(HaveLen(1))
			ready := h.condition(kuikv1alpha1.ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnauthorized))
			Expect(ready.Message).To(ContainSubstring("manifest deletion"))
			Expect(ready.Message).To(ContainSubstring("cleanup.enabled: false"))
		})

		It("releases its finalizer, leaving its tags, once cleanup.enabled is set to false while the destination refuses tag deletion", func() {
			pod := routedToCopy()
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
			deleteMirror()
			h.reconcile()
			Expect(gone()).To(BeFalse())

			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			disabled := false
			im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: &disabled}
			Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			h.reconcile()
			Expect(gone()).To(BeTrue())
			Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
		})

		It("names cleanup.deleteByDigest in the Ready message of a mirror its destination holds by refusing tag deletion", func() {
			pod := routedToCopy()
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusBadRequest, nil))
			deleteMirror()

			h.reconcile()
			Expect(gone()).To(BeFalse())
			ready := h.condition(kuikv1alpha1.ConditionReady)
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
			Expect(ready.Message).To(ContainSubstring("cleanup.enabled: false"))
			Expect(ready.Message).To(ContainSubstring("cleanup.deleteByDigest: true"))
		})

		Context("with cleanup.deleteByDigest", func() {
			It("deletes the manifests of its tags by digest on a destination refusing tag deletion, then releases its finalizer", func() {
				pod := routedToCopy(withDeleteByDigest)
				manifest := h.manifestOf(destinationTag(src, "acme/app"))
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Intercept(refuseTagDeletion(http.StatusBadRequest))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeTrue())
				Expect(h.manifestGone(manifest)).To(BeTrue())
				Expect(h.copied(destinationTag(src, "acme/app"))()).NotTo(Succeed())
				Expect(h.digestDeletes()).To(HaveLen(1))
				Expect(h.destination.Requests(http.MethodDelete, "")).To(Equal(h.digestDeletes()))
			})

			It("deletes a tag and the anchor sharing its manifest, the second already gone, then releases its finalizer", func() {
				src = h.source()
				digest := src.Push("acme/app:v1", registrytest.Image())
				pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1@" + digest.String()})
				h.mirror(withDeleteByDigest)
				h.copyAll(1)
				tag := destinationTag(src, "acme/app")
				repository, _, _ := strings.Cut(tag, ":v1_")
				anchor := repository + ":" + strings.Replace(digest.String(), ":", "-", 1) + "_" + mirrorClusterID
				Expect(h.copied(anchor)()).To(Succeed())
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeTrue())
				Expect(h.copied(tag)()).NotTo(Succeed())
				Expect(h.copied(anchor)()).NotTo(Succeed())
				Expect(h.digestDeletes()).To(HaveLen(1))
			})

			It("emits ImageDeletionFailed and sets Ready False with reason RegistryDeleteUnsupported, naming manifest deletion, while the destination refuses manifest deletion", func() {
				pod := routedToCopy(withDeleteByDigest)
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Intercept(registrytest.Status(http.MethodDelete, "/manifests/", http.StatusMethodNotAllowed, nil))
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeFalse())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
				events := h.recorder.withReason("ImageDeletionFailed")
				Expect(events).To(HaveLen(1))
				Expect(events[0].note).To(ContainSubstring(mirrored))
				ready := h.condition(kuikv1alpha1.ConditionReady)
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonRegistryDeleteUnsupported))
				Expect(ready.Message).To(ContainSubstring("manifest deletion"))
				Expect(ready.Message).To(ContainSubstring("cleanup.enabled: false"))
				Expect(ready.Message).NotTo(ContainSubstring("deleteByDigest"))
			})

			It("releases its finalizer, leaving its tags, while cleanup is disabled", func() {
				pod := routedToCopy(func(im *kuikv1alpha1.ImageMirror) {
					im.Spec.Cleanup = &kuikv1alpha1.Cleanup{Enabled: new(false), DeleteByDigest: new(true)}
				})
				Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
				h.destination.Reset()
				deleteMirror()

				h.reconcile()
				Expect(gone()).To(BeTrue())
				Expect(h.tagHeads(destinationTag(src, "acme/app"))).To(BeEmpty())
				Expect(h.destination.Requests(http.MethodDelete, "")).To(BeEmpty())
				Expect(h.copied(destinationTag(src, "acme/app"))()).To(Succeed())
			})
		})

		It("drops the Scan series of its destination host once released", func() {
			h.mirror()
			h.reconcile()
			Expect(h.scanned()).To(BeTrue())

			deleteMirror()
			h.reconcile()
			Expect(gone()).To(BeTrue())
			Expect(h.scanned()).To(BeFalse())
		})

		It("removes the series of a deleted mirror", func() {
			h.mirror(withCredentials(unique("missing"), unique("missing")))
			h.reconcile()
			_, ok := notReadyGauge(kuikv1alpha1.ReasonSecretNotFound)
			Expect(ok).To(BeTrue())

			deleteMirror()
			h.reconcile()
			Expect(gone()).To(BeTrue())
			h.reconcile()
			_, ok = notReadyGauge(kuikv1alpha1.ReasonSecretNotFound)
			Expect(ok).To(BeFalse())
			_, ok = gauge(h.metrics, "kuik_mirror_self_checked_timestamp_seconds", map[string]string{labelKind: routing.KindImageMirror, labelName: h.name})
			Expect(ok).To(BeFalse())
		})
	})

	Describe("restarting", func() {
		var (
			src      *registrytest.Registry
			original v1.Image
		)
		// failingAndDrifted copies acme/app:v1 of src under Warn, moves its upstream tag off the
		// original copied, and runs acme/gone:v1, which src lacks, until both show in the status.
		failingAndDrifted := func() {
			GinkgoHelper()
			src = h.source()
			original = registrytest.Image()
			src.Push("acme/app:v1", original)
			createPod(h.namespace(), unique("pod"),
				container{name: appContainer, image: src.Host() + "/acme/app:v1"},
				container{name: "missing", image: src.Host() + "/acme/gone:v1"},
			)
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			h.windowsUntil(func() bool {
				return h.copied(destinationTag(src, "acme/app"))() == nil && len(h.status().FailedImageCopies) == 1
			})
			src.Push("acme/app:v1", registrytest.Image())
			h.windowsUntil(func() bool { return len(h.status().DriftedImages) == 1 })
		}

		It("keeps the failing and drifted images, their since and their counts, and announces none of them again", func() {
			failingAndDrifted()
			before := h.status()

			h.restart()
			h.reconcile()
			after := h.status()
			Expect(after.FailedImageCopies).To(ConsistOf(HaveField("Since", before.FailedImageCopies[0].Since)))
			Expect(after.DriftedImages).To(ConsistOf(HaveField("Since", before.DriftedImages[0].Since)))
			Expect(after.Images.Copy.MissingSource).To(Equal(int32(1)))
			Expect(after.Images.Copy.Drifted).To(Equal(int32(1)))

			for range 3 {
				h.window()
				h.reconcile()
			}
			Expect(h.recorder.withReason("ImageUnrecoverable")).To(HaveLen(1))
			Expect(h.recorder.withReason("CopyOutOfDate")).To(HaveLen(1))
		})

		It("clears a failing or drifted image kept over a restart once the loops see it fixed", func() {
			failingAndDrifted()
			h.restart()
			h.reconcile()

			src.Push("acme/gone:v1", registrytest.Image())
			src.Push("acme/app:v1", original)
			h.windowsUntil(func() bool {
				status := h.status()
				return len(status.FailedImageCopies) == 0 && len(status.DriftedImages) == 0
			})
		})

		It("keeps a drifted image over a restart whose first pass is interrupted, and announces it no more", func() {
			failingAndDrifted()
			before := h.status().DriftedImages[0]

			h.restart()
			h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
			h.reconcile()
			// Back before any window opens: the pass, still due, finds the copy again.
			acceptPushes(h.destination)
			h.reconcile()
			h.windowsUntil(func() bool { return len(h.status().DriftedImages) == 1 })
			Expect(h.status().DriftedImages[0].Since).To(Equal(before.Since))
			Expect(h.recorder.withReason("CopyOutOfDate")).To(HaveLen(1))
		})

		It("never moves a drifted tag under Warn when the first pass after a restart is interrupted", func() {
			failingAndDrifted()
			descriptor, err := h.destination.Head(destinationTag(src, "acme/app"))
			Expect(err).NotTo(HaveOccurred())
			copiedDigest := descriptor.Digest
			appTag := func() v1.Hash {
				d, err := h.destination.Head(destinationTag(src, "acme/app"))
				Expect(err).NotTo(HaveOccurred())
				return d.Digest
			}

			h.restart()
			h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
			h.reconcile()
			// The destination answers again before the next pass: a window opens first.
			acceptPushes(h.destination)
			h.window()
			Consistently(appTag).WithTimeout(time.Second).Should(Equal(copiedDigest))

			h.reconcile()
			h.window()
			Consistently(appTag).WithTimeout(time.Second).Should(Equal(copiedDigest))
		})

		It("copies an image missing from the destination once the first pass after a restart completes", func() {
			src = h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.copyAll(1)
			h.deleteManifest(destinationTag(src, "acme/app"))

			h.restart()
			h.destination.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusInternalServerError, nil))
			h.reconcile()
			acceptPushes(h.destination)
			// An interrupted pass runs again one mirror.destinationScan.interval later.
			h.pass()
			h.reconcile()
			h.window()
			Eventually(h.copied(destinationTag(src, "acme/app"))).Should(Succeed())
		})

		It("drops a failure kept over a restart once a pass finds the image at the destination", func() {
			failingAndDrifted()
			h.destination.Push(destinationTag(src, "acme/gone"), registrytest.Image())
			h.inventory(h.destinationRepository(src, "acme/gone"))

			h.restart()
			h.reconcile()
			Expect(h.status().FailedImageCopies).To(BeEmpty())
		})
	})

	Describe("the routing side", func() {
		// routedPod is a pod in a selected namespace with one container the mirror rewrote and
		// one no candidate could serve.
		routedPod := func() {
			mirrored := h.destination.Host() + "/mirror/quay.io/thanos/thanos:v0.42.2_" + mirrorClusterID
			createPod(h.namespace(), unique("pod"),
				container{name: "thanos", image: mirrored, rewrite: &podrecord.Rewrite{
					By: routing.KindImageMirror + "/" + h.name, Origin: thanosImage, RewrittenTo: mirrored,
					Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
				}},
				container{name: "gone", image: "quay.io/acme/gone:1.0", offering: []string{routing.KindImageMirror + "/" + h.name}},
			)
		}

		It("leaves out of containers.tracked a container whose image matches excludeImages", func() {
			h.mirror(func(im *kuikv1alpha1.ImageMirror) { im.Spec.ExcludeImages = []string{"quay.io/acme/**"} })
			createPod(h.namespace(), unique("pod"),
				container{name: appContainer, image: thanosImage},
				container{name: "excluded", image: "quay.io/acme/excluded:1.0"},
			)
			h.reconcile()
			Expect(*h.status().Containers).To(Equal(kuikv1alpha1.ContainerCounts{Tracked: 1, Untouched: 1}))
		})

		It("leaves out of containers.tracked a container whose image is under its own destination", func() {
			h.mirror()
			createPod(h.namespace(), unique("pod"),
				container{name: appContainer, image: thanosImage},
				container{name: "on-destination", image: h.destination.Host() + "/mirror/quay.io/acme/app:1.0"},
			)
			h.reconcile()
			Expect(*h.status().Containers).To(Equal(kuikv1alpha1.ContainerCounts{Tracked: 1, Untouched: 1}))
		})

		It("keeps in containers.tracked a container it rewrote to a reference under its own destination", func() {
			h.mirror()
			mirrored := h.destination.Host() + "/mirror/quay.io/thanos/thanos:v0.42.2_" + mirrorClusterID
			createPod(h.namespace(), unique("pod"),
				container{name: "rewritten", image: mirrored, rewrite: &podrecord.Rewrite{
					By: routing.KindImageMirror + "/" + h.name, Origin: thanosImage, RewrittenTo: mirrored,
					Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
				}},
				container{name: "unrouted", image: mirrored},
			)
			h.reconcile()
			Expect(*h.status().Containers).To(Equal(kuikv1alpha1.ContainerCounts{Tracked: 1, Rewritten: 1}))
		})

		It("writes the pods and containers gauges, the anomaly lists and their conditions from the pods' annotations", func() {
			h.mirror()
			routedPod()
			h.reconcile()

			status := h.status()
			Expect(status.Pods).NotTo(BeNil())
			Expect(status.Pods.Tracked).To(Equal(int32(1)))
			Expect(status.Containers.Rewritten).To(Equal(int32(1)))
			Expect(status.NoAlternatives).To(HaveLen(1))
			Expect(h.condition(kuikv1alpha1.ConditionAlternativesExhausted).Status).To(Equal(metav1.ConditionTrue))
		})

		It("leaves the routing side empty under rewritePolicy None", func() {
			h.mirror(func(im *kuikv1alpha1.ImageMirror) { im.Spec.RewritePolicy = kuikv1alpha1.RewritePolicyNone })
			routedPod()
			h.reconcile()

			status := h.status()
			Expect(status.RoutingStatus).To(Equal(kuikv1alpha1.RoutingStatus{}))
			Expect(h.condition(kuikv1alpha1.ConditionAlternativesExhausted)).To(BeNil())
		})
	})

	Describe("metrics", func() {
		mirrorLabels := func(extra map[string]string) map[string]string {
			labels := map[string]string{labelKind: routing.KindImageMirror, labelName: h.name}
			maps.Copy(labels, extra)
			return labels
		}
		copyLabels := func(state string) map[string]string {
			return mirrorLabels(map[string]string{"reference": "copy", "state": state})
		}

		It("exports the images.copy gauges as kuik_images_tracked, kuik_images_checked by state and availability, unknown at 0, and kuik_mirror_tags_orphan", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			// A source of its own, holding nothing: its image is never copied, whatever the window
			// that copies acme/app does.
			empty := h.source()
			createPod(h.namespace(), unique("pod"),
				container{name: appContainer, image: src.Host() + "/acme/app:v1"},
				container{name: "missing", image: empty.Host() + "/acme/missing:v1"},
			)
			h.mirror()
			h.orphan("old", "v1_"+mirrorClusterID)
			h.copyAll(1)
			h.pass()
			h.reconcile()

			standby, ok := gauge(h.metrics, "kuik_images_tracked", copyLabels(imagemetrics.StateStandby))
			Expect(ok).To(BeTrue())
			Expect(standby).To(Equal(2.0))
			expectChecked(h.metrics, mirrorLabels(map[string]string{labelReference: imagemetrics.ReferenceCopy}), map[checkedCell]float64{
				{imagemetrics.StateStandby, availabilityAvailable}:   1,
				{imagemetrics.StateStandby, availabilityUnavailable}: 1,
			})
			orphans, _ := gauge(h.metrics, "kuik_mirror_tags_orphan", mirrorLabels(nil))
			Expect(orphans).To(Equal(1.0))
		})

		It("exports kuik_image_copy_failed for each failing copy, its registry label naming the side that failed, and drops it once the copy succeeds", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"),
				container{name: "app", image: src.Host() + "/acme/app:v1"},
				container{name: "gone", image: src.Host() + "/acme/gone:v1"},
			)
			rejectPushes(h.destination)
			h.mirror()
			h.reconcile()
			failed := func(image, registry, reason string) func() bool {
				return func() bool {
					h.reconcile()
					_, ok := gauge(h.metrics, "kuik_image_copy_failed", mirrorLabels(map[string]string{
						labelImage: src.Host() + "/" + image, labelRegistry: registry, labelReason: reason,
					}))
					return ok
				}
			}
			Eventually(func() bool {
				h.window()
				return failed("acme/app:v1", h.destination.Host(), string(kuikv1alpha1.CopyPushRejected))() &&
					failed("acme/gone:v1", src.Host(), string(kuikv1alpha1.CopySourceNotFound))()
			}).Should(BeTrue())

			acceptPushes(h.destination)
			Eventually(func() bool {
				h.window()
				return failed("acme/app:v1", h.destination.Host(), string(kuikv1alpha1.CopyPushRejected))()
			}).Should(BeFalse())
		})

		It("names the destination in the registry label of kuik_image_copy_failed when the destination refuses the push credential", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.destination.Intercept(registrytest.Status(http.MethodPut, "/manifests/", http.StatusUnauthorized, nil))
			h.mirror()
			h.reconcile()

			Eventually(func() bool {
				h.window()
				h.reconcile()
				_, ok := gauge(h.metrics, "kuik_image_copy_failed", mirrorLabels(map[string]string{
					labelImage: src.Host() + "/acme/app:v1", labelRegistry: h.destination.Host(),
					labelReason: string(kuikv1alpha1.CopyUnauthorized),
				}))
				return ok
			}).Should(BeTrue())
		})

		It("exports kuik_image_drifted for each driftedImages entry, and drops it once the copy matches again", func() {
			src := h.source()
			original := registrytest.Image()
			src.Push("acme/app:v1", original)
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			h.copyAll(1)
			drifted := func() bool {
				_, ok := gauge(h.metrics, "kuik_image_drifted", mirrorLabels(map[string]string{
					labelImage: src.Host() + "/acme/app:v1", labelRegistry: src.Host(),
				}))
				return ok
			}
			checkWindow := func() {
				h.window()
				h.reconcile()
			}

			src.Push("acme/app:v1", registrytest.Image())
			Eventually(func() bool { checkWindow(); return drifted() }).Should(BeTrue())
			src.Push("acme/app:v1", original)
			Eventually(func() bool { checkWindow(); return drifted() }).Should(BeFalse())
		})

		It("exports every reason of kuik_mirror_copies_total and kuik_mirror_tags_deleted_total at 0 before its first copy or deletion", func() {
			h.mirror()
			h.reconcile()

			for metric, reasons := range map[string][]string{
				"kuik_mirror_copies_total":       {copyInitial, copyRecopy, copyResync},
				"kuik_mirror_tags_deleted_total": {deletedUnused, deletedOrphan},
			} {
				for _, reason := range reasons {
					value, ok := counterSeries(h.metrics, metric, mirrorLabels(map[string]string{labelReason: reason}))
					Expect(ok).To(BeTrue(), "%s{reason=%q} is not exported", metric, reason)
					Expect(value).To(BeZero())
				}
			}
		})

		It("drops its kuik_mirror_copies_total and kuik_mirror_tags_deleted_total series, the reasons still at 0 included, once the ImageMirror is deleted", func() {
			reasons := map[string][]string{
				"kuik_mirror_copies_total":       {copyInitial, copyRecopy, copyResync},
				"kuik_mirror_tags_deleted_total": {deletedUnused, deletedOrphan},
			}
			exported := func(metric, reason string) bool {
				_, ok := counterSeries(h.metrics, metric, mirrorLabels(map[string]string{labelReason: reason}))
				return ok
			}
			h.mirror()
			h.reconcile()
			for metric, rs := range reasons {
				for _, reason := range rs {
					Expect(exported(metric, reason)).To(BeTrue(), "%s{reason=%q}", metric, reason)
				}
			}

			Expect(k8sClient.Delete(ctx, &kuikv1alpha1.ImageMirror{ObjectMeta: metav1.ObjectMeta{Name: h.name}})).To(Succeed())
			Eventually(func() bool {
				h.reconcile()
				err := k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &kuikv1alpha1.ImageMirror{})
				return apierrors.IsNotFound(err)
			}).Should(BeTrue())
			// The deletion of the object triggers one more reconcile, which finds it gone.
			h.reconcile()

			for metric, rs := range reasons {
				for _, reason := range rs {
					Expect(exported(metric, reason)).To(BeFalse(), "%s{reason=%q}", metric, reason)
				}
			}
		})

		It("counts kuik_mirror_copies_total by Initial, Recopy and Resync", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror(withDrift(kuikv1alpha1.DriftPolicySync))
			copies := func(reason string) func() float64 {
				return func() float64 {
					return counter(h.metrics, "kuik_mirror_copies_total", mirrorLabels(map[string]string{labelReason: reason}))
				}
			}

			h.copyAll(1)
			Expect(copies("Initial")()).To(Equal(1.0))

			upstream := src.Push("acme/app:v1", registrytest.Image())
			Eventually(func() string {
				h.window()
				h.reconcile()
				descriptor, err := h.destination.Head(destinationTag(src, "acme/app"))
				Expect(err).NotTo(HaveOccurred())
				return descriptor.Digest.String()
			}).Should(Equal(upstream.String()))
			Eventually(copies("Resync")).Should(Equal(1.0))

			h.deleteManifest(destinationTag(src, "acme/app"))
			h.pass()
			h.reconcile()
			h.window()
			Eventually(copies("Recopy")).Should(Equal(1.0))
			Expect(copies("Initial")()).To(Equal(1.0))
		})

		It("exports kuik_registry_requests_total, counting its copies from a source registry", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.copyAll(1)
			Expect(counter(h.metrics, "kuik_registry_requests_total", map[string]string{
				labelRegistry: src.Host(), labelOperation: operationCopy, labelResult: "Ok",
			})).To(BeNumerically(">=", 1))
		})

		It("counts the source request of a copy refused at its first request under operation Copy, never Check", func() {
			gone := h.source()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: gone.Host() + "/acme/gone:v1"})
			h.mirror()
			h.reconcile()
			h.window()

			Eventually(func() float64 {
				return counter(h.metrics, "kuik_registry_requests_total", map[string]string{
					labelRegistry: gone.Host(), labelOperation: operationCopy, labelResult: string(kuikv1alpha1.CheckManifestNotFound),
				})
			}).Should(BeNumerically(">=", 1))
			Expect(counter(h.metrics, "kuik_registry_requests_total", map[string]string{
				labelRegistry: gone.Host(), labelOperation: "Check",
			})).To(BeZero())
		})

		It("counts kuik_mirror_tags_deleted_total by Unused and Orphan", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror(withRetention(0))
			h.orphan("old", "v1_"+mirrorClusterID)
			h.copyAll(1)
			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()

			h.pass()
			h.reconcile()
			deleted := func(reason string) float64 {
				return counter(h.metrics, "kuik_mirror_tags_deleted_total", mirrorLabels(map[string]string{labelReason: reason}))
			}
			Expect(deleted("Unused")).To(Equal(1.0))
			Expect(deleted("Orphan")).To(Equal(1.0))
		})

		It("exports kuik_mirror_tags_deleted_total at 0 before the first deletion after a restart", func() {
			src := h.source()
			src.Push("acme/job:v1", registrytest.Image())
			pod := createPod(h.namespace(), unique("pod"), container{name: appContainer, image: src.Host() + "/acme/job:v1"})
			h.mirror(withRetention(0))
			h.orphan("old", "v1_"+mirrorClusterID)
			h.copyAll(1)
			setPhase(pod, corev1.PodSucceeded)
			h.reconcile()

			// The first reconcile of the new process sweeps before it writes the status.
			h.restart()
			h.pass()
			entered, release := h.blockOn(http.MethodDelete, "/manifests/")
			swept := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(swept)
				h.reconcile()
			}()
			Eventually(entered).Should(BeClosed())
			for _, reason := range []string{deletedUnused, deletedOrphan} {
				value, ok := counterSeries(h.metrics, "kuik_mirror_tags_deleted_total", mirrorLabels(map[string]string{labelReason: reason}))
				Expect(ok).To(BeTrue(), "kuik_mirror_tags_deleted_total{reason=%q} is not exported during the first sweep", reason)
				Expect(value).To(BeZero())
			}

			release()
			Eventually(swept).Should(BeClosed())
			for _, reason := range []string{deletedUnused, deletedOrphan} {
				Expect(counter(h.metrics, "kuik_mirror_tags_deleted_total", mirrorLabels(map[string]string{labelReason: reason}))).To(Equal(1.0))
			}
		})

		It("observes kuik_mirror_copy_duration_seconds only when metrics.copyDuration is enabled", func() {
			src := h.source()
			src.Push("acme/app:v1", registrytest.Image())
			src.Push("acme/tool:v1", registrytest.Image())
			ns := h.namespace()
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/app:v1"})
			h.mirror()
			h.copyAll(1)
			Expect(observations(h.metrics, "kuik_mirror_copy_duration_seconds")).To(BeZero())

			enabled := mirrorConfig()
			enabled.Metrics.CopyDuration = true
			h.reconciler.SetConfig(enabled)
			createPod(ns, unique("pod"), container{name: appContainer, image: src.Host() + "/acme/tool:v1"})
			h.copyAll(1)
			Expect(observations(h.metrics, "kuik_mirror_copy_duration_seconds")).To(Equal(uint64(1)))
		})
	})

	Describe("bounded lists", func() {
		// The cap holds whatever its value: a small one is exceeded by a handful of images.
		const capacity, over = 5, overCapacity
		BeforeEach(func() {
			h.withListCapacity(capacity)
		})
		// copiedAll holds once the destination holds every image: a copy may write more than
		// one manifest, so the number of writes does not tell.
		copiedAll := func() bool {
			copied := h.status().Images
			return copied != nil && copied.Copy != nil && copied.Copy.Available == over
		}

		It("caps failedImageCopies and driftedImages over the list capacity, records it in truncated and sets ListCapacityPressure", func() {
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			_, sources, refs := h.manyImages(false)
			h.windowsUntil(copiedAll)

			// Every upstream tag moves.
			moved := registrytest.Image()
			for i, ref := range refs {
				sources[i%len(sources)].Push(ref, moved)
			}
			h.windowsUntil(func() bool { return h.status().Truncated["driftedImages"] == 1 })
			Expect(h.status().DriftedImages).To(HaveLen(capacity))

			// Then more images than the cap that no source holds.
			missing := h.source()
			gone := make([]container, 0, over)
			for i := range over {
				gone = append(gone, container{name: fmt.Sprintf("gone%d", i), image: fmt.Sprintf("%s/acme/gone%d:v1", missing.Host(), i)})
			}
			createPod(h.namespace(), unique("pod"), gone...)
			h.windowsUntil(func() bool { return h.status().Truncated["failedImageCopies"] == 1 })
			Expect(h.status().FailedImageCopies).To(HaveLen(capacity))
			pressure := h.condition(kuikv1alpha1.ConditionListCapacityPressure)
			Expect(pressure).NotTo(BeNil())
			Expect(pressure.Status).To(Equal(metav1.ConditionTrue))
			Expect(pressure.Reason).To(Equal(kuikv1alpha1.ReasonListTruncated))
		})

		Context("with more drifted and missing images than the list capacity", func() {
			// beyondCapacity drifts over copied tags, then runs over images no source holds, until
			// both lists are truncated. It returns the registry missing those images.
			beyondCapacity := func() *registrytest.Registry {
				GinkgoHelper()
				h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
				_, sources, refs := h.manyImages(false)
				h.windowsUntil(copiedAll)
				moved := registrytest.Image()
				for i, ref := range refs {
					sources[i%len(sources)].Push(ref, moved)
				}
				h.windowsUntil(func() bool { return h.status().Truncated["driftedImages"] == 1 })
				missing := h.source()
				gone := make([]container, 0, over)
				for i := range over {
					gone = append(gone, container{name: fmt.Sprintf("gone%d", i), image: fmt.Sprintf("%s/acme/gone%d:v1", missing.Host(), i)})
				}
				createPod(h.namespace(), unique("pod"), gone...)
				h.windowsUntil(func() bool { return h.status().Truncated["failedImageCopies"] == 1 })
				return missing
			}

			// restartHoldsDrift restarts, then checks that the first reconcile holds the drift omission.
			restartHoldsDrift := func() {
				GinkgoHelper()
				h.restart()
				h.reconcile()
				Expect(h.status().Truncated).To(HaveLen(1))
				Expect(h.status().Truncated).To(ContainElement(int32(1)))
				Expect(h.status().Images.Copy.Drifted).To(Equal(int32(over)))
			}

			It("counts every drifted and missing source image in images.copy, beyond the list capacity", func() {
				beyondCapacity()
				counts := h.status().Images.Copy
				Expect(counts.Drifted).To(Equal(int32(over)))
				Expect(counts.MissingSource).To(Equal(int32(over)))
			})

			It("holds truncated, ListTruncated and the counts a restart read back until every image got a verdict again", func() {
				missing := beyondCapacity()
				h.restart()
				h.reconcile()
				status := h.status()
				Expect(status.Truncated).To(Equal(map[string]int32{"driftedImages": 1, "failedImageCopies": 1}))
				Expect(h.condition(kuikv1alpha1.ConditionListCapacityPressure).Reason).To(Equal(kuikv1alpha1.ReasonListTruncated))
				Expect(status.Images.Copy.Drifted).To(Equal(int32(over)))
				Expect(status.Images.Copy.MissingSource).To(Equal(int32(over)))

				// The image the list left out is found at last: with a verdict for every image, the
				// held entry is released and failedImageCopies is not truncated any more.
				missing.Push("acme/gone5:v1", registrytest.Image())
				h.windowsUntil(func() bool { return h.status().Truncated["failedImageCopies"] == 0 })
				Expect(h.status().FailedImageCopies).To(HaveLen(capacity))
			})

			It("holds the truncated drifted images a restart read back until the ring read the tags again, whatever the destination holds", func() {
				h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
				_, sources, refs := h.manyImages(false)
				h.windowsUntil(copiedAll)
				moved := registrytest.Image()
				for i, ref := range refs {
					sources[i%len(sources)].Push(ref, moved)
				}
				h.windowsUntil(func() bool { return h.status().Truncated["driftedImages"] == 1 })

				// The destination holds every image, yet none has a drift verdict.
				h.restart()
				h.reconcile()
				Expect(h.status().Truncated).To(Equal(map[string]int32{"driftedImages": 1}))
				Expect(h.status().Images.Copy.Drifted).To(Equal(int32(over)))
			})

			It("holds the truncated drifted images a restart read back while the manage secretRef cannot be read", func() {
				manage := unique("manage")
				createSecret(installNamespace, manage, corev1.SecretTypeDockerConfigJson)
				h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn), func(im *kuikv1alpha1.ImageMirror) { im.Spec.Destination.Manage = secretAuth(manage) })
				_, sources, refs := h.manyImages(false)
				h.windowsUntil(copiedAll)
				moved := registrytest.Image()
				for i, ref := range refs {
					sources[i%len(sources)].Push(ref, moved)
				}
				h.windowsUntil(func() bool { return h.status().Truncated["driftedImages"] == 1 })
				Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: manage}})).To(Succeed())

				restartHoldsDrift()
			})

			It("holds the truncated drifted retained tags a restart read back until the ring read them again", func() {
				h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
				pods, sources, refs := h.manyImages(false)
				h.windowsUntil(copiedAll)
				for _, pod := range pods {
					setPhase(pod, corev1.PodSucceeded)
				}
				h.reconcile()
				moved := registrytest.Image()
				for i, ref := range refs {
					sources[i%len(sources)].Push(ref, moved)
				}
				h.windowsUntil(func() bool { return h.status().Truncated["driftedImages"] == 1 })
				Expect(h.status().PendingDeletion).To(HaveLen(over))

				restartHoldsDrift()
			})

			It("holds the truncated drifted images while the ring reads a tag after the drift list was taken", func() {
				ref, err := imagepath.Parse("registry.example/acme/app:v1")
				Expect(err).NotTo(HaveOccurred())
				st := newMirrorState()
				st.persisted = &persistedLists{driftedTotal: 1, drifted: 1}
				im := &kuikv1alpha1.ImageMirror{}
				reportedDrift, checked := h.reconciler.reportDrift(im, st)
				// What driftChecker.Checked records for a moved tag.
				st.checked[ref.String()] = true
				st.drifted[ref.String()] = driftEntry{upstream: "sha256:b", copied: "sha256:a"}

				_, _, driftUnknown, ok := st.heldLists(kuikv1alpha1.DriftPolicyWarn, []imagepath.Reference{ref}, nil,
					nil, nil, checked, nil, map[string]bool{})
				Expect(reportedDrift).To(BeEmpty())
				Expect(ok).To(BeTrue())
				Expect(driftUnknown).To(Equal(int32(1)))
			})

			It("holds the failing images no more once each has a verdict, while drift checks still wait, whatever image comes later", func() {
				found, err := imagepath.Parse("registry.example/acme/app:v1")
				Expect(err).NotTo(HaveOccurred())
				added, err := imagepath.Parse("registry.example/acme/new:v1")
				Expect(err).NotTo(HaveOccurred())
				st := newMirrorState()
				st.persisted = &persistedLists{failedTotal: 6, missingSource: 6, driftedTotal: 6, drifted: 6}
				present := map[string]bool{found.String(): true}

				// The destination holds the only image: every copy has its verdict, no drift check has.
				_, copyUnknown, driftUnknown, ok := st.heldLists(kuikv1alpha1.DriftPolicyWarn, []imagepath.Reference{found},
					[]imagepath.Reference{found}, present, nil, map[string]bool{}, map[string]bool{}, map[string]bool{})
				Expect(ok).To(BeTrue())
				Expect(copyUnknown).To(BeZero())
				Expect(driftUnknown).To(Equal(int32(1)))

				// An image added since has no verdict yet, and nothing to do with what the status counted.
				held, copyUnknown, _, ok := st.heldLists(kuikv1alpha1.DriftPolicyWarn, []imagepath.Reference{found, added},
					[]imagepath.Reference{found, added}, present, nil, map[string]bool{}, map[string]bool{}, map[string]bool{})
				Expect(ok).To(BeTrue())
				Expect(copyUnknown).To(BeZero())
				Expect(held.failedTotal).To(BeZero())
				Expect(held.missingSource).To(BeZero())
				Expect(held.drifted).To(Equal(int32(6)))
			})

			It("keeps every failing image the status counted while the left out ones are found again", func() {
				const failing = capacity + 3
				h.mirror()
				missing := h.source()
				gone := make([]container, 0, failing)
				for i := range failing {
					gone = append(gone, container{name: fmt.Sprintf("gone%d", i), image: fmt.Sprintf("%s/acme/gone%d:v1", missing.Host(), i)})
				}
				createPod(h.namespace(), unique("pod"), gone...)
				h.windowsUntil(func() bool { return h.status().Truncated["failedImageCopies"] == failing-capacity })

				h.restart()
				tried := func() int { return len(missing.Requests(http.MethodHead, "/manifests/")) }
				for range failing {
					h.reconcile()
					// Each window tries one copy again: its failure is recorded once it ended.
					before := tried()
					h.window()
					Eventually(tried).Should(BeNumerically(">", before))
					// The scheduler recorded the end of the copy: the next window opens for it.
					h.settle()
					h.reconcile()
					Expect(h.status().Truncated["failedImageCopies"]).To(Equal(int32(failing - capacity)))
				}
			})

			It("emits CopyOutOfDate and ImageUnrecoverable once for an entry beyond the list capacity", func() {
				missing := beyondCapacity()
				// Every missing image is tried again, each copy reported by a reconcile.
				missing.Reset()
				h.windowsUntil(func() bool {
					for i := range over {
						if len(missing.Requests(http.MethodHead, fmt.Sprintf("/acme/gone%d/manifests/", i))) == 0 {
							return false
						}
					}
					return true
				})
				h.reconcile()
				Expect(h.recorder.withReason("CopyOutOfDate")).To(HaveLen(over))
				Expect(h.recorder.withReason("ImageUnrecoverable")).To(HaveLen(over))
			})
		})

		It("never caps repositories, pendingDeletion or checks.registries", func() {
			h.mirror(withDrift(kuikv1alpha1.DriftPolicyWarn))
			pods, _, _ := h.manyImages(true)
			h.windowsUntil(copiedAll)
			Expect(h.status().Repositories).To(HaveLen(over))

			for _, pod := range pods {
				setPhase(pod, corev1.PodSucceeded)
			}
			h.reconcile()
			status := h.status()
			Expect(status.PendingDeletion).To(HaveLen(over))
			Expect(status.Repositories).To(HaveLen(over))
			Expect(status.Checks.Registries).To(HaveLen(over))
			Expect(status.Truncated).To(BeEmpty())
		})
	})

	Describe("building the reconciler", func() {
		It("refuses to build an ImageMirror reconciler without a cluster ID", func() {
			_, err := NewImageMirrorReconciler(k8sClient, k8sClient.Scheme(), ImageMirrorOptions{
				APIReader: k8sClient, ClusterResourceNamespace: installNamespace, Recorder: h.recorder,
				Registerer: prometheus.NewRegistry(), Scheduler: h.scheduler, Registry: kuikregistry.NewClient(),
				Config: h.config, Clock: h.clock,
			})
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("writing the status", func() {
		It("writes no status before the lease is held, and writes it once the lease is held", func() {
			fresh, err := NewImageMirrorReconciler(k8sClient, k8sClient.Scheme(), ImageMirrorOptions{
				APIReader: k8sClient, ClusterResourceNamespace: installNamespace, Recorder: h.recorder,
				Registerer: prometheus.NewRegistry(), Scheduler: h.scheduler, Registry: kuikregistry.NewClient(),
				Config: h.config, ClusterID: mirrorClusterID, Clock: h.clock,
			})
			Expect(err).NotTo(HaveOccurred())
			h.mirror()
			request := reconcile.Request{NamespacedName: types.NamespacedName{Name: h.name}}

			result, err := fresh.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(h.condition(kuikv1alpha1.ConditionReady)).To(BeNil())

			fresh.Elected(h.clock.Now())
			_, err = fresh.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(h.condition(kuikv1alpha1.ConditionReady)).NotTo(BeNil())
		})

		It("skips the write when the status did not change", func() {
			h.mirror()
			h.reconcile()
			var before kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &before)).To(Succeed())

			h.reconcile()
			var after kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &after)).To(Succeed())
			Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		})
	})

	Describe("with a manager", func() {
		const debounce = 2 * time.Second
		// start runs the reconciler in a manager of its own, reporting debounce after a change.
		start := func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:                 scheme.Scheme,
				Metrics:                metricsserver.Options{BindAddress: "0"},
				HealthProbeBindAddress: "0",
				Controller:             ctrlconfig.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			r, err := NewImageMirrorReconciler(mgr.GetClient(), mgr.GetScheme(), ImageMirrorOptions{
				APIReader: mgr.GetAPIReader(), ClusterResourceNamespace: installNamespace, Recorder: h.recorder,
				Registerer: prometheus.NewRegistry(), Scheduler: h.scheduler, Registry: kuikregistry.NewClient(),
				Config: h.config, ClusterID: mirrorClusterID, Clock: h.clock,
			})
			Expect(err).NotTo(HaveOccurred())
			r.StatusInterval = debounce
			Expect(r.SetupWithManager(mgr)).To(Succeed())
			managerCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			go func() {
				defer GinkgoRecover()
				Expect(mgr.Start(managerCtx)).To(Succeed())
			}()
		}
		tracked := func() int32 {
			pods := h.status().Pods
			if pods == nil {
				return 0
			}
			return pods.Tracked
		}

		It("reports again after the debounce when a selected pod is created or deleted", func() {
			h.mirror()
			ns := h.namespace()
			start()
			Eventually(h.status).WithTimeout(10 * time.Second).Should(HaveField("SelfChecked", Not(BeNil())))
			// The informers replay the existing namespaces and pods as created at start-up: let
			// the reconcile they ask for, debounce later, pass before the change under test.
			time.Sleep(debounce + debounce/2)

			pod := createPod(ns, unique("pod"), container{name: appContainer, image: thanosImage})
			Consistently(tracked).WithTimeout(debounce / 2).Should(BeZero())
			Eventually(tracked).WithTimeout(10 * time.Second).Should(Equal(int32(1)))

			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			Consistently(tracked).WithTimeout(debounce / 2).Should(Equal(int32(1)))
			Eventually(tracked).WithTimeout(10 * time.Second).Should(BeZero())
		})

		It("reports again after the debounce when its spec changes", func() {
			h.mirror()
			createPod(h.namespace(), unique("pod"), container{name: appContainer, image: thanosImage})
			start()
			Eventually(tracked).WithTimeout(10 * time.Second).Should(Equal(int32(1)))

			var im kuikv1alpha1.ImageMirror
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: h.name}, &im)).To(Succeed())
			im.Spec.RewritePolicy = kuikv1alpha1.RewritePolicyNone
			Expect(k8sClient.Update(ctx, &im)).To(Succeed())
			Consistently(tracked).WithTimeout(debounce / 2).Should(Equal(int32(1)))
			Eventually(tracked).WithTimeout(10 * time.Second).Should(BeZero())
		})
	})
})

var _ = DescribeTable("sourceFailureReason maps the failure to read a copy source to a copy reason",
	func(err error, want kuikv1alpha1.CopyFailureReason) {
		Expect(sourceFailureReason(err)).To(Equal(want))
	},
	Entry("a missing manifest to SourceNotFound",
		&kuikregistry.CheckError{Reason: kuikv1alpha1.CheckManifestNotFound, Err: errors.New("404")}, kuikv1alpha1.CopySourceNotFound),
	Entry("a refused credential to Unauthorized",
		&kuikregistry.CheckError{Reason: kuikv1alpha1.CheckUnauthorized, Err: errors.New("401")}, kuikv1alpha1.CopyUnauthorized),
	Entry("an exhausted quota to QuotaExceeded",
		&kuikregistry.CheckError{Reason: kuikv1alpha1.CheckQuotaExceeded, Err: errors.New("429")}, kuikv1alpha1.CopyQuotaExceeded),
	Entry("an unreachable registry to SourceUnreachable",
		&kuikregistry.CheckError{Reason: kuikv1alpha1.CheckUnreachable, Err: errors.New("503")}, kuikv1alpha1.CopySourceUnreachable),
	Entry("an error that is no check to SourceUnreachable",
		errors.New("credentials cannot be resolved"), kuikv1alpha1.CopySourceUnreachable),
)
