package secretsyncer

import (
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// failingItems returns the value of kuik_reconcile_failing_items{controller="kuik-secret-syncer"}
// on registry, and whether the series exists.
func failingItems(registry *prometheus.Registry) (float64, bool) {
	GinkgoHelper()
	families, err := registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, family := range families {
		if family.GetName() != "kuik_reconcile_failing_items" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, label := range m.GetLabel() {
				if label.GetName() == "controller" && label.GetValue() == "kuik-secret-syncer" {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

var _ = Describe("kuik_reconcile_failing_items", func() {
	It("exports 0 for the secret syncer before any reconcile", func() {
		registry := prometheus.NewRegistry()
		_, err := New(k8sClient, Options{Namespace: installNamespace, Registerer: registry})
		Expect(err).NotTo(HaveOccurred())
		value, ok := failingItems(registry)
		Expect(ok).To(BeTrue(), "the series of the secret syncer exists")
		Expect(value).To(BeZero())
	})

	It("counts a pair whose reconcile fails, then drops it once a later reconcile succeeds", func() {
		source, scope := unique("source"), unique("scope")
		createSource(source, robot, "quay.io")
		ns := createNamespace(scope)
		cr := createAlternative(always, scope, group(quayGroup, injectedAuth(source)), group(ghcrGroup, nil))
		var failing atomic.Bool
		failing.Store(true)
		syncer := start(startOptions{wrap: func(c client.Client) client.Client {
			return failingGet{Client: c, fail: func(key client.ObjectKey, obj client.Object) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Name == source && failing.Load() {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}}
		}})
		failingPairs := func(g Gomega) float64 {
			value, ok := failingItems(syncer.registry)
			g.Expect(ok).To(BeTrue(), "the series of the secret syncer exists")
			return value
		}

		Eventually(failingPairs).WithTimeout(timeout).Should(Equal(1.0))
		failing.Store(false)
		Eventually(users(ns, cr)).WithTimeout(timeout).Should(Equal(map[string]string{quayGroup: robot}))
		Eventually(failingPairs).WithTimeout(timeout).Should(BeZero())
	})

	It("drops a failing pair once its resource is deleted", func() {
		source, scope := unique("source"), unique("scope")
		createSource(source, robot, "quay.io")
		createNamespace(scope)
		cr := createAlternative(always, scope, group(quayGroup, injectedAuth(source)), group(ghcrGroup, nil))
		// The source stays unreadable: only the deletion of the resource clears the pair.
		syncer := start(startOptions{wrap: func(c client.Client) client.Client {
			return failingGet{Client: c, fail: func(key client.ObjectKey, obj client.Object) error {
				if _, ok := obj.(*corev1.Secret); ok && key.Name == source {
					return apierrors.NewServiceUnavailable("injected")
				}
				return nil
			}}
		}})
		failingPairs := func(g Gomega) float64 {
			value, ok := failingItems(syncer.registry)
			g.Expect(ok).To(BeTrue(), "the series of the secret syncer exists")
			return value
		}

		Eventually(failingPairs).WithTimeout(timeout).Should(Equal(1.0))
		Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
		Eventually(failingPairs).WithTimeout(timeout).Should(BeZero())
	})
})
