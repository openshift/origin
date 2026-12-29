// Package suitelabel is a minimal, self-contained proof-of-concept for the
// label-based suite membership described in the "Introduce Next Generation Test
// Suites" enhancement (openshift/enhancements#2080).
//
// The enhancement proposes that a test declare the suite(s) it belongs to with a
// small, backward-compatible OTE decorator (ote.Suites(names...)) that emits one
// reserved-prefix Ginkgo label per suite ("suite:<name>"). Origin then registers
// each suite statically with a CEL qualifier that selects exactly the tests
// carrying the matching label. This replaces reliance on "[Suite:...]" substrings
// baked into test names and the per-test Informing()/Blocking() lifecycle flags.
//
// This package demonstrates both halves of that mechanism using only facilities
// that already exist in this repo:
//
//   - Suites(...)   -> the author-facing decorator (maps to ote.Suites).
//     Ginkgo Label() decorators already flow into ExtensionTestSpec.Labels via
//     BuildExtensionTestSpecsFromOpenShiftGinkgoSuite, exactly like the existing
//     Informing()/Blocking()/Slow() decorators.
//   - Qualifier(...) -> the suite-registration side. Suite Qualifiers are CEL
//     expressions evaluated against the "labels" list, so a suite can select its
//     members purely by the label a test declared.
package suitelabel

import (
	"fmt"
	"strings"

	"github.com/onsi/ginkgo/v2"
)

// Prefix is the reserved Ginkgo label prefix that marks suite membership.
// Keeping it in one place guarantees the decorator and the suite qualifier
// always agree on the exact label string.
const Prefix = "suite:"

// Ginkgo rejects labels containing any of '&|!,()/'. Suite names are paths such
// as "openshift/conformance/parallel/candidate-01", so the '/' separator must be
// encoded to keep the emitted label a valid Ginkgo label. We use '.', which is
// allowed, and apply the exact same encoding on the qualifier side so the two
// stay 1:1 with the suite name.
const pathSeparatorReplacement = "."

// Suites returns Ginkgo labels declaring membership in the named next-generation
// suites. It mirrors the proposed ote.Suites(...) decorator: each name becomes a
// "suite:<name>" label that flows into the test spec's label set.
//
//	g.It("should do the thing",
//	    suitelabel.Suites("openshift/conformance/parallel/candidate-01"),
//	    func() { ... },
//	)
func Suites(names ...string) ginkgo.Labels {
	labels := make([]string, 0, len(names))
	for _, name := range names {
		labels = append(labels, Label(name))
	}
	return ginkgo.Label(labels...)
}

// Label returns the reserved, Ginkgo-valid label string for a single suite name.
// The suite name's '/' separators are encoded (see pathSeparatorReplacement)
// because Ginkgo forbids '/' in labels.
func Label(name string) string {
	return Prefix + strings.ReplaceAll(name, "/", pathSeparatorReplacement)
}

// Qualifier returns the CEL expression that selects tests belonging to the named
// suite, suitable for a TestSuite.Qualifiers entry. It encodes the suite name the
// same way Label does, so it matches the label the decorator emits, e.g.
//
//	"suite:openshift.conformance.parallel.candidate-01" in labels
func Qualifier(name string) string {
	return fmt.Sprintf("%q in labels", Label(name))
}
