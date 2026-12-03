package kuik

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/auth"
	"github.com/enix/kube-image-keeper/internal/config"
	"github.com/enix/kube-image-keeper/internal/controller/failingitems"
	"github.com/enix/kube-image-keeper/internal/imagepath"
	"github.com/enix/kube-image-keeper/internal/mirrorpath"
	"github.com/enix/kube-image-keeper/internal/mirrorpath/plan"
	"github.com/enix/kube-image-keeper/internal/registry"
	"github.com/enix/kube-image-keeper/internal/registry/pacing"
	"github.com/enix/kube-image-keeper/internal/routing"
	"github.com/enix/kube-image-keeper/internal/status/capped"
	"github.com/enix/kube-image-keeper/internal/status/condition"
	"github.com/enix/kube-image-keeper/internal/status/routingstatus"
)

// ImageMirrorReconciler copies the images of the pods each ImageMirror selects to its
// destination, keeps the destination in step with them, and writes the mirror's status: the
// copy side, then the routing side an ImageAlternative also reports.
type ImageMirrorReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// StatusInterval delays the report a pod or namespace change asks for. Zero means
	// DefaultStatusInterval.
	StatusInterval time.Duration

	namespace string
	secrets   cache.Cache
	// resolver reads the Secrets the mirror names; sourceResolver also the pod pull secrets
	// and fallbackAuth, to read a source as the background loops do.
	resolver       *auth.Resolver
	sourceResolver *auth.Resolver
	recorder       events.EventRecorder
	tracker        *routingstatus.Tracker
	limiter        *capped.Limiter
	readiness      *condition.Readiness
	scheduler      *pacing.Scheduler
	registry       *registry.Client
	clock          clock.Clock
	clusterID      string
	config         atomic.Pointer[config.Config]

	metrics *mirrorMetrics
	failing *failingitems.Items[ctrl.Request]

	statesMu sync.Mutex
	states   map[string]*mirrorState
	// wakeFn asks for a reconcile of a mirror once a copy or a check of it ended. Nil without
	// a manager.
	wakeFn func(name string)
}

// imageMirrorController names the controller, in its metrics and those of controller-runtime.
const imageMirrorController = "kuik-imagemirror"

// conflictWait is how long a reconcile whose status write lost a race waits before trying
// again.
const conflictWait = 100 * time.Millisecond

// wake asks for a reconcile of the mirror name.
func (r *ImageMirrorReconciler) wake(name string) {
	if r.wakeFn != nil {
		r.wakeFn(name)
	}
}

// ImageMirrorOptions are what an ImageMirrorReconciler reads, copies and reports with.
type ImageMirrorOptions struct {
	// APIReader reads the Secrets a secretRef names, uncached.
	APIReader client.Reader
	// ClusterResourceNamespace is where a secretRef resolves.
	ClusterResourceNamespace string
	// Secrets is the cache of the Secrets of ClusterResourceNamespace the process shares. Nil
	// makes SetupWithManager build one.
	Secrets cache.Cache
	// Recorder emits the events, on the mirrors and on the pods.
	Recorder events.EventRecorder
	// Registerer exports the series.
	Registerer prometheus.Registerer
	// Scheduler paces the copies and the drift checks against the source registries.
	Scheduler *pacing.Scheduler
	// Registry reads the sources and writes the destination.
	Registry *registry.Client
	// Config is the global config as loaded at start-up; SetConfig hands over a reload.
	Config *config.Config
	// ClusterID suffixes every tag the reconciler writes, and picks the tags it owns.
	ClusterID string
	// Clock dates the destination passes and the status entries.
	Clock clock.Clock
	// ListCapacity caps the anomaly lists of the status. Zero means capped.Capacity.
	ListCapacity int
}

// NewImageMirrorReconciler returns a reconciler writing with c.
func NewImageMirrorReconciler(c client.Client, scheme *runtime.Scheme, opts ImageMirrorOptions) (*ImageMirrorReconciler, error) {
	// An empty ID would make the reconciler write and sweep tags of no cluster.
	if opts.ClusterID == "" {
		return nil, errors.New("the ImageMirror reconciler needs a cluster ID")
	}
	tracker, err := routingstatus.NewTracker(opts.Recorder, opts.Registerer)
	if err != nil {
		return nil, err
	}
	var capacity []capped.Option
	if opts.ListCapacity > 0 {
		capacity = append(capacity, capped.WithCapacity(opts.ListCapacity))
	}
	limiter, err := capped.NewLimiter(opts.Registerer, capacity...)
	if err != nil {
		return nil, err
	}
	readiness, err := condition.NewReadiness(opts.Recorder, opts.Registerer)
	if err != nil {
		return nil, err
	}
	metrics, err := newMirrorMetrics(opts.Registerer)
	if err != nil {
		return nil, err
	}
	if err := registry.RegisterMetrics(opts.Registerer); err != nil {
		return nil, err
	}
	failing, err := failingitems.New[ctrl.Request](opts.Registerer, imageMirrorController)
	if err != nil {
		return nil, err
	}
	r := &ImageMirrorReconciler{
		Client:    c,
		Scheme:    scheme,
		namespace: opts.ClusterResourceNamespace,
		secrets:   opts.Secrets,
		// Webhook mode skips fallbackAuth: Ready answers for the Secrets the mirror itself
		// names, never for the global config.
		resolver:       auth.NewResolver(opts.APIReader, opts.ClusterResourceNamespace, auth.ModeWebhook),
		sourceResolver: auth.NewResolver(opts.APIReader, opts.ClusterResourceNamespace, auth.ModeReconciler),
		recorder:       opts.Recorder,
		tracker:        tracker,
		limiter:        limiter,
		readiness:      readiness,
		scheduler:      opts.Scheduler,
		registry:       opts.Registry,
		clock:          opts.Clock,
		clusterID:      opts.ClusterID,
		metrics:        metrics,
		failing:        failing,
		states:         map[string]*mirrorState{},
	}
	if err := r.sourceResolver.SetFallbackAuth(opts.Config.FallbackAuth); err != nil {
		return nil, err
	}
	r.config.Store(opts.Config)
	return r, nil
}

// SetConfig applies a reloaded global config.
func (r *ImageMirrorReconciler) SetConfig(cfg *config.Config) {
	r.config.Store(cfg)
	if err := r.sourceResolver.SetFallbackAuth(cfg.FallbackAuth); err != nil {
		logf.Log.Info("Kept the previous fallbackAuth of the ImageMirror reconciler", "error", err.Error())
	}
}

// Elected records when the lease was acquired: pod events go only to pods created since.
func (r *ImageMirrorReconciler) Elected(at time.Time) {
	r.tracker.Elected(at)
}

// +kubebuilder:rbac:groups=kuik.enix.io,resources=imagemirrors,verbs=get;list;watch,roleName=reconciler
// +kubebuilder:rbac:groups=kuik.enix.io,resources=imagemirrors/status,verbs=update;patch,roleName=reconciler

// The reads the reconciler shares across its loops, declared once here, on the loop that
// talks to registries. Secrets are read in the install namespace (a Role: the chart puts it
// in the release namespace, kuik-system is a placeholder).
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch,roleName=reconciler
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch,roleName=reconciler
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch,namespace=kuik-system,roleName=reconciler

// Cluster-wide Secret read, for the imagePullSecrets of the pods a check concerns. The chart
// binds it according to secretAccess, to the webhook and the reconciler, never to the syncer.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch,roleName=secret-reader

// holdPersisted keeps, until every image has a verdict again, what the status reports from
// falling below what it persisted, within what the images with no verdict can account for.
// The verdicts are counted against the lists this reconcile reports, not a later state.
func holdPersisted(st *mirrorState, policy kuikv1alpha1.DriftPolicy, pass *capped.Pass,
	next *kuikv1alpha1.ImageMirrorStatus, counts *kuikv1alpha1.CopyCounts,
	desired, copying []imagepath.Reference, present, copied, checked map[string]bool,
	reportedFailures []kuikv1alpha1.FailedImageCopy, reportedDrift []kuikv1alpha1.MirrorDriftedImage) {
	failing, drifting := map[string]bool{}, map[string]bool{}
	for _, e := range reportedFailures {
		failing[e.Ref] = true
	}
	for _, e := range reportedDrift {
		drifting[e.Ref] = true
	}
	held, copyUnknown, driftUnknown, ok := st.heldLists(policy, desired, copying, present, copied, checked, failing, drifting)
	if !ok {
		return
	}
	counts.Drifted = max(counts.Drifted, min(held.drifted, counts.Drifted+driftUnknown))
	counts.MissingSource = max(counts.MissingSource, min(held.missingSource, counts.MissingSource+copyUnknown))
	// What the status counted, as far as the references with no verdict can still account for,
	// less what the list written holds.
	pass.Hold("driftedImages", max(0, min(held.driftedTotal, int32(len(reportedDrift))+driftUnknown)-int32(len(next.DriftedImages))))
	pass.Hold("failedImageCopies", max(0, min(held.failedTotal, int32(len(reportedFailures))+copyUnknown)-int32(len(next.FailedImageCopies))))
}

// Reconcile copies what one ImageMirror owes its destination and writes its status, counted in
// kuik_reconcile_failing_items while it fails.
func (r *ImageMirrorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.failing.Reconcile(ctx, req, r.reconcile)
}

func (r *ImageMirrorReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if wait := r.tracker.ElectionWait(); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	resource := routing.Resource{Kind: routing.KindImageMirror, Name: req.Name}

	var im kuikv1alpha1.ImageMirror
	if err := r.Get(ctx, req.NamespacedName, &im); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(resource)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// Seeded before the deletion branch: a mirror held by its finalizer from the restart on
	// would leave the self-check series absent.
	r.seedSelfChecked(r.state(im.Name), &im)
	if !im.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &im, resource)
	}
	if original := im.DeepCopy(); controllerutil.AddFinalizer(&im, mirrorFinalizer) {
		if err := r.patchFinalizers(ctx, &im, original); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: conflictWait}, nil
			}
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("Added the finalizer of the ImageMirror")
	}

	scope, notReady := mirrorScope(&im)
	// A mirror copies unless it cannot: selectors that do not parse select nothing, and a
	// manage credential that cannot be read writes nothing.
	blocked := notReady != nil
	if notReady == nil {
		var err error
		if notReady, blocked, err = r.checkSecrets(ctx, &im); err != nil {
			return ctrl.Result{}, err
		}
	}
	pods, err := selectedPods(ctx, r, scope)
	if err != nil {
		return ctrl.Result{}, err
	}

	st := r.state(im.Name)
	clusterID := r.clusterID
	cleanup := im.Spec.Cleanup.IsEnabled()
	// A sweep waiting for the copies to end to delete by digest has nothing to wait for any
	// more once the mirror no longer deletes that way.
	st.keepDeleting(cleanup && im.Spec.Cleanup.DeletesByDigest())
	st.cleanupEnabled(cleanup)
	mirror := plan.Mirror{Path: im.Spec.Destination.Path, ExcludeImages: im.Spec.ExcludeImages, CleanupEnabled: cleanup}
	live := plan.Desired(plan.Mirror{Path: mirror.Path, ExcludeImages: mirror.ExcludeImages}, pods, nil)
	now := r.clock.Now()
	repository := func(ref imagepath.Reference) string {
		return destinationRepository(&im, ref, clusterID)
	}
	// A reference losing its last pod is held for its retention, which the sweep of the next
	// pass would only notice an interval later. Live is remembered once the status holding the
	// release is written: a lost write releases it again. A reference the destination never
	// held is let go at once: it has no tag to retain.
	released, landed := st.release(live)
	var pending []kuikv1alpha1.PendingDeletion
	if cleanup {
		// An orphan entry Release drops, live expecting its tag again, tells the destination
		// holds that tag.
		st.foundOrphaned(plan.Orphaned(clusterID, mirror.Path, live, im.Status.PendingDeletion))
		pending = plan.Release(clusterID, mirror.Path, released, live, st.holds(repository), im.Status.PendingDeletion, now)
	}
	// The live references plus the retained ones: reading the pods once is what a mirror
	// selecting thousands of containers can afford per reconcile.
	desired := union(live, plan.Desired(mirror, nil, pending))
	repositories := im.Status.Repositories
	var (
		selfChecked *metav1.Time
		nextPass    time.Duration
	)
	scanner := pacing.Owner{Kind: resource.Kind, Name: resource.Name}
	// Before the destination pass: its sweep may delete a tag before the status is written.
	r.metrics.touchCounters(resource.Kind, resource.Name)
	if blocked {
		// A mirror that cannot write its destination scans it no more.
		r.scheduler.RemoveDestinationScan(scanner)
	}
	if !blocked {
		r.scheduler.SetDestinationScan(scanner, destinationHost(im.Spec.Destination.Path))
		var due bool
		if due, nextPass = r.passOrTryDue(&im, st, now); due {
			at, err := r.selfCheck(ctx, &im, st, desired)
			if err == nil && cleanup {
				// An interrupted sweep keeps pendingDeletion as it was.
				var (
					swept  []kuikv1alpha1.PendingDeletion
					retire []string
				)
				if swept, retire, err = r.sweep(ctx, &im, st, live, pending, at); err == nil {
					pending = swept
					// A reference the sweep let go is copied no more.
					desired = union(live, plan.Desired(mirror, nil, pending))
					repositories = slices.DeleteFunc(slices.Clone(repositories), func(repo string) bool { return slices.Contains(retire, repo) })
				}
			}
			switch {
			case err == nil:
				selfChecked = &metav1.Time{Time: at}
				r.metrics.selfChecked.WithLabelValues(resource.Kind, resource.Name).Set(float64(at.Unix()))
			case errors.Is(err, errPassInterrupted):
				// A sweep waiting for the copies to end waits for the next pass, copies going on.
				st.doneDeleting()
				// A try of a refused deletion it interrupted waits like a refused one.
				st.endTry(now)
				r.interrupted(st, now)
				logf.FromContext(ctx).V(1).Info("Interrupted ImageMirror destination pass", "error", err.Error())
			default:
				return ctrl.Result{}, err
			}
			// The next pass is an interval after this one, a pass a try ran included.
			_, nextPass = r.passDue(st, r.clock.Now())
		}
		st.pendingLeft(len(pending))
		sources, err := r.copySources(ctx, desired, pods, st.originTransports())
		if err != nil {
			return ctrl.Result{}, err
		}
		st.setSources(sources)
		r.turnRings(&im, st, desired)
		r.owe(&im, st, st.owed(st.copying(desired, live), repository, im.Status.Repositories), sources)
		// The next try of a deletion the destination refused comes on its own.
		nextPass = untilTry(&im, st, r.clock.Now(), nextPass)
	}

	// Under rewritePolicy None the mirror never routes, so it has no routing side at all.
	var routingStatus kuikv1alpha1.RoutingStatus
	if im.Spec.RewritePolicy != kuikv1alpha1.RewritePolicyNone {
		routingStatus = r.tracker.Report(routingstatus.Input{
			Resource: resource,
			Pods:     pods,
			Covers:   mirrorCovers(&im),
			Previous: im.Status.RoutingStatus,
			Now:      metav1.NewTime(r.clock.Now()),
		})
	}

	next := *im.Status.DeepCopy()
	next.RoutingStatus = routingStatus
	routingstatus.SetConditions(&next.Conditions, resource.Kind, routingStatus, im.Generation)
	pass := r.limiter.Begin(resource.Kind, resource.Name)
	routingstatus.Cap(pass, &next.RoutingStatus)
	reportedDrift, checked := r.reportDrift(&im, st)
	next.DriftedImages = capped.Cap(pass, "driftedImages", reportedDrift,
		func(e kuikv1alpha1.MirrorDriftedImage) metav1.Time { return e.Since },
		func(e kuikv1alpha1.MirrorDriftedImage) string { return e.Ref })
	next.Checks = r.checks(&im)
	// A retained reference the mirror copies no more has no failing copy either.
	copying := st.copying(desired, live)
	reportedFailures := r.reportFailures(&im, st, copying)
	next.FailedImageCopies = capped.Cap(pass, "failedImageCopies", reportedFailures,
		func(e kuikv1alpha1.FailedImageCopy) metav1.Time { return e.Since },
		func(e kuikv1alpha1.FailedImageCopy) string { return e.Ref })
	next.PendingDeletion = pending
	next.Repositories = repositories
	if selfChecked != nil {
		next.SelfChecked = selfChecked
	}
	present, copied := st.verdicts()
	// The series carry every failing and drifted image, where the status keeps a sample.
	failed, drifted := st.anomalies()
	reasons, driftedRefs := counted(failed, drifted)
	observed := plan.Observed{
		ClusterID:   clusterID,
		Path:        mirror.Path,
		Live:        live,
		Images:      liveImages(pods),
		SelfChecked: present,
		Copied:      copied,
		Drifted:     driftedRefs,
		Failed:      reasons,
		Status:      next,
	}
	counts, images := plan.Counts(observed)
	holdPersisted(st, im.Spec.DriftPolicy, pass, &next, &counts, desired, copying, present, copied, checked,
		reportedFailures, reportedDrift)
	next.Images = &kuikv1alpha1.MirrorImages{Copy: &counts}
	condition.SetAnomaly(&next.Conditions, kuikv1alpha1.ConditionDestinationOutOfSync, counts.Unavailable > 0,
		kuikv1alpha1.ReasonMissingImages, fmt.Sprintf("%d images not copied yet", counts.Unavailable), im.Generation)
	r.metrics.report(resource.Kind, resource.Name, counts, images, failed, drifted)
	next.Truncated = pass.End(&next.Conditions, im.Generation)
	if notReady == nil && cleanup {
		notReady = refusedSweep(&im, st)
	}
	r.readiness.Set(&im, resource.Kind, resource.Name, &next.Conditions, im.Generation, notReady)

	// The next destination pass is due in nextPass, whatever the pods do meanwhile.
	result := ctrl.Result{RequeueAfter: nextPass}
	if equality.Semantic.DeepEqual(im.Status, next) {
		st.remember(live, landed)
		return result, nil
	}
	im.Status = next
	if err := r.Status().Update(ctx, &im); err != nil {
		// A copy records its repository in the same status: the next reconcile reads it.
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: conflictWait}, nil
		}
		return ctrl.Result{}, err
	}
	st.remember(live, landed)
	logf.FromContext(ctx).V(1).Info("Updated ImageMirror status")
	return result, nil
}

// seedSelfChecked takes over status.selfChecked as the self-check gauge on the first reconcile
// of a process: a destination unreachable from the restart on would leave the series absent.
func (r *ImageMirrorReconciler) seedSelfChecked(st *mirrorState, im *kuikv1alpha1.ImageMirror) {
	if st.seed(im) && im.Status.SelfChecked != nil {
		r.metrics.selfChecked.WithLabelValues(routing.KindImageMirror, im.Name).Set(float64(im.Status.SelfChecked.Unix()))
	}
}

func (r *ImageMirrorReconciler) forget(resource routing.Resource) {
	r.tracker.Forget(resource)
	r.limiter.Forget(resource.Kind, resource.Name)
	r.readiness.Forget(resource.Kind, resource.Name)
	r.metrics.forget(resource.Kind, resource.Name)
	r.drop(resource.Name)
}

// counted indexes the reason of each failing copy, and the drifted references.
func counted(failed map[string]copyFailure, drifted []string) (map[string]kuikv1alpha1.CopyFailureReason, map[string]bool) {
	reasons := make(map[string]kuikv1alpha1.CopyFailureReason, len(failed))
	for ref, failure := range failed {
		reasons[ref] = failure.reason
	}
	driftedRefs := make(map[string]bool, len(drifted))
	for _, ref := range drifted {
		driftedRefs[ref] = true
	}
	return reasons, driftedRefs
}

// union returns the references of a and b, once each, sorted as plan.Desired sorts them.
func union(a, b []imagepath.Reference) []imagepath.Reference {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]imagepath.Reference, 0, len(a)+len(b))
	for _, ref := range slices.Concat(a, b) {
		if key := ref.String(); !seen[key] {
			seen[key] = true
			out = append(out, ref)
		}
	}
	slices.SortFunc(out, func(x, y imagepath.Reference) int { return strings.Compare(x.String(), y.String()) })
	return out
}

// mirrorCovers reports whether im routes an origin, as the webhook's routing index decides it:
// neither matched by excludeImages nor under im's own destination.
func mirrorCovers(im *kuikv1alpha1.ImageMirror) func(imagepath.Reference) bool {
	return func(origin imagepath.Reference) bool {
		return !mirrorpath.Excluded(im.Spec.ExcludeImages, origin) &&
			!mirrorpath.UnderDestination(im.Spec.Destination.Path, origin)
	}
}

// mirrorScope parses the selectors of im, and reports InvalidConfig when one does not parse.
func mirrorScope(im *kuikv1alpha1.ImageMirror) (scope, *condition.NotReady) {
	pods, err := selector(im.Spec.PodSelector)
	if err != nil {
		return scope{}, invalidConfig("podSelector", err)
	}
	namespaces, err := selector(im.Spec.NamespaceSelector)
	if err != nil {
		return scope{}, invalidConfig("namespaceSelector", err)
	}
	return scope{pods: pods, namespaces: namespaces}, nil
}

// checkSecrets reads the Secret of the manage and pull secretRefs of im, and reports
// SecretNotFound or SecretMalformed for the first one that is missing or not a
// dockerconfigjson. A credential left out is anonymous and reads nothing.
// It also reports whether copying is impossible: only the manage credential writes the
// destination, so a broken pull credential leaves Ready False and the copies running.
func (r *ImageMirrorReconciler) checkSecrets(ctx context.Context, im *kuikv1alpha1.ImageMirror) (*condition.NotReady, bool, error) {
	for _, credentials := range []*kuikv1alpha1.DestinationCredentials{im.Spec.Destination.Manage, im.Spec.Destination.Pull} {
		if credentials == nil {
			continue
		}
		_, err := r.resolver.Resolve(ctx, imagepath.Reference{}, &credentials.Auth, nil)
		var notFound *auth.ErrSecretNotFound
		var malformed *auth.ErrSecretMalformed
		manage := credentials == im.Spec.Destination.Manage
		switch {
		case err == nil:
		case errors.As(err, &notFound):
			return &condition.NotReady{Reason: kuikv1alpha1.ReasonSecretNotFound, Message: err.Error()}, manage, nil
		case errors.As(err, &malformed):
			return &condition.NotReady{Reason: kuikv1alpha1.ReasonSecretMalformed, Message: err.Error()}, manage, nil
		default:
			return nil, false, err
		}
	}
	return nil, false, nil
}

// SetupWithManager sets up the controller with the Manager. A copy or a check that ended
// asks for a reconcile of its mirror through a channel.
func (r *ImageMirrorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	wakes := make(chan event.TypedGenericEvent[*kuikv1alpha1.ImageMirror], 1024)
	r.wakeFn = func(name string) {
		select {
		case wakes <- event.TypedGenericEvent[*kuikv1alpha1.ImageMirror]{Object: &kuikv1alpha1.ImageMirror{ObjectMeta: metav1.ObjectMeta{Name: name}}}:
		default:
			// A full channel already holds reconciles enough to pick this change up.
		}
	}
	if r.StatusInterval == 0 {
		r.StatusInterval = DefaultStatusInterval
	}
	secrets, err := secretCache(mgr, r.namespace, r.secrets)
	if err != nil {
		return err
	}
	// Runs once this replica holds the lease, which is when pod events may be emitted.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		r.Elected(time.Now())
		<-ctx.Done()
		return nil
	})); err != nil {
		return err
	}

	// Pod and CR events are debounced alike (docs/v3/spec.md, "mirror: pacing the destination
	// kuik owns"): a creation or a deletion of the mirror reconciles at once, a spec change
	// StatusInterval later.
	onlyCreateDelete := predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}
	return ctrl.NewControllerManagedBy(mgr).
		For(&kuikv1alpha1.ImageMirror{}, builder.WithPredicates(onlyCreateDelete)).
		Watches(&kuikv1alpha1.ImageMirror{}, delayedUpdates(r.StatusInterval)).
		Watches(&corev1.Pod{}, delayed(r.StatusInterval, r.mirrorsSelecting)).
		Watches(&corev1.Namespace{}, delayed(r.StatusInterval, r.allMirrors)).
		WatchesRawSource(source.Kind[client.Object](secrets, &corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mirrorsNaming))).
		WatchesRawSource(source.Channel(wakes, &handler.TypedEnqueueRequestForObject[*kuikv1alpha1.ImageMirror]{})).
		WithLogConstructor(reconcileLog(mgr.GetLogger(), routing.KindImageMirror)).
		Named(imageMirrorController).
		Complete(r)
}

// delayedUpdates enqueues an ImageMirror whose spec changed, after interval.
func delayedUpdates(interval time.Duration) handler.EventHandler {
	return handler.Funcs{
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				q.AddAfter(reconcile.Request{NamespacedName: types.NamespacedName{Name: e.ObjectNew.GetName()}}, interval)
			}
		},
	}
}

// mirrorsSelecting maps a pod to the ImageMirrors that select it.
func (r *ImageMirrorReconciler) mirrorsSelecting(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: pod.Namespace}, &ns); err != nil {
		// Without the namespace labels, every mirror may select the pod.
		return r.allMirrors(ctx, obj)
	}
	var list kuikv1alpha1.ImageMirrorList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range list.Items {
		// A deleted mirror waits for the pods running its copies: it hears of them all.
		s, _ := mirrorScope(&list.Items[i])
		if s.selects(pod, ns.Labels) || !list.Items[i].DeletionTimestamp.IsZero() {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: list.Items[i].Name}})
		}
	}
	return requests
}

// allMirrors maps any object to every ImageMirror.
func (r *ImageMirrorReconciler) allMirrors(ctx context.Context, _ client.Object) []reconcile.Request {
	var list kuikv1alpha1.ImageMirrorList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for _, im := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: im.Name}})
	}
	return requests
}

// mirrorsNaming maps a Secret to the ImageMirrors whose manage or pull secretRef names it.
func (r *ImageMirrorReconciler) mirrorsNaming(ctx context.Context, obj client.Object) []reconcile.Request {
	var list kuikv1alpha1.ImageMirrorList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, im := range list.Items {
		for _, credentials := range []*kuikv1alpha1.DestinationCredentials{im.Spec.Destination.Manage, im.Spec.Destination.Pull} {
			if credentials != nil && credentials.Auth.SecretRef != nil && credentials.Auth.SecretRef.Name == obj.GetName() {
				requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: im.Name}})
				break
			}
		}
	}
	return requests
}
