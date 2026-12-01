package failingitems

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const controller = "kuik-test"

// failingItems returns the value of kuik_reconcile_failing_items{controller} on registry, and
// whether the series exists.
func failingItems(registry *prometheus.Registry, controller string) (float64, bool) {
	GinkgoHelper()
	families, err := registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, f := range families {
		if f.GetName() != "kuik_reconcile_failing_items" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "controller" && l.GetValue() == controller {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

// returning is a reconcile that returns result and err.
func returning(result reconcile.Result, err error) func(context.Context, string) (reconcile.Result, error) {
	return func(context.Context, string) (reconcile.Result, error) { return result, err }
}

var _ = Describe("kuik_reconcile_failing_items", func() {
	var (
		registry *prometheus.Registry
		items    *Items[string]
	)

	BeforeEach(func() {
		registry = prometheus.NewRegistry()
		var err error
		items, err = New[string](registry, controller)
		Expect(err).NotTo(HaveOccurred())
	})

	fail := func(item string) {
		GinkgoHelper()
		_, err := items.Reconcile(context.Background(), item, returning(reconcile.Result{}, errors.New("injected")))
		Expect(err).To(HaveOccurred())
	}
	succeed := func(item string) {
		GinkgoHelper()
		_, err := items.Reconcile(context.Background(), item, returning(reconcile.Result{}, nil))
		Expect(err).NotTo(HaveOccurred())
	}
	count := func() float64 {
		GinkgoHelper()
		value, ok := failingItems(registry, controller)
		Expect(ok).To(BeTrue(), "the series of the controller exists")
		return value
	}

	It("exports 0 under its controller before any reconcile", func() {
		Expect(count()).To(BeZero())
	})

	It("counts an item whose reconcile returns an error", func() {
		fail("a")
		Expect(count()).To(Equal(1.0))
	})

	It("counts an item once however many times its reconcile fails", func() {
		fail("a")
		fail("a")
		fail("a")
		Expect(count()).To(Equal(1.0))
	})

	It("counts 2 failing items as 2", func() {
		fail("a")
		fail("b")
		Expect(count()).To(Equal(2.0))
	})

	It("clears an item once a later reconcile of it succeeds, leaving the other failing items", func() {
		fail("a")
		fail("b")
		succeed("a")
		Expect(count()).To(Equal(1.0))
		succeed("b")
		Expect(count()).To(BeZero())
	})

	DescribeTable("clears an item whose later reconcile requeues without an error",
		func(result reconcile.Result) {
			fail("a")
			got, err := items.Reconcile(context.Background(), "a", returning(result, nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(result))
			Expect(count()).To(BeZero())
		},
		// Deprecated, yet controller-runtime still honours it.
		Entry("with Requeue", reconcile.Result{Requeue: true}), //nolint:staticcheck
		Entry("with RequeueAfter", reconcile.Result{RequeueAfter: time.Minute}),
	)

	It("counts an item whose reconcile panics, and lets the panic through", func() {
		Expect(func() {
			_, _ = items.Reconcile(context.Background(), "a", func(context.Context, string) (reconcile.Result, error) {
				panic("boom")
			})
		}).To(PanicWith("boom"))
		Expect(count()).To(Equal(1.0))
	})

	It("counts the items of 2 controllers sharing a registry under their own controller label", func() {
		other, err := New[string](registry, "kuik-other")
		Expect(err).NotTo(HaveOccurred())
		fail("a")
		_, err = other.Reconcile(context.Background(), "a", returning(reconcile.Result{}, errors.New("injected")))
		Expect(err).To(HaveOccurred())
		_, err = other.Reconcile(context.Background(), "b", returning(reconcile.Result{}, errors.New("injected")))
		Expect(err).To(HaveOccurred())
		Expect(count()).To(Equal(1.0))
		value, ok := failingItems(registry, "kuik-other")
		Expect(ok).To(BeTrue(), "the series of the other controller exists")
		Expect(value).To(Equal(2.0))
	})
})
