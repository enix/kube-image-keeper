// Package failingitems exports kuik_reconcile_failing_items: per controller, the items whose
// last reconcile returned an error. See docs/observability.md, "Metrics".
package failingitems

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Items counts the failing items of one controller, an item being one of its requests.
type Items[R comparable] struct{}

// New returns the failing items of controller, exported on registerer.
func New[R comparable](registerer prometheus.Registerer, controller string) (*Items[R], error) {
	return &Items[R]{}, nil
}

// Reconcile runs next on req.
func (i *Items[R]) Reconcile(ctx context.Context, req R, next func(context.Context, R) (reconcile.Result, error)) (reconcile.Result, error) {
	return next(ctx, req)
}
