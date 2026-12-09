package retag

import (
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Plan", func() {
	Context("a container running a v2 copy", func() {
		PIt("pairs the v2 copy with the reference v3 copies its origin to", func() {})
		PIt("pairs the v2 copies of init containers too", func() {})
		PIt("takes the origin from kuik.enix.io/original-images, else from the owner's template", func() {})
		PIt("takes the origin from the v2 mirror status when neither the annotation nor the template records it", func() {})
		PIt("recognises the path of a v2 mirror left Terminating after v2 was uninstalled", func() {})
		PIt("applies the path of an ImageSetMirror only in its own namespace", func() {})
		PIt("lists a pair once however many pods run it", func() {})
	})

	DescribeTable("the v3 reference of an origin",
		func(origin string) {},
		PEntry("keeps the source host and suffixes the tag with the cluster ID", "docker.io/library/nginx:1.27"),
		PEntry("expands a short form to its full reference", "nginx:1.27"),
		PEntry("turns the colon of a registry port into an underscore", "registry.example.com:5000/team/app:v1"),
		PEntry("uses the tag v3 truncates when the suffixed tag is too long", "docker.io/acme/app:a-very-long-tag"),
	)

	Context("what the plan leaves to v3", func() {
		PIt("leaves out an origin the ImageMirror's excludeImages excludes", func() {})
		PIt("leaves out an origin under the ImageMirror's own destination path", func() {})
		PIt("leaves out a pod the ImageMirror's podSelector or namespaceSelector does not select", func() {})
		PIt("leaves out an origin pinned by digest", func() {})
		PIt("leaves out a container v3 already rewrote", func() {})
	})

	Context("its inputs", func() {
		PIt("takes the destination path and excludeImages from the ImageMirror named on the command line", func() {})
		PIt("refuses to plan without a valid cluster ID", func() {})
		PIt("refuses to plan when the named ImageMirror does not exist", func() {})
		PIt("warns that a driftPolicy other than Ignore reports or recopies the retagged copies", func() {})
	})
})
