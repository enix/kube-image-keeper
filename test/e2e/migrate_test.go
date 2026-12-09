//go:build e2e

package e2e

import (
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Migration retag", Ordered, func() {
	PIt("retags a v2 copy under its v3 reference through the Job, "+
		"reading the manage Secret under the reconciler's ServiceAccount", func() {})
})
