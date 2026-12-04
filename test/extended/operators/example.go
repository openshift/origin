package operators

import (
	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
)

var _ = g.Describe("[sig-arch][OCPFeatureGate:Example]", g.Ordered, func() {
	defer g.GinkgoRecover()

	g.It("should only run FeatureGated test when enabled", func() {
	})

})

// OrderedGroup makes openshift-tests run all specs of the container in one process, in definition
// order, so BeforeAll/AfterAll run once and the specs can share state. Plain g.Ordered does not.
var _ = g.Describe("[sig-arch][OCPFeatureGate:Example] ordered group", g.OrderedGroup(), func() {
	var shared []string

	g.BeforeAll(func() {
		o.Expect(shared).To(o.BeEmpty(), "BeforeAll should start with empty shared state")
		shared = append(shared, "setup")
	})

	g.It("step 1", func() {
		o.Expect(shared).To(o.Equal([]string{"setup"}), "step 1 should see the setup state")
		shared = append(shared, "step 1")
	})

	g.It("step 2", func() {
		o.Expect(shared).To(o.Equal([]string{"setup", "step 1"}), "step 2 should see the state from step 1")
		shared = append(shared, "step 2")
	})

	// AfterAll runs once, after the last spec that ran, also when a spec failed or only some
	// specs were selected, so it should clean up rather than assert.
	g.AfterAll(func() {
		shared = nil
	})
})
