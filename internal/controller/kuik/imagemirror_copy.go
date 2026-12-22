package kuik

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/auth"
	"github.com/enix/kube-image-keeper/internal/imagepath"
	"github.com/enix/kube-image-keeper/internal/mirrorpath"
	"github.com/enix/kube-image-keeper/internal/mirrorpath/plan"
	"github.com/enix/kube-image-keeper/internal/registry"
	"github.com/enix/kube-image-keeper/internal/registry/keychain"
	"github.com/enix/kube-image-keeper/internal/registry/pacing"
	"github.com/enix/kube-image-keeper/internal/routing"
	"github.com/enix/kube-image-keeper/internal/status/attribution"
)

// mirrorState is what the reconciler remembers about one ImageMirror between reconciles. None
// of it is persisted: a restart recomputes it from the destination and the pods.
type mirrorState struct {
	mu sync.Mutex
	// copied are the references copied by this process, keyed by their String form.
	copied map[string]bool
	// sources are where each owed reference is read from, keyed the same way.
	sources map[string]*copySource
	// failed is the last failure of each reference whose copy is failing.
	failed map[string]copyFailure
	// fresh are the failures observed since the last status write, which reports them.
	fresh []kuikv1alpha1.FailedImageCopy
	// queues are the hosts this mirror holds a copy queue on.
	queues map[string]bool
	// seeded is set once the memory took over what the status held before this process.
	seeded bool
	// inherited are the repositories status.repositories listed at the first reconcile of this
	// process: only those wait for its first pass, the ones it records itself never do.
	inherited map[string]bool
	// persisted is what the status counted beyond its capped lists, read back at the first
	// reconcile of this process and held until every image has a verdict again, see heldLists.
	persisted *persistedLists
	// stopping is set once the mirror is deleted: no copy starts any more. inFlight counts the
	// copies running.
	stopping bool
	inFlight int
	// deleting is set while the sweep deletes manifests by digest, or waits for the copies
	// running to end to do so: no copy starts meanwhile, so none pushes a tag of the manifest
	// between the guard and the deletion. sweepAgain is set while it waits.
	deleting   bool
	sweepAgain bool

	// present are the references the last whole destination pass found, keyed by their String
	// form; lastPass is when that pass ran, zero before the first.
	present  map[string]bool
	lastPass time.Time
	// passed is set once a whole destination pass of this process completed, never reset:
	// lastPass goes back to zero to run a pass at once, whose present still holds.
	passed bool
	// found are the live references, keyed by their String form, whose destination tag an
	// orphan entry of pendingDeletion recorded when a pod started running them: the sweep
	// listed that tag, which present does not know until the next whole pass, which forgets
	// them.
	found map[string]bool
	// retryAt is when a pass that was interrupted may run again, zero when none was: an
	// interrupted pass sets no lastPass, so without it the next reconcile would run it again.
	retryAt time.Time
	// passGeneration is the generation of the ImageMirror the last pass check saw: a new one,
	// which may fix what interrupted the pass, drops retryAt.
	passGeneration int64
	// digests are the digests the destination is known to hold each reference at, from a
	// pass or a copy: what tells a deleted manifest from a deleted tag.
	digests map[string]string
	// recopy are the references the destination lost; writeBack those whose manifest is still
	// there but whose tag of this cluster is gone.
	recopy    map[string]bool
	writeBack map[string]bool
	// lapped are the re-copies whose copy failed over a whole lap of their sources: they wait
	// for their turn like an initial copy, until they succeed or the destination holds them.
	lapped map[string]bool

	// policy is the driftPolicy the last reconcile read; rings are the hosts this mirror
	// turns a drift ring on.
	policy kuikv1alpha1.DriftPolicy
	rings  map[string]bool
	// drifted are the copied tags whose upstream digest moved away from the copy; resync
	// those Sync copies again.
	drifted map[string]driftEntry
	// checked are the tags the ring read since this process started: a restart knows no drift
	// verdict for the tags the status did not list.
	checked map[string]bool
	resync  map[string]bool
	// declaring is, for every desired reference, the pod whose pull secrets read its origin.
	declaring map[string]*corev1.Pod
	// origins is, for every desired reference, the config its origin is read with: the next
	// reconcile keeps its transport for a reference no pod declares any more.
	origins map[string]routing.Config

	// live are the references the selected pods ran at the last reconcile, nil before the
	// first one: what tells which reference lost its last pod.
	live []imagepath.Reference
	// landed are the references whose copy ended in success since the last reconcile whose
	// status was written, keyed by their String form: one whose last pod went while its copy
	// ran is released once that copy ends. A restart needs no seed: the sweep finds its tag.
	landed map[string]imagepath.Reference
	// deleteRefused is set once the destination refused a deletion in a way that lasts, as
	// unsupported or for its credential, until one succeeds; manifestRefused when that deletion
	// was by digest. refusal is how the last one was refused: a series of refusals is of one
	// kind.
	deleteRefused   bool
	manifestRefused bool
	refusal         deletionRefusal
	// refusedTries counts the tries refused since the first refusal of the series, and nextTry
	// is when the sweep tries a deletion again; refusedGeneration is the generation of the
	// mirror that last try ran at. tryNow is set once a new generation forgot the series: the
	// next pass tries at once, as a first deletion.
	refusedTries      uint
	nextTry           time.Time
	refusedGeneration int64
	tryNow            bool
	// held counts the tries of the finalizer holding the deleted mirror.
	held uint
	// waitingPods is how many live pods running its copies held the deleted mirror at the last
	// try, 0 once none does; waitingSeeded is set once it took over the count the status held
	// before this process.
	waitingPods   int
	waitingSeeded bool
}

const (
	// deletionRetryWait is how long the sweep waits after a first refusal before it tries a
	// deletion again; the wait doubles after each refused try, up to deletionRetryMaxWait.
	deletionRetryWait    = 10 * time.Second
	deletionRetryMaxWait = time.Hour
	// deleteUnauthorizedMaxWait caps the wait between 2 tries of a deletion the destination
	// refuses with a 401 or a 403, on the sweep and on a deleted mirror alike: the cap of the
	// kubelet's image pull back-off. Rights granted on the registry's side, which nothing tells
	// kuik about, are picked up within that time.
	deleteUnauthorizedMaxWait = 5 * time.Minute
)

// refusesDeletion reports whether the destination refused the last deletion made the way
// byDigest says in a way that lasts, and how. A refusal of the other way is forgotten: the mode
// changed since, and only a deletion that way can tell.
func (st *mirrorState) refusesDeletion(byDigest bool) (deletionRefusal, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.refusal, st.refusing(byDigest)
}

// refusing is refusesDeletion with st.mu held.
func (st *mirrorState) refusing(byDigest bool) bool {
	if st.manifestRefused != byDigest {
		st.deleteRefused = false
	}
	return st.deleteRefused
}

// deletionTry reports, while the destination refuses deletion the way byDigest says, when the
// sweep tries again. A new generation of the mirror forgets the refusal, a new destination or
// credential among what it may change, and makes a try due at now as a first deletion: its
// refusal is announced.
func (st *mirrorState) deletionTry(byDigest bool, now time.Time, generation int64) (time.Time, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deleteRefused && generation != st.refusedGeneration {
		st.deleteRefused, st.refusedTries, st.nextTry, st.tryNow = false, 0, time.Time{}, true
	}
	if st.tryNow {
		return now, true
	}
	if !st.refusing(byDigest) {
		return time.Time{}, false
	}
	return st.nextTry, true
}

// refuseDeletion records a deletion the destination refused at now the way refusal says, and
// returns whether it starts a series of refusals and how long the next try waits. A refusal of
// the other kind (unsupported after a refused credential, or the reverse) starts a new series:
// what the operator must do changed.
func (st *mirrorState) refuseDeletion(byDigest bool, refusal deletionRefusal, now time.Time, generation int64) (bool, time.Duration) {
	st.mu.Lock()
	defer st.mu.Unlock()
	first := !st.refusing(byDigest) || st.refusal.unauthorized != refusal.unauthorized
	if first {
		st.refusedTries = 0
	}
	st.deleteRefused, st.manifestRefused, st.refusedGeneration, st.tryNow = true, byDigest, generation, false
	st.refusal = refusal
	return first, st.retryLater(now)
}

// retryLater counts a refused try at now and returns how long the next one waits: up to
// deletionRetryMaxWait, or deleteUnauthorizedMaxWait while the destination refuses the
// credential. st.mu is held.
func (st *mirrorState) retryLater(now time.Time) time.Duration {
	maxWait := deletionRetryMaxWait
	if st.refusal.unauthorized {
		maxWait = deleteUnauthorizedMaxWait
	}
	wait := maxWait
	if st.refusedTries < 10 {
		wait = min(deletionRetryWait<<st.refusedTries, maxWait)
	}
	st.refusedTries++
	st.nextTry = now.Add(wait)
	return wait
}

// endTry closes a try of the sweep that no accepted and no refused deletion ended: the next
// one waits like after a refusal, so that a try never runs at every reconcile.
func (st *mirrorState) endTry(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.tryNow = false
	if st.deleteRefused && !now.Before(st.nextTry) {
		st.retryLater(now)
	}
}

// cleanupEnabled forgets the refusals of the destination unless enabled: a mirror that deletes
// nothing tries nothing, and the first refusal once cleanup is back is announced again.
func (st *mirrorState) cleanupEnabled(enabled bool) {
	if !enabled {
		st.acceptDeletion()
	}
}

// acceptDeletion ends a series of refusals: the destination deleted.
func (st *mirrorState) acceptDeletion() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deleteRefused, st.refusedTries, st.nextTry, st.tryNow = false, 0, time.Time{}, false
}

// pendingLeft ends a series of refusals once no deletion is pending: a pod running a tag again
// before any try may have left the last one, and with no deletion left to refuse, Ready must
// not wait for an accepted one.
func (st *mirrorState) pendingLeft(pending int) {
	if pending == 0 {
		st.acceptDeletion()
	}
}

// startDeleting lets no copy start until doneDeleting, and reports whether no copy runs
// either. When one does, the next reconcile once the last one ended runs a destination pass,
// whose sweep deletes.
func (st *mirrorState) startDeleting() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deleting = true
	st.sweepAgain = st.inFlight > 0
	return !st.sweepAgain
}

// awaitingCopies reports whether a sweep waits for the copies running to end to delete.
func (st *mirrorState) awaitingCopies() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.sweepAgain
}

// keepDeleting lets copies start again unless byDigest.
func (st *mirrorState) keepDeleting(byDigest bool) {
	if !byDigest {
		st.doneDeleting()
	}
}

// doneDeleting lets copies start again.
func (st *mirrorState) doneDeleting() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deleting, st.sweepAgain = false, false
}

// remember records live as the references of the last reconcile whose status was written,
// and forgets landed, the ended copies that reconcile released.
func (st *mirrorState) remember(live []imagepath.Reference, landed []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.live = live
	for _, key := range landed {
		delete(st.landed, key)
	}
}

// release returns the references no selected pod runs any more: those of the last remembered
// reconcile, and those whose copy ended since, which lost their last pod while it ran. The
// first reconcile of a process releases nothing: the sweep finds what fell out of use while
// it was not running. It also returns the ended copies it read, for remember to forget once
// the status is written: one ending meanwhile waits for the next reconcile.
func (st *mirrorState) release(live []imagepath.Reference) (released []imagepath.Reference, landed []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	seen := map[string]bool{}
	for _, ref := range live {
		seen[ref.String()] = true
	}
	landed = slices.Sorted(maps.Keys(st.landed))
	ended := make([]imagepath.Reference, 0, len(landed))
	for _, key := range landed {
		ended = append(ended, st.landed[key])
	}
	for _, ref := range slices.Concat(st.live, ended) {
		if key := ref.String(); !seen[key] {
			seen[key] = true
			released = append(released, ref)
		}
	}
	return released, landed
}

// foundOrphaned records refs as references whose destination tag the sweep found as an orphan.
func (st *mirrorState) foundOrphaned(refs []imagepath.Reference) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, ref := range refs {
		if st.found == nil {
			st.found = map[string]bool{}
		}
		st.found[ref.String()] = true
	}
}

// holds returns what tells whether the destination is known to hold the copy of a reference:
// the last pass found it, this process copied it since, or the sweep found its tag as an orphan
// since that pass. Until a first pass of this process
// completes, a reference of a repository a previous process listed is assumed held. Unlike
// owed, a pass run again at once after a sweep that waited for copies does not bring that
// assumption back: the pass before it already told. repository is the destination repository
// of a reference.
func (st *mirrorState) holds(repository func(imagepath.Reference) string) func(imagepath.Reference) bool {
	return func(ref imagepath.Reference) bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		key := ref.String()
		// A pass forgets what was copied before it: a copy ended since the last status write
		// is held all the same.
		_, landed := st.landed[key]
		return st.present[key] || st.copied[key] || landed || st.found[key] || (!st.passed && st.inherited[repository(ref)])
	}
}

// driftEntry is a copied tag whose upstream digest moved, as the last check saw it.
type driftEntry struct {
	upstream, copied string
	at               time.Time
	// announced is set once CopyOutOfDate was emitted for it: an entry beyond the list
	// capacity is missing from the previous status.
	announced bool
}

// copySource is the candidates an owed reference may be read from, in the order the webhook
// would offer them, and the one its next copy window tries.
type copySource struct {
	origin     imagepath.Reference
	candidates []routing.Candidate
	// alternativePods is, for each alternative, one pod declaring the reference per
	// ImageAlternative offering it: their pull secrets are part of its credentials.
	alternativePods map[string][]*corev1.Pod
	// originPod declares the reference: its pull secrets are part of the origin's
	// credentials. It is a pod the insecure declaration of the origin applies to, when the
	// origin is read over plain HTTP because of a pod declaring it.
	originPod *corev1.Pod
	next      int
	// unanswered is the last failure of the candidates tried since the first one that was not
	// a missing manifest, nil while every one answered that.
	unanswered *copyFailure
}

// host is the registry the next copy window of s reads.
func (s *copySource) host() string {
	ref, err := imagepath.Parse(s.candidates[s.next].Reference)
	if err != nil {
		return s.origin.Host
	}
	return ref.Host
}

// copyFailure is what the last attempt to copy a reference observed.
type copyFailure struct {
	reason kuikv1alpha1.CopyFailureReason
	// registry is the side that failed: the source host, or the destination host.
	registry string
	at       time.Time
	// announced is set once ImageUnrecoverable was emitted for a SourceNotFound failure: an
	// entry beyond the list capacity is missing from the previous status.
	announced bool
}

func newMirrorState() *mirrorState {
	return &mirrorState{
		copied:    map[string]bool{},
		sources:   map[string]*copySource{},
		failed:    map[string]copyFailure{},
		queues:    map[string]bool{},
		present:   map[string]bool{},
		digests:   map[string]string{},
		recopy:    map[string]bool{},
		writeBack: map[string]bool{},
		lapped:    map[string]bool{},
		rings:     map[string]bool{},
		drifted:   map[string]driftEntry{},
		checked:   map[string]bool{},
		resync:    map[string]bool{},
		declaring: map[string]*corev1.Pod{},
		landed:    map[string]imagepath.Reference{},
	}
}

// state returns the memory of the ImageMirror name, created on first use.
func (r *ImageMirrorReconciler) state(name string) *mirrorState {
	r.statesMu.Lock()
	defer r.statesMu.Unlock()
	s, ok := r.states[name]
	if !ok {
		s = newMirrorState()
		r.states[name] = s
	}
	return s
}

// owe hands the scheduler the references im still owes its destination, each in the queue of
// the host its next copy window reads, and drops the queues it no longer needs.
func (r *ImageMirrorReconciler) owe(im *kuikv1alpha1.ImageMirror, st *mirrorState, owed []imagepath.Reference, sources map[string]*copySource) {
	owner := pacing.Owner{Kind: routing.KindImageMirror, Name: im.Name}

	st.mu.Lock()
	queues := map[string][]string{}
	for _, ref := range owed {
		key := ref.String()
		source := sources[key]
		// A reference keeps the candidate it reached as long as its candidates do not change.
		if previous, ok := st.sources[key]; ok && sameCandidates(previous.candidates, source.candidates) {
			source.next, source.unanswered = previous.next, previous.unanswered
		}
		st.sources[key] = source
		queues[source.host()] = append(queues[source.host()], key)
	}
	stillOwed := make(map[string]bool, len(owed))
	for _, ref := range owed {
		stillOwed[ref.String()] = true
	}
	for key := range st.sources {
		if !stillOwed[key] {
			delete(st.sources, key)
		}
	}
	st.queues = map[string]bool{}
	for host := range queues {
		st.queues[host] = true
	}
	recopy, lapped := maps.Clone(st.recopy), maps.Clone(st.lapped)
	st.mu.Unlock()

	set := make(map[string]pacing.CopyQueue, len(queues))
	for host, refs := range queues {
		// A lost copy is an availability hole pods may be routed to right now; an initial
		// copy is background work. A tag written back over a manifest still there is not
		// lost: it waits for its turn.
		slices.SortFunc(refs, func(a, b string) int {
			if recopy[a] != recopy[b] {
				if recopy[a] {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		first := slices.DeleteFunc(slices.Clone(refs), func(ref string) bool { return !recopy[ref] || lapped[ref] })
		set[host] = pacing.CopyQueue{Refs: refs, First: first, Copier: mirrorCopier{r: r, name: im.Name, host: host}}
	}
	// All the queues at once: a reference moving to another host keeps its backoff.
	r.scheduler.SetCopyQueues(owner, set)
}

// setSources records, for every desired reference, the pod whose pull secrets read it and the
// config its origin is read with, for the drift checks.
func (st *mirrorState) setSources(sources map[string]*copySource) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.declaring = map[string]*corev1.Pod{}
	st.origins = map[string]routing.Config{}
	for ref, source := range sources {
		st.declaring[ref] = source.originPod
		if i := slices.IndexFunc(source.candidates, func(c routing.Candidate) bool { return c.Resource == nil }); i >= 0 {
			st.origins[ref] = source.candidates[i].Config
		}
	}
}

// sameCandidates reports whether a and b read the same references over the same transports: a
// candidate a copy failed to read over HTTPS is read again once it is declared insecure.
func sameCandidates(a, b []routing.Candidate) bool {
	return slices.EqualFunc(a, b, sameCandidate)
}

// sameCandidate reports whether x and y read the same reference over the same transport.
func sameCandidate(x, y routing.Candidate) bool {
	return x.Reference == y.Reference && x.Config.Insecure == y.Config.Insecure
}

// originTransports tells, for every desired reference of the last reconcile, whether its origin
// was read over plain HTTP.
func (st *mirrorState) originTransports() map[string]bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	transports := make(map[string]bool, len(st.origins))
	for ref, config := range st.origins {
		transports[ref] = config.Insecure
	}
	return transports
}

func alternativeKey(c routing.Candidate) string {
	config, _ := json.Marshal(c.Config)
	return c.Reference + "\x00" + string(config)
}

// copySources lists, for every desired reference of im, the candidates it may be read from:
// the origin, then each ImageAlternative entry covering it, in their order at admission. An
// origin matching an entry marked unavailable goes last, as at admission. A reference pods
// declare takes the ImageAlternatives applying to any of them. previous tells whether the
// origin of each desired reference of the last reconcile was read over plain HTTP.
func (r *ImageMirrorReconciler) copySources(ctx context.Context, desired []imagepath.Reference, pods []*corev1.Pod, previous map[string]bool) (map[string]*copySource, error) {
	var alternatives kuikv1alpha1.ImageAlternativeList
	if err := r.List(ctx, &alternatives); err != nil {
		return nil, err
	}
	index := routing.NewIndex(alternatives.Items, nil)
	everyPod := routing.NewIndex(unscoped(alternatives.Items), nil)
	unavailable := unavailableEntries(alternatives.Items)
	everyDeclaring := map[string][]*corev1.Pod{}
	for _, pod := range pods {
		for _, c := range containersOf(pod) {
			everyDeclaring[c] = append(everyDeclaring[c], pod)
		}
	}
	namespaceLabels, err := r.namespaceLabels(ctx)
	if err != nil {
		return nil, err
	}

	scopes := make([]scope, len(alternatives.Items))
	offered := make([]*routing.Index, len(alternatives.Items))
	for i := range alternatives.Items {
		scopes[i], _ = newScope(&alternatives.Items[i])
		offered[i] = routing.NewIndex(unscoped(alternatives.Items[i:i+1]), nil)
	}

	opts := routing.Options{ClusterID: r.clusterID}
	sources := make(map[string]*copySource, len(desired))
	for _, ref := range desired {
		declarers := everyDeclaring[ref.String()]
		matched := declarers
		var originPod *corev1.Pod
		if len(declarers) == 0 {
			matched = []*corev1.Pod{{}}
		} else {
			originPod = declarers[0]
		}
		var applying []kuikv1alpha1.ImageAlternative
		alternativePods := map[string][]*corev1.Pod{}
		for i, ia := range alternatives.Items {
			j := slices.IndexFunc(matched, func(p *corev1.Pod) bool { return scopes[i].selects(p, namespaceLabels[p.Namespace]) })
			if j < 0 {
				continue
			}
			applying = append(applying, ia)
			for _, c := range offered[i].Candidates(routing.Request{Image: ref}, opts).Candidates {
				if c.Resource == nil || marked(unavailable, c) {
					continue
				}
				key := alternativeKey(c)
				if !slices.Contains(alternativePods[key], matched[j]) {
					alternativePods[key] = append(alternativePods[key], matched[j])
				}
			}
		}
		merged := routing.NewIndex(unscoped(applying), nil)
		candidates := slices.DeleteFunc(merged.Candidates(routing.Request{Image: ref}, opts).Candidates, func(c routing.Candidate) bool {
			return c.Resource != nil && len(alternativePods[alternativeKey(c)]) == 0
		})
		if !slices.ContainsFunc(candidates, func(c routing.Candidate) bool { return c.Reference == ref.String() }) {
			candidates = append(candidates, routing.Candidate{Reference: ref.String()})
		}
		// One copy serves every pod declaring the image: the origin is read over plain HTTP when
		// an ImageAlternative applying to any of them declares it so. A reference no pod declares
		// any more keeps the transport the previous reconcile read it with while an
		// ImageAlternative still declares its origin insecure, whatever its selectors; one the
		// previous reconcile did not know, after a restart, takes it from every ImageAlternative,
		// whatever its selectors. Read over plain HTTP for a pod, the origin is read with the pull
		// secrets of that pod: those of a pod the declaration does not apply to never cross plain
		// HTTP.
		if i := slices.IndexFunc(candidates, func(c routing.Candidate) bool { return c.Resource == nil }); i >= 0 {
			insecure := false
			for _, p := range declarers {
				scoped := routing.Request{Image: ref, PodLabels: p.Labels, NamespaceLabels: namespaceLabels[p.Namespace]}
				if index.OriginConfig(scoped).Insecure {
					insecure, originPod = true, p
					break
				}
			}
			if len(declarers) == 0 {
				insecure = everyPod.OriginConfig(routing.Request{Image: ref}).Insecure
				if was, ok := previous[ref.String()]; ok {
					insecure = insecure && was
				}
			}
			candidates[i].Config.Insecure = insecure
		}
		// At admission an Always alternative comes before the origin; a copy reads the
		// origin first, unless an entry marked unavailable sent it last.
		if !slices.ContainsFunc(matched, func(p *corev1.Pod) bool {
			return demoted(alternatives.Items, unavailable, ref, p, namespaceLabels[p.Namespace])
		}) {
			if i := slices.IndexFunc(candidates, func(c routing.Candidate) bool { return c.Resource == nil }); i > 0 {
				origin := candidates[i]
				candidates = slices.Insert(slices.Delete(candidates, i, i+1), 0, origin)
			}
		}
		sources[ref.String()] = &copySource{origin: ref, candidates: candidates, alternativePods: alternativePods, originPod: originPod}
	}
	return sources, nil
}

// unavailableEntries indexes the entries marked unavailable by the name of their resource. The
// webhook still probes them, last; a copy never reads them. An origin matching one stays a
// candidate, which the candidate list already puts last.
func unavailableEntries(alternatives []kuikv1alpha1.ImageAlternative) *imagepath.Trie[string] {
	trie := imagepath.NewTrie[string]()
	for _, ia := range alternatives {
		for _, entry := range ia.Spec.Alternatives {
			if !entry.Unavailable {
				continue
			}
			if path, kind, err := imagepath.ValidateEntry(entry.Repository, entry.RepositoryGroup); err == nil {
				trie.Insert(path, kind, ia.Name)
			}
		}
	}
	return trie
}

// demoted reports whether origin matches an entry marked unavailable of an ImageAlternative
// applying to pod, the rule that sends the origin last at admission.
func demoted(alternatives []kuikv1alpha1.ImageAlternative, unavailable *imagepath.Trie[string], origin imagepath.Reference, pod *corev1.Pod, namespaceLabels map[string]string) bool {
	for _, m := range unavailable.Match(origin) {
		for i := range alternatives {
			if alternatives[i].Name != m.Value {
				continue
			}
			// A selector that does not parse leaves an empty scope, which selects nothing.
			if s, _ := newScope(&alternatives[i]); s.selects(pod, namespaceLabels) {
				return true
			}
		}
	}
	return false
}

// marked reports whether c is an alternative its own resource marks unavailable.
func marked(unavailable *imagepath.Trie[string], c routing.Candidate) bool {
	ref, err := imagepath.Parse(c.Reference)
	if err != nil {
		return false
	}
	for _, m := range unavailable.Match(ref) {
		if m.Value == c.Resource.Name {
			return true
		}
	}
	return false
}

// namespaceLabels maps every namespace to its labels.
func (r *ImageMirrorReconciler) namespaceLabels(ctx context.Context) (map[string]map[string]string, error) {
	var namespaces corev1.NamespaceList
	if err := r.List(ctx, &namespaces); err != nil {
		return nil, err
	}
	labels := make(map[string]map[string]string, len(namespaces.Items))
	for _, ns := range namespaces.Items {
		labels[ns.Name] = ns.Labels
	}
	return labels, nil
}

// mirrorCopier copies the references one ImageMirror owes, one per window of host.
type mirrorCopier struct {
	r    *ImageMirrorReconciler
	name string
	host string
}

// Copy reads ref from the candidate its window is for and writes it to the destination. A
// candidate that does not answer hands ref to the next one, whose own host's window reads it.
// It returns an error when the attempt failed, so that the scheduler backs ref off: the
// destination failed, every candidate failed over a lap, or the mirror could not be prepared
// for the write. A hand-over to the next candidate, a copy, and a window with nothing to do
// return no error but their outcome, which the scheduler counts the window under; it reads no
// outcome beside an error.
func (c mirrorCopier) Copy(ctx context.Context, ref string) (pacing.CopyOutcome, error) {
	r := c.r
	log := resourceLog(logf.FromContext(ctx), routing.KindImageMirror, c.name).WithValues("image", ref, "registry", c.host)
	st := r.state(c.name)
	st.mu.Lock()
	source, ok := st.sources[ref]
	// A window of a host reads that host only: a reference handed to a candidate elsewhere
	// waits for a window there, once the next reconcile moved it to that queue.
	// A copy waiting on the sweep's deletions by digest takes the next window.
	if !ok || source.host() != c.host || (st.copied[ref] && !st.resync[ref]) || st.stopping || st.deleting {
		st.mu.Unlock()
		return pacing.NothingDue, nil
	}
	candidate := source.candidates[source.next]
	// The finalizer of a deleted mirror waits for the copies running.
	st.inFlight++
	st.mu.Unlock()
	// Deferred first, run last: the reconcile it wakes sees the copy ended.
	defer func() {
		if st.ended() {
			r.wake(c.name)
		}
	}()

	var im kuikv1alpha1.ImageMirror
	if err := r.Get(ctx, types.NamespacedName{Name: c.name}, &im); err != nil {
		if err = client.IgnoreNotFound(err); err != nil {
			log.Info("Failed to read ImageMirror", "error", err.Error())
		}
		// A mirror that is gone owes nothing more.
		return pacing.NothingDue, err
	}
	// A deleted mirror copies nothing more: its finalizer deletes what it already wrote.
	if !im.DeletionTimestamp.IsZero() {
		return pacing.NothingDue, nil
	}
	defer r.wake(c.name)

	pods := []*corev1.Pod{source.originPod}
	if candidate.Resource != nil {
		pods = source.alternativePods[alternativeKey(candidate)]
	}
	sourceEndpoint, err := r.sourceEndpoint(ctx, candidate, pods...)
	if err == nil {
		_, err = r.registry.CheckCopySource(ctx, sourceEndpoint)
	}
	if err != nil {
		reason := sourceFailureReason(err)
		log.V(1).Info("Skipped copy source", "candidate", candidate.Reference, "reason", reason, "error", err.Error())
		st.mu.Lock()
		defer st.mu.Unlock()
		return pacing.HandedOver, r.giveWay(st, ref, candidate, reason, c.host)
	}

	destination := destinationRepository(&im, source.origin, r.clusterID)
	// The registry offers no way to list the repositories a client populated: the one that
	// is not recorded before its first push is never swept.
	if err := r.recordRepository(ctx, &im, destination); err != nil {
		log.Info("Failed to record the destination repository of ImageMirror", "error", err.Error())
		return pacing.NothingDue, err
	}
	manage, err := r.manageAuth(ctx, &im)
	if err != nil {
		log.Info("Failed to read the destination credentials of ImageMirror", "error", err.Error())
		return pacing.NothingDue, err
	}
	destinationEndpoint := registry.Endpoint{Reference: destination, Insecure: im.Spec.Destination.Insecure, Auth: manage(destination)}
	started := time.Now()
	digest, err := r.registry.Copy(ctx, sourceEndpoint, destinationEndpoint, mirrorpath.Tags(source.origin, r.clusterID))
	took := time.Since(started)

	st.mu.Lock()
	defer st.mu.Unlock()
	if err != nil {
		reason := kuikv1alpha1.CopyDestinationUnreachable
		copyErr, ok := errors.AsType[*registry.CopyError](err)
		if ok {
			reason = copyErr.Reason
		}
		log.V(1).Info("Failed to copy image", "candidate", candidate.Reference, "reason", reason, "error", err.Error())
		if ok && !copyErr.Destination {
			// The source answered its check but failed the copy: like a source that does not
			// answer, it gives way to the next one rather than being read again next window.
			return pacing.HandedOver, r.giveWay(st, ref, candidate, reason, c.host)
		}
		host, _, _ := strings.Cut(destination, "/")
		st.fail(ref, copyFailure{reason: reason, registry: host, at: r.clock.Now()})
		st.lapped[ref] = true
		return pacing.NothingDue, err
	}
	delete(st.failed, ref)
	st.copied[ref] = true
	st.landed[ref] = source.origin
	st.digests[ref] = digest.String()
	// The sources a reconcile set during the copy, not the one it started from.
	if current, ok := st.sources[ref]; ok {
		current.next, current.unanswered = 0, nil
	}
	observe := r.config.Load().Metrics.CopyDuration
	switch {
	case st.writeBack[ref]:
		// The manifest was there: only this cluster's tag was written back, nothing was lost.
	case st.recopy[ref]:
		r.recorder.Eventf(&im, nil, corev1.EventTypeWarning, "ImageRecopied", "Copy",
			"Copied %s to %s again: something outside kuik deleted it from the destination", ref, destination)
		r.metrics.copied(routing.KindImageMirror, c.name, copyRecopy, took, observe)
	case st.resync[ref]:
		r.recorder.Eventf(&im, nil, corev1.EventTypeNormal, "ImageResynced", "Copy",
			"Moved the tag of %s at %s onto the upstream's new digest %s", ref, destination, digest)
		r.metrics.copied(routing.KindImageMirror, c.name, copyResync, took, observe)
	default:
		r.recorder.Eventf(&im, nil, corev1.EventTypeNormal, "ImageCopied", "Copy", "Copied %s to %s", ref, destination)
		r.metrics.copied(routing.KindImageMirror, c.name, copyInitial, took, observe)
	}
	delete(st.recopy, ref)
	delete(st.lapped, ref)
	delete(st.writeBack, ref)
	delete(st.resync, ref)
	delete(st.drifted, ref)
	return pacing.Copied, nil
}

// giveWay hands ref to the candidate after the one on host that failed with reason, whose
// own host's window reads it. Once every candidate failed, the lap is recorded as one
// failure: SourceNotFound when each one lacked the manifest, the reason of the last one that
// failed otherwise, since a source that failed may still hold it. It returns that failure as
// an error, nil while a candidate is left to try. st.mu is held.
func (r *ImageMirrorReconciler) giveWay(st *mirrorState, ref string, tried routing.Candidate, reason kuikv1alpha1.CopyFailureReason, host string) error {
	// A reconcile during the attempt replaced the sources: the current one is moved on, unless
	// its candidates changed meanwhile and it no longer stands on the one tried.
	source, ok := st.sources[ref]
	if !ok || !sameCandidate(source.candidates[source.next], tried) {
		return nil
	}
	// A lap over the candidates starts again from the first one, after a success too.
	if source.next == 0 {
		source.unanswered = nil
	}
	if reason != kuikv1alpha1.CopySourceNotFound {
		source.unanswered = &copyFailure{reason: reason, registry: host}
	}
	source.next++
	if source.next < len(source.candidates) {
		return nil
	}
	failure := copyFailure{reason: kuikv1alpha1.CopySourceNotFound, registry: source.origin.Host}
	if source.unanswered != nil {
		failure = *source.unanswered
	}
	failure.at = r.clock.Now()
	source.next, source.unanswered = 0, nil
	st.fail(ref, failure)
	st.lapped[ref] = true
	return fmt.Errorf("every source of the copy failed: %s", failure.reason)
}

// sourceFailureReason maps the failure to read a copy source to a copy reason: SourceNotFound
// for a missing manifest, the check's own reason for credentials or quota, SourceUnreachable
// for anything else.
func sourceFailureReason(err error) kuikv1alpha1.CopyFailureReason {
	checkErr, ok := errors.AsType[*registry.CheckError](err)
	if !ok {
		return kuikv1alpha1.CopySourceUnreachable
	}
	switch checkErr.Reason {
	case kuikv1alpha1.CheckManifestNotFound:
		return kuikv1alpha1.CopySourceNotFound
	case kuikv1alpha1.CheckUnauthorized:
		return kuikv1alpha1.CopyUnauthorized
	case kuikv1alpha1.CheckQuotaExceeded:
		return kuikv1alpha1.CopyQuotaExceeded
	case kuikv1alpha1.CheckUnreachable:
		return kuikv1alpha1.CopySourceUnreachable
	default:
		return kuikv1alpha1.CopySourceUnreachable
	}
}

// ended counts a copy out of the running ones, and reports whether it was the last one a sweep
// waited for: its destination pass is then due at once.
func (st *mirrorState) ended() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.inFlight--
	if st.inFlight > 0 || !st.sweepAgain {
		return false
	}
	st.sweepAgain = false
	st.lastPass = time.Time{}
	st.retryAt = time.Time{}
	return true
}

// seed takes over, on the first reconcile of a process, the failing copies the status of im
// holds, as announced already: a restart keeps their since, their count and their events.
// It reports whether this call was the one that seeded.
func (st *mirrorState) seed(im *kuikv1alpha1.ImageMirror) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.seeded {
		return false
	}
	st.seeded = true
	st.inherited = make(map[string]bool, len(im.Status.Repositories))
	for _, repository := range im.Status.Repositories {
		st.inherited[repository] = true
	}
	// A restart reads back only the capped lists: the entries they left out are known by
	// their count alone.
	var held persistedLists
	if out := im.Status.Truncated["failedImageCopies"]; out > 0 {
		held.failedTotal = int32(len(im.Status.FailedImageCopies)) + out
	}
	if out := im.Status.Truncated["driftedImages"]; out > 0 {
		held.driftedTotal = int32(len(im.Status.DriftedImages)) + out
	}
	if im.Status.Images != nil && im.Status.Images.Copy != nil {
		if held.failedTotal > 0 {
			held.missingSource = im.Status.Images.Copy.MissingSource
		}
		if held.driftedTotal > 0 {
			held.drifted = im.Status.Images.Copy.Drifted
		}
	}
	if held != (persistedLists{}) {
		st.persisted = &held
	}
	for _, e := range im.Status.FailedImageCopies {
		at := e.Since.Time
		if e.LastAttempt != nil {
			at = e.LastAttempt.Time
		}
		st.failed[e.Ref] = copyFailure{reason: e.Reason, registry: failedRegistry(im, e), at: at, announced: true}
	}
	for _, e := range im.Status.DriftedImages {
		st.drifted[e.Ref] = driftEntry{upstream: e.UpstreamDigest, copied: e.CopiedDigest, at: e.Since.Time, announced: true}
		// The ring re-reads only a tag whose copy is known: an interrupted first pass would
		// otherwise drop the drift. The next whole pass overwrites it.
		if _, ok := st.digests[e.Ref]; !ok {
			st.digests[e.Ref] = e.CopiedDigest
		}
	}
	// A refusal the status reports was announced already: its try is due at the first pass,
	// which emits nothing if refused again. Its message tells the way the refused deletion was
	// made: a refusal of the other way is forgotten, so the first refusal of the way the spec
	// says now is announced. Its reason tells the kind of the refusal, and its message the HTTP
	// status of a refused credential: Ready stays as it is until the next try answers. With
	// nothing pending deletion there is nothing to refuse: Ready is recomputed, a refusal whose
	// accepted deletion lost its status write included.
	ready := meta.FindStatusCondition(im.Status.Conditions, kuikv1alpha1.ConditionReady)
	if im.Spec.Cleanup.IsEnabled() && len(im.Status.PendingDeletion) > 0 && ready != nil && ready.Status == metav1.ConditionFalse &&
		(ready.Reason == kuikv1alpha1.ReasonRegistryDeleteUnsupported || ready.Reason == kuikv1alpha1.ReasonRegistryDeleteUnauthorized) {
		// The generation Ready observed: a spec changed since starts a new series at once.
		st.deleteRefused, st.refusedGeneration = true, ready.ObservedGeneration
		st.manifestRefused = strings.HasPrefix(ready.Message, manifestRefusal)
		st.refusal = deletionRefusal{}
		if ready.Reason == kuikv1alpha1.ReasonRegistryDeleteUnauthorized {
			st.refusal = deletionRefusal{unauthorized: true, status: refusedStatus(ready.Message)}
		}
	}
	return true
}

// failedRegistry is the side a failure of the status names: the destination for a push, the
// source otherwise. The status does not record which side refused a credential or a quota:
// the source is assumed until the next attempt tells.
func failedRegistry(im *kuikv1alpha1.ImageMirror, e kuikv1alpha1.FailedImageCopy) string {
	ref := e.Ref
	if e.Reason == kuikv1alpha1.CopyPushRejected || e.Reason == kuikv1alpha1.CopyDestinationUnreachable {
		ref = im.Spec.Destination.Path
	}
	host, _, _ := strings.Cut(ref, "/")
	return host
}

// fail records failure for ref, reported at the next status write. st.mu is held.
func (st *mirrorState) fail(ref string, failure copyFailure) {
	if previous, ok := st.failed[ref]; ok && previous.reason == failure.reason {
		failure.announced = previous.announced
	}
	st.failed[ref] = failure
	st.fresh = append(st.fresh, kuikv1alpha1.FailedImageCopy{Ref: ref, Reason: failure.reason})
}

// sourceEndpoint is candidate with the credentials a node would pull it with, then
// fallbackAuth: its entry's auth, the pull secrets of pods, the most specific fallbackAuth
// entry, then anonymous.
func (r *ImageMirrorReconciler) sourceEndpoint(ctx context.Context, candidate routing.Candidate, pods ...*corev1.Pod) (registry.Endpoint, error) {
	ref, err := imagepath.Parse(candidate.Reference)
	if err != nil {
		return registry.Endpoint{}, err
	}
	creds, err := r.sourceResolver.Resolve(ctx, ref, candidate.Config.Auth, pods...)
	if err != nil {
		return registry.Endpoint{}, err
	}
	return registry.Endpoint{Reference: candidate.Reference, Insecure: candidate.Config.Insecure, Auth: authenticators(candidate.Reference, creds)}, nil
}

// manageAuth reads the credential im writes its destination with, and returns the
// authenticators it offers for a destination reference: none when im has no credential.
func (r *ImageMirrorReconciler) manageAuth(ctx context.Context, im *kuikv1alpha1.ImageMirror) (func(ref string) []authn.Authenticator, error) {
	if im.Spec.Destination.Manage == nil {
		return func(string) []authn.Authenticator { return nil }, nil
	}
	creds, err := r.resolver.Resolve(ctx, imagepath.Reference{}, &im.Spec.Destination.Manage.Auth, nil)
	if err != nil {
		return nil, err
	}
	// Looked up per reference, as the kubelet does for the image it pulls: destination.path
	// alone, with its trailing slash, is no reference the keyring can match.
	return func(ref string) []authn.Authenticator { return authenticators(ref, creds) }, nil
}

// authenticators turns resolved credentials into the authenticators to try for image, in
// order. A pending provider or a malformed Secret yields nothing.
func authenticators(image string, creds []auth.Credential) []authn.Authenticator {
	var auths []authn.Authenticator
	for _, cred := range creds {
		if cred.Pending || len(cred.Secrets) == 0 {
			continue
		}
		found, err := keychain.Authenticators(image, cred.Secrets)
		if err != nil {
			continue
		}
		auths = append(auths, found...)
	}
	return auths
}

// recordRepository adds repository to the status.repositories of im, unless listed already.
// The reconcile writes the same status, so a conflict reads the mirror again and retries.
func (r *ImageMirrorReconciler) recordRepository(ctx context.Context, im *kuikv1alpha1.ImageMirror, repository string) error {
	// Listed already in the mirror the copy read: the common case costs no read.
	if slices.Contains(im.Status.Repositories, repository) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, client.ObjectKeyFromObject(im), im); err != nil {
			return err
		}
		if slices.Contains(im.Status.Repositories, repository) {
			return nil
		}
		patch := client.MergeFromWithOptions(im.DeepCopy(), client.MergeFromWithOptimisticLock{})
		im.Status.Repositories = append(im.Status.Repositories, repository)
		slices.Sort(im.Status.Repositories)
		return r.Status().Patch(ctx, im, patch)
	})
}

// containersOf returns the origins of the routed containers of pod, normalised.
func containersOf(pod *corev1.Pod) []string {
	var origins []string
	for _, c := range attribution.Containers(pod) {
		if ref, err := imagepath.Parse(c.Origin); err == nil {
			origins = append(origins, ref.String())
		}
	}
	return origins
}

// liveImages returns the live images of the routed containers of pods, normalised.
func liveImages(pods []*corev1.Pod) []string {
	var images []string
	for _, pod := range pods {
		for _, c := range attribution.Containers(pod) {
			images = append(images, c.Image)
		}
	}
	return images
}

// owed are the references of desired the destination is not known to hold yet. A reference
// the last pass found counts as held only in a repository status.repositories lists: an
// unlisted one would never be swept, so it is copied again, which records it. Until a first
// pass of this process completes, a reference of a repository a previous process listed
// waits for it: copying it blind could move a tag driftPolicy Warn keeps. A repository this
// process recorded holds only what it copied, which it knows: it never waits. A tag Sync
// resyncs is owed again whatever the destination holds. repository is the destination
// repository of a reference, listed the repositories status.repositories lists.
func (st *mirrorState) owed(desired []imagepath.Reference, repository func(imagepath.Reference) string, listed []string) []imagepath.Reference {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(desired), func(ref imagepath.Reference) bool {
		key, repo := ref.String(), repository(ref)
		held := st.present[key] || (st.lastPass.IsZero() && st.inherited[repo])
		return !st.resync[key] && (st.copied[key] || (held && slices.Contains(listed, repo)))
	})
}

// copying are the references of desired the mirror may copy: the live ones, and the retained
// ones the destination is known to have held, lost or resynced since. A retained reference is
// never copied for the first time: no selected pod runs it, so nothing would pull the copy.
func (st *mirrorState) copying(desired, live []imagepath.Reference) []imagepath.Reference {
	running := make(map[string]bool, len(live))
	for _, ref := range live {
		running[ref.String()] = true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(desired), func(ref imagepath.Reference) bool {
		key := ref.String()
		return !running[key] && !st.recopy[key] && !st.writeBack[key] && !st.resync[key]
	})
}

// persistedLists is what a status counted beyond the entries of its capped lists.
type persistedLists struct {
	// failedTotal and driftedTotal are the entries of failedImageCopies and driftedImages, those
	// listed and those left out, while the list was truncated, zero otherwise.
	failedTotal, driftedTotal int32
	// missingSource and drifted are the counts of images.copy, kept while their list is truncated.
	missingSource, drifted int32
}

// heldLists returns what the status persisted beyond its lists, and how many of the references
// have no verdict yet: only those can account for it. A copy has its verdict once the
// destination holds the reference, the mirror copied it or its copy fails; a drift check has
// its verdict once the ring read the upstream tag or the tag is drifted. Copies are counted over
// copying, drift checks over desired, as the rings also read retained tags. checked, failing and
// drifting are taken with the lists this reconcile reports, so the verdicts are counted against
// the same snapshot as the lists. Each list forgets what it holds once its own verdicts are in.
func (st *mirrorState) heldLists(policy kuikv1alpha1.DriftPolicy, desired, copying []imagepath.Reference,
	present, copied, checked, failing, drifting map[string]bool) (held persistedLists, copyUnknown, driftUnknown int32, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.persisted == nil {
		return persistedLists{}, 0, 0, false
	}
	mayCopy := make(map[string]bool, len(copying))
	for _, ref := range copying {
		key := ref.String()
		mayCopy[key] = true
		if !present[key] && !copied[key] && !failing[key] {
			copyUnknown++
		}
	}
	// A reference the ring reads only while a drift policy turns it on, and only by its tag. The
	// policy is the spec's: st.policy stays empty while the mirror is blocked.
	if policy == kuikv1alpha1.DriftPolicyWarn || policy == kuikv1alpha1.DriftPolicySync {
		for _, ref := range desired {
			key := ref.String()
			// A retained tag the ring may read: its digest is known, or no pass looked yet.
			ringable := mayCopy[key] || st.digests[key] != "" || !st.passed
			if ringable && ref.Tag != "" && ref.Digest == "" && !failing[key] && !drifting[key] && !checked[key] {
				driftUnknown++
			}
		}
	}
	// A list the status did not truncate has nothing to hold.
	if st.persisted.failedTotal == 0 {
		copyUnknown = 0
	}
	if st.persisted.driftedTotal == 0 {
		driftUnknown = 0
	}
	// Each list forgets what it holds once its own verdicts are in: an image added later has
	// nothing to do with what the status counted.
	if copyUnknown == 0 {
		st.persisted.failedTotal, st.persisted.missingSource = 0, 0
	}
	if driftUnknown == 0 {
		st.persisted.driftedTotal, st.persisted.drifted = 0, 0
	}
	if *st.persisted == (persistedLists{}) {
		st.persisted = nil
		return persistedLists{}, 0, 0, false
	}
	return *st.persisted, copyUnknown, driftUnknown, true
}

// anomalies are snapshots of the failing copies and of the drifted tags.
func (st *mirrorState) anomalies() (map[string]copyFailure, []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return maps.Clone(st.failed), slices.Sorted(maps.Keys(st.drifted))
}

// verdicts are snapshots of the references the last pass found and of those copied since.
func (st *mirrorState) verdicts() (present, copied map[string]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return maps.Clone(st.present), maps.Clone(st.copied)
}

// reportFailures returns the failedImageCopies of im: one entry per desired reference whose
// copy is failing, since kept from the previous status. It emits the events of the failures
// observed since the last report: ImageCopyFailed coalesced per reason, and ImageUnrecoverable
// for a reference no source can supply any more.
func (r *ImageMirrorReconciler) reportFailures(im *kuikv1alpha1.ImageMirror, st *mirrorState, desired []imagepath.Reference) []kuikv1alpha1.FailedImageCopy {
	st.mu.Lock()
	defer st.mu.Unlock()

	previous := map[string]kuikv1alpha1.FailedImageCopy{}
	for _, e := range im.Status.FailedImageCopies {
		previous[e.Ref] = e
	}
	wanted := map[string]bool{}
	for _, ref := range desired {
		wanted[ref.String()] = true
	}

	var entries []kuikv1alpha1.FailedImageCopy
	for ref, failure := range st.failed {
		if !wanted[ref] {
			delete(st.failed, ref)
			continue
		}
		// Status times are written to the second: a finer one would differ from its own
		// read-back and rewrite the status on every reconcile.
		at := metav1.NewTime(failure.at).Rfc3339Copy()
		entry := kuikv1alpha1.FailedImageCopy{Ref: ref, Reason: failure.reason, Since: at, LastAttempt: &at}
		if p, ok := previous[ref]; ok {
			entry.Since = p.Since
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b kuikv1alpha1.FailedImageCopy) int {
		return cmp.Or(a.Since.Compare(b.Since.Time), cmp.Compare(a.Ref, b.Ref))
	})

	// A reference failing on several windows since the last report counts once, with its
	// last reason.
	fresh := map[string]kuikv1alpha1.FailedImageCopy{}
	for _, f := range st.fresh {
		fresh[f.Ref] = f
	}
	st.fresh = nil
	coalesced := slices.SortedFunc(maps.Values(fresh), func(a, b kuikv1alpha1.FailedImageCopy) int { return cmp.Compare(a.Ref, b.Ref) })
	for _, event := range plan.CopyFailureEvents(coalesced) {
		r.recorder.Eventf(im, nil, corev1.EventTypeWarning, "ImageCopyFailed", "Copy", "%s", event.Message)
	}
	for _, f := range coalesced {
		failure, ok := st.failed[f.Ref]
		if !ok || failure.reason != kuikv1alpha1.CopySourceNotFound || failure.announced {
			continue
		}
		if previous[f.Ref].Reason != kuikv1alpha1.CopySourceNotFound {
			r.recorder.Eventf(im, nil, corev1.EventTypeWarning, "ImageUnrecoverable", "Copy",
				"No source can supply %s any more; pods still running it do so from a node cache", f.Ref)
		}
		failure.announced = true
		st.failed[f.Ref] = failure
	}
	return entries
}
