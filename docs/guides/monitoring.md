---
description: Set up the kuik metrics, alerts and Grafana dashboard, with or without kube-prometheus-stack.
sidebar:
  order: 10
---

# Monitor kuik with Prometheus and Grafana

kuik exports Prometheus metrics, and its Helm chart ships alerts and a Grafana dashboard for them. With [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack), the chart sets them up for you. Without it, you load them yourself.

> [!NOTE]
> The dashboard needs Grafana 13 or later.

## With kube-prometheus-stack

Add these values to the `values.yaml` of your kuik release:

```yaml
monitoring:
  serviceMonitor:
    enabled: true # Prometheus scrapes the kuik metrics
    labels:
      release: kube-prometheus-stack
  alerts:
    enabled: true # Prometheus loads the kuik alerts
    labels:
      release: kube-prometheus-stack
  dashboard:
    enabled: true # Grafana shows the kuik dashboard
imageMonitor:
  enabled: true # kuik checks the images of the pods
```

Replace `kube-prometheus-stack` with the name of your kube-prometheus-stack release: by default, its Prometheus ignores the ServiceMonitors and PrometheusRules without this label.

## Without kube-prometheus-stack

Add these values to the `values.yaml` of your kuik release:

```yaml
imageMonitor:
  enabled: true # kuik checks the images of the pods
```

Then:

- Have your Prometheus scrape every pod behind the 3 kuik metrics Services, for example with `kubernetes_sd_configs` and `role: endpoints` and the Service name as `job` label, see [Scraping](../observability.md#scraping).
- Add [`prometheus-rules.yaml`](https://github.com/enix/kube-image-keeper/blob/v3.0.1/helm/kube-image-keeper/files/prometheus-rules.yaml) to the rule files of your Prometheus.
- Import [`dashboard-kuik.json`](https://github.com/enix/kube-image-keeper/blob/v3.0.1/helm/kube-image-keeper/files/dashboard-kuik.json) in Grafana.

## Going further

[Events, metrics and logs](../observability.md) describes every metric, alert and dashboard tab.
