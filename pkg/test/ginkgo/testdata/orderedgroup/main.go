// A cluster-free extension used by TestOrderedGroupExtension. Its group has two members: A records that
// it ran, B fails unless A ran before it in the same process. ORDERED_GROUP_SCENARIO selects a failure.
package main

import (
	"os"

	g "github.com/onsi/ginkgo/v2"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdinfo"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdlist"
	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd/cmdrun"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	adapter "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
	"github.com/spf13/cobra"
)

var _ = g.Describe("ordered", g.OrderedGroup(), func() {
	var ready bool
	g.BeforeAll(func() {
		if os.Getenv("ORDERED_GROUP_SCENARIO") == "failed BeforeAll" {
			g.Fail("setup failed in BeforeAll")
		}
		ready = os.Getenv("ORDERED_GROUP_SCENARIO") == "singleton retry"
	})
	g.It("A", func() {
		if os.Getenv("ORDERED_GROUP_SCENARIO") == "first member fails" {
			g.Fail("step A failed")
		}
		ready = true
	})
	g.It("B", func() {
		if !ready {
			g.Fail("A must run first in this process")
		}
		if os.Getenv("ORDERED_GROUP_SCENARIO") == "precondition skip" {
			g.Skip("precondition not met")
		}
	})
	g.AfterAll(func() { ready = false })
})

var _ = g.ReportAfterSuite("publish report", func(g.Report) {
	if os.Getenv("ORDERED_GROUP_SCENARIO") == "suite hook failure" {
		g.Fail("publication failed")
	}
})

func main() {
	specs, err := adapter.BuildExtensionTestSpecsFromOpenShiftGinkgoSuite(extensiontests.AllTestsIncludingVendored())
	if err != nil {
		panic(err)
	}
	specs.AddAfterEach(func(r *extensiontests.ExtensionTestResult) {
		// The parent requests B then A. B's result has already reached stdout.
		if os.Getenv("ORDERED_GROUP_SCENARIO") == "partial output" && r.Name == "ordered A" {
			os.Exit(3)
		}
	})
	e := extension.NewExtension("test", "binary", "ordered")
	e.AddSpecs(specs)
	registry := extension.NewRegistry()
	registry.Register(e)
	root := &cobra.Command{}
	root.AddCommand(cmdinfo.NewInfoCommand(registry), cmdlist.NewListCommand(registry), cmdrun.NewRunTestCommand(registry))
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
