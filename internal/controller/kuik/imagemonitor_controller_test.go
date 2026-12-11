package kuik

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/auth"
	"github.com/enix/kube-image-keeper/internal/config"
	kuikregistry "github.com/enix/kube-image-keeper/internal/registry"
	"github.com/enix/kube-image-keeper/internal/registry/pacing"
	"github.com/enix/kube-image-keeper/internal/registry/registrytest"
	"github.com/enix/kube-image-keeper/internal/routing"
	"github.com/enix/kube-image-keeper/internal/routing/podrecord"
	"github.com/enix/kube-image-keeper/internal/status/imagemetrics"
)

const (
	kindImageMonitorLabel = "ImageMonitor"
	labelReference        = "reference"
	labelState            = "state"
	sidecarContainer      = "sidecar"
	skipLabel             = "skip"
	unknownOperator       = "Bogus"
	digestA               = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestC               = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// The labels of kuik_images_checked beyond those of kuik_images_tracked, and their values.
const (
	labelAvailability       = "availability"
	availabilityAvailable   = "available"
	availabilityUnavailable = "unavailable"
	stateUnknown            = "unknown"
)

// checkedCell is one kuik_images_checked series of a population: a state and an availability.
type checkedCell struct{ state, availability string }

// expectChecked expects the kuik_images_checked series of the population population names to
// hold want, every combination of state and availability exported, at 0 when want omits it.
func expectChecked(registry *prometheus.Registry, population map[string]string, want map[checkedCell]float64) {
	GinkgoHelper()
	cells := make([]checkedCell, 0, 7)
	for _, state := range []string{imagemetrics.StateRunning, imagemetrics.StateStandby, imagemetrics.StateRetained} {
		cells = append(cells, checkedCell{state, availabilityAvailable}, checkedCell{state, availabilityUnavailable})
	}
	cells = append(cells, checkedCell{stateUnknown, availabilityUnavailable})
	for _, cell := range cells {
		labels := maps.Clone(population)
		labels[labelState], labels[labelAvailability] = cell.state, cell.availability
		v, ok := gauge(registry, "kuik_images_checked", labels)
		Expect(ok).To(BeTrue(), fmt.Sprint(cell))
		Expect(v).To(Equal(want[cell]), fmt.Sprint(cell))
	}
}

// checkedUnavailable sums the kuik_images_checked series of the population population names
// with availability unavailable, over every state, unknown included, and returns the unknown
// one apart.
func checkedUnavailable(registry *prometheus.Registry, population map[string]string) (sum, unknown float64) {
	GinkgoHelper()
	for _, state := range []string{imagemetrics.StateRunning, imagemetrics.StateStandby, imagemetrics.StateRetained, stateUnknown} {
		labels := maps.Clone(population)
		labels[labelState], labels[labelAvailability] = state, availabilityUnavailable
		v, ok := gauge(registry, "kuik_images_checked", labels)
		Expect(ok).To(BeTrue(), state)
		sum += v
		if state == stateUnknown {
			unknown = v
		}
	}
	return sum, unknown
}

// newMonitor creates an ImageMonitor selecting the namespaces labelled with its own name, so
// that the pods of other specs never count.
func newMonitor(name string, mutate ...func(*kuikv1alpha1.ImageMonitor)) *kuikv1alpha1.ImageMonitor {
	im := &kuikv1alpha1.ImageMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: kuikv1alpha1.ImageMonitorSpec{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: name}},
		},
	}
	for _, m := range mutate {
		m(im)
	}
	Expect(k8sClient.Create(ctx, im)).To(Succeed())
	return im
}

func monitorStatusOf(name string) kuikv1alpha1.ImageMonitorStatus {
	var im kuikv1alpha1.ImageMonitor
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &im)).To(Succeed())
	return im.Status
}

// originOf returns the origin counts of the monitor, zero when it reports none.
func originOf(name string) kuikv1alpha1.ImageCounts {
	s := monitorStatusOf(name)
	if s.Images == nil || s.Images.Origin == nil {
		return kuikv1alpha1.ImageCounts{}
	}
	return *s.Images.Origin
}

// podOption shapes a pod before it is created.
type podOption func(*corev1.Pod)

func withPodLabels(labels map[string]string) podOption {
	return func(p *corev1.Pod) { p.Labels = labels }
}

func withInitContainer(name, image string) podOption {
	return func(p *corev1.Pod) {
		p.Spec.InitContainers = append(p.Spec.InitContainers, corev1.Container{Name: name, Image: image})
	}
}

// asStaticPod makes the pod the mirror pod the kubelet publishes for a static pod, bound to
// its node as the API server requires.
func asStaticPod() podOption {
	return func(p *corev1.Pod) {
		p.Annotations["kubernetes.io/config.mirror"] = "mirror"
		p.Spec.NodeName = "node-a"
	}
}

// concededBy records that resource had placed rewrittenTo in container, and that another
// webhook replaced it.
func concededBy(container, resource, origin, rewrittenTo string) podOption {
	return func(p *corev1.Pod) {
		value, err := json.Marshal(map[string]podrecord.Rewrite{container: {
			By: resource, Origin: origin, RewrittenTo: rewrittenTo, Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
		}})
		Expect(err).NotTo(HaveOccurred())
		p.Annotations[podrecord.AnnotationConcededRewrites] = string(value)
	}
}

// runningPod creates a Running pod in namespace, with the annotations its containers need.
func runningPod(namespace string, containers []container, opts ...podOption) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: unique("pod"), Namespace: namespace, Annotations: map[string]string{}}}
	rewrites := map[string]podrecord.Rewrite{}
	for _, c := range containers {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: c.name, Image: c.image})
		if c.rewrite != nil {
			rewrites[c.name] = *c.rewrite
		}
	}
	if len(rewrites) > 0 {
		value, err := json.Marshal(rewrites)
		Expect(err).NotTo(HaveOccurred())
		pod.Annotations[podrecord.AnnotationRewrites] = string(value)
	}
	for _, o := range opts {
		o(pod)
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	setPhase(pod, corev1.PodRunning)
	return pod
}

// ran records in the status of pod that its container started at startedAt from digest.
func ran(pod *corev1.Pod, name, repository, digest string, startedAt time.Time) {
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name:    name,
		ImageID: repository + "@" + digest,
		State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(startedAt)}},
	})
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func deletePod(pod *corev1.Pod) {
	Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
}

// routedToGhcr is an app container kuik rewrote from origin to the ghcr.io thanos under
// OnFailure, still running it.
func routedToGhcr(origin string) container {
	return container{name: appContainer, image: ghcrThanosImage, rewrite: &podrecord.Rewrite{
		By: routing.KindImageAlternative + "/other", Origin: origin, RewrittenTo: ghcrThanosImage, Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
	}}
}

func running(name, image string) container {
	return container{name: name, image: image}
}

var _ = Describe("ImageMonitor", func() {
	var (
		registry   *prometheus.Registry
		recorder   *eventRecorder
		clock      *clocktesting.FakeClock
		reconciler *ImageMonitorReconciler
		name       string
	)

	BeforeEach(func() {
		registry = prometheus.NewRegistry()
		recorder = &eventRecorder{}
		// Status times are written to the second.
		clock = clocktesting.NewFakeClock(time.Now().Truncate(time.Second))
		var err error
		reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
			Recorder:   recorder,
			Registerer: registry,
			Clock:      clock,
		})
		Expect(err).NotTo(HaveOccurred())
		name = unique("imon")
	})

	reconcileIt := func() ctrl.Result {
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	// selectedNamespace creates a namespace the monitor under test selects.
	selectedNamespace := func() string {
		ns := unique("ns")
		createNamespace(ns, map[string]string{testLabel: name})
		return ns
	}

	// invalidSelector gives the monitor a podSelector that does not parse.
	invalidSelector := func(im *kuikv1alpha1.ImageMonitor) {
		im.Spec.PodSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: appContainer, Operator: unknownOperator, Values: []string{appContainer}},
		}}
	}

	// updateMonitor applies mutate to the monitor under test.
	updateMonitor := func(mutate func(*kuikv1alpha1.ImageMonitor)) {
		var im kuikv1alpha1.ImageMonitor
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &im)).To(Succeed())
		mutate(&im)
		Expect(k8sClient.Update(ctx, &im)).To(Succeed())
	}

	Context("tracking", func() {
		It("tracks the image of every container of the pods its podSelector and namespaceSelector select", func() {
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, thanosImage), running(sidecarContainer, reloaderImage)})
			runningPod(ns, []container{running(appContainer, ghcrThanosImage)})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(3)))
			Expect(originOf(name).Running).To(Equal(int32(3)))
		})

		It("tracks nothing from a pod its selectors leave out", func() {
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) {
				im.Spec.PodSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: skipLabel, Operator: metav1.LabelSelectorOpDoesNotExist},
				}}
			})
			ns := selectedNamespace()
			other := unique("ns")
			createNamespace(other, nil)
			runningPod(ns, []container{running(appContainer, thanosImage)})
			runningPod(ns, []container{running(appContainer, reloaderImage)}, withPodLabels(map[string]string{skipLabel: "yes"}))
			runningPod(other, []container{running(appContainer, ghcrThanosImage)})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("tracks the images of init containers", func() {
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)},
				withInitContainer("init", reloaderImage))
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
		})

		It("never tracks the image of an ephemeral container", func() {
			newMonitor(name)
			pod := runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)})
			pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: "debug", Image: reloaderImage,
				ImagePullPolicy: corev1.PullIfNotPresent, TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			}}}
			Expect(k8sClient.SubResource("ephemeralcontainers").Update(ctx, pod)).To(Succeed())
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("tracks the images of a static pod", func() {
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)}, asStaticPod())
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("stops counting a pod once it is Succeeded or Failed", func() {
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, thanosImage)})
			succeeded := runningPod(ns, []container{running(appContainer, reloaderImage)})
			failed := runningPod(ns, []container{running(appContainer, ghcrThanosImage)})
			setPhase(succeeded, corev1.PodSucceeded)
			setPhase(failed, corev1.PodFailed)
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("tracks the origin of a container whose rewrite stands, never the reference kuik placed", func() {
			newMonitor(name)
			ns := selectedNamespace()
			// thanos was rewritten to its ghcr.io copy; another pod runs that copy as its own origin.
			runningPod(ns, []container{routedToGhcr(thanosImage)})
			runningPod(ns, []container{running(appContainer, ghcrThanosImage)})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
		})

		It("tracks the live image of a container whose rewrite is stale", func() {
			newMonitor(name)
			ns := selectedNamespace()
			// The record says thanos went to ghcr.io, but the pod was edited to run the reloader.
			stale := routedToGhcr(thanosImage)
			stale.image = reloaderImage
			runningPod(ns, []container{stale})
			runningPod(ns, []container{running(appContainer, thanosImage)})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
			Expect(originOf(name).Running).To(Equal(int32(2)))
		})

		It("tracks the live image of a container whose rewrite was conceded", func() {
			newMonitor(name)
			ns := selectedNamespace()
			// kuik had placed ghcr.io, another webhook replaced it with the reloader.
			runningPod(ns, []container{running(appContainer, reloaderImage)},
				concededBy(appContainer, routing.KindImageAlternative+"/other", thanosImage, ghcrThanosImage))
			runningPod(ns, []container{running(appContainer, thanosImage)})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
			Expect(originOf(name).Running).To(Equal(int32(2)))
		})

		It("counts an image several pods declare once", func() {
			newMonitor(name)
			ns := selectedNamespace()
			for range 3 {
				runningPod(ns, []container{running(appContainer, thanosImage)})
			}
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("counts an origin a container carries as running", func() {
			newMonitor(name)
			ns := selectedNamespace()
			// One pod runs thanos itself, another was routed to ghcr.io: a container carries it.
			runningPod(ns, []container{running(appContainer, thanosImage)})
			runningPod(ns, []container{routedToGhcr(thanosImage)})
			reconcileIt()
			Expect(originOf(name).Running).To(Equal(int32(1)))
			Expect(originOf(name).Standby).To(BeZero())
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("counts an origin every container of which was routed elsewhere as standby", func() {
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{routedToGhcr(thanosImage)})
			runningPod(ns, []container{routedToGhcr(thanosImage)})
			reconcileIt()
			Expect(originOf(name).Standby).To(Equal(int32(1)))
			Expect(originOf(name).Running).To(BeZero())
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("counts an origin as running when a container another rewrite placed it in carries it", func() {
			newMonitor(name)
			ns := selectedNamespace()
			// ghcr.io thanos is the origin of a container routed to the reloader, and the
			// reference kuik placed in a container whose origin is thanos.
			placedGhcr := routedToGhcr(thanosImage)
			routedAway := container{name: appContainer, image: reloaderImage, rewrite: &podrecord.Rewrite{
				By: routing.KindImageAlternative + "/other", Origin: ghcrThanosImage, RewrittenTo: reloaderImage,
				Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
			}}
			runningPod(ns, []container{placedGhcr})
			runningPod(ns, []container{routedAway})
			reconcileIt()
			// thanos is standby, ghcr.io thanos runs in the first pod.
			Expect(originOf(name).Standby).To(Equal(int32(1)))
			Expect(originOf(name).Running).To(Equal(int32(1)))
		})

		It("tracks the pods of every namespace when its selectors are absent", func() {
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) { im.Spec.NamespaceSelector = nil })
			reconcileIt()
			before := originOf(name).Tracked
			// The pods of other specs count too: an image no other spec runs, in a namespace
			// carrying no label.
			ns := unique("ns")
			createNamespace(ns, nil)
			runningPod(ns, []container{running(appContainer, "docker.io/library/nginx:"+unique("only"))})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(before + 1))
		})

		It("requeues instead of dropping its images when the pod cache returns no pod while images are tracked", func() {
			newMonitor(name)
			pod := runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)})
			reconcileIt()
			Expect(originOf(name).Running).To(Equal(int32(1)))
			deletePod(pod)
			Expect(reconcileIt().RequeueAfter).To(BeNumerically(">", 0))
			Expect(originOf(name).Running).To(Equal(int32(1)))
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
		})
	})

	Context("retention", func() {
		// retain runs thanos in two pods next to a reloader pod, then deletes the thanos pods:
		// thanos is then declared by no pod, while the reloader keeps the selection non-empty.
		retain := func(ns string) {
			runningPod(ns, []container{running(appContainer, reloaderImage)})
			older := runningPod(ns, []container{running(appContainer, thanosImage)})
			newer := runningPod(ns, []container{running(appContainer, thanosImage)})
			ran(older, appContainer, "quay.io/thanos/thanos", digestA, clock.Now().Add(-2*time.Hour))
			ran(newer, appContainer, "quay.io/thanos/thanos", digestC, clock.Now().Add(-time.Hour))
			reconcileIt()
			deletePod(older)
			deletePod(newer)
			reconcileIt()
		}

		It("moves an image no pod declares any more to retainedImages, stamped with when it became unused and the digest its most recently started container ran", func() {
			newMonitor(name)
			retain(selectedNamespace())
			Expect(monitorStatusOf(name).RetainedImages).To(ConsistOf(kuikv1alpha1.RetainedImage{
				Ref: thanosImage, UnusedSince: metav1.NewTime(clock.Now()), Digest: digestC,
			}))
			Expect(originOf(name).Retained).To(Equal(int32(1)))
			Expect(originOf(name).Running).To(Equal(int32(1)))
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
		})

		It("keeps the unusedSince of a retained image across reconciles", func() {
			newMonitor(name)
			retain(selectedNamespace())
			since := clock.Now()
			clock.Step(time.Hour)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(1))
			Expect(monitorStatusOf(name).RetainedImages[0].UnusedSince.Time).To(BeTemporally("==", since))
		})

		It("stops tracking a retained image once unusedImageRetention has elapsed", func() {
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) {
				im.Spec.UnusedImageRetention = &metav1.Duration{Duration: time.Hour}
			})
			retain(selectedNamespace())
			clock.Step(30 * time.Minute)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(1))
			clock.Step(31 * time.Minute)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
			Expect(originOf(name).Retained).To(BeZero())
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
		})

		It("keeps an unused image for 168h when unusedImageRetention is not set", func() {
			newMonitor(name)
			retain(selectedNamespace())
			clock.Step(167 * time.Hour)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(1))
			clock.Step(2 * time.Hour)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
		})

		It("retains an image whose first retention write failed", func() {
			// The next status write of an ImageMonitor fails with a conflict whenever conflict
			// is set, which that write clears.
			var conflict atomic.Bool
			watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			c := interceptor.NewClient(watching, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*kuikv1alpha1.ImageMonitor); ok && subResource == statusSubResource && conflict.CompareAndSwap(true, false) {
						return apierrors.NewConflict(kuikv1alpha1.GroupVersion.WithResource("imagemonitors").GroupResource(), obj.GetName(), errors.New("injected"))
					}
					return c.SubResource(subResource).Update(ctx, obj, opts...)
				},
			})
			registry = prometheus.NewRegistry()
			reconciler, err = NewImageMonitorReconciler(c, k8sClient.Scheme(), ImageMonitorOptions{
				Recorder: recorder, Registerer: registry, Clock: clock,
			})
			Expect(err).NotTo(HaveOccurred())

			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, reloaderImage)})
			pod := runningPod(ns, []container{running(appContainer, thanosImage)})
			reconcileIt()
			deletePod(pod)
			conflict.Store(true)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			Expect(apierrors.IsConflict(err)).To(BeTrue())
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(ConsistOf(HaveField("Ref", thanosImage)))
		})

		It("takes an image out of retainedImages when a pod declares it again", func() {
			newMonitor(name)
			ns := selectedNamespace()
			retain(ns)
			runningPod(ns, []container{running(appContainer, thanosImage)})
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
			Expect(originOf(name).Running).To(Equal(int32(2)))
			Expect(originOf(name).Retained).To(BeZero())
		})
	})

	Context("conditions", func() {
		readiness := func() *metav1.Condition {
			return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionReady)
		}

		It("sets Ready to True with reason IsReady", func() {
			newMonitor(name)
			reconcileIt()
			Expect(readiness()).NotTo(BeNil())
			Expect(readiness().Status).To(Equal(metav1.ConditionTrue))
			Expect(readiness().Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
		})

		It("sets Ready to False with reason InvalidConfig when a selector does not parse", func() {
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) {
				im.Spec.PodSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: appContainer, Operator: unknownOperator, Values: []string{appContainer}},
				}}
			})
			reconcileIt()
			Expect(readiness()).NotTo(BeNil())
			Expect(readiness().Status).To(Equal(metav1.ConditionFalse))
			Expect(readiness().Reason).To(Equal(kuikv1alpha1.ReasonInvalidConfig))
		})

		It("leaves its image counts and retainedImages as last reported while a selector does not parse", func() {
			newMonitor(name)
			pod := runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)})
			reconcileIt()
			Expect(originOf(name).Running).To(Equal(int32(1)))
			updateMonitor(invalidSelector)
			deletePod(pod)
			reconcileIt()
			Expect(originOf(name).Running).To(Equal(int32(1)))
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
		})

		It("emits ResourceNotReady when Ready goes False, then ResourceReady when it returns", func() {
			newMonitor(name, invalidSelector)
			reconcileIt()
			notReady := recorder.withReason("ResourceNotReady")
			Expect(notReady).To(HaveLen(1))
			Expect(notReady[0].regarding.(*kuikv1alpha1.ImageMonitor).Name).To(Equal(name))
			updateMonitor(func(im *kuikv1alpha1.ImageMonitor) { im.Spec.PodSelector = nil })
			reconcileIt()
			Expect(recorder.withReason("ResourceReady")).To(HaveLen(1))
		})
	})

	Context("metrics", func() {
		It("exports kuik_images_tracked from its image counts", func() {
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, thanosImage)})
			runningPod(ns, []container{routedToGhcr(reloaderImage)})
			reconcileIt()
			for state, want := range map[string]float64{"running": 1, "standby": 1, "retained": 0} {
				v, ok := gauge(registry, "kuik_images_tracked", map[string]string{
					labelKind: kindImageMonitorLabel, labelName: name, labelReference: "origin", labelState: state,
				})
				Expect(ok).To(BeTrue(), state)
				Expect(v).To(Equal(want), state)
			}
		})

		It("exports kuik_resource_not_ready while Ready is False", func() {
			newMonitor(name, invalidSelector)
			reconcileIt()
			v, ok := gauge(registry, "kuik_resource_not_ready", map[string]string{
				labelKind: kindImageMonitorLabel, labelName: name, seriesReason: kuikv1alpha1.ReasonInvalidConfig,
			})
			Expect(ok).To(BeTrue())
			Expect(v).To(Equal(1.0))
		})
	})

	Context("when deleted", func() {
		It("deletes its series", func() {
			im := newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, thanosImage)})
			reconcileIt()
			series := map[string]string{labelKind: kindImageMonitorLabel, labelName: name}
			_, ok := gauge(registry, "kuik_images_tracked", series)
			Expect(ok).To(BeTrue())
			_, ok = gauge(registry, "kuik_status_list_entries", series)
			Expect(ok).To(BeTrue())
			Expect(k8sClient.Delete(ctx, im)).To(Succeed())
			reconcileIt()
			_, ok = gauge(registry, "kuik_images_tracked", series)
			Expect(ok).To(BeFalse())
			_, ok = gauge(registry, "kuik_status_list_entries", series)
			Expect(ok).To(BeFalse())
		})

		It("deletes its kuik_resource_not_ready series", func() {
			im := newMonitor(name, invalidSelector)
			reconcileIt()
			series := map[string]string{labelKind: kindImageMonitorLabel, labelName: name}
			_, ok := gauge(registry, "kuik_resource_not_ready", series)
			Expect(ok).To(BeTrue())
			Expect(k8sClient.Delete(ctx, im)).To(Succeed())
			reconcileIt()
			_, ok = gauge(registry, "kuik_resource_not_ready", series)
			Expect(ok).To(BeFalse())
		})
	})

	Context("checks", func() {
		var (
			scheduler *pacing.Scheduler
			// stopScheduler stops the scheduler, as a process ending would.
			stopScheduler context.CancelFunc
		)

		// start builds a reconciler checking on a scheduler of its own, paced every minute on
		// the fake clock, as a new process would: nothing of a previous memory survives. Its
		// series go to a new registry.
		start := func() {
			GinkgoHelper()
			scheduler = pacing.New(clock, mirrorConfig())
			schedulerCtx, stop := context.WithCancel(ctx)
			go func() { _ = scheduler.Start(schedulerCtx) }()
			DeferCleanup(stop)
			stopScheduler = stop
			registry = prometheus.NewRegistry()
			var err error
			reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
				Recorder:   recorder,
				Registerer: registry,
				Clock:      clock,
				Scheduler:  scheduler,
				Registry:   kuikregistry.NewClient(),
			})
			Expect(err).NotTo(HaveOccurred())
		}
		BeforeEach(start)

		restart := func() {
			GinkgoHelper()
			stopScheduler()
			start()
		}

		// source starts a registry holding the tags v1 of repositories, closed when the spec
		// ends, with no request recorded yet.
		source := func(repositories ...string) *registrytest.Registry {
			GinkgoHelper()
			src := registrytest.New()
			DeferCleanup(src.Close)
			for _, repository := range repositories {
				src.Push(repository+":v1", registrytest.Image())
			}
			src.Reset()
			return src
		}

		// image is the reference of repository:v1 on src.
		image := func(src *registrytest.Registry, repository string) string {
			return src.Host() + "/" + repository + ":v1"
		}

		// window opens the next check window of every host, once the scheduler waits for it.
		window := func() {
			GinkgoHelper()
			Eventually(clock.HasWaiters).Should(BeTrue())
			clock.Step(time.Minute)
		}

		// turn opens a window when the scheduler waits for one, for the specs that poll: a
		// window opening while the previous check runs is lost, and the next poll opens another.
		turn := func() {
			if clock.HasWaiters() {
				clock.Step(time.Minute)
			}
		}

		// verdicts reconciles until the monitor counts n images with a verdict.
		verdicts := func(n int32) {
			GinkgoHelper()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Available + originOf(name).Unavailable
			}).Should(Equal(n))
		}

		// entryOf returns the unavailableImages entry of ref, nil when there is none.
		entryOf := func(ref string) *kuikv1alpha1.UnavailableImage {
			for _, e := range monitorStatusOf(name).UnavailableImages {
				if e.Ref == ref {
					return &e
				}
			}
			return nil
		}

		// unavailable reconciles until unavailableImages holds an entry for ref, and returns it.
		unavailable := func(ref string) kuikv1alpha1.UnavailableImage {
			GinkgoHelper()
			var entry *kuikv1alpha1.UnavailableImage
			Eventually(func() *kuikv1alpha1.UnavailableImage {
				reconcileIt()
				entry = entryOf(ref)
				return entry
			}).ShouldNot(BeNil())
			return *entry
		}

		// ringSize returns the size of the ring of the monitor on host, and whether it exists.
		ringSize := func(host string) (float64, bool) {
			scheduling := prometheus.NewRegistry()
			scheduling.MustRegister(scheduler.Collector())
			return gauge(scheduling, "kuik_check_ring_images", map[string]string{
				labelKind: kindImageMonitorLabel, labelName: name, labelRegistry: host,
			})
		}

		// originUnavailable returns the kuik_image_origin_unavailable series of ref, and
		// whether it exists.
		originUnavailable := func(src *registrytest.Registry, ref string, reason kuikv1alpha1.CheckFailureReason) (float64, bool) {
			return gauge(registry, "kuik_image_origin_unavailable", map[string]string{
				labelKind: kindImageMonitorLabel, labelName: name, labelImage: ref,
				labelRegistry: src.Host(), labelReason: string(reason),
			})
		}

		It("gives the scheduler one ring per registry host, holding the references tracked on that host", func() {
			first := source("acme/app", "acme/tool")
			second := source("acme/app")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{
				running("a", image(first, "acme/app")),
				running("b", image(first, "acme/tool")),
				running("c", image(second, "acme/app")),
			})
			reconcileIt()
			size, ok := ringSize(first.Host())
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(2.0))
			size, ok = ringSize(second.Host())
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(1.0))

			// Two windows of each host: the first one reads both of its references.
			window()
			verdicts(2)
			window()
			verdicts(3)
			Expect(checked(first, "acme/app")()).To(Equal(1))
			Expect(checked(first, "acme/tool")()).To(Equal(1))
			Expect(checked(second, "acme/app")()).To(BeNumerically(">=", 1))
		})

		It("removes the ring of a host it no longer tracks anything on", func() {
			kept := source("acme/app")
			left := source("acme/app")
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) {
				im.Spec.UnusedImageRetention = &metav1.Duration{}
			})
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, image(kept, "acme/app"))})
			leaving := runningPod(ns, []container{running(appContainer, image(left, "acme/app"))})
			reconcileIt()
			_, ok := ringSize(left.Host())
			Expect(ok).To(BeTrue())

			deletePod(leaving)
			reconcileIt()
			_, ok = ringSize(left.Host())
			Expect(ok).To(BeFalse())
			_, ok = ringSize(kept.Host())
			Expect(ok).To(BeTrue())
			Expect(monitorStatusOf(name).Checks).NotTo(BeNil())
			Expect(monitorStatusOf(name).Checks.Registries).To(ConsistOf(HaveField("Registry", kept.Host())))
		})

		It("resumes a ring from the cursor its status persisted", func() {
			src := source("acme/app", "acme/tool")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{
				running("a", image(src, "acme/app")),
				running("b", image(src, "acme/tool")),
			})
			reconcileIt()
			window()
			verdicts(1)
			Expect(checked(src, "acme/tool")()).To(BeZero())
			Expect(monitorStatusOf(name).Checks.Registries).To(ConsistOf(HaveField("Cursor", image(src, "acme/app"))))

			// A new process: its own scheduler, its first window a full interval away.
			restart()
			reconcileIt()
			src.Reset()
			window()
			Eventually(checked(src, "acme/tool")).Should(Equal(1))
			Expect(checked(src, "acme/app")()).To(BeZero())
		})

		It("keeps its persisted cursors while a selector does not parse", func() {
			src := source("acme/app", "acme/tool")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{
				running("a", image(src, "acme/app")),
				running("b", image(src, "acme/tool")),
			})
			reconcileIt()
			window()
			verdicts(1)

			// A new process starts while the selector does not parse: it tracks nothing.
			restart()
			updateMonitor(invalidSelector)
			reconcileIt()
			Expect(monitorStatusOf(name).Checks).NotTo(BeNil())
			Expect(monitorStatusOf(name).Checks.Registries).To(ConsistOf(HaveField("Cursor", image(src, "acme/app"))))

			updateMonitor(func(im *kuikv1alpha1.ImageMonitor) { im.Spec.PodSelector = nil })
			reconcileIt()
			src.Reset()
			window()
			Eventually(checked(src, "acme/tool")).Should(Equal(1))
			Expect(checked(src, "acme/app")()).To(BeZero())
		})

		It("reports the health of its rings in checks.registries", func() {
			src := source("acme/app")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, image(src, "acme/app"))})
			// Outside the wait: the first reconcile of a process can outlast it.
			reconcileIt()
			Eventually(func() *metav1.Duration {
				turn()
				reconcileIt()
				checks := monitorStatusOf(name).Checks
				if checks == nil || len(checks.Registries) == 0 {
					return nil
				}
				return checks.Registries[0].CycleDuration
			}).ShouldNot(BeNil())

			ring := monitorStatusOf(name).Checks.Registries[0]
			Expect(ring.Registry).To(Equal(src.Host()))
			Expect(ring.Images).To(Equal(int32(1)))
			Expect(ring.Cursor).To(Equal(image(src, "acme/app")))
			Expect(ring.CycleStarted).NotTo(BeNil())
		})

		It("keeps checking a retained image", func() {
			retained := source("acme/app")
			other := source("acme/other")
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, image(other, "acme/other"))})
			pod := runningPod(ns, []container{running(appContainer, image(retained, "acme/app"))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(ConsistOf(HaveField("Ref", image(retained, "acme/app"))))

			window()
			Eventually(checked(retained, "acme/app")).Should(Equal(1))
			verdicts(2)
			Expect(originOf(name).Available).To(Equal(int32(2)))
		})

		It("counts an image by the verdict of its last check, available or unavailable, and leaves out one not checked yet", func() {
			// The ring reads acme/app, then acme/gone, which the registry lacks, then acme/zzz.
			src := source("acme/app", "acme/zzz")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{
				running("a", image(src, "acme/app")),
				running("b", image(src, "acme/gone")),
				running("c", image(src, "acme/zzz")),
			})
			reconcileIt()
			window()
			verdicts(1)
			window()
			verdicts(2)
			origin := originOf(name)
			Expect(origin.Tracked).To(Equal(int32(3)))
			Expect(origin.Available).To(Equal(int32(1)))
			Expect(origin.Unavailable).To(Equal(int32(1)))
		})

		It("lists an origin whose check failed in unavailableImages, with the reason and the number of pods declaring it", func() {
			src := source()
			newMonitor(name)
			ns := selectedNamespace()
			gone := image(src, "acme/gone")
			runningPod(ns, []container{running(appContainer, gone)})
			runningPod(ns, []container{running(appContainer, gone)})
			reconcileIt()
			window()
			entry := unavailable(gone)
			Expect(entry.Reason).To(Equal(kuikv1alpha1.CheckManifestNotFound))
			Expect(entry.Pods).To(Equal(int32(2)))
			Expect(entry.Since.Time).To(BeTemporally("==", clock.Now()))
		})

		It("keeps the since of an unavailableImages entry while the failure lasts", func() {
			src := source()
			newMonitor(name)
			gone := image(src, "acme/gone")
			runningPod(selectedNamespace(), []container{running(appContainer, gone)})
			reconcileIt()
			window()
			since := unavailable(gone).Since

			// A new process reads the failure back from the status, and its own check fails
			// for another reason: the failure goes on.
			restart()
			reconcileIt()
			Expect(entryOf(gone)).NotTo(BeNil())
			Expect(entryOf(gone).Since.Time).To(BeTemporally("==", since.Time))
			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusTooManyRequests, nil))
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason {
				reconcileIt()
				if e := entryOf(gone); e != nil {
					return e.Reason
				}
				return ""
			}).Should(Equal(kuikv1alpha1.CheckQuotaExceeded))
			Expect(entryOf(gone).Since.Time).To(BeTemporally("==", since.Time))
		})

		It("removes an unavailableImages entry once the image answers again", func() {
			src := source()
			newMonitor(name)
			gone := image(src, "acme/gone")
			runningPod(selectedNamespace(), []container{running(appContainer, gone)})
			reconcileIt()
			window()
			unavailable(gone)

			src.Push("acme/gone:v1", registrytest.Image())
			Eventually(func() []kuikv1alpha1.UnavailableImage {
				turn()
				reconcileIt()
				return monitorStatusOf(name).UnavailableImages
			}).Should(BeEmpty())
			Expect(originOf(name).Available).To(Equal(int32(1)))
			Expect(originOf(name).Unavailable).To(BeZero())
		})

		It("sets ImagesUnavailable with reason ChecksFailed while an origin fails its check, and removes it once none does", func() {
			src := source()
			newMonitor(name)
			gone := image(src, "acme/gone")
			runningPod(selectedNamespace(), []container{running(appContainer, gone)})
			reconcileIt()
			window()
			unavailable(gone)
			unavailableCondition := func() *metav1.Condition {
				return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionImagesUnavailable)
			}
			Expect(unavailableCondition()).NotTo(BeNil())
			Expect(unavailableCondition().Status).To(Equal(metav1.ConditionTrue))
			Expect(unavailableCondition().Reason).To(Equal(kuikv1alpha1.ReasonChecksFailed))

			src.Push("acme/gone:v1", registrytest.Image())
			Eventually(func() *metav1.Condition {
				turn()
				reconcileIt()
				return unavailableCondition()
			}).Should(BeNil())
		})

		It("emits no event when a tracked origin becomes unavailable", func() {
			src := source()
			newMonitor(name)
			gone := image(src, "acme/gone")
			runningPod(selectedNamespace(), []container{running(appContainer, gone)})
			reconcileIt()
			window()
			unavailable(gone)
			reconcileIt()
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			Expect(recorder.events).To(BeEmpty())
		})

		It("exports kuik_images_checked by the state of each origin, running, standby or retained, and the verdict of its last check, leaving out an origin not checked yet", func() {
			// One ring per host, one image checked per ring and window: after one window, every
			// host has one verdict, and the second image of runningHost stays unchecked.
			runningHost, standbyHost, retainedHost := source("acme/app", "acme/next"), source(), source("acme/old")
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{
				running("a", image(runningHost, "acme/app")),
				running("b", image(runningHost, "acme/next")),
			})
			runningPod(ns, []container{routedToGhcr(image(standbyHost, "acme/routed"))})
			gone := runningPod(ns, []container{running(appContainer, image(retainedHost, "acme/old"))})
			reconcileIt()
			deletePod(gone)
			reconcileIt()
			window()
			verdicts(3)

			origin := map[string]string{labelKind: kindImageMonitorLabel, labelName: name, labelReference: imagemetrics.ReferenceOrigin}
			for state, want := range map[string]float64{imagemetrics.StateRunning: 2, imagemetrics.StateStandby: 1, imagemetrics.StateRetained: 1} {
				labels := maps.Clone(origin)
				labels[labelState] = state
				v, ok := gauge(registry, "kuik_images_tracked", labels)
				Expect(ok).To(BeTrue(), state)
				Expect(v).To(Equal(want), state)
			}
			expectChecked(registry, origin, map[checkedCell]float64{
				{imagemetrics.StateRunning, availabilityAvailable}:   1,
				{imagemetrics.StateStandby, availabilityUnavailable}: 1,
				{imagemetrics.StateRetained, availabilityAvailable}:  1,
			})
		})

		It("exports kuik_registry_requests_total, counting its checks of a source registry", func() {
			src := source("acme/app")
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, image(src, "acme/app"))})
			reconcileIt()
			window()
			verdicts(1)
			Expect(counter(registry, "kuik_registry_requests_total", map[string]string{
				labelRegistry: src.Host(), labelOperation: "Check", labelResult: "Ok",
			})).To(BeNumerically(">=", 1))
		})

		It("exports one kuik_image_origin_unavailable series per failing origin, deleted once it answers", func() {
			src := source()
			newMonitor(name)
			first, second := image(src, "acme/first"), image(src, "acme/second")
			runningPod(selectedNamespace(), []container{running("a", first), running("b", second)})
			reconcileIt()
			window()
			unavailable(first)
			window()
			unavailable(second)
			for _, ref := range []string{first, second} {
				v, ok := originUnavailable(src, ref, kuikv1alpha1.CheckManifestNotFound)
				Expect(ok).To(BeTrue(), ref)
				Expect(v).To(Equal(1.0), ref)
			}

			src.Push("acme/first:v1", registrytest.Image())
			Eventually(func() bool {
				turn()
				reconcileIt()
				_, ok := originUnavailable(src, first, kuikv1alpha1.CheckManifestNotFound)
				return ok
			}).Should(BeFalse())
			_, ok := originUnavailable(src, second, kuikv1alpha1.CheckManifestNotFound)
			Expect(ok).To(BeTrue())
		})

		It("labels the kuik_image_origin_unavailable series of a failing origin with its state, running, standby or retained, replaced when the state changes", func() {
			src := source("acme/kept")
			newMonitor(name)
			ns := selectedNamespace()
			carried, routed := image(src, "acme/carried"), image(src, "acme/routed")
			// acme/kept keeps a pod selected once the pod of acme/carried is gone.
			runningPod(ns, []container{running(appContainer, image(src, "acme/kept"))})
			pod := runningPod(ns, []container{running(appContainer, carried)})
			runningPod(ns, []container{routedToGhcr(routed)})
			// in reports, after one more turn of the ring, whether the series of ref carries state.
			in := func(ref, state string) func() bool {
				return func() bool {
					turn()
					reconcileIt()
					_, ok := gauge(registry, "kuik_image_origin_unavailable", map[string]string{
						labelKind: kindImageMonitorLabel, labelName: name, labelImage: ref, labelState: state,
					})
					return ok
				}
			}
			Eventually(in(carried, "running")).Should(BeTrue())
			Eventually(in(routed, "standby")).Should(BeTrue())

			deletePod(pod)
			Eventually(in(carried, "retained")).Should(BeTrue())
			Expect(in(carried, "running")()).To(BeFalse())
		})

		It("starts from an empty memory when deleted and created again under the same name before a reconcile sees it gone", func() {
			// The registry refuses every anonymous check.
			src := source()
			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil))
			denied := image(src, "acme/denied")
			im := newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, denied)})
			reconcileIt()
			window()
			unavailable(denied)
			Expect(recorder.withReason("AnonymousAccessDenied")).To(HaveLen(1))

			Expect(k8sClient.Delete(ctx, im)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: name}, &kuikv1alpha1.ImageMonitor{}))
			}).Should(BeTrue())
			newMonitor(name)
			reconcileIt()
			Expect(monitorStatusOf(name).UnavailableImages).To(BeEmpty())

			window()
			unavailable(denied)
			Expect(recorder.withReason("AnonymousAccessDenied")).To(HaveLen(2))
		})

		It("removes its rings from the scheduler when deleted", func() {
			src := source("acme/app")
			im := newMonitor(name)
			gone := image(src, "acme/gone")
			runningPod(selectedNamespace(), []container{running(appContainer, image(src, "acme/app")), running("b", gone)})
			reconcileIt()
			_, ok := ringSize(src.Host())
			Expect(ok).To(BeTrue())
			window()
			verdicts(1)
			window()
			unavailable(gone)
			_, ok = originUnavailable(src, gone, kuikv1alpha1.CheckManifestNotFound)
			Expect(ok).To(BeTrue())

			Expect(k8sClient.Delete(ctx, im)).To(Succeed())
			reconcileIt()
			_, ok = ringSize(src.Host())
			Expect(ok).To(BeFalse())
			_, ok = originUnavailable(src, gone, kuikv1alpha1.CheckManifestNotFound)
			Expect(ok).To(BeFalse())
		})

		It("reports Unreachable for a check that failed without an answer from the registry", func() {
			Expect(checkFailure(errors.New("dial tcp: connection refused"))).To(Equal(kuikv1alpha1.CheckUnreachable))
		})
	})

	// Every registry of these specs serves plain HTTP on loopback, where go-containerregistry
	// falls back to plain HTTP whatever insecure says: the tls entry the reconciler holds for
	// each refuses that fallback, so that only a check declared insecure reaches it.
	Context("the transport of an origin", func() {
		const (
			password = "s3cr3t"
			// transportLabel selects the pods an ImageAlternative of these specs applies to.
			transportLabel = "transport"
			plainHTTP      = "http"
		)
		var (
			fallbackAuth []auth.FallbackAuthEntry
			// stopScheduler stops the scheduler, as a process ending would.
			stopScheduler context.CancelFunc
			// tlsHosts are the registries the reconciler holds a tls entry for.
			tlsHosts []*registrytest.Registry
		)

		// start builds a reconciler checking with fallbackAuth, holding a tls entry for each of
		// tlsHosts, on a scheduler of its own paced every minute on the fake clock, as a new
		// process would.
		start := func() {
			GinkgoHelper()
			if stopScheduler != nil {
				stopScheduler()
			}
			cfg := mirrorConfig()
			cfg.FallbackAuth = fallbackAuth
			scheduler := pacing.New(clock, cfg)
			schedulerCtx, stop := context.WithCancel(ctx)
			go func() { _ = scheduler.Start(schedulerCtx) }()
			DeferCleanup(stop)
			stopScheduler = stop
			registry = prometheus.NewRegistry()
			var err error
			reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
				APIReader:                k8sClient,
				ClusterResourceNamespace: installNamespace,
				Recorder:                 recorder,
				Registerer:               registry,
				Clock:                    clock,
				Scheduler:                scheduler,
				Registry:                 tlsClient(tlsHosts...),
				Config:                   cfg,
			})
			Expect(err).NotTo(HaveOccurred())
		}
		BeforeEach(func() {
			fallbackAuth, stopScheduler, tlsHosts = nil, nil, nil
			createNamespace(installNamespace, nil)
		})

		// serve starts a registry holding acme/app:v1, requiring the credentials of registryUser
		// when protected, closed when the spec ends, with a tls entry in the next reconciler.
		serve := func(protected bool) *registrytest.Registry {
			GinkgoHelper()
			var opts []registrytest.Option
			if protected {
				opts = append(opts, registrytest.WithBasicAuth(registryUser, password))
			}
			src := registrytest.New(opts...)
			DeferCleanup(src.Close)
			src.Push("acme/app:v1", registrytest.Image())
			src.Reset()
			tlsHosts = append(tlsHosts, src)
			return src
		}

		app := func(src *registrytest.Registry) string {
			return src.Host() + "/acme/app:v1"
		}

		// secure is the entry naming acme/app on src, not insecure.
		secure := func(src *registrytest.Registry) kuikv1alpha1.Alternative {
			return kuikv1alpha1.Alternative{Repository: src.Host() + "/acme/app"}
		}

		// declare creates an ImageAlternative of entries applying to the namespaces the monitor
		// selects, shaped by mutate.
		declare := func(entries []kuikv1alpha1.Alternative, mutate ...func(*kuikv1alpha1.ImageAlternative)) *kuikv1alpha1.ImageAlternative {
			GinkgoHelper()
			ia := &kuikv1alpha1.ImageAlternative{
				ObjectMeta: metav1.ObjectMeta{Name: unique("ia")},
				Spec: kuikv1alpha1.ImageAlternativeSpec{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: name}},
					Alternatives:      entries,
				},
			}
			for _, m := range mutate {
				m(ia)
			}
			Expect(k8sClient.Create(ctx, ia)).To(Succeed())
			return ia
		}
		// insecureFor declares src insecure, next to an alternative no check reads.
		insecureFor := func(src *registrytest.Registry, mutate ...func(*kuikv1alpha1.ImageAlternative)) *kuikv1alpha1.ImageAlternative {
			GinkgoHelper()
			return declare([]kuikv1alpha1.Alternative{appEntry(src), {Repository: "alternative.invalid/acme/app"}}, mutate...)
		}
		toLabelled := func(ia *kuikv1alpha1.ImageAlternative) {
			ia.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{transportLabel: plainHTTP}}
		}
		// keep runs, in ns, an image of a registry no tls entry names, which keeps the selection
		// non-empty once the other pods are gone.
		keep := func(ns string) {
			GinkgoHelper()
			keeper := registrytest.New()
			DeferCleanup(keeper.Close)
			keeper.Push("acme/keeper:v1", registrytest.Image())
			runningPod(ns, []container{running(appContainer, keeper.Host()+"/acme/keeper:v1")})
		}

		window := func() {
			GinkgoHelper()
			Eventually(clock.HasWaiters).Should(BeTrue())
			clock.Step(time.Minute)
		}

		// verdicts reconciles until the monitor counts n origins with a verdict, and returns the
		// origin counts.
		verdicts := func(n int32) kuikv1alpha1.ImageCounts {
			GinkgoHelper()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Available + originOf(name).Unavailable
			}).Should(Equal(n))
			return originOf(name)
		}

		// reasonOf is the reason unavailableImages gives ref, empty when it lists it not.
		reasonOf := func(ref string) kuikv1alpha1.CheckFailureReason {
			for _, e := range monitorStatusOf(name).UnavailableImages {
				if e.Ref == ref {
					return e.Reason
				}
			}
			return ""
		}

		It("checks an origin the entry it matches declares insecure over plain HTTP, even when its host has a tls entry and alternatives are not monitored", func() {
			src := serve(false)
			start()
			newMonitor(name)
			insecureFor(src)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Expect(verdicts(1).Available).To(Equal(int32(1)))
		})

		It("never checks an origin declared insecure with the auth of the entry it matches", func() {
			src := serve(true)
			start()
			newMonitor(name)
			entry := appEntry(src)
			entry.Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), registryUser, password)}}
			declare([]kuikv1alpha1.Alternative{entry, {Repository: "alternative.invalid/acme/app"}})
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			// Reached over plain HTTP, and refused: no credential was sent.
			Expect(verdicts(1).Unavailable).To(Equal(int32(1)))
			Expect(reasonOf(app(src))).To(Equal(kuikv1alpha1.CheckUnauthorized))
		})

		It("sends the pull secrets of its pods and fallbackAuth over plain HTTP for an origin declared insecure that no secure entry offers", func() {
			withPullSecret, withFallback := serve(true), serve(true)
			fallbackAuth = []auth.FallbackAuthEntry{{
				RepositoryGroup: withFallback.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(withFallback.Host(), registryUser, password)},
			}}
			start()
			newMonitor(name)
			insecureFor(withPullSecret)
			insecureFor(withFallback)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(withPullSecret))},
				withPullSecrets(pullSecret(ns, withPullSecret.Host(), password)))
			runningPod(ns, []container{running(appContainer, app(withFallback))})
			reconcileIt()
			window()
			Expect(verdicts(2).Available).To(Equal(int32(2)))
		})

		// The check reaches the registry over plain HTTP once HTTPS gave no answer, but with none of
		// the shared credentials: the registry refuses it.
		It("keeps the pull secrets and fallbackAuth of an origin declared insecure on HTTPS while another ImageAlternative offers it through a secure entry", func() {
			src, other := serve(true), serve(false)
			fallbackAuth = []auth.FallbackAuthEntry{{
				RepositoryGroup: src.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), registryUser, password)},
			}}
			start()
			monitorAlternatives := true
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) { im.Spec.MonitorAlternatives = &monitorAlternatives })
			insecureFor(src)
			declare([]kuikv1alpha1.Alternative{secure(other), secure(src)})
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))}, withPullSecrets(pullSecret(ns, src.Host(), password)))
			runningPod(ns, []container{running(appContainer, app(other))})
			reconcileIt()
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason {
				reconcileIt()
				return reasonOf(app(src))
			}).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			Expect(src.Requests("", "")).NotTo(ContainElement(HaveField("Authorized", BeTrue())))
		})

		It("does not hand the verdict of a secure origin to a monitor reading the same image through an insecure entry alone", func() {
			// src gives no answer over HTTPS. The monitor under test runs it as a secure origin,
			// so fallbackAuth never reaches it over plain HTTP; the other reads it as an
			// alternative alone, which sends fallbackAuth there.
			src := serve(true)
			keeper := registrytest.New()
			DeferCleanup(keeper.Close)
			keeper.Push("acme/keeper:v1", registrytest.Image())
			fallbackAuth = []auth.FallbackAuthEntry{{
				RepositoryGroup: src.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), registryUser, password)},
			}}
			start()
			monitoring := func(im *kuikv1alpha1.ImageMonitor) {
				on := true
				im.Spec.MonitorAlternatives = &on
			}
			newMonitor(name, monitoring)
			other := unique("imon")
			newMonitor(other, monitoring)
			otherNs := unique("ns")
			createNamespace(otherNs, map[string]string{testLabel: other})
			origin := keeper.Host() + "/acme/keeper:v1"
			labels := withPodLabels(map[string]string{transportLabel: plainHTTP})
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, origin)}, labels)
			runningPod(ns, []container{running(appContainer, app(src))})
			runningPod(otherNs, []container{running(appContainer, origin)}, labels)
			declare([]kuikv1alpha1.Alternative{{Repository: keeper.Host() + "/acme/keeper"}, appEntry(src)},
				toLabelled, func(ia *kuikv1alpha1.ImageAlternative) {
					ia.Spec.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
						{Key: testLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{name, other}},
					}}
				})
			reconcileOther := func() {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: other}})
				Expect(err).NotTo(HaveOccurred())
			}
			reconcileIt()
			reconcileOther()

			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason {
				reconcileIt()
				return reasonOf(app(src))
			}).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			window()
			counts := func() kuikv1alpha1.ImageCounts {
				reconcileOther()
				if a := monitorStatusOf(other).Images.Alternatives; a != nil {
					return *a
				}
				return kuikv1alpha1.ImageCounts{}
			}
			Eventually(func() int32 { c := counts(); return c.Available + c.Unavailable }).Should(Equal(int32(1)))
			Expect(counts().Available).To(Equal(int32(1)))
		})

		It("gives a monitor and a drift check reading one origin with the same pull secrets one identity, whatever its transport", func() {
			const ref = "registry.example.com/acme/app:v1"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team"},
				Spec:       corev1.PodSpec{ImagePullSecrets: []corev1.LocalObjectReference{{Name: "pull"}}},
			}
			for _, insecure := range []bool{false, true} {
				monitors := &ImageMonitorReconciler{monitors: map[string]*monitorMemory{"m": {
					declaring:       map[string][]*corev1.Pod{ref: {pod}},
					origins:         map[string]bool{ref: true},
					insecureOrigins: map[string]bool{ref: insecure},
				}}}
				state := newMirrorState()
				state.declaring = map[string]*corev1.Pod{ref: pod}
				state.origins = map[string]routing.Config{ref: {Insecure: insecure}}
				mirrors := &ImageMirrorReconciler{states: map[string]*mirrorState{"m": state}}
				Expect(driftChecker{r: mirrors, name: "m"}.Identity(ref)).
					To(Equal(monitorChecker{r: monitors, name: "m"}.Identity(ref)))
			}
		})

		It("reaches over plain HTTP an origin declared insecure that another ImageAlternative offers through a secure entry, when it gives no answer over HTTPS", func() {
			src, other := serve(false), serve(false)
			start()
			monitorAlternatives := true
			newMonitor(name, func(im *kuikv1alpha1.ImageMonitor) { im.Spec.MonitorAlternatives = &monitorAlternatives })
			insecureFor(src)
			declare([]kuikv1alpha1.Alternative{secure(other), secure(src)})
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))})
			runningPod(ns, []container{running(appContainer, app(other))})
			reconcileIt()
			window()
			// other, offered securely only, stays on HTTPS and fails; src answers over plain HTTP.
			Expect(verdicts(2).Available).To(Equal(int32(1)))
			Expect(reasonOf(app(src))).To(BeEmpty())
			Expect(reasonOf(app(other))).To(Equal(kuikv1alpha1.CheckUnreachable))
		})

		It("checks an origin over plain HTTP when the ImageAlternative declaring it insecure applies to one of the pods declaring it only", func() {
			src := serve(false)
			start()
			newMonitor(name)
			insecureFor(src, toLabelled)
			ns := selectedNamespace()
			// The pod the ImageAlternative leaves out comes first by name.
			runningPod(ns, []container{running(appContainer, app(src))}, withPodName("a-"+unique("pod")))
			runningPod(ns, []container{running(appContainer, app(src))}, withPodName("b-"+unique("pod")),
				withPodLabels(map[string]string{transportLabel: plainHTTP}))
			reconcileIt()
			window()
			Expect(verdicts(1).Available).To(Equal(int32(1)))
		})

		// A guard: it passes before origins took the transport of their entries, and pins that
		// the selectors of the ImageAlternative bound it.
		It("keeps checking an origin over HTTPS when the ImageAlternative declaring it insecure applies to none of the pods declaring it", func() {
			src := serve(false)
			start()
			newMonitor(name)
			insecureFor(src, toLabelled)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Expect(verdicts(1).Unavailable).To(Equal(int32(1)))
			Expect(reasonOf(app(src))).To(Equal(kuikv1alpha1.CheckUnreachable))
		})

		It("keeps checking a retained origin over the transport its pods were offered", func() {
			offered, leftOut := serve(false), serve(false)
			start()
			newMonitor(name)
			insecureFor(offered, toLabelled)
			insecureFor(leftOut, toLabelled)
			ns := selectedNamespace()
			keep(ns)
			first := runningPod(ns, []container{running(appContainer, app(offered))}, withPodLabels(map[string]string{transportLabel: plainHTTP}))
			second := runningPod(ns, []container{running(appContainer, app(leftOut))})
			reconcileIt()
			deletePod(first)
			deletePod(second)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(2))
			window()
			// The keeper and the origin its pods were offered over plain HTTP answer; the other
			// stays on HTTPS, though unscoped its ImageAlternative would declare it insecure.
			counts := verdicts(3)
			Expect(counts.Available).To(Equal(int32(2)))
			Expect(reasonOf(app(leftOut))).To(Equal(kuikv1alpha1.CheckUnreachable))
		})

		It("checks a retained origin over HTTPS again once no ImageAlternative declares it insecure", func() {
			src := serve(false)
			start()
			newMonitor(name)
			ia := insecureFor(src)
			ns := selectedNamespace()
			keep(ns)
			pod := runningPod(ns, []container{running(appContainer, app(src))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			window()
			Expect(verdicts(2).Available).To(Equal(int32(2)))

			Expect(k8sClient.Delete(ctx, ia)).To(Succeed())
			Eventually(func() kuikv1alpha1.CheckFailureReason {
				reconcileIt()
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				return reasonOf(app(src))
			}).Should(Equal(kuikv1alpha1.CheckUnreachable))
		})

		It("takes the transport of an origin from a static pod and from a container under imagePullPolicy Never", func() {
			static, never := serve(false), serve(false)
			start()
			newMonitor(name)
			insecureFor(static)
			insecureFor(never)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(static))}, asStaticPod())
			runningPod(ns, []container{running(appContainer, app(never))}, withPullPolicy(appContainer, corev1.PullNever))
			reconcileIt()
			window()
			Expect(verdicts(2).Available).To(Equal(int32(2)))
		})

		It("checks a retained origin over plain HTTP after a restart when any ImageAlternative declares it insecure, whatever its selectors", func() {
			src := serve(false)
			start()
			newMonitor(name)
			insecureFor(src, toLabelled)
			ns := selectedNamespace()
			keep(ns)
			pod := runningPod(ns, []container{running(appContainer, app(src))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(ConsistOf(HaveField("Ref", app(src))))

			// A new process never saw its pods: it matches every ImageAlternative, whatever it
			// selects.
			start()
			reconcileIt()
			window()
			Expect(verdicts(2).Available).To(Equal(int32(2)))
		})
	})

	Context("credentials", func() {
		const (
			user     = registryUser
			password = "s3cr3t"
		)
		var (
			fallbackAuth []auth.FallbackAuthEntry
			// stopScheduler stops the scheduler, as a process ending would.
			stopScheduler context.CancelFunc
		)

		// start builds a reconciler checking with fallbackAuth on a scheduler of its own,
		// paced every minute on the fake clock, as a new process would. Its series go to a new
		// registry.
		start := func() {
			GinkgoHelper()
			pacingConfig := mirrorConfig()
			pacingConfig.FallbackAuth = fallbackAuth
			scheduler := pacing.New(clock, pacingConfig)
			schedulerCtx, stop := context.WithCancel(ctx)
			go func() { _ = scheduler.Start(schedulerCtx) }()
			DeferCleanup(stop)
			stopScheduler = stop
			registry = prometheus.NewRegistry()
			var err error
			reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
				APIReader:                k8sClient,
				ClusterResourceNamespace: installNamespace,
				Recorder:                 recorder,
				Registerer:               registry,
				Clock:                    clock,
				Scheduler:                scheduler,
				Registry:                 kuikregistry.NewClient(),
				Config:                   pacingConfig,
			})
			Expect(err).NotTo(HaveOccurred())
		}
		BeforeEach(func() {
			fallbackAuth = nil
			createNamespace(installNamespace, nil)
		})

		// protected starts a registry refusing every request without the basic credentials of
		// user, holding acme/app:v1, closed when the spec ends, with no request recorded yet.
		protected := func() *registrytest.Registry {
			GinkgoHelper()
			src := registrytest.New(registrytest.WithBasicAuth(user, password))
			DeferCleanup(src.Close)
			src.Push("acme/app:v1", registrytest.Image())
			src.Reset()
			return src
		}

		// open starts a registry answering anyone, holding acme/app:v1.
		open := func() *registrytest.Registry {
			GinkgoHelper()
			src := registrytest.New()
			DeferCleanup(src.Close)
			src.Push("acme/app:v1", registrytest.Image())
			src.Reset()
			return src
		}

		app := func(src *registrytest.Registry) string {
			return src.Host() + "/acme/app:v1"
		}

		// fallback declares a fallbackAuth entry for repository, read from the Secret secret of
		// the install namespace.
		fallback := func(repository, repositoryGroup, secret string) {
			fallbackAuth = append(fallbackAuth, auth.FallbackAuthEntry{
				Repository: repository, RepositoryGroup: repositoryGroup,
				SecretRef: &kuikv1alpha1.SecretReference{Name: secret},
			})
		}

		// window opens the next check window of every host, once the scheduler waits for it.
		window := func() {
			GinkgoHelper()
			Eventually(clock.HasWaiters).Should(BeTrue())
			clock.Step(time.Minute)
		}

		// availability reconciles until the image has a verdict, and returns the origin counts.
		availability := func() kuikv1alpha1.ImageCounts {
			GinkgoHelper()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Available + originOf(name).Unavailable
			}).Should(Equal(int32(1)))
			return originOf(name)
		}

		readiness := func() *metav1.Condition {
			return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionReady)
		}

		It("checks an image with the imagePullSecrets of each pod declaring it, until one answers", func() {
			src := protected()
			start()
			newMonitor(name)
			ns := selectedNamespace()
			wrong := pullSecret(ns, src.Host(), "wrong")
			right := pullSecret(ns, src.Host(), password)
			// The pod read first carries the wrong credential, the other one the right one.
			runningPod(ns, []container{running(appContainer, app(src))}, withPodName("a-"+unique("pod")), withPullSecrets(wrong))
			runningPod(ns, []container{running(appContainer, app(src))}, withPodName("b-"+unique("pod")), withPullSecrets(right))
			reconcileIt()
			window()
			Expect(availability().Available).To(Equal(int32(1)))
		})

		It("checks an image with the most specific matching fallbackAuth entry", func() {
			src := protected()
			fallback("", src.Host(), createCredentials(src.Host(), user, "wrong"))
			fallback(src.Host()+"/acme/app", "", createCredentials(src.Host(), user, password))
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Expect(availability().Available).To(Equal(int32(1)))
		})

		It("checks an image anonymously when no credential applies", func() {
			src := open()
			// Credentials for other registries and other repositories only.
			fallback("registry.example.com/acme/app", "", createCredentials("registry.example.com", user, password))
			start()
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))},
				withPullSecrets(pullSecret(ns, "registry.example.com", password)))
			reconcileIt()
			window()
			Expect(availability().Available).To(Equal(int32(1)))
			heads := src.Requests(http.MethodHead, "/manifests/")
			Expect(heads).NotTo(BeEmpty())
			Expect(heads).To(HaveEach(HaveField("Authorized", BeFalse())))
		})

		It("keeps checking an image with the next credential when its fallbackAuth Secret is missing or malformed", func() {
			missing, malformed := open(), open()
			fallback("", missing.Host(), unique("missing"))
			notDockerConfig := unique("opaque")
			createSecret(installNamespace, notDockerConfig, corev1.SecretTypeOpaque)
			fallback("", malformed.Host(), notDockerConfig)
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running("a", app(missing)), running("b", app(malformed))})
			reconcileIt()
			window()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Available
			}).Should(Equal(int32(2)))
		})

		It("sets Ready to False with reason SecretNotFound when the fallbackAuth Secret of a tracked image is missing", func() {
			src := open()
			fallback("", src.Host(), unique("missing"))
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() string {
				reconcileIt()
				if c := readiness(); c != nil && c.Status == metav1.ConditionFalse {
					return c.Reason
				}
				return ""
			}).Should(Equal(kuikv1alpha1.ReasonSecretNotFound))
		})

		It("sets Ready to False with reason SecretMalformed when the fallbackAuth Secret of a tracked image is not a docker config", func() {
			src := open()
			notDockerConfig := unique("opaque")
			createSecret(installNamespace, notDockerConfig, corev1.SecretTypeOpaque)
			fallback("", src.Host(), notDockerConfig)
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() string {
				reconcileIt()
				if c := readiness(); c != nil && c.Status == metav1.ConditionFalse {
					return c.Reason
				}
				return ""
			}).Should(Equal(kuikv1alpha1.ReasonSecretMalformed))
		})

		// deniedAnonymously runs an image a protected registry refuses to an anonymous check
		// until it enters unavailableImages with Unauthorized, and returns the registry.
		deniedAnonymously := func() *registrytest.Registry {
			GinkgoHelper()
			src := protected()
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() []kuikv1alpha1.UnavailableImage {
				reconcileIt()
				return monitorStatusOf(name).UnavailableImages
			}).Should(ConsistOf(And(HaveField("Ref", app(src)), HaveField("Reason", kuikv1alpha1.CheckUnauthorized))))
			return src
		}

		It("emits AnonymousAccessDenied once when an origin starts failing an anonymous check with Unauthorized", func() {
			src := deniedAnonymously()
			denied := recorder.withReason("AnonymousAccessDenied")
			Expect(denied).To(HaveLen(1))
			Expect(denied[0].eventType).To(Equal(corev1.EventTypeWarning))
			Expect(denied[0].regarding.(*kuikv1alpha1.ImageMonitor).Name).To(Equal(name))
			Expect(denied[0].note).To(ContainSubstring(app(src)))

			// The next check fails the same way: the entry stays, and says it already.
			before := checked(src, "acme/app")()
			window()
			Eventually(checked(src, "acme/app")).Should(BeNumerically(">", before))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AnonymousAccessDenied")
			}).WithTimeout(500 * time.Millisecond).Should(HaveLen(1))
		})

		It("emits nothing again after a restart for an anomaly its status already holds", func() {
			src := deniedAnonymously()
			Expect(recorder.withReason("AnonymousAccessDenied")).To(HaveLen(1))

			stopScheduler()
			start()
			reconcileIt()
			before := checked(src, "acme/app")()
			window()
			Eventually(checked(src, "acme/app")).Should(BeNumerically(">", before))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AnonymousAccessDenied")
			}).WithTimeout(500 * time.Millisecond).Should(HaveLen(1))
		})

		// reasonOf reconciles and returns the reason of the unavailableImages entry of ref,
		// empty when there is none.
		reasonOf := func(ref string) kuikv1alpha1.CheckFailureReason {
			reconcileIt()
			for _, e := range monitorStatusOf(name).UnavailableImages {
				if e.Ref == ref {
					return e.Reason
				}
			}
			return ""
		}

		It("emits AnonymousAccessDenied once while an image keeps failing, alternating between Unauthorized and another reason", func() {
			// The registry answers each anonymous check with what the spec sets.
			src := open()
			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil))
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason { return reasonOf(app(src)) }).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			Expect(recorder.withReason("AnonymousAccessDenied")).To(HaveLen(1))

			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusTooManyRequests, nil))
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason { return reasonOf(app(src)) }).Should(Equal(kuikv1alpha1.CheckQuotaExceeded))

			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil))
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason { return reasonOf(app(src)) }).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			reconcileIt()
			Expect(recorder.withReason("AnonymousAccessDenied")).To(HaveLen(1))
		})

		It("emits no AnonymousAccessDenied when a check that sent a credential fails with Unauthorized", func() {
			src := protected()
			start()
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))},
				withPullSecrets(pullSecret(ns, src.Host(), "wrong")))
			reconcileIt()
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason { return reasonOf(app(src)) }).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AnonymousAccessDenied")
			}).WithTimeout(500 * time.Millisecond).Should(BeEmpty())
		})

		It("emits no AnonymousAccessDenied for an image a fallbackAuth entry covers, even when its Secret is missing", func() {
			// The registry refuses every check, which goes out anonymously: the Secret is missing.
			src := open()
			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil))
			fallback("", src.Host(), unique("missing"))
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() kuikv1alpha1.CheckFailureReason { return reasonOf(app(src)) }).Should(Equal(kuikv1alpha1.CheckUnauthorized))
			Expect(readiness()).NotTo(BeNil())
			Expect(readiness().Reason).To(Equal(kuikv1alpha1.ReasonSecretNotFound))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AnonymousAccessDenied")
			}).WithTimeout(500 * time.Millisecond).Should(BeEmpty())
		})

		It("sets Ready back to True with reason IsReady once the fallbackAuth Secret is created, without waiting for a check", func() {
			src := open()
			secret := unique("later")
			fallback("", src.Host(), secret)
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()
			window()
			Eventually(func() string {
				reconcileIt()
				if c := readiness(); c != nil && c.Status == metav1.ConditionFalse {
					return c.Reason
				}
				return ""
			}).Should(Equal(kuikv1alpha1.ReasonSecretNotFound))

			createSecret(installNamespace, secret, corev1.SecretTypeDockerConfigJson)
			reconcileIt()
			Expect(readiness()).NotTo(BeNil())
			Expect(readiness().Status).To(Equal(metav1.ConditionTrue))
			Expect(readiness().Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
		})

		It("checks an image with a fallbackAuth entry a config reload added", func() {
			src := protected()
			start()
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, app(src))})
			reconcileIt()

			reloaded := mirrorConfig()
			reloaded.FallbackAuth = []auth.FallbackAuthEntry{{
				RepositoryGroup: src.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), user, password)},
			}}
			reconciler.SetConfig(reloaded)
			window()
			Expect(availability().Available).To(Equal(int32(1)))
		})

		It("leaves AnonymousAccessDenied and Ready to the monitor whose ring sent the check, when another monitor reuses its verdict", func() {
			// denied refuses every anonymous check; covered is covered by a fallbackAuth entry
			// whose Secret is missing.
			deniedSrc := open()
			deniedSrc.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil))
			coveredSrc := open()
			fallback("", coveredSrc.Host(), unique("missing"))
			start()
			images := []container{running("a", app(deniedSrc)), running("b", app(coveredSrc))}

			// The other monitor holds the first ring of each host: it sends the checks of the
			// first window, which the monitor under test reuses at the second.
			other := unique("imon")
			newMonitor(other)
			otherNs := unique("ns")
			createNamespace(otherNs, map[string]string{testLabel: other})
			runningPod(otherNs, images)
			reconcileOther := func() {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: other}})
				Expect(err).NotTo(HaveOccurred())
			}
			reconcileOther()
			newMonitor(name)
			runningPod(selectedNamespace(), images)
			reconcileIt()

			window()
			Eventually(func() int32 {
				reconcileOther()
				return originOf(other).Unavailable
			}).Should(Equal(int32(1)))
			window()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Unavailable
			}).Should(Equal(int32(1)))
			reconcileOther()

			regarding := func(monitor string) int {
				n := 0
				for _, e := range recorder.withReason("AnonymousAccessDenied") {
					if e.regarding.(*kuikv1alpha1.ImageMonitor).Name == monitor {
						n++
					}
				}
				return n
			}
			Expect(regarding(other)).To(Equal(1))
			Expect(regarding(name)).To(BeZero())
			Expect(meta.FindStatusCondition(monitorStatusOf(other).Conditions, kuikv1alpha1.ConditionReady).Reason).To(Equal(kuikv1alpha1.ReasonSecretNotFound))
			Expect(readiness().Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
		})

		It("tries a pull secret copied in several namespaces once", func() {
			src := protected()
			start()
			newMonitor(name)
			for range 3 {
				ns := selectedNamespace()
				runningPod(ns, []container{running(appContainer, app(src))},
					withPullSecrets(pullSecret(ns, src.Host(), "wrong")))
			}
			reconcileIt()
			window()
			Expect(availability().Unavailable).To(Equal(int32(1)))
			Expect(checked(src, "acme/app")()).To(Equal(1))
		})

		It("tries the pull secrets of the pods before the fallbackAuth entry", func() {
			// The registry answers any credential, and records the password of each manifest HEAD.
			src := open()
			var (
				mu        sync.Mutex
				passwords []string
			)
			src.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if _, pass, ok := r.BasicAuth(); ok && r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					passwords = append(passwords, pass)
					mu.Unlock()
				}
				return false
			})
			fallback("", src.Host(), createCredentials(src.Host(), user, "from-fallback"))
			start()
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))},
				withPullSecrets(pullSecret(ns, src.Host(), "from-pod")))
			reconcileIt()
			window()
			Expect(availability().Available).To(Equal(int32(1)))
			mu.Lock()
			defer mu.Unlock()
			Expect(passwords).To(Equal([]string{"from-pod"}))
		})

		It("falls through to the fallbackAuth entry when the registry refuses the pull secrets of the pods", func() {
			src := protected()
			fallback("", src.Host(), createCredentials(src.Host(), user, password))
			start()
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, app(src))},
				withPullSecrets(pullSecret(ns, src.Host(), "wrong")))
			reconcileIt()
			window()
			Expect(availability().Available).To(Equal(int32(1)))
		})
	})

	Context("bounded lists", func() {
		// The cap holds whatever its value: a small one is exceeded by a handful of images.
		const capacity, over = 5, 6
		// unavailableList is the status field the capped list of failing origins goes to.
		const unavailableList = "unavailableImages"

		var (
			// stopScheduler stops the scheduler, as a process ending would.
			stopScheduler context.CancelFunc
			// checkPacing is the config the scheduler paces the checks with.
			checkPacing *config.Config
		)

		// start builds a reconciler capping its lists at capacity, checking on a scheduler of
		// its own, as a new process would. Its series go to a new registry.
		start := func() {
			GinkgoHelper()
			scheduler := pacing.New(clock, checkPacing)
			schedulerCtx, stop := context.WithCancel(ctx)
			go func() { _ = scheduler.Start(schedulerCtx) }()
			DeferCleanup(stop)
			stopScheduler = stop
			registry = prometheus.NewRegistry()
			var err error
			reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
				Recorder:     recorder,
				Registerer:   registry,
				Clock:        clock,
				Scheduler:    scheduler,
				Registry:     kuikregistry.NewClient(),
				ListCapacity: capacity,
			})
			Expect(err).NotTo(HaveOccurred())
		}
		BeforeEach(func() {
			checkPacing = mirrorConfig()
			start()
		})

		restart := func() {
			GinkgoHelper()
			stopScheduler()
			start()
		}

		// failing runs n images a registry lacks, acme/gone0:v1 onwards, and opens one window
		// per image, so that each one fails a minute after the previous one. It returns them.
		failing := func(n int) (*registrytest.Registry, []string) {
			GinkgoHelper()
			src := registrytest.New()
			DeferCleanup(src.Close)
			refs := make([]string, 0, n)
			containers := make([]container, 0, n)
			for i := range n {
				ref := fmt.Sprintf("%s/acme/gone%d:v1", src.Host(), i)
				refs = append(refs, ref)
				containers = append(containers, running(fmt.Sprintf("c%d", i), ref))
			}
			newMonitor(name)
			runningPod(selectedNamespace(), containers)
			reconcileIt()
			for i := range n {
				Eventually(clock.HasWaiters).Should(BeTrue())
				clock.Step(time.Minute)
				Eventually(func() int32 {
					reconcileIt()
					return originOf(name).Unavailable
				}).Should(Equal(int32(i + 1)))
			}
			return src, refs
		}

		pressure := func() *metav1.Condition {
			return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionListCapacityPressure)
		}

		It("sets ListCapacityPressure once an anomaly list nears the cap", func() {
			failing(capacity - 1)
			Expect(monitorStatusOf(name).UnavailableImages).To(HaveLen(capacity - 1))
			Expect(pressure()).NotTo(BeNil())
			Expect(pressure().Status).To(Equal(metav1.ConditionTrue))
			Expect(pressure().Reason).To(Equal(kuikv1alpha1.ReasonListNearCapacity))
			Expect(monitorStatusOf(name).Truncated).To(BeEmpty())
		})

		It("caps its anomaly lists, keeping the oldest entries and recording the rest in truncated", func() {
			// The images fail in the reverse order of their references: acme/gone5 first.
			src := registrytest.New()
			DeferCleanup(src.Close)
			im := newMonitor(name)
			refs := make([]string, 0, over)
			containers := make([]container, 0, over)
			for i := range over {
				ref := fmt.Sprintf("%s/acme/gone%d:v1", src.Host(), i)
				refs = append(refs, ref)
				containers = append(containers, running(fmt.Sprintf("c%d", i), ref))
				im.Status.UnavailableImages = append(im.Status.UnavailableImages, kuikv1alpha1.UnavailableImage{
					Ref: ref, Reason: kuikv1alpha1.CheckManifestNotFound, Pods: 1,
					Since: metav1.NewTime(clock.Now().Add(-time.Duration(i) * time.Minute)),
				})
			}
			Expect(k8sClient.Status().Update(ctx, im)).To(Succeed())
			runningPod(selectedNamespace(), containers)
			reconcileIt()

			status := monitorStatusOf(name)
			kept := make([]string, 0, len(status.UnavailableImages))
			for _, e := range status.UnavailableImages {
				kept = append(kept, e.Ref)
			}
			Expect(kept).To(Equal([]string{refs[5], refs[4], refs[3], refs[2], refs[1]}))
			Expect(status.Truncated).To(Equal(map[string]int32{unavailableList: 1}))
			Expect(status.Images.Origin.Unavailable).To(Equal(int32(over)))
			Expect(pressure()).NotTo(BeNil())
			Expect(pressure().Reason).To(Equal(kuikv1alpha1.ReasonListTruncated))
		})

		It("holds truncated, ListTruncated and the unavailable count a restart read back until its rings checked every image again", func() {
			src, _ := failing(over)
			restart()
			reconcileIt()
			status := monitorStatusOf(name)
			Expect(status.Truncated).To(Equal(map[string]int32{unavailableList: 1}))
			Expect(status.Images.Origin.Unavailable).To(Equal(int32(over)))
			Expect(pressure()).NotTo(BeNil())
			Expect(pressure().Reason).To(Equal(kuikv1alpha1.ReasonListTruncated))

			// The image the list left out answers again: the ring finds it on its lap.
			src.Push("acme/gone5:v1", registrytest.Image())
			Eventually(func() int32 {
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				reconcileIt()
				return originOf(name).Available
			}).Should(Equal(int32(1)))
			Expect(monitorStatusOf(name).Truncated).To(BeEmpty())
			Expect(originOf(name).Unavailable).To(Equal(int32(capacity)))
		})

		It("releases the counts a restart read back once every image it can check got a verdict, an unparseable reference aside", func() {
			src, _ := failing(over)
			// A reference no ring can check: an uppercase repository does not parse.
			runningPod(selectedNamespace(), []container{running(appContainer, "acme/BadName:v1")})
			reconcileIt()

			restart()
			reconcileIt()
			Expect(monitorStatusOf(name).Truncated).To(Equal(map[string]int32{unavailableList: 1}))

			// The image the list left out answers again: once the ring has read it, every image
			// it can check has a verdict.
			src.Push("acme/gone5:v1", registrytest.Image())
			Eventually(func() int32 {
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				reconcileIt()
				return originOf(name).Available
			}).Should(Equal(int32(1)))
			Expect(monitorStatusOf(name).Truncated).To(BeEmpty())
			Expect(originOf(name).Unavailable).To(Equal(int32(capacity)))
		})

		It("exports under state unknown the unavailable images a restart holds with no verdict yet, until its rings checked every image again, kuik_images_checked summing to the unavailable count of the status throughout", func() {
			src, _ := failing(over)
			origin := map[string]string{labelKind: kindImageMonitorLabel, labelName: name, labelReference: imagemetrics.ReferenceOrigin}
			// A restart reads the 5 listed failures back as verdicts: the one the list left out
			// has none, and only the unknown series can hold it.
			restart()
			reconcileIt()
			Expect(originOf(name).Unavailable).To(Equal(int32(over)))
			sum, unknown := checkedUnavailable(registry, origin)
			Expect(unknown).To(Equal(1.0))
			Expect(sum).To(Equal(float64(over)))

			// The image the list left out answers again: the ring finds it on its lap.
			src.Push("acme/gone5:v1", registrytest.Image())
			var mismatches []string
			Eventually(func() int32 {
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				reconcileIt()
				status := originOf(name)
				if sum, _ := checkedUnavailable(registry, origin); sum != float64(status.Unavailable) {
					mismatches = append(mismatches, fmt.Sprintf("series %v, status %d", sum, status.Unavailable))
				}
				return status.Available
			}).Should(Equal(int32(1)))
			Expect(mismatches).To(BeEmpty())
			sum, unknown = checkedUnavailable(registry, origin)
			Expect(unknown).To(BeZero())
			Expect(sum).To(Equal(float64(capacity)))
			expectChecked(registry, origin, map[checkedCell]float64{
				{imagemetrics.StateRunning, availabilityAvailable}:   1,
				{imagemetrics.StateRunning, availabilityUnavailable}: capacity,
			})
		})

		It("never counts more images with a verdict than it tracks after a restart", func() {
			// Six images fail on a registry checked every minute, then one on a registry checked
			// every hour: the newest failures, acme/gone5 and the slow one, are left out.
			src := registrytest.New()
			DeferCleanup(src.Close)
			slow := registrytest.New()
			DeferCleanup(slow.Close)
			checkPacing.Registries.Hosts = map[string]config.RegistryPacing{slow.Host(): {Check: &config.Window{
				Interval: &config.Duration{Duration: time.Hour}, Timeout: &config.Duration{},
			}}}
			restart()
			newMonitor(name)
			containers := make([]container, 0, over+1)
			containers = append(containers, running("slow", slow.Host()+"/acme/gone:v1"))
			for i := range over {
				containers = append(containers, running(fmt.Sprintf("c%d", i), fmt.Sprintf("%s/acme/gone%d:v1", src.Host(), i)))
			}
			runningPod(selectedNamespace(), containers)
			reconcileIt()
			step := func(d time.Duration, unavailable int32) {
				GinkgoHelper()
				Eventually(clock.HasWaiters).Should(BeTrue())
				clock.Step(d)
				Eventually(func() int32 {
					reconcileIt()
					return originOf(name).Unavailable
				}).Should(Equal(unavailable))
			}
			for i := range over {
				step(time.Minute, int32(i+1))
			}
			step(time.Hour, over+1)
			Expect(monitorStatusOf(name).Truncated).To(Equal(map[string]int32{unavailableList: 2}))

			// A new process: acme/gone5 answers again before the slow registry is read.
			restart()
			reconcileIt()
			src.Push("acme/gone5:v1", registrytest.Image())
			Eventually(func() int32 {
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				reconcileIt()
				return originOf(name).Available
			}).Should(Equal(int32(1)))
			origin := originOf(name)
			Expect(origin.Available + origin.Unavailable).To(BeNumerically("<=", origin.Tracked))
		})

		It("never caps retainedImages", func() {
			newMonitor(name)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, thanosImage)})
			containers := make([]container, 0, over)
			for i := range over {
				containers = append(containers, running(fmt.Sprintf("c%d", i), fmt.Sprintf("quay.io/acme/retained%d:v1", i)))
			}
			pod := runningPod(ns, containers)
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(over))
			Expect(monitorStatusOf(name).Truncated).To(BeEmpty())
		})

		It("keeps a series for every anomaly beyond the status cap", func() {
			src, refs := failing(over)
			Expect(monitorStatusOf(name).UnavailableImages).To(HaveLen(capacity))
			for _, ref := range refs {
				_, ok := gauge(registry, "kuik_image_origin_unavailable", map[string]string{
					labelKind: kindImageMonitorLabel, labelName: name, labelImage: ref, labelRegistry: src.Host(),
				})
				Expect(ok).To(BeTrue(), ref)
			}
		})

		It("exports the kuik_status_list_* series of its capped lists", func() {
			failing(over)
			labels := map[string]string{labelKind: kindImageMonitorLabel, labelName: name, "list": unavailableList}
			entries, ok := gauge(registry, "kuik_status_list_entries", labels)
			Expect(ok).To(BeTrue())
			Expect(entries).To(Equal(float64(capacity)))
			limit, ok := gauge(registry, "kuik_status_list_capacity", labels)
			Expect(ok).To(BeTrue())
			Expect(limit).To(Equal(float64(capacity)))
			Expect(counter(registry, "kuik_status_list_dropped_total", labels)).To(Equal(1.0))
		})
	})

	Context("alternatives", func() {
		// The registry host of the repositories the tracking specs name: no window opens in
		// them, so nothing ever reads it.
		const altHost = "registry.example.com"
		// labelled is the value of the pod labels the selectors of the specs match.
		const labelled = "yes"

		var (
			fallbackAuth []auth.FallbackAuthEntry
			listCapacity int
			scheduler    *pacing.Scheduler
			// stopScheduler stops the scheduler, as a process ending would.
			stopScheduler context.CancelFunc
		)

		// start builds a reconciler checking with fallbackAuth on a scheduler of its own, paced
		// every minute on the fake clock, capping its lists at listCapacity, as a new process
		// would. Its series go to a new registry.
		start := func() {
			GinkgoHelper()
			pacingConfig := mirrorConfig()
			pacingConfig.FallbackAuth = fallbackAuth
			scheduler = pacing.New(clock, pacingConfig)
			schedulerCtx, stop := context.WithCancel(ctx)
			go func() { _ = scheduler.Start(schedulerCtx) }()
			DeferCleanup(stop)
			stopScheduler = stop
			registry = prometheus.NewRegistry()
			var err error
			reconciler, err = NewImageMonitorReconciler(k8sClient, k8sClient.Scheme(), ImageMonitorOptions{
				APIReader:                k8sClient,
				ClusterResourceNamespace: installNamespace,
				Recorder:                 recorder,
				Registerer:               registry,
				Clock:                    clock,
				Scheduler:                scheduler,
				Registry:                 kuikregistry.NewClient(),
				Config:                   pacingConfig,
				ListCapacity:             listCapacity,
			})
			Expect(err).NotTo(HaveOccurred())
		}
		BeforeEach(func() {
			fallbackAuth, listCapacity = nil, 0
			createNamespace(installNamespace, nil)
			start()
		})

		// restart starts a new process, with the fallbackAuth and the cap the spec set.
		restart := func() {
			GinkgoHelper()
			stopScheduler()
			start()
		}

		// monitoring turns monitorAlternatives on.
		monitoring := func(im *kuikv1alpha1.ImageMonitor) {
			on := true
			im.Spec.MonitorAlternatives = &on
		}

		// repository returns a repository of altHost no other spec names: an ImageAlternative is
		// cluster-wide and outlives the spec that created it.
		repository := func() string {
			return altHost + "/acme/" + unique("app")
		}

		tagged := func(repository string) string {
			return repository + ":v1"
		}

		// entries are the entries naming repositories, in order.
		entries := func(repositories ...string) []kuikv1alpha1.Alternative {
			list := make([]kuikv1alpha1.Alternative, 0, len(repositories))
			for _, r := range repositories {
				list = append(list, kuikv1alpha1.Alternative{Repository: r, Insecure: true})
			}
			return list
		}

		// offer creates an ImageAlternative selecting the namespaces of the monitor under test,
		// holding list, and returns its name.
		offer := func(list []kuikv1alpha1.Alternative, mutate ...func(*kuikv1alpha1.ImageAlternative)) string {
			GinkgoHelper()
			ia := &kuikv1alpha1.ImageAlternative{
				ObjectMeta: metav1.ObjectMeta{Name: unique("ia")},
				Spec: kuikv1alpha1.ImageAlternativeSpec{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: name}},
					Alternatives:      list,
				},
			}
			for _, m := range mutate {
				m(ia)
			}
			Expect(k8sClient.Create(ctx, ia)).To(Succeed())
			return ia.Name
		}

		// alternativesOf returns the alternatives counts of the monitor, zero when it reports none.
		alternativesOf := func() kuikv1alpha1.ImageCounts {
			s := monitorStatusOf(name)
			if s.Images == nil || s.Images.Alternatives == nil {
				return kuikv1alpha1.ImageCounts{}
			}
			return *s.Images.Alternatives
		}

		// ringSize returns the size of the ring of the monitor on host, zero when it holds none.
		ringSize := func(host string) float64 {
			scheduling := prometheus.NewRegistry()
			scheduling.MustRegister(scheduler.Collector())
			size, _ := gauge(scheduling, "kuik_check_ring_images", map[string]string{
				labelKind: kindImageMonitorLabel, labelName: name, labelRegistry: host,
			})
			return size
		}

		// window opens the next check window of every host, once the scheduler waits for it.
		window := func() {
			GinkgoHelper()
			Eventually(clock.HasWaiters).Should(BeTrue())
			clock.Step(time.Minute)
		}

		// standingIn is an app container kuik rewrote from origin to alternative, still running it.
		standingIn := func(origin, alternative string) container {
			return container{name: appContainer, image: alternative, rewrite: &podrecord.Rewrite{
				By: routing.KindImageAlternative + "/other", Origin: origin, RewrittenTo: alternative,
				Policy: string(kuikv1alpha1.RewritePolicyOnFailure),
			}}
		}

		It("tracks no alternative when monitorAlternatives is false", func() {
			newMonitor(name)
			origin, alternative := repository(), repository()
			offer(entries(origin, alternative))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(monitorStatusOf(name).Images.Alternatives).To(BeNil())
			Expect(ringSize(altHost)).To(Equal(1.0))
		})

		It("tracks every candidate an ImageAlternative offers for a tracked image", func() {
			newMonitor(name, monitoring)
			origin, first, second, third := repository(), repository(), repository(), repository()
			offer(entries(origin, first, second))
			offer(entries(origin, third))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(3)))
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(4.0))
		})

		It("tracks only the candidates of the ImageAlternatives whose selectors apply to the pod", func() {
			newMonitor(name, monitoring)
			origin, applying, leftOut := repository(), repository(), repository()
			offer(entries(origin, applying), func(ia *kuikv1alpha1.ImageAlternative) {
				ia.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{appContainer: labelled}}
			})
			offer(entries(origin, leftOut), func(ia *kuikv1alpha1.ImageAlternative) {
				ia.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{skipLabel: labelled}}
			})
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))},
				withPodLabels(map[string]string{appContainer: labelled}))
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("never tracks an ImageMirror destination", func() {
			newMonitor(name, monitoring)
			origin, alternative := repository(), repository()
			offer(entries(origin, alternative))
			mirror := &kuikv1alpha1.ImageMirror{
				ObjectMeta: metav1.ObjectMeta{Name: unique("mirror")},
				Spec: kuikv1alpha1.ImageMirrorSpec{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: name}},
					RewritePolicy:     kuikv1alpha1.RewritePolicyAlways,
					Destination:       kuikv1alpha1.MirrorDestination{Path: altHost + "/mirror/"},
				},
			}
			Expect(k8sClient.Create(ctx, mirror)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, mirror))).To(Succeed()) })
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("never tracks an entry marked unavailable", func() {
			newMonitor(name, monitoring)
			origin, gone, alternative := repository(), repository(), repository()
			list := entries(origin, gone, alternative)
			list[1].Unavailable = true
			offer(list)
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("keeps tracking an origin whose own repository an entry marks unavailable", func() {
			newMonitor(name, monitoring)
			origin, alternative := repository(), repository()
			list := entries(origin, alternative)
			list[0].Unavailable = true
			offer(list)
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(1)))
			Expect(originOf(name).Running).To(Equal(int32(1)))
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("counts the alternative standing in for its origin as running, and its origin as standby", func() {
			newMonitor(name, monitoring)
			origin, alternative := repository(), repository()
			offer(entries(origin, alternative))
			runningPod(selectedNamespace(), []container{standingIn(tagged(origin), tagged(alternative))})
			reconcileIt()
			Expect(alternativesOf().Running).To(Equal(int32(1)))
			Expect(alternativesOf().Standby).To(BeZero())
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(originOf(name).Standby).To(Equal(int32(1)))
			Expect(originOf(name).Running).To(BeZero())
		})

		It("counts an alternative not currently served as standby", func() {
			newMonitor(name, monitoring)
			origin, served, unserved := repository(), repository(), repository()
			offer(entries(origin, served, unserved))
			ns := selectedNamespace()
			runningPod(ns, []container{standingIn(tagged(origin), tagged(served))})
			runningPod(ns, []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Running).To(Equal(int32(1)))
			Expect(alternativesOf().Standby).To(Equal(int32(1)))
			Expect(alternativesOf().Tracked).To(Equal(int32(2)))
		})

		It("counts the alternatives of a retained origin as retained, whatever their ImageAlternative selects", func() {
			newMonitor(name, monitoring)
			origin, applying, selectingNothing := repository(), repository(), repository()
			offer(entries(origin, applying))
			offer(entries(origin, selectingNothing), func(ia *kuikv1alpha1.ImageAlternative) {
				ia.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: map[string]string{skipLabel: labelled}}
			})
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(repository()))})
			pod := runningPod(ns, []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Standby).To(Equal(int32(1)))

			// The origin keeps the alternatives its pods were offered.
			deletePod(pod)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(ConsistOf(HaveField("Ref", tagged(origin))))
			Expect(alternativesOf().Retained).To(Equal(int32(1)))
			Expect(alternativesOf().Standby).To(BeZero())
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))

			// A new process never saw its pods: it matches every ImageAlternative, whatever it
			// selects.
			restart()
			reconcileIt()
			Expect(alternativesOf().Retained).To(Equal(int32(2)))
			Expect(alternativesOf().Tracked).To(Equal(int32(2)))
		})

		It("stops tracking an alternative of a retained origin once its entry is marked unavailable or its ImageAlternative deleted", func() {
			newMonitor(name, monitoring)
			origin, marked, removed := repository(), repository(), repository()
			edited := offer(entries(origin, marked))
			gone := offer(entries(origin, removed))
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(repository()))})
			pod := runningPod(ns, []container{running(appContainer, tagged(origin))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			Expect(alternativesOf().Retained).To(Equal(int32(2)))
			Expect(ringSize(altHost)).To(Equal(4.0))

			var ia kuikv1alpha1.ImageAlternative
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: edited}, &ia)).To(Succeed())
			ia.Spec.Alternatives[1].Unavailable = true
			Expect(k8sClient.Update(ctx, &ia)).To(Succeed())
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(3.0))

			Expect(k8sClient.Delete(ctx, &kuikv1alpha1.ImageAlternative{ObjectMeta: metav1.ObjectMeta{Name: gone}})).To(Succeed())
			reconcileIt()
			Expect(alternativesOf().Tracked).To(BeZero())
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("tracks no alternative for a retained origin whose last pod was a static pod or under imagePullPolicy Never", func() {
			newMonitor(name, monitoring)
			static, never := repository(), repository()
			offer(entries(static, repository()))
			offer(entries(never, repository()))
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(repository()))})
			staticPod := runningPod(ns, []container{running(appContainer, tagged(static))}, asStaticPod())
			neverPod := runningPod(ns, []container{running(appContainer, tagged(never))}, withPullPolicy(appContainer, corev1.PullNever))
			reconcileIt()
			Expect(alternativesOf().Tracked).To(BeZero())

			deletePod(staticPod)
			deletePod(neverPod)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(HaveLen(2))
			Expect(alternativesOf().Tracked).To(BeZero())
		})

		It("counts a reference that is both an origin and an alternative in both populations, checking it once", func() {
			src := registrytest.New()
			DeferCleanup(src.Close)
			first, second := "acme/"+unique("app"), "acme/"+unique("app")
			src.Push(first+":v1", registrytest.Image())
			src.Push(second+":v1", registrytest.Image())
			src.Reset()
			newMonitor(name, monitoring)
			offer(entries(src.Host()+"/"+first, src.Host()+"/"+second))
			runningPod(selectedNamespace(), []container{
				running("a", src.Host()+"/"+first+":v1"),
				running("b", src.Host()+"/"+second+":v1"),
			})
			reconcileIt()
			Expect(originOf(name).Tracked).To(Equal(int32(2)))
			Expect(alternativesOf().Tracked).To(Equal(int32(2)))
			Expect(alternativesOf().Standby).To(Equal(int32(2)))
			Expect(ringSize(src.Host())).To(Equal(2.0))

			// One window per reference: the ring reads each of them once.
			for n := range int32(2) {
				window()
				Eventually(func() int32 {
					reconcileIt()
					return originOf(name).Available
				}).Should(Equal(n + 1))
			}
			Expect(checked(src, first)()).To(Equal(1))
			Expect(checked(src, second)()).To(Equal(1))
		})

		It("never counts an entry naming the origin's own repository as an alternative of it", func() {
			newMonitor(name, monitoring)
			origin, alternative := repository(), repository()
			// The second entry names the origin again: insecure, it is a candidate of its own.
			offer(entries(origin, origin, alternative))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))
			Expect(ringSize(altHost)).To(Equal(2.0))
		})

		It("stops tracking the alternatives of a retained origin once its retention elapsed", func() {
			newMonitor(name, monitoring, func(im *kuikv1alpha1.ImageMonitor) {
				im.Spec.UnusedImageRetention = &metav1.Duration{Duration: time.Second}
			})
			origin, alternative := repository(), repository()
			offer(entries(origin, alternative))
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(repository()))})
			pod := runningPod(ns, []container{running(appContainer, tagged(origin))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			Expect(alternativesOf().Retained).To(Equal(int32(1)))

			clock.Step(2 * time.Second)
			reconcileIt()
			Expect(monitorStatusOf(name).RetainedImages).To(BeEmpty())
			Expect(alternativesOf().Tracked).To(BeZero())
			Expect(alternativesOf().Retained).To(BeZero())
			Expect(ringSize(altHost)).To(Equal(1.0))
		})

		It("removes every alternative it reported once monitorAlternatives is false", func() {
			newMonitor(name, monitoring)
			origin, alternative := repository(), repository()
			offer(entries(origin, alternative))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))

			updateMonitor(func(im *kuikv1alpha1.ImageMonitor) { im.Spec.MonitorAlternatives = nil })
			reconcileIt()
			Expect(monitorStatusOf(name).Images.Alternatives).To(BeNil())
			Expect(ringSize(altHost)).To(Equal(1.0))
		})

		It("follows an ImageAlternative edit without waiting for a pod to change", func() {
			newMonitor(name, monitoring)
			origin, first, second := repository(), repository(), repository()
			ia := offer(entries(origin, first))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(1)))

			var edited kuikv1alpha1.ImageAlternative
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ia}, &edited)).To(Succeed())
			edited.Spec.Alternatives = entries(origin, first, second)
			Expect(k8sClient.Update(ctx, &edited)).To(Succeed())
			// The edit asks for a report of the monitor, which follows it.
			Expect(reconciler.watchingAlternatives(ctx, &edited)).To(ContainElement(
				reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}))
			reconcileIt()
			Expect(alternativesOf().Tracked).To(Equal(int32(2)))
		})

		It("leaves a monitor whose monitorAlternatives is off out of the reports an ImageAlternative edit asks for", func() {
			newMonitor(name)
			ia := offer(entries(repository(), repository()))
			var edited kuikv1alpha1.ImageAlternative
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: ia}, &edited)).To(Succeed())
			Expect(reconciler.watchingAlternatives(ctx, &edited)).NotTo(ContainElement(
				reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}))
		})

		// The password of the protected registries of the credential specs.
		const password = "s3cr3t"

		// served starts src holding repository:v1 of each of repositories, closed when the spec
		// ends, with no request recorded yet.
		served := func(src *registrytest.Registry, repositories ...string) *registrytest.Registry {
			GinkgoHelper()
			DeferCleanup(src.Close)
			for _, r := range repositories {
				src.Push(r+":v1", registrytest.Image())
			}
			src.Reset()
			return src
		}

		// fresh returns a repository name no other spec uses.
		fresh := func() string {
			return "acme/" + unique("app")
		}

		// on is the repository path of repository on src.
		on := func(src *registrytest.Registry, repository string) string {
			return src.Host() + "/" + repository
		}

		// settle reconciles, opening the windows the scheduler waits for, until done holds.
		settle := func(done func() bool) {
			GinkgoHelper()
			Eventually(func() bool {
				if clock.HasWaiters() {
					clock.Step(time.Minute)
				}
				reconcileIt()
				return done()
			}).Should(BeTrue())
		}

		// reported reconciles, opening no window, until done holds: the checks of the windows
		// opened already land, and no other check runs.
		reported := func(done func() bool) {
			GinkgoHelper()
			Eventually(func() bool {
				reconcileIt()
				return done()
			}).Should(BeTrue())
		}

		// alternativeVerdicts reconciles until the monitor counts n alternatives with a verdict.
		alternativeVerdicts := func(n int32) {
			GinkgoHelper()
			settle(func() bool {
				a := alternativesOf()
				return a.Available+a.Unavailable == n
			})
		}

		// failingAlternatives reconciles, without opening a window, until unavailableAlternatives
		// holds n entries, and returns them.
		failingAlternatives := func(n int) []kuikv1alpha1.UnavailableAlternative {
			GinkgoHelper()
			Eventually(func() []kuikv1alpha1.UnavailableAlternative {
				reconcileIt()
				return monitorStatusOf(name).UnavailableAlternatives
			}).Should(HaveLen(n))
			return monitorStatusOf(name).UnavailableAlternatives
		}

		// alternativeUnavailable returns the kuik_image_alternative_unavailable series of image
		// on src, derived from origin via the ImageAlternative via, and whether it exists.
		alternativeUnavailable := func(src *registrytest.Registry, image, origin, via string, reason kuikv1alpha1.CheckFailureReason) (float64, bool) {
			return gauge(registry, "kuik_image_alternative_unavailable", map[string]string{
				labelKind: kindImageMonitorLabel, labelName: name, labelImage: image, labelRegistry: src.Host(),
				"derived_from": origin, "via": routing.KindImageAlternative + "/" + via, labelReason: string(reason),
			})
		}

		// alternativeTo runs an origin held by a registry of its own in a pod the monitor under
		// test selects, offers alternatives for it, and returns the origin reference and the name
		// of the ImageAlternative.
		alternativeTo := func(alternatives []kuikv1alpha1.Alternative) (string, string) {
			GinkgoHelper()
			repository := fresh()
			origin := on(served(registrytest.New(), repository), repository)
			ia := offer(append(entries(origin), alternatives...))
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			return tagged(origin), ia
		}

		It("checks an alternative on a host no origin uses on a ring of its own", func() {
			alternative := fresh()
			src := served(registrytest.New(), alternative)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, alternative)))
			Expect(ringSize(src.Host())).To(Equal(1.0))

			window()
			reported(func() bool { return alternativesOf().Available == 1 })
			Expect(checked(src, alternative)()).To(Equal(1))
		})

		It("counts an alternative by the verdict of its last check, available or unavailable", func() {
			present, missing := fresh(), fresh()
			src := served(registrytest.New(), present)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, present), on(src, missing)))
			alternativeVerdicts(2)
			counts := alternativesOf()
			Expect(counts.Tracked).To(Equal(int32(2)))
			Expect(counts.Available).To(Equal(int32(1)))
			Expect(counts.Unavailable).To(Equal(int32(1)))
		})

		It("exports the alternatives population in kuik_images_tracked, and in kuik_images_checked by the state of each alternative, retained when only retained origins offer it, and the verdict of its last check", func() {
			present, missing, kept := fresh(), fresh(), fresh()
			src := served(registrytest.New(), present, kept)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, present), on(src, missing)))
			// The pod of retired goes: kept, offered for retired alone, is retained.
			repository := fresh()
			retired := on(served(registrytest.New(), repository), repository)
			offer(append(entries(retired), entries(on(src, kept))...))
			pod := runningPod(selectedNamespace(), []container{running(appContainer, tagged(retired))})
			reconcileIt()
			deletePod(pod)
			reconcileIt()
			alternativeVerdicts(3)

			population := map[string]string{labelKind: kindImageMonitorLabel, labelName: name, labelReference: imagemetrics.ReferenceAlternatives}
			for state, want := range map[string]float64{imagemetrics.StateRunning: 0, imagemetrics.StateStandby: 2, imagemetrics.StateRetained: 1} {
				labels := maps.Clone(population)
				labels[labelState] = state
				v, ok := gauge(registry, "kuik_images_tracked", labels)
				Expect(ok).To(BeTrue(), state)
				Expect(v).To(Equal(want), state)
			}
			expectChecked(registry, population, map[checkedCell]float64{
				{imagemetrics.StateStandby, availabilityAvailable}:   1,
				{imagemetrics.StateStandby, availabilityUnavailable}: 1,
				{imagemetrics.StateRetained, availabilityAvailable}:  1,
			})
		})

		It("checks an alternative with the auth of the entry that offered it", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			list := entries(on(src, alternative))
			list[0].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{
				Name: createCredentials(src.Host(), registryUser, password),
			}}
			newMonitor(name, monitoring)
			alternativeTo(list)
			alternativeVerdicts(1)
			Expect(alternativesOf().Available).To(Equal(int32(1)))
		})

		// otherMonitor creates a second monitor, running image in a pod of a namespace it alone
		// selects, and returns its name and a reconcile of it.
		otherMonitor := func(image string, mutate ...func(*kuikv1alpha1.ImageMonitor)) (string, func()) {
			GinkgoHelper()
			other := unique("imon")
			newMonitor(other, mutate...)
			ns := unique("ns")
			createNamespace(ns, map[string]string{testLabel: other})
			runningPod(ns, []container{running(appContainer, image)})
			return other, func() {
				GinkgoHelper()
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: other}})
				Expect(err).NotTo(HaveOccurred())
			}
		}

		// selecting makes an ImageAlternative apply to the namespaces of monitors.
		selecting := func(monitors ...string) func(*kuikv1alpha1.ImageAlternative) {
			return func(ia *kuikv1alpha1.ImageAlternative) {
				ia.Spec.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: testLabel, Operator: metav1.LabelSelectorOpIn, Values: monitors},
				}}
			}
		}

		It("checks an alternative with the auth of its entry after another monitor was refused the same image anonymously", func() {
			private := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), private)
			newMonitor(name)
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(on(src, private)))})
			reconcileIt()
			repository := fresh()
			origin := on(served(registrytest.New(), repository), repository)
			other, reconcileOther := otherMonitor(tagged(origin), monitoring)
			list := entries(origin, on(src, private))
			list[1].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{
				Name: createCredentials(src.Host(), registryUser, password),
			}}
			offer(list, selecting(other))
			reconcileOther()

			// The first window of the host is the anonymous monitor's, the second the other's.
			window()
			Eventually(func() int32 {
				reconcileIt()
				return originOf(name).Unavailable
			}).Should(Equal(int32(1)))
			window()
			counts := func() kuikv1alpha1.ImageCounts {
				reconcileOther()
				if a := monitorStatusOf(other).Images.Alternatives; a != nil {
					return *a
				}
				return kuikv1alpha1.ImageCounts{}
			}
			Eventually(func() int32 { c := counts(); return c.Available + c.Unavailable }).Should(Equal(int32(1)))
			Expect(counts().Available).To(Equal(int32(1)))
			Expect(monitorStatusOf(other).UnavailableAlternatives).To(BeEmpty())
			Expect(recorder.withReason("AlternativeUnusable")).To(BeEmpty())
		})

		It("shares the check of an alternative between a monitor two origins offer it to through equal entries and a monitor one origin does", func() {
			alternative := fresh()
			src := served(registrytest.New(), alternative)
			first, second := fresh(), fresh()
			origins := served(registrytest.New(), first, second)
			newMonitor(name, monitoring)
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(on(origins, first)))})
			runningPod(ns, []container{running(appContainer, tagged(on(origins, second)))})
			other, reconcileOther := otherMonitor(tagged(on(origins, first)), monitoring)
			offer(entries(on(origins, first), on(src, alternative)), selecting(name, other))
			offer(entries(on(origins, second), on(src, alternative)), selecting(name))
			reconcileIt()
			reconcileOther()

			window()
			alternativeVerdicts := func(reconcile func(), monitor string) func() int32 {
				return func() int32 {
					reconcile()
					if a := monitorStatusOf(monitor).Images.Alternatives; a != nil {
						return a.Available
					}
					return 0
				}
			}
			Eventually(alternativeVerdicts(func() { reconcileIt() }, name)).Should(Equal(int32(1)))
			// A request of the other monitor's own would now find nothing.
			src.Intercept(registrytest.Status(http.MethodHead, "/manifests/", http.StatusNotFound, nil))
			window()
			Eventually(alternativeVerdicts(reconcileOther, other)).Should(Equal(int32(1)))
		})

		It("checks an alternative whose entry declares no auth with the pull secrets of its origin's pods, then fallbackAuth, then anonymously", func() {
			// recorded answers any credential and records the password of each manifest HEAD;
			// covered requires the credential of its fallbackAuth entry; open answers anyone.
			first, second, third := fresh(), fresh(), fresh()
			recorded := served(registrytest.New(), first)
			var (
				mu        sync.Mutex
				passwords []string
			)
			recorded.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if _, pass, ok := r.BasicAuth(); ok && r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					passwords = append(passwords, pass)
					mu.Unlock()
				}
				return false
			})
			covered := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), second)
			open := served(registrytest.New(), third)
			for _, src := range []*registrytest.Registry{recorded, covered} {
				fallbackAuth = append(fallbackAuth, auth.FallbackAuthEntry{
					RepositoryGroup: src.Host(),
					SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), registryUser, password)},
				})
			}
			restart()
			newMonitor(name, monitoring)
			// The pod of the origin carries a pull secret for the recorded registry only.
			repository := fresh()
			origin := on(served(registrytest.New(), repository), repository)
			offer(entries(origin, on(recorded, first), on(covered, second), on(open, third)))
			ns := selectedNamespace()
			runningPod(ns, []container{running(appContainer, tagged(origin))},
				withPullSecrets(pullSecret(ns, recorded.Host(), "from-pod")))
			reconcileIt()
			// One window reads each registry once: every alternative sits alone on its host.
			window()
			reported(func() bool { return alternativesOf().Available == 3 })

			mu.Lock()
			defer mu.Unlock()
			Expect(passwords).To(Equal([]string{"from-pod"}))
			heads := open.Requests(http.MethodHead, "/manifests/")
			Expect(heads).NotTo(BeEmpty())
			Expect(heads).To(HaveEach(HaveField("Authorized", BeFalse())))
		})

		It("lists an alternative whose check failed in unavailableAlternatives, with its origin and the ImageAlternative that offered it", func() {
			missing := fresh()
			src := served(registrytest.New())
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(entries(on(src, missing)))
			window()
			entry := failingAlternatives(1)[0]
			Expect(entry.Ref).To(Equal(tagged(on(src, missing))))
			Expect(entry.DerivedFrom).To(Equal(origin))
			Expect(entry.Via).To(Equal(routing.KindImageAlternative + "/" + ia))
			Expect(entry.Reason).To(Equal(kuikv1alpha1.CheckManifestNotFound))
			Expect(entry.Since.Time).To(BeTemporally("==", clock.Now()))
		})

		It("lists an alternative two ImageAlternatives offer once, via the first one in candidate order", func() {
			missing := fresh()
			src := served(registrytest.New())
			repository := fresh()
			origin := on(served(registrytest.New(), repository), repository)
			newMonitor(name, monitoring)
			// The Always band comes first, whatever the names. The second entry reads the
			// alternative with an auth of its own: it stays a candidate of its own.
			always := offer(entries(origin, on(src, missing)), func(ia *kuikv1alpha1.ImageAlternative) {
				ia.Name = "z-" + ia.Name
				ia.Spec.RewritePolicy = kuikv1alpha1.RewritePolicyAlways
			})
			withAuth := entries(origin, on(src, missing))
			withAuth[1].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{
				Name: createCredentials(src.Host(), registryUser, password),
			}}
			offer(withAuth, func(ia *kuikv1alpha1.ImageAlternative) { ia.Name = "a-" + ia.Name })
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			window()
			entry := failingAlternatives(1)[0]
			Expect(entry.Via).To(Equal(routing.KindImageAlternative + "/" + always))
			Expect(alternativesOf().Unavailable).To(Equal(int32(1)))
		})

		It("sets AlternativesUnavailable with reason ChecksFailed while an alternative fails its check, and removes it once none does", func() {
			missing := fresh()
			src := served(registrytest.New())
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, missing)))
			window()
			failingAlternatives(1)
			unavailableCondition := func() *metav1.Condition {
				return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionAlternativesUnavailable)
			}
			Expect(unavailableCondition()).NotTo(BeNil())
			Expect(unavailableCondition().Status).To(Equal(metav1.ConditionTrue))
			Expect(unavailableCondition().Reason).To(Equal(kuikv1alpha1.ReasonChecksFailed))

			src.Push(missing+":v1", registrytest.Image())
			settle(func() bool { return unavailableCondition() == nil })
			Expect(monitorStatusOf(name).UnavailableAlternatives).To(BeEmpty())
		})

		It("emits AlternativeUnusable once when a monitored alternative starts failing with Unauthorized", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, alternative)))
			window()
			Expect(failingAlternatives(1)[0].Reason).To(Equal(kuikv1alpha1.CheckUnauthorized))
			unusable := recorder.withReason("AlternativeUnusable")
			Expect(unusable).To(HaveLen(1))
			Expect(unusable[0].eventType).To(Equal(corev1.EventTypeWarning))
			Expect(unusable[0].regarding.(*kuikv1alpha1.ImageMonitor).Name).To(Equal(name))
			Expect(unusable[0].note).To(ContainSubstring(tagged(on(src, alternative))))

			// The next check fails the same way: nothing new to announce.
			before := checked(src, alternative)()
			window()
			Eventually(checked(src, alternative)).Should(BeNumerically(">", before))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AlternativeUnusable")
			}).WithTimeout(500 * time.Millisecond).Should(HaveLen(1))
		})

		It("emits no AlternativeUnusable for an alternative that fails for another reason", func() {
			missing := fresh()
			src := served(registrytest.New())
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, missing)))
			window()
			Expect(failingAlternatives(1)[0].Reason).To(Equal(kuikv1alpha1.CheckManifestNotFound))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AlternativeUnusable")
			}).WithTimeout(500 * time.Millisecond).Should(BeEmpty())
		})

		It("never counts an alternative's failed check among the origins, nor announces AnonymousAccessDenied for it", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, alternative)))
			alternativeVerdicts(1)
			settle(func() bool { return originOf(name).Available == 1 })
			Expect(alternativesOf().Unavailable).To(Equal(int32(1)))
			Expect(originOf(name).Unavailable).To(BeZero())
			Expect(monitorStatusOf(name).UnavailableImages).To(BeEmpty())
			Expect(meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionImagesUnavailable)).To(BeNil())
			Expect(recorder.withReason("AnonymousAccessDenied")).To(BeEmpty())
		})

		It("checks an alternative two ImageAlternatives offer for one origin with the auth of each of them", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			repository := fresh()
			origin := on(served(registrytest.New(), repository), repository)
			newMonitor(name, monitoring)
			// The first in candidate order declares no auth, the second the one the registry expects.
			offer(entries(origin, on(src, alternative)), func(ia *kuikv1alpha1.ImageAlternative) { ia.Name = "a-" + ia.Name })
			withAuth := entries(origin, on(src, alternative))
			withAuth[1].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{
				Name: createCredentials(src.Host(), registryUser, password),
			}}
			offer(withAuth, func(ia *kuikv1alpha1.ImageAlternative) { ia.Name = "z-" + ia.Name })
			runningPod(selectedNamespace(), []container{running(appContainer, tagged(origin))})
			reconcileIt()
			window()
			reported(func() bool { return alternativesOf().Available == 1 })
			Expect(recorder.withReason("AlternativeUnusable")).To(BeEmpty())
		})

		It("tries the auth of the entries of several origins in the order of the origins", func() {
			// The registry answers any credential and records the password of each manifest HEAD.
			alternative := fresh()
			recorded := served(registrytest.New(), alternative)
			var (
				mu        sync.Mutex
				passwords []string
			)
			recorded.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
				if _, pass, ok := r.BasicAuth(); ok && r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
					mu.Lock()
					passwords = append(passwords, pass)
					mu.Unlock()
				}
				return false
			})
			first, second := "acme/a-"+unique("app"), "acme/b-"+unique("app")
			origins := served(registrytest.New(), first, second)
			newMonitor(name, monitoring)
			// Each origin has its own ImageAlternative, the second origin's created first.
			for _, o := range []struct{ repository, password string }{{second, "from-b"}, {first, "from-a"}} {
				list := entries(on(origins, o.repository), on(recorded, alternative))
				list[1].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{
					Name: createCredentials(recorded.Host(), registryUser, o.password),
				}}
				offer(list)
			}
			runningPod(selectedNamespace(), []container{
				running("a", tagged(on(origins, first))),
				running("b", tagged(on(origins, second))),
			})
			reconcileIt()
			window()
			reported(func() bool { return alternativesOf().Available == 1 })
			mu.Lock()
			defer mu.Unlock()
			Expect(passwords).To(Equal([]string{"from-a"}))
		})

		It("skips an entry auth naming a missing Secret for the next credential, leaving Ready True", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			fallbackAuth = append(fallbackAuth, auth.FallbackAuthEntry{
				RepositoryGroup: src.Host(),
				SecretRef:       &kuikv1alpha1.SecretReference{Name: createCredentials(src.Host(), registryUser, password)},
			})
			restart()
			list := entries(on(src, alternative))
			list[0].Auth = &kuikv1alpha1.Auth{SecretRef: &kuikv1alpha1.SecretReference{Name: unique("missing")}}
			newMonitor(name, monitoring)
			alternativeTo(list)
			window()
			reported(func() bool { return alternativesOf().Available == 1 })
			ready := meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(ready.Reason).To(Equal(kuikv1alpha1.ReasonIsReady))
		})

		It("emits AlternativeUnusable again when an alternative fails with Unauthorized after answering", func() {
			alternative := fresh()
			src := served(registrytest.New(), alternative)
			unauthorized := registrytest.Status(http.MethodHead, "/manifests/", http.StatusUnauthorized, nil)
			src.Intercept(unauthorized)
			newMonitor(name, monitoring)
			alternativeTo(entries(on(src, alternative)))
			window()
			Expect(failingAlternatives(1)[0].Reason).To(Equal(kuikv1alpha1.CheckUnauthorized))
			Expect(recorder.withReason("AlternativeUnusable")).To(HaveLen(1))

			src.Intercept(nil)
			window()
			reported(func() bool { return alternativesOf().Available == 1 })

			src.Intercept(unauthorized)
			window()
			reported(func() bool { return alternativesOf().Unavailable == 1 })
			Expect(recorder.withReason("AlternativeUnusable")).To(HaveLen(2))
		})

		It("removes unavailableAlternatives, AlternativesUnavailable, their series and the alternatives counts, once monitorAlternatives is false", func() {
			missing := fresh()
			src := served(registrytest.New())
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(entries(on(src, missing)))
			window()
			failingAlternatives(1)

			updateMonitor(func(im *kuikv1alpha1.ImageMonitor) { im.Spec.MonitorAlternatives = nil })
			reconcileIt()
			status := monitorStatusOf(name)
			Expect(status.UnavailableAlternatives).To(BeEmpty())
			Expect(status.Images.Alternatives).To(BeNil())
			Expect(meta.FindStatusCondition(status.Conditions, kuikv1alpha1.ConditionAlternativesUnavailable)).To(BeNil())
			_, ok := alternativeUnavailable(src, tagged(on(src, missing)), origin, ia, kuikv1alpha1.CheckManifestNotFound)
			Expect(ok).To(BeFalse())
			for _, metric := range []string{"kuik_images_tracked", "kuik_images_checked"} {
				_, ok := gauge(registry, metric, map[string]string{
					labelKind: kindImageMonitorLabel, labelName: name, labelReference: "alternatives",
				})
				Expect(ok).To(BeFalse(), metric)
				// The origin population stays.
				_, ok = gauge(registry, metric, map[string]string{
					labelKind: kindImageMonitorLabel, labelName: name, labelReference: imagemetrics.ReferenceOrigin,
				})
				Expect(ok).To(BeTrue(), metric)
			}
		})

		It("lists an alternative two origins stand for once per origin, each with its own via and kuik_image_alternative_unavailable series", func() {
			missing := fresh()
			src := served(registrytest.New())
			first, second := fresh(), fresh()
			origins := served(registrytest.New(), first, second)
			newMonitor(name, monitoring)
			// Each origin has its own ImageAlternative offering the same missing alternative.
			vias := map[string]string{}
			for _, repository := range []string{first, second} {
				vias[tagged(on(origins, repository))] = offer(entries(on(origins, repository), on(src, missing)))
			}
			runningPod(selectedNamespace(), []container{
				running("a", tagged(on(origins, first))),
				running("b", tagged(on(origins, second))),
			})
			reconcileIt()
			window()
			listed := failingAlternatives(2)
			Expect([]string{listed[0].DerivedFrom, listed[1].DerivedFrom}).To(ConsistOf(
				tagged(on(origins, first)), tagged(on(origins, second))))
			for _, e := range listed {
				Expect(e.Ref).To(Equal(tagged(on(src, missing))))
				Expect(e.Via).To(Equal(routing.KindImageAlternative + "/" + vias[e.DerivedFrom]))
			}
			for origin, via := range vias {
				_, ok := alternativeUnavailable(src, tagged(on(src, missing)), origin, via, kuikv1alpha1.CheckManifestNotFound)
				Expect(ok).To(BeTrue(), origin)
			}
			Expect(alternativesOf().Unavailable).To(Equal(int32(1)))
		})

		It("never sends a secure entry's auth or the shared credentials over an insecure endpoint while a secure entry offers the reference", func() {
			const fromInsecure, fromSecure, fromPod, fromFallback = "insecure-entry", "secure-entry", "pod", "fallback"
			insecureEntry := entryCredentials[string]{insecure: true, auths: []string{fromInsecure}}
			secureEntry := entryCredentials[string]{auths: []string{fromSecure}}
			shared := []string{fromPod, fromFallback}
			Expect(checkPlan([]entryCredentials[string]{insecureEntry, secureEntry}, shared, false)).To(Equal([]checkAttempt[string]{
				{auths: []string{fromSecure, fromPod, fromFallback}},
				{insecure: true, auths: []string{fromInsecure}},
			}))
			// The pods declaring an origin pull it over HTTPS: it counts as offered securely.
			Expect(checkPlan([]entryCredentials[string]{insecureEntry}, shared, true)).To(Equal([]checkAttempt[string]{
				{auths: []string{fromPod, fromFallback}},
				{insecure: true, auths: []string{fromInsecure}},
			}))
			// Offered over plain HTTP only, as the webhook probes it: the shared credentials go there.
			Expect(checkPlan([]entryCredentials[string]{insecureEntry}, shared, false)).To(Equal([]checkAttempt[string]{
				{insecure: true, auths: []string{fromInsecure, fromPod, fromFallback}},
			}))
		})

		It("exports one kuik_image_alternative_unavailable series per failing alternative, deleted once it answers", func() {
			first, second := fresh(), fresh()
			src := served(registrytest.New())
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(entries(on(src, first), on(src, second)))
			alternativeVerdicts(2)
			for _, repository := range []string{first, second} {
				v, ok := alternativeUnavailable(src, tagged(on(src, repository)), origin, ia, kuikv1alpha1.CheckManifestNotFound)
				Expect(ok).To(BeTrue(), repository)
				Expect(v).To(Equal(1.0), repository)
			}

			src.Push(first+":v1", registrytest.Image())
			settle(func() bool {
				_, ok := alternativeUnavailable(src, tagged(on(src, first)), origin, ia, kuikv1alpha1.CheckManifestNotFound)
				return !ok
			})
			_, ok := alternativeUnavailable(src, tagged(on(src, second)), origin, ia, kuikv1alpha1.CheckManifestNotFound)
			Expect(ok).To(BeTrue())
		})

		It("labels the kuik_image_alternative_unavailable series of a failing alternative with its state, running, standby or retained, replaced when the state changes", func() {
			carried, waiting := fresh(), fresh()
			src := served(registrytest.New())
			declared, kept := fresh(), fresh()
			origins := served(registrytest.New(), declared, kept)
			origin := on(origins, declared)
			newMonitor(name, monitoring)
			offer(entries(origin, on(src, carried), on(src, waiting)))
			ns := selectedNamespace()
			// kept keeps a pod selected once the pod of the origin is gone.
			runningPod(ns, []container{running(appContainer, tagged(on(origins, kept)))})
			pod := runningPod(ns, []container{standingIn(tagged(origin), tagged(on(src, carried)))})
			// in reports whether the series of alternative, a repository of src, carries state.
			in := func(alternative, state string) func() bool {
				return func() bool {
					_, ok := gauge(registry, "kuik_image_alternative_unavailable", map[string]string{
						labelKind: kindImageMonitorLabel, labelName: name, labelImage: tagged(on(src, alternative)),
						"derived_from": tagged(origin), labelState: state,
					})
					return ok
				}
			}
			settle(in(carried, "running"))
			settle(in(waiting, "standby"))

			// Only a retained origin offers them now.
			deletePod(pod)
			settle(in(carried, "retained"))
			settle(in(waiting, "retained"))
			Expect(in(carried, "running")()).To(BeFalse())
			Expect(in(waiting, "standby")()).To(BeFalse())
		})

		It("keeps the since of an unavailableAlternatives entry and announces nothing again after a restart", func() {
			alternative := fresh()
			src := served(registrytest.New(registrytest.WithBasicAuth(registryUser, password)), alternative)
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(entries(on(src, alternative)))
			window()
			since := failingAlternatives(1)[0].Since
			Expect(recorder.withReason("AlternativeUnusable")).To(HaveLen(1))

			// A new process an hour later: its first window is a full interval away, its first
			// report reads the failure back from the status. The old one stops first, so that it
			// sends no check meanwhile.
			stopScheduler()
			clock.Step(time.Hour)
			restart()
			reconcileIt()
			listed := monitorStatusOf(name).UnavailableAlternatives
			Expect(listed).To(HaveLen(1))
			Expect(listed[0].Reason).To(Equal(kuikv1alpha1.CheckUnauthorized))
			Expect(listed[0].Since.Time).To(BeTemporally("==", since.Time))
			Expect(alternativesOf().Unavailable).To(Equal(int32(1)))
			Expect(meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionAlternativesUnavailable)).NotTo(BeNil())
			_, ok := alternativeUnavailable(src, tagged(on(src, alternative)), origin, ia, kuikv1alpha1.CheckUnauthorized)
			Expect(ok).To(BeTrue())

			// Its own check fails the same way: the failure goes on, announced already.
			before := checked(src, alternative)()
			window()
			Eventually(checked(src, alternative)).Should(BeNumerically(">", before))
			Consistently(func() []recordedEvent {
				reconcileIt()
				return recorder.withReason("AlternativeUnusable")
			}).WithTimeout(500 * time.Millisecond).Should(HaveLen(1))
			Expect(monitorStatusOf(name).UnavailableAlternatives[0].Since.Time).To(BeTemporally("==", since.Time))
		})

		It("keeps the since of an alternative a previous version listed in short form, and announces it no more", func() {
			// A previous version rewrote an origin through the bare docker.io group without the
			// library segment, and listed it Unauthorized so. No window opens: nothing reads docker.io.
			host := unique("hub") + ".example.com"
			app := unique("app")
			origin := host + "/" + app + ":v1"
			im := newMonitor(name, monitoring)
			ia := offer([]kuikv1alpha1.Alternative{{RepositoryGroup: host}, {RepositoryGroup: "docker.io"}})
			since := metav1.NewTime(clock.Now().Add(-time.Hour)).Rfc3339Copy()
			im.Status.UnavailableAlternatives = []kuikv1alpha1.UnavailableAlternative{{
				Ref: "docker.io/" + app + ":v1", DerivedFrom: origin, Via: routing.KindImageAlternative + "/" + ia,
				Reason: kuikv1alpha1.CheckUnauthorized, Since: since,
			}}
			Expect(k8sClient.Status().Update(ctx, im)).To(Succeed())
			runningPod(selectedNamespace(), []container{running(appContainer, origin)})
			reconcileIt()
			listed := monitorStatusOf(name).UnavailableAlternatives
			Expect(listed).To(HaveLen(1))
			Expect(listed[0].Ref).To(Equal("docker.io/library/" + app + ":v1"))
			Expect(listed[0].Since.Time).To(BeTemporally("==", since.Time))
			Expect(recorder.withReason("AlternativeUnusable")).To(BeEmpty())
		})

		It("caps unavailableAlternatives, keeping the oldest entries and recording the rest in truncated, while its count and series cover every failing alternative", func() {
			// The cap holds whatever its value: a small one is exceeded by a handful of alternatives.
			const capacity, over = 5, 6
			const alternativesList = "unavailableAlternatives"
			listCapacity = capacity
			restart()
			src := served(registrytest.New())
			repositories := make([]string, 0, over)
			list := make([]kuikv1alpha1.Alternative, 0, over)
			for range over {
				repositories = append(repositories, fresh())
				list = append(list, entries(on(src, repositories[len(repositories)-1]))...)
			}
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(list)

			// One alternative fails per window: failed lists them in the order they failed.
			var failed []string
			for i := range over {
				window()
				Eventually(func() int32 {
					reconcileIt()
					return alternativesOf().Unavailable
				}).Should(Equal(int32(i + 1)))
				for _, e := range monitorStatusOf(name).UnavailableAlternatives {
					if !slices.Contains(failed, e.Ref) {
						failed = append(failed, e.Ref)
					}
				}
			}
			listedRefs := func() []string {
				listed := monitorStatusOf(name).UnavailableAlternatives
				refs := make([]string, 0, len(listed))
				for _, e := range listed {
					refs = append(refs, e.Ref)
				}
				return refs
			}
			everySeries := func() bool {
				for _, repository := range repositories {
					if _, ok := alternativeUnavailable(src, tagged(on(src, repository)), origin, ia, kuikv1alpha1.CheckManifestNotFound); !ok {
						return false
					}
				}
				return true
			}
			pressure := func() *metav1.Condition {
				return meta.FindStatusCondition(monitorStatusOf(name).Conditions, kuikv1alpha1.ConditionListCapacityPressure)
			}
			Expect(failed).To(HaveLen(capacity))
			Expect(listedRefs()).To(Equal(failed))
			Expect(monitorStatusOf(name).Truncated).To(Equal(map[string]int32{alternativesList: 1}))
			Expect(pressure()).NotTo(BeNil())
			Expect(pressure().Reason).To(Equal(kuikv1alpha1.ReasonListTruncated))
			Expect(everySeries()).To(BeTrue())

			// A new process reads back only the capped list: it holds the count and truncated
			// until its ring checked every alternative again.
			restart()
			reconcileIt()
			Expect(listedRefs()).To(Equal(failed))
			Expect(alternativesOf().Unavailable).To(Equal(int32(over)))
			Expect(monitorStatusOf(name).Truncated).To(Equal(map[string]int32{alternativesList: 1}))
			settle(everySeries)
			Expect(alternativesOf().Unavailable).To(Equal(int32(over)))
			Expect(monitorStatusOf(name).Truncated).To(Equal(map[string]int32{alternativesList: 1}))
			Expect(listedRefs()).To(Equal(failed))
		})

		It("exports under state unknown the unavailable alternatives a restart holds with no verdict yet, until its ring checked every alternative again, kuik_images_checked summing to the unavailable count of the status throughout", func() {
			// The cap holds whatever its value: a small one is exceeded by a handful of alternatives.
			const capacity, over = 5, 6
			listCapacity = capacity
			restart()
			src := served(registrytest.New())
			repositories := make([]string, 0, over)
			list := make([]kuikv1alpha1.Alternative, 0, over)
			for range over {
				repositories = append(repositories, fresh())
				list = append(list, entries(on(src, repositories[len(repositories)-1]))...)
			}
			newMonitor(name, monitoring)
			origin, ia := alternativeTo(list)
			// One alternative fails per window, until the list leaves the last one out.
			for i := range over {
				window()
				Eventually(func() int32 {
					reconcileIt()
					return alternativesOf().Unavailable
				}).Should(Equal(int32(i + 1)))
			}
			Expect(monitorStatusOf(name).Truncated).To(HaveKey(listUnavailableAlternatives))
			population := map[string]string{labelKind: kindImageMonitorLabel, labelName: name, labelReference: imagemetrics.ReferenceAlternatives}

			// A new process reads the 5 listed failures back as verdicts: the one the list left
			// out has none, and only the unknown series can hold it.
			restart()
			reconcileIt()
			Expect(alternativesOf().Unavailable).To(Equal(int32(over)))
			sum, unknown := checkedUnavailable(registry, population)
			Expect(unknown).To(Equal(1.0))
			Expect(sum).To(Equal(float64(over)))

			// The ring checks the one left out again: it still fails, under its own state.
			everySeries := func() bool {
				for _, repository := range repositories {
					if _, ok := alternativeUnavailable(src, tagged(on(src, repository)), origin, ia, kuikv1alpha1.CheckManifestNotFound); !ok {
						return false
					}
				}
				return true
			}
			var mismatches []string
			settle(func() bool {
				status := alternativesOf()
				if sum, _ := checkedUnavailable(registry, population); sum != float64(status.Unavailable) {
					mismatches = append(mismatches, fmt.Sprintf("series %v, status %d", sum, status.Unavailable))
				}
				return everySeries()
			})
			Expect(mismatches).To(BeEmpty())
			sum, unknown = checkedUnavailable(registry, population)
			Expect(unknown).To(BeZero())
			Expect(sum).To(Equal(float64(over)))
			expectChecked(registry, population, map[checkedCell]float64{
				{imagemetrics.StateStandby, availabilityUnavailable}: over,
			})
		})
	})
})

// withPodName names the pod.
func withPodName(name string) podOption {
	return func(p *corev1.Pod) { p.Name = name }
}

// withPullPolicy sets the imagePullPolicy of the container name.
func withPullPolicy(name string, policy corev1.PullPolicy) podOption {
	return func(p *corev1.Pod) {
		for i := range p.Spec.Containers {
			if p.Spec.Containers[i].Name == name {
				p.Spec.Containers[i].ImagePullPolicy = policy
			}
		}
	}
}

// withPullSecrets gives the pod the imagePullSecrets names.
func withPullSecrets(names ...string) podOption {
	return func(p *corev1.Pod) {
		for _, n := range names {
			p.Spec.ImagePullSecrets = append(p.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: n})
		}
	}
}

// registryUser is the user the protected registries of the credential specs expect.
const registryUser = "kuik"

// pullSecret creates a docker-registry Secret of namespace holding registryUser and password
// for host, and returns its name.
func pullSecret(namespace, host, password string) string {
	name := unique("pull")
	encoded := base64.StdEncoding.EncodeToString([]byte(registryUser + ":" + password))
	dockerConfig := fmt.Sprintf(`{"auths":{%q:{"username":%q,"password":%q,"auth":%q}}}`, host, registryUser, password, encoded)
	Expect(k8sClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(dockerConfig)},
	})).To(Succeed())
	return name
}
