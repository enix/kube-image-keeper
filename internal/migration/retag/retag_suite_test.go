package retag

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRetag(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Retag Suite")
}
