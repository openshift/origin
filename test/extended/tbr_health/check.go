package tbr_health

import (
	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	"github.com/openshift/origin/pkg/test/extensions/suitelabel"
	exutil "github.com/openshift/origin/test/extended/util"
)

var _ = g.Describe("[sig-devex] check registry.redhat.io is available and samples operator can import sample imagestreams", func() {
	defer g.GinkgoRecover()
	var (
		oc = exutil.NewCLI("samples-health-check")
	)
	// Next Generation Test Suites migration (openshift/enhancements#2080): this
	// existing test opts into the next-gen lifecycle by declaring its suite
	// membership with the decorator instead of relying on an appended
	// "[Suite:...]" name. The decorator emits a "suite:..." label that the
	// statically registered openshift/conformance/parallel/candidate-01 suite
	// selects on. The test body is unchanged.
	g.It("run sample related validations [apigroup:config.openshift.io][apigroup:image.openshift.io]",
		suitelabel.Suites("openshift/conformance/parallel/candidate-01"),
		func() {
			err := exutil.WaitForOpenShiftNamespaceImageStreams(oc)
			if err != nil {
				// so the error string shows up in the top level ginkgo message
				o.Expect(err.Error()).To(o.BeEmpty())
			}
		})
})
