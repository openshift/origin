package operators

import (
	g "github.com/onsi/ginkgo/v2"
)

var _ = g.Describe("[sig-arch][OCPFeatureGate:Example]", g.Ordered, func() {
	defer g.GinkgoRecover()

	g.It("should only run FeatureGated test when enabled", func() {
	})

})

// OrderedGroup makes openshift-tests run all specs of the container in one process, in definition
// order, so BeforeAll/AfterAll run once and the specs can share state. Plain g.Ordered does not.
var _ = g.Describe("[sig-arch][OCPFeatureGate:Example] ordered group", g.OrderedGroup, func() {
	defer g.GinkgoRecover()

	var shared []string

	g.BeforeAll(func() {
		shared = append(shared, "setup")
	})

	g.It("should run BeforeAll first", func() {
		if len(shared) != 1 {
			g.Fail("BeforeAll should have run exactly once")
		}
		shared = append(shared, "step 1")
	})

	g.It("should see the state of the previous spec", func() {
		if len(shared) != 2 || shared[1] != "step 1" {
			g.Fail("expected state from the previous spec")
		}
	})
})
