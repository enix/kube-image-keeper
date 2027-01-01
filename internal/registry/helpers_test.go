package registry

import (
	. "github.com/onsi/ginkgo/v2"

	"errors"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
	"github.com/enix/kube-image-keeper/internal/registry/registrytest"
)

const (
	user     = "kuik"
	password = "secret"
)

var (
	goodCredential = func() authn.Authenticator { return &authn.Basic{Username: user, Password: password} }
	badCredential  = func() authn.Authenticator { return &authn.Basic{Username: user, Password: "wrong"} }
)

// newRegistry starts a registrytest registry closed at the end of the spec.
func newRegistry(opts ...registrytest.Option) *registrytest.Registry {
	reg := registrytest.New(opts...)
	DeferCleanup(reg.Close)
	return reg
}

// endpoint is an insecure endpoint on reg, the registrytest registries serving plain HTTP.
func endpoint(reg *registrytest.Registry, ref string, auth ...authn.Authenticator) Endpoint {
	return Endpoint{Reference: reg.Host() + "/" + ref, Insecure: true, Auth: auth}
}

func checkReason(err error) kuikv1alpha1.CheckFailureReason {
	if checkErr, ok := errors.AsType[*CheckError](err); ok {
		return checkErr.Reason
	}
	return ""
}

// counted is the value of kuik_registry_requests_total for these labels.
func counted(host, operation, result string) float64 {
	return testutil.ToFloat64(RequestsTotal.WithLabelValues(host, operation, result))
}

// httpCounted is kuik_registry_http_requests_total of host under operation, by code.
func httpCounted(host, operation string) map[string]float64 {
	return httpCountedBy(host, operation, func(labels map[string]string) string { return labels["code"] })
}

// httpCountedByRequest is kuik_registry_http_requests_total of host under operation, by request
// and code, for example "ping 4xx".
func httpCountedByRequest(host, operation string) map[string]float64 {
	return httpCountedBy(host, operation, func(labels map[string]string) string {
		return labels["request"] + " " + labels["code"]
	})
}

func httpCountedBy(host, operation string, key func(labels map[string]string) string) map[string]float64 {
	counts := map[string]float64{}
	for _, m := range collected(HTTPRequestsTotal) {
		labels := map[string]string{}
		for _, label := range m.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		if labels["registry"] == host && labels["operation"] == operation {
			counts[key(labels)] += m.GetCounter().GetValue()
		}
	}
	return counts
}

// httpCountedFor sums kuik_registry_http_requests_total over every series of host.
func httpCountedFor(host string) float64 {
	var total float64
	for _, operation := range []string{operationCheck, operationCopy} {
		for _, n := range httpCounted(host, operation) {
			total += n
		}
	}
	return total
}

// collected returns every series c holds.
func collected(c prometheus.Collector) []*dto.Metric {
	ch := make(chan prometheus.Metric, 100)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	var series []*dto.Metric
	for metric := range ch {
		m := &dto.Metric{}
		if err := metric.Write(m); err != nil {
			panic(err)
		}
		series = append(series, m)
	}
	return series
}

// countedFor sums kuik_registry_requests_total over every series of host.
func countedFor(host string) float64 {
	ch := make(chan prometheus.Metric, 100)
	go func() {
		RequestsTotal.Collect(ch)
		close(ch)
	}()
	var total float64
	for metric := range ch {
		var m dto.Metric
		if err := metric.Write(&m); err != nil {
			panic(err)
		}
		for _, label := range m.GetLabel() {
			if label.GetName() == "registry" && label.GetValue() == host {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}
