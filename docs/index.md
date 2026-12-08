---
title: kube-image-keeper
head:
  - tag: title
    content: kube-image-keeper by Enix
description: Container image routing, mirroring and replication for Kubernetes.
template: doc
pagefind: false
hero:
  tagline: kuik (pronounced /kwɪk/, like "quick") is the shortname of kube-image-keeper.
  actions:
    - text: Get started
      link: /getting-started/
      icon: right-arrow
      variant: primary
    - text: View on GitHub
      link: https://github.com/enix/kube-image-keeper
      icon: external
      attrs:
        target: _blank
        rel: noopener
---

## What is kuik?

✅ Its primary objective is to **maximize the availability of Pod images** strictly within the Kubernetes cluster it runs on.

✅ Its secondary goal is to ensure **bulletproof reliability** by keeping the manipulation of Kubernetes primitives to an absolute minimum.

## Under the hood

It relies on three core mechanisms:

- **Image routing**: rewrites Pod image paths on the fly during their creation to redirect them to a functional registry.
- **Image copy**: mirror images **used by the local cluster** across registries, building a virtual, highly available registry.
- **Image monitoring**: continuously tracks the availability of Pod images **used within the local cluster** across various registries.

Its background reads are **quota-friendly by design**: they are paced per registry, and a single request serves every resource tracking the same image, so kuik never adds to the rate limit it protects you from. See [Registry pacing](./concepts/pacing.md).

Note: image routing is performed at Pod creation by a lightweight `MutatingWebhook` that automatically rewrites the image path whenever the source registry becomes unavailable.

Developed by Enix, kube-image-keeper has run in production across many Kubernetes clusters since its first versions. v3, a rewrite, is ready for production but not battle-tested yet, see [what to expect](https://github.com/enix/kube-image-keeper#readme). Use it for new installs; existing v2 installs stay on v2 for now (see [Upgrading from v2](./installation.md#upgrading-from-v2)).

## Explore the docs

- A [getting started](./getting-started.md) tutorial, 10 minutes on a test cluster
- A detailed explanation of all [Kuik Custom Resources](./crds.md)
- A reference for the [operator configuration file](./configuration.md) (routing, monitoring, metrics)
- The [known limits](./known-limits.md) of the current version, with their workarounds
- A collection of documented [use cases](./use-cases/)
- A [development guide](./guides/development.md)
- A [troubleshooting guide](./guides/troubleshooting.md) for common operational issues
