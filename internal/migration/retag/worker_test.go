package retag

import (
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Worker", func() {
	Context("before the confirmation", func() {
		PIt("classifies each pair: v3 tag present, to retag, or v2 copy missing", func() {})
		PIt("reads the destination credentials the reconciler writes with, secretRef or provider, through the API", func() {})
		PIt("writes nothing when the answer is anything but yes", func() {})
		PIt("writes nothing when its input closes before an answer", func() {})
	})

	Context("once confirmed", func() {
		PIt("writes the v2 manifest as is under the v3 reference, digest unchanged", func() {})
		PIt("mounts the blobs from the v2 repository instead of uploading them", func() {})
		PIt("reports a refused write for its image and goes on with the next", func() {})
		PIt("reports the outcome of every image", func() {})
	})
})
