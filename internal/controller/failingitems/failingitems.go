// Package failingitems exports kuik_reconcile_failing_items: per controller, the items whose
// last reconcile returned an error. A gauge, unlike controller_runtime_reconcile_errors_total,
// stays up while an item keeps failing, however long the backoff between its retries. See
// docs/observability.md, "Reconciles".
package failingitems

import (
	"context"
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Items counts the failing items of one controller, an item being one of its requests.
type Items[R comparable] struct {
	gauge prometheus.Gauge

	mu      sync.Mutex
	failing map[R]struct{}
}

// New returns the failing items of controller, exported on registerer at 0 from now on, so that
// the series exists before any reconcile, and on a replica that never holds the lease. The
// controllers of a process share one collector on registerer, each under its own label.
func New[R comparable](registerer prometheus.Registerer, controller string) (*Items[R], error) {
	vec := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kuik_reconcile_failing_items",
		Help: "Items whose last reconcile returned an error, by controller",
	}, []string{"controller"})
	if err := registerer.Register(vec); err != nil {
		are := prometheus.AlreadyRegisteredError{}
		if !errors.As(err, &are) {
			return nil, err
		}
		existing, ok := are.ExistingCollector.(*prometheus.GaugeVec)
		if !ok {
			return nil, err
		}
		vec = existing
	}
	gauge := vec.WithLabelValues(controller)
	gauge.Set(0)
	return &Items[R]{gauge: gauge, failing: map[R]struct{}{}}, nil
}

// Reconcile runs next on req, and counts req failing from the moment next returns an error or
// panics until a later reconcile of req returns without one: a success, a requeue, or a
// reconcile that finds the object gone. The panic goes through, for controller-runtime to
// recover as it does any other.
func (i *Items[R]) Reconcile(ctx context.Context, req R, next func(context.Context, R) (reconcile.Result, error)) (result reconcile.Result, err error) {
	returned := false
	defer func() { i.record(req, !returned || err != nil) }()
	result, err = next(ctx, req)
	returned = true
	return result, err
}

func (i *Items[R]) record(req R, failed bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if failed {
		i.failing[req] = struct{}{}
	} else {
		delete(i.failing, req)
	}
	i.gauge.Set(float64(len(i.failing)))
}
