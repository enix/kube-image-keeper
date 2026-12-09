package retag

import (
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("migrate retag", func() {
	PIt("creates one Job in kuik's namespace under the reconciler's ServiceAccount, mounting no Secret, and writes nothing else to the cluster", func() {})
	PIt("runs the image of the installed reconciler unless another is given", func() {})
	PIt("leaves the Job to its TTL when the tool is interrupted", func() {})
	PIt("prints the plan the Job streams and passes the user's answer to it", func() {})
	PIt("prints the outcome of each image and deletes the Job, whatever the outcome", func() {})
	PIt("exits non-zero when an image failed to retag", func() {})
})
