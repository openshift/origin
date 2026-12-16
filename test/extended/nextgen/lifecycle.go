package nextgen

import (
	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	"github.com/openshift/origin/pkg/test/extensions/suitelabel"
)

// These e2e specs demonstrate, end to end inside the openshift-tests binary, the
// Next Generation Test Suites mechanism (openshift/enhancements#2080):
//
//  1. A spec declares its suite membership with suitelabel.Suites(...). That
//     decorator emits a "suite:<name>" Ginkgo label which flows into the spec's
//     label set. The statically registered suite of the same name selects the
//     spec purely via that label (see pkg/testsuites/standard_suites.go).
//  2. At runtime each spec logs its membership and the Sippy-derived lifecycle
//     data (pass rate, sample size, runtime, shard) and prints the promotion
//     decision the scheduled agent would make. The Sippy numbers come from the
//     stub in sippy_stub.go.
//
// The specs assert only on the pure decision logic, so they pass without a
// cluster while still clearly showing the implementation in their output.

// Names are shared with the Sippy stub so the lookup lines up 1:1.
const (
	candidateTestName = "[sig-arch][OCPFeatureGate:NextGenTestSuites] candidate spec should report lifecycle data"
	activeTestName    = "[sig-arch][OCPFeatureGate:NextGenTestSuites] active spec (shard 02) should report lifecycle data"
	minimalTestName   = "[sig-arch][OCPFeatureGate:NextGenTestSuites] minimal spec should report lifecycle data"
)

var _ = g.Describe("[sig-arch][OCPFeatureGate:NextGenTestSuites] next generation test suite lifecycle", func() {
	defer g.GinkgoRecover()

	sippy := newStubSippyClient()

	g.It(candidateTestName,
		// Declares membership -> emits label "suite:openshift/conformance/parallel/candidate-01".
		suitelabel.Suites("openshift/conformance/parallel/candidate-01"),
		func() {
			reportLifecycle(sippy, candidateTestName, "openshift/conformance/parallel/candidate-01")
		},
	)

	g.It(activeTestName,
		suitelabel.Suites("openshift/conformance/parallel/active-02"),
		func() {
			reportLifecycle(sippy, activeTestName, "openshift/conformance/parallel/active-02")
		},
	)

	g.It(minimalTestName,
		suitelabel.Suites("openshift/conformance/parallel/minimal"),
		func() {
			reportLifecycle(sippy, minimalTestName, "openshift/conformance/parallel/minimal")
		},
	)
})

// reportLifecycle logs the full mechanism for one spec and asserts the promotion
// decision matches the stubbed Sippy data.
func reportLifecycle(sippy SippyClient, testName, declaredSuite string) {
	g.By("resolving suite membership from the suitelabel.Suites(...) decorator")
	label := suitelabel.Label(declaredSuite)
	qualifier := suitelabel.Qualifier(declaredSuite)
	e2e.Logf("[nextgen] test        : %s", testName)
	e2e.Logf("[nextgen] declared via : suitelabel.Suites(%q)", declaredSuite)
	e2e.Logf("[nextgen] emits label  : %q", label)
	e2e.Logf("[nextgen] selected by  : suite %q qualifier -> %s", declaredSuite, qualifier)

	g.By("querying Sippy (stubbed) for this test's pass rate, sample size and runtime")
	stats, ok := sippy.StatsForTest(testName)
	o.Expect(ok).To(o.BeTrue(), "stub Sippy data should exist for %q", testName)
	e2e.Logf("[nextgen] sippy stage  : %s (shard %s)", stats.CurrentStage, stats.Shard)
	e2e.Logf("[nextgen] sippy stats  : passRate=%.4f runs=%d avgRuntime=%s",
		stats.PassRate, stats.Runs, stats.AverageRuntime)

	g.By("applying the enhancement's promotion rules to the Sippy data")
	decision := DecidePromotion(stats)
	if decision.Promote {
		e2e.Logf("[nextgen] DECISION     : PROMOTE %s -> %s (%s)",
			decision.FromStage, decision.ToStage, decision.Reason)
		e2e.Logf("[nextgen] agent action : rewrite decorator to suitelabel.Suites(\"openshift/conformance/parallel/%s-NN\")",
			decision.ToStage)
	} else {
		e2e.Logf("[nextgen] DECISION     : HOLD at %s (%s)", decision.FromStage, decision.Reason)
	}

	// Sanity assertions so the demo is self-checking against the stub data.
	switch stats.CurrentStage {
	case StageCandidate:
		o.Expect(decision.Promote).To(o.BeTrue(), "candidate above active bar should promote")
		o.Expect(decision.ToStage).To(o.Equal(StageActive))
	case StageActive:
		o.Expect(decision.Promote).To(o.BeTrue(), "active above stable bar should promote")
		o.Expect(decision.ToStage).To(o.Equal(StageStable))
	case StageMinimal:
		o.Expect(decision.Promote).To(o.BeFalse(), "minimal is pinned and must never auto-promote")
	}
}
