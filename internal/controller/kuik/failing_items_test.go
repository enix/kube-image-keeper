package kuik

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	kuikregistry "github.com/enix/kube-image-keeper/internal/registry"
)

// The controllers of the reconciler process, as controller-runtime names them.
const (
	alternativeControllerLabel = "kuik-imagealternative"
	mirrorControllerLabel      = "kuik-imagemirror"
	monitorControllerLabel     = "kuik-imagemonitor"
)

// failingGets are the names whose Get the client of the spec fails, whatever the kind.
type failingGets struct {
	mu    sync.Mutex
	names map[string]bool
}

func (f *failingGets) set(name string, failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names[name] = failing
}

func (f *failingGets) failing(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.names[name]
}

var _ = Describe("kuik_reconcile_failing_items", func() {
	var (
		registry     *prometheus.Registry
		gets         *failingGets
		alternatives *ImageAlternativeReconciler
		mirrors      *ImageMirrorReconciler
		monitors     *ImageMonitorReconciler
	)

	// The three reconcilers of the process share one registry, as they do in the manager, and
	// read through a client whose Get fails for the names gets holds.
	BeforeEach(func() {
		createNamespace(installNamespace, nil)
		registry = prometheus.NewRegistry()
		gets = &failingGets{names: map[string]bool{}}
		watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		c := interceptor.NewClient(watching, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if gets.failing(key.Name) {
					return apierrors.NewServiceUnavailable("injected")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		recorder := &eventRecorder{}
		clock := clocktesting.NewFakeClock(time.Now())
		alternatives, err = NewImageAlternativeReconciler(c, k8sClient.Scheme(), ImageAlternativeOptions{
			APIReader:                k8sClient,
			ClusterResourceNamespace: installNamespace,
			Recorder:                 recorder,
			Registerer:               registry,
		})
		Expect(err).NotTo(HaveOccurred())
		alternatives.Elected(time.Now().Add(-time.Minute))
		mirrors, err = NewImageMirrorReconciler(c, k8sClient.Scheme(), ImageMirrorOptions{
			APIReader:                k8sClient,
			ClusterResourceNamespace: installNamespace,
			Recorder:                 recorder,
			Registerer:               registry,
			Registry:                 kuikregistry.NewClient(),
			Config:                   mirrorConfig(),
			ClusterID:                mirrorClusterID,
			Clock:                    clock,
		})
		Expect(err).NotTo(HaveOccurred())
		mirrors.Elected(clock.Now().Add(-time.Minute))
		monitors, err = NewImageMonitorReconciler(c, k8sClient.Scheme(), ImageMonitorOptions{
			APIReader:                k8sClient,
			ClusterResourceNamespace: installNamespace,
			Recorder:                 recorder,
			Registerer:               registry,
			Registry:                 kuikregistry.NewClient(),
			Clock:                    clock,
		})
		Expect(err).NotTo(HaveOccurred())
	})

	request := func(name string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}
	}
	failingItems := func(controller string) float64 {
		GinkgoHelper()
		value, ok := gauge(registry, "kuik_reconcile_failing_items", map[string]string{"controller": controller})
		Expect(ok).To(BeTrue(), "the series of %s exists", controller)
		return value
	}
	// failAlternative reconciles the ImageAlternative name while its Get fails.
	failAlternative := func(name string) {
		GinkgoHelper()
		gets.set(name, true)
		_, err := alternatives.Reconcile(ctx, request(name))
		Expect(err).To(HaveOccurred())
		gets.set(name, false)
		Expect(failingItems(alternativeControllerLabel)).To(Equal(1.0))
	}

	It("exports 0 for each controller of the reconciler process before any reconcile", func() {
		for _, controller := range []string{alternativeControllerLabel, mirrorControllerLabel, monitorControllerLabel} {
			Expect(failingItems(controller)).To(BeZero(), controller)
		}
	})

	It("counts each item whose reconcile fails under the controller that reconciled it", func() {
		alternative, monitor, other := unique("ia"), unique("imon"), unique("imon")
		for _, name := range []string{alternative, monitor, other} {
			gets.set(name, true)
		}
		_, err := alternatives.Reconcile(ctx, request(alternative))
		Expect(err).To(HaveOccurred())
		_, err = monitors.Reconcile(ctx, request(monitor))
		Expect(err).To(HaveOccurred())
		_, err = monitors.Reconcile(ctx, request(other))
		Expect(err).To(HaveOccurred())

		Expect(failingItems(alternativeControllerLabel)).To(Equal(1.0))
		Expect(failingItems(mirrorControllerLabel)).To(BeZero())
		Expect(failingItems(monitorControllerLabel)).To(Equal(2.0))

		mirror := unique("im")
		gets.set(mirror, true)
		_, err = mirrors.Reconcile(ctx, request(mirror))
		Expect(err).To(HaveOccurred())
		Expect(failingItems(mirrorControllerLabel)).To(Equal(1.0))
	})

	It("clears an item once a later reconcile of it succeeds", func() {
		name := unique("ia")
		newAlternative(name)
		failAlternative(name)

		_, err := alternatives.Reconcile(ctx, request(name))
		Expect(err).NotTo(HaveOccurred())
		Expect(failingItems(alternativeControllerLabel)).To(BeZero())
	})

	DescribeTable("clears a failing item once a reconcile finds its object deleted",
		func(controller string, create func(name string) client.Object, reconciler func() reconcile.Reconciler) {
			name := unique("item")
			obj := create(name)
			gets.set(name, true)
			_, err := reconciler().Reconcile(ctx, request(name))
			Expect(err).To(HaveOccurred())
			gets.set(name, false)
			Expect(failingItems(controller)).To(Equal(1.0))
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			_, err = reconciler().Reconcile(ctx, request(name))
			Expect(err).NotTo(HaveOccurred())
			Expect(failingItems(controller)).To(BeZero())
		},
		Entry("an ImageAlternative", alternativeControllerLabel,
			func(name string) client.Object { return newAlternative(name) },
			func() reconcile.Reconciler { return alternatives }),
		Entry("an ImageMirror", mirrorControllerLabel,
			func(name string) client.Object {
				// Never reconciled successfully, it carries no finalizer: the deletion is immediate.
				im := &kuikv1alpha1.ImageMirror{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec: kuikv1alpha1.ImageMirrorSpec{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{testLabel: name}},
						Destination:       kuikv1alpha1.MirrorDestination{Path: "registry.invalid/mirror/"},
					},
				}
				Expect(k8sClient.Create(ctx, im)).To(Succeed())
				return im
			},
			func() reconcile.Reconciler { return mirrors }),
		Entry("an ImageMonitor", monitorControllerLabel,
			func(name string) client.Object { return newMonitor(name) },
			func() reconcile.Reconciler { return monitors }),
	)

	It("clears a failing item whose later reconcile requeues without an error", func() {
		name := unique("ia")
		newAlternative(name)
		failAlternative(name)
		// A reconcile that runs before the lease time is known waits for it, without an error.
		alternatives.Elected(time.Time{})

		result, err := alternatives.Reconcile(ctx, request(name))
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(failingItems(alternativeControllerLabel)).To(BeZero())
	})
})
