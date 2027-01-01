---
description: The events, Prometheus metrics and logs kuik emits, what each one means and how to read them.
---

# Events, metrics and logs

kuik reports on four channels besides the status of its resources:

| Channel | Holds | Read it with |
| ------- | ----- | ------------ |
| [Pod annotations](./crds.md#what-the-webhook-records-on-a-pod) | what the webhook decided for each container of a pod | `kubectl get pod -o yaml` |
| [Events](#events) | the moment something changed, on the object you will inspect | `kubectl describe`, `kubectl get events` |
| [Metrics](#metrics) | the status aggregates over time, and the anomalies as series | Prometheus |
| [Logs](#logs) | every decision of a process, every deletion, and the detail behind them at `debug` | `kubectl logs`, [hl](#reading-the-logs) |

Events expire after the API server's `event-ttl` (1 hour by default): they are not an audit
log. The [logs](#logs) are, once a log pipeline keeps them: a pod's own logs go with it. Alert on
the metrics.

## Events

### On a pod

The reconciler emits these on the pod they concern, where `kubectl describe pod` shows them
next to the pull error they explain.

| Reason | Type | Emitted when |
| ------ | ---- | ------------ |
| `ImageFallback` | Normal | Under `rewritePolicy: OnFailure`, the original did not answer and an alternative did. The message names the original, the reference kuik placed and the resource that supplied it. `Always` rewrites emit nothing: they are the steady state |
| `NoAlternativeAvailable` | Warning | The original did not answer and no candidate did either. The pod is left as it is and may still start from the node's cache. One event per container, naming every resource that offered a candidate |
| `RewriteConceded` | Warning | Another mutating webhook replaced the reference kuik had placed, and kuik stood down. Two components dispute one field: narrow the scope of one of them |
| `RewriteStale` | Warning | A container kuik had rewritten was edited after admission (`kubectl set image` on the pod, a controller patching it). The record no longer describes what runs. Roll the workload to send it back through admission |

`ImageFallback`, `NoAlternativeAvailable` and `RewriteConceded` go only to pods created after
the reconciler acquired its lease, so a restart or a leader change does not announce every
live pod again. `RewriteStale` fires once, when the rewrite goes stale, whenever the pod was
created.

### On a resource

| Reason | Type | Emitted when |
| ------ | ---- | ------------ |
| `ResourceNotReady` | Warning | The `Ready` condition goes `False`. The message carries its reason: `InvalidConfig`, `SecretNotFound`, `SecretMalformed`, and on an `ImageMirror` whose destination refuses tag deletion, or manifest deletion under `cleanup.deleteByDigest`, `RegistryDeleteUnsupported`, or `RegistryDeleteUnauthorized` when it answers the deletion 401 or 403 |
| `ResourceReady` | Normal | `Ready` goes back to `True` |
| `PullSecretInjectionFailed` | Warning | The secret syncer could not resolve a credential of the resource for one namespace, and wrote the [injected Secret](./concepts/pull-secrets.md) without it. The message carries the reason (`SecretNotFound`, `SecretMalformed`), the entry's path and the namespace. Emitted by the secret syncer, once while the failure lasts |

### On an ImageMonitor

| Reason | Type | Emitted when |
| ------ | ---- | ------------ |
| `AnonymousAccessDenied` | Warning | A registry refused an anonymous check with `Unauthorized`: the image is likely private, and neither a pod's pull secret nor `fallbackAuth` covers it. Declare a [`fallbackAuth`](./configuration.md#fallbackauth) entry. Also for a private image kept in `status.retainedImages`, whose pods are gone with their pull secrets (see [Known limits](./known-limits.md#monitoring)). Never for an image a `fallbackAuth` entry matches, even one whose Secret is missing or malformed: `Ready` reports that. Once while the image stays in `status.unavailableImages`, whatever reason it fails with meanwhile; a restart does not announce it again, unless the image was beyond the cap of that list or its last persisted reason was not `Unauthorized`. Only the monitor whose ring sent the request emits it, not the ones that reuse its verdict |
| `AlternativeUnusable` | Warning | A registry refused a monitored alternative with `Unauthorized`: it cannot be offered as a candidate until a credential is declared, in the `auth` of its entry or in [`fallbackAuth`](./configuration.md#fallbackauth). Each time the failure of the alternative becomes `Unauthorized`, not again while it stays so. A restart does not announce it again, unless the alternative was beyond the cap of `status.unavailableAlternatives` or its last persisted reason was not `Unauthorized`. An alternative failing for any other reason emits nothing |

An image going unavailable for any other reason emits nothing: read `status.unavailableImages`,
or alert on `kuik_image_origin_unavailable`.

### On an ImageMirror

| Reason | Type | Emitted when |
| ------ | ---- | ------------ |
| `ImageCopied` | Normal | An image was copied to the destination for the first time. A new mirror emits a burst of them |
| `ImageRecopied` | Warning | A copy the destination held went missing and was copied again: something outside kuik deleted it while pods may be routed to it |
| `ImageResynced` | Normal | Under `driftPolicy: Sync`, a destination tag was moved onto the upstream's new digest |
| `CopyOutOfDate` | Warning | Under `driftPolicy: Warn`, the upstream tag moved away from the copy, which is left as it is. Once per drift |
| `ImageCopyFailed` | Warning | A copy failed, retries included. Failures reported in the same status write that share a reason and the registry of their image make one event, naming the image, or how many images failed under their common prefix. Copies are paced one image per `copy.interval` and host, and each failure is reported as it happens: expect about one event per failed copy, at most one per `copy.interval` and host |
| `ImageUnrecoverable` | Warning | No source can supply an image any more (`SourceNotFound` on the origin and every alternative). Pods still running it do so from a node cache. Once, when the copy starts failing that way |
| `OrphanTagFound` | Warning | The sweep found a tag of this cluster no tracked image accounts for. It is deleted once its retention elapsed. Once per tag |
| `ImageDeleted` | Normal | A tag was deleted after its retention elapsed, or was already gone. Under `cleanup.deleteByDigest`, also for each tag of a manifest deleted with another tag of this cluster in the same pass |
| `ImageDeletionFailed` | Warning | The destination refused a tag deletion, by the sweep or by the cleanup of a deleted `ImageMirror`, or under `cleanup.deleteByDigest` failed the `HEAD` of a tag or the manifest deletion. A destination that does not support the deletion also sets `Ready` `False` with reason `RegistryDeleteUnsupported`, and one that answers it 401 or 403 with reason `RegistryDeleteUnauthorized`; the message then gives the HTTP status and what the registry answered, and for a 401 or a 403 says that the `manage` credential may lack the right to delete. On a live `ImageMirror`, the event fires at the first refusal only, not at the tries that follow (10 seconds later, doubling up to 1 hour, or up to 5 minutes for a 401 or a 403), and again at a refusal after an accepted try, a refusal of the other kind or a change of the spec. The cleanup of a deleted `ImageMirror` emits it at each try. A tag kept because another tag shares its manifest emits nothing |
| `WaitingForPods` | Normal | A deleted `ImageMirror` waits for the live pods running its copies to go, keeping its tags and its injected pull Secrets: since Kubernetes 1.35 a restarted container checks its pull Secret again. The message gives how many pods hold it. When the wait starts and each time that count changes, not at each try; a restart does not announce it again while the count is unchanged. The `DeletionBlocked` condition is `True` with reason `PodsRunningCopies` meanwhile, its message naming up to 5 of those pods (see [Deleting an ImageMirror](./crds.md#deleting-an-imagemirror) for its other reasons); `Ready` does not change. The reconciler logs `Held a deleted ImageMirror: live pods run its copies` at `info` with `count` and `pods`, see [An ImageMirror stays Terminating](./guides/troubleshooting.md#an-imagemirror-stays-terminating) |

## Scraping

Each process serves its series over plain HTTP on `:8080/metrics`, and the chart creates one
Service per process on that port, named `metrics`: `<fullname>-webhook-metrics`,
`<fullname>-reconciler-metrics` and `<fullname>-secret-syncer-metrics`, in the release
namespace. Every series of the [metrics](#metrics) below is exported by the reconciler unless
its row says otherwise.

The chart can also create a ServiceMonitor for
[prometheus-operator](https://prometheus-operator.dev), that selects the three Services: a
Prometheus whose `serviceMonitorSelector` matches it scrapes them. The `job` label of the targets is
the Service name, so the three processes stay apart.

| Value | Default | Role |
| ----- | ------- | ---- |
| `monitoring.serviceMonitor.enabled` | `false` | Create the ServiceMonitor |
| `monitoring.serviceMonitor.namespace` | the release namespace | Where the ServiceMonitor lives, for a Prometheus that watches one namespace. The Services it selects stay in the release namespace |
| `monitoring.serviceMonitor.labels` | `{}` | Labels added to it, e.g. the `release` label of a kube-prometheus-stack that selects on it |
| `monitoring.serviceMonitor.interval`, `scrapeTimeout` | the Prometheus defaults | Scrape interval and timeout |
| `monitoring.serviceMonitor.relabelings`, `metricRelabelings` | `[]` | Relabelings of the targets before scraping, and of the samples after |

## Metrics

The reconciler, the webhook and the secret syncer export their series on the metrics endpoint
of their process.
Every series about a resource carries `kind` and `name`: aggregate on both, never on `name`
alone, since an `ImageAlternative` and an `ImageMirror` may share a name.

A call the webhook never answered (a timeout, a TLS error, no replica) is in none of these
series: the API server admits the pod unchanged and is the only one to count it. Read its own
metrics, under the name of the webhook:
`apiserver_admission_webhook_fail_open_count{name="pods.kuik.enix.io"}` counts the calls that
failed and were ignored, `apiserver_admission_webhook_request_total` with the same `name`
counts every call, by `code`, and `apiserver_admission_webhook_admission_duration_seconds` times
them, network and TLS included.

### Routing aggregates

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_routing_containers{kind, name, state}` | gauge | Containers of the pods a resource selects that it can act on, as [`status.containers`](./crds.md#status) counts them, by `state`: `untouched`, `rewritten`, `conceded`, `stale`, `noAlternatives`, the fields of `status.containers` |
| `kuik_routing_pods_tracked{kind, name}` | gauge | Live pods the resource selects carrying at least one container it tracks, static pods aside: kuik never routes them |
| `kuik_routing_pods_rewritten{kind, name}` | gauge | Live pods carrying at least one standing rewrite by the resource |
| `kuik_routing_rewrites_total{kind, name, policy}` | counter | Container images rewritten at admission, by `policy` (`Always`, `OnFailure`). Exported by the webhook |
| `kuik_routing_alternatives_exhausted_total{kind, name}` | counter | Containers left untouched at admission because no candidate answered, counted once per resource that offered one. Exported by the webhook |

`sum without(state) (kuik_routing_containers)` is `status.containers.tracked`. Selectors and
the images resources cover may overlap, so the pod gauges and the `untouched` containers do
not sum across resources; the `rewritten`, `conceded` and `stale` containers do, exactly one
resource counting each.

### Mirror

An `ImageMirror` exports its copy side, `status.images.copy`, and what it does to its
destination.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_images_tracked{kind, name, reference, state}` | gauge | References the mirror holds at its destination (`reference="copy"`), by `state`: `running`, `standby`, `retained` |
| `kuik_images_checked{kind, name, reference, state, availability}` | gauge | The same references by `state`, and by `availability`, the verdict of the last destination pass or copy: `available`, `unavailable` |
| `kuik_mirror_tags_orphan{kind, name}` | gauge | Tags of this cluster the sweep found that no tracked reference accounts for, held before deletion. Counted in tags |
| `kuik_mirror_copies_total{kind, name, reason}` | counter | Images pushed to the destination, by `reason`: `Initial`, `Recopy` after a copy went missing, `Resync` after an upstream digest moved |
| `kuik_mirror_tags_deleted_total{kind, name, reason}` | counter | Tags deleted once their retention elapsed, by `reason`: `Unused`, `Orphan` |
| `kuik_mirror_self_checked_timestamp_seconds{kind, name}` | gauge | End of the last whole destination pass, `status.selfChecked`. Read back from the status at the first reconcile after a restart |
| `kuik_mirror_copy_duration_seconds{kind, name}` | histogram | Seconds one copy took. Off by default: one series per bucket per mirror. Enable it with `metrics.copyDuration: true` in the [global config](./configuration.md) |

Both series export every combination of their labels, at 0 when empty. `kuik_images_checked` also exports `state="unknown"`, always 0 for a mirror: only an [`ImageMonitor`](#monitor) fills it.

`sum without(state) (kuik_images_tracked{reference="copy"})` is `status.images.copy.tracked`.
`sum without(state) (kuik_images_checked{reference="copy", availability="unavailable"})` is
`status.images.copy.unavailable`, and `availability="available"` gives
`status.images.copy.available`.

`kuik_mirror_copies_total` and `kuik_mirror_tags_deleted_total` export every `reason` at 0 from
the start of the mirror's first reconcile, before its first destination pass. `increase()` and
`rate()` count the first copy or deletion only when Prometheus scrapes that 0 before it.

### Monitor

An `ImageMonitor` exports the origin references of the pods it selects, `status.images.origin`, and under `monitorAlternatives` their alternatives, `status.images.alternatives` (`reference="alternatives"`). Turning `monitorAlternatives` off deletes the `alternatives` series.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_images_tracked{kind, name, reference, state}` | gauge | Origin references the monitor tracks (`reference="origin"`), or their alternatives (`reference="alternatives"`), by `state`: `running`, `standby`, `retained` |
| `kuik_images_checked{kind, name, reference, state, availability}` | gauge | The same references by `state`, and by `availability`, the verdict of their last check: `available`, `unavailable` |

Both series export every combination of their labels for each population, at 0 when empty, `state="unknown"` with `availability="unavailable"` only.

`sum without(state) (kuik_images_tracked{reference="origin"})` is `status.images.origin.tracked`.
`sum without(state) (kuik_images_checked{reference="origin", availability="unavailable"})` is
`status.images.origin.unavailable`, and `availability="available"` gives
`status.images.origin.available`; the same holds for `reference="alternatives"`.
`sum without(state, availability) (kuik_images_checked{reference="origin", state!="unknown"})`
falls short of `status.images.origin.tracked` by the images the rings have not reached yet. A restart keeps
`unavailable` at least as the status left it until the rings have checked every image again,
and forgets the `available` verdicts: they come back as the rings turn, within one
`cycleDuration`. The unavailable references held that way beyond the verdicts the process has
have no state yet: `kuik_images_checked` counts them under `state="unknown"` until then.

### Anomalies

These series exist only while their anomaly does: alert on their presence. The four `_pods`
series count live pods, `image` being the origin reference and `registry` its host. They
hold every affected image, whatever the cap on the status lists.

| Metric | Status counterpart |
| ------ | ------------------ |
| `kuik_fallback_active_pods{kind, name, image, registry}` | `status.activeFallbacks` |
| `kuik_alternatives_exhausted_pods{kind, name, image, registry}` | `status.noAlternatives`. Every resource that offered a candidate counts the pod: do not sum |
| `kuik_rewrite_conceded_pods{kind, name, image, registry}` | `status.concededRewrites` |
| `kuik_rewrite_stale_pods{kind, name, image, registry}` | `status.staleRewrites` |
| `kuik_image_copy_failed{kind, name, image, registry, reason}` | `ImageMirror.status.failedImageCopies`. `1` per image whose copy fails; `registry` is the side that failed: the source on `SourceNotFound`, `SourceUnreachable`, the destination on `PushRejected`, `DestinationUnreachable`, whichever side answered on `Unauthorized`, `QuotaExceeded`. After a restart, the series of an image beyond the cap of the list comes back once its copy is tried again |
| `kuik_image_origin_unavailable{kind, name, image, registry, reason, state}` | `ImageMonitor.status.unavailableImages`. `1` per tracked origin whose last check failed, with its `reason`: `ManifestNotFound`, `Unauthorized`, `QuotaExceeded`, `Unreachable`. `state` is what the cluster does with the origin, as on `kuik_images_tracked`: `running`, `standby`, `retained`. No event announces it: alert on this series. After a restart, the series of an image beyond the cap of the list comes back once its ring reaches it |
| `kuik_image_alternative_unavailable{kind, name, image, registry, derived_from, via, reason, state}` | `ImageMonitor.status.unavailableAlternatives`. `1` per monitored alternative whose last check failed and origin it stands for: `image` is the alternative, `registry` its host, `derived_from` the origin, `via` the `ImageAlternative` offering it, as `ImageAlternative/<name>`. `state` is that of the alternative, as `images.alternatives` counts it, whatever the origin: `retained` when only retained origins offer it. After a restart, the series of an alternative beyond the cap of the list comes back once its ring reaches it |
| `kuik_image_drifted{kind, name, image, registry}` | `ImageMirror.status.driftedImages`. `1` per tag whose upstream digest moved away from the copy, under `driftPolicy: Warn`, and briefly under `Sync` until the resync. `image` is the origin reference. After a restart, the series of a tag beyond the cap of the list comes back once its drift check ring reaches it |

An image has one `state` at a time: when it changes, the series of the previous state goes and
another comes. Aggregate `without (state)` to keep one series per image, and an alert can leave out
`state="retained"` with `state!="retained"`: no pod declares a retained image any more, and a
private one fails as `Unauthorized` once its pods are gone with their pull secrets, though nothing
is broken (see [Known limits](./known-limits.md#monitoring)).

`kuik_resource_not_ready{kind, name, reason}` is `1` while the `Ready` condition of a
resource is `False`, carrying its reason: one of those of
[`ResourceNotReady`](#on-a-resource), `RegistryDeleteUnauthorized` included while the destination
of an `ImageMirror` answers its deletions 401 or 403.

### Status capacity

The anomaly lists of a status hold at most 500 entries, the oldest first. These series say
when one is filling up, before and after it starts leaving entries out.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_status_list_entries{kind, name, list}` | gauge | Entries written in the list |
| `kuik_status_list_capacity{kind, name, list}` | gauge | The cap of the list |
| `kuik_status_list_dropped_total{kind, name, list}` | counter | Entries the list could not hold, each counted once while it stays out |

`list` is the status field name, as in `status.truncated`. Alert on
`kuik_status_list_entries / kuik_status_list_capacity` rather than on a literal: the
`ListCapacityPressure` condition goes `True` from 80%.

### Scheduling health

Whether the configured pace keeps up, see [Registry pacing](./concepts/pacing.md). The
reconciler exports these series.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_check_cycle_duration_seconds{kind, name, registry}` | gauge | Last completed lap of the ring a resource turns over a registry, `status.checks.registries[].cycleDuration`. Absent until a first lap completes |
| `kuik_check_cycle_started_timestamp_seconds{kind, name, registry}` | gauge | Start of the lap in progress, `cycleStarted` |
| `kuik_check_ring_images{kind, name, registry}` | gauge | Size of the ring, `images` |
| `kuik_registry_interval_seconds{registry, operation}` | gauge | `check.interval` (`Check`) and `copy.interval` (`Copy`) of a host, as currently loaded, and `mirror.destinationScan.interval` (`Scan`) of a destination an ImageMirror scans, gone once no mirror scans it |
| `kuik_registry_request_interval_seconds{registry}` | gauge | `requestInterval` of a source host the reconciler reads, as currently loaded: the hosts that have the `Check` and `Copy` series above. `0` when its requests are not spaced, see [Spacing the requests](./concepts/pacing.md#spacing-the-requests) |
| `kuik_registry_copy_windows_total{registry, result}` | counter | Copy windows of a source host, by what each was spent on, see below |

The rate of [`kuik_registry_http_requests_total`](#registry-requests) on the reconciler times
`kuik_registry_request_interval_seconds` is the share of a host's `requestInterval` ceiling in
use: `1` when the host is saturated, every request waiting its turn.

```promql
sum by (registry) (rate(kuik_registry_http_requests_total{job=~".*-reconciler-metrics"}[5m]))
  * on (registry) max by (registry) (kuik_registry_request_interval_seconds)
```

With several clusters in one Prometheus, add the label that names the cluster to both `by` and
`on`: each cluster paces its own requests. The webhook's requests are left out: they are not spaced. `kuik_registry_requests_total`
counts attempts, not HTTP requests: it does not give this share.

Alert on a lap against its shared lap rather than on a literal: see
[Watching the pace](./concepts/pacing.md#watching-the-pace).

Every copy window of a source host counts once at most, under one `result`:

| `result` | The window |
| -------- | ---------- |
| `Copied` | copied an image: a first copy, a re-copy, a resync or a tag written back |
| `Failed` | started a copy that copied no image from this host: the source refused it or did not answer, even when another source then takes the image over, the destination refused it (counted on the source host of the window), or the copy outlasted `copy.timeout` |
| `Busy` | was lost: the previous copy of the host still ran. A copy that runs over 3 intervals counts 2 `Busy` windows, then its own result when it ends |
| `Idle` | found nothing ready to copy: nothing is queued, or every queued image waits after a failed copy |

A reconciler that wakes up several intervals late (suspended, starved of CPU) starts a single
copy for the windows it missed: the last one counts as above, each earlier one counts `Busy` when
a copy of the host still ran at its time, even one that ended before the reconciler woke up, and
is not counted otherwise, since nothing tells what it would have been spent on.

`registry` is the source host, the same as in `kuik_registry_interval_seconds{operation="Copy"}`.
The 4 series of a host start at 0 when it gets its first copy queue, which lowers the risk that
`increase()` misses its first window (it still does if the first scrape already sees 1), and stay
until the reconciler restarts: a host with nothing left to copy goes on counting `Idle` windows.
No `Idle` window over an hour suggests the copy budget of the host is the bottleneck; `Failed` and
`Busy` windows say why a backlog does not drain. See
[Watching the pace](./concepts/pacing.md#watching-the-pace).

### Registry requests

The reconciler and the webhook export these counters, each for the requests it sent.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_registry_http_requests_total{registry, operation, request, code}` | counter | HTTP requests kuik sent to the host of a source registry, by `operation` (`Check`, or `Copy`: the source check that opens a copy and the reads of the copy), `request` (`ping`, `manifest`, `blob` or `token`: the step the request belongs to, read from its method and URL, where a `token` request is a `POST` or has a `service` query parameter; or `other`, expected near zero unless the host redirects its blobs to a path of its own) and `code`: `2xx`, `3xx`, `4xx`, `5xx`, `429` apart from `4xx`, or `error` when no response came back (connection refused, timeout, TLS failure). Every request to that host counts: the ping, each manifest and blob read, each retry, and the token requests when the token service is on that host. A request to another host is not counted: a blob redirected to a CDN, a token service elsewhere such as `auth.docker.io`. Neither is a request never sent: one still waiting for the [`requestInterval`](./concepts/pacing.md#spacing-the-requests) when its timeout ends, or refused for want of a usable CA. A source reached over plain HTTP also counts the HTTPS ping go-containerregistry tries first, as `error`. A mirror destination is not counted |
| `kuik_registry_requests_total{registry, operation, result}` | counter | Deprecated: use `kuik_registry_http_requests_total` instead and stop relying on this series, which will be removed in a later minor release. Requests kuik sent to a source registry, by `operation` (`Check`, `Copy`) and outcome: `Ok`, `ManifestNotFound`, `Unauthorized`, `QuotaExceeded`, `Unreachable`. Each credential tried counts its own request. Under `Copy`: the source check that opens a copy, the read of the source manifest, and the blob read that ends a failed copy; the blobs read successfully are not counted. A mirror destination is not counted |

A rising `code="429"` on one `registry` says that host rate-limits kuik; `operation` says
whether the checks or the copies are refused. A quota exhausted on a `200` (a
`RateLimit-Remaining: 0` header) shows as `code="2xx"` in `kuik_registry_http_requests_total`,
and as `reason="QuotaExceeded"` on `kuik_image_origin_unavailable` or `kuik_image_copy_failed`, which `KuikRegistryQuotaExceeded` reads too. A host that rations requests per second, refusing
copies after their first few requests, calls for a
[`requestInterval`](./concepts/pacing.md#spacing-the-requests).

`request` says at which step a registry fails. A `4xx` on `ping` is usually the 401 that starts
an authentication, but a ping refused with a 403 or a 404 counts there too. A `4xx` on `token` is
usually a refused credential, or a refused anonymous read. A token service on another host, such
as `auth.docker.io`, is not counted: a read it refuses leaves only the `ping`, so a host with
`4xx` on `ping` and no `manifest` request is failing. A `4xx` on `manifest` does not prove an
image is missing: kuik tries each credential in turn, and one may be refused where the next is
accepted. `kuik_image_origin_unavailable`, `kuik_image_alternative_unavailable` and
`kuik_image_copy_failed` give the verdict on each image an `ImageMonitor` checks or an
`ImageMirror` copies. `sum without (request)` gives the total of every step.

### Pull secrets

The secret syncer exports this counter, see [Injected pull secrets](./concepts/pull-secrets.md).

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_secret_applies_total{result}` | counter | Pull-secret applies, by outcome: `Applied`, `Noop` when the API server stored nothing new, `Failed` |

The syncer applies blind, so a healthy steady state is mostly `Noop`. A rate of `Applied` that
stays high means something is flapping. The first apply of each Secret after the syncer starts
counts as `Applied`, even when it changes nothing: expect one per Secret at startup.

### Reconciles

The reconciler and the secret syncer export this gauge for each of their controllers, under the
`controller` label of `controller_runtime_reconcile_errors_total`.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_reconcile_failing_items{controller}` | gauge | Items whose last reconcile returned an error: a resource for `kuik-imagealternative`, `kuik-imagemirror` and `kuik-imagemonitor`, a (resource, namespace) pair for `kuik-secret-syncer`. An item leaves it once a later reconcile of it ends without an error, a requeue included, or finds its object deleted. Only the replica holding the lease reconciles: the others, and a process that just started, export `0` for each of their controllers |

Unlike the error counter, the gauge stays up while an item keeps failing, however long the
backoff between its retries. Take the `max` across replicas, and `max_over_time` so that a
restart, which empties the gauge until the next retry fails, does not resolve an alert:

```promql
max without (instance, pod, endpoint, container, service) (max_over_time(kuik_reconcile_failing_items[5m])) > 0
```

### Process

Each of the three processes exports these about itself.

| Metric | Type | Value |
| ------ | ---- | ----- |
| `kuik_build_info{version, revision, built, goversion, goos, goarch}` | gauge | Always `1`, labelled with the build: the kuik version, the git revision, the build date and the Go toolchain. The same labels open the logs of the process (`Starting manager`). Join on it to tell a kuik target from another: `and on (cluster, instance) kuik_build_info` |
| `kuik_config_reload_errors_total` | counter | Reloads of the global config file rejected because it did not parse or validate: the process keeps the previous config, and only a log line says why otherwise |
| `kuik_config_last_reload_successful` | gauge | `1` once the process runs on the global config file as mounted, `0` from a rejected reload until a file that validates is loaded: the process then still runs a previous config |

## Alerts

The chart ships the kuik alerts as a PrometheusRule for
[prometheus-operator](https://prometheus-operator.dev), off by default:
`monitoring.alerts.enabled: true` creates it. The chart does not check for the CRD: without
prometheus-operator, the install fails. A kuik process down is left to the `TargetDown` alert of
kube-prometheus-stack, or its equivalent.

Without the chart, use `helm/kube-image-keeper/files/prometheus-rules.yaml` as is: a Prometheus
rule file for `rule_files`, whose `groups` also fit the `spec` of a PrometheusRule.

| Value | Role |
| ----- | ---- |
| `monitoring.alerts.namespace`, `labels`, `annotations` | Where the PrometheusRule lives, its labels and annotations: add the label the `ruleSelector` of your Prometheus expects |
| `monitoring.alerts.groups.<group>: false` | Leave out a group of the table below |
| `monitoring.alerts.disabled.<Alert>: true` | Leave out one alert |
| `monitoring.alerts.customRules.<Alert>` | Change the `severity` or the `for` of one alert: `KuikRegistryUnreachable: { severity: critical, for: 15m }` |
| `monitoring.alerts.additionalRuleLabels`, `additionalRuleAnnotations`, `additionalRuleGroupLabels.<group>` | Labels and annotations added to every alert, or labels added to the alerts of one group, to route them in Alertmanager. A `severity` in `additionalRuleLabels` replaces the severity of every alert |
| `monitoring.alerts.thresholds.<threshold>` | Change a threshold of the table below |
| `monitoring.alerts.targetLabels` | The labels that identify one scrape target, dropped by every aggregation of the rules. Add the labels a relabeling sets per target |

`critical` means pods will not start, or an irreversible deletion.
`warning` means an action is due, with no urgency.
`info` is a signal that wakes nobody: `KuikOriginManifestNotFound` reports a single origin gone
upstream before `KuikManyOriginsUnavailable` warns, and `customRules` can set it on any alert.

The `description` of each alert says what happened and what to do.

| Alert | Group | Severity | Threshold |
| ----- | ----- | -------- | --------- |
| `KuikConfigReloadFailed` | `process` | `warning` | |
| `KuikResourceNotReady` | `process` | `warning` | |
| `KuikAlternativesExhausted` | `routing` | `critical` | |
| `KuikRewriteConceded` | `routing` | `warning` | |
| `KuikRewriteStale` | `routing` | `warning` | |
| `KuikManyOriginsUnavailable` | `availability` | `warning` | `manyOriginsUnavailable: 10` |
| `KuikOriginManifestNotFound` | `availability` | `info` | |
| `KuikAlternativeUnauthorized` | `availability` | `warning` | |
| `KuikImageUnrecoverable` | `mirror` | `critical` | |
| `KuikImageCopyFailing` | `mirror` | `warning` | |
| `KuikImageDrifted` | `mirror` | `warning` | |
| `KuikMirrorRecopying` | `mirror` | `warning` | |
| `KuikMirrorSelfCheckStale` | `mirror` | `warning` | `mirrorSelfCheckStaleIntervals: 3` |
| `KuikMirrorOrphanTagsGrowing` | `mirror` | `warning` | `orphanTagsGrowing: 50` |
| `KuikMirrorManyOrphanDeletions` | `mirror` | `warning` | `manyOrphanDeletions: 20` |
| `KuikCheckLapOverrunning` | `pacing` | `warning` | |
| `KuikCheckLapStalled` | `pacing` | `warning` | |
| `KuikCopyBudgetSaturated` | `pacing` | `warning` | |
| `KuikRegistryQuotaExceeded` | `registry` | `warning` | |
| `KuikRegistryUnreachable` | `registry` | `warning` | `registryUnreachableImages: 4` |
| `KuikRegistryUnauthorized` | `registry` | `warning` | |
| `KuikStatusListNearCapacity` | `status` | `warning` | |
| `KuikStatusListDropping` | `status` | `warning` | |
| `KuikSecretApplyFailing` | `secrets` | `critical` | |
| `KuikSecretApplyFlapping` | `secrets` | `warning` | |
| `KuikWebhookLatencyHigh` | `controller` | `warning` | `webhookLatencyP99Seconds: 1` |
| `KuikReconcileErrors` | `controller` | `warning` | |
| `KuikWorkqueueBacklog` | `controller` | `warning` | `workqueueBacklogSeconds: 300` |
| `KuikWebhookFailingOpen` | `apiserver` | `warning` | |
| `KuikWebhookCallLatencyHigh` | `apiserver` | `warning` | `webhookLatencyP99Seconds: 1` |

The `apiserver` group is off by default: it reads the metrics of the API server about the calls
to the webhook, which only exist when Prometheus scrapes the API server, as kube-prometheus-stack
does. Turn it on with `monitoring.alerts.groups.apiserver: true`.

## Dashboard

The chart ships a Grafana dashboard, off by default: `monitoring.dashboard.enabled: true`
creates a ConfigMap, `<fullname>-dashboard`, holding it under the key `kuik.json`, with the
label `grafana_dashboard: "1"` the sidecar of kube-prometheus-stack watches. The dashboard is
written in the schema v2 of Grafana (dynamic dashboards: tabs, auto grids, panels hidden when
empty): it needs **Grafana 13**. An older Grafana refuses it with `dashboard appears to be in v2
format`.

| Value | Default | Role |
| ----- | ------- | ---- |
| `monitoring.dashboard.enabled` | `false` | Create the ConfigMap |
| `monitoring.dashboard.namespace` | the release namespace | Where the ConfigMap lives, the namespace the sidecar watches |
| `monitoring.dashboard.labels` | `{grafana_dashboard: "1"}` | Labels of the ConfigMap, added to the common labels of the chart. Labels set here replace the default rather than merge with it |
| `monitoring.dashboard.annotations` | `{}` | Annotations of the ConfigMap, e.g. `grafana_folder: kuik` for the sidecar to file it in a folder |
| `monitoring.dashboard.datasource` | `default` | Prometheus datasource the dashboard opens on, by name or uid; `default` is the default datasource of the Grafana organization |
| `monitoring.dashboard.extraMatchers` | `""` | PromQL matchers appended to the cluster matcher of every query and variable |
| `monitoring.dashboard.extraVariables` | `[]` | Variables inserted between `datasource` and `cluster`, to narrow the clusters offered |
| `monitoring.dashboard.adhocFilters` | `false` | Add the `filters` variable, Grafana's ad hoc filters: a free filter on any label, applied to every query |

The dashboard is one page of six tabs, general to specific, linked to this page, every panel
carrying a description of what it shows and what it cannot:

- **Overview**: the processes (replicas up, leader, config rejected, version), the health
  figures of the resources, the images and the routing, every anomaly by family and in one
  table grouped by family, the failing images by host and reason, now and over time.
- **Routing**: the share of the containers each resource can act on by state and of its pods it
  rewrote, its reach against its scope, the live pods of each exhausted candidate, active
  fallback, conceded and stale rewrite, the rewrites by policy.
- **Mirror**: what each `ImageMirror` holds at its destination against what it wants, the
  failing and unrecoverable copies, then what it does to the destination: copies, recopies,
  deletions, orphan tags; the copy budget of each source host, over the last hour and over time,
  and what its copy windows were spent on over time; the copy duration histogram. An activity panel with no series
  is hidden.
- **Monitor**: the population of origins and alternatives, their verdicts over time, the
  retention, the unavailable origins and alternatives.
- **Pacing**: whether the configured pace of each registry keeps up, see
  [Registry pacing](./concepts/pacing.md): one row per registry, unfolding into its rings, with
  each ring's last lap and lap in progress against the longest the rings sharing its host allow;
  its size and last lap side by side, the intervals and the `requestInterval` each host is read
  at, the share of each host's `requestInterval` ceiling in use, the HTTP requests by host and
  operation over time, and the failed ones, if any.
- **Processes**: the webhook admission latency over the time range, and from the API server's
  own metrics, hidden when Prometheus does not scrape it, the same latency as the API server sees
  it, its calls to the webhook by code and the ones that failed open; the reconcile errors, the
  resources failing their reconcile, the reconcile duration, the workqueues and the wait in them,
  the secret syncer applies, the rejected reloads of the global config and whether each process
  runs it as mounted, the status lists, fullest first.

The variables, in order: `datasource`, `cluster` (one cluster at a time; a single-cluster
Prometheus without the label offers one empty value, which matches its series), `kind`,
`name`, `registry`, `reason`, `state` (the state of the unavailable origins and alternatives,
and of the origin verdict counts, `running`, `standby` and `unknown` by default), a free
`filters` on any label when `adhocFilters` is on, and a
hidden `job` that restricts the controller-runtime panels to the kuik targets.
Every query carries the cluster matcher `cluster="$cluster"`, the resource-scoped ones `kind` and `name`, the
registry-scoped ones `registry`. Graphs and stats aggregate with `without`, so a label a
relabeling adds reaches the legends. Tables aggregate with `by` over the labels of their series,
which leaves the value as it is and keeps an added label out of the columns.

### Several teams or clusters

A Prometheus that holds several clusters under labels of its own gets them as dropdowns.
`extraVariables` inserts query variables before `cluster`; `extraMatchers` appends a matcher
to every query and to the `label_values` of every variable after `cluster`, and the `cluster`
variable itself becomes `label_values(kuik_build_info{<extraMatchers>}, cluster)`, so each
dropdown offers the values of the team selected before it. The extra variables are never
patched: write their query in full. A matcher on a label only the kuik targets carry empties the
panels of the Webhook row that read series of the API server, which are then hidden.

```yaml
monitoring:
  dashboard:
    enabled: true
    extraVariables:
      - name: team
        label: Team
        query: label_values(kuik_build_info, team)
        multi: true
        includeAll: true
    extraMatchers: team=~"$team"
```

### Editing the dashboard

`helm/kube-image-keeper/files/dashboard-kuik.json` is the source, in the form Grafana exports it
("Export as code", JSON), with no template syntax inside: the chart patches it structurally at
render time. To change it, import the file into a Grafana 13 (Dashboards, New, Import), edit
it there, export it as code and replace the file. Keep the conventions above: the v2 wrapper,
the cluster matcher in every query, `without` in graphs and `by` in tables, no `job` literal, the rate windows, a
description on every panel, the variable order.

## Logs

Deployed by the chart, each process writes one JSON object per line on its standard error:

```json
{"level":"info","ts":"2026-10-07T10:00:00.000Z","logger":"setup","msg":"Starting manager","process":"reconciler","version":"3.0.0-alpha.3","revision":"252a096","built":"2026-10-06T09:00:00Z","goversion":"go1.26.0","goos":"linux","goarch":"amd64"}
```

- `level`, `ts` (ISO 8601), `logger` and `msg` come first, then the key-value pairs of the line.
  `logger` is `setup` for the start-up lines, and the lowercase kind (`imagealternative`,
  `imagemirror`, `imagemonitor`) for the reconciler's lines about a resource. A line with no
  logger name, such as a line of a library kuik runs on, has no `logger`.
- The keys are stable: `image`, `registry`, `resource` (`<kind>/<name>`), `reason`, and a
  Kubernetes object under its lowercase kind (`pod`, `secret`) as `{"name":"...","namespace":"..."}`.
  Every reconciler line about a resource carries `resource`; a check or a copy also carries the
  `image` and the `registry` it reads. An alternative names the `ImageAlternative` offering it
  under `via`, as the `kuik_image_alternative_unavailable` series does.
- The first line of a process is `Starting manager`, with the same build labels as
  `kuik_build_info`.
- Every deletion kuik makes itself is logged at `info`; what the garbage collector removes
  through an owner reference is not.
- The content of a Secret is never logged, only its namespace and name.
- `error` is for what an operator must act on. An expected failure, such as an unreachable
  registry, is logged at `info` or `debug` with an `error` key.

### Verbosity

The `verbosity` value of the chart sets the level, for all processes at the root or for one in
its block (`webhook`, `reconciler`, `secretSyncer`):

| Level | Shows |
| ----- | ----- |
| `info` (default) | decisions and state changes |
| `debug` | also the detail behind them: each candidate tried, each check |
| `error` | only what needs an operator |

```bash
helm upgrade kube-image-keeper oci://quay.io/enix/charts/kube-image-keeper:$VERSION \
  --namespace kuik-system --reuse-values --set reconciler.verbosity=debug
```

### Reading the logs

JSON lines are made for log pipelines (Loki, Elasticsearch...). To read them in a terminal, we
recommend [hl](https://github.com/pamburus/hl): it renders JSON and logfmt lines and passes any
other line through unchanged, so it is safe on the logs of any pod. All pods of a process at once:

```bash
kubectl logs -n kuik-system -l app.kubernetes.io/component=reconciler -f --prefix \
  | hl --allow-prefix --paging=never
```

[`jq`](https://jqlang.org) works too: `kubectl logs ... | jq -r '"\(.ts) \(.level) \(.msg)"'`.

#### In Sofka

[Sofka](https://github.com/nklmilojevic/sofka) is the Kubernetes TUI we recommend. Since
0.31.1, its log view renders each record on one row: time, level, message, then the other
fields. Make it the view a log session starts in, in `~/.config/sofka/config.toml`:

```toml
[logs]
json_view = "record"
```

Lines that are not JSON stay raw, so the setting is safe for every pod. In a log view, `J`
cycles raw, record and indented JSON.

#### In k9s

[k9s](https://k9scli.io) cannot render the records itself. Its community plugin
[`log-hl.yaml`](https://github.com/derailed/k9s/blob/master/plugins/log-hl.yaml) follows the
logs of a pod or a container through hl: add its entries to `~/.config/k9s/plugins.yaml`, then
press `Shift-L`.

## Readiness

Each process serves `/readyz` on its health probe port. Until every check passes, the replica
stays out of its Service. `/readyz?verbose` lists the checks with their state. Besides the
`readyz` ping, the webhook has 5 checks:

| Check | Passes once |
| ----- | ----------- |
| `cluster-id` | the webhook has read the [cluster ID](./configuration.md#cluster-id) the reconciler stores |
| `registry-tls` | the CA Secrets of the [registry TLS](./configuration.md#registry-tls) entries are read. The reconciler has this check too |
| `routing-index` | the webhook has listed the `ImageAlternative`, `ImageMirror` and `ImageMonitor` objects of the cluster, none included, and built the index it routes with |
| `shutdown` | the webhook starts, and fails from the stop signal on: the replica leaves its Service while it still serves the requests sent to it |
| `webhook-server` | the webhook server accepts TLS connections on its port |

Readiness keeps the Service's traffic away from a replica; it does not change what a request
that still reaches it gets. Before its cluster ID is read or its routing index first built, the
replica admits the pod unchanged; with only `registry-tls` failing, it routes as usual. A replica
that stays unready logs why:

- `cluster-id`: `Waiting for ConfigMap` until the reconciler creates it
- `routing-index`: when the webhook may not list one of the 3 kinds, the client-go line
  `failed to list ... forbidden`, repeated, and the replica stays unready until its RBAC is
  fixed. When one of the 3 CRDs is missing, the webhook does not start: `Failed to run manager`,
  and the pod restarts in a loop
