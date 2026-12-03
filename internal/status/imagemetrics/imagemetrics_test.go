package imagemetrics

import (
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	kuikv1alpha1 "github.com/enix/kube-image-keeper/api/kuik/v1alpha1"
)

// app is an origin reference drifting in the specs below.
const app = "quay.io/acme/app:prod"

// tracked are the counts of a population tracking running, standby and retained references,
// none of them checked yet.
func tracked(running, standby, retained int32) Counts {
	return Counts{States: map[string]StateCounts{
		StateRunning:  {Tracked: running},
		StateStandby:  {Tracked: standby},
		StateRetained: {Tracked: retained},
	}}
}

// series returns the series of metric on registry, keyed by their sorted labels.
func series(registry *prometheus.Registry, metric string) map[string]float64 {
	GinkgoHelper()
	families, err := registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != metric {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := make([]string, 0, len(m.GetLabel()))
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			slices.Sort(labels)
			out[strings.Join(labels, ",")] = m.GetGauge().GetValue()
		}
	}
	return out
}

var _ = Describe("Exporter", func() {
	var (
		registry *prometheus.Registry
		exporter *Exporter
	)
	BeforeEach(func() {
		registry = prometheus.NewRegistry()
		var err error
		exporter, err = New(registry)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("kuik_images_tracked and kuik_images_checked", func() {
		It("exports the tracked references of a resource and population by running, standby and retained", func() {
			exporter.SetCounts("ImageMirror", "prod", ReferenceCopy, tracked(5, 2, 1))

			Expect(series(registry, "kuik_images_tracked")).To(Equal(map[string]float64{
				"kind=ImageMirror,name=prod,reference=copy,state=running":  5,
				"kind=ImageMirror,name=prod,reference=copy,state=standby":  2,
				"kind=ImageMirror,name=prod,reference=copy,state=retained": 1,
			}))
		})

		DescribeTable("exports the checked references of a resource and population by state and availability, every other combination at 0",
			func(state, availability string) {
				var counts Counts
				var cell StateCounts
				if availability == "available" {
					cell.Available = 7
				} else {
					cell.Unavailable = 7
				}
				if state == "unknown" {
					counts.Unknown = cell.Unavailable
				} else {
					counts.States = map[string]StateCounts{state: cell}
				}

				exporter.SetCounts("ImageMirror", "prod", ReferenceCopy, counts)

				key := func(state, availability string) string {
					return "availability=" + availability + ",kind=ImageMirror,name=prod,reference=copy,state=" + state
				}
				want := map[string]float64{key("unknown", "unavailable"): 0}
				for _, s := range []string{StateRunning, StateStandby, StateRetained} {
					want[key(s, "available")] = 0
					want[key(s, "unavailable")] = 0
				}
				want[key(state, availability)] = 7
				Expect(series(registry, "kuik_images_checked")).To(Equal(want))
			},
			Entry("running and available", StateRunning, "available"),
			Entry("running and unavailable", StateRunning, "unavailable"),
			Entry("standby and available", StateStandby, "available"),
			Entry("standby and unavailable", StateStandby, "unavailable"),
			Entry("retained and available", StateRetained, "available"),
			Entry("retained and unavailable", StateRetained, "unavailable"),
			Entry("unknown and unavailable, the surplus a restart holds with no verdict", "unknown", "unavailable"),
		)

		It("keeps the series of one population when another population of the same resource is set", func() {
			exporter.SetCounts("ImageMonitor", "cluster", ReferenceOrigin, tracked(3, 0, 0))
			exporter.SetCounts("ImageMonitor", "cluster", ReferenceAlternatives, tracked(1, 0, 0))

			Expect(series(registry, "kuik_images_tracked")).To(And(
				HaveKeyWithValue("kind=ImageMonitor,name=cluster,reference=origin,state=running", 3.0),
				HaveKeyWithValue("kind=ImageMonitor,name=cluster,reference=alternatives,state=running", 1.0),
			))
		})
	})

	Context("kuik_image_drifted", func() {
		It("exports one series per drifted image, its registry label the host of the image", func() {
			exporter.SetDrifted("ImageMirror", "prod", []string{app, "docker.io/library/nginx:latest"})

			Expect(series(registry, "kuik_image_drifted")).To(Equal(map[string]float64{
				"image=quay.io/acme/app:prod,kind=ImageMirror,name=prod,registry=quay.io":            1,
				"image=docker.io/library/nginx:latest,kind=ImageMirror,name=prod,registry=docker.io": 1,
			}))
		})

		It("deletes the series of an image that no longer drifts", func() {
			exporter.SetDrifted("ImageMirror", "prod", []string{app, "quay.io/acme/tool:1"})
			exporter.SetDrifted("ImageMirror", "prod", []string{"quay.io/acme/tool:1"})

			Expect(series(registry, "kuik_image_drifted")).To(Equal(map[string]float64{
				"image=quay.io/acme/tool:1,kind=ImageMirror,name=prod,registry=quay.io": 1,
			}))
		})
	})

	It("reuses the collectors another controller registered on the same registry", func() {
		other, err := New(registry)
		Expect(err).NotTo(HaveOccurred())

		exporter.SetCounts("ImageMirror", "prod", ReferenceCopy, tracked(1, 0, 0))
		other.SetCounts("ImageMonitor", "cluster", ReferenceOrigin, tracked(4, 0, 0))

		Expect(series(registry, "kuik_images_tracked")).To(And(
			HaveKeyWithValue("kind=ImageMirror,name=prod,reference=copy,state=running", 1.0),
			HaveKeyWithValue("kind=ImageMonitor,name=cluster,reference=origin,state=running", 4.0),
		))
	})

	It("removes every series of a forgotten resource", func() {
		exporter.SetCounts("ImageMirror", "prod", ReferenceCopy, Counts{States: map[string]StateCounts{
			StateRunning: {Tracked: 1, Available: 1},
		}})
		exporter.SetDrifted("ImageMirror", "prod", []string{app})
		exporter.SetCounts("ImageMirror", "staging", ReferenceCopy, tracked(2, 0, 0))

		exporter.Forget("ImageMirror", "prod")

		Expect(series(registry, "kuik_images_tracked")).NotTo(HaveKey(ContainSubstring("name=prod,")))
		Expect(series(registry, "kuik_images_checked")).NotTo(HaveKey(ContainSubstring("name=prod,")))
		Expect(series(registry, "kuik_image_drifted")).To(BeEmpty())
		Expect(series(registry, "kuik_images_tracked")).To(HaveKey(ContainSubstring("name=staging,")))
	})

	Context("a forgotten population", func() {
		BeforeEach(func() {
			exporter.SetCounts("ImageMonitor", "cluster", ReferenceOrigin, Counts{States: map[string]StateCounts{
				StateRunning: {Tracked: 3, Available: 3},
			}})
			exporter.SetCounts("ImageMonitor", "cluster", ReferenceAlternatives, Counts{States: map[string]StateCounts{
				StateStandby: {Tracked: 2, Unavailable: 1},
			}})
			exporter.SetDrifted("ImageMonitor", "cluster", []string{app})
			exporter.SetCounts("ImageMonitor", "other", ReferenceAlternatives, tracked(0, 1, 0))

			exporter.ForgetReference("ImageMonitor", "cluster", ReferenceAlternatives)
		})

		It("removes the tracked and checked series of that population of the resource", func() {
			for _, metric := range []string{"kuik_images_tracked", "kuik_images_checked"} {
				Expect(series(registry, metric)).NotTo(HaveKey(ContainSubstring("name=cluster,reference=alternatives,")), metric)
			}
		})

		It("keeps the other populations and the drift series of the resource, and the population of other resources", func() {
			Expect(series(registry, "kuik_images_tracked")).To(And(
				HaveKeyWithValue("kind=ImageMonitor,name=cluster,reference=origin,state=running", 3.0),
				HaveKeyWithValue("kind=ImageMonitor,name=other,reference=alternatives,state=standby", 1.0),
			))
			Expect(series(registry, "kuik_images_checked")).To(HaveKeyWithValue(
				"availability=available,kind=ImageMonitor,name=cluster,reference=origin,state=running", 3.0))
			Expect(series(registry, "kuik_image_drifted")).To(HaveLen(1))
		})
	})
})

var _ = Describe("Counts", func() {
	It("totals the tracked, available and unavailable references over every state, the unknown surplus counted unavailable", func() {
		c := Counts{
			States: map[string]StateCounts{
				StateRunning:  {Tracked: 4, Available: 2, Unavailable: 1},
				StateStandby:  {Tracked: 3, Available: 1, Unavailable: 2},
				StateRetained: {Tracked: 2, Unavailable: 1},
			},
			Unknown: 3,
		}

		Expect(c.Status()).To(Equal(kuikv1alpha1.ImageCounts{
			Tracked: 9, Running: 4, Standby: 3, Retained: 2, Available: 3, Unavailable: 7,
		}))
	})
})
