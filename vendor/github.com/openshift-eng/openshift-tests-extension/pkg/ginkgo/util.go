package ginkgo

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	"github.com/onsi/gomega"

	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

// Everything in this package uses only upstream Ginkgo APIs:
//   - specs are discovered with ginkgo.PreviewSpecs, which leaves the suite untouched so it can still run;
//   - a spec runs through ginkgo.RunSpecs, selected with an exact focus on its name;
//   - many specs run through the stock ginkgo CLI (see native.go).

// suiteDescription is passed to Ginkgo as the suite description. Ginkgo matches focus expressions against
// "<description> <spec text>".
const suiteDescription = "openshift-tests-extension"

func configureGinkgo() {
	gomega.RegisterFailHandler(ginkgo.Fail)
}

// ginkgoSpec is what Ginkgo itself reported for a spec. Extensions may rename OTE specs (origin appends
// suite names) and add OTE-only labels afterwards, but Ginkgo selects and reports specs by its own text.
type ginkgoSpec struct {
	text   string
	labels []string
	serial bool
}

var discovered = struct {
	sync.Mutex
	specs      map[*ext.ExtensionTestSpec]ginkgoSpec
	suiteNodes []types.SpecReport
}{specs: map[*ext.ExtensionTestSpec]ginkgoSpec{}}

// ginkgoSpecFor returns what Ginkgo reported for spec. Specs that were not discovered from this process's
// Ginkgo suite fall back to their OTE name and labels.
func ginkgoSpecFor(spec *ext.ExtensionTestSpec) ginkgoSpec {
	discovered.Lock()
	defer discovered.Unlock()
	if gs, ok := discovered.specs[spec]; ok {
		return gs
	}
	return ginkgoSpec{text: spec.Name, labels: spec.Labels.UnsortedList()}
}

// BuildExtensionTestSpecsFromOpenShiftGinkgoSuite generates OTE specs for Gingko tests. While OTE isn't limited to
// calling ginkgo tests, anything that implements the ExtensionTestSpec interface can be used, it's the most common
// course of action.  The typical use case is to omit selectFns, but if provided, these will filter the returned list
// of specs, applied in the order provided.
func BuildExtensionTestSpecsFromOpenShiftGinkgoSuite(selectFns ...ext.SelectFunction) (ext.ExtensionTestSpecs, error) {
	var specs ext.ExtensionTestSpecs
	configureGinkgo()

	var report types.Report
	// tree construction may write to stdout, which belongs to list's output
	withStdoutToStderr(func() {
		report = ginkgo.PreviewSpecs(suiteDescription)
	})

	groups := orderedGroups(report.SpecReports)

	discovered.Lock()
	defer discovered.Unlock()
	for i, spec := range report.SpecReports {
		if !spec.LeafNodeType.Is(types.NodeTypeIt) {
			discovered.suiteNodes = append(discovered.suiteNodes, spec)
			continue
		}
		name := spec.FullText()
		labels := spec.Labels()

		var codeLocations []string
		for _, cl := range spec.ContainerHierarchyLocations {
			codeLocations = append(codeLocations, cl.String())
		}
		codeLocations = append(codeLocations, spec.LeafNodeLocation.String())

		testCase := &ext.ExtensionTestSpec{
			Name:          name,
			Labels:        sets.New[string](labels...),
			CodeLocations: codeLocations,
			OrderedGroup:  groups[i],
			Lifecycle:     GetLifecycle(labels),
		}
		discovered.specs[testCase] = ginkgoSpec{text: name, labels: labels, serial: spec.IsSerial}
		testCase.Run = func(ctx context.Context) *ext.ExtensionTestResult {
			return runOne(ctx, testCase)
		}
		testCase.RunParallel = func(ctx context.Context) *ext.ExtensionTestResult {
			timeout := 90 * time.Minute
			if testCase.Timeout > 0 {
				timeout = testCase.Timeout
			}
			return SpawnProcessToRunTest(ctx, name, timeout)
		}
		specs = append(specs, testCase)
	}

	// Default select function is to exclude vendored specs.  When relying on Kubernetes test framework for its helpers,
	// it also unfortunately ends up importing *all* Gingko specs.  This is unsafe: it would potentially override the
	// kube specs already present in origin.  The best course of action is enforce this behavior on everyone.  If for
	// some reason, you must include vendored specs, you can opt-in directly by supplying your own SelectFunctions or using
	// AllTestsIncludedVendored().
	if len(selectFns) == 0 {
		selectFns = []ext.SelectFunction{ext.ModuleTestsOnly()}
	}

	for _, selectFn := range selectFns {
		specs = specs.Select(selectFn)
	}

	return specs, nil
}

// exactNamesFocus returns a focus expression that selects exactly the named specs.
func exactNamesFocus(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^" + regexp.QuoteMeta(suiteDescription) + " (?:" + strings.Join(quoted, "|") + ")$"
}

type ginkgoTestingT struct{}

func (ginkgoTestingT) Fail() {}

var ranInProcess sync.Once

// runOne runs a single spec in this process through ginkgo.RunSpecs. Ginkgo allows one run per process.
func runOne(ctx context.Context, spec *ext.ExtensionTestSpec) *ext.ExtensionTestResult {
	result := &ext.ExtensionTestResult{
		Name:   spec.Name,
		Result: ext.ResultFailed,
		Error:  "ginkgo can only run once per process; this spec was not run",
	}
	ranInProcess.Do(func() {
		text := ginkgoSpecFor(spec).text
		var report *types.SpecReport
		ginkgo.ReportAfterEach(func(r types.SpecReport) {
			if r.LeafNodeType.Is(types.NodeTypeIt) && r.FullText() == text {
				report = &r
			}
		})

		suiteConfig, reporterConfig := ginkgo.GinkgoConfiguration()
		suiteConfig.FocusStrings = []string{exactNamesFocus([]string{text})}
		suiteConfig.Timeout = 24 * time.Hour
		if deadline, ok := ctx.Deadline(); ok {
			suiteConfig.Timeout = time.Until(deadline)
		}
		reporterConfig.NoColor = true
		reporterConfig.Verbose = true

		timeouts := map[string]time.Duration{text: spec.EffectiveTimeout(0)}
		// Ginkgo's reporter and verbose GinkgoWriter stream to stdout, which belongs to our results
		withStdoutToStderr(func() {
			ginkgo.RunSpecs(ginkgoTestingT{}, suiteDescription, suiteConfig, reporterConfig, specTimeoutAroundNode(timeouts))
		})

		if report == nil {
			result.Error = "ginkgo did not report a result for this spec"
			return
		}
		result = resultFromSpecReport(spec.Name, *report)
	})
	return result
}

// resultFromSpecReport converts a Ginkgo spec report into an OTE result.
func resultFromSpecReport(name string, summary types.SpecReport) *ext.ExtensionTestResult {
	result := &ext.ExtensionTestResult{
		Name: name,
	}

	result.Output = summary.CapturedGinkgoWriterOutput
	result.Error = summary.CapturedStdOutErr

	switch summary.State {
	case types.SpecStatePassed:
		result.Result = ext.ResultPassed
	case types.SpecStateSkipped, types.SpecStatePending:
		result.Result = ext.ResultSkipped
		if len(summary.Failure.Message) > 0 {
			result.Output = fmt.Sprintf(
				"%s\n skip [%s:%d]: %s\n",
				result.Output,
				lastFilenameSegment(summary.Failure.Location.FileName),
				summary.Failure.Location.LineNumber,
				summary.Failure.Message,
			)
		} else if len(summary.Failure.ForwardedPanic) > 0 {
			result.Output = fmt.Sprintf(
				"%s\n skip [%s:%d]: %s\n",
				result.Output,
				lastFilenameSegment(summary.Failure.Location.FileName),
				summary.Failure.Location.LineNumber,
				summary.Failure.ForwardedPanic,
			)
		}
	case types.SpecStateFailed, types.SpecStatePanicked, types.SpecStateInterrupted, types.SpecStateAborted:
		result.Result = ext.ResultFailed
		var errors []string
		if len(summary.Failure.ForwardedPanic) > 0 {
			if len(summary.Failure.Location.FullStackTrace) > 0 {
				errors = append(errors, fmt.Sprintf("\n%s\n", summary.Failure.Location.FullStackTrace))
			}
			errors = append(errors, fmt.Sprintf("fail [%s:%d]: Test Panicked: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.ForwardedPanic))
		}
		errors = append(errors, fmt.Sprintf("fail [%s:%d]: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.Message))
		result.Error = strings.Join(errors, "\n")
	case types.SpecStateTimedout:
		result.Result = ext.ResultFailed
		var errors []string
		for _, additionalFailure := range summary.AdditionalFailures {
			collectAdditionalFailures(&errors, "  ", additionalFailure.Failure)
		}
		if summary.Failure.AdditionalFailure != nil {
			collectAdditionalFailures(&errors, "  ", summary.Failure.AdditionalFailure.Failure)
		}
		errors = append(errors, fmt.Sprintf("fail [%s:%d]: %s", lastFilenameSegment(summary.Failure.Location.FileName), summary.Failure.Location.LineNumber, summary.Failure.Message))
		result.Error = strings.Join(errors, "\n")
	case types.SpecStateInvalid:
		result.Result = ext.ResultFailed
		result.Error = fmt.Sprintf("test produced no spec report; this is a bug in the test framework: %#v", summary)
	default:
		result.Result = ext.ResultFailed
		result.Error = fmt.Sprintf("test produced unknown outcome: %#v", summary)
	}

	return result
}

func Informing() ginkgo.Labels {
	return ginkgo.Label(fmt.Sprintf("Lifecycle:%s", ext.LifecycleInforming))
}

func Slow() ginkgo.Labels {
	return ginkgo.Label("SLOW")
}

func Blocking() ginkgo.Labels {
	return ginkgo.Label(fmt.Sprintf("Lifecycle:%s", ext.LifecycleBlocking))
}

func GetLifecycle(labels ginkgo.Labels) ext.Lifecycle {
	for _, label := range labels {
		res := strings.Split(label, ":")
		if len(res) != 2 || !strings.EqualFold(res[0], "lifecycle") {
			continue
		}
		return MustLifecycle(res[1]) // this panics if unsupported lifecycle is used
	}

	return ext.LifecycleBlocking
}

func MustLifecycle(l string) ext.Lifecycle {
	switch ext.Lifecycle(l) {
	case ext.LifecycleInforming, ext.LifecycleBlocking:
		return ext.Lifecycle(l)
	default:
		panic(fmt.Sprintf("unknown test lifecycle: %s", l))
	}
}

func lastFilenameSegment(filename string) string {
	if parts := strings.Split(filename, "/vendor/"); len(parts) > 1 {
		return parts[len(parts)-1]
	}
	if parts := strings.Split(filename, "/src/"); len(parts) > 1 {
		return parts[len(parts)-1]
	}
	return filename
}

func collectAdditionalFailures(errors *[]string, suffix string, failure types.Failure) {
	if failure.IsZero() {
		return
	}

	if len(failure.ForwardedPanic) > 0 {
		if len(failure.Location.FullStackTrace) > 0 {
			*errors = append(*errors, fmt.Sprintf("\n%s\n", failure.Location.FullStackTrace))
		}
		*errors = append(*errors, fmt.Sprintf("fail [%s:%d]: Test Panicked: %s%s", lastFilenameSegment(failure.Location.FileName), failure.Location.LineNumber, failure.ForwardedPanic, suffix))
	}
	*errors = append(*errors, fmt.Sprintf("fail [%s:%d] %s%s", lastFilenameSegment(failure.Location.FileName), failure.Location.LineNumber, failure.Message, suffix))

	if failure.AdditionalFailure != nil {
		collectAdditionalFailures(errors, "  ", failure.AdditionalFailure.Failure)
	}
}
