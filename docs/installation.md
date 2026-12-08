---
sidebar:
  order: 1
---

# Installation

kuik requires Kubernetes 1.30 or later: the chart installs a `ValidatingAdmissionPolicy`, GA from that version.

A cluster runs one kuik install: the Secret names its secret syncer reserves are cluster-wide, so the syncers of two installs would refuse each other's writes.

We rely on [cert-manager Custom Resources](https://github.com/enix/kube-image-keeper/blob/v3.0.0/helm/kube-image-keeper/templates/webhook.yaml) to manage the kuik mutating webhook certificate, so you need to [install it first](https://cert-manager.io/docs/installation/).

kuik v3 is ready for production but not battle-tested yet, see [what to expect](https://github.com/enix/kube-image-keeper#readme). Read its [known limits](./known-limits.md) before you install it. It is for new installs: there is no migration path from v2 yet (see [Upgrading from v2](#upgrading-from-v2)). Pick the latest version from the [releases](https://github.com/enix/kube-image-keeper/releases).

```bash
VERSION=3.0.0
helm upgrade --install --create-namespace --namespace kuik-system kube-image-keeper oci://quay.io/enix/charts/kube-image-keeper:$VERSION
```

To install kuik in another namespace, replace `kuik-system` in this command and in the registry Secret command below.

Helm installs the CRDs of the chart's `crds/` directory on the first install only: `helm upgrade` leaves them as they are. When you upgrade kuik, apply the CRDs of the new version first:

```bash
VERSION=3.0.0 # the version you upgrade to
helm show crds oci://quay.io/enix/charts/kube-image-keeper --version $VERSION | kubectl apply --server-side -f -
```

With Flux, set `install.crds` and `upgrade.crds` to `CreateReplace` on the HelmRelease instead.

## Upgrading from v2

There is no migration path from v2 to v3 yet. The maintainers will build one once v3 is battle-tested ([#749](https://github.com/enix/kube-image-keeper/issues/749)).

Until then:

- Keep your existing installs on v2, and use v3 for new installs only.
- v2 stays supported as long as there is no migration path.

The migration path will go from the latest v2 release to v3. Earlier v2 versions are not officially supported by it: from 2.1, for example, first upgrade to the latest v2, then migrate to v3.

<!-- HELM_DOCS_END -->

Custom Resource Definitions (CRDs) are used to configure the behavior of kuik such as its routing and mirroring features. Those are described in the [CRD reference](./crds.md).

To setup an [*ImageMirror*](./crds.md#imagemirror), you will first need to configure a registry where kuik will copy matched images. Then generate a token with permission to pull, push and delete (if cleanup enabled) in this registry and create the secret to use in your *ImageMirror* with:

```bash
kubectl create secret docker-registry my-registry-secret --namespace kuik-system --docker-server=my-registry.company.com --docker-username=my-username --docker-password=my-token
```

If you let kuik cleanup expired images in your registry, you still have to configure garbage collection on your own as kuik only delete images reference.
