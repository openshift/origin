package ginkgo

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
)

// Conventions OTE expects of Ginkgo specs so that Ginkgo itself, not name parsing in an orchestrator, can
// select and schedule them: with `--label-filter` and its Serial handling, as with any Ginkgo suite.
//
// Bracketed tags in spec names are how OpenShift has always carried test metadata. Each tag listed in
// LabelForTag must also be present as a Ginkgo label, the same convention upstream Kubernetes follows with
// framework.WithSerial, WithSlow, WithFeature and friends. Names stay as they are, so test history is kept.

var nameTagRE = regexp.MustCompile(`\[([^\[\]]+)\]`)

// invalidLabelChars are characters Ginkgo rejects in labels.
const invalidLabelChars = "&|!,()/"

// LabelForTag returns the Ginkgo label that a [tag] in a spec name requires, or "" when the tag has no
// label convention.
func LabelForTag(tag string) string {
	switch tag {
	case "Serial", "Slow", "Disruptive", "Conformance", "Early", "Late":
		return tag
	}
	if strings.HasPrefix(tag, "sig-") && !strings.ContainsAny(tag, invalidLabelChars+" :") {
		return tag
	}
	key, value, ok := strings.Cut(tag, ":")
	if !ok || value == "" || strings.ContainsAny(value, invalidLabelChars) {
		return ""
	}
	switch key {
	case "Feature", "FeatureGate", "OCPFeatureGate", "apigroup", "Skipped":
		return tag
	}
	return ""
}

// RequiredLabels returns the Ginkgo labels the tags in a spec name require, sorted.
func RequiredLabels(name string) []string {
	required := sets.New[string]()
	for _, m := range nameTagRE.FindAllStringSubmatch(name, -1) {
		if label := LabelForTag(m[1]); label != "" {
			required.Insert(label)
		}
	}
	return sets.List(required)
}

// Violation is a spec, or the suite as a whole, not following OTE's native Ginkgo conventions.
type Violation struct {
	// Spec is the Ginkgo text of the spec, empty for suite wide problems.
	Spec     string `json:"spec,omitempty"`
	Location string `json:"location,omitempty"`
	Problem  string `json:"problem"`
}

func (v Violation) String() string {
	var b strings.Builder
	if v.Spec != "" {
		fmt.Fprintf(&b, "%s: ", v.Spec)
	}
	b.WriteString(v.Problem)
	if v.Location != "" {
		fmt.Fprintf(&b, " (%s)", v.Location)
	}
	return b.String()
}

// ValidateNativeConventions checks specs discovered from this process's Ginkgo suite against OTE's native
// Ginkgo conventions.
func ValidateNativeConventions(specs ext.ExtensionTestSpecs) []Violation {
	var violations []Violation
	for _, spec := range specs {
		gs := ginkgoSpecFor(spec)
		location := ""
		if len(spec.CodeLocations) > 0 {
			location = spec.CodeLocations[len(spec.CodeLocations)-1]
		}
		labels := sets.New[string](gs.labels...)
		var missing []string
		for _, label := range RequiredLabels(gs.text) {
			if !labels.Has(label) {
				missing = append(missing, label)
			}
		}
		if len(missing) > 0 {
			violations = append(violations, Violation{
				Spec:     gs.text,
				Location: location,
				Problem:  fmt.Sprintf("tags in the name are missing their Ginkgo labels: add Label(%s)", quoteAll(missing)),
			})
		}
		if _, _, err := ext.TimeoutFromName(spec.Name); err != nil {
			violations = append(violations, Violation{
				Spec:     gs.text,
				Location: location,
				Problem:  err.Error() + ": orchestrators would refuse the test or run it with the default timeout",
			})
		}
		if strings.Contains(gs.text, "[Serial]") && !gs.serial {
			violations = append(violations, Violation{
				Spec:     gs.text,
				Location: location,
				Problem:  "[Serial] in the name but no Serial decorator, so Ginkgo would run it in parallel with other specs",
			})
		}
	}

	discovered.Lock()
	defer discovered.Unlock()
	for _, node := range discovered.suiteNodes {
		violations = append(violations, Violation{
			Location: node.LeafNodeLocation.String(),
			Problem: fmt.Sprintf("%s node: suite level nodes run in every native Ginkgo run of this binary, "+
				"whichever specs are selected; set up in OTE hooks or in the specs that need it instead", node.LeafNodeType),
		})
	}

	sort.SliceStable(violations, func(i, j int) bool { return violations[i].Spec < violations[j].Spec })
	return violations
}

func quoteAll(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	return strings.Join(quoted, ", ")
}
